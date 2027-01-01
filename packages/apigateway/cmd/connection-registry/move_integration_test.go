//go:build integration

package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountmove"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	errStopped = errors.New("stopped by the test")
)

// movingAccount is a movable account with settings and a real email login.
type movingAccount struct {
	*movableAccount
	mover    accountmove.Mover
	approval accountmove.Approval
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
	m.approval = accountmove.Approval{Email: movedEmail, Backup: "before-move", Paused: true, PostgresTarget: m.manifest.PostgresTarget}
	return m
}

func (m *movingAccount) move(t *testing.T) (*accountmove.Record, error) {
	t.Helper()
	return m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}, m.approval)
}

func (m *movingAccount) mustMove(t *testing.T) *accountmove.Record {
	t.Helper()
	record, err := m.move(t)
	if err != nil {
		t.Fatal(err)
	}
	if old, moved := m.rows(t, ownerUID), m.rows(t, movedUID); old != 0 || moved != 3 {
		t.Fatalf("rows = %d old, %d new", old, moved)
	}
	m.requireFinished(t, record)
	return record
}

func (m *movingAccount) requireFinished(t *testing.T, record *accountmove.Record) {
	t.Helper()
	if record.Step != accountmove.StepFinished {
		t.Fatalf("step = %s", record.Step)
	}
	if _, err := m.auth.GetUser(m.ctx, ownerUID); !firebaseauth.IsUserNotFound(err) {
		t.Fatalf("old login remains: %v", err)
	}
	if left := m.read(t, m.migration()); left != nil {
		t.Fatalf("move record remains: %v", left)
	}
}

func (m *movingAccount) migration() *firestore.DocumentRef {
	return m.db.Doc("uid_migrations/" + movedUID)
}

