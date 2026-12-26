// Package postgres provides PostgreSQL adapter for hexagonal architecture.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"
)

// Pool configuration defaults (can be overridden via environment variables).
// These are optimized for serverless environments like Cloud Run connecting to
// Neon's pooled endpoints (which have built-in PgBouncer). The low MaxConns
// setting works well with Neon's pooler since connection multiplexing happens
// server-side - we maintain few client connections while Neon efficiently
// shares database connections across all clients.
//
// Environment variables:
//   - DB_POOL_MAX_CONNS: Maximum connections (default: 5)
//   - DB_POOL_MIN_CONNS: Minimum connections to maintain (default: 0)
//   - DB_POOL_MAX_CONN_LIFETIME_MINUTES: Connection refresh interval (default: 30)
//   - DB_POOL_MAX_CONN_IDLE_MINUTES: Idle connection timeout (default: 5)
//   - DB_POOL_HEALTH_CHECK_MINUTES: Health check interval (default: 1)
//   - DB_SLOW_QUERY_THRESHOLD_MS: Slow-query WARN log threshold in ms
//     (default: 500). Set to 0 to disable per-query slow logging entirely.
//   - DB_STATEMENT_TIMEOUT_MS: Server-side per-statement cap (default: 30000).
//     Set to 0 to leave the server default (no cap) in place.
//   - DB_IDLE_IN_TXN_TIMEOUT_MS: Server-side cap on a session sitting idle
//     inside an open transaction (default: 60000). Set to 0 to disable.
//
// Note: MinConns must be <= MaxConns. pgxpool handles violations gracefully
// (caps at MaxConns) but we validate early for clearer error messages.
const (
	defaultMaxConns             = 5                // Low max for Cloud Run + Neon pooler
	defaultMinConns             = 0                // Scale to zero when idle
	defaultMaxConnLifetime      = 30 * time.Minute // Refresh connections periodically
	defaultMaxConnIdleTime      = 5 * time.Minute  // Release idle connections quickly
	defaultHealthCheckPeriod    = 1 * time.Minute
	defaultSlowQueryThresholdMs = 500 // Matches existing P99 OTel histogram alert threshold

	// defaultStatementTimeoutMs bounds a single statement server-side. Without
	// it a stuck query holds the request (and its pooled connection) for as
	// long as the client waits, so the per-request timeout budget leaks at the
	// database boundary. 30s sits below Cloud Run's 60s request cap so Postgres
	// gives up first and the handler gets a real error to log, rather than the
	// platform killing the request with no attribution.
	defaultStatementTimeoutMs = 30_000

	// defaultIdleInTxnTimeoutMs bounds a session parked inside an open
	// transaction. statement_timeout does not cover this: a transaction that
	// BEGINs and then stalls between statements runs no statement at all while
	// still pinning a connection and holding its locks. Set above
	// statement_timeout so a slow-but-progressing transaction isn't killed by
	// the wrong limit.
	defaultIdleInTxnTimeoutMs = 60_000
)

// Sentinel errors for connection string and pool configuration validation.
var (
	// ErrMissingApplicationName indicates connection string is missing required application_name parameter.
	ErrMissingApplicationName = errors.New(
		"connection string must include 'application_name' parameter for observability")

	// ErrInvalidScheme indicates connection string has wrong URL scheme.
	ErrInvalidScheme = errors.New(
		"connection string must use 'postgresql' scheme")

	// ErrInvalidURL carries no detail: url.Parse errors quote the raw input,
	// password included.
	ErrInvalidURL = errors.New("invalid connection string URL (details redacted)")

	// ErrUnverifiedTLS indicates a connection string that would accept any
	// server certificate.
	ErrUnverifiedTLS = errors.New(
		"connection string must set sslmode=verify-full so the server certificate is verified")

	// ErrInvalidPoolConfig indicates pool configuration is invalid (e.g., MinConns > MaxConns).
	ErrInvalidPoolConfig = errors.New(
		"invalid pool configuration: DB_POOL_MIN_CONNS must be <= DB_POOL_MAX_CONNS")
)

