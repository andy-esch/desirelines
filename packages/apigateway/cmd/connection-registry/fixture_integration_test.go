//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	firebase "firebase.google.com/go/v4"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/firestoretest"
	"github.com/jackc/pgx/v5"
)

const (
	testProject = "demo-test-project"
	ownerUID    = "123"
	// A made-up value, seeded so tests can prove that the command never copies
	// or changes stored credentials.
	tokenCanary = "canary-never-export" //nolint:gosec // Synthetic value, not a credential.
)

// registry is one admitted legacy owner in a new Firestore database, the
// isolated registry_test PostgreSQL database and the Auth emulator.
//
// Tests share the PostgreSQL database and the Auth user, so they can't run in
// parallel. The t.Setenv calls in newRegistry enforce that.
type registry struct {
	ctx         context.Context
	db          *firestore.Client
	pg          *pgx.Conn
	postgresURL *url.URL
	profile     *firestore.DocumentRef
	credentials *firestore.DocumentRef
	manifest    connectionbootstrap.Manifest
	inventory   string
	output      bytes.Buffer
}

// newRegistry seeds the owner and reviews an inventory that covers them.
func newRegistry(t *testing.T) *registry {
	t.Helper()
	postgresURL := localPostgresURL(t)
	auth := localAuthClient(t)
	t.Setenv("POSTGRES_CONNECTION_STRING", postgresURL.String())
	database := newFirestoreDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)

	db := firestoretest.NewClient(t)
	documents := db.Collection("users").Doc(ownerUID).Collection("private")
	r := &registry{
		ctx: ctx, db: db, postgresURL: postgresURL, pg: seedPostgres(t, postgresURL),
		profile: documents.Doc("profile"), credentials: documents.Doc("strava_tokens"),
	}
	importLegacyUser(t, auth)
	r.set(t, r.db.Collection("allowlist").Doc(ownerUID), map[string]any{})
	r.seedPrivateDocuments(t)
	r.manifest = r.reviewInventory(t, database)
	return r
}

// newAppliedRegistry also freezes admissions and applies the manifest.
func newAppliedRegistry(t *testing.T) *registry {
	t.Helper()
	r := newRegistry(t)
	r.mustRun(t, modeFreeze, nil)
	r.mustRun(t, modeApply, &r.manifest)
	return r
}

// localPostgresURL refuses anything but a local registry_test database, because
// seeding truncates tables.
func localPostgresURL(t *testing.T) *url.URL {
	t.Helper()
	raw := os.Getenv("REGISTRY_TEST_POSTGRES_URL")
	if raw == "" {
		if os.Getenv("CI") == "true" {
			t.Fatal("REGISTRY_TEST_POSTGRES_URL required in CI")
		}
		t.Skip("isolated registry_test Postgres fixture required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1") || parsed.Path != "/registry_test" {
		t.Fatal("refusing non-local registry_test database")
	}
	return parsed
}

func localAuthClient(t *testing.T) *firebaseauth.Client {
	t.Helper()
	host := os.Getenv("FIREBASE_AUTH_EMULATOR_HOST")
	if !strings.HasPrefix(host, "127.0.0.1:") && !strings.HasPrefix(host, "localhost:") {
		t.Fatal("local Auth emulator required")
	}
	app, err := firebase.NewApp(t.Context(), &firebase.Config{ProjectID: testProject})
	if err != nil {
		t.Fatal(err)
	}
	client, err := app.Auth(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// newFirestoreDatabase gives each test its own database, so none sees another's
// migration state or ownership records.
func newFirestoreDatabase(t *testing.T) string {
	t.Helper()
	database := fmt.Sprintf("registry-%d", time.Now().UnixNano())
	t.Setenv("FIRESTORE_DATABASE", database)
	return database
}

func seedPostgres(t *testing.T, target *url.URL) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), target.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := conn.Close(context.Background()); closeErr != nil {
			t.Errorf("close Postgres: %v", closeErr)
		}
	})
	// Row security is reset in case an interrupted run left it on.
	if _, seedErr := conn.Exec(t.Context(), `CREATE SCHEMA IF NOT EXISTS desirelines;
 CREATE TABLE IF NOT EXISTS desirelines.activities(id BIGINT PRIMARY KEY,user_id TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS desirelines.activity_external_ids(activity_id BIGINT,source TEXT,external_owner_id TEXT);
 CREATE TABLE IF NOT EXISTS desirelines.activity_deletion_fences(source TEXT,external_id TEXT,user_id TEXT,external_owner_id TEXT);
 CREATE TABLE IF NOT EXISTS desirelines.activity_connection_generations(source TEXT,external_owner_id TEXT,user_id TEXT,generation TEXT);
 ALTER TABLE desirelines.activities DISABLE ROW LEVEL SECURITY;
 TRUNCATE desirelines.activities,desirelines.activity_external_ids,desirelines.activity_deletion_fences,desirelines.activity_connection_generations;
 INSERT INTO desirelines.activities VALUES(1,'123');
 INSERT INTO desirelines.activity_external_ids VALUES(1,'strava','123')`); seedErr != nil {
		t.Fatal(seedErr)
	}
	return conn
}

