package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	firebaseauth "firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

type oneShotStravaOAuth struct {
	mu       sync.Mutex
	consumed bool
	resp     *StravaTokenResponse
}

func (s *oneShotStravaOAuth) AuthorizeURL() string { return "https://www.strava.com/oauth/authorize" }

func (s *oneShotStravaOAuth) ExchangeCode(_ context.Context, _ string) (*StravaTokenResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.consumed {
		return nil, errors.New("authorization code already consumed")
	}
	s.consumed = true
	return s.resp, nil
}

type syncTokenStore struct {
	mu     sync.Mutex
	writes []CredentialOwner
	scopes []string
}

func (s *syncTokenStore) WriteAuthData(_ context.Context, owner CredentialOwner, data *stravatoken.Data, _ *AthleteProfile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, owner)
	if data != nil {
		s.scopes = append(s.scopes, data.Scopes)
	}
	return nil
}

type mapConnectionResolver map[string]activityconnection.Record

func (m mapConnectionResolver) Resolve(_ context.Context, subject string) (activityconnection.Record, error) {
	rec, ok := m[subject]
	if !ok {
		return activityconnection.Record{}, activityconnection.ErrNotFound
	}
	return rec, nil
}

type mapAllowlist map[string]bool

func (m mapAllowlist) IsAllowed(_ context.Context, uid string) (bool, error) {
	return m[uid], nil
}

type uidEchoFirebase struct{}

func (uidEchoFirebase) CustomToken(_ context.Context, uid string) (string, error) {
	return "custom-tok-for-" + uid, nil
}

func (uidEchoFirebase) UpdateUser(_ context.Context, _ string, _ *firebaseauth.UserToUpdate) (*firebaseauth.UserRecord, error) {
	return nil, nil
}

func newLifecycleHandler(t *testing.T, strava StravaOAuthClient, resolver ConnectionResolver, tokens TokenStore, allow allowlist.Checker, logger *slog.Logger) *Handler {
	t.Helper()
	h, err := NewHandler(&HandlerConfig{
		Strava:       strava,
		Connections:  resolver,
		Tokens:       tokens,
		Allowlist:    allow,
		Firebase:     uidEchoFirebase{},
		StateSecret:  []byte("test-secret-key-32-bytes-long!!!"),
		FrontendURL:  "https://app.example.com",
		ClientID:     "client-1",
		RedirectURI:  "https://api.example.com/auth/callback",
		RequireHTTPS: true,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h
}

func startOAuthState(t *testing.T, h *Handler) (state string, cookie *http.Cookie) {
	t.Helper()
	w := httptest.NewRecorder()
	h.HandleInitiateStart(w, httptest.NewRequest(http.MethodGet, "/auth/strava/start", nil))
	if w.Code != http.StatusFound {
		t.Fatalf("HandleInitiateStart status = %d, want 302", w.Code)
	}
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	state = u.Query().Get(paramState)
	for _, c := range w.Result().Cookies() {
		if c.Name == stateCookieName {
			cookie = c
		}
	}
	if state == "" || cookie == nil {
		t.Fatalf("missing state or cookie from HandleInitiateStart")
	}
	return state, cookie
}

// TestOAuth_MultiTabStateOverwrite verifies that starting a second login tab
// overwrites the single browser-bound __session cookie so the first tab's
// callback is rejected as invalid_state (and clears the cookie) while the
// latest tab succeeds.
func TestOAuth_MultiTabStateOverwrite(t *testing.T) {
	resp := &StravaTokenResponse{
		AccessToken: "probe-access-tab", RefreshToken: "probe-refresh-tab",
		ExpiresAt: 2000000000, Scope: "activity:read_all",
		Athlete: StravaAthlete{ID: 900001, FirstName: "Tab"},
	}
	h := newLifecycleHandler(
		t,
		&mockStravaOAuth{resp: resp},
		mapConnectionResolver{"900001": legacyOwner("900001")},
		&syncTokenStore{},
		mapAllowlist{"900001": true},
		slog.New(slog.DiscardHandler),
	)

	stateTab1, _ := startOAuthState(t, h)
	stateTab2, cookieTab2 := startOAuthState(t, h)

	// Tab 1 returns with stateTab1, but browser holds cookieTab2.
	req1 := httptest.NewRequest(http.MethodGet, "/auth/callback?code=c1&state="+url.QueryEscape(stateTab1), nil)
	req1.AddCookie(cookieTab2)
	w1 := httptest.NewRecorder()
	h.HandleCallback(w1, req1)
	if loc := w1.Header().Get("Location"); !strings.Contains(loc, "/auth/error?error=invalid_state") {
		t.Errorf("stale tab 1 callback location = %q, want invalid_state", loc)
	}
	cleared := false
	for _, c := range w1.Result().Cookies() {
		if c.Name == stateCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Error("stale tab 1 callback did not clear state cookie")
	}

	// Tab 2 returns with matching stateTab2 + cookieTab2.
	req2 := httptest.NewRequest(http.MethodGet, "/auth/callback?code=c2&state="+url.QueryEscape(stateTab2), nil)
	req2.AddCookie(cookieTab2)
	w2 := httptest.NewRecorder()
	h.HandleCallback(w2, req2)
	if loc := w2.Header().Get("Location"); !strings.Contains(loc, "/auth/complete#token=custom-tok-for-900001") {
		t.Errorf("active tab 2 callback location = %q, want /auth/complete with token", loc)
	}
}

// TestOAuth_ParallelCallbackRaceAndNoSecretLeaks races 10 parallel callbacks
// carrying the same state+cookie against a single-use Strava code exchange.
// At most one callback may succeed, and neither error redirects nor structured
// logs may leak the OAuth code, state, access/refresh tokens, or custom token.
func TestOAuth_ParallelCallbackRaceAndNoSecretLeaks(t *testing.T) {
	const (
		probeCode    = "strava-probe-oauth-code-98765"
		probeAccess  = "strava-probe-access-val-abcde"
		probeRefresh = "strava-probe-refresh-val-fghij"
	)
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{mu: &logMu, w: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug}))

	h := newLifecycleHandler(
		t,
		&oneShotStravaOAuth{
			resp: &StravaTokenResponse{
				AccessToken: probeAccess, RefreshToken: probeRefresh,
				ExpiresAt: 2000000000, Scope: "activity:read_all",
				Athlete: StravaAthlete{ID: 900002, FirstName: "Race"},
			},
		},
		mapConnectionResolver{"900002": legacyOwner("900002")},
		&syncTokenStore{},
		mapAllowlist{"900002": true},
		logger,
	)

	state, cookie := startOAuthState(t, h)
	var succeeded atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodGet, "/auth/callback?code="+probeCode+"&state="+url.QueryEscape(state), nil)
			req.AddCookie(cookie)
			w := httptest.NewRecorder()
			h.HandleCallback(w, req)

			loc := w.Header().Get("Location")
			if strings.Contains(loc, "/auth/complete#token=") {
				succeeded.Add(1)
				return
			}
			if !strings.Contains(loc, "/auth/error?error=exchange_failed") {
				t.Errorf("unexpected error redirect: %q", loc)
			}
			for _, leak := range []string{probeCode, state, probeAccess, probeRefresh} {
				if strings.Contains(loc, leak) {
					t.Errorf("error redirect leaked sensitive value %q: %q", leak, loc)
				}
			}
		})
	}
	wg.Wait()

	if got := succeeded.Load(); got != 1 {
		t.Errorf("parallel callbacks succeeded = %d, want exactly 1", got)
	}
	logs := logBuf.String()
	for _, leak := range []string{probeCode, state, probeAccess, probeRefresh, "custom-tok-for-"} {
		if strings.Contains(logs, leak) {
			t.Errorf("OAuth callback logs leaked sensitive value %q", leak)
		}
	}
}

