package allowlist

import (
	"context"
	"time"

	"github.com/andy-esch/desirelines/packages/shared/ttlcache"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// DefaultCacheMaxEntries bounds the number of UIDs or verified sessions held per instance.
const DefaultCacheMaxEntries = 10_000

// DecisionChecker evaluates a single authorization key.
type DecisionChecker[K comparable] interface {
	IsAllowed(context.Context, K) (bool, error)
}

// CachingChecker decorates a decision checker with a bounded TTL cache.
//
// The dispatcher checks a UID on each webhook. The gateway checks a verified
// session on each authenticated request.
//
// Only positive decisions are cached. The dispatcher invalidates a UID on
// deauthorization. The gateway relies on a short TTL across instances.
type CachingChecker[K comparable] struct {
	inner DecisionChecker[K]
	cache *ttlcache.Cache[K, bool]
}

// Invalidator is optionally implemented by a Checker that caches decisions. A
// caller that mutates allowlist state — the dispatcher, when it processes a
// deauth — type-asserts to it and drops the entry, so the change is reflected
// within Firestore-propagation latency instead of after a full TTL. A non-caching
// Checker doesn't implement it, so the assertion no-ops.
type Invalidator interface {
	Invalidate(athleteID string)
}

// Compile-time checks.
var (
	_ Checker     = (*CachingChecker[string])(nil)
	_ Invalidator = (*CachingChecker[string])(nil)
)

// NewCachingChecker wraps inner with a TTL cache.
//
// ttl <= 0 yields a DISABLED cache (every check passes through to inner), matching
// ttlcache's own semantics — it is NOT rewritten to a default. Applying the
// unset-default belongs to the caller's config layer, which alone can distinguish
// "unset" from an explicit "0" (disable). maxEntries <= 0 still takes the package
// default (a memory cap, not a behavior toggle).
func NewCachingChecker[K comparable](inner DecisionChecker[K], ttl time.Duration, maxEntries int) *CachingChecker[K] {
	if maxEntries <= 0 {
		maxEntries = DefaultCacheMaxEntries
	}
	return &CachingChecker[K]{
		inner: inner,
		cache: ttlcache.New[K, bool](ttlcache.Config{TTL: ttl, MaxEntries: maxEntries}),
	}
}

// IsAllowed returns a cached allow when fresh, otherwise delegates.
//
// Always retry denials and errors. A cached denial could silently drop a
// webhook for a newly reauthorized athlete or block a newly admitted session.
// Preserve backend errors so callers can distinguish denial from unavailability.
//
// Stamps desirelines.cache.hit on the active span so a hit is visible in the
// trace both as "span present, no Firestore child" and as an explicit
// attribute, so the optimization can't silently become a blind spot.
func (c *CachingChecker[K]) IsAllowed(ctx context.Context, key K) (bool, error) {
	span := trace.SpanFromContext(ctx)

	if _, ok := c.cache.Get(key); ok {
		// Only "allowed" is ever stored, so a hit is unconditionally true.
		stampCacheHit(span, true)
		return true, nil
	}

	// Sampled before the fetch — see PutIfUnchanged. A deauth invalidates this
	// entry out of band; without the guard a straggler read-through could
	// reinstall allowed=true for a full TTL after the revoke.
	gen := c.cache.Generation()

	allowed, err := c.inner.IsAllowed(ctx, key)
	stampCacheHit(span, false)
	if err != nil {
		//nolint:wrapcheck // Transparent decorator — see the note on the type.
		return false, err
	}

	if allowed {
		c.cache.PutIfUnchanged(key, true, gen)
	}
	return allowed, nil
}

// stampCacheHit records the cache outcome on the active span, so a hit is visible
// in the trace as an attribute and not merely as an absent Firestore child span.
func stampCacheHit(span trace.Span, hit bool) {
	span.SetAttributes(
		attribute.Bool("desirelines.cache.hit", hit),
		attribute.String("desirelines.cache.name", "allowlist"),
	)
}

// Invalidate drops the cached decision for key, so the next IsAllowed
// re-reads Firestore.
//
// This IS wired: the dispatcher calls it when it processes a deauth (which is
// followed, out of process, by the deletion service removing the allowlist doc).
// Without it a straggler webhook arriving after deauth would read a cached
// allowed=true, find the tokens already deleted, and trip the HIGH
// webhook_owner_check_orphan alert — turning the deliberately-quiet stray path
// loud for up to a full TTL. Invalidating here keeps the false-orphan window at
// the inherent Firestore-propagation latency, cache or no cache.
func (c *CachingChecker[K]) Invalidate(key K) {
	c.cache.Invalidate(key)
}
