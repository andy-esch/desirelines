package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andy-esch/desirelines/packages/apigateway/config"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/apigateway/pkg/cors"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

func TestBuildRouterOmitsUnconfiguredRoutes(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	corsHandler, err := cors.NewHandler(nil, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	// Block at identity verification so neither endpoint needs a live backend.
	// A typed nil handler would register its route.
	router := buildRouter(&Dependencies{
		logger:         logger,
		corsHandler:    corsHandler,
		authMiddleware: &testutil.AuthMiddleware{Block: true},
		authHandler:    &auth.Handler{},
		identity:       &testutil.AuthMiddleware{Block: true},
		admission:      &invitation.Handler{},
	})
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/v1/identity/admission", http.StatusUnauthorized},
		{"/v1/identity/deletion", http.StatusNotFound},
		{"/v1/identity/sign-in-link", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, http.NoBody))
		if w.Code != tc.want {
			t.Errorf("POST %s: got %d, want %d", tc.path, w.Code, tc.want)
		}
	}
}

func TestInitRateLimiters(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	deps := &Dependencies{}
	initRateLimiters(ctx, deps, gcplog.NewNoOpLogger(), metricnoop.NewMeterProvider().Meter("test"))

	if deps.rateLimiter == nil || deps.authRateLimiter == nil || deps.signInLinkRateLimiter == nil || deps.identityRateLimiter == nil || deps.userRateLimiter == nil || deps.tileRateLimiter == nil {
		t.Fatalf("initRateLimiters left a nil limiter: %+v", deps)
	}

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	userMW := deps.userRateLimiter.Middleware(ok)
	tileMW := deps.tileRateLimiter.Middleware(ok)
	rootMW := deps.rateLimiter.Middleware(ok)

	// Exhaust default root limiter burst (20) on /health, then confirm /v1/activities/** skips it.
	for range 20 {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.RemoteAddr = "74.125.210.1:1234"
		w := httptest.NewRecorder()
		rootMW.ServeHTTP(w, req)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/activities/2024/metadata", nil)
	req.RemoteAddr = "74.125.210.1:1234"
	w := httptest.NewRecorder()
	rootMW.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("root limiter should skip /v1/activities/**, got %d", w.Code)
	}

	// Exhaust userRateLimiter burst (20) for uid-a across rotating IPs; uid-b on same IP still passes.
	for i := range 20 {
		r := httptest.NewRequest(http.MethodGet, "/v1/activities/2024/metadata", nil)
		r.RemoteAddr = "66.102.8.1:1000"
		if i%2 == 1 {
			r.RemoteAddr = "192.178.11.2:2000"
		}
		r = r.WithContext(middleware.WithUserID(r.Context(), "uid-a"))
		rec := httptest.NewRecorder()
		userMW.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("uid-a request %d: got %d, want 200", i, rec.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/activities/2024/metadata", nil)
	r.RemoteAddr = "74.125.210.99:3000"
	r = r.WithContext(middleware.WithUserID(r.Context(), "uid-a"))
	rec := httptest.NewRecorder()
	userMW.ServeHTTP(rec, r)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("uid-a 21st request across rotating IPs: got %d, want 429", rec.Code)
	}

	// Verify tileRateLimiter runs with verified UID context without error.
	tileReq := httptest.NewRequest(http.MethodGet, "/v1/activities/map/tiles/9/1/2", nil)
	tileReq = tileReq.WithContext(middleware.WithUserID(tileReq.Context(), "uid-b"))
	tileRec := httptest.NewRecorder()
	tileMW.ServeHTTP(tileRec, tileReq)
	if tileRec.Code != http.StatusOK {
		t.Fatalf("uid-b tile request: got %d, want 200", tileRec.Code)
	}
}

// Admission is limited per login, not per address.
func TestInitIdentityRateLimiter(t *testing.T) {
	deps := &Dependencies{}
	initRateLimiters(t.Context(), deps, gcplog.NewNoOpLogger(), metricnoop.NewMeterProvider().Meter("test"))
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	identityMW := deps.identityRateLimiter.Middleware(ok)
	admission := func(uid string) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/identity/admission", nil)
		r = r.WithContext(middleware.WithSession(r.Context(), auth.Session{UID: uid}))
		rec := httptest.NewRecorder()
		identityMW.ServeHTTP(rec, r)
		return rec.Code
	}
	for range 10 {
		if code := admission("uid-a"); code != http.StatusOK {
			t.Fatalf("admission within the burst: got %d, want 200", code)
		}
	}
	if a, b := admission("uid-a"), admission("uid-b"); a != http.StatusTooManyRequests || b != http.StatusOK {
		t.Fatalf("after uid-a's burst: uid-a got %d, uid-b got %d, want 429 and 200", a, b)
	}
}

func TestInitDependencies_FailsBootWithoutAuth(t *testing.T) {
	// Local dev without the Firebase Auth emulator has no way to authenticate
	// requests, so boot must stop here rather than serve without auth. The
	// check runs before the database pool, so no Postgres is needed.
	t.Setenv("FIREBASE_AUTH_EMULATOR_HOST", "")
	cfg := &config.Config{
		Environment:    config.EnvLocal,
		AllowedOrigins: []string{"http://localhost:5173"},
	}

	deps, err := initDependencies(context.Background(), cfg, gcplog.NewNoOpLogger(),
		metricnoop.NewMeterProvider().Meter("test"), tracenoop.NewTracerProvider().Tracer("test"))

	if err == nil || !strings.Contains(err.Error(), "no authentication configured") {
		t.Fatalf("initDependencies() error = %v, want no-authentication refusal", err)
	}
	if deps != nil {
		t.Errorf("initDependencies() returned dependencies alongside the error")
	}
}
