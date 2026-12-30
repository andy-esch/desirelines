// Package health provides the liveness and readiness endpoint handlers.
//
// HandleLive serves /api/health: a cheap process-alive check with no
// dependency probes. Cloud Run's container probe and the GCP uptime check
// hit this path.
//
// HandleReady serves /api/ready: pings the database via the Pinger interface
// and, when configured, runs a tenant-scoped read canary, returning 503 if the
// DB is unreachable or the canary observes empty data. An authenticated Cloud
// Scheduler job hits this path hourly. Keeping DB probes off /api/health keeps
// high-frequency liveness checks off Neon's compute meter.
package health

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
)

const (
	// StatusHealthy indicates the service or component is functioning normally.
	StatusHealthy = "healthy"
	// StatusUnhealthy indicates the service or component has issues.
	StatusUnhealthy = "unhealthy"

	// LogEventReadinessDBUnhealthy is the structured-log "event" field value
	// emitted exactly once on a genuine (post-retry) readiness DB failure. The
	// Terraform log-based metric apigateway_readiness_failures filters on
	// jsonPayload.event="readiness_db_unhealthy", so this is a MONITORING
	// CONTRACT: keying the metric on this field (not the human-readable message)
	// lets the message wording drift freely without silently breaking the alert.
	// Do not rename without updating terraform/modules/desirelines/readiness_probes.tf
	// AND the contract test (TestHandleReady_MonitoredEventContract).
	LogEventReadinessDBUnhealthy = "readiness_db_unhealthy"

	// LogEventReadinessCanaryHealthy is the UID-free structured-log "event"
	// field emitted at INFO severity when /api/ready's tenant canary succeeds.
	// Feeds google_logging_metric.readiness_probe_healthy in
	// terraform/modules/desirelines/readiness_probes.tf so deployment readiness
	// gates can correlate this event to the serving Cloud Run revision and prove
	// the canary actually executed and passed. Do not rename without updating
	// readiness_probes.tf AND handler_test.go.
	LogEventReadinessCanaryHealthy = "readiness_canary_healthy"

	// LogEventReadinessPingHealthy is the structured-log "event" field emitted
	// at INFO severity when /api/ready's DB ping succeeds with the tenant canary
	// explicitly disabled. Feeds google_logging_metric.readiness_probe_healthy
	// and is kept distinct from LogEventReadinessCanaryHealthy so deployment
	// gates cannot mistake a ping-only 200 for a passing RLS canary. Do not
	// rename without updating readiness_probes.tf AND handler_test.go.
	LogEventReadinessPingHealthy = "readiness_ping_healthy"

	// LogEventTenantRLSError is the structured-log "event" field value shared
	// with google_logging_metric.postgres_tenant_rls_errors in
	// terraform/modules/desirelines/monitoring.tf. Emitted at ERROR severity
	// when the readiness tenant canary executes cleanly but observes zero
	// activities, routes, or external-ID mappings (the silent-200 failure mode
	// under active RLS). Do not rename without updating monitoring.tf AND
	// handler_test.go.
	LogEventTenantRLSError = "postgres_tenant_rls_error"
	// ReasonReadinessCanaryEmpty is the bounded "reason" label extracted by
	// google_logging_metric.postgres_tenant_rls_errors for silent empty canary
	// reads on /api/ready.
	ReasonReadinessCanaryEmpty = "readiness_canary_empty"
	// OperationReadinessCanary is the bounded "operation" label extracted by
	// google_logging_metric.postgres_tenant_rls_errors for the readiness canary.
	OperationReadinessCanary = "readiness_canary"

	// DefaultHealthCheckTimeout is the default per-attempt timeout for database
	// health checks. Sized for Neon cold-starts: the hourly Cloud Scheduler
	// /api/ready probe almost always lands on a suspended compute (5-min idle
	// window), and the wake routinely takes several seconds. A tighter budget
	// here flags every cold wake as "unhealthy" even when the DB is fine.
	DefaultHealthCheckTimeout = 10 * time.Second

	// DefaultHealthCheckRetryBackoff is the pause between the initial ping and
	// the single retry. Per Neon's official cold-start guidance: pair a longer
	// per-attempt timeout with a retry-after-backoff to absorb tail wake-time
	// without inflating the timeout to absurd values. One retry is enough —
	// genuine outages will keep failing on attempt #2.
	DefaultHealthCheckRetryBackoff = time.Second
)

