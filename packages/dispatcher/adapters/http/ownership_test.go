package httpadapter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports/portstest"
	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
)

func TestWebhookOwnershipRouting(t *testing.T) {
	for _, uid := range []string{"independent-uid", "98765", "67890"} {
		t.Run(uid, func(t *testing.T) {
			primary, deauth := &portstest.MockPublisher{}, &portstest.MockPublisher{}
			strava := &portstest.MockStravaClient{FetchResult: rowPublishTestActivity, VerifyStatus: ports.GrantRevoked}
			tokens, admission := &portstest.MockTokenStore{}, portstest.NewAllowAllMockAllowlist()
			calls := 0
			resolver := &portstest.MockConnectionResolver{ResolveFunc: func(ctx context.Context, subject string) (activityconnection.ResolvedConnection, error) {
				calls++
				r, err := (&portstest.MockConnectionResolver{}).ResolveConnection(ctx, subject)
				if err != nil {
					t.Fatal(err)
				}
				r.UID, r.Provenance, r.BootstrapID = uid, "oauth", ""
				return r, nil
			}}
			rows := &portstest.MockActivityRowPublisher{}
			h := NewHandler(primary, deauth, &portstest.MockSecretProvider{}, strava, tokens, resolver, admission, gcplog.NewNoOpLogger(), &HandlerConfig{RowPublisher: rows})
			owner := ports.CredentialOwner{UID: uid, Subject: testOwnerID, Generation: portstest.FixtureGeneration}
			// Metadata-only update exercises the secondary fetch after primary publish.
			event := &generated.WebhookEvent{OwnerId: testOwnerID, ObjectId: testObjectID, EventTime: testEventTime, AspectType: generated.AspectType_ASPECT_TYPE_UPDATE, ObjectType: generated.ObjectType_OBJECT_TYPE_ACTIVITY}
			w := httptest.NewRecorder()
			h.handleActivityEvent(context.Background(), w, httptest.NewRequest(http.MethodPost, "/", nil), event, "test")
			if w.Code != http.StatusOK || primary.PublishedCount() != 1 || rows.PublishedCount() != 1 {
				t.Fatalf("status=%d primary=%d rows=%d", w.Code, primary.PublishedCount(), rows.PublishedCount())
			}
			wantOwners := []ports.CredentialOwner{owner}
			if calls != 1 ||
				!slices.Equal(admission.CalledWith, []string{uid}) ||
				!slices.Equal(strava.FetchedOwners, wantOwners) {
				t.Fatalf("mapping/admission/fetch lost original owner: calls=%d admission=%v fetch=%v", calls, admission.CalledWith, strava.FetchedOwners)
			}
			if primary.Published[0].Event.OwnerId != testOwnerID {
				t.Fatal("provider event owner was replaced by app UID")
			}
			if !slices.Equal(primary.ActivityOwners, wantOwners) {
				t.Fatalf("activity handoff lost original owner: %v", primary.ActivityOwners)
			}
			if !slices.Equal(rows.Owners, wantOwners) {
				t.Fatalf("analytics row lost original owner: %v", rows.Owners)
			}
			assertResolvedDeauthorization(t, h, event, owner, deauth, strava, tokens, admission)
		})
	}
}

func TestWebhookMappingFailuresRetryWithoutOrphanAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		err     error
		athlete bool
	}{
		// A missing athlete mapping is acknowledged instead: see
		// TestDeauthRedeliveredAfterCleanupIsAcknowledged.
		{activityconnection.ErrNotFound, false},
		{activityconnection.ErrConflict, false},
		{activityconnection.ErrConflict, true},
		{context.DeadlineExceeded, false},
		{context.DeadlineExceeded, true},
	} {
		primary, deauth := &portstest.MockPublisher{}, &portstest.MockPublisher{}
		strava, tokens, admission := &portstest.MockStravaClient{}, &portstest.MockTokenStore{}, portstest.NewAllowAllMockAllowlist()
		resolver := &portstest.MockConnectionResolver{ResolveFunc: func(context.Context, string) (activityconnection.ResolvedConnection, error) {
			return activityconnection.ResolvedConnection{}, tc.err
		}}
		h := NewHandler(primary, deauth, &portstest.MockSecretProvider{}, strava, tokens, resolver, admission, gcplog.NewNoOpLogger(), nil)
		event := &generated.WebhookEvent{OwnerId: testOwnerID, AspectType: generated.AspectType_ASPECT_TYPE_DELETE}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		if tc.athlete {
			h.handleAthleteEvent(context.Background(), w, r, event, nil)
		} else {
			h.handleActivityEvent(context.Background(), w, r, event, "test")
		}
		if w.Code != http.StatusInternalServerError || parseErrorResponse(w.Body.String()).Code != ErrCodeOwnershipCheckFailed {
			t.Fatalf("mapping failure acknowledged: %d %s", w.Code, w.Body.String())
		}
		if admission.CalledCount() != 0 || primary.PublishedCount() != 0 || deauth.PublishedCount() != 0 || strava.FetchedCount() != 0 || strava.VerifyCalledCount() != 0 || tokens.DeletedCount() != 0 {
			t.Fatal("failed mapping reached admission, provider or publication")
		}
	}
	// A mapping that disappears during credential use must not take the orphan branch.
	primary := &portstest.MockPublisher{}
	strava := &portstest.MockStravaClient{FetchErr: errors.Join(activityconnection.ErrNotFound, context.DeadlineExceeded)}
	h := NewHandler(primary, &portstest.MockPublisher{}, &portstest.MockSecretProvider{}, strava, &portstest.MockTokenStore{}, &portstest.MockConnectionResolver{}, portstest.NewAllowAllMockAllowlist(), gcplog.NewNoOpLogger(), nil)
	w := httptest.NewRecorder()
	h.handleActivityEvent(context.Background(), w, httptest.NewRequest(http.MethodPost, "/", nil), &generated.WebhookEvent{OwnerId: testOwnerID, AspectType: generated.AspectType_ASPECT_TYPE_CREATE}, "test")
	if w.Code != http.StatusInternalServerError || primary.PublishedCount() != 0 {
		t.Fatalf("late mapping failure acknowledged: %d", w.Code)
	}
}

