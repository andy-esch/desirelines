// Package middleware provides HTTP middleware for the API Gateway.
//
// # Firebase Authentication
//
// The primary middleware is [AuthMiddleware], which validates Firebase ID tokens
// and injects the authenticated user's ID into the request context.
//
// [NewAuthMiddleware] requires an access checker, which re-checks the Firestore
// admission and session policy, so removing access takes effect no later than
// the configured short positive-cache TTL:
//
//	auth, err := middleware.NewAuthMiddleware(authClient, access, logger, authHist, accessHist, tracer)
//
// Apply it to protected routes:
//
//	r.Route("/api", func(r chi.Router) {
//	    r.Use(auth.Middleware)
//	    r.Get("/activities", handleActivities)
//	})
//
// # User ID Context
//
// On successful authentication, the middleware injects the Firebase UID into the
// request context. Downstream handlers can retrieve it with [GetUserID]:
//
//	uid := middleware.GetUserID(r.Context())
//
// The UID is the opaque Firebase account key stored in PostgreSQL user_id.
//
// # Authentication Flow
//
// The middleware performs these checks in order:
//
//  1. Extract Bearer token from Authorization header
//  2. Verify token with Firebase Admin SDK
//  3. Check admission and session claims (required; see [NewAuthMiddleware])
//  4. Inject UID into request context
//
// # Failure Reason Codes
//
// Authentication failures are logged with reason codes for monitoring:
//
//   - missing_header: No Authorization header present
//   - invalid_header_format: Header not in "Bearer <token>" format
//   - token_too_large: Bearer token exceeded the accepted size bound
//   - token_verification_failed: Firebase rejected the token
//
// These codes enable log aggregation and alerting on authentication issues.
//
// # Testing
//
// The [TokenVerifier] interface allows mocking Firebase for tests:
//
//	type mockVerifier struct{}
//	func (m *mockVerifier) VerifyIDToken(ctx context.Context, token string) (*auth.Token, error) {
//	    return &auth.Token{UID: "12345", Firebase: auth.FirebaseInfo{SignInProvider: "custom"}}, nil
//	}
package middleware
