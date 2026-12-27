package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
	"github.com/golang-jwt/jwt/v5"
)

// --- Mock implementations with call tracking ---

type mockStravaOAuth struct {
	resp         *StravaTokenResponse
	err          error
	authorizeURL string // if empty, defaults to Strava's real URL

	calledWith string // captures the code argument
}

func (m *mockStravaOAuth) ExchangeCode(_ context.Context, code string) (*StravaTokenResponse, error) {
	m.calledWith = code
	return m.resp, m.err
}

func (m *mockStravaOAuth) AuthorizeURL() string {
	if m.authorizeURL != "" {
		return m.authorizeURL
	}
	return "https://www.strava.com/oauth/authorize"
}

type mockTokenStore struct {
	writeErr error

	calledWith string // captures the app UID argument
	owner      CredentialOwner
	called     bool
}

func (m *mockTokenStore) WriteAuthData(_ context.Context, owner CredentialOwner, _ *stravatoken.Data, _ *AthleteProfile) error {
	m.called = true
	m.calledWith = owner.UID
	m.owner = owner
	return m.writeErr
}

type mockAllowlist struct {
	allowed bool
	err     error

	calledWith string
}

func (m *mockAllowlist) IsAllowed(_ context.Context, athleteID string) (bool, error) {
	m.calledWith = athleteID
	return m.allowed, m.err
}

const testIntent = "0123456789abcdef0123456789abcdef"

type mockFirebase struct {
	intent any
	token  string
	err    error

	calledWith string
}

func (m *mockFirebase) CustomTokenWithClaims(_ context.Context, uid string, claims map[string]any) (string, error) {
	m.intent = claims["login_intent"]
	m.calledWith = uid
	return m.token, m.err
}

type mockConnectionResolver struct {
	owner      *activityconnection.Record
	err        error
	calledWith string
}

func legacyOwner(subject string) activityconnection.Record {
	return activityconnection.Record{SchemaVersion: 1, UID: subject, Provider: activityconnection.Provider, Subject: subject, Scopes: []string{}, Status: activityconnection.Active, Provenance: activityconnection.LegacyUID, BootstrapID: "test"}
}

func (m *mockConnectionResolver) Resolve(_ context.Context, subject string) (activityconnection.Record, error) {
	m.calledWith = subject
	if m.owner != nil {
		return *m.owner, m.err
	}
	return legacyOwner(subject), m.err
}

// --- Helper ---

func newTestHandler(
	t *testing.T,
	strava StravaOAuthClient,
	tokens TokenStore,
	allow allowlist.Checker,
	firebase FirebaseAuthClient,
) *Handler {
	t.Helper()
	h, err := NewHandler(&HandlerConfig{
		Strava:       strava,
		Connections:  &mockConnectionResolver{},
		Tokens:       tokens,
		Allowlist:    allow,
		Firebase:     firebase,
		StateSecret:  []byte("test-secret-key-32-bytes-long!!!"),
		FrontendURL:  "https://app.example.com",
		ClientID:     "test-client-id",
		RedirectURI:  "https://api.example.com/auth/callback",
		RequireHTTPS: true,
		Logger:       gcplog.NewNoOpLogger(),
	})
	if err != nil {
		t.Fatalf("newTestHandler: %v", err)
	}
	return h
}