func TestDeauthRedeliveredAfterCleanupIsAcknowledged(t *testing.T) {
	rig := newSecurityRig(t, false)
	rig.owners.ResolveFunc = func(context.Context, string) (activityconnection.ResolvedConnection, error) {
		return activityconnection.ResolvedConnection{}, fmt.Errorf("connection registry transaction: %w", activityconnection.ErrNotFound)
	}

	if w := rig.post(deauthBody(testSubscriptionID)); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 so that Strava stops redelivering", w.Code)
	}
	if rig.strava.VerifyCalledCount() != 0 || rig.tokens.DeletedCount() != 0 || len(rig.deauth.Published) != 0 {
		t.Error("a deauth without a connection reached Strava, the tokens or the deletion queue")
	}
	if got := rig.deauthOutcomes(t); len(got) != 1 || got[deauthUnconfirmedNoTokens] != 1 {
		t.Errorf("outcomes = %v, want one %s", got, deauthUnconfirmedNoTokens)
	}
}

func TestDeauthHandoffRetainsOwnerAfterGrantConfirmation(t *testing.T) {
	original := ports.CredentialOwner{UID: "original-app-uid", Subject: testOwnerID, Generation: portstest.FixtureGeneration}
	current, resolutions := original, 0
	resolver := &portstest.MockConnectionResolver{ResolveFunc: func(ctx context.Context, subject string) (activityconnection.ResolvedConnection, error) {
		resolutions++
		record, err := (&portstest.MockConnectionResolver{}).ResolveConnection(ctx, subject)
		if err != nil {
			t.Fatal(err)
		}
		record.UID, record.Provenance, record.BootstrapID = current.UID, "oauth", ""
		record.Generation = current.Generation
		return record, nil
	}}
	strava := &portstest.MockStravaClient{VerifyFunc: func(_ context.Context, owner ports.CredentialOwner) (ports.GrantStatus, error) {
		if owner != original {
			t.Fatalf("grant checked for replacement owner: %v", owner)
		}
		current.UID, current.Generation = "replacement-app-uid", "2026-10-03T00:00:00Z"
		return ports.GrantRevoked, nil
	}}
	deauth := &portstest.MockPublisher{}
	// The live token store refuses cleanup after the pair changes. Publication
	// must already carry the original owner so downstream never substitutes it.
	tokens := &portstest.MockTokenStore{DeleteErr: activityconnection.ErrConflict}
	h := NewHandler(&portstest.MockPublisher{}, deauth, &portstest.MockSecretProvider{}, strava, tokens, resolver, portstest.NewAllowAllMockAllowlist(), gcplog.NewNoOpLogger(), nil)
	event := &generated.WebhookEvent{OwnerId: testOwnerID, ObjectId: testOwnerID, EventTime: testEventTime, ObjectType: generated.ObjectType_OBJECT_TYPE_ATHLETE, AspectType: generated.AspectType_ASPECT_TYPE_UPDATE}
	w := httptest.NewRecorder()
	// Public webhook fields cannot supply any part of the captured binding.
	body := []byte(`{"updates":{"authorized":"false"},"deletion_owner_uid":"attacker","deletion_owner_generation":"2026-10-03T00:00:00Z"}`)
	h.handleAthleteEvent(context.Background(), w, httptest.NewRequest(http.MethodPost, "/", nil), event, body)
	if w.Code != http.StatusOK || resolutions != 1 || len(deauth.DeauthOwners) != 1 || deauth.DeauthOwners[0] != original {
		t.Fatalf("handoff was retargeted: status=%d resolutions=%d owners=%v", w.Code, resolutions, deauth.DeauthOwners)
	}
}

func assertResolvedDeauthorization(t *testing.T, h *Handler, event *generated.WebhookEvent, owner ports.CredentialOwner, deauth *portstest.MockPublisher, strava *portstest.MockStravaClient, tokens *portstest.MockTokenStore, admission *portstest.MockAllowlist) {
	t.Helper()
	uid := owner.UID
	admission.Allowed = false // Cleanup must still work after admission is removed.
	event.ObjectType, event.AspectType = generated.ObjectType_OBJECT_TYPE_ATHLETE, generated.AspectType_ASPECT_TYPE_DELETE
	w := httptest.NewRecorder()
	h.handleAthleteEvent(context.Background(), w, httptest.NewRequest(http.MethodPost, "/", nil), event, nil)
	if w.Code != http.StatusOK || deauth.PublishedCount() != 1 || len(tokens.DeletedOwners) != 1 || tokens.DeletedOwners[0] != owner || strava.VerifiedOwners[0] != owner {
		t.Fatalf("deauth lost owner: status=%d deleted=%v verified=%v", w.Code, tokens.DeletedOwners, strava.VerifiedOwners)
	}
	if len(deauth.DeauthOwners) != 1 || deauth.DeauthOwners[0] != owner || deauth.Published[0].Event.OwnerId != owner.Subject {
		t.Fatalf("deauth handoff lost original owner: %v", deauth.DeauthOwners)
	}
	if len(admission.CalledWith) != 1 || len(admission.InvalidatedWith) != 1 || admission.InvalidatedWith[0] != uid {
		t.Fatalf("deauth admission calls=%v invalidated=%v", admission.CalledWith, admission.InvalidatedWith)
	}
}