// Pool wraps pgxpool.Pool for connection management and carries the configured
// logger and transaction-local timeout settings applied inside each tenant
// transaction (see tenant_tx.go).
// For pool statistics, use the embedded Pool.Stat() method directly.
type Pool struct {
	*pgxpool.Pool
	logger             *slog.Logger
	statementTimeoutMs int32
	idleInTxnTimeoutMs int32
}

// NewPool creates a PostgreSQL connection pool optimized for serverless environments.
// Connection string must be provided by the caller.
// Validates that application_name is present for observability.
//
// Connectivity is verified lazily — the pool does not ping at construction
// time. On Neon's free tier, every cold-start ping wakes a suspended compute
// for the full 5-minute idle window; with min_instances=0 this would burn the
// CU-hour budget. The hourly Cloud Scheduler /api/ready probe is the canary
// that catches a broken connection string or unreachable DB. See the
// optimize-database-compute-usage task for the full analysis.
//
// The tracer is used to emit `postgres.session.acquire` spans on every
// pool checkout via pgxpool's AcquireTracer interface. Pass nil to disable
// (spans become no-ops); production callers should pass providers.Tracer
// from the OTel setup.
func NewPool(ctx context.Context, connString string, logger *slog.Logger, tracer trace.Tracer) (*Pool, error) {
	// Validate connection string format and required parameters
	if validateErr := validateConnectionString(connString); validateErr != nil {
		return nil, validateErr
	}

	config, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("parse connection string: %w", err)
	}

	// Serverless-friendly pool settings (configurable via environment variables)
	config.MaxConns = getInt32Env("DB_POOL_MAX_CONNS", defaultMaxConns)
	config.MinConns = getInt32Env("DB_POOL_MIN_CONNS", defaultMinConns)
	config.MaxConnLifetime = getDurationEnvMinutes("DB_POOL_MAX_CONN_LIFETIME_MINUTES", defaultMaxConnLifetime)
	config.MaxConnIdleTime = getDurationEnvMinutes("DB_POOL_MAX_CONN_IDLE_MINUTES", defaultMaxConnIdleTime)
	config.HealthCheckPeriod = getDurationEnvMinutes("DB_POOL_HEALTH_CHECK_MINUTES", defaultHealthCheckPeriod)

	// Validate pool configuration - pgxpool handles this gracefully (caps at MaxConns)
	// but we fail early with a clear error message for easier debugging.
	if config.MaxConns < 1 {
		return nil, fmt.Errorf("%w: DB_POOL_MAX_CONNS must be >= 1, got %d", ErrInvalidPoolConfig, config.MaxConns)
	}
	if config.MinConns > config.MaxConns {
		return nil, fmt.Errorf("%w: min=%d, max=%d", ErrInvalidPoolConfig, config.MinConns, config.MaxConns)
	}

	// CacheDescribe keeps 1-RTT binary extended protocol in steady state while
	// using unnamed ExecParams statements instead of server-side named prepared
	// statements. This makes the pool immune to PgBouncer statement-cache limits,
	// failovers, and error-triggered DEALLOCATE round trips in transaction mode.
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe

	// Server-side timeouts: sent both as discrete startup RuntimeParams (for
	// direct connections / Ping) and via transaction-local SET LOCAL inside
	// every tenant batch (tenant_tx.go) because PgBouncer transaction mode does
	// not guarantee startup timeout GUCs survive pooled backend switches.
	// Never collapse these into a libpq `options` string — Neon rejects that.
	statementTimeoutMs := getInt32Env("DB_STATEMENT_TIMEOUT_MS", defaultStatementTimeoutMs)
	if statementTimeoutMs > 0 {
		config.ConnConfig.RuntimeParams["statement_timeout"] = strconv.Itoa(int(statementTimeoutMs))
	}
	idleInTxnTimeoutMs := getInt32Env("DB_IDLE_IN_TXN_TIMEOUT_MS", defaultIdleInTxnTimeoutMs)
	if idleInTxnTimeoutMs > 0 {
		config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = strconv.Itoa(int(idleInTxnTimeoutMs))
	}

	// pgx tracer combines slow-query logging (gated by DB_SLOW_QUERY_THRESHOLD_MS;
	// 0 disables the WARN logs) with `postgres.session.acquire` OTel span
	// emission (always on when tracer != nil). The tracer object implements
	// both pgx.QueryTracer and pgxpool.AcquireTracer; pgxpool detects each via
	// type assertion. We always install it because the acquire span has
	// negligible overhead (sub-microsecond) and we want it in production
	// regardless of the slow-query threshold.
	slowMs := getInt32Env("DB_SLOW_QUERY_THRESHOLD_MS", defaultSlowQueryThresholdMs)
	config.ConnConfig.Tracer = newPgxTracer(
		logger,
		time.Duration(slowMs)*time.Millisecond,
		tracer,
	)

	logger.Info("Creating PostgreSQL connection pool",
		"max_conns", config.MaxConns,
		"min_conns", config.MinConns,
		"slow_query_threshold_ms", slowMs,
		"statement_timeout_ms", statementTimeoutMs,
		"idle_in_txn_timeout_ms", idleInTxnTimeoutMs,
	)

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}

	return &Pool{
		Pool:               pool,
		logger:             logger,
		statementTimeoutMs: statementTimeoutMs,
		idleInTxnTimeoutMs: idleInTxnTimeoutMs,
	}, nil
}