func addStateCookie(req *http.Request, h *Handler, value string) {
	req.AddCookie(&http.Cookie{
		Name:     h.stateCookie,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

// --- NewHandler validation tests ---

func TestNewHandler_URLValidation(t *testing.T) {
	baseCfg := HandlerConfig{
		Strava:      &mockStravaOAuth{},
		Connections: &mockConnectionResolver{},
		Tokens:      &mockTokenStore{},
		Allowlist:   &mockAllowlist{},
		Firebase:    &mockFirebase{},
		StateSecret: []byte("test-secret-key-32-bytes-long!!!"),
		ClientID:    "test-client-id",
		FrontendURL: "https://app.example.com",
		RedirectURI: "https://api.example.com/auth/callback",
		Logger:      gcplog.NewNoOpLogger(),
	}

	tests := []struct {
		name         string
		frontendURL  string
		redirectURI  string
		requireHTTPS bool
		wantErr      bool
	}{
		// Frontend URL validation
		{"frontend https in production", "https://app.example.com", "https://api.example.com/auth/callback", true, false},
		{"frontend http in local dev", "http://localhost:5173", "http://localhost:8080/auth/callback", false, false},
		{"frontend http in production rejected", "http://app.example.com", "https://api.example.com/auth/callback", true, true},
		{"frontend missing scheme rejected", "app.example.com", "https://api.example.com/auth/callback", false, true},
		{"frontend empty URL rejected", "", "https://api.example.com/auth/callback", false, true},

		// Redirect URI validation
		{"redirect https in production", "https://app.example.com", "https://api.example.com/auth/callback", true, false},
		{"redirect http in production rejected", "https://app.example.com", "http://api.example.com/auth/callback", true, true},
		{"redirect missing scheme rejected", "https://app.example.com", "api.example.com/auth/callback", true, true},
		{"redirect empty URI rejected", "https://app.example.com", "", true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := baseCfg
			cfg.FrontendURL = tt.frontendURL
			cfg.RedirectURI = tt.redirectURI
			cfg.RequireHTTPS = tt.requireHTTPS
			_, err := NewHandler(&cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewHandler() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestNewHandler_RejectsShortStateSecret(t *testing.T) {
	_, err := NewHandler(&HandlerConfig{StateSecret: []byte("too-short")})
	if err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
		t.Fatalf("NewHandler() error = %v, want minimum state-secret length rejection", err)
	}
}

// --- HandleInitiate tests ---

func TestHandleInitiate_CanonicalizesHostingAlias(t *testing.T) {
	h := newTestHandler(t,
		&mockStravaOAuth{},
		&mockTokenStore{},
		&mockAllowlist{},
		&mockFirebase{},
	)

	req := httptest.NewRequest(http.MethodGet, "https://alias.example.com/api/auth/strava", nil)
	req.Host = "evil.example"
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "http")
	req.Header.Set("Forwarded", "for=203.0.113.99;host=evil.example;proto=http")
	w := httptest.NewRecorder()
	h.HandleInitiate(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	if got, want := w.Header().Get("Location"), "https://app.example.com/auth/start"; got != want {
		t.Errorf("Location = %q, want canonical callback-origin URL %q", got, want)
	}
	if got := w.Header().Values("Set-Cookie"); len(got) != 0 {
		t.Errorf("alias redirect unexpectedly minted state cookie: %v", got)
	}
}

func TestHandleInitiateForwardsOnlyValidIntent(t *testing.T) {
	h := newTestHandler(t, &mockStravaOAuth{}, &mockTokenStore{}, &mockAllowlist{}, &mockFirebase{})
	for _, tc := range []struct{ intent, want string }{
		{testIntent, "https://api.example.com/auth/strava/start?intent=" + testIntent},
		{"bad", "https://app.example.com/auth/error?error=invalid_state"},
	} {
		w := httptest.NewRecorder()
		h.HandleInitiate(w, httptest.NewRequest(http.MethodGet, "/auth/strava?intent="+tc.intent+"&redirect=https://evil.example", nil))
		if got := w.Header().Get("Location"); got != tc.want {
			t.Errorf("Location = %q, want %q", got, tc.want)
		}
	}
}

func TestHandleInitiateStartRequiresIntent(t *testing.T) {
	h := newTestHandler(t, &mockStravaOAuth{}, &mockTokenStore{}, &mockAllowlist{}, &mockFirebase{})
	for _, suffix := range []string{"", "?intent=bad"} {
		w := httptest.NewRecorder()
		h.HandleInitiateStart(w, httptest.NewRequest(http.MethodGet, "/auth/strava/start"+suffix, nil))
		if !strings.HasSuffix(w.Header().Get("Location"), "error=invalid_state") || len(w.Result().Cookies()) != 0 {
			t.Fatal("bad intent reached OAuth state issuance")
		}
	}
}

func TestHandleInitiateStart(t *testing.T) {
	h := newTestHandler(t,
		&mockStravaOAuth{},
		&mockTokenStore{},
		&mockAllowlist{},
		&mockFirebase{},
	)

	req := httptest.NewRequest(http.MethodGet, "/auth/strava/start?intent="+testIntent, nil)
	w := httptest.NewRecorder()

	h.HandleInitiateStart(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("expected status %d, got %d", http.StatusFound, w.Code)
	}

	location := w.Header().Get("Location")
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("failed to parse Location header: %v", err)
	}

	if u.Host != "www.strava.com" {
		t.Errorf("expected host www.strava.com, got %s", u.Host)
	}
	if u.Path != "/oauth/authorize" {
		t.Errorf("expected path /oauth/authorize, got %s", u.Path)
	}

	query := u.Query()
	checks := map[string]string{
		"client_id":       "test-client-id",
		"redirect_uri":    "https://api.example.com/auth/callback",
		"response_type":   "code",
		"scope":           "activity:read_all",
		"approval_prompt": "auto",
	}
	for key, want := range checks {
		if got := query.Get(key); got != want {
			t.Errorf("query param %s = %q, want %q", key, got, want)
		}
	}

	if query.Get("state") == "" {
		t.Error("expected non-empty state parameter")
	}

	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one OAuth state cookie, got %d", len(cookies))
	}
	stateCookie := cookies[0]
	if stateCookie.Name != stateCookieName || stateCookie.Value != query.Get(paramState) {
		t.Errorf("state cookie = %q/%q, want %q/query state", stateCookie.Name, stateCookie.Value, stateCookieName)
	}
	if !stateCookie.HttpOnly || !stateCookie.Secure || stateCookie.SameSite != http.SameSiteLaxMode || stateCookie.Path != "/" {
		t.Errorf("state cookie security attributes not hardened: %+v", stateCookie)
	}
}

func TestHandleInitiateStart_MergesExistingQueryParams(t *testing.T) {
	// When AuthorizeURL() returns a URL with existing query params (like the mock
	// adapter's "?code=mock-dev-code"), HandleInitiateStart must merge its params
	// without dropping the existing ones.
	callbackURL := "http://localhost:8084/auth/callback?code=mock-dev-code"
	h := newTestHandler(t,
		&mockStravaOAuth{authorizeURL: callbackURL},
		&mockTokenStore{},
		&mockAllowlist{},
		&mockFirebase{},
	)

	req := httptest.NewRequest(http.MethodGet, "/auth/strava/start?intent="+testIntent, nil)
	w := httptest.NewRecorder()

	h.HandleInitiateStart(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("expected status %d, got %d", http.StatusFound, w.Code)
	}

	location := w.Header().Get("Location")
	u, err := url.Parse(location)
	if err != nil {
		t.Fatalf("failed to parse Location header: %v", err)
	}

	// Should redirect to the callback URL, not Strava
	if u.Host != "localhost:8084" {
		t.Errorf("expected host localhost:8084, got %s", u.Host)
	}
	if u.Path != "/auth/callback" {
		t.Errorf("expected path /auth/callback, got %s", u.Path)
	}

	query := u.Query()

	// The pre-existing "code" param from AuthorizeURL must survive the merge
	if got := query.Get("code"); got != "mock-dev-code" {
		t.Errorf("existing query param code = %q, want %q", got, "mock-dev-code")
	}

	// Handler-added params must also be present
	checks := map[string]string{
		"client_id":       "test-client-id",
		"redirect_uri":    "https://api.example.com/auth/callback",
		"response_type":   "code",
		"scope":           "activity:read_all",
		"approval_prompt": "auto",
	}
	for key, want := range checks {
		if got := query.Get(key); got != want {
			t.Errorf("query param %s = %q, want %q", key, got, want)
		}
	}

	if query.Get("state") == "" {
		t.Error("expected non-empty state parameter")
	}
}

// TestFirebaseHostingStateCookieRoundTrip models Hosting's documented cookie
// transport: rewritten responses/requests retain only the reserved __session
// cookie. The browser jar, rather than a test-authored AddCookie call, carries
// the handler's Set-Cookie into the callback. This would fail with the former
// __Host-desirelines_oauth_state name even though the direct handler tests pass.
func TestFirebaseHostingStateCookieRoundTrip(t *testing.T) {
	strava := &mockStravaOAuth{err: errors.New("expected exchange stop")}
	h, err := NewHandler(&HandlerConfig{
		Strava:      strava,
		Connections: &mockConnectionResolver{},
		Tokens:      &mockTokenStore{},
		Allowlist:   &mockAllowlist{},
		Firebase:    &mockFirebase{},
		StateSecret: []byte("test-secret-key-32-bytes-long!!!"),
		FrontendURL: "http://frontend.example",
		ClientID:    "test-client-id",
		RedirectURI: "http://canonical.example/api/auth/callback",
		Logger:      gcplog.NewNoOpLogger(),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}

	startURL, err := url.Parse("http://canonical.example/api/auth/strava/start?intent=" + testIntent)
	if err != nil {
		t.Fatalf("parse start URL: %v", err)
	}
	startReq := httptest.NewRequest(http.MethodGet, startURL.String(), nil)
	startW := httptest.NewRecorder()
	h.HandleInitiateStart(startW, startReq)

	stravaRedirect, err := url.Parse(startW.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Strava redirect: %v", err)
	}
	state := stravaRedirect.Query().Get(paramState)
	if state == "" {
		t.Fatal("state missing from Strava redirect")
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	var hostingForwarded []*http.Cookie
	for _, cookie := range startW.Result().Cookies() {
		if cookie.Name == "__session" {
			hostingForwarded = append(hostingForwarded, cookie)
		}
	}
	jar.SetCookies(startURL, hostingForwarded)

	callbackURL, err := url.Parse("http://canonical.example/api/auth/callback?code=auth-code&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatalf("parse callback URL: %v", err)
	}
	callbackReq := httptest.NewRequest(http.MethodGet, callbackURL.String(), nil)
	// Model Hosting's request-side filter as well: only __session reaches the
	// rewritten Cloud Run request.
	for _, cookie := range jar.Cookies(callbackURL) {
		if cookie.Name == "__session" {
			callbackReq.AddCookie(cookie)
		}
	}
	callbackW := httptest.NewRecorder()
	h.HandleCallback(callbackW, callbackReq)

	if got := callbackW.Header().Get("Location"); !strings.Contains(got, "error=exchange_failed") {
		t.Fatalf("callback Location = %q, want exchange_failed (state cookie survived Hosting)", got)
	}
	if strava.calledWith != "auth-code" {
		t.Errorf("ExchangeCode called with %q, want auth-code", strava.calledWith)
	}
}

// TestStateCookieIsSingleUse replays a state from the same browser after its
// first callback. The first callback clears the cookie, so the replay arrives
// without one and is rejected before any code exchange, even inside the
// state's validity window.
func TestStateCookieIsSingleUse(t *testing.T) {
	strava := &mockStravaOAuth{err: errors.New("expected exchange stop")}
	h, err := NewHandler(&HandlerConfig{
		Strava:      strava,
		Connections: &mockConnectionResolver{},
		Tokens:      &mockTokenStore{},
		Allowlist:   &mockAllowlist{},
		Firebase:    &mockFirebase{},
		StateSecret: []byte("test-secret-key-32-bytes-long!!!"),
		FrontendURL: "http://frontend.example",
		ClientID:    "test-client-id",
		RedirectURI: "http://canonical.example/api/auth/callback",
		Logger:      gcplog.NewNoOpLogger(),
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}

	startURL, err := url.Parse("http://canonical.example/api/auth/strava/start?intent=" + testIntent)
	if err != nil {
		t.Fatalf("parse start URL: %v", err)
	}
	startW := httptest.NewRecorder()
	h.HandleInitiateStart(startW, httptest.NewRequest(http.MethodGet, startURL.String(), nil))
	jar.SetCookies(startURL, startW.Result().Cookies())
	stravaRedirect, err := url.Parse(startW.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse Strava redirect: %v", err)
	}
	state := stravaRedirect.Query().Get(paramState)
	if state == "" {
		t.Fatal("state missing from Strava redirect")
	}

	callbackURL, err := url.Parse("http://canonical.example/api/auth/callback?code=auth-code&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatalf("parse callback URL: %v", err)
	}
	callback := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, callbackURL.String(), nil)
		for _, cookie := range jar.Cookies(callbackURL) {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.HandleCallback(w, req)
		jar.SetCookies(callbackURL, w.Result().Cookies())
		return w
	}

	if got := callback().Header().Get("Location"); !strings.Contains(got, "error=exchange_failed") {
		t.Fatalf("first callback Location = %q, want exchange_failed (state accepted)", got)
	}
	strava.calledWith = ""

	if got := callback().Header().Get("Location"); !strings.Contains(got, "error=invalid_state") {
		t.Fatalf("replayed callback Location = %q, want invalid_state", got)
	}
	if strava.calledWith != "" {
		t.Errorf("replayed state reached ExchangeCode with %q", strava.calledWith)
	}
}

// --- HandleCallback tests ---

func TestHandleCallback(t *testing.T) {
	stateSecret := []byte("test-secret-key-32-bytes-long!!!")

	validState, err := generateState(stateSecret, testIntent)
	if err != nil {
		t.Fatalf("failed to generate state: %v", err)
	}

	// Create an expired state token for the expiry test
	expiredClaims := jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-1 * time.Minute)),
		IssuedAt:  jwt.NewNumericDate(time.Now().Add(-6 * time.Minute)),
		ID:        "expired-nonce",
	}
	expiredToken := jwt.NewWithClaims(jwt.SigningMethodHS256, expiredClaims)
	expiredState, err := expiredToken.SignedString(stateSecret)
	if err != nil {
		t.Fatalf("failed to create expired state: %v", err)
	}

	// #nosec G101 - mock response data for testing
	validTokenResp := &StravaTokenResponse{
		AccessToken:  "strava-access-token",
		RefreshToken: "strava-refresh-token",
		ExpiresAt:    1234567890,
		Scope:        "read,activity:read_all",
		Athlete: StravaAthlete{
			ID:        12345,
			FirstName: "Jane",
			LastName:  "Doe",
			Profile:   "https://strava.com/avatar.jpg",
		},
	}

	// #nosec G101 - mock response data for testing
	insufficientScopeResp := &StravaTokenResponse{
		AccessToken:  "strava-access-token",
		RefreshToken: "strava-refresh-token",
		ExpiresAt:    1234567890,
		Scope:        "read", // Missing activity:read_all
		Athlete: StravaAthlete{
			ID:        12345,
			FirstName: "Jane",
			LastName:  "Doe",
			Profile:   "https://strava.com/avatar.jpg",
		},
	}

	// #nosec G101 - mock response data for testing
	zeroAthleteResp := &StravaTokenResponse{
		AccessToken:  "strava-access-token",
		RefreshToken: "strava-refresh-token",
		ExpiresAt:    1234567890,
		Scope:        "read,activity:read_all",
		Athlete:      StravaAthlete{ID: 0},
	}

	tests := []struct {
		name         string
		query        string
		strava       *mockStravaOAuth
		tokens       *mockTokenStore
		allowlist    *mockAllowlist
		firebase     *mockFirebase
		wantStatus   int
		wantLocation string // substring match
		omitCookie   bool
		cookieValue  string
	}{
		{
			name:         "happy path (scope in JSON)",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: validTokenResp},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{allowed: true},
			firebase:     &mockFirebase{token: "firebase-custom-token"},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/complete#token=firebase-custom-token",
		},
		{
			name:  "scope missing from JSON, falls back to query param",
			query: "code=auth-code&state=" + validState + "&scope=activity:read_all",
			strava: &mockStravaOAuth{resp: &StravaTokenResponse{
				AccessToken:  "tok",
				RefreshToken: "ref",
				ExpiresAt:    12345678,
				Athlete:      StravaAthlete{ID: 12345},
			}},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{allowed: true},
			firebase:     &mockFirebase{token: "fb-token"},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/complete#token=fb-token",
		},
		{
			name:         "insufficient scope in JSON, no query param",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: insufficientScopeResp},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=insufficient_scope",
		},
		{
			name:  "insufficient scope in query param fallback",
			query: "code=auth-code&state=" + validState + "&scope=read",
			strava: &mockStravaOAuth{resp: &StravaTokenResponse{
				AccessToken:  "tok",
				RefreshToken: "ref",
				ExpiresAt:    12345678,
				Athlete:      StravaAthlete{ID: 12345},
			}},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=insufficient_scope",
		},
		{
			name:  "insufficient scope (JSON response preferred over query param)",
			query: "code=auth-code&state=" + validState + "&scope=activity:read_all",
			strava: &mockStravaOAuth{resp: &StravaTokenResponse{
				AccessToken:  "tok",
				RefreshToken: "ref",
				ExpiresAt:    12345678,
				Scope:        "read",
				Athlete:      StravaAthlete{ID: 12345},
			}},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=insufficient_scope",
		},
		{
			name:         "user denied access",
			query:        "error=access_denied&state=" + validState,
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=access_denied",
		},
		{
			name:         "valid signed state without browser cookie",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=invalid_state",
			omitCookie:   true,
		},
		{
			name:         "valid signed state with mismatched browser cookie",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=invalid_state",
			cookieValue:  "attacker-state",
		},
		{
			name:         "error callback without browser cookie",
			query:        "error=access_denied&state=" + validState,
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=invalid_state",
			omitCookie:   true,
		},
		{
			name:         "invalid state",
			query:        "code=auth-code&state=bad-state",
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=invalid_state",
		},
		{
			name:         "expired state",
			query:        "code=auth-code&state=" + expiredState,
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=invalid_state",
		},
		{
			name:         "missing code",
			query:        "state=" + validState,
			strava:       &mockStravaOAuth{},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=missing_code",
		},
		{
			name:         "strava exchange error",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{err: errors.New("strava down")},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=exchange_failed",
		},
		{
			name:         "zero athlete ID from Strava",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: zeroAthleteResp},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=exchange_failed",
		},
		{
			name:         "not on allowlist",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: validTokenResp},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{allowed: false},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=not_invited",
		},
		{
			name:         "allowlist check error",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: validTokenResp},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{err: errors.New("firestore down")},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=server_error",
		},
		{
			name:         "frozen legacy admission does not mint a sign-in token",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: validTokenResp},
			tokens:       &mockTokenStore{writeErr: activityconnection.ErrAdmissionDenied},
			allowlist:    &mockAllowlist{allowed: true},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=not_invited",
		},
		{
			name:         "write auth data error",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: validTokenResp},
			tokens:       &mockTokenStore{writeErr: errors.New("firestore write failed")},
			allowlist:    &mockAllowlist{allowed: true},
			firebase:     &mockFirebase{},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=server_error",
		},
		{
			name:         "firebase token creation error",
			query:        "code=auth-code&state=" + validState,
			strava:       &mockStravaOAuth{resp: validTokenResp},
			tokens:       &mockTokenStore{},
			allowlist:    &mockAllowlist{allowed: true},
			firebase:     &mockFirebase{err: errors.New("firebase down")},
			wantStatus:   http.StatusFound,
			wantLocation: "/auth/error?error=server_error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHandler(t, tt.strava, tt.tokens, tt.allowlist, tt.firebase)

			req := httptest.NewRequest(http.MethodGet, "/auth/callback?"+tt.query, nil)
			if !tt.omitCookie {
				cookieValue := tt.cookieValue
				if cookieValue == "" {
					cookieValue = req.URL.Query().Get(paramState)
				}
				addStateCookie(req, h, cookieValue)
			}
			w := httptest.NewRecorder()

			h.HandleCallback(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}

			location := w.Header().Get("Location")
			if tt.wantLocation != "" && !strings.Contains(location, tt.wantLocation) {
				t.Errorf("Location = %q, want substring %q", location, tt.wantLocation)
			}
		})
	}
}