func deleteAuthUser(ctx context.Context, t *testing.T, auth *firebaseauth.Client, uid string) {
	t.Helper()
	if err := auth.DeleteUser(ctx, uid); err != nil && !firebaseauth.IsUserNotFound(err) {
		t.Errorf("delete Auth user %s: %v", uid, err)
	}
}

// importLegacyUser creates the kind of user that server-issued tokens make: one
// with no sign-in provider.
func importLegacyUser(t *testing.T, auth *firebaseauth.Client) {
	t.Helper()
	deleteAuthUser(t.Context(), t, auth, ownerUID)
	t.Cleanup(func() { deleteAuthUser(context.Background(), t, auth, ownerUID) })
	now := time.Now().UnixMilli()
	result, err := auth.ImportUsers(t.Context(), []*firebaseauth.UserToImport{
		(&firebaseauth.UserToImport{}).UID(ownerUID).Metadata(&firebaseauth.UserMetadata{CreationTimestamp: now, LastLogInTimestamp: now}),
	})
	if err != nil || result.FailureCount != 0 {
		t.Fatalf("seed Auth: %+v %v", result, err)
	}
}

func (r *registry) set(t *testing.T, ref *firestore.DocumentRef, data any) {
	t.Helper()
	if _, err := ref.Set(r.ctx, data); err != nil {
		t.Fatal(err)
	}
}

func (r *registry) delete(t *testing.T, ref *firestore.DocumentRef) {
	t.Helper()
	if _, err := ref.Delete(r.ctx); err != nil {
		t.Fatal(err)
	}
}

func (r *registry) exec(t *testing.T, sql string) {
	t.Helper()
	if _, err := r.pg.Exec(r.ctx, sql); err != nil {
		t.Fatal(err)
	}
}

func (r *registry) seedPrivateDocuments(t *testing.T) {
	t.Helper()
	r.set(t, r.profile, map[string]any{"strava_athlete_id": int64(123)})
	r.set(t, r.credentials, map[string]any{"access_token": tokenCanary})
}

// reviewInventory runs the inventory and writes the manifest an operator would.
func (r *registry) reviewInventory(t *testing.T, database string) connectionbootstrap.Manifest {
	t.Helper()
	var output bytes.Buffer
	if err := run(r.ctx, []string{"--project=" + testProject, "--database=" + database, "--mode=" + modeInventory}, &output); err != nil {
		t.Fatal(err)
	}
	r.inventory = output.String()
	var report connectionbootstrap.Inventory
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	// The Auth emulator may hold other tests' users. Only non-admitted ones can
	// be excluded.
	excluded := map[string]string{}
	for _, issue := range report.Issues {
		if issue.UID != ownerUID && !issue.Blocking {
			excluded[issue.UID] = "unrelated synthetic Auth fixture"
		}
	}
	return connectionbootstrap.Manifest{
		Project: testProject, Database: database, PostgresTarget: report.PostgresTarget,
		OperationID: "test-command", ReviewedLegacyUIDs: true, UIDs: []string{ownerUID}, Excluded: excluded,
	}
}

// run executes one mode and keeps its output for the receipt checks.
func (r *registry) run(t *testing.T, mode string, manifest *connectionbootstrap.Manifest) error {
	t.Helper()
	args := []string{"--project=" + testProject, "--database=" + r.manifest.Database, "--confirm-project=" + testProject, "--mode=" + mode}
	if manifest != nil {
		data, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "reviewed.json")
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		args = append(args, "--manifest="+path)
	}
	r.output.Reset()
	return run(r.ctx, args, &r.output)
}

func (r *registry) mustRun(t *testing.T, mode string, manifest *connectionbootstrap.Manifest) {
	t.Helper()
	if err := r.run(t, mode, manifest); err != nil {
		t.Fatalf("%s: %v inventory=%s", mode, err, r.inventory)
	}
}

func (r *registry) mustRefuse(t *testing.T, mode string, manifest *connectionbootstrap.Manifest, reason string) {
	t.Helper()
	requireErrorContains(t, r.run(t, mode, manifest), reason)
}

func (r *registry) requirePersistedOwnerUnchanged(t *testing.T) {
	t.Helper()
	var owner string
	if err := r.pg.QueryRow(r.ctx, "SELECT user_id FROM desirelines.activities WHERE id=1").Scan(&owner); err != nil || owner != ownerUID {
		t.Fatalf("persisted ownership changed: %s %v", owner, err)
	}
}

func (r *registry) requireNoMapping(t *testing.T) {
	t.Helper()
	if _, err := (activityconnection.Store{Client: r.db}).Resolve(r.ctx, ownerUID); !errors.Is(err, activityconnection.ErrNotFound) {
		t.Fatalf("ownership mapping still present: %v", err)
	}
}

func requireErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}

func requireOwnerReceipt(t *testing.T, output, uid, outcome string) {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(output))
	for {
		var receipt map[string]any
		if err := decoder.Decode(&receipt); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if receipt["uid"] == uid && receipt["outcome"] == outcome {
			return
		}
	}
	t.Fatalf("missing %s receipt for %s: %s", outcome, uid, output)
}
