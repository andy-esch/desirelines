//go:build integration

package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountmove"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
)

type fakeOperations []string

func (f fakeOperations) Problems(context.Context, string) ([]string, error) { return f, nil }
func (f fakeOperations) Running(context.Context, string) ([]string, error)  { return f, nil }

// movableAccount is a sealed legacy account that is ready to move to movedUID.
type movableAccount struct {
	*movedRegistry // For its helpers. This account hasn't moved.
	login          invitation.Login
	onLogin        func() // Runs while the check is under way.
	checker        accountmove.Checker
}

func (m *movableAccount) Login(context.Context, string) (*invitation.Login, error) {
	if m.onLogin != nil {
		m.onLogin()
	}
	return &m.login, nil
}

// addMoveSchema adds the parts of the schema that only a move uses.
func addMoveSchema(t *testing.T, r *registry) {
	t.Helper()
	r.exec(t, `CREATE TABLE IF NOT EXISTS desirelines.activity_connection_write_policy(singleton BOOLEAN DEFAULT TRUE, enforce_generation BOOLEAN);
 TRUNCATE desirelines.activity_connection_write_policy;
 INSERT INTO desirelines.activity_connection_write_policy VALUES(TRUE, TRUE);
 CREATE OR REPLACE FUNCTION desirelines.lock_activity_connection(text,text,boolean) RETURNS void LANGUAGE plpgsql AS
  'BEGIN IF current_setting(''transaction_isolation'') <> ''read committed'' THEN RAISE ''needs read committed''; END IF; END'`)
}

func newMovableAccount(t *testing.T) *movableAccount {
	t.Helper()
	m := &movableAccount{
		movedRegistry: &movedRegistry{newAppliedRegistry(t), localAuthClient(t)},
		login:         invitation.Login{Email: movedEmail, EmailVerified: true, UsedEmailLink: true, Providers: []string{"password"}},
	}
	m.mustRun(t, modeSeal, nil)
	m.set(t, m.credentials, map[string]any{"access_token": tokenCanary, "expires_at": time.Now().Add(2 * time.Hour).Unix()})
	m.set(t, m.db.Doc("identity_migration/independent_accounts"), map[string]any{"invitations": false, "enrollment": true, "connections": false})
	addMoveSchema(t, m.registry)
	m.exec(t, `INSERT INTO desirelines.activity_deletion_fences VALUES('strava','9','123','123');
 INSERT INTO desirelines.activity_connection_generations VALUES('strava','123','123','`+m.generation(t)+`')`)
	m.checker = accountmove.Checker{
		Auth: m.auth, Logins: m, Firestore: m.db, PostgresURL: m.postgresURL.String(), Operations: fakeOperations{},
		Project: testProject, Database: m.manifest.Database,
	}
	return m
}