// Pinger is a minimal interface for health checking database connectivity.
// This follows the Interface Segregation Principle - the health handler only
// needs Ping(), not the full ActivityRepository interface. Any type with a
// Ping method (including repository.ActivityRepository) satisfies this interface.
type Pinger interface {
	Ping(ctx context.Context) error
}

// TenantCanaryChecker verifies that tenant-scoped PostgreSQL reads return
// non-empty data across activities, routes/regions, and external-ID mappings
// for a designated canary account. Keeping this a narrow interface avoids
// bloating repository mocks.
type TenantCanaryChecker interface {
	CheckTenantCanary(ctx context.Context, userID string) (hasActivities, hasRoutes, hasExternalIDs bool, err error)
}

// nonRetryableRLSError is implemented by database errors that were already
// classified and logged under postgres_tenant_rls_error (e.g., SQLSTATE 42501,
// invalid tenant context, or non-canceled set_config failures). The readiness
// canary fails closed immediately on these without retrying or emitting a
// duplicate readiness_db_unhealthy connectivity warning.
type nonRetryableRLSError interface {
	IsTenantRLSError() bool
}

func isTenantRLSError(err error) bool {
	var rlsErr nonRetryableRLSError
	return errors.As(err, &rlsErr) && rlsErr.IsTenantRLSError()
}

func classifyCanaryError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "database_error"
	}
}

func redactCanaryUID(err error, uid string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if uid == "" {
		return msg
	}
	return strings.ReplaceAll(msg, uid, "[redacted]")
}

// Response is the JSON structure returned by the health endpoint.
type Response struct {
	Status     string `json:"status"`
	Database   string `json:"database,omitempty"`
	TenantRead string `json:"tenant_read,omitempty"`
}

// Handler holds dependencies for the health check handler.
type Handler struct {
	pinger        Pinger
	canaryChecker TenantCanaryChecker
	canaryUserID  string
	logger        *slog.Logger
	timeout       time.Duration
	retryBackoff  time.Duration
}

// NewHandler creates a new health check handler with default timeout.
// The pinger parameter can be nil if no database is configured, or any type
// that implements Ping() (e.g., repository.ActivityRepository).
func NewHandler(pinger Pinger, logger *slog.Logger) *Handler {
	return NewHandlerWithTimeout(pinger, logger, DefaultHealthCheckTimeout)
}

// NewHandlerWithTimeout creates a new health check handler with custom
// per-attempt timeout. Retry backoff uses DefaultHealthCheckRetryBackoff.
func NewHandlerWithTimeout(pinger Pinger, logger *slog.Logger, timeout time.Duration) *Handler {
	return NewHandlerWithOptions(pinger, logger, timeout, DefaultHealthCheckRetryBackoff)
}

// NewHandlerWithOptions creates a health check handler with full control over
// per-attempt timeout and retry backoff.
func NewHandlerWithOptions(pinger Pinger, logger *slog.Logger, timeout, retryBackoff time.Duration) *Handler {
	return &Handler{
		pinger:       pinger,
		logger:       logger,
		timeout:      timeout,
		retryBackoff: retryBackoff,
	}
}

// WithTenantCanary returns a shallow copy of h configured to run a read-only
// tenant-isolation canary on /api/ready after Ping succeeds. When userID is
// empty, the canary is disabled (e.g., local development). HandleLive never
// invokes the canary.
func (h *Handler) WithTenantCanary(checker TenantCanaryChecker, userID string) *Handler {
	copyHandler := *h
	copyHandler.canaryChecker = checker
	copyHandler.canaryUserID = userID
	return &copyHandler
}

// HandleLive returns process liveness. Always 200 with {"status":"healthy"}.
// No DB ping, no Pinger call — this path is hit by Cloud Run's probe and the
// GCP uptime check, which would otherwise keep Neon's compute warm 24/7.
func (h *Handler) HandleLive(w http.ResponseWriter, _ *http.Request) {
	server.RespondJSON(w, http.StatusOK, Response{Status: StatusHealthy}, h.logger)
}

// totalBudget bounds the entire /api/ready handler (ping + retry + canary +
// retry) to one shared deadline matching 2*timeout + retryBackoff (21s with
// defaults). Keeping ping and canary inside one budget leaves ample margin
// inside the 30s HTTP WriteTimeout for OIDC validation (up to 5s), deferred
// rollback cleanup (up to 2s), and JSON response writing.
func (h *Handler) totalBudget() time.Duration {
	return 2*h.timeout + h.retryBackoff
}

