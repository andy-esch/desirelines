package apigateway_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"firebase.google.com/go/v4/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil/routertest"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/apigateway/pkg/cors"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
)

type unadmittedLogin struct{}

// The token is the UID.
func (unadmittedLogin) VerifyIDTokenAndCheckRevoked(_ context.Context, token string) (*auth.Token, error) {
	return &auth.Token{UID: token}, nil
}

// perLogin allows burst requests per verified login, as the gateway does.
func perLogin(t *testing.T, burst int, logger *slog.Logger) *ratelimit.Limiter {
	t.Helper()
	return ratelimit.New(t.Context(), &ratelimit.Config{Rate: 0.001, Burst: burst, KeyFunc: func(r *http.Request) string {
		session, _ := middleware.GetSession(r.Context())
		return session.UID
	}}, logger)
}

// The admission route sits outside the app-access check, so it must bring its own
// login check, cache policy and rate limit.
func TestAdmissionRouteProtections(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	identity, err := middleware.NewIdentityMiddleware(unadmittedLogin{}, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	corsHandler, err := cors.NewHandler([]string{"https://app.example.com"}, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	handlers := routertest.NewHandlers(&testutil.ActivityRepository{}, logger)
	handlers.Admission = routertest.IdentityHandler(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	})
	router := server.NewRouter(
		&server.RouterConfig{
			CORSHandler:         corsHandler,
			AuthMiddleware:      &testutil.AuthMiddleware{Block: true},
			IdentityMiddleware:  identity,
			IdentityRateLimiter: perLogin(t, 1, logger),
		},
		handlers,
		logger,
	)
	for _, step := range []struct {
		name, method, token string
		status, calls       int
	}{
		{"wrong method", http.MethodGet, "token", http.StatusMethodNotAllowed, 0},
		{"no token", http.MethodPost, "", http.StatusUnauthorized, 0},
		{"verified login", http.MethodPost, "token", http.StatusOK, 1},
		{"over the limit", http.MethodPost, "token", http.StatusTooManyRequests, 1},
		{"another login at the same address", http.MethodPost, "other", http.StatusOK, 2},
	} {
		r := httptest.NewRequestWithContext(t.Context(), step.method, "/v1/identity/admission", http.NoBody)
		r.RemoteAddr = "10.0.0.1:1234"
		if step.token != "" {
			r.Header.Set("Authorization", "Bearer "+step.token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != step.status || calls != step.calls {
			t.Errorf("%s: status %d with %d handler calls, want %d with %d", step.name, w.Code, calls, step.status, step.calls)
		}
		if step.method == http.MethodPost && w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: response can be cached", step.name)
		}
	}

	preflight := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/v1/identity/admission", http.NoBody)
	preflight.Header.Set("Origin", "https://app.example.com")
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPost)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, preflight)
	if !strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), http.MethodPost) {
		t.Errorf("browser preflight = %d %v", w.Code, w.Header())
	}
}

// Deletion must work after access has ended, so it shares admission's protections.
// Without a configured handler the route doesn't exist.
func TestAccountDeletionRoute(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	identity, err := middleware.NewIdentityMiddleware(unadmittedLogin{}, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	corsHandler, err := cors.NewHandler([]string{"https://app.example.com"}, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		token   string
		status  int
	}{
		{"off", false, "token", http.StatusNotFound},
		{"on", true, "token", http.StatusOK},
		{"no token", true, "", http.StatusUnauthorized},
	} {
		handlers := routertest.NewHandlers(&testutil.ActivityRepository{}, logger)
		if !tc.enabled {
			handlers.AccountDeletion = nil
		}
		router := server.NewRouter(
			&server.RouterConfig{
				CORSHandler:         corsHandler,
				AuthMiddleware:      &testutil.AuthMiddleware{Block: true},
				IdentityMiddleware:  identity,
				IdentityRateLimiter: perLogin(t, 1, logger),
			},
			handlers,
			logger,
		)
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/identity/deletion", http.NoBody)
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.name, w.Code, tc.status)
		}
		if tc.enabled && w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: response can be cached", tc.name)
		}
		if tc.status == http.StatusOK {
			w = httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != http.StatusTooManyRequests {
				t.Errorf("%s: second request got %d, want the login's rate limit", tc.name, w.Code)
			}
		}
	}
}

// Every page load by an email login needs admission, so strangers at the same address must
// not be able to use up its limit, whichever route they flood.
func TestStrangersCannotBlockAdmission(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	identity, err := middleware.NewIdentityMiddleware(unadmittedLogin{}, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	corsHandler, err := cors.NewHandler([]string{"https://app.example.com"}, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	perAddress := func(skip func(*http.Request) bool) *ratelimit.Limiter {
		return ratelimit.New(t.Context(), &ratelimit.Config{Rate: 0.001, Burst: 1, Skip: skip}, logger)
	}
	handlers := routertest.NewHandlers(&testutil.ActivityRepository{}, logger)
	handlers.Admission = routertest.IdentityHandler(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	router := server.NewRouter(&server.RouterConfig{
		CORSHandler: corsHandler, AuthMiddleware: &testutil.AuthMiddleware{Block: true}, IdentityMiddleware: identity,
		RateLimiter: perAddress(server.HasPerLoginLimit), AuthRateLimiter: perAddress(nil),
		SignInLinkRateLimiter: perAddress(nil), IdentityRateLimiter: perLogin(t, 1, logger),
	}, handlers, logger)
	request := func(method, path, token string) int {
		r := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
		r.RemoteAddr = "10.0.0.1:1234"
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w.Code
	}
	for range 5 {
		request(http.MethodGet, "/health", "")
		request(http.MethodGet, "/auth/strava/start", "")
		request(http.MethodPost, "/v1/identity/sign-in-link", "")
		request(http.MethodPost, "/v1/identity/admission", "")
		request(http.MethodPost, "/v1/identity/deletion", "")
	}
	if code := request(http.MethodGet, "/health", ""); code != http.StatusTooManyRequests {
		t.Fatalf("the flood didn't reach the per-address limit: %d", code)
	}
	if code := request(http.MethodPost, "/v1/identity/admission", "person"); code != http.StatusOK {
		t.Errorf("admission got %d after a flood, want 200", code)
	}
}

// Anyone can ask for a link, so the route needs a rate limit of its own: using it up must
// not block admission, which every signed-in page load needs.
func TestSignInLinkRouteProtections(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	corsHandler, err := cors.NewHandler([]string{"https://app.example.com"}, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	blocked := &testutil.AuthMiddleware{Block: true}
	router := server.NewRouter(&server.RouterConfig{
		CORSHandler: corsHandler, AuthMiddleware: blocked, IdentityMiddleware: blocked,
		AuthRateLimiter:       ratelimit.New(t.Context(), &ratelimit.Config{Rate: 0.001, Burst: 1}, logger),
		SignInLinkRateLimiter: ratelimit.New(t.Context(), &ratelimit.Config{Rate: 0.001, Burst: 1}, logger),
	}, routertest.NewHandlers(&testutil.ActivityRepository{}, logger), logger)
	for _, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/identity/sign-in-link", http.NoBody))
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("status %d, cache %q; want %d and no-store", w.Code, w.Header().Get("Cache-Control"), want)
		}
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/identity/admission", http.NoBody))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("admission got %d after a flood of link requests, want it to reach the login check", w.Code)
	}
}