// TestValidateScope_AcceptsBothCommaAndSpaceSeparated drives the OAuth callback flow
// with a variety of scope formats to confirm the parser handles both Strava's actual
// comma-separated format and the RFC 6749 §3.3 space-separated format. If Strava ever
// switches to spec-compliant space-separated scopes, this test guards against silent
// regressions where every login would fail with "insufficient_scope".
func TestValidateScope_AcceptsBothCommaAndSpaceSeparated(t *testing.T) {
	stateSecret := []byte("test-secret-key-32-bytes-long!!!")
	validState, err := generateState(stateSecret, testIntent)
	if err != nil {
		t.Fatalf("failed to generate state: %v", err)
	}

	cases := []struct {
		name         string
		grantedScope string
		wantOK       bool
	}{
		{"strava-actual-comma", "activity:read_all,activity:write", true},
		{"rfc6749-space", "activity:read_all activity:write", true},
		{"comma-with-spaces", "activity:read_all, activity:write", true},
		{"single-scope", "activity:read_all", true},
		{"missing-required", "activity:write,profile:read", false},
		{"empty", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tokenResp := &StravaTokenResponse{
				AccessToken:  "access-tok",
				RefreshToken: "refresh-tok",
				ExpiresAt:    9999999999,
				Scope:        tc.grantedScope,
				Athlete:      StravaAthlete{ID: 12345},
			}
			h := newTestHandler(t,
				&mockStravaOAuth{resp: tokenResp},
				&mockTokenStore{},
				&mockAllowlist{allowed: true},
				&mockFirebase{token: "fb-token"},
			)

			// When Scope is empty in the JSON, validateScope falls back to the
			// query-param "scope". Drive the test through the empty-query-param
			// path so the JSON value is the only signal exercised.
			req := httptest.NewRequest(http.MethodGet,
				"/auth/callback?code=auth-code&state="+validState, nil)
			addStateCookie(req, h, validState)
			w := httptest.NewRecorder()
			h.HandleCallback(w, req)

			if w.Code != http.StatusFound {
				t.Fatalf("status = %d, want %d", w.Code, http.StatusFound)
			}

			location := w.Header().Get("Location")
			if tc.wantOK {
				if strings.Contains(location, "/auth/error") {
					t.Errorf("expected success redirect, got error redirect: %q", location)
				}
				if !strings.Contains(location, "/auth/complete") {
					t.Errorf("expected /auth/complete redirect, got: %q", location)
				}
			} else if !strings.Contains(location, "/auth/error?error=insufficient_scope") {
				t.Errorf("expected insufficient_scope error redirect, got: %q", location)
			}
		})
	}
}