// attemptContext caps an individual DB attempt to min(h.timeout, remaining)
// within the shared readiness budget.
func attemptContext(parent context.Context, capTimeout time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			ctx, cancel := context.WithCancel(parent)
			cancel()
			return ctx, cancel
		}
		if remaining < capTimeout {
			capTimeout = remaining
		}
	}
	return context.WithTimeout(parent, capTimeout)
}

// canRetry reports whether the shared readiness budget has enough time left
// after waiting retryBackoff to make a second attempt worthwhile.
func canRetry(parent context.Context, backoff time.Duration) bool {
	if parent.Err() != nil {
		return false
	}
	if deadline, ok := parent.Deadline(); ok {
		return time.Until(deadline) > backoff
	}
	return true
}

// HandleReady returns readiness, including database connectivity and (when
// configured) a tenant-scoped read canary confirming RLS does not silently
// return empty data. Returns 200 OK when healthy, 503 Service Unavailable
// when the database is unreachable or the tenant canary fails.
// Hit hourly by Cloud Scheduler and after every deploy by verify-readiness.
func (h *Handler) HandleReady(w http.ResponseWriter, r *http.Request) {
	readyCtx, cancel := context.WithTimeout(r.Context(), h.totalBudget())
	defer cancel()

	response := Response{
		Status: StatusHealthy,
	}
	statusCode := http.StatusOK

	if h.pinger != nil {
		if err := h.pingWithRetry(readyCtx); err != nil {
			// The "event" field is the monitoring contract — see
			// LogEventReadinessDBUnhealthy. Only this genuine post-retry failure
			// carries it; the transient ", retrying" line in pingWithRetry must
			// not, or recovered cold starts would inflate the metric.
			h.logger.Warn("Database health check failed", "event", LogEventReadinessDBUnhealthy, "error", err)
			response.Status = StatusUnhealthy
			response.Database = StatusUnhealthy
			statusCode = http.StatusServiceUnavailable
		} else {
			response.Database = StatusHealthy
		}
	}

	if statusCode == http.StatusOK {
		if h.canaryUserID != "" {
			statusCode = h.runTenantCanary(readyCtx, &response)
		} else if h.pinger != nil {
			h.logger.InfoContext(readyCtx, "Readiness database ping passed",
				"event", LogEventReadinessPingHealthy,
				"database", StatusHealthy,
			)
		}
	}

	server.RespondJSON(w, statusCode, response, h.logger)
}

// runTenantCanary verifies that the configured canary account returns visible
// rows across activities, routes/regions, and external-ID mappings under active
// RLS. Transient DB/transport errors retry once within the shared readiness
// budget and surface as readiness_db_unhealthy; deterministic RLS/permission
// errors (already logged under postgres_tenant_rls_error) and clean empty reads
// fail closed immediately with HTTP 503 without retrying or double-logging.
func (h *Handler) runTenantCanary(ctx context.Context, response *Response) int {
	if h.canaryChecker == nil {
		h.logger.Warn("Readiness tenant canary checker not configured",
			"event", LogEventReadinessDBUnhealthy)
		response.Status = StatusUnhealthy
		response.TenantRead = StatusUnhealthy
		return http.StatusServiceUnavailable
	}

	hasActivities, hasRoutes, hasExternalIDs, err := h.checkCanaryWithRetry(ctx)
	if err != nil {
		if isTenantRLSError(err) {
			// Already classified and logged once at ERROR severity under
			// postgres_tenant_rls_error by queryTenantRows; fail closed without
			// emitting a duplicate readiness_db_unhealthy connectivity warning.
			response.Status = StatusUnhealthy
			response.TenantRead = StatusUnhealthy
			return http.StatusServiceUnavailable
		}
		h.logger.Warn("Readiness tenant canary query failed",
			"event", LogEventReadinessDBUnhealthy,
			"error_class", classifyCanaryError(err),
			"error", redactCanaryUID(err, h.canaryUserID),
		)
		response.Status = StatusUnhealthy
		response.Database = StatusUnhealthy
		response.TenantRead = StatusUnhealthy
		return http.StatusServiceUnavailable
	}

	if !hasActivities || !hasRoutes || !hasExternalIDs {
		// Monitoring contract: ERROR severity + postgres_tenant_rls_error event
		// feeds google_logging_metric.postgres_tenant_rls_errors. Never log the
		// canary UID.
		h.logger.ErrorContext(ctx, "Readiness tenant canary returned empty activity data",
			"event", LogEventTenantRLSError,
			"reason", ReasonReadinessCanaryEmpty,
			"operation", OperationReadinessCanary,
			"has_activities", hasActivities,
			"has_routes", hasRoutes,
			"has_external_ids", hasExternalIDs,
		)
		response.Status = StatusUnhealthy
		response.TenantRead = StatusUnhealthy
		return http.StatusServiceUnavailable
	}

	h.logger.InfoContext(ctx, "Readiness tenant canary passed",
		"event", LogEventReadinessCanaryHealthy,
		"tenant_read", StatusHealthy,
	)
	response.TenantRead = StatusHealthy
	return http.StatusOK
}

