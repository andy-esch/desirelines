package httpadapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	cacheadapter "github.com/andy-esch/desirelines/packages/dispatcher/adapters/cache"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports/portstest"
	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

type syntheticAllowlistBackend struct {
	mu      sync.RWMutex
	allowed map[string]bool
}

func (b *syntheticAllowlistBackend) IsAllowed(_ context.Context, uid string) (bool, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.allowed[uid], nil
}

func (b *syntheticAllowlistBackend) remove(uid string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.allowed, uid)
}

type syntheticTokenBackend struct {
	mu     sync.RWMutex
	active map[ports.CredentialOwner]stravatoken.Data
}

func (s *syntheticTokenBackend) ValidateOwner(_ context.Context, owner ports.CredentialOwner) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, ok := s.active[owner]; !ok {
		return activityconnection.ErrNotFound
	}
	return nil
}

func (s *syntheticTokenBackend) GetTokens(_ context.Context, owner ports.CredentialOwner) (*stravatoken.Data, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tok, ok := s.active[owner]
	if !ok {
		return nil, ports.ErrTokenNotFound
	}
	return &tok, nil
}

func (s *syntheticTokenBackend) WriteTokensIfUnmodified(_ context.Context, owner ports.CredentialOwner, data *stravatoken.Data, _ time.Time) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[owner] = *data
	return time.Now(), nil
}

func (s *syntheticTokenBackend) DeleteTokens(_ context.Context, owner ports.CredentialOwner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, owner)
	return nil
}

func assertOwnerCacheState(
	t *testing.T,
	label string,
	chk *allowlist.CachingChecker[string],
	ts *cacheadapter.TokenStore,
	owner ports.CredentialOwner,
	wantAllowed bool,
	wantToken string,
) {
	t.Helper()
	ctx := t.Context()
	if allowed, err := chk.IsAllowed(ctx, owner.UID); err != nil || allowed != wantAllowed {
		t.Errorf("%s allowlist(%s) = (%v, %v), want (%v, nil)", label, owner.UID, allowed, err, wantAllowed)
	}
	tok, err := ts.GetTokens(ctx, owner)
	if wantToken == "" {
		if err == nil {
			t.Errorf("%s GetTokens(%s) succeeded, want error", label, owner.UID)
		}
		return
	}
	if err != nil || tok.AccessToken != wantToken {
		t.Errorf("%s GetTokens(%s) = (%v, %v), want %q", label, owner.UID, tok, err, wantToken)
	}
}

// TestDeauth_SyntheticOwnersCacheInvalidationAndTTLBounds verifies dispatcher
// residual cache windows with two synthetic owners across two warm instances:
//   - Handling instance: 0s invalidation of allowlist + token caches for owner A.
//   - Peer instance: 0s token rejection (uncached ValidateOwner), TTL-bounded
//     allowlist convergence; owner B remains warm and unaffected on both.
func TestDeauth_SyntheticOwnersCacheInvalidationAndTTLBounds(t *testing.T) {
	const cacheTTL = 40 * time.Millisecond
	ownerA := ports.CredentialOwner{UID: "synth-uid-a", Subject: 990001, Generation: portstest.FixtureGeneration}
	ownerB := ports.CredentialOwner{UID: "synth-uid-b", Subject: 990002, Generation: "2026-12-21T00:00:01Z"}

	allowBackend := &syntheticAllowlistBackend{allowed: map[string]bool{ownerA.UID: true, ownerB.UID: true}}
	tokenBackend := &syntheticTokenBackend{
		active: map[ports.CredentialOwner]stravatoken.Data{
			ownerA: {AccessToken: "tok-a", RefreshToken: "ref-a", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			ownerB: {AccessToken: "tok-b", RefreshToken: "ref-b", ExpiresAt: time.Now().Add(time.Hour).Unix()},
		},
	}

	inst1Allow := allowlist.NewCachingChecker(allowBackend, cacheTTL, 0)
	inst1Tokens := cacheadapter.NewTokenStore(tokenBackend, cacheTTL, 0)
	inst2Allow := allowlist.NewCachingChecker(allowBackend, cacheTTL, 0)
	inst2Tokens := cacheadapter.NewTokenStore(tokenBackend, cacheTTL, 0)

	assertOwnerCacheState(t, "inst1 warm", inst1Allow, inst1Tokens, ownerA, true, "tok-a")
	assertOwnerCacheState(t, "inst2 warm", inst2Allow, inst2Tokens, ownerA, true, "tok-a")
	assertOwnerCacheState(t, "inst1 warm", inst1Allow, inst1Tokens, ownerB, true, "tok-b")
	assertOwnerCacheState(t, "inst2 warm", inst2Allow, inst2Tokens, ownerB, true, "tok-b")

	deauthPub := &portstest.MockPublisher{}
	resolver := &portstest.MockConnectionResolver{
		ResolveFunc: func(_ context.Context, _ string) (activityconnection.ResolvedConnection, error) {
			return activityconnection.ResolvedConnection{
				Record: activityconnection.Record{
					SchemaVersion: 1, UID: ownerA.UID, Provider: activityconnection.Provider,
					Subject: "990001", Scopes: []string{}, Status: activityconnection.Active, Provenance: "oauth",
				},
				Generation: ownerA.Generation,
			}, nil
		},
	}
	h := NewHandler(
		&portstest.MockPublisher{}, deauthPub, &portstest.MockSecretProvider{},
		&portstest.MockStravaClient{VerifyStatus: ports.GrantRevoked},
		inst1Tokens, resolver, inst1Allow, gcplog.NewNoOpLogger(), nil,
	)

	allowBackend.remove(ownerA.UID)
	w := httptest.NewRecorder()
	event := &generated.WebhookEvent{
		OwnerId: ownerA.Subject, ObjectId: ownerA.Subject,
		ObjectType: generated.ObjectType_OBJECT_TYPE_ATHLETE,
		AspectType: generated.AspectType_ASPECT_TYPE_DELETE,
	}
	h.handleAthleteEvent(t.Context(), w, httptest.NewRequest(http.MethodPost, "/", nil), event, nil)
	if w.Code != http.StatusOK || deauthPub.PublishedCount() != 1 {
		t.Fatalf("deauth handling: status=%d published=%d, want 200 and 1", w.Code, deauthPub.PublishedCount())
	}

	assertOwnerCacheState(t, "inst1 post-deauth", inst1Allow, inst1Tokens, ownerA, false, "")
	assertOwnerCacheState(t, "inst2 within-ttl", inst2Allow, inst2Tokens, ownerA, true, "")
	time.Sleep(cacheTTL + 15*time.Millisecond)
	assertOwnerCacheState(t, "inst2 post-ttl", inst2Allow, inst2Tokens, ownerA, false, "")

	assertOwnerCacheState(t, "inst1 ownerB", inst1Allow, inst1Tokens, ownerB, true, "tok-b")
	assertOwnerCacheState(t, "inst2 ownerB", inst2Allow, inst2Tokens, ownerB, true, "tok-b")
}
