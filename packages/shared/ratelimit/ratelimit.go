package ratelimit

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/andy-esch/desirelines/packages/shared/apierrors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/time/rate"
)

// defaultMaxClients is the maximum number of per-client limiters tracked concurrently.
// This bounds memory usage to prevent OOM from key-flooding attacks.
const defaultMaxClients = 10000

// Config holds rate limiter settings.
type Config struct {
	// Rate is the number of requests allowed per second.
	Rate float64
	// Burst is the maximum burst size (token bucket capacity).
	Burst int
	// MaxClients is the maximum number of distinct client keys tracked. When full,
	// new keys are rejected with 429 until stale entries are cleaned up. Defaults to 10,000.
	MaxClients int
	// CleanupInterval is how often stale limiters are removed. Defaults to 1 minute.
	CleanupInterval time.Duration
	// TTL is how long an idle limiter is kept before removal. Defaults to 5 minutes.
	TTL time.Duration
	// Skip, when non-nil and returning true for a request, bypasses this limiter
	// for that request entirely (no token consumed, never 429).
	Skip func(*http.Request) bool
	// KeyFunc extracts the rate-limit bucket key from a request (e.g. a verified
	// user ID). When nil or returning "", the limiter falls back to the client IP
	// from r.RemoteAddr (port stripped).
	KeyFunc func(*http.Request) string
	// Name labels this limiter in the desirelines.io/ratelimit/rejected metric
	// (the "limiter" attribute), so a process running several limiters — e.g. the
	// apigateway's default/auth/user/tile — can tell which one is rejecting.
	Name string
	// Meter, when non-nil, is used to create the rejection counter. When nil the
	// limiter simply doesn't emit the metric (tests, or callers without OTel).
	Meter metric.Meter
}

func (c *Config) maxClients() int {
	if c.MaxClients > 0 {
		return c.MaxClients
	}
	return defaultMaxClients
}

func (c *Config) cleanupInterval() time.Duration {
	if c.CleanupInterval > 0 {
		return c.CleanupInterval
	}
	return time.Minute
}

func (c *Config) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return 5 * time.Minute
}

// entry tracks a per-client rate limiter and when it was last used.
type entry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// Limiter manages per-client rate limiters with automatic stale cleanup.
// The number of tracked keys is bounded by MaxClients to prevent memory exhaustion.
type Limiter struct {
	mu         sync.Mutex
	clients    map[string]*entry
	rate       rate.Limit
	burst      int
	maxClients int
	ttl        time.Duration
	skip       func(*http.Request) bool
	keyFunc    func(*http.Request) string
	logger     *slog.Logger
	name       string
	rejected   metric.Int64Counter
}

// New creates a Limiter and starts a background goroutine that removes stale entries.
// The cleanup goroutine stops when ctx is canceled.
func New(ctx context.Context, cfg *Config, logger *slog.Logger) *Limiter {
	// cfg is required (a nil-deref here is a clear fail-fast for a misconfigured
	// caller); the project's linter forbids an explicit panic and an error return
	// would ripple through every composition root. Default a missing logger.
	if logger == nil {
		logger = slog.Default()
	}
	l := &Limiter{
		clients:    make(map[string]*entry),
		rate:       rate.Limit(cfg.Rate),
		burst:      cfg.Burst,
		maxClients: cfg.maxClients(),
		ttl:        cfg.ttl(),
		skip:       cfg.Skip,
		keyFunc:    cfg.KeyFunc,
		logger:     logger,
		name:       cfg.Name,
	}
	if cfg.Meter != nil {
		counter, err := cfg.Meter.Int64Counter(
			"desirelines.io/ratelimit/rejected",
			metric.WithDescription("Requests rejected by the rate limiter, by reason (over_limit|map_full) and limiter"),
		)
		if err != nil {
			logger.Warn("Failed to create ratelimit.rejected counter; rejections won't be metered", "error", err)
		} else {
			l.rejected = counter
		}
	}

	go l.cleanup(ctx, cfg.cleanupInterval())
	return l
}

// recordRejected increments the rejection counter (a no-op when no Meter was
// configured). reason is "over_limit" (the IP's token bucket is empty) or
// "map_full" (the per-IP client map is at capacity).
func (l *Limiter) recordRejected(ctx context.Context, reason string) {
	if l.rejected == nil {
		return
	}
	l.rejected.Add(ctx, 1, metric.WithAttributes(
		attribute.String("reason", reason),
		attribute.String("limiter", l.name),
	))
}

