package ports

import (
	"context"
	"errors"
	"time"

	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
	"github.com/andy-esch/desirelines/packages/shared/stravatoken"
)

// Sentinel errors for port operations.
var (
	// ErrActivityNotFound is returned when a Strava activity does not exist.
	ErrActivityNotFound = errors.New("activity not found")
	// ErrTokenNotFound is returned when no Strava tokens exist for a resolved owner.
	ErrTokenNotFound = errors.New("token not found")
	// ErrStravaAuthFailed is returned when Strava permanently rejected the
	// owner's credentials — a revoked, rotated or otherwise dead refresh
	// token. Deliberately distinct from a transient Strava failure: retrying
	// cannot resolve it, only the athlete re-authorizing can.
	ErrStravaAuthFailed = errors.New("strava authentication failed")
	// ErrRefreshTokenRejected is returned, alongside ErrStravaAuthFailed, when
	// Strava's token endpoint refused the owner's refresh token with its
	// structured refresh-token error. FetchActivity returns it only after an
	// authoritative token-store read still holds the refused credentials, so
	// redelivery cannot help: the athlete has to re-authorize.
	ErrRefreshTokenRejected = errors.New("strava: refresh token rejected")
	// ErrTokenConflict is returned when a concurrent token refresh was detected.
	// The caller should re-read the tokens and retry with the winner's values.
	ErrTokenConflict = errors.New("token conflict: concurrent refresh detected")
)

// Publisher binds an enriched activity event to the connection that handled it.
type Publisher interface {
	Publish(ctx context.Context, enriched *generated.EnrichedEvent, owner CredentialOwner, correlationID string) error
	// Close releases resources held by the publisher.
	// The context can be used to set a deadline for graceful shutdown.
	Close(ctx context.Context) error
}

// DeauthPublisher durably binds confirmed revocation to its original owner.
// The caller must confirm the grant before publishing; attributes are transport
// metadata, never identity supplied by the public webhook.
type DeauthPublisher interface {
	PublishDeauth(ctx context.Context, enriched *generated.EnrichedEvent, owner CredentialOwner, correlationID string) error
	Close(ctx context.Context) error
}

// ActivityRowPublisher sends a serialized analytics row with its captured connection.
type ActivityRowPublisher interface {
	PublishActivityRow(ctx context.Context, data []byte, owner CredentialOwner, correlationID string) error
	// Close releases resources held by the publisher.
	// The context can be used to set a deadline for graceful shutdown.
	Close(ctx context.Context) error
}

// SecretProvider defines the outbound port for retrieving webhook secrets.
// The subscription ID is returned as int32 to match the protobuf field type.
//
// GetSecrets returns both verifyToken and subscriptionID in a single call.
// The verification handler uses only verifyToken, and the event handler uses
// only subscriptionID. This coupling is intentional: both values come from
// the same secret file and share a TTL cache, so a single method keeps the
// interface simple. If the secret source is split in the future, consider
// splitting into VerifyTokenProvider and SubscriptionIDProvider.
type SecretProvider interface {
	GetSecrets() (verifyToken string, subscriptionID int32, err error)
}

// TokenStore defines the outbound port for reading and writing per-user Strava tokens.
type TokenStore interface {
	// ValidateOwner rechecks the active connection generation even on cache hits.
	// Registry failures must remain distinct from ErrTokenNotFound.
	ValidateOwner(context.Context, CredentialOwner) error
	GetTokens(ctx context.Context, owner CredentialOwner) (*stravatoken.Data, error)
	// WriteTokensIfUnmodified atomically checks the active generation and expected
	// last_refreshed before writing. It returns the last_refreshed it stored:
	// the version a later write of these tokens must pass. Returns
	// ErrTokenConflict if another goroutine has already refreshed the tokens
	// (optimistic concurrency).
	WriteTokensIfUnmodified(ctx context.Context, owner CredentialOwner, tokens *stravatoken.Data, expectedLastRefreshed time.Time) (time.Time, error)
	// DeleteTokens removes tokens for the captured connection generation.
	// Returns nil if the tokens do not exist (idempotent).
	DeleteTokens(ctx context.Context, owner CredentialOwner) error
}

// TokenInvalidator is optionally implemented by a TokenStore that caches reads.
// It lets a caller drop a cached entry it has just learned is stale — most
// importantly the Strava client on a rejected refresh, where the poison would
// otherwise be re-served until the cache TTL lapses, and where a fresh token may
// already exist in Firestore (written out-of-process by the apigateway on
// re-auth, which this in-process cache cannot see). A non-caching TokenStore does
// not implement this, so callers type-assert and no-op when it's absent.
type TokenInvalidator interface {
	Invalidate(owner CredentialOwner)
}

// GrantStatus is the outcome of confirming an athlete's Strava authorization.
// It is deliberately tri-state: "could not confirm" (GrantUnknown) must never be
// collapsed into "revoked", because acting on GrantRevoked deletes the athlete's
// data. Only a positively confirmed revocation is GrantRevoked.
type GrantStatus int

const (
	// GrantUnknown means the grant could not be confirmed either way — a transient
	// failure, an ambiguous rejection (e.g. application-credential error), or no
	// stored tokens to check. Callers must NOT delete on this.
	GrantUnknown GrantStatus = iota
	// GrantActive means the grant still works — the athlete has not deauthorized,
	// so a "deauth" event is spurious or forged.
	GrantActive
	// GrantRevoked means the athlete's authorization is positively confirmed dead —
	// a genuine deauthorization. Only this outcome authorizes cleanup.
	GrantRevoked
)

func (s GrantStatus) String() string {
	switch s {
	case GrantActive:
		return "active"
	case GrantRevoked:
		return "revoked"
	default:
		return "unknown"
	}
}

// StravaClient defines the outbound port for fetching activity data from the Strava API.
type StravaClient interface {
	// FetchActivity retrieves the raw JSON for a Strava activity by ID,
	// using tokens for the captured connection generation.
	FetchActivity(ctx context.Context, owner CredentialOwner, activityID int64) ([]byte, error)
	// VerifyGrant reports whether the athlete's Strava authorization is still
	// active, positively revoked, or unconfirmable, by exercising their stored
	// credentials against Strava. It lets the webhook handler confirm an unsigned,
	// unauthenticated deauthorization event before acting on it.
	//
	// Implementations MUST return GrantRevoked only for a positively identified
	// revocation, and MUST rule out a stale/rotated cached token (re-read the
	// authoritative credentials and retry) and non-revocation rejections (e.g.
	// bad application credentials) — both of which surface as a rejected refresh
	// but are NOT the athlete revoking access.
	//
	//   - GrantActive                    the grant still works (spurious/forged event).
	//   - GrantRevoked                   authorization is confirmed dead.
	//   - GrantUnknown + ErrTokenNotFound no stored tokens to confirm against.
	//   - GrantUnknown + other error      a transient/ambiguous failure.
	VerifyGrant(ctx context.Context, owner CredentialOwner) (GrantStatus, error)
}