// rows counts everything in PostgreSQL that belongs to one login.
func (m *movingAccount) rows(t *testing.T, uid string) int {
	t.Helper()
	var count int
	if err := m.pg.QueryRow(m.ctx, `SELECT (SELECT count(*) FROM desirelines.activities WHERE user_id=$1)
 + (SELECT count(*) FROM desirelines.activity_deletion_fences WHERE user_id=$1)
 + (SELECT count(*) FROM desirelines.activity_connection_generations WHERE user_id=$1)`, uid).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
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

func (m *movingAccount) update(t *testing.T, ref *firestore.DocumentRef, field string, value any) {
	t.Helper()
	if _, err := ref.Update(m.ctx, []firestore.Update{{Path: field, Value: value}}); err != nil {
		t.Fatal(err)
	}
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

func TestMoveCarriesTheAccountOver(t *testing.T) {
	m := newMovingAccount(t)
	m.set(t, m.db.Collection("allowlist").Doc(ownerUID), map[string]any{"added_by": "owner"})
	m.set(t, m.user(ownerUID), map[string]any{"state": "active", "bridge_retired_at": nil, "kept": "yes"})
	// Firebase counts sessions in whole seconds. Start in a later one than the login.
	time.Sleep(1100 * time.Millisecond)
	before := m.documents(t, ownerUID)
	generation := m.generation(t)
	// The old login is closed before its rows move, and deleted at the end.
	started := time.Now()
	m.during(accountmove.StepLockedOut, func() error {
		old, err := m.auth.GetUser(m.ctx, ownerUID)
		if err != nil || !old.Disabled || old.TokensValidAfterMillis < started.Truncate(time.Second).UnixMilli() {
			t.Errorf("old login = %+v, %v", old, err)
		}
		return nil
	})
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
	if record.Activities != 1 || record.DeletionFences != 1 || record.Backup != m.approval.Backup || record.PostgresTarget != m.approval.PostgresTarget {
		t.Errorf("record = %+v", record)
	}

	// Only the email login opens the account now.
	account := after["account"]
	email := auth.Session{UID: movedUID, Provider: "password", Email: movedEmail, EmailVerified: true}
	if account["kept"] != "yes" {
		t.Errorf("account = %v", account)
	}
	if allowed, err := email.Check(account, false); err != nil || !allowed {
		t.Errorf("email session = %t, %v", allowed, err)
	}
	if _, err := (auth.Session{UID: movedUID, Provider: "custom"}).Check(account, true); !errors.Is(err, auth.ErrSignInRetired) {
		t.Errorf("Strava session error = %v", err)
	}

	// Running it again recognizes the finished move and changes nothing.
	if again := m.mustMove(t); again.MigrationID != record.MigrationID {
		t.Errorf("second run = %+v, want %+v", again, record)
	}
	if got := m.documents(t, movedUID); !reflect.DeepEqual(got, after) {
		t.Errorf("second run changed documents: %v", got)
	}
}

// The registry's own verifier accepts the move.
func TestMoveSatisfiesTheVerifier(t *testing.T) {
	m := newMovingAccount(t)
	m.mustMove(t)
	m.manifest.UIDs, m.manifest.Moved = nil, map[string]string{movedUID: ownerUID}
	m.mustRun(t, modeVerify, &m.manifest)
}

func TestMoveContinuesAfterAnInterruption(t *testing.T) {
	for _, step := range []accountmove.Step{accountmove.StepRecorded, accountmove.StepSwitched, accountmove.StepLockedOut, accountmove.StepRowsMoved, accountmove.StepVerified} {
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

// Losing the connection right after a commit leaves the rows moved and the step unsaved.
// The new account may already have gained an activity.
func TestMoveContinuesAfterAnUnrecordedCommit(t *testing.T) {
	m := newMovingAccount(t)
	m.stopAfter(t, accountmove.StepLockedOut)
	m.exec(t, moveByHand+newActivity)
	record, err := m.move(t)
	if err != nil {
		t.Fatal(err)
	}
	m.requireFinished(t, record)
	if old, moved := m.rows(t, ownerUID), m.rows(t, movedUID); old != 0 || moved != 4 {
		t.Fatalf("rows = %d old, %d new", old, moved)
	}
}

const newActivity = `; INSERT INTO desirelines.activities VALUES(7,'` + movedUID + `');
 INSERT INTO desirelines.activity_external_ids VALUES(7,'strava','123')`

const moveByHand = `UPDATE desirelines.activities SET user_id='` + movedUID + `';
 UPDATE desirelines.activity_deletion_fences SET user_id='` + movedUID + `';
 UPDATE desirelines.activity_connection_generations SET user_id='` + movedUID + `'`

// A finished step is checked again, because later steps build on it.
func TestMoveChecksMovedRows(t *testing.T) {
	for name, tc := range map[string]struct{ change, problem string }{
		"moved back":   {"UPDATE desirelines.activities SET user_id='123'; UPDATE desirelines.activity_deletion_fences SET user_id='123'; UPDATE desirelines.activity_connection_generations SET user_id='123'", "still names the old UID"},
		"rows lost":    {"DELETE FROM desirelines.activity_external_ids; DELETE FROM desirelines.activities; DELETE FROM desirelines.activity_deletion_fences", "only 0 activities and 0 deletion fences"},
		"old activity": {"INSERT INTO desirelines.activities VALUES(7,'123')", "rows under the old UID again"},
		"not enforced": {"UPDATE desirelines.activity_connection_write_policy SET enforce_generation=FALSE", "isn't enforcing"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			m.stopAfter(t, accountmove.StepRowsMoved)
			m.exec(t, tc.change)
			old := m.rows(t, ownerUID)
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			if m.rows(t, ownerUID) != old {
				t.Error("a check changed rows")
			}
		})
	}
}

// The last check covers every store. Until it passes, the old login and the record stay.
func TestMoveKeepsTheOldLoginUntilEverythingIsClean(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
	}{
		"delivering": {func(_ *testing.T, m *movingAccount) { m.mover.Operations = fakeOperations{"still delivering"} }, "still delivering"},
		// Its parent document doesn't exist, so the switch can't see it.
		"nested old document": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(ownerUID).Collection("config").Doc("v2").Collection("nested").Doc("x"), map[string]any{})
		}, "orphan Firestore user paths"},
		"old admission": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Doc("allowlist/"+ownerUID), map[string]any{})
		}, "admission left from before the move"},
		"no profile": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.user(movedUID).Collection("private").Doc("profile"))
		}, "the new account has no Strava profile"},
		"activity of another athlete": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.exec(t, "UPDATE desirelines.activity_external_ids SET external_owner_id='999'")
		}, "persisted owner/source conflicts"},
		"another migration": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.update(t, m.lookup(), "bootstrap_id", "other")
			m.update(t, m.user(movedUID).Collection("connections").Doc("strava"), "bootstrap_id", "other")
		}, "doesn't list this account as moved"},
		"another account's old login": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			connection := m.read(t, m.lookup())
			connection["uid"], connection["subject"] = "anotherMovedUID", "999"
			m.set(t, m.db.Doc("provider_accounts/strava:999"), connection)
			m.set(t, m.user("anotherMovedUID").Collection("connections").Doc("strava"), connection)
			deleteAuthUser(m.ctx, t, m.auth, "999")
			t.Cleanup(func() { deleteAuthUser(context.Background(), t, m.auth, "999") })
			if _, err := m.auth.CreateUser(m.ctx, (&firebaseauth.UserToCreate{}).UID("999")); err != nil {
				t.Fatal(err)
			}
		}, "999: login left from before the move"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			m.during(accountmove.StepRowsMoved, func() error { tc.change(t, m); return nil })
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			if user, err := m.auth.GetUser(m.ctx, ownerUID); err != nil || !user.Disabled {
				t.Errorf("old login = %+v, %v", user, err)
			}
			if step := m.read(t, m.migration())["step"]; step != "rows_moved" {
				t.Errorf("step = %v", step)
			}
		})
	}
}

