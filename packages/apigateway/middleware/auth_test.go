package middleware

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"firebase.google.com/go/v4/auth"
	appauth "github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	otelTrace "go.opentelemetry.io/otel/trace"
)

// MockTokenVerifier implements TokenVerifier interface
type MockTokenVerifier struct {
	VerifyErr error
	Token     *auth.Token
	Called    bool
}

type MockAccessChecker struct {
	Allowed    bool
	Err        error
	CalledWith string
}

func (m *MockAccessChecker) IsAllowed(_ context.Context, session appauth.Session) (bool, error) {
	userID := session.UID
	m.CalledWith = userID
	return m.Allowed, m.Err
}

func (m *MockTokenVerifier) VerifyIDToken(ctx context.Context, idToken string) (*auth.Token, error) {
	m.Called = true
	return m.Token, m.VerifyErr
}

// newAllowAllMiddleware builds middleware whose access check always allows,
// for tests about token handling rather than authorization.
func newAllowAllMiddleware(t *testing.T, verifier TokenVerifier, logger *slog.Logger, tracer otelTrace.Tracer) *AuthMiddleware {
	t.Helper()
	am, err := NewAuthMiddleware(verifier, &MockAccessChecker{Allowed: true}, logger, nil, nil, tracer)
	if err != nil {
		t.Fatalf("NewAuthMiddleware: %v", err)
	}
	return am
}

func TestNewAuthMiddleware_RequiresVerifierAndAccessChecker(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{}
	checker := &MockAccessChecker{Allowed: true}

	if _, err := NewAuthMiddleware(verifier, nil, logger, nil, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "access checker is required") {
		t.Errorf("nil access checker: error = %v, want refusal", err)
	}
	if _, err := NewAuthMiddleware(nil, checker, logger, nil, nil, nil); err == nil ||
		!strings.Contains(err.Error(), "token verifier is required") {
		t.Errorf("nil verifier: error = %v, want refusal", err)
	}
}

func TestAuthMiddleware(t *testing.T) {
	logger := gcplog.NewNoOpLogger()

	tests := []struct {
		name           string
		header         string
		mockVerifier   *MockTokenVerifier
		expectedStatus int
	}{
		{
			name:           "Missing Authorization header",
			header:         "",
			mockVerifier:   &MockTokenVerifier{},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "Invalid header format",
			header:         "InvalidToken",
			mockVerifier:   &MockTokenVerifier{},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "Empty bearer token (trailing space)",
			header:         "Bearer ",
			mockVerifier:   &MockTokenVerifier{},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "Whitespace-only bearer token",
			header:         "Bearer    ",
			mockVerifier:   &MockTokenVerifier{},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:   "Invalid token",
			header: "Bearer invalid-token",
			mockVerifier: &MockTokenVerifier{
				VerifyErr: errors.New("invalid token"),
			},
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:   "Valid token",
			header: "Bearer valid-token",
			mockVerifier: &MockTokenVerifier{
				Token: &auth.Token{
					UID: "12345",
				},
			},
			expectedStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			am := newAllowAllMiddleware(t, tt.mockVerifier, logger, nil)

			// Create a dummy handler that returns 200 OK
			nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			handler := am.Middleware(nextHandler)

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			if w.Code != tt.expectedStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.expectedStatus)
			}
		})
	}
}

// A blank Bearer token (e.g. "Bearer " with a trailing space) must be rejected
// locally — never sent to Firebase for a pointless verification round-trip.
func TestAuthMiddleware_BlankTokenNotSentToFirebase(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{}
	am := newAllowAllMiddleware(t, verifier, logger, nil)
	handler := am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer ")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if verifier.Called {
		t.Error("VerifyIDToken was called with a blank token — must be rejected before reaching Firebase")
	}
}

func TestAuthMiddleware_RejectsOversizedTokenBeforeFirebase(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{}
	am := newAllowAllMiddleware(t, verifier, logger, nil)
	handler := am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", maxBearerTokenLength+1))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if verifier.Called {
		t.Error("VerifyIDToken was called with an oversized token")
	}
}

