package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

func ownershipCallback(t *testing.T, h *Handler) *httptest.ResponseRecorder {
	t.Helper()
	return ownershipCallbackIn(context.Background(), t, h)
}

func ownershipCallbackIn(ctx context.Context, t *testing.T, h *Handler) *httptest.ResponseRecorder {
	t.Helper()
	state, err := generateState(h.stateSecret, testIntent)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/auth/callback?code=auth-code&state="+url.QueryEscape(state), nil)
	addStateCookie(request, h, state)
	w := httptest.NewRecorder()
	h.HandleCallback(w, request)
	return w
}

func ownershipStrava() *mockStravaOAuth {
	return &mockStravaOAuth{resp: &StravaTokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresAt: 2000000000, Scope: "read,activity:read_all", Athlete: StravaAthlete{ID: 12345, FirstName: "Owner", LastName: "Name"}}}
}

func TestCallbackUsesResolvedUIDAcrossAllAccountOperations(t *testing.T) {
	for _, uid := range []string{"opaque-app-uid", "98765", "12345"} {
		t.Run(uid, func(t *testing.T) {
			owner := legacyOwner("12345")
			owner.UID = uid
			if uid != owner.Subject {
				owner.Provenance = "oauth"
				owner.BootstrapID = ""
			}
			connections := &mockConnectionResolver{owner: &owner}
			tokens, allow, firebase := &mockTokenStore{}, &mockAllowlist{allowed: true}, &mockFirebase{token: "custom-token"}
			h := newTestHandler(t, ownershipStrava(), tokens, allow, firebase)
			h.connections = connections
			w := ownershipCallback(t, h)
			if !strings.Contains(w.Header().Get("Location"), "/auth/complete#token=custom-token") {
				t.Fatalf("callback redirected to %q", w.Header().Get("Location"))
			}
			if firebase.intent != testIntent {
				t.Fatal("custom token did not carry the browser intent")
			}
			if connections.calledWith != "12345" || tokens.owner.Subject != "12345" {
				t.Fatal("provider subject was replaced with an app UID")
			}
			if allow.calledWith != uid || tokens.calledWith != uid || firebase.calledWith != uid {
				t.Fatalf("account operations used inconsistent UIDs: admission=%q storage=%q token=%q", allow.calledWith, tokens.calledWith, firebase.calledWith)
			}
		})
	}
}

func TestCallbackOwnershipFailuresDoNotMintFirebaseTokens(t *testing.T) {
	owner := legacyOwner("12345")
	wrongSubject := owner
	wrongSubject.Subject = "67890"
	wrongSubject.Provenance = "oauth"
	inactive := owner
	inactive.Status = "disconnected"
	cases := []struct {
		name                 string
		resolveErr, writeErr error
		record               *activityconnection.Record
		want                 string
	}{
		{"missing mapping", activityconnection.ErrNotFound, nil, nil, "not_invited"},
		{"conflicting mapping", activityconnection.ErrConflict, nil, nil, "server_error"},
		{"resolver canceled", context.Canceled, nil, nil, "server_error"},
		{"wrong subject", nil, nil, &wrongSubject, "server_error"},
		{"invalid record", nil, nil, &activityconnection.Record{}, "server_error"},
		{"inactive record", nil, nil, &inactive, "server_error"},
		{"deleted before write", nil, activityconnection.ErrNotFound, nil, "not_invited"},
		{"revoked before write", nil, activityconnection.ErrAdmissionDenied, nil, "not_invited"},
		{"retired before write", nil, ErrSignInRetired, nil, "sign_in_moved"},
		{"reassigned before write", nil, activityconnection.ErrConflict, nil, "server_error"},
		{"write backend failure", nil, errors.New("unavailable"), nil, "server_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tokens, allow, firebase := &mockTokenStore{writeErr: tc.writeErr}, &mockAllowlist{allowed: true}, &mockFirebase{token: "test-token"}
			h := newTestHandler(t, ownershipStrava(), tokens, allow, firebase)
			h.connections = &mockConnectionResolver{owner: tc.record, err: tc.resolveErr}
			w := ownershipCallback(t, h)
			if !strings.Contains(w.Header().Get("Location"), "/auth/error?error="+tc.want) {
				t.Fatalf("callback location = %q", w.Header().Get("Location"))
			}
			if firebase.calledWith != "" {
				t.Fatal("failed ownership check reached Firebase Auth")
			}
			if tc.writeErr == nil && (tokens.called || allow.calledWith != "") {
				t.Fatal("failed ownership resolution reached account storage/admission")
			}
		})
	}
}

// closingStrava closes the browser tab during the exchange.
type closingStrava struct {
	*mockStravaOAuth
	closeTab context.CancelFunc
}

func (s closingStrava) ExchangeCode(ctx context.Context, code string) (*StravaTokenResponse, error) {
	s.closeTab()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("exchange stopped: %w", err)
	}
	return s.mockStravaOAuth.ExchangeCode(ctx, code)
}

type contextTokenStore struct {
	mockTokenStore
	err     error
	bounded bool
}

func (s *contextTokenStore) WriteAuthData(ctx context.Context, owner CredentialOwner, tokens *stravatoken.Data, profile *AthleteProfile) error {
	s.err = ctx.Err()
	_, s.bounded = ctx.Deadline()
	return s.mockTokenStore.WriteAuthData(ctx, owner, tokens, profile)
}

func TestCallbackSavesTokensAfterTheTabCloses(t *testing.T) {
	ctx, closeTab := context.WithCancel(context.Background())
	defer closeTab()
	tokens := &contextTokenStore{}
	h := newTestHandler(t, ownershipStrava(), tokens, &mockAllowlist{allowed: true}, &mockFirebase{token: "test-token"})
	h.strava = closingStrava{ownershipStrava(), closeTab}
	ownershipCallbackIn(ctx, t, h)
	if !tokens.called || tokens.err != nil || !tokens.bounded {
		t.Fatalf("saved = %t, context error = %v, has deadline = %t", tokens.called, tokens.err, tokens.bounded)
	}
}

func TestNewHandlerRequiresConnectionResolver(t *testing.T) {
	_, err := NewHandler(&HandlerConfig{StateSecret: []byte("test-secret-key-32-bytes-long!!!")})
	if err == nil || !strings.Contains(err.Error(), "resolver is required") {
		t.Fatalf("missing resolver accepted: %v", err)
	}
}