func TestMoveCleansUpAfterItsLastCheck(t *testing.T) {
	t.Run("old login deleted but not recorded", func(t *testing.T) {
		m := newMovingAccount(t)
		m.stopAfter(t, accountmove.StepVerified)
		deleteAuthUser(m.ctx, t, m.auth, ownerUID)
		m.mustMove(t)
	})
	// Nothing else would ever remove the old login or the record.
	t.Run("account deleted since", func(t *testing.T) {
		m := newMovingAccount(t)
		m.stopAfter(t, accountmove.StepVerified)
		m.delete(t, m.user(movedUID))
		m.delete(t, m.lookup())
		deleteAuthUser(m.ctx, t, m.auth, movedUID)
		record, err := m.move(t)
		if err != nil {
			t.Fatal(err)
		}
		m.requireFinished(t, record)
	})
	t.Run("old login enabled again", func(t *testing.T) {
		m := newMovingAccount(t)
		m.stopAfter(t, accountmove.StepVerified)
		if _, err := m.auth.UpdateUser(m.ctx, ownerUID, (&firebaseauth.UserToUpdate{}).Disabled(false)); err != nil {
			t.Fatal(err)
		}
		_, err := m.move(t)
		requireErrorContains(t, err, "enabled again")
		if _, err = m.auth.GetUser(m.ctx, ownerUID); err != nil {
			t.Errorf("deleted a login in use: %v", err)
		}
	})
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
		gone    bool
	}{
		"record replaced": {func(t *testing.T, m *movingAccount) { t.Helper(); m.update(t, m.migration(), "migration_id", "other") }, "another run changed this move's record", false},
		"record rewound":  {func(t *testing.T, m *movingAccount) { t.Helper(); m.update(t, m.migration(), "step", "rows_moved") }, "another run changed this move's record", false},
		"record deleted":  {func(t *testing.T, m *movingAccount) { t.Helper(); m.delete(t, m.migration()) }, "read move record", true},
		"wrong email":     {func(_ *testing.T, m *movingAccount) { m.approval.Email = "other@example.test" }, "another email address", false},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			if name == "wrong email" { // Only a resumed run can bring another address.
				m.stopAfter(t, accountmove.StepVerified)
				tc.change(t, m)
			} else {
				m.during(accountmove.StepVerified, func() error { tc.change(t, m); return nil })
			}
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			if (m.read(t, m.migration()) == nil) != tc.gone {
				t.Error("deleted a record that isn't this run's")
			}
			if _, err = m.auth.GetUser(m.ctx, ownerUID); err != nil {
				t.Errorf("deleted the old login: %v", err)
			}
		})
	}
}