func TestAuthMiddleware_AccessCheck(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{Token: &auth.Token{UID: "12345"}}

	tests := []struct {
		name       string
		checker    *MockAccessChecker
		wantStatus int
		wantNext   bool
	}{
		{"currently allowlisted", &MockAccessChecker{Allowed: true}, http.StatusOK, true},
		{"removed from allowlist", &MockAccessChecker{Allowed: false}, http.StatusForbidden, false},
		{"retired bridge", &MockAccessChecker{Err: appauth.ErrSignInRetired}, http.StatusForbidden, false},
		{"allowlist backend unavailable", &MockAccessChecker{Err: errors.New("firestore down")}, http.StatusServiceUnavailable, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nextCalled := false
			am, err := NewAuthMiddleware(verifier, tt.checker, logger, nil, nil, nil)
			if err != nil {
				t.Fatalf("NewAuthMiddleware: %v", err)
			}
			handler := am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer valid-token")
			w := httptest.NewRecorder()

			handler.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if errors.Is(tt.checker.Err, appauth.ErrSignInRetired) && !strings.Contains(w.Body.String(), "SIGN_IN_RETIRED") {
				t.Errorf("missing retirement code: %s", w.Body.String())
			}
			if nextCalled != tt.wantNext {
				t.Errorf("nextCalled = %v, want %v", nextCalled, tt.wantNext)
			}
			if tt.checker.CalledWith != "12345" {
				t.Errorf("access checker UID = %q, want 12345", tt.checker.CalledWith)
			}
		})
	}
}

func TestAuthMiddleware_RejectsMalformedVerifiedToken(t *testing.T) {
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{}
	am := newAllowAllMiddleware(t, verifier, logger, nil)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer valid-looking-token")
	w := httptest.NewRecorder()

	am.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("WWW-Authenticate = %q, want Bearer", got)
	}
}

func TestAuthMiddleware_InjectsUserID(t *testing.T) {
	logger := gcplog.NewNoOpLogger()

	verifier := &MockTokenVerifier{
		Token: &auth.Token{
			UID: "strava-12345",
		},
	}

	am := newAllowAllMiddleware(t, verifier, logger, nil)

	var capturedUID string
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedUID = GetUserID(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	handler := am.Middleware(nextHandler)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer valid-token")
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if capturedUID != "strava-12345" {
		t.Errorf("GetUserID() = %q, want %q", capturedUID, "strava-12345")
	}
}

func TestAuthMiddleware_StampsEnduserIDOnSpan(t *testing.T) {
	// Pins down the cross-service Cloud Trace contract: when authentication
	// succeeds, the UID is stamped on the active server span as `enduser.id`
	// so a single trace filter `enduser.id=<uid>` finds every span for that
	// user. A regression that drops the stamping (or renames the attribute)
	// would silently break this triage path.
	logger := gcplog.NewNoOpLogger()

	verifier := &MockTokenVerifier{
		Token: &auth.Token{UID: "strava-12345"},
	}

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	tracer := tp.Tracer("test")

	am := newAllowAllMiddleware(t, verifier, logger, tracer)

	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer valid-token")

	// Start a server-equivalent span on the request context BEFORE the
	// middleware runs — production has otelhttp wrapping the chi router, so
	// by the time auth middleware runs there's already an active span.
	ctx, span := tracer.Start(req.Context(), "test-server-span")
	req = req.WithContext(ctx)

	w := httptest.NewRecorder()
	am.Middleware(nextHandler).ServeHTTP(w, req)
	span.End()

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	// We expect three ended spans: the test-server-span (parent) and the
	// auth.verify_id_token and auth.check_access spans (children) emitted by
	// the middleware. Find the server span by name and assert the enduser.id
	// stamp lives on it. The stamp must persist on the request-level span so
	// downstream filtering by `enduser.id=<uid>` finds every operation in the
	// request.
	ended := sr.Ended()
	if len(ended) != 3 {
		t.Fatalf("expected 3 ended spans (server + verify + access), got %d", len(ended))
	}
	var serverSpan sdktrace.ReadOnlySpan
	names := make([]string, len(ended))
	for i, s := range ended {
		names[i] = s.Name()
		if s.Name() == "test-server-span" {
			serverSpan = s
		}
	}
	if serverSpan == nil {
		t.Fatalf("test-server-span not found in ended spans; got names: %v", names)
	}
	var found bool
	for _, attr := range serverSpan.Attributes() {
		if string(attr.Key) == "enduser.id" {
			if got := attr.Value.AsString(); got != "strava-12345" {
				t.Errorf("enduser.id = %q, want %q", got, "strava-12345")
			}
			found = true
		}
	}
	if !found {
		t.Errorf("enduser.id attribute not set on server span")
	}
}

func TestAuthMiddleware_EmitsVerifySpan(t *testing.T) {
	// The middleware must emit an `auth.verify_id_token` span around the
	// Firebase verification call so Cloud Trace can attribute auth latency
	// independently of the rest of the request. Ergonomics matter: a span
	// search for `name=auth.verify_id_token` must find these for SLO
	// histogram correlation work downstream.
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{Token: &auth.Token{UID: "strava-12345"}}
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	tracer := tp.Tracer("test")
	am := newAllowAllMiddleware(t, verifier, logger, tracer)

	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer valid-token")
	w := httptest.NewRecorder()
	am.Middleware(nextHandler).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	ended := sr.Ended()
	var verifySpan sdktrace.ReadOnlySpan
	for _, s := range ended {
		if s.Name() == "auth.verify_id_token" {
			verifySpan = s
			break
		}
	}
	if verifySpan == nil {
		names := make([]string, len(ended))
		for i, s := range ended {
			names[i] = s.Name()
		}
		t.Fatalf("auth.verify_id_token span not found; got names: %v", names)
	}
	if got := verifySpan.Status().Code.String(); got != "Unset" && got != "Ok" {
		t.Errorf("verify span status = %q, want Unset or Ok on success", got)
	}
}

func TestAuthMiddleware_VerifySpanRecordsErrorOnFailure(t *testing.T) {
	// When VerifyIDToken fails, the auth.verify_id_token span must record
	// ERROR status so Cloud Trace's status facet finds these and SLO
	// burn-rate alerts can include token-verification failures.
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{VerifyErr: errors.New("invalid token signature")}
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	tracer := tp.Tracer("test")
	am := newAllowAllMiddleware(t, verifier, logger, tracer)

	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer bad-token")
	w := httptest.NewRecorder()
	am.Middleware(nextHandler).ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("expected 1 ended span, got %d", len(ended))
	}
	if got := ended[0].Status().Code.String(); got != "Error" {
		t.Errorf("verify span status = %q, want Error", got)
	}
}

