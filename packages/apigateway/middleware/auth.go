package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"firebase.google.com/go/v4/auth"
	appauth "github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/shared/apierrors"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	otelTrace "go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// contextKey is an unexported type for context keys to avoid collisions.
type contextKey int

const (
	// userIDKey is the context key for the authenticated user's ID (Firebase UID).
	userIDKey contextKey = iota
	// sessionKey holds a verified session that has NOT passed the access check.
	sessionKey
	// signInTimeKey holds when the person last signed in, kept apart from the
	// session because sessions are compared to reuse cached decisions.
	signInTimeKey
	// Future context keys belong in this iota block. HTTP and timeout constants
	// are declared separately below so adding a key cannot change their meaning.
)

const (
	maxBearerTokenLength = 8 << 10
	accessCheckTimeout   = 5 * time.Second
)

// WithUserID returns a copy of ctx with the given user ID set.
// Used by the auth middleware to inject the authenticated user's ID,
// and by tests to set up authenticated request contexts.
func WithUserID(ctx context.Context, uid string) context.Context {
	return context.WithValue(ctx, userIDKey, uid)
}

// GetUserID extracts the authenticated user's ID from the request context.
// Returns empty string if no user ID is present (e.g., unauthenticated request).
func GetUserID(ctx context.Context) string {
	uid, ok := ctx.Value(userIDKey).(string)
	if !ok {
		return ""
	}
	return uid
}

// TokenVerifier defines the interface for verifying ID tokens.
// This allows mocking the Firebase Auth client in tests.
type TokenVerifier interface {
	VerifyIDToken(ctx context.Context, idToken string) (*auth.Token, error)
}

// AccessChecker verifies that an authenticated Firebase UID remains authorized
// to use this environment. The Firestore admission check evaluates the verified session.
// Checking on every request makes allowlist removal/deauthorization
// effective without waiting for an already-issued Firebase ID token to expire.
// A composition-root cache may bound that change by a short positive TTL.
// ErrSignInRetired is a denial. Other errors indicate an unavailable check.
type AccessChecker interface {
	IsAllowed(ctx context.Context, session appauth.Session) (bool, error)
}

// AuthMiddleware validates Firebase ID tokens, re-checks current allowlist
// access, and injects the user ID into the request context.
type AuthMiddleware struct {
	verifier  TokenVerifier
	access    AccessChecker
	logger    *slog.Logger
	histogram metric.Float64Histogram
	// accessHistogram times the allowlist re-check. Separate from `histogram`
	// (Firebase verification) because the two answer different questions and a
	// shared instrument would blur a slow allowlist into token-verify latency.
	// Nil from callers that don't meter.
	accessHistogram metric.Float64Histogram
	tracer          otelTrace.Tracer
}

// NewAuthMiddleware creates authentication middleware from a pre-initialized
// token verifier (the Firebase auth client) and the checker that re-authorizes
// every verified user on each request. Both are required: there is no mode
// that authenticates without authorizing, so a missing checker fails at
// construction instead of letting every verified user through.
//
// The histograms time token verification and the access check; pass nil for
// either to skip metering. The tracer emits `auth.verify_id_token` and
// `auth.check_access` spans; pass nil to disable (spans no-op).
func NewAuthMiddleware(verifier TokenVerifier, access AccessChecker, logger *slog.Logger, histogram, accessHistogram metric.Float64Histogram, tracer otelTrace.Tracer) (*AuthMiddleware, error) {
	if verifier == nil {
		return nil, errors.New("auth middleware: token verifier is required")
	}
	if access == nil {
		return nil, errors.New("auth middleware: access checker is required")
	}
	if tracer == nil {
		tracer = tracenoop.NewTracerProvider().Tracer("")
	}
	logger.Info("Auth middleware initialized successfully")
	return &AuthMiddleware{
		verifier:        verifier,
		access:          access,
		logger:          logger,
		histogram:       histogram,
		accessHistogram: accessHistogram,
		tracer:          tracer,
	}, nil
}