func (m *movableAccount) check(t *testing.T) accountmove.Report {
	t.Helper()
	report, err := m.checker.Check(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestMoveCheckAcceptsAReadyAccount(t *testing.T) {
	m := newMovableAccount(t)
	report := m.check(t)
	if !report.Ready || len(report.Problems) != 0 {
		t.Fatalf("problems = %q", report.Problems)
	}
	if report.Rows != (accountmove.Rows{Activities: 1, DeletionFences: 1}) || report.Generation != m.generation(t) || report.NewLoginEmail != movedEmail {
		t.Fatalf("report = %+v", report)
	}
	encoded, err := json.Marshal(report)
	if err != nil || strings.Contains(string(encoded), tokenCanary) {
		t.Fatalf("report leaked a credential: %v", err)
	}
	// Checking twice gives the same answer, because checking changes nothing.
	if again := m.check(t); !again.Ready || again.Generation != report.Generation {
		t.Fatalf("second check = %+v", again)
	}
	m.requirePersistedOwnerUnchanged(t)
}

func TestMoveCheckNamesEachProblem(t *testing.T) {
	doc := func(path string, data map[string]any) func(*testing.T, *movableAccount) {
		return func(t *testing.T, m *movableAccount) { t.Helper(); m.set(t, m.db.Doc(path), data) }
	}
	sql := func(statement string) func(*testing.T, *movableAccount) {
		return func(t *testing.T, m *movableAccount) { t.Helper(); m.exec(t, statement) }
	}
	login := func(change func(*invitation.Login)) func(*testing.T, *movableAccount) {
		return func(_ *testing.T, m *movableAccount) { change(&m.login) }
	}
	const (
		notEmpty = "new account must be empty"
		newRows  = "already has rows for the new UID"
		binding  = "connection row is missing or differs"
		emailed  = "signed in with an emailed link"
		badOld   = "can't sign in with Strava"
	)
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movableAccount)
		problem string
	}{
		"new login unverified":     {login(func(l *invitation.Login) { l.EmailVerified = false }), emailed},
		"new login disabled":       {login(func(l *invitation.Login) { l.Disabled = true }), emailed},
		"new login never used":     {login(func(l *invitation.Login) { l.UsedEmailLink = false }), emailed},
		"new login had a password": {login(func(l *invitation.Login) { l.EverHadPassword = true }), "has had a password"},
		"new login uses Google":    {login(func(l *invitation.Login) { l.Providers = []string{"google.com"} }), "must use only email"},

		"new login has no provider": {login(func(l *invitation.Login) { l.Providers = nil }), "must use only email"},
		"new login has no email":    {login(func(l *invitation.Login) { l.Email = "" }), emailed},

		"new account admitted":       {doc("allowlist/"+movedUID, map[string]any{}), notEmpty},
		"new account exists":         {doc("users/"+movedUID, map[string]any{"state": "active"}), notEmpty},
		"new account has settings":   {doc("users/"+movedUID+"/config/v1", map[string]any{}), notEmpty},
		"new account was invited":    {doc("invitations/x", map[string]any{"claimed_uid": movedUID}), notEmpty},
		"new email invited":          {doc("invitations/"+invitation.DocumentID(movedEmail), map[string]any{"status": invitation.Pending}), "revoke it first"},
		"new email claimed":          {doc("invitations/"+invitation.DocumentID(movedEmail), map[string]any{"status": invitation.Claimed, "claimed_uid": "other"}), "revoke it first"},
		"new account connected":      {sql("INSERT INTO desirelines.activity_connection_generations VALUES('strava','999','" + movedUID + "','2020-01-01T00:00:00Z')"), newRows},
		"new account has activities": {sql("INSERT INTO desirelines.activities VALUES(2,'" + movedUID + "')"), newRows},
		"new account has a fence":    {sql("INSERT INTO desirelines.activity_deletion_fences VALUES('strava','8','" + movedUID + "','999')"), newRows},

		"old account being deleted": {doc("users/"+ownerUID, map[string]any{"state": "deleting"}), badOld},
		"old sign-in retired":       {doc("users/"+ownerUID, map[string]any{"state": "active", "bridge_retired_at": time.Now()}), badOld},
		"old account malformed":     {doc("users/"+ownerUID, map[string]any{"state": "active"}), badOld},
		"old account has an email":  {doc("users/"+ownerUID, map[string]any{"state": "active", "bridge_retired_at": nil, "sign_in_email": movedEmail}), badOld},
		"old account has more data": {doc("users/"+ownerUID+"/config/v2", map[string]any{}), "unexpected document, config/v2"},
		"unknown collection":        {doc("users/"+ownerUID+"/other/x", map[string]any{}), "unexpected collection, other"},
		"new unknown collection":    {doc("users/"+movedUID+"/other/x", map[string]any{}), "unexpected collection, other"},
		"registry not frozen":       {doc("identity_migration/legacy_admissions", map[string]any{"frozen": false, "rollback_allowed": false}), "frozen and sealed"},
		"registry not sealed":       {doc("identity_migration/legacy_admissions", map[string]any{"frozen": true, "rollback_allowed": true}), "frozen and sealed"},
		"new disconnect unfinished": {doc("deauthorization_cleanup_pending/"+movedUID, map[string]any{}), "cleanup is unfinished"},
		"disconnect unfinished":     {doc("deauthorization_cleanup_pending/"+ownerUID, map[string]any{}), "cleanup is unfinished"},
		"enrollment gate off":       {doc("identity_migration/independent_accounts", map[string]any{"enrollment": false}), "enrollment gate is off"},
		"enrollment gate missing": {func(t *testing.T, m *movableAccount) {
			t.Helper()
			m.delete(t, m.db.Doc("identity_migration/independent_accounts"))
		}, "enrollment gate is off"},
		"enrollment gate not a bool": {doc("identity_migration/independent_accounts", map[string]any{"enrollment": "true"}), "enrollment gate is off"},
		"old login disabled": {func(t *testing.T, m *movableAccount) {
			t.Helper()
			if _, err := m.auth.UpdateUser(m.ctx, ownerUID, (&firebaseauth.UserToUpdate{}).Disabled(true)); err != nil {
				t.Fatal(err)
			}
		}, "old login is not an active"},
		"half a connection": {func(t *testing.T, m *movableAccount) {
			t.Helper()
			m.delete(t, m.user(ownerUID).Collection("connections").Doc("strava"))
		}, "no matching active Strava connection"},
		"disconnected": {func(t *testing.T, m *movableAccount) {
			t.Helper()
			m.delete(t, m.user(ownerUID).Collection("connections").Doc("strava"))
			m.delete(t, m.lookup())
		}, "no matching active Strava connection"},

		"token about to expire": {func(t *testing.T, m *movableAccount) {
			t.Helper()
			m.set(t, m.credentials, map[string]any{"expires_at": time.Now().Add(30 * time.Minute).Unix()})
		}, "token expires within an hour"},
		"token expiry missing":    {func(t *testing.T, m *movableAccount) { t.Helper(); m.set(t, m.credentials, map[string]any{}) }, "token expires within an hour"},
		"another move unfinished": {doc("uid_migrations/other", map[string]any{"old_uid": ownerUID, "step": "recorded"}), "another move is unfinished"},
		"move past its check":     {doc("uid_migrations/"+movedUID, map[string]any{"old_uid": ownerUID, "step": "switched"}), "already reached step switched; run it again"},
		"move of another account": {doc("uid_migrations/"+movedUID, map[string]any{"old_uid": "999", "step": "recorded"}), "another move is unfinished"},
		"disconnected mid-check": {func(t *testing.T, m *movableAccount) {
			t.Helper()
			m.onLogin = func() { m.delete(t, m.credentials) }
		}, "may have just disconnected"},
		"no Strava token": {func(t *testing.T, m *movableAccount) { t.Helper(); m.delete(t, m.credentials) }, "old account has no strava_tokens"},

		"connection row missing":      {sql("DELETE FROM desirelines.activity_connection_generations"), binding},
		"connection row differs":      {sql("UPDATE desirelines.activity_connection_generations SET generation='2020-01-01T00:00:00Z'"), binding},
		"generations not enforced":    {sql("UPDATE desirelines.activity_connection_write_policy SET enforce_generation=FALSE"), "isn't enforcing"},
		"write policy missing":        {sql("TRUNCATE desirelines.activity_connection_write_policy"), "isn't enforcing"},
		"another athlete's activity":  {sql("UPDATE desirelines.activity_external_ids SET external_owner_id='999'"), "persisted owner/source conflicts"},
		"deliveries, jobs or deploys": {func(_ *testing.T, m *movableAccount) { m.checker.Operations = fakeOperations{"still delivering"} }, "still delivering"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMovableAccount(t)
			tc.change(t, m)
			report := m.check(t)
			if report.Ready || !slices.ContainsFunc(report.Problems, func(p string) bool { return strings.Contains(p, tc.problem) }) {
				t.Fatalf("ready = %t, problems = %q", report.Ready, report.Problems)
			}
		})
	}
}