// Without its record, a move is finished only if every check agrees.
func TestMoveRecognizesOnlyAFinishedMove(t *testing.T) {
	t.Run("after new activities", func(t *testing.T) {
		m := newMovingAccount(t)
		m.mustMove(t)
		m.exec(t, newActivity[1:])
		// Deliveries have resumed by now.
		m.mover.Operations = fakeOperations{"still delivering"}
		record, err := m.move(t)
		if err != nil {
			t.Fatal(err)
		}
		m.requireFinished(t, record)
	})
	// An account that connected Strava itself never moved.
	t.Run("connected by its owner", func(t *testing.T) {
		m := newMovingAccount(t)
		m.mustMove(t)
		for _, ref := range []*firestore.DocumentRef{m.lookup(), m.user(movedUID).Collection("connections").Doc("strava")} {
			m.update(t, ref, "provenance", "oauth")
			m.update(t, ref, "bootstrap_id", "")
		}
		_, err := m.move(t)
		requireErrorContains(t, err, "the Strava connection does not belong to the old account")
		if strings.Contains(err.Error(), "the account has moved") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("wrong email", func(t *testing.T) {
		m := newMovingAccount(t)
		m.mustMove(t)
		m.approval.Email = "other@example.test"
		_, err := m.move(t)
		requireErrorContains(t, err, "another email address")
	})
	for step, problem := range map[accountmove.Step]string{
		accountmove.StepLockedOut: "activities and 1 deletion fences to move",
		accountmove.StepRowsMoved: "login left from before the move",
	} {
		t.Run("record lost after "+string(step), func(t *testing.T) {
			m := newMovingAccount(t)
			m.stopAfter(t, step)
			m.delete(t, m.migration())
			_, err := m.move(t)
			requireErrorContains(t, err, "its move record is gone")
			requireErrorContains(t, err, problem)
			if _, err = m.auth.GetUser(m.ctx, ownerUID); err != nil {
				t.Errorf("old login: %v", err)
			}
		})
	}
}

// A backup branch has the same rows, so moving those would look like success.
// The switch can't be undone, so PostgreSQL is checked once more right before it.
func TestMoveRechecksPostgresBeforeTheSwitch(t *testing.T) {
	for name, tc := range map[string]struct{ change, problem string }{
		"not enforced":    {"UPDATE desirelines.activity_connection_write_policy SET enforce_generation=FALSE", "isn't enforcing"},
		"new account":     {"INSERT INTO desirelines.activities VALUES(7,'" + movedUID + "')", "already has rows for the new UID"},
		"connection gone": {"DELETE FROM desirelines.activity_connection_generations", "connection row is missing or differs"},
		"activity gone":   {"DELETE FROM desirelines.activity_external_ids; DELETE FROM desirelines.activities", "rows changed during the checks"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			before := m.documents(t, ownerUID)
			m.during(accountmove.StepRecorded, func() error { m.exec(t, tc.change); return nil })
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			m.requireNotMoved(t, before)
		})
	}
}

func TestMoveRefusesAnUnconfirmedDatabase(t *testing.T) {
	m := newMovingAccount(t)
	live, backup := m.mover.PostgresURL, *m.postgresURL
	backup.Host = "127.0.0.1:" + backup.Port()
	before := m.documents(t, ownerUID)
	m.mover.PostgresURL = backup.String()
	_, err := m.move(t)
	requireErrorContains(t, err, "isn't the one confirmed")
	m.requireNotMoved(t, before)

	m.mover.PostgresURL = live
	m.stopAfter(t, accountmove.StepLockedOut)
	// Confirming the backup part-way doesn't help either.
	m.mover.PostgresURL = backup.String()
	m.approval.PostgresTarget = "127.0.0.1:" + backup.Port() + "/" + backup.Path[1:]
	_, err = m.move(t)
	requireErrorContains(t, err, "another old login, backup or database")
	m.requirePersistedOwnerUnchanged(t)
}

// PostgreSQL can't join the transaction that saves the step, so a replaced record must
// stop the move before any row changes.
func TestMoveRowsNeedsItsOwnRecord(t *testing.T) {
	m := newMovingAccount(t)
	m.stopAfter(t, accountmove.StepLockedOut)
	m.mover.Operations = runningFunc(func() { m.update(t, m.db.Doc("uid_migrations/"+movedUID), "migration_id", "other") })
	_, err := m.move(t)
	requireErrorContains(t, err, "another run changed this move's record")
	m.requirePersistedOwnerUnchanged(t)
}

type runningFunc func()

func (runningFunc) Problems(context.Context, string) ([]string, error)  { return nil, nil }
func (f runningFunc) Running(context.Context, string) ([]string, error) { f(); return nil, nil }

// Messages that arrive after the switch name the new UID and wait for delivery.
func TestMoveContinuesWithMessagesWaiting(t *testing.T) {
	m := newMovingAccount(t)
	m.during(accountmove.StepSwitched, func() error { m.mover.Operations = queued{}; return nil })
	m.mustMove(t)
}

type queued struct{}

func (queued) Problems(context.Context, string) ([]string, error) {
	return []string{"a full queue"}, nil
}
func (queued) Running(context.Context, string) ([]string, error) { return nil, nil }

func TestMoveRefusesUnexpectedRows(t *testing.T) {
	const badConnection = "connection row isn't the one"
	sql := func(statement string) func(*testing.T, *movingAccount) {
		return func(t *testing.T, m *movingAccount) { t.Helper(); m.exec(t, statement) }
	}
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
	}{
		"late activity":      {sql("INSERT INTO desirelines.activities VALUES(7,'123')"), "has 2 activities and 1 deletion fences"},
		"new activity":       {sql("INSERT INTO desirelines.activities VALUES(7,'" + movedUID + "')"), "already has rows for the new UID"},
		"activity gone":      {sql("DELETE FROM desirelines.activities"), "has 0 activities and 1 deletion fences"},
		"late fence":         {sql("INSERT INTO desirelines.activity_deletion_fences VALUES('strava','7','123','123')"), "has 1 activities and 2 deletion fences"},
		"no connection":      {sql("DELETE FROM desirelines.activity_connection_generations"), badConnection},
		"other owner":        {sql("UPDATE desirelines.activity_connection_generations SET user_id='other'"), badConnection},
		"other generation":   {sql("UPDATE desirelines.activity_connection_generations SET generation='other'"), badConnection},
		"other athlete":      {sql("UPDATE desirelines.activity_connection_generations SET external_owner_id='999'"), badConnection},
		"other provider":     {sql("UPDATE desirelines.activity_connection_generations SET source='other'"), badConnection},
		"another connection": {sql("INSERT INTO desirelines.activity_connection_generations VALUES('other','5','123','x')"), badConnection},
		"not enforced":       {sql("UPDATE desirelines.activity_connection_write_policy SET enforce_generation=FALSE"), "isn't enforcing"},
		"delivering":         {func(_ *testing.T, m *movingAccount) { m.mover.Operations = fakeOperations{"still delivering"} }, "still delivering"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			var old, moved int
			m.during(accountmove.StepLockedOut, func() error {
				tc.change(t, m)
				old, moved = m.rows(t, ownerUID), m.rows(t, movedUID)
				return nil
			})
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			if m.rows(t, ownerUID) != old || m.rows(t, movedUID) != moved {
				t.Error("a refused step changed rows")
			}
			if step := m.read(t, m.db.Doc("uid_migrations/"+movedUID))["step"]; step != "locked_out" {
				t.Errorf("step = %v", step)
			}
		})
	}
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
		}, "it has documents"},
		"extra settings": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(ownerUID).Collection("config").Doc("v2"), map[string]any{})
		}, "unexpected document, config/v2"},
		"profile removed": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.user(ownerUID).Collection("private").Doc("profile"))
		}, "no Strava profile"},
		"profile of another athlete": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(ownerUID).Collection("private").Doc("profile"), map[string]any{"strava_athlete_id": int64(999)})
		}, "another athlete"},
		"new settings where the old has none": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.user(ownerUID).Collection("config").Doc("v1"))
			m.set(t, m.user(movedUID).Collection("config").Doc("v1"), map[string]any{})
		}, "it has documents"},
		"new email invited": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Doc("invitations/"+invitation.DocumentID(movedEmail)), map[string]any{"status": invitation.Pending})
		}, "revoke it first"},
		"new login disabled": {func(_ *testing.T, m *movingAccount) { m.login.Disabled = true }, "must be enabled"},
		"new email changed":  {func(_ *testing.T, m *movingAccount) { m.login.Email = "other@example.test" }, "email address changed"},
		"old login disabled": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			if _, err := m.auth.UpdateUser(m.ctx, ownerUID, (&firebaseauth.UserToUpdate{}).Disabled(true)); err != nil {
				t.Fatal(err)
			}
		}, "already disabled"},
		"activity deleted": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.exec(t, "DELETE FROM desirelines.activities")
		}, "rows changed during the checks"},
		"old admission removed": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.delete(t, m.db.Collection("allowlist").Doc(ownerUID))
		}, "isn't admitted"},
		"record replaced": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.update(t, m.db.Doc("uid_migrations/"+movedUID), "migration_id", "other")
		}, "another run changed this move's record"},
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
			if old := m.documents(t, ownerUID); !reflect.DeepEqual(old, before) {
				t.Fatalf("old account changed: %v, was %v", old, before)
			}
		})
	}
}