// Middleware is the HTTP middleware function that validates authentication.
//
// Authentication failure reason codes logged for monitoring and debugging:
//   - missing_header: Authorization header not present in request
//   - multiple_headers: more than one Authorization header sent
//   - invalid_header_format: Authorization header malformed (not "Bearer <token>")
//   - token_too_large: bearer token exceeds maxBearerTokenLength
//   - token_verification_failed: Firebase ID token verification failed
//
// These reason codes can be used for log aggregation and alerting.
func (m *AuthMiddleware) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idToken, reason := extractBearerToken(r.Header)
		if reason != "" {
			rejectUnauthorized(w, r, m.logger, reason)
			return
		}

		// Verify the ID token with Firebase. Span captures user-perceived
		// auth latency; histogram captures the time-series for alerting.
		// Both record the err so failed verifications are stamped on each.
		ctx, spanDone := otel.StartSpan(r.Context(), m.tracer, "auth.verify_id_token")
		done := otel.RecordDuration(ctx, m.histogram)
		token, err := m.verifier.VerifyIDToken(ctx, idToken)
		verifyErr := err
		if verifyErr == nil && (token == nil || token.UID == "") {
			verifyErr = errors.New("verified token has no UID")
		}
		done(verifyErr)
		spanDone(verifyErr)
		if verifyErr != nil {
			rejectUnauthorized(w, r, m.logger, "token_verification_failed", "error", verifyErr)
			return
		}

		accessCtx, cancel := context.WithTimeout(r.Context(), accessCheckTimeout)
		// Span + histogram pairing, matching auth.verify_id_token above: the
		// span shows one request's latency, the histogram gives the alertable
		// time-series for a degraded allowlist backend.
		spanCtx, accessSpanDone := otel.StartSpan(accessCtx, m.tracer, "auth.check_access")
		accessDone := otel.RecordDuration(spanCtx, m.accessHistogram)
		allowed, accessErr := m.access.IsAllowed(spanCtx, appauth.SessionFromToken(token))
		retired := errors.Is(accessErr, appauth.ErrSignInRetired)
		if retired {
			accessErr = nil // A policy denial is a successful lookup.
		}
		accessDone(accessErr)
		accessSpanDone(accessErr)
		cancel()
		if retired {
			apierrors.WriteCoded(w, r, m.logger, http.StatusForbidden, "SIGN_IN_RETIRED",
				"This account now uses email sign-in.", "Strava sign-in retired")
			return
		}
		if accessErr != nil {
			m.logger.Error("Auth: Access check failed", "error", accessErr, "uid", token.UID)
			apierrors.WriteCoded(w, r, m.logger, http.StatusServiceUnavailable,
				"AUTHORIZATION_UNAVAILABLE", "Authorization temporarily unavailable", "access check failed")
			return
		}
		if !allowed {
			m.logger.Warn("Auth: User no longer authorized", "uid", token.UID)
			apierrors.WriteError(w, r, apierrors.ErrForbidden, m.logger)
			return
		}

		// Token verified — inject UID into context and proceed. We base
		// the user-id context on r.Context() (NOT the auth-span ctx above,
		// which is now closed) so downstream handlers create their spans
		// as children of the otelhttp server span, not the closed auth span.
		ctx = WithUserID(r.Context(), token.UID)

		// Stamp the verified user ID onto the active OTel server span so Cloud
		// Trace can filter "all traces for user X". Uses the OTel semantic-
		// convention key `enduser.id`. No-op if there's no active span.
		if span := otelTrace.SpanFromContext(ctx); span.SpanContext().IsValid() {
			span.SetAttributes(attribute.String("enduser.id", token.UID))
		}

		m.logger.Debug("Auth: Request authorized successfully", "uid", token.UID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// extractBearerToken validates the Authorization header per RFC 6750 §2.1 and
// returns either (token, "") or ("", reason). Rejecting duplicate headers,
// whitespace-bearing tokens, and oversized tokens locally avoids parser
// differentials and pointless Firebase round-trips.
func extractBearerToken(h http.Header) (token, reason string) {
	authHeaders := h.Values("Authorization")
	if len(authHeaders) == 0 {
		return "", "missing_header"
	}
	if len(authHeaders) > 1 {
		return "", "multiple_headers"
	}
	if authHeaders[0] == "" {
		return "", "missing_header"
	}
	parts := strings.SplitN(authHeaders[0], " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" || strings.ContainsAny(parts[1], " \t\r\n") {
		return "", "invalid_header_format"
	}
	if len(parts[1]) > maxBearerTokenLength {
		return "", "token_too_large"
	}
	return parts[1], ""
}

// rejectUnauthorized logs an authentication failure with the given reason
// code (plus any extra structured attrs, e.g. "error", err) and writes a 401
// response. Callers must return immediately after invoking it.
func rejectUnauthorized(w http.ResponseWriter, r *http.Request, logger *slog.Logger, reason string, attrs ...any) {
	logger.Warn("Auth: Authentication failed", append([]any{"reason", reason}, attrs...)...)
	w.Header().Set("WWW-Authenticate", "Bearer")
	apierrors.WriteError(w, r, apierrors.ErrUnauthorized, logger)
}