// validateConnectionString validates application-specific connection string requirements.
// pgxpool.ParseConfig() handles standard validation (host, port, database, credentials),
// so we only check requirements that pgx doesn't enforce:
// - Valid URL syntax
// - postgresql:// scheme (not mysql://, etc.)
// - application_name parameter for observability (pg_stat_activity, Neon logs)
func validateConnectionString(connString string) error {
	parsed, err := url.Parse(connString)
	if err != nil {
		return ErrInvalidURL
	}

	// Validate scheme - must be postgresql (pgx doesn't use +driver suffix)
	if parsed.Scheme != "postgresql" {
		return fmt.Errorf("%w: got %q", ErrInvalidScheme, parsed.Scheme)
	}

	// Validate application_name is present for observability
	if parsed.Query().Get("application_name") == "" {
		return ErrMissingApplicationName
	}

	return nil
}

// RequireVerifiedTLS rejects a connection string unless every sslmode it sets
// is verify-full. Weaker modes skip the server certificate check (pgx sets
// InsecureSkipVerify for sslmode=require). Every occurrence is checked so a
// duplicate cannot slip a weaker mode past the driver.
func RequireVerifiedTLS(connString string) error {
	parsed, err := url.Parse(connString)
	if err != nil {
		return ErrInvalidURL
	}

	modes := parsed.Query()["sslmode"]
	if len(modes) == 0 {
		return fmt.Errorf("%w: sslmode is unset", ErrUnverifiedTLS)
	}
	for _, mode := range modes {
		if mode != "verify-full" {
			return fmt.Errorf("%w: got sslmode=%q", ErrUnverifiedTLS, mode)
		}
	}

	return nil
}

// getInt32Env reads an int32 from environment variable.
// Returns defaultValue if the environment variable is not set or invalid.
func getInt32Env(key string, defaultValue int32) int32 {
	if value := os.Getenv(key); value != "" {
		i, err := strconv.ParseInt(value, 10, 32)
		if err == nil && i >= 0 {
			return int32(i)
		}
		if err != nil {
			// #nosec G706 - environment variable values are logged for configuration debugging.
			slog.Warn("Invalid environment variable value, using default", "key", key, "value", value, "error", err)
		} else {
			// #nosec G706 - environment variable values are logged for configuration debugging.
			slog.Warn("Invalid environment variable value (must be non-negative), using default", "key", key, "value", value)
		}
	}
	return defaultValue
}

// getDurationEnvMinutes reads a duration (in minutes) from environment variable.
// Returns defaultValue if the environment variable is not set or invalid.
func getDurationEnvMinutes(key string, defaultValue time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		minutes, err := strconv.Atoi(value)
		if err == nil && minutes > 0 {
			return time.Duration(minutes) * time.Minute
		}
		if err != nil {
			// #nosec G706 - environment variable values are logged for configuration debugging.
			slog.Warn("Invalid environment variable value, using default", "key", key, "value", value, "error", err)
		} else {
			// #nosec G706 - environment variable values are logged for configuration debugging.
			slog.Warn("Invalid environment variable value (must be positive), using default", "key", key, "value", value)
		}
	}
	return defaultValue
}
