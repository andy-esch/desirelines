package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil"
	"github.com/andy-esch/desirelines/packages/apigateway/pkg/cors"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// Test RespondJSON
func TestRespondJSON(t *testing.T) {
	logger := slog.Default()

	t.Run("writes correct status and content type", func(t *testing.T) {
		w := httptest.NewRecorder()

		data := map[string]string{"message": "hello"}
		RespondJSON(w, http.StatusOK, data, logger)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
		}

		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want %q", ct, "application/json")
		}
	})

	t.Run("encodes struct to JSON", func(t *testing.T) {
		w := httptest.NewRecorder()

		type TestData struct {
			Name  string `json:"name"`
			Count int    `json:"count"`
		}
		data := TestData{Name: "test", Count: 42}
		RespondJSON(w, http.StatusOK, data, logger)

		var result TestData
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("failed to unmarshal response: %v", err)
		}
		if result.Name != "test" || result.Count != 42 {
			t.Errorf("response = %+v, want %+v", result, data)
		}
	})

	t.Run("handles various status codes", func(t *testing.T) {
		codes := []int{
			http.StatusOK,
			http.StatusCreated,
			http.StatusAccepted,
			http.StatusNoContent,
		}

		for _, code := range codes {
			w := httptest.NewRecorder()

			RespondJSON(w, code, nil, logger)

			if w.Code != code {
				t.Errorf("status for %d = %d", code, w.Code)
			}
		}
	})
}

// Test RespondRawJSON
func TestRespondRawJSON(t *testing.T) {
	logger := slog.Default()

	t.Run("writes raw JSON bytes", func(t *testing.T) {
		w := httptest.NewRecorder()

		rawJSON := []byte(`{"raw":"data","number":123}`)
		RespondRawJSON(w, http.StatusOK, rawJSON, logger)

		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
		}

		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want %q", ct, "application/json")
		}

		if w.Body.String() != string(rawJSON) {
			t.Errorf("body = %q, want %q", w.Body.String(), string(rawJSON))
		}
	})

	t.Run("does not double-encode JSON", func(t *testing.T) {
		w := httptest.NewRecorder()

		// Pre-marshaled JSON
		rawJSON := []byte(`{"key":"value"}`)
		RespondRawJSON(w, http.StatusOK, rawJSON, logger)

		// Should be exactly the same, not escaped/quoted
		if w.Body.String() != `{"key":"value"}` {
			t.Errorf("body = %q, should not be double-encoded", w.Body.String())
		}
	})
}

// Test CORSMiddleware
func TestCORSMiddleware(t *testing.T) {
	logger := slog.Default()

	t.Run("handles OPTIONS preflight", func(t *testing.T) {
		c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
		if err != nil {
			t.Fatalf("cors.NewHandler: %v", err)
		}
		middleware := CORSMiddleware(c)

		nextCalled := false
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nextCalled = true
		})

		req := corsRequest(http.MethodOptions, "/test")
		w := httptest.NewRecorder()

		middleware(next).ServeHTTP(w, req)

		if nextCalled {
			t.Error("next handler should not be called for OPTIONS request")
		}
		if w.Code != http.StatusNoContent {
			t.Errorf("status = %d, want %d", w.Code, http.StatusNoContent)
		}
	})

	t.Run("passes through non-OPTIONS requests", func(t *testing.T) {
		c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
		if err != nil {
			t.Fatalf("cors.NewHandler: %v", err)
		}
		middleware := CORSMiddleware(c)

		nextCalled := false
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nextCalled = true
			w.WriteHeader(http.StatusOK)
		})

		req := corsRequest(http.MethodGet, "/test")
		w := httptest.NewRecorder()

		middleware(next).ServeHTTP(w, req)

		if !nextCalled {
			t.Error("next handler should be called for GET request")
		}
	})

	t.Run("sets CORS headers before handler", func(t *testing.T) {
		c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
		if err != nil {
			t.Fatalf("cors.NewHandler: %v", err)
		}
		middleware := CORSMiddleware(c)

		var corsHeaderSet bool
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Check if CORS header was set before this handler ran
			corsHeaderSet = w.Header().Get("Access-Control-Allow-Origin") != ""
		})

		req := corsRequest(http.MethodGet, "/test")
		w := httptest.NewRecorder()

		middleware(next).ServeHTTP(w, req)

		if !corsHeaderSet {
			t.Error("CORS headers should be set before next handler runs")
		}
	})
}

func TestSecurityHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(w, req)

	wants := map[string]string{
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'; base-uri 'none'",
		"Permissions-Policy":      "camera=(), microphone=(), geolocation=(), payment=(), usb=()",
		"Referrer-Policy":         "no-referrer",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"X-XSS-Protection":        "0",
	}
	for name, want := range wants {
		if got := w.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// corsRequest builds a request with the test Origin header preset, matching the
// allowed origin used throughout these tests.
func corsRequest(method, path string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Origin", "https://example.com")
	return req
}

// noopAuthRoutes returns AuthenticatedRoutes with no-op handlers for testing.
func noopAuthRoutes() AuthenticatedRoutes {
	return AuthenticatedRoutes{
		GetMetadata:     func(w http.ResponseWriter, r *http.Request) {},
		GetMetrics:      func(w http.ResponseWriter, r *http.Request) {},
		GetSource:       func(w http.ResponseWriter, r *http.Request) {},
		GetMapTile:      func(w http.ResponseWriter, r *http.Request) {},
		GetMapRegions:   func(w http.ResponseWriter, r *http.Request) {},
		ListActivities:  func(w http.ResponseWriter, r *http.Request) {},
		GetActivityByID: func(w http.ResponseWriter, r *http.Request) {},
	}
}

// newTestRouter creates a router with no-op handlers for testing
func newTestRouter(c *cors.Handler, auth *testutil.AuthMiddleware, logger *slog.Logger) chi.Router {
	return NewRouter(
		RouterConfig{CORSHandler: c, AuthMiddleware: auth},
		PublicRoutes{
			Health:      func(w http.ResponseWriter, r *http.Request) {},
			Ready:       func(w http.ResponseWriter, r *http.Request) {},
			SportConfig: func(w http.ResponseWriter, r *http.Request) {},
		},
		noopAuthRoutes(),
		logger,
	)
}

// Test NewRouter route registration
func TestNewRouter_RouteRegistration(t *testing.T) {
	logger := slog.Default()

	tests := []struct {
		name         string
		method       string
		path         string
		wantAuthCall bool
	}{
		{"health endpoint (public)", http.MethodGet, "/health", false},
		{"ready endpoint (public)", http.MethodGet, "/ready", false},
		{"sports config (public)", http.MethodGet, "/v1/sports/config", false},
		{"metadata (auth)", http.MethodGet, "/v1/activities/2024/metadata", true},
		{"metrics (auth)", http.MethodGet, "/v1/activities/2024/metrics", true},
		{"source (auth)", http.MethodGet, "/v1/activities/2024/source", true},
		{"list activities (auth)", http.MethodGet, "/v1/activities", true},
		{"get activity by ID (auth)", http.MethodGet, "/v1/activities/123", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
			if err != nil {
				t.Fatalf("cors.NewHandler: %v", err)
			}
			auth := &testutil.AuthMiddleware{}
			router := newTestRouter(c, auth, logger)

			req := corsRequest(tt.method, tt.path)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if auth.Called() != tt.wantAuthCall {
				t.Errorf("auth.Called() = %v, want %v", auth.Called(), tt.wantAuthCall)
			}
		})
	}
}

// Test auth middleware blocks unauthorized
func TestNewRouter_AuthBlocking(t *testing.T) {
	logger := slog.Default()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	auth := &testutil.AuthMiddleware{Block: true}

	handlerCalled := false
	authRoutes := noopAuthRoutes()
	authRoutes.GetMetadata = func(w http.ResponseWriter, r *http.Request) { handlerCalled = true }
	router := NewRouter(
		RouterConfig{CORSHandler: c, AuthMiddleware: auth},
		PublicRoutes{
			Health:      func(w http.ResponseWriter, r *http.Request) {},
			Ready:       func(w http.ResponseWriter, r *http.Request) {},
			SportConfig: func(w http.ResponseWriter, r *http.Request) {},
		},
		authRoutes,
		logger,
	)

	req := corsRequest(http.MethodGet, "/v1/activities/2024/metadata")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", w.Code, http.StatusUnauthorized)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store on auth rejection", got)
	}
	if handlerCalled {
		t.Error("handler should not be called when auth blocks")
	}
}

