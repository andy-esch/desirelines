package apigateway_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/testutil"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"google.golang.org/api/idtoken"
)

type stubOIDCValidator struct {
	subject, audience string
}

func (s *stubOIDCValidator) Validate(_ context.Context, token, audience string) (*idtoken.Payload, error) {
	if token != "valid-oidc" || audience != s.audience {
		return nil, errors.New("invalid OIDC token")
	}
	return &idtoken.Payload{
		Issuer:   "https://accounts.google.com",
		Audience: audience,
		Subject:  s.subject,
		IssuedAt: time.Now().Unix(),
		Expires:  time.Now().Add(time.Minute).Unix(),
	}, nil
}

// newEdgeProxyHandler wraps the test router in http.StripPrefix("/api", ...),
// matching cmd/apigateway/main.go, with readiness OIDC enabled.
func newEdgeProxyHandler() http.Handler {
	logger := slog.New(slog.DiscardHandler)
	readinessMW := middleware.NewOIDCAuthMiddleware(
		&stubOIDCValidator{subject: "scheduler-sub", audience: "https://run.example.test/api/ready"},
		"https://run.example.test/api/ready",
		"scheduler-sub",
		logger,
	)
	r := newTestRouterWithReadiness(
		newScopedMockRepo(),
		&testutil.AuthMiddleware{UserID: bolaUserA},
		readinessMW,
		[]string{"https://app.example.com"},
		false,
		logger,
	)
	return http.StripPrefix("/api", r)
}

// TestEdgeProxy_PathNormalizationAndMethods pins the /api StripPrefix boundary
// for malformed/normalized paths, unsupported methods, and method overrides.
func TestEdgeProxy_PathNormalizationAndMethods(t *testing.T) {
	h := newEdgeProxyHandler()

	cases := []struct {
		name       string
		method     string
		target     string
		override   string
		wantStatus int
	}{
		{"health with /api prefix", http.MethodGet, "/api/health", "", http.StatusOK},
		{"health without /api prefix rejected", http.MethodGet, "/health", "", http.StatusNotFound},
		{"double slash rejected", http.MethodGet, "/api//health", "", http.StatusNotFound},
		{"trailing slash rejected", http.MethodGet, "/api/health/", "", http.StatusNotFound},
		{"encoded dot traversal does not reach /health", http.MethodGet, "/api/v1/activities/..%2fhealth", "", http.StatusBadRequest},
		{"semicolon path param rejected", http.MethodGet, "/api/v1/sports/config;foo=bar", "", http.StatusNotFound},
		{"uppercase path segment rejected", http.MethodGet, "/api/v1/SPORTS/config", "", http.StatusNotFound},
		{"POST health rejected", http.MethodPost, "/api/health", "", http.StatusMethodNotAllowed},
		{"HEAD health rejected", http.MethodHead, "/api/health", "", http.StatusMethodNotAllowed},
		{"X-HTTP-Method-Override ignored", http.MethodGet, "/api/health", http.MethodDelete, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			if tc.override != "" {
				req.Header.Set("X-HTTP-Method-Override", tc.override)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Errorf("%s %s: status = %d, want %d", tc.method, tc.target, w.Code, tc.wantStatus)
			}
		})
	}
}

// TestEdgeProxy_PublicConfigVaryOriginAndReadinessOIDC verifies that public
// cacheable /api/v1/sports/config emits Vary: Origin even without an Origin
// header (preventing CDN CORS cache poisoning), and /api/ready enforces OIDC + no-store.
func TestEdgeProxy_PublicConfigVaryOriginAndReadinessOIDC(t *testing.T) {
	h := newEdgeProxyHandler()

	wConfig := httptest.NewRecorder()
	h.ServeHTTP(wConfig, httptest.NewRequest(http.MethodGet, "/api/v1/sports/config", nil))
	if wConfig.Code != http.StatusOK || !testutil.HeaderHasToken(wConfig.Header(), "Vary", "Origin") {
		t.Errorf("sports config without Origin: status=%d Vary=%v, want 200 with Origin", wConfig.Code, wConfig.Header().Values("Vary"))
	}

	wNoAuth := httptest.NewRecorder()
	h.ServeHTTP(wNoAuth, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if wNoAuth.Code != http.StatusUnauthorized || wNoAuth.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("unauthed /api/ready: status=%d cc=%q, want 401 and no-store", wNoAuth.Code, wNoAuth.Header().Get("Cache-Control"))
	}

	reqReady := httptest.NewRequest(http.MethodGet, "/api/ready", nil)
	reqReady.Header.Set("Authorization", "Bearer valid-oidc")
	wOK := httptest.NewRecorder()
	h.ServeHTTP(wOK, reqReady)
	if wOK.Code != http.StatusOK || wOK.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("authed /api/ready: status=%d cc=%q, want 200 and no-store", wOK.Code, wOK.Header().Get("Cache-Control"))
	}
}