// A deletion can run between the switch and the lock-out. The move stops, and never
// restores a login.
func TestMoveStopsIfTheSwitchedAccountChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
	}{
		"connection deleted": {func(t *testing.T, m *movingAccount) {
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
		"disconnect unfinished before the switch": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.db.Doc("deauthorization_cleanup_pending/"+ownerUID), map[string]any{})
		}, "cleanup is unfinished"},
		"old account document back": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(ownerUID), map[string]any{})
		}, "came back"},
		"old settings back": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.set(t, m.user(ownerUID).Collection("config").Doc("v1"), map[string]any{})
		}, "came back"},
		"Strava sign-in back on": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.update(t, m.user(movedUID), "bridge_retired_at", nil)
		}, "isn't active, admitted"},
		"sign-in address changed": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.update(t, m.user(movedUID), "sign_in_email", "other@example.test")
		}, "isn't active, admitted"},
		"another migration": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			m.update(t, m.lookup(), "bootstrap_id", "other")
			m.update(t, m.user(movedUID).Collection("connections").Doc("strava"), "bootstrap_id", "other")
		}, "isn't the one that this move switched"},
		"connected to another login": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			connection := m.read(t, m.lookup())
			connection["uid"] = "other"
			m.set(t, m.lookup(), connection)
			m.set(t, m.user("other").Collection("connections").Doc("strava"), connection)
		}, "isn't the one that this move switched"},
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