func TestAuthMiddleware_NoSpanIsNoOp(t *testing.T) {
	// Defensive sibling to StampsEnduserIDOnSpan: if there's no active span
	// (e.g. unit-test scaffolding without otelhttp), the middleware must not
	// panic — auth must still succeed and inject the UID into context.
	logger := gcplog.NewNoOpLogger()
	verifier := &MockTokenVerifier{Token: &auth.Token{UID: "strava-12345"}}
	am := newAllowAllMiddleware(t, verifier, logger, nil)

	var capturedUID string
	nextHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedUID = GetUserID(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer valid-token")
	w := httptest.NewRecorder()

	am.Middleware(nextHandler).ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if capturedUID != "strava-12345" {
		t.Errorf("GetUserID = %q, want %q", capturedUID, "strava-12345")
	}
}

func TestGetUserID_MissingFromContext(t *testing.T) {
	ctx := context.Background()
	uid := GetUserID(ctx)
	if uid != "" {
		t.Errorf("GetUserID() = %q, want empty string", uid)
	}
}

type emailAccess struct{}

func (emailAccess) IsAllowed(_ context.Context, session appauth.Session) (bool, error) {
	allowed, err := session.Check(map[string]any{"state": "active", "sign_in_email": "owner@example.test"}, false)
	if err != nil {
		return false, fmt.Errorf("check test session: %w", err)
	}
	return allowed, nil
}

func TestAuthMiddlewareCacheSeparatesSessions(t *testing.T) {
	verifier := &MockTokenVerifier{}
	cache := allowlist.NewCachingChecker(emailAccess{}, time.Minute, 0)
	mw, err := NewAuthMiddleware(verifier, cache, gcplog.NewNoOpLogger(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := mw.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		provider, email string
		verified        bool
		want            int
	}{
		{"password", "owner@example.test", true, http.StatusNoContent},
		{"custom", "owner@example.test", true, http.StatusForbidden},
		{"password", "owner@example.test", false, http.StatusForbidden},
		{"password", "other@example.test", true, http.StatusForbidden},
	} {
		verifier.Token = &auth.Token{
			UID:      "same-uid",
			Firebase: auth.FirebaseInfo{SignInProvider: tc.provider},
			Claims:   map[string]any{"email": tc.email, "email_verified": tc.verified},
		}
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("provider %q, verified %v, email %q: got %d, want %d", tc.provider, tc.verified, tc.email, w.Code, tc.want)
		}
	}
}
