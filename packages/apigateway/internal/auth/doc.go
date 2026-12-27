// Package auth provides HTTP handlers for the Strava OAuth2 authorization code flow.
//
// # Endpoints
//
//   - GET /auth/strava   — Canonicalizes the frontend and forwards the tab intent
//   - GET /auth/strava/start — Issues browser-bound state and redirects to Strava
//   - GET /auth/callback  — Handles the OAuth callback from Strava
//
// These endpoints are public (no auth middleware) because they are part of the
// login flow itself. The callback produces a Firebase custom token that the
// frontend uses for subsequent authenticated requests.
//
// # OAuth Flow
//
// The flow follows the standard OAuth2 authorization code grant:
//
//  1. The canonical frontend supplies the tab intent to /auth/strava
//  2. User approves on Strava → Strava redirects to /auth/callback with code
//  3. Callback validates state, exchanges code for Strava tokens
//  4. Resolves the active Strava connection to an app UID and checks its admission
//  5. Rechecks the same ownership pair/admission and writes tokens + profile atomically
//  6. Creates a Firebase custom token for the resolved UID with the intent from signed state
//  7. Redirects to frontend with token in URL fragment (#token=...)
//
// URL fragments are used for token delivery because fragments are never sent
// to servers, preventing token leakage in server logs, Referer headers, and
// proxy logs. The frontend reads the token via window.location.hash.
//
// # Error Handling
//
// All errors during the browser redirect flow are communicated via redirect
// to {FRONTEND_URL}/auth/error?error={code} rather than JSON responses,
// because the user is in a browser-based OAuth flow. Error codes:
//
//   - access_denied: User denied Strava authorization
//   - invalid_state: CSRF state token invalid or expired
//   - missing_code: No authorization code in callback
//   - exchange_failed: Strava token exchange failed or returned invalid data
//   - insufficient_scope: The user did not grant activity:read_all
//   - not_invited: No active mapping or the app UID is not admitted
//   - sign_in_moved: This account retired Strava sign-in
//   - server_error: Internal error (Firestore, Firebase, etc.)
//
// # Architecture
//
// The package follows hexagonal architecture with port interfaces:
//
//   - [StravaOAuthClient]: Exchanges authorization code for tokens
//   - [ConnectionResolver]: Resolves a Strava subject to its app UID
//   - [TokenStore]: Revalidates ownership/admission and writes tokens/profile
//   - [allowlist.Checker]: Checks if the app UID is admitted (shared package)
//   - [FirebaseAuthClient]: Creates Firebase custom tokens with the login intent
//
// All dependencies are injected via [HandlerConfig] and [NewHandler].
// Production adapters live in adapters/strava/ and adapters/firestore/.
//
// # State Tokens
//
// CSRF protection uses signed JWTs (HMAC-SHA256) with 10-minute expiry and
// random nonces. See [generateState] and [validateState] in state.go.
package auth
