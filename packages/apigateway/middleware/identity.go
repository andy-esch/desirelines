package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"firebase.google.com/go/v4/auth"
	appauth "github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/shared/apierrors"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"go.opentelemetry.io/otel/metric"
	otelTrace "go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// GetSession returns the session IdentityMiddleware verified for this request.
func GetSession(ctx context.Context) (appauth.Session, bool) {
	session, ok := ctx.Value(sessionKey).(appauth.Session)
	return session, ok
}

// WithSession returns a copy of ctx carrying a verified session.
func WithSession(ctx context.Context, session appauth.Session) context.Context {
	return context.WithValue(ctx, sessionKey, session)
}

// GetSignInTime returns when the person last proved their identity. A refreshed
// token keeps the original time. It is zero if unknown, which counts as long ago.
func GetSignInTime(ctx context.Context) time.Time {
	if signedIn, ok := ctx.Value(signInTimeKey).(time.Time); ok {
		return signedIn
	}
	return time.Time{}
}

// WithSignInTime returns a copy of ctx carrying the sign-in time.
func WithSignInTime(ctx context.Context, signedIn time.Time) context.Context {
	return context.WithValue(ctx, signInTimeKey, signedIn)
}

// RevocationVerifier verifies an ID token and checks the login's current state.
type RevocationVerifier interface {
	VerifyIDTokenAndCheckRevoked(ctx context.Context, idToken string) (*auth.Token, error)
}

// IdentityMiddleware proves who is calling WITHOUT checking app access. Only the
// admission and account deletion endpoints may use it; every route that serves
// data needs AuthMiddleware. It sets the session but never the user ID, so a data
// handler mounted here by mistake finds no user.
type IdentityMiddleware struct {
	verifier  RevocationVerifier
	logger    *slog.Logger
	histogram metric.Float64Histogram
	tracer    otelTrace.Tracer
}

// NewIdentityMiddleware requires a verifier and logger. The histogram and tracer
// are optional, as in NewAuthMiddleware.
func NewIdentityMiddleware(verifier RevocationVerifier, logger *slog.Logger, histogram metric.Float64Histogram, tracer otelTrace.Tracer) (*IdentityMiddleware, error) {
	if verifier == nil || logger == nil {
		return nil, errors.New("identity middleware: token verifier and logger are required")
	}
	if tracer == nil {
		tracer = tracenoop.NewTracerProvider().Tracer("")
	}
	return &IdentityMiddleware{verifier: verifier, logger: logger, histogram: histogram, tracer: tracer}, nil
}

// Middleware rejects invalid, revoked and disabled logins with 401. If Firebase
// cannot be reached it answers 503, so the client retries instead of signing out.
func (m *IdentityMiddleware) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idToken, reason := extractBearerToken(r.Header)
		if reason != "" {
			rejectUnauthorized(w, r, m.logger, reason)
			return
		}
		verifyCtx, cancel := context.WithTimeout(r.Context(), accessCheckTimeout)
		defer cancel()
		ctx, spanDone := otel.StartSpan(verifyCtx, m.tracer, "auth.verify_id_token")
		done := otel.RecordDuration(ctx, m.histogram)
		token, err := m.verifier.VerifyIDTokenAndCheckRevoked(ctx, idToken)
		done(err)
		spanDone(err)
		if err != nil && !auth.IsIDTokenInvalid(err) && !auth.IsUserNotFound(err) {
			m.logger.Error("Auth: Login check failed", "error", err)
			apierrors.WriteCoded(w, r, m.logger, http.StatusServiceUnavailable,
				"AUTHORIZATION_UNAVAILABLE", "Authorization temporarily unavailable", "login check failed")
			return
		}
		if err != nil || token == nil || token.UID == "" {
			rejectUnauthorized(w, r, m.logger, "token_verification_failed", "error", err)
			return
		}
		identified := WithSession(r.Context(), appauth.SessionFromToken(token))
		if token.AuthTime > 0 {
			identified = WithSignInTime(identified, time.Unix(token.AuthTime, 0))
		}
		next.ServeHTTP(w, r.WithContext(identified))
	})
}