// TestOAuth_TwoIdentityBindingAndReauthorization verifies that a legacy
// numeric UID and an independent nonnumeric UID stay strictly bound through
// resolution, allowlist check, token storage, and custom token minting, and
// that reauthorization updates tokens for the same owner without cross-binding.
func TestOAuth_TwoIdentityBindingAndReauthorization(t *testing.T) {
	const (
		uidA = "900000101"
		uidB = "uid-indep-nonnumeric-b9f2"
	)
	resolver := mapConnectionResolver{
		"900000101": legacyOwner(uidA),
		"900000202": {
			SchemaVersion: 1, UID: uidB, Provider: activityconnection.Provider,
			Subject: "900000202", Scopes: []string{}, Status: activityconnection.Active,
			Provenance: "oauth",
		},
	}
	allow := mapAllowlist{uidA: true, uidB: true}
	tokens := &syncTokenStore{}

	runLogin := func(athleteID int64, accessTok, scope string) string {
		h := newLifecycleHandler(
			t,
			&mockStravaOAuth{resp: &StravaTokenResponse{
				AccessToken: accessTok, RefreshToken: "ref-" + accessTok,
				ExpiresAt: 2000000000, Scope: scope,
				Athlete: StravaAthlete{ID: athleteID, FirstName: "Test"},
			}},
			resolver, tokens, allow, slog.New(slog.DiscardHandler),
		)
		state, cookie := startOAuthState(t, h)
		req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=ok&state="+url.QueryEscape(state), nil)
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		h.HandleCallback(w, req)
		return w.Header().Get("Location")
	}

	locA := runLogin(900000101, "tok-a-1", "read,activity:read_all")
	locB := runLogin(900000202, "tok-b-1", "activity:read_all")
	locBReauth := runLogin(900000202, "tok-b-2", "read,activity:read_all")

	if !strings.Contains(locA, "#token=custom-tok-for-"+uidA) {
		t.Errorf("user A redirect = %q, want custom token for %s", locA, uidA)
	}
	if !strings.Contains(locB, "#token=custom-tok-for-"+uidB) || !strings.Contains(locBReauth, "#token=custom-tok-for-"+uidB) {
		t.Errorf("user B redirects = %q / %q, want custom token for %s", locB, locBReauth, uidB)
	}
	wantWrites := []CredentialOwner{
		{UID: uidA, Subject: "900000101"},
		{UID: uidB, Subject: "900000202"},
		{UID: uidB, Subject: "900000202"},
	}
	if len(tokens.writes) != len(wantWrites) {
		t.Fatalf("writes = %+v, want %+v", tokens.writes, wantWrites)
	}
	for i, w := range wantWrites {
		if tokens.writes[i] != w {
			t.Errorf("write[%d] = %+v, want %+v", i, tokens.writes[i], w)
		}
	}
	if tokens.scopes[2] != "read,activity:read_all" {
		t.Errorf("reauth scope = %q, want read,activity:read_all", tokens.scopes[2])
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	_, _ = lw.w.Write(p)
	return len(p), nil
}