func TestMoveCheckRefusesAnAccountThatMoved(t *testing.T) {
	r := newMovedRegistry(t)
	addMoveSchema(t, r.registry)
	m := &movableAccount{movedRegistry: r}
	m.checker = accountmove.Checker{
		Auth: r.auth, Logins: m, Firestore: r.db, PostgresURL: r.postgresURL.String(), Operations: fakeOperations{},
		Project: testProject, Database: r.manifest.Database,
	}
	if report := m.check(t); report.Ready || !slices.Contains(report.Problems, "this account has already moved") {
		t.Fatalf("problems = %q", report.Problems)
	}
}

// A revoked invitation and a well-formed account document don't stop a move.
func TestMoveCheckAcceptsSettledRecords(t *testing.T) {
	m := newMovableAccount(t)
	m.set(t, m.db.Doc("users/"+ownerUID), map[string]any{"state": "active", "bridge_retired_at": nil})
	m.set(t, m.db.Doc("users/"+ownerUID+"/config/v1"), map[string]any{})
	m.set(t, m.db.Doc("invitations/"+invitation.DocumentID(movedEmail)), map[string]any{"status": invitation.Revoked})
	if report := m.check(t); !report.Ready {
		t.Fatalf("problems = %q", report.Problems)
	}
}

// Dev's account never had a Strava grant.
func TestMoveCheckAcceptsAMissingGrantOnlyInDev(t *testing.T) {
	m := newMovableAccount(t)
	profile := m.user(ownerUID).Collection("private").Doc("profile")
	m.delete(t, profile)
	m.checker.AllowMissingGrant = true
	for _, project := range []string{testProject, "example-prod"} {
		m.checker.Project = project
		_, err := m.checker.Check(m.ctx, accountmove.Pair{OldUID: ownerUID, NewUID: movedUID})
		requireErrorContains(t, err, "only in a dev project")
	}
	m.checker.Project = "example-dev"
	// A token without a profile is damage, not a missing grant.
	if report := m.check(t); report.Ready {
		t.Fatal("accepted an account that lost only its profile")
	}
	m.delete(t, m.credentials)
	if report := m.check(t); !report.Ready {
		t.Fatalf("problems = %q", report.Problems)
	}
}

// The real login reader sees that this login has no sign-in method and never used an
// emailed link.
func TestMoveCheckPrintsTheReportWhenNotReady(t *testing.T) {
	m := newMovableAccount(t)
	deleteAuthUser(m.ctx, t, m.auth, movedUID)
	t.Cleanup(func() { deleteAuthUser(context.Background(), t, m.auth, movedUID) })
	if _, err := m.auth.CreateUser(m.ctx, (&firebaseauth.UserToCreate{}).UID(movedUID).Email(movedEmail).EmailVerified(true)); err != nil {
		t.Fatal(err)
	}
	m.output.Reset()
	config := options{project: testProject, database: m.manifest.Database, move: accountmove.Pair{OldUID: ownerUID, NewUID: movedUID}}
	requireErrorContains(t, moveCheck(m.ctx, &config, m.db, fakeOperations{}, &m.output), "problems found: 2")
	var report accountmove.Report
	if err := json.Unmarshal(m.output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Ready || len(report.Problems) != 2 || len(report.ConfirmByHand) != 4 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := (activityconnection.Store{Client: m.db}).Resolve(m.ctx, ownerUID); err != nil {
		t.Fatalf("connection changed: %v", err)
	}
}