// reject writes the standard 429 response: the Retry-After header, the
// desirelines.io/ratelimit/rejected metric (by reason), and the JSON error body.
func (l *Limiter) reject(w http.ResponseWriter, r *http.Request, retryAfter, reason string) {
	w.Header().Set("Retry-After", retryAfter)
	l.recordRejected(r.Context(), reason)
	apierrors.WriteError(w, r, apierrors.ErrRateLimited, l.logger)
}

// clientKey returns the bucket key for r: KeyFunc's non-empty result, or
// stripPort(r.RemoteAddr) as the IP fallback.
func (l *Limiter) clientKey(r *http.Request) string {
	if l.keyFunc != nil {
		if key := l.keyFunc(r); key != "" {
			return key
		}
	}
	return stripPort(r.RemoteAddr)
}

// Middleware returns chi-compatible middleware that rejects requests exceeding the rate limit.
// When KeyFunc is unset (or returns ""), it expects gcplog.CloudRunRealIP to have
// already run so that r.RemoteAddr contains the client IP.
func (l *Limiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Exempt requests the caller opts out before touching the token buckets.
		if l.skip != nil && l.skip(r) {
			next.ServeHTTP(w, r)
			return
		}

		limiter := l.getLimiter(l.clientKey(r))
		if limiter == nil {
			l.reject(w, r, "60", "map_full")
			return
		}

		// Reserve()+Cancel()-on-reject is how we read Delay() (for the Retry-After
		// header) while emulating Allow(). Per x/time/rate, Cancel() only fully
		// restores the token if no other Reserve/Allow ran on this limiter since —
		// so under same-IP concurrency the accounting is best-effort (marginally
		// stricter than the configured rate). Accepted: we need Delay(), which
		// Allow() doesn't expose.
		reservation := limiter.Reserve()
		delay := reservation.Delay()
		if delay == 0 {
			next.ServeHTTP(w, r)
			return
		}

		// Rate limited — cancel the reservation to return the token.
		reservation.Cancel()

		var retryAfter string
		if delay == rate.InfDuration {
			retryAfter = "3600"
		} else {
			seconds := math.Ceil(delay.Seconds())
			if seconds < 1 {
				seconds = 1
			}
			retryAfter = fmt.Sprintf("%.0f", seconds)
		}

		l.reject(w, r, retryAfter, "over_limit")
	})
}

// getLimiter returns the rate limiter for the given key, creating one if needed.
// Returns nil if the key is unknown and the client map is at capacity.
func (l *Limiter) getLimiter(key string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()

	e, ok := l.clients[key]
	if !ok {
		if len(l.clients) >= l.maxClients {
			// Debug, not Warn: this fires once per request from every new key while
			// the map is full — i.e. it amplifies exactly during the flood the cap
			// defends against. The alertable signal is the
			// desirelines.io/ratelimit/rejected counter (reason="map_full"); the
			// per-key detail stays at Debug.
			l.logger.Debug("Rate limiter client map full, rejecting new client",
				"key", key, "max_clients", l.maxClients)
			return nil
		}
		e = &entry{limiter: rate.NewLimiter(l.rate, l.burst)}
		l.clients[key] = e
	}
	e.lastSeen = time.Now()
	return e.limiter
}

// cleanup periodically removes limiters that haven't been used within the TTL.
func (l *Limiter) cleanup(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.removeStale()
		}
	}
}

// removeStale removes entries older than the configured TTL.
func (l *Limiter) removeStale() {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := time.Now().Add(-l.ttl)
	removed := 0
	for key, e := range l.clients {
		if e.lastSeen.Before(cutoff) {
			delete(l.clients, key)
			removed++
		}
	}
	if removed > 0 {
		l.logger.Debug("Cleaned up stale rate limiters", "removed", removed, "remaining", len(l.clients))
	}
}

// stripPort removes the port suffix from an address (e.g. "1.2.3.4:5678" -> "1.2.3.4").
// If there is no port, the address is returned as-is.
func stripPort(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr // no port or already bare IP
	}
	return host
}