func TestNewRouter_ReadinessAuthBlocking(t *testing.T) {
	logger := slog.Default()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	userAuth := &testutil.AuthMiddleware{}
	readinessAuth := &testutil.AuthMiddleware{Block: true}
	readyCalled := false
	router := NewRouter(
		RouterConfig{
			CORSHandler:         c,
			AuthMiddleware:      userAuth,
			ReadinessMiddleware: readinessAuth,
		},
		PublicRoutes{
			Health:      func(w http.ResponseWriter, r *http.Request) {},
			Ready:       func(w http.ResponseWriter, r *http.Request) { readyCalled = true },
			SportConfig: func(w http.ResponseWriter, r *http.Request) {},
		},
		noopAuthRoutes(),
		logger,
	)

	req := corsRequest(http.MethodGet, "/ready")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want %d", w.Code, http.StatusUnauthorized)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if !readinessAuth.Called() || userAuth.Called() {
		t.Errorf("readiness auth called=%v, user auth called=%v", readinessAuth.Called(), userAuth.Called())
	}
	if readyCalled {
		t.Error("readiness handler should not be called when OIDC auth blocks")
	}
}

func TestNewRouter_OAuthResponsesAreNotCacheable(t *testing.T) {
	logger := slog.Default()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	router := NewRouter(
		RouterConfig{CORSHandler: c, AuthMiddleware: &testutil.AuthMiddleware{}},
		PublicRoutes{
			Health:            func(http.ResponseWriter, *http.Request) {},
			Ready:             func(http.ResponseWriter, *http.Request) {},
			SportConfig:       func(http.ResponseWriter, *http.Request) {},
			AuthInitiate:      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) },
			AuthInitiateStart: func(http.ResponseWriter, *http.Request) {},
			AuthCallback:      func(http.ResponseWriter, *http.Request) {},
		},
		noopAuthRoutes(),
		logger,
	)

	for _, requestPath := range []string{"/auth/strava", "/auth/strava/start", "/auth/callback"} {
		t.Run(requestPath, func(t *testing.T) {
			req := corsRequest(http.MethodGet, requestPath)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

// Test public endpoints bypass auth
func TestNewRouter_PublicBypassesAuth(t *testing.T) {
	logger := slog.Default()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	auth := &testutil.AuthMiddleware{Block: true}

	healthCalled := false
	router := NewRouter(
		RouterConfig{CORSHandler: c, AuthMiddleware: auth},
		PublicRoutes{
			Health:      func(w http.ResponseWriter, r *http.Request) { healthCalled = true },
			Ready:       func(w http.ResponseWriter, r *http.Request) {},
			SportConfig: func(w http.ResponseWriter, r *http.Request) {},
		},
		noopAuthRoutes(),
		logger,
	)

	req := corsRequest(http.MethodGet, "/health")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if !healthCalled {
		t.Error("health handler should be called even with blocking auth")
	}
}

// Test CORS preflight handling
func TestNewRouter_CORSPreflight(t *testing.T) {
	logger := slog.Default()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	auth := &testutil.AuthMiddleware{}
	router := newTestRouter(c, auth, logger)

	paths := []string{"/health", "/v1/activities/2024/metrics"}
	for _, path := range paths {
		req := corsRequest(http.MethodOptions, path)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Header().Get("Access-Control-Allow-Origin") == "" {
			t.Errorf("CORS preflight not handled for %s", path)
		}
	}
}

// Test undefined routes return proper status codes
func TestNewRouter_UndefinedRoutes(t *testing.T) {
	logger := slog.Default()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	auth := &testutil.AuthMiddleware{}
	router := newTestRouter(c, auth, logger)

	t.Run("POST to GET-only endpoint returns 405", func(t *testing.T) {
		req := corsRequest(http.MethodPost, "/health")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("undefined path returns 404", func(t *testing.T) {
		req := corsRequest(http.MethodGet, "/undefined/path")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
		}
	})
}

func TestIsAuthenticatedActivityRequest(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/v1/activities", true},
		{"/v1/activities/2024/metadata", true},
		{"/v1/activities/map/tiles/9/1/2", true},
		{"/v1/activities-other", false},
		{"/v1/sports/config", false},
		{"/health", false},
		{"/auth/strava", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if got := IsAuthenticatedActivityRequest(req); got != tc.want {
			t.Errorf("IsAuthenticatedActivityRequest(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// TestNewRouter_AuthRateLimiterScopedToAuth asserts that the auth-scoped rate
// limiter applies only to /auth/* routes and does NOT additionally gate /v1/*.
// Built with very low rates so that the second /auth/* hit must be rejected,
// while same-pattern hits to /v1/sports/config remain allowed.
func TestNewRouter_AuthRateLimiterScopedToAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logger := gcplog.NewNoOpLogger()
	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}
	auth := &testutil.AuthMiddleware{}

	// Auth limiter: 1 req/s, burst 1 — second hit in quick succession is rejected.
	authLimiter := ratelimit.New(ctx, &ratelimit.Config{
		Rate:            1,
		Burst:           1,
		CleanupInterval: time.Hour,
		TTL:             time.Hour,
	}, logger)

	// Global limiter: high rate so it doesn't interfere with the test.
	globalLimiter := ratelimit.New(ctx, &ratelimit.Config{
		Rate:            1000,
		Burst:           1000,
		CleanupInterval: time.Hour,
		TTL:             time.Hour,
	}, logger)

	router := NewRouter(
		RouterConfig{
			CORSHandler:     c,
			AuthMiddleware:  auth,
			RateLimiter:     globalLimiter,
			AuthRateLimiter: authLimiter,
		},
		PublicRoutes{
			Health:            func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			Ready:             func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			SportConfig:       func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			AuthInitiate:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			AuthInitiateStart: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			AuthCallback:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
		},
		noopAuthRoutes(),
		slog.Default(),
	)

	const clientIP = "9.9.9.9:5555"

	t.Run("auth limiter gates /auth/strava", func(t *testing.T) {
		// First request: allowed (within burst).
		req1 := corsRequest(http.MethodGet, "/auth/strava")
		req1.RemoteAddr = clientIP
		w1 := httptest.NewRecorder()
		router.ServeHTTP(w1, req1)
		if w1.Code != http.StatusOK {
			t.Fatalf("first /auth/strava: status = %d, want 200", w1.Code)
		}

		// Second request in quick succession: rejected with 429.
		req2 := corsRequest(http.MethodGet, "/auth/strava")
		req2.RemoteAddr = clientIP
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		if w2.Code != http.StatusTooManyRequests {
			t.Errorf("second /auth/strava: status = %d, want 429", w2.Code)
		}
	})

	t.Run("auth limiter gates /auth/callback", func(t *testing.T) {
		// Use a fresh IP so the auth limiter's burst is full for this client.
		const cbIP = "9.9.9.10:5555"

		req1 := corsRequest(http.MethodGet, "/auth/callback")
		req1.RemoteAddr = cbIP
		w1 := httptest.NewRecorder()
		router.ServeHTTP(w1, req1)
		if w1.Code != http.StatusOK {
			t.Fatalf("first /auth/callback: status = %d, want 200", w1.Code)
		}

		req2 := corsRequest(http.MethodGet, "/auth/callback")
		req2.RemoteAddr = cbIP
		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, req2)
		if w2.Code != http.StatusTooManyRequests {
			t.Errorf("second /auth/callback: status = %d, want 429", w2.Code)
		}
	})

	t.Run("auth limiter does NOT gate /v1/sports/config", func(t *testing.T) {
		// Self-contained: pre-exhaust the auth limiter for a fresh IP, then
		// assert /v1/* is still reachable from that IP. If the auth limiter
		// were accidentally applied to /v1/*, the throttled IP would be
		// rejected here.
		const v1IP = "9.9.9.11:5555"

		// Burn the auth-limiter burst for v1IP via /auth/strava — first hit
		// allowed, second 429.
		for i := range 2 {
			req := corsRequest(http.MethodGet, "/auth/strava")
			req.RemoteAddr = v1IP
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if i == 1 && w.Code != http.StatusTooManyRequests {
				t.Fatalf("expected /auth/strava to be throttled for v1IP after first hit, got %d", w.Code)
			}
		}

		// Now /v1/sports/config from the same throttled IP must still succeed.
		for i := range 5 {
			req := corsRequest(http.MethodGet, "/v1/sports/config")
			req.RemoteAddr = v1IP
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Errorf("request %d to /v1/sports/config (auth-throttled IP): status = %d, want 200", i, w.Code)
			}
		}
	})
}

// TestGlobalRateLimit429CarriesCORSHeaders pins the middleware-order contract
// documented at the top of NewRouter: SecurityHeaders + CORS must run OUTSIDE the
// global rate limiter.
//
// Regression: the limiter was registered above CORS, and chi runs Use-registered
// middleware outermost-first, so a global 429 (written by the limiter, which
// returns without calling next) skipped CORSMiddleware entirely. The response had
// no Access-Control-Allow-Origin, so a cross-origin browser couldn't read it — the
// app saw an opaque network error instead of a 429 it could act on, and the
// Retry-After the limiter computes was unreachable.
func TestGlobalRateLimit429CarriesCORSHeaders(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()

	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}

	// 1 req/s, burst 1 — the second request in quick succession is rejected.
	globalLimiter := ratelimit.New(ctx, &ratelimit.Config{
		Rate:            1,
		Burst:           1,
		CleanupInterval: time.Hour,
		TTL:             time.Hour,
	}, logger)

	router := NewRouter(
		RouterConfig{
			CORSHandler:    c,
			AuthMiddleware: &testutil.AuthMiddleware{},
			RateLimiter:    globalLimiter,
		},
		PublicRoutes{
			Health:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			Ready:       func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			SportConfig: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
		},
		noopAuthRoutes(),
		logger,
	)

	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/sports/config", nil)
		req.RemoteAddr = "203.0.113.10:1234"
		req.Header.Set("Origin", "https://example.com")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// Burn the single token; this one is allowed and must carry CORS.
	if first := get(); first.Code != http.StatusOK {
		t.Fatalf("first request: status = %d, want 200", first.Code)
	} else if got := first.Header().Get("Access-Control-Allow-Origin"); got != "https://example.com" {
		t.Fatalf("first request: Access-Control-Allow-Origin = %q, want https://example.com", got)
	}

	// Second request is rejected by the limiter. The 429 is the whole point: it must
	// still be readable cross-origin.
	rejected := get()
	if rejected.Code != http.StatusTooManyRequests {
		t.Fatalf("second request: status = %d, want 429 (limiter should reject)", rejected.Code)
	}
	if got := rejected.Header().Get("Access-Control-Allow-Origin"); got != "https://example.com" {
		t.Errorf("429 Access-Control-Allow-Origin = %q, want https://example.com — a 429 without CORS is unreadable to the browser", got)
	}
	if got := rejected.Header().Get("Retry-After"); got == "" {
		t.Error("429 Retry-After is empty — the limiter computes it, so it must survive to the client")
	}
	// SecurityHeaders sits alongside CORS above the limiter; assert it too so a
	// future reorder that drops one but not the other still fails.
	if got := rejected.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("429 X-Content-Type-Options = %q, want nosniff", got)
	}
}

// TestPreflightBypassesGlobalRateLimiter documents a deliberate consequence of the
// ordering above: CORSMiddleware short-circuits OPTIONS, so preflights resolve
// before the limiter and never consume a token. Intended — a preflight does no
// downstream work, and a rate-limited preflight fails opaquely and takes the real
// request with it. If this ever needs to change, the limiter must learn to emit
// CORS headers itself rather than moving CORS back inside it.
func TestPreflightBypassesGlobalRateLimiter(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()

	c, err := cors.NewHandler([]string{"https://example.com"}, logger, false)
	if err != nil {
		t.Fatalf("cors.NewHandler: %v", err)
	}

	// Burst 1: if preflights consumed tokens, the 2nd of these would 429.
	globalLimiter := ratelimit.New(ctx, &ratelimit.Config{
		Rate:            1,
		Burst:           1,
		CleanupInterval: time.Hour,
		TTL:             time.Hour,
	}, logger)

	router := NewRouter(
		RouterConfig{
			CORSHandler:    c,
			AuthMiddleware: &testutil.AuthMiddleware{},
			RateLimiter:    globalLimiter,
		},
		PublicRoutes{
			Health:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			Ready:       func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
			SportConfig: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
		},
		noopAuthRoutes(),
		logger,
	)

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodOptions, "/v1/sports/config", nil)
		req.RemoteAddr = "203.0.113.20:1234"
		req.Header.Set("Origin", "https://example.com")
		req.Header.Set("Access-Control-Request-Method", "GET")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("preflight %d was rate limited (status 429); preflights must resolve in CORS before the limiter", i)
		}
	}
}

