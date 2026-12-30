//go:build integration

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/connectionbootstrap"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
)

const (
	movedUID   = "aB3xYzMovedOwner"
	movedEmail = "moved-owner@example.test"
)

// movedRegistry is the sealed registry after its owner moved from ownerUID to
// movedUID, with the old login gone.
type movedRegistry struct {
	*registry
	auth *firebaseauth.Client
}

func newMovedRegistry(t *testing.T) *movedRegistry {
	t.Helper()
	r := &movedRegistry{newAppliedRegistry(t), localAuthClient(t)}
	r.mustRun(t, modeSeal, nil)
	deleteAuthUser(r.ctx, t, r.auth, ownerUID)
	deleteAuthUser(r.ctx, t, r.auth, movedUID)
	t.Cleanup(func() { deleteAuthUser(context.Background(), t, r.auth, movedUID) })
	if _, err := r.auth.CreateUser(r.ctx, (&firebaseauth.UserToCreate{}).UID(movedUID).Email(movedEmail).EmailVerified(true)); err != nil {
		t.Fatal(err)
	}

	record := connectionbootstrap.Record(ownerUID, "move-1")
	record.UID, record.Provenance = movedUID, activityconnection.OwnerMove
	r.set(t, r.lookup(), record) // In place, so its generation stays the same.
	r.set(t, r.user(movedUID).Collection("connections").Doc("strava"), record)
	r.delete(t, r.user(ownerUID).Collection("connections").Doc("strava"))
	r.set(t, r.user(movedUID), map[string]any{"state": "active", "sign_in_email": movedEmail, "bridge_retired_at": time.Now()})
	r.delete(t, r.db.Collection("allowlist").Doc(ownerUID))
	r.set(t, r.db.Collection("allowlist").Doc(movedUID), map[string]any{})
	r.delete(t, r.profile)
	r.delete(t, r.credentials)
	private := r.user(movedUID).Collection("private")
	r.profile, r.credentials = private.Doc("profile"), private.Doc("strava_tokens")
	r.seedPrivateDocuments(t)

	r.exec(t, `UPDATE desirelines.activities SET user_id='`+movedUID+`';
 INSERT INTO desirelines.activity_deletion_fences VALUES('strava','9','`+movedUID+`','123');
 INSERT INTO desirelines.activity_connection_generations VALUES('strava','123','`+movedUID+`','`+r.generation(t)+`')`)
	r.manifest.UIDs, r.manifest.Moved = nil, map[string]string{movedUID: ownerUID}
	return r
}

func (r *movedRegistry) user(uid string) *firestore.DocumentRef {
	return r.db.Collection("users").Doc(uid)
}

func (r *movedRegistry) lookup() *firestore.DocumentRef {
	return r.db.Collection("provider_accounts").Doc("strava:" + ownerUID)
}

func (r *movedRegistry) generation(t *testing.T) string {
	t.Helper()
	resolved, err := (activityconnection.Store{Client: r.db}).ResolveConnection(r.ctx, ownerUID)
	if err != nil {
		t.Fatal(err)
	}
	return resolved.Generation
}