// checkCanaryWithRetry runs CheckTenantCanary with at most one retry after
// backoff on transient DB/transport errors when the shared readiness budget
// permits. Deterministic RLS/permission errors and clean empty reads are never
// retried.
func (h *Handler) checkCanaryWithRetry(parent context.Context) (hasActivities, hasRoutes, hasExternalIDs bool, err error) {
	ctx, cancel := attemptContext(parent, h.timeout)
	hasActivities, hasRoutes, hasExternalIDs, firstErr := h.canaryChecker.CheckTenantCanary(ctx, h.canaryUserID)
	cancel()
	if firstErr == nil {
		return hasActivities, hasRoutes, hasExternalIDs, nil
	}
	if isTenantRLSError(firstErr) {
		return false, false, false, fmt.Errorf("tenant canary RLS error: %w", firstErr)
	}
	if !canRetry(parent, h.retryBackoff) {
		return false, false, false, fmt.Errorf("tenant canary exhausted readiness budget: %w", firstErr)
	}

	h.logger.Warn("Readiness tenant canary query failed, retrying",
		"error_class", classifyCanaryError(firstErr),
		"error", redactCanaryUID(firstErr, h.canaryUserID),
		"backoff", h.retryBackoff,
	)

	select {
	case <-time.After(h.retryBackoff):
	case <-parent.Done():
		return false, false, false, fmt.Errorf("readiness canary backoff interrupted: %w", parent.Err())
	}

	ctx2, cancel2 := attemptContext(parent, h.timeout)
	defer cancel2()
	hasActivities, hasRoutes, hasExternalIDs, retryErr := h.canaryChecker.CheckTenantCanary(ctx2, h.canaryUserID)
	if retryErr != nil {
		if isTenantRLSError(retryErr) {
			return false, false, false, fmt.Errorf("tenant canary RLS error after retry: %w", retryErr)
		}
		return false, false, false, fmt.Errorf("tenant canary after retry: %w", retryErr)
	}
	h.logger.Info("Readiness tenant canary query succeeded after retry")
	return hasActivities, hasRoutes, hasExternalIDs, nil
}

// pingWithRetry runs the DB ping with at most one retry after a brief backoff,
// staying within the shared readiness budget on parent.
func (h *Handler) pingWithRetry(parent context.Context) error {
	ctx, cancel := attemptContext(parent, h.timeout)
	firstErr := h.pinger.Ping(ctx)
	cancel()
	if firstErr == nil {
		return nil
	}
	if !canRetry(parent, h.retryBackoff) {
		return fmt.Errorf("database ping exhausted readiness budget: %w", firstErr)
	}

	// Log the first failure even if the retry recovers — transient cold-start
	// spikes should stay visible for diagnostics (matches the Python helper).
	h.logger.Warn("Database health check failed, retrying",
		"error", firstErr, "backoff", h.retryBackoff)

	select {
	case <-time.After(h.retryBackoff):
	case <-parent.Done():
		return fmt.Errorf("readiness backoff interrupted: %w", parent.Err())
	}

	ctx2, cancel2 := attemptContext(parent, h.timeout)
	defer cancel2()
	if retryErr := h.pinger.Ping(ctx2); retryErr != nil {
		return fmt.Errorf("database ping after retry: %w", retryErr)
	}
	h.logger.Info("Database ping succeeded after retry")
	return nil
}