// recoveredRequests returns the status codes RecoverOutermost recorded, one
// per recorded request, keyed by instrument kind ("histogram" or "counter").
func recoveredRequests(t *testing.T, reader *sdkmetric.ManualReader) map[string][]string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	statuses := map[string][]string{}
	add := func(kind string, attrs attribute.Set) {
		status, _ := attrs.Value(attribute.Key("http.status_code"))
		statuses[kind] = append(statuses[kind], status.AsString())
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					for range dp.Count {
						add("histogram", dp.Attributes)
					}
				}
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					for range dp.Value {
						add("counter", dp.Attributes)
					}
				}
			}
		}
	}
	return statuses
}

func TestRecoverOutermost_PanicBecomesAJSON500AndIsRecorded(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	hist, err := meter.Float64Histogram("desirelines.io/http/request.duration")
	if err != nil {
		t.Fatalf("histogram: %v", err)
	}
	counter, err := meter.Int64Counter("desirelines.io/http/requests")
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	handler := RecoverOutermost(slog.New(slog.DiscardHandler), gcplog.RequestMetrics{Duration: hist, Count: counter})(
		//nolint:forbidigo // the panic is what this test feeds the guard
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
	)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/activities", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body map[string]any
	if jsonErr := json.Unmarshal(rec.Body.Bytes(), &body); jsonErr != nil {
		t.Fatalf("body is not JSON: %q", rec.Body.String())
	}
	if body["error"] != "Internal server error" {
		t.Errorf("error = %v, want %q", body["error"], "Internal server error")
	}
	got := recoveredRequests(t, reader)
	if want := map[string][]string{"histogram": {"500"}, "counter": {"500"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("recorded statuses = %v, want %v", got, want)
	}
}

func TestRecoverOutermost_LeavesAWrittenResponseAlone(t *testing.T) {
	handler := RecoverOutermost(slog.New(slog.DiscardHandler), gcplog.RequestMetrics{})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			panic("after the response started") //nolint:forbidigo // the panic is what this test feeds the guard
		}),
	)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if rec.Code != http.StatusAccepted {
		t.Errorf("status = %d, want the 202 already written", rec.Code)
	}
}

func TestRecoverOutermost_PassesOnTheAbortSignal(t *testing.T) {
	handler := RecoverOutermost(slog.New(slog.DiscardHandler), gcplog.RequestMetrics{})(
		//nolint:forbidigo // the panic is what this test feeds the guard
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }),
	)

	defer func() {
		if rec := recover(); rec != http.ErrAbortHandler { //nolint:errorlint // the sentinel itself is the panic value
			t.Errorf("recovered %v, want http.ErrAbortHandler passed on", rec)
		}
	}()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	t.Error("ServeHTTP returned; want the abort panic passed on")
}

// A panic in middleware above chi's Recoverer, here CORS with no handler
// configured, still ends in the standard JSON 500 instead of reaching net/http.
func TestNewRouter_PanicInOuterMiddlewareIsAJSON500(t *testing.T) {
	router := newTestRouter(nil, &testutil.AuthMiddleware{}, slog.New(slog.DiscardHandler))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, corsRequest(http.MethodGet, "/health"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}
