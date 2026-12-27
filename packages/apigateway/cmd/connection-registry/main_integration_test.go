//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/firestoretest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestApplyNeedsFreezeAndVerifyNeedsApply(t *testing.T) {
	r := newRegistry(t)
	r.mustRefuse(t, modeApply, &r.manifest, "requires frozen admissions")
	r.mustRun(t, modeFreeze, nil)
	r.mustRefuse(t, modeVerify, &r.manifest, "resolve owner UID 123")
	r.mustRun(t, modeApply, &r.manifest)
	requireOwnerReceipt(t, r.output.String(), ownerUID, "created")
	r.mustRun(t, modeApply, &r.manifest)
	requireOwnerReceipt(t, r.output.String(), ownerUID, "existing")
	r.mustRun(t, modeVerify, &r.manifest)
	requireOwnerReceipt(t, r.output.String(), ownerUID, "verified")
	r.requirePersistedOwnerUnchanged(t)
}

func TestCredentialsAreNeitherReportedNorChanged(t *testing.T) {
	r := newAppliedRegistry(t)
	if strings.Contains(r.inventory+r.output.String(), tokenCanary) {
		t.Fatal("command output leaked credential data")
	}
	stored, err := r.credentials.Get(r.ctx)
	if err != nil || stored.Data()["access_token"] != tokenCanary {
		t.Fatalf("bootstrap changed existing credentials: %v", err)
	}
}

func TestMissingDocumentsMustMatchTheReview(t *testing.T) {
	const refusal = "missing legacy documents"
	r := newAppliedRegistry(t)
	r.delete(t, r.credentials)
	r.mustRefuse(t, modeVerify, &r.manifest, refusal)

	reviewed := r.manifest
	reviewed.MissingLegacyDocuments = map[string][]string{ownerUID: {"strava_tokens"}}
	r.mustRun(t, modeVerify, &reviewed)

	r.delete(t, r.profile)
	r.mustRefuse(t, modeVerify, &reviewed, refusal)

	// An old acknowledgement must not hide documents that have come back.
	reviewed.MissingLegacyDocuments[ownerUID] = []string{"profile", "strava_tokens"}
	r.mustRun(t, modeVerify, &reviewed)
	r.seedPrivateDocuments(t)
	r.mustRefuse(t, modeVerify, &reviewed, refusal)
}

func TestBootstrapWithoutPrivateDocumentsCreatesNone(t *testing.T) {
	r := newAppliedRegistry(t)
	r.delete(t, r.credentials)
	r.delete(t, r.profile)
	reviewed := r.manifest
	reviewed.MissingLegacyDocuments = map[string][]string{ownerUID: {"profile", "strava_tokens"}}
	// Remove the mapping first, so that apply creates it with no documents.
	for _, mode := range []string{modeRollback, modeApply, modeVerify} {
		r.mustRun(t, mode, &reviewed)
	}
	for _, ref := range []*firestore.DocumentRef{r.profile, r.credentials} {
		if _, err := ref.Get(r.ctx); status.Code(err) != codes.NotFound {
			t.Fatalf("bootstrap created private document %s: %v", ref.ID, err)
		}
	}
}

func TestRollbackKeepsAnotherOperationsMapping(t *testing.T) {
	r := newAppliedRegistry(t)
	other := r.manifest
	other.OperationID = "not-the-creator"
	r.mustRefuse(t, modeRollback, &other, "matched no records")
	requireOwnerReceipt(t, r.output.String(), ownerUID, "retained_other_operation")
	r.mustRun(t, modeVerify, &r.manifest)
}

func TestVerifyRefusesConflictingPersistedOwners(t *testing.T) {
	for name, mutation := range map[string]string{
		"unknown owner":            "UPDATE desirelines.activities SET user_id='999'",
		"wrong provider":           "UPDATE desirelines.activity_external_ids SET source='other'",
		"wrong external owner":     "UPDATE desirelines.activity_external_ids SET external_owner_id='999'",
		"missing external mapping": "DELETE FROM desirelines.activity_external_ids",
	} {
		t.Run(name, func(t *testing.T) {
			r := newAppliedRegistry(t)
			r.mustRun(t, modeVerify, &r.manifest)
			r.exec(t, mutation)
			r.mustRefuse(t, modeVerify, &r.manifest, "persisted owner/source conflicts")
			if strings.Contains(r.output.String(), "verified_owners") {
				t.Fatal("failed inventory emitted a verification receipt")
			}
		})
	}
}

// A SELECT that silently sees zero owners under RLS is not a valid inventory.
func TestVerifyRefusesAnRLSFilteredInventory(t *testing.T) {
	r := newAppliedRegistry(t)
	t.Cleanup(func() {
		if _, err := r.pg.Exec(context.Background(), "ALTER TABLE desirelines.activities DISABLE ROW LEVEL SECURITY"); err != nil {
			t.Error(err)
		}
	})
	r.exec(t, `DO $$ BEGIN CREATE ROLE registry_limited NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$;
 GRANT USAGE ON SCHEMA desirelines TO registry_limited;
 GRANT SELECT ON ALL TABLES IN SCHEMA desirelines TO registry_limited;
 ALTER TABLE desirelines.activities ENABLE ROW LEVEL SECURITY;
 ALTER TABLE desirelines.activities FORCE ROW LEVEL SECURITY;`)
	limited := *r.postgresURL
	query := limited.Query()
	query.Set("role", "registry_limited")
	limited.RawQuery = query.Encode()
	t.Setenv("POSTGRES_CONNECTION_STRING", limited.String())
	r.mustRefuse(t, modeVerify, &r.manifest, "RLS-filtered")
}

