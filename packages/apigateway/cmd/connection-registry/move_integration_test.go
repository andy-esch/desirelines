//go:build integration

package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountmove"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	errStopped = errors.New("stopped by the test")
	approval   = accountmove.Approval{Email: movedEmail, Backup: "before-move", Paused: true}
)

// movingAccount is a movable account with settings and a real email login.
type movingAccount struct {
	*movableAccount
	mover accountmove.Mover
}

func newMovingAccount(t *testing.T) *movingAccount {
	t.Helper()
	m := &movingAccount{movableAccount: newMovableAccount(t)}
	deleteAuthUser(m.ctx, t, m.auth, movedUID)
	t.Cleanup(func() { deleteAuthUser(context.Background(), t, m.auth, movedUID) })
	if _, err := m.auth.CreateUser(m.ctx, (&firebaseauth.UserToCreate{}).UID(movedUID).Email(movedEmail).EmailVerified(true)); err != nil {
		t.Fatal(err)
	}
	m.set(t, m.user(ownerUID).Collection("config").Doc("v1"), map[string]any{"userId": ownerUID, "schemaVersion": "1", "goal": int64(5000)})
	m.mover.Checker = m.checker
	return m
}

func (m *movingAccount) move(t *testing.T) (*accountmove.Record, error) {
	t.Helper()
	return m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}, approval)
}

func (m *movingAccount) mustMove(t *testing.T) *accountmove.Record {
	t.Helper()
	record, err := m.move(t)
	if err != nil {
		t.Fatal(err)
	}
	if record.Step != accountmove.StepLockedOut {
		t.Fatalf("step = %s", record.Step)
	}
	return record
}

// during runs f once, right after the move reaches a step.
func (m *movingAccount) during(step accountmove.Step, f func() error) {
	m.mover.Progress = func(record *accountmove.Record) error {
		if record.Step != step {
			return nil
		}
		m.mover.Progress = nil
		return f()
	}
}

// stopAfter interrupts the move once a step is saved.
func (m *movingAccount) stopAfter(t *testing.T, step accountmove.Step) {
	t.Helper()
	m.during(step, func() error { return errStopped })
	if _, err := m.move(t); !errors.Is(err, errStopped) {
		t.Fatalf("error = %v", err)
	}
}

func (m *movingAccount) read(t *testing.T, ref *firestore.DocumentRef) map[string]any {
	t.Helper()
	doc, err := ref.Get(m.ctx)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return doc.Data()
}

// documents returns everything stored for one login, by path under its UID.
func (m *movingAccount) documents(t *testing.T, uid string) map[string]map[string]any {
	t.Helper()
	found := map[string]map[string]any{}
	if data := m.read(t, m.db.Collection("allowlist").Doc(uid)); data != nil {
		found["allowlist"] = data
	}
	if data := m.read(t, m.user(uid)); data != nil {
		found["account"] = data
	}
	collections, err := m.user(uid).Collections(m.ctx).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, collection := range collections {
		docs, err := collection.Documents(m.ctx).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range docs {
			found[collection.ID+"/"+doc.Ref.ID] = doc.Data()
		}
	}
	return found
}

func (m *movingAccount) requireNotMoved(t *testing.T, before map[string]map[string]any) {
	t.Helper()
	if old := m.documents(t, ownerUID); !reflect.DeepEqual(old, before) {
		t.Fatalf("old account changed: %v, was %v", old, before)
	}
	if user, err := m.auth.GetUser(m.ctx, ownerUID); err != nil || user.Disabled {
		t.Fatalf("old login changed: %v", err)
	}
}

func TestMoveSwitchesTheAccountAndLocksTheOldLogin(t *testing.T) {
	m := newMovingAccount(t)
	m.set(t, m.db.Collection("allowlist").Doc(ownerUID), map[string]any{"added_by": "owner"})
	before := m.documents(t, ownerUID)
	generation := m.generation(t)
	record := m.mustMove(t)

	if left := m.documents(t, ownerUID); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
	after := m.documents(t, movedUID)
	// Credentials, profile, settings and admission arrive whole.
	want := maps.Clone(before)
	want["config/v1"] = maps.Clone(before["config/v1"])
	want["config/v1"]["userId"] = movedUID
	for _, name := range []string{"allowlist", "private/profile", "private/strava_tokens", "config/v1"} {
		if want[name] == nil || !reflect.DeepEqual(after[name], want[name]) {
			t.Errorf("%s = %v, want %v", name, after[name], want[name])
		}
	}
	if len(after) != 6 { // Those four, the account and the connection.
		t.Errorf("documents = %v", after)
	}
	if got := m.generation(t); got != generation || record.Generation != generation {
		t.Errorf("generation = %s, was %s", got, generation)
	}
	if record.Activities != 1 || record.DeletionFences != 1 || record.Backup != approval.Backup {
		t.Errorf("record = %+v", record)
	}

	// Only the email login opens the account now.
	account := after["account"]
	email := auth.Session{UID: movedUID, Provider: "password", Email: movedEmail, EmailVerified: true}
	if allowed, err := email.Check(account, false); err != nil || !allowed {
		t.Errorf("email session = %t, %v", allowed, err)
	}
	if _, err := (auth.Session{UID: movedUID, Provider: "custom"}).Check(account, true); !errors.Is(err, auth.ErrSignInRetired) {
		t.Errorf("Strava session error = %v", err)
	}
	old, err := m.auth.GetUser(m.ctx, ownerUID)
	if err != nil || !old.Disabled || old.TokensValidAfterMillis < record.StartedAt.Truncate(time.Second).UnixMilli() {
		t.Errorf("old login = %+v, %v", old, err)
	}

	// Running it again changes nothing.
	if again := m.mustMove(t); !reflect.DeepEqual(again, record) {
		t.Errorf("second run = %+v, want %+v", again, record)
	}
	if got := m.documents(t, movedUID); !reflect.DeepEqual(got, after) {
		t.Errorf("second run changed documents: %v", got)
	}
	m.requirePersistedOwnerUnchanged(t) // A later step moves PostgreSQL.
}