func TestMoveNeedsTheRightEmailAndReadiness(t *testing.T) {
	m := newMovingAccount(t)
	before := m.documents(t, ownerUID)
	_, err := m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}, accountmove.Approval{Email: "other@example.test", Backup: "b", Paused: true, PostgresTarget: m.approval.PostgresTarget})
	requireErrorContains(t, err, "another email address")
	m.mover.Operations = fakeOperations{"still delivering"}
	_, err = m.move(t)
	requireErrorContains(t, err, "still delivering")
	m.requireNotMoved(t, before)
	if record := m.read(t, m.db.Doc("uid_migrations/"+movedUID)); record != nil {
		t.Fatalf("a refused move was recorded: %v", record)
	}
}

func TestMoveRefusesAChangedPairOrBackup(t *testing.T) {
	m := newMovingAccount(t)
	m.stopAfter(t, accountmove.StepSwitched)
	_, err := m.mover.Move(m.ctx, accountmove.Pair{OldUID: "999", NewUID: movedUID}, m.approval)
	requireErrorContains(t, err, "another old login, backup or database")
	_, err = m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}, accountmove.Approval{Email: movedEmail, Backup: "other", Paused: true, PostgresTarget: m.approval.PostgresTarget})
	requireErrorContains(t, err, "another old login, backup or database")
	_, err = m.mover.Move(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: "anotherNewUID"}, m.approval)
	requireErrorContains(t, err, "another move is unfinished")
	m.update(t, m.migration(), "new_uid", "other")
	_, err = m.move(t)
	requireErrorContains(t, err, "another old login, backup or database")
}