func TestHandleCallback_HappyPathVerifiesArguments(t *testing.T) {
	stateSecret := []byte("test-secret-key-32-bytes-long!!!")

	validState, err := generateState(stateSecret, testIntent)
	if err != nil {
		t.Fatalf("failed to generate state: %v", err)
	}

	stravaMock := &mockStravaOAuth{resp: &StravaTokenResponse{
		AccessToken:  "access-tok",
		RefreshToken: "refresh-tok",
		ExpiresAt:    9999999999,
		Scope:        "read,activity:read_all",
		Athlete: StravaAthlete{
			ID:        67890,
			FirstName: "Alice",
			LastName:  "Smith",
			Profile:   "https://strava.com/alice.jpg",
		},
	}}
	tokensMock := &mockTokenStore{}
	allowlistMock := &mockAllowlist{allowed: true}
	firebaseMock := &mockFirebase{token: "fb-token"}

	h := newTestHandler(t, stravaMock, tokensMock, allowlistMock, firebaseMock)

	req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=the-code&state="+validState, nil)
	addStateCookie(req, h, validState)
	w := httptest.NewRecorder()
	h.HandleCallback(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", http.StatusFound, w.Code)
	}

	// Verify the code was passed to Strava
	if stravaMock.calledWith != "the-code" {
		t.Errorf("ExchangeCode called with %q, want %q", stravaMock.calledWith, "the-code")
	}

	// Verify the athlete ID was passed correctly to all downstream services
	const wantAthleteID = "67890"

	if allowlistMock.calledWith != wantAthleteID {
		t.Errorf("IsAllowed called with %q, want %q", allowlistMock.calledWith, wantAthleteID)
	}

	if firebaseMock.calledWith != wantAthleteID {
		t.Errorf("CustomToken called with %q, want %q", firebaseMock.calledWith, wantAthleteID)
	}

	// Verify WriteAuthData was called with the right athlete ID
	if !tokensMock.called {
		t.Fatal("expected WriteAuthData to be called")
	}
	if tokensMock.calledWith != wantAthleteID {
		t.Errorf("WriteAuthData called with %q, want %q", tokensMock.calledWith, wantAthleteID)
	}
}