// With the remaining steps done by hand, the registry's own verifier accepts the move.
func TestMoveSatisfiesTheVerifier(t *testing.T) {
	m := newMovingAccount(t)
	m.mustMove(t)
	m.exec(t, `UPDATE desirelines.activities SET user_id='`+movedUID+`';
 UPDATE desirelines.activity_deletion_fences SET user_id='`+movedUID+`';
 UPDATE desirelines.activity_connection_generations SET user_id='`+movedUID+`'`)
	deleteAuthUser(m.ctx, t, m.auth, ownerUID)
	m.manifest.UIDs, m.manifest.Moved = nil, map[string]string{movedUID: ownerUID}
	m.mustRun(t, modeVerify, &m.manifest)
}

func TestMoveContinuesAfterAnInterruption(t *testing.T) {
	for _, step := range []accountmove.Step{accountmove.StepRecorded, accountmove.StepSwitched, accountmove.StepLockedOut} {
		t.Run(string(step), func(t *testing.T) {
			m := newMovingAccount(t)
			before := m.documents(t, ownerUID)
			generation := m.generation(t)
			m.stopAfter(t, step)
			if step == accountmove.StepRecorded {
				m.requireNotMoved(t, before)
			}
			m.mustMove(t)
			if left := m.documents(t, ownerUID); len(left) != 0 || m.generation(t) != generation {
				t.Fatalf("left behind: %v", left)
			}
		})
	}
	t.Run("old login disabled but not recorded", func(t *testing.T) {
		m := newMovingAccount(t)
		m.stopAfter(t, accountmove.StepSwitched)
		if _, err := m.auth.UpdateUser(m.ctx, ownerUID, (&firebaseauth.UserToUpdate{}).Disabled(true)); err != nil {
			t.Fatal(err)
		}
		m.mustMove(t)
	})
}

// A move carries the settings as they are at the switch, not at the check.
func TestMoveKeepsALateSettingsEdit(t *testing.T) {
	m := newMovingAccount(t)
	m.during(accountmove.StepRecorded, func() error {
		m.set(t, m.user(ownerUID).Collection("config").Doc("v1"), map[string]any{"userId": ownerUID, "goal": int64(6000)})
		return nil
	})
	m.mustMove(t)
	if settings := m.read(t, m.user(movedUID).Collection("config").Doc("v1")); settings["goal"] != int64(6000) {
		t.Fatalf("settings = %v", settings)
	}
}

func TestMoveRefusesAChangeBeforeTheSwitch(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
	}{
		"disconnected": {func(t *testing.T, m *movingAccount) { t.Helper(); m.delete(t, m.credentials) }, "may have just disconnected"},
		"disconnect unfinished": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Doc("deauthorization_cleanup_pending/"+ownerUID), map[string]any{})
		}, "cleanup is unfinished"},
		"being deleted": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(ownerUID), map[string]any{"state": "deleting"})
		}, "can't sign in with Strava"},
		"reconnected": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			connection := m.read(t, m.lookup())
			m.delete(t, m.lookup())
			m.set(t, m.lookup(), connection)
		}, "connection changed"},
		"new login admitted": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Collection("allowlist").Doc(movedUID), map[string]any{})
		}, "new account must be empty"},
		"new settings written": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(movedUID).Collection("config").Doc("v1"), map[string]any{})
		}, "already exists"},
		"old admission removed": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.db.Collection("allowlist").Doc(ownerUID))
		}, "isn't admitted"},
		"record replaced": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			if _, err := m.db.Doc("uid_migrations/"+movedUID).Update(m.ctx, []firestore.Update{{Path: "migration_id", Value: "other"}}); err != nil {
				t.Fatal(err)
			}
		}, "replaced this move's record"},
		"record removed": {func(t *testing.T, m *movingAccount) { t.Helper(); m.delete(t, m.db.Doc("uid_migrations/"+movedUID)) }, "move record"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			var before map[string]map[string]any
			m.during(accountmove.StepRecorded, func() error {
				tc.change(t, m)
				before = m.documents(t, ownerUID)
				return nil
			})
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			m.requireNotMoved(t, before)
		})
	}
}