// An athlete who disconnects after the switch loses their Strava tokens at once. The
// old login still has to close. The queued deletion finishes after PostgreSQL moves.
func TestMoveLocksOutAfterALateDisconnect(t *testing.T) {
	m := newMovingAccount(t)
	m.stopAfter(t, accountmove.StepSwitched)
	m.delete(t, m.user(movedUID).Collection("private").Doc("strava_tokens"))
	m.mustMove(t)
}

// A change during the slow checks must not leave a record behind.
func TestMoveRechecksBeforeRecording(t *testing.T) {
	m := newMovingAccount(t)
	m.mover.Operations = operationsFunc(func() { m.delete(t, m.credentials) })
	_, err := m.move(t)
	requireErrorContains(t, err, "may have just disconnected")
	if record := m.read(t, m.db.Doc("uid_migrations/"+movedUID)); record != nil {
		t.Fatalf("recorded: %v", record)
	}
}

type operationsFunc func()

func (f operationsFunc) Problems(context.Context, string) ([]string, error) { f(); return nil, nil }
func (f operationsFunc) Running(context.Context, string) ([]string, error)  { return nil, nil }

// A finished step is checked again, because later steps build on it.
func TestMoveChecksAFinishedLockOut(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movingAccount)
		problem string
	}{
		"old login enabled": {func(t *testing.T, m *movingAccount) {
			t.Helper()
			if _, err := m.auth.UpdateUser(m.ctx, ownerUID, (&firebaseauth.UserToUpdate{}).Disabled(false)); err != nil {
				t.Fatal(err)
			}
		}, "enabled again"},
		"new login disabled": {func(_ *testing.T, m *movingAccount) { m.login.Disabled = true }, "must be enabled"},
		"new email changed":  {func(_ *testing.T, m *movingAccount) { m.login.Email = "other@example.test" }, "another email address"},
		"connection deleted": {func(t *testing.T, m *movingAccount) { t.Helper(); m.delete(t, m.lookup()) }, "no matching active Strava connection"},
		"exception in prod": {func(_ *testing.T, m *movingAccount) {
			m.mover.AllowMissingGrant, m.mover.Project = true, "example-prod"
		}, "only in a dev project"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovingAccount(t)
			m.stopAfter(t, accountmove.StepLockedOut)
			tc.change(t, m)
			_, err := m.move(t)
			requireErrorContains(t, err, tc.problem)
			m.requirePersistedOwnerUnchanged(t)
		})
	}
}

// Another run can advance the record while this one disables the login.
func TestLockOutKeepsANewerRecord(t *testing.T) {
	m := newMovingAccount(t)
	m.stopAfter(t, accountmove.StepSwitched)
	record := m.db.Doc("uid_migrations/" + movedUID)
	// The login is the last thing read before the lock-out begins.
	m.onLogin = func() { m.update(t, record, "step", "rows_moved") }
	_, err := m.move(t)
	requireErrorContains(t, err, "another run changed this move's record")
	if step := m.read(t, record)["step"]; step != "rows_moved" {
		t.Fatalf("step = %v", step)
	}
}

func TestMoveWithoutSettings(t *testing.T) {
	m := newMovingAccount(t)
	m.delete(t, m.user(ownerUID).Collection("config").Doc("v1"))
	m.mustMove(t)
	if settings := m.read(t, m.user(movedUID).Collection("config").Doc("v1")); settings != nil {
		t.Fatalf("settings = %v", settings)
	}
}

// Dev's account never had a Strava grant.
func TestMoveWithoutAGrantInDev(t *testing.T) {
	m := newMovingAccount(t)
	m.delete(t, m.credentials)
	m.delete(t, m.user(ownerUID).Collection("private").Doc("profile"))
	m.mover.AllowMissingGrant, m.mover.Project = true, "example-dev"
	// Half a grant is damage, even in dev.
	m.during(accountmove.StepRecorded, func() error {
		m.set(t, m.user(ownerUID).Collection("private").Doc("profile"), map[string]any{"strava_athlete_id": int64(123)})
		return nil
	})
	_, err := m.move(t)
	requireErrorContains(t, err, "profile but no tokens")
	m.delete(t, m.user(ownerUID).Collection("private").Doc("profile"))
	m.mustMove(t)
	if after := m.documents(t, movedUID); len(after) != 4 { // Account, admission, settings, connection.
		t.Fatalf("documents = %v", after)
	}
}