func TestVerifyAcceptsAMovedAccount(t *testing.T) {
	r := newMovedRegistry(t)
	r.mustRun(t, modeInventory, nil)
	var report connectionbootstrap.Inventory
	if err := json.Unmarshal(r.output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	want := connectionbootstrap.MovedOwner{UID: movedUID, Subject: ownerUID, MigrationID: "move-1", Activities: 1}
	if len(report.Moved) != 1 || report.Moved[0] != want || len(report.Candidates) != 0 {
		t.Fatalf("inventory = %+v", report)
	}
	r.mustRun(t, modeVerify, &r.manifest)
	requireOwnerReceipt(t, r.output.String(), movedUID, "verified")
	if !strings.Contains(r.output.String(), `"verified_owners":1`) {
		t.Fatalf("receipt = %s", r.output.String())
	}
	r.mustRefuse(t, modeApply, &r.manifest, "only legacy mappings")

	// Dev's account never had a Strava grant.
	r.delete(t, r.credentials)
	r.mustRefuse(t, modeVerify, &r.manifest, "missing legacy documents")
	r.manifest.MissingLegacyDocuments = map[string][]string{movedUID: {"strava_tokens"}}
	r.mustRun(t, modeVerify, &r.manifest)
}

func TestVerifyRefusesAnIncompleteMove(t *testing.T) {
	account := func(change map[string]any) func(*testing.T, *movedRegistry) {
		return func(t *testing.T, r *movedRegistry) {
			t.Helper()
			data := map[string]any{"state": "active", "sign_in_email": movedEmail, "bridge_retired_at": time.Now()}
			for field, value := range change {
				data[field] = value
			}
			r.set(t, r.user(movedUID), data)
		}
	}
	sql := func(statement string) func(*testing.T, *movedRegistry) {
		return func(t *testing.T, r *movedRegistry) { t.Helper(); r.exec(t, statement) }
	}
	login := func(change *firebaseauth.UserToUpdate) func(*testing.T, *movedRegistry) {
		return func(t *testing.T, r *movedRegistry) {
			t.Helper()
			if _, err := r.auth.UpdateUser(r.ctx, movedUID, change); err != nil {
				t.Fatal(err)
			}
		}
	}
	const (
		badLogin   = "moved account needs admission"
		badAccount = "moved account must be active"
		leftover   = "left from before the move"
		badOwner   = "persisted owner/source conflicts"
	)
	for name, tc := range map[string]struct {
		change  func(*testing.T, *movedRegistry)
		refusal string
	}{
		"admission missing": {func(t *testing.T, r *movedRegistry) {
			t.Helper()
			r.delete(t, r.db.Collection("allowlist").Doc(movedUID))
		}, badLogin},
		"login disabled":          {login((&firebaseauth.UserToUpdate{}).Disabled(true)), badLogin},
		"email unverified":        {login((&firebaseauth.UserToUpdate{}).EmailVerified(false)), badLogin},
		"email changed":           {login((&firebaseauth.UserToUpdate{}).Email("other@example.test")), badAccount},
		"login missing":           {func(t *testing.T, r *movedRegistry) { t.Helper(); deleteAuthUser(r.ctx, t, r.auth, movedUID) }, badLogin},
		"Strava sign-in still on": {account(map[string]any{"bridge_retired_at": nil}), badAccount},
		"being deleted":           {account(map[string]any{"state": "deleting"}), badAccount},
		"old login left":          {func(t *testing.T, r *movedRegistry) { t.Helper(); importLegacyUser(t, r.auth) }, leftover},
		"old admission left": {func(t *testing.T, r *movedRegistry) {
			t.Helper()
			r.set(t, r.db.Collection("allowlist").Doc(ownerUID), map[string]any{})
		}, leftover},
		"old settings left": {func(t *testing.T, r *movedRegistry) {
			t.Helper()
			r.set(t, r.user(ownerUID).Collection("config").Doc("v1"), map[string]any{})
		}, "orphan Firestore user paths"},
		"another athlete's profile": {func(t *testing.T, r *movedRegistry) {
			t.Helper()
			r.set(t, r.profile, map[string]any{"strava_athlete_id": int64(999)})
		}, "profile subject mismatch"},
		"half a connection": {func(t *testing.T, r *movedRegistry) {
			t.Helper()
			r.delete(t, r.user(movedUID).Collection("connections").Doc("strava"))
		}, "orphan/conflicting registry lookup"},
		"activity under the old UID":   {sql("UPDATE desirelines.activities SET user_id='123'"), badOwner},
		"fence under the old UID":      {sql("UPDATE desirelines.activity_deletion_fences SET user_id='123'"), badOwner},
		"binding under the old UID":    {sql("UPDATE desirelines.activity_connection_generations SET user_id='123'"), badOwner},
		"another athlete's activities": {sql("UPDATE desirelines.activity_external_ids SET external_owner_id='999'"), badOwner},
		"generation changed":           {sql("UPDATE desirelines.activity_connection_generations SET generation='2020-01-01T00:00:00Z'"), "generation is missing or differs"},
		"binding missing":              {sql("DELETE FROM desirelines.activity_connection_generations"), "generation is missing or differs"},
		"not in the manifest":          {func(_ *testing.T, r *movedRegistry) { r.manifest.Moved = nil }, "unreviewed moved account"},
		"another athlete reviewed":     {func(_ *testing.T, r *movedRegistry) { r.manifest.Moved[movedUID] = "999" }, "unreviewed moved account"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newMovedRegistry(t)
			tc.change(t, r)
			err := r.run(t, modeVerify, &r.manifest)
			if err == nil || strings.Contains(r.output.String(), "verified_owners") {
				t.Fatalf("incomplete move verified: %v %s", err, r.output.String())
			}
			// Several checks can object. Look for this one in the full inventory.
			reason := err.Error()
			if runErr := r.run(t, modeInventory, nil); runErr != nil {
				t.Fatal(runErr)
			}
			if !strings.Contains(reason+r.output.String(), tc.refusal) {
				t.Errorf("refused for another reason: %s\n%s", reason, r.output.String())
			}
		})
	}
}