// Users can write their own profile, so it never counts as proof of identity.
func TestVerifyRefusesATamperedProfile(t *testing.T) {
	r := newAppliedRegistry(t)
	r.set(t, r.profile, map[string]any{"strava_athlete_id": int64(999)})
	r.mustRefuse(t, modeVerify, &r.manifest, "untrusted profile subject mismatch")
}

func TestRollbackRemovesTheMappingAndCanBeRepeated(t *testing.T) {
	r := newAppliedRegistry(t)
	r.mustRun(t, modeRollback, &r.manifest)
	requireOwnerReceipt(t, r.output.String(), ownerUID, "removed")
	if !strings.Contains(r.output.String(), "rolled-back users cannot start a new sign-in") {
		t.Fatal("rollback omitted the sign-in consequence")
	}
	r.requireNoMapping(t)
	r.mustRun(t, modeRollback, &r.manifest)
	requireOwnerReceipt(t, r.output.String(), ownerUID, "already_absent")
	r.requireNoMapping(t)
	r.requirePersistedOwnerUnchanged(t)
	r.mustRun(t, modeApply, &r.manifest)
}

func TestSealBlocksRollbackAndFreeze(t *testing.T) {
	r := newAppliedRegistry(t)
	r.mustRun(t, modeSeal, nil)
	r.mustRefuse(t, modeRollback, &r.manifest, "rollback is not enabled")
	r.mustRefuse(t, modeFreeze, nil, "cannot reopen bootstrap")
	r.requirePersistedOwnerUnchanged(t)
}

// twoOwners is a frozen registry with two admitted Auth users and no mappings.
// It calls the per-owner steps directly, to change state between the reviewed
// inventory and each owner's write.
type twoOwners struct {
	auth     *firebaseauth.Client
	db       *firestore.Client
	store    activityconnection.Store
	manifest connectionbootstrap.Manifest
}

const (
	firstUID  = "209001"
	secondUID = "209002"
)

func newTwoOwners(t *testing.T) *twoOwners {
	t.Helper()
	database := newFirestoreDatabase(t)
	db := firestoretest.NewClient(t)
	auth := localAuthClient(t)
	o := &twoOwners{
		auth: auth, db: db, store: activityconnection.Store{Client: db},
		manifest: connectionbootstrap.Manifest{Project: testProject, Database: database, OperationID: "partial", UIDs: []string{firstUID, secondUID}},
	}
	if err := o.store.Freeze(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, uid := range o.manifest.UIDs {
		if _, err := auth.CreateUser(t.Context(), (&firebaseauth.UserToCreate{}).UID(uid)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { deleteAuthUser(context.Background(), t, auth, uid) })
		if _, err := db.Collection("allowlist").Doc(uid).Set(t.Context(), map[string]any{}); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func TestApplyRechecksEachAuthUser(t *testing.T) {
	disable := func(t *testing.T, auth *firebaseauth.Client) {
		t.Helper()
		if _, err := auth.UpdateUser(t.Context(), firstUID, (&firebaseauth.UserToUpdate{}).Disabled(true)); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(t *testing.T, auth *firebaseauth.Client) {
		t.Helper()
		if err := auth.DeleteUser(t.Context(), firstUID); err != nil {
			t.Fatal(err)
		}
	}
	for name, test := range map[string]struct {
		change  func(*testing.T, *firebaseauth.Client)
		refusal string
	}{
		"disabled": {disable, "provenance changed for " + firstUID},
		"deleted":  {remove, "recheck Auth UID " + firstUID},
	} {
		t.Run(name, func(t *testing.T) {
			o := newTwoOwners(t)
			test.change(t, o.auth)
			var output bytes.Buffer
			requireErrorContains(t, applyOrVerify(t.Context(), modeApply, o.auth, o.store, &o.manifest, &output), test.refusal)
			if _, err := o.store.Resolve(t.Context(), firstUID); !errors.Is(err, activityconnection.ErrNotFound) || output.Len() != 0 {
				t.Fatalf("failed Auth recheck created ownership or progress: %v %s", err, output.String())
			}
		})
	}
}

// A conflict on the second owner must leave a receipt for the first.
func TestPartialFailureKeepsReceiptsAndTheConflict(t *testing.T) {
	o := newTwoOwners(t)
	half := o.db.Collection("users").Doc(secondUID).Collection("connections").Doc("strava")
	if _, err := half.Set(t.Context(), connectionbootstrap.Record(secondUID, "partial")); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	requireErrorContains(t, applyOrVerify(t.Context(), modeApply, o.auth, o.store, &o.manifest, &output), secondUID)
	requireOwnerReceipt(t, output.String(), firstUID, "created")

	output.Reset()
	requireErrorContains(t, rollback(t.Context(), o.store, &o.manifest, &output), secondUID)
	requireOwnerReceipt(t, output.String(), firstUID, "removed")
	if _, err := half.Get(t.Context()); err != nil {
		t.Fatalf("rollback erased the conflicting survivor: %v", err)
	}
}