// A disconnect or deletion can land between the switch and the lock-out. The move
// stops, and never restores a login.
func TestMoveStopsIfTheSwitchedAccountChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
	}{
		"disconnected": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.user(movedUID).Collection("connections").Doc("strava"))
			m.delete(t, m.lookup())
		}, "no matching active Strava connection"},
		"disconnect unfinished": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Doc("deauthorization_cleanup_pending/"+movedUID), map[string]any{})
		}, "cleanup is unfinished"},
		"reconnected": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			connection := m.read(t, m.lookup())
			m.delete(t, m.lookup())
			m.set(t, m.lookup(), connection)
		}, "isn't the one that this move switched"},
		"being deleted": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(movedUID), map[string]any{"state": "deleting"})
		}, "isn't active, admitted"},
		"admission removed": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.db.Collection("allowlist").Doc(movedUID))
		}, "isn't active, admitted"},
		"old account back": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Collection("allowlist").Doc(ownerUID), map[string]any{})
		}, "came back"},
		"new login disabled": {func(_ *testing.T, m *movingAccount) { m.login.Disabled = true }, "must be enabled"},
		"new email changed":  {func(_ *testing.T, m *movingAccount) { m.login.Email = "other@example.test" }, "another email address"},
		"old login gone": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			deleteAuthUser(m.ctx, t, m.auth, ownerUID)
		}, "old login is gone"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			m.stopAfter(t, accountmove.StepSwitched)
			tc.change(t, m)
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			if user, getErr := m.auth.GetUser(m.ctx, ownerUID); getErr == nil && user.Disabled {
				t.Error("old login changed after the move was blocked")
			} else if name == "old login gone" && !firebaseauth.IsUserNotFound(getErr) {
				t.Errorf("old login restored: %v", getErr)
			}
			if step := m.read(t, m.db.Doc("uid_migrations/"+movedUID))["step"]; step != "switched" {
				t.Errorf("step = %v", step)
			}
		})
	}
}

func TestMoveNeedsApprovalAndReadiness(t *testing.T) {
	m := newMovingAccount(t)
	before := m.documents(t, ownerUID)
	pair := accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}
	for name, tc := range map[string]struct {
		pair     accountmove.Pair
		approval accountmove.Approval
		problem  string
	}{
		"no pair":     {accountmove.Pair{}, approval, "old UID"},
		"no email":    {pair, accountmove.Approval{Backup: "b", Paused: true}, "a move needs"},
		"no backup":   {pair, accountmove.Approval{Email: movedEmail, Paused: true}, "a move needs"},
		"not paused":  {pair, accountmove.Approval{Email: movedEmail, Backup: "b"}, "a move needs"},
		"wrong email": {pair, accountmove.Approval{Email: "other@example.test", Backup: "b", Paused: true}, "another email address"},
	} {
		_, err := m.mover.Move(m.ctx, tc.pair, tc.approval)
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		requireErrorContains(t, err, tc.problem)
	}
	m.mover.Operations = fakeOperations{"still delivering"}
	_, err := m.move(t)
	requireErrorContains(t, err, "still delivering")
	m.requireNotMoved(t, before)
	if record := m.read(t, m.db.Doc("uid_migrations/"+movedUID)); record != nil {
		t.Fatalf("a refused move was recorded: %v", record)
	}
}

func TestMoveRefusesAChangedPairOrBackup(t *testing.T) {
	m := newMovingAccount(t)
	m.stopAfter(t, accountmove.StepSwitched)
	_, err := m.mover.Move(m.ctx, accountmove.Pair{OldUID: "999", NewUID: movedUID}, approval)
	requireErrorContains(t, err, "another old login or backup")
	_, err = m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}, accountmove.Approval{Email: movedEmail, Backup: "other", Paused: true})
	requireErrorContains(t, err, "another old login or backup")
	_, err = m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: "anotherNewUID"}, approval)
	requireErrorContains(t, err, "another move is unfinished")
	m.mustMove(t)
}

// Dev's account never had a Strava grant.
func TestMoveWithoutAGrantInDev(t *testing.T) {
	m := newMovingAccount(t)
	m.delete(t, m.credentials)
	m.delete(t, m.user(ownerUID).Collection("private").Doc("profile"))
	m.mover.AllowMissingGrant, m.mover.Project = true, "example-dev"
	m.mustMove(t)
	if after := m.documents(t, movedUID); len(after) != 4 { // Account, admission, settings, connection.
		t.Fatalf("documents = %v", after)
	}
}
