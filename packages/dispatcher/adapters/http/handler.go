// Package httpadapter provides an HTTP adapter for the dispatcher.
package httpadapter

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"time"

	"github.com/andy-esch/desirelines/packages/dispatcher/adapters/bqrow"
	webhookproto "github.com/andy-esch/desirelines/packages/dispatcher/adapters/proto"
	pubsubadapter "github.com/andy-esch/desirelines/packages/dispatcher/adapters/pubsub"
	"github.com/andy-esch/desirelines/packages/dispatcher/config"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/dispatcher/types/generated"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/apierrors"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	sharedotel "github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// tracerScope is the OTel instrumentation scope for handler-emitted spans.
// Matches the scope used by other dispatcher components so spans share the
// same instrumentation library identity in Cloud Trace.
const tracerScope = "desirelines.io"

// Error codes
const (
	ErrCodeConfigError           = "CONFIG_ERROR"
	ErrCodeInvalidHubMode        = "INVALID_HUB_MODE"
	ErrCodeInvalidVerifyToken    = "INVALID_VERIFY_TOKEN"
	ErrCodeInvalidContentType    = "INVALID_CONTENT_TYPE"
	ErrCodeReadFailed            = "READ_FAILED"
	ErrCodeInvalidJSON           = "INVALID_JSON"
	ErrCodeValidationFailed      = "VALIDATION_FAILED"
	ErrCodeInvalidSubscriptionID = "INVALID_SUBSCRIPTION_ID"
	ErrCodePublishFailed         = "PUBLISH_FAILED"
	ErrCodeStravaFetchFailed     = "STRAVA_FETCH_FAILED"
	ErrCodeInvalidChallenge      = "INVALID_CHALLENGE"
	ErrCodeDeauthFailed          = "DEAUTH_FAILED"
	ErrCodeAllowlistCheckFailed  = "ALLOWLIST_CHECK_FAILED"
	ErrCodeOwnershipCheckFailed  = "OWNERSHIP_CHECK_FAILED"
)

// Ownership/admission outcomes (label values for the owner_check counter).
const (
	ownerCheckAllowed = "allowed"
	ownerCheckStray   = "stray"
	ownerCheckOrphan  = "orphan"
	ownerCheckError   = "error"
)

// Event-time directions (label values for the event_age histogram). The
// histogram records a non-negative magnitude; this label distinguishes normal
// delivery age from an event timestamp that is ahead of the dispatcher clock.
const (
	eventTimePast   = "past"
	eventTimeFuture = "future"
)

// Callback-capability outcomes have a fixed vocabulary so the public boundary
// cannot create attacker-controlled metric labels.
const (
	callbackCapabilityAccepted = "accepted"
	callbackCapabilityRejected = "rejected"
	redactedWebhookPath        = "/webhook/[redacted]"
)

// Outcomes of the best-effort activity-row publish (label values for the
// row_publish counter). Every activity event that reaches the publish step
// records exactly one of these.
const (
	rowPublishPublished = "published"
	rowPublishSkipped   = "skipped"
	rowPublishError     = "error"
)

// Reasons an activity event produces no row (the `detail` label on a
// rowPublishSkipped count). Only aspect types that carry no publishable row
// appear here; anything unexpected is an error, not a skip.
const (
	// rowSkipNoActivity: the activity no longer exists in Strava, so there is
	// no row to write — either a CREATE whose fetch found nothing, or a
	// metadata-only UPDATE whose re-fetch 404'd. The DELETE event that follows
	// is what matters.
	rowSkipNoActivity = "no_activity"
	// rowSkipNoTokens: the athlete has no stored Strava tokens, so the activity
	// cannot be re-fetched. A deauthorization that has not been cleaned up yet,
	// or a revoked grant. Retrying cannot help and nothing is broken on our
	// side, so this is a skip rather than an error — paging on it would wake
	// someone for a user-state condition.
	//
	// Only reachable for metadata-only updates: any event that fetches on the
	// primary path hits the orphan branch there and returns before this runs.
	rowSkipNoTokens = "no_tokens"
	// rowSkipAuthRevoked: Strava permanently rejected the athlete's credentials.
	// Same operational answer as rowSkipNoTokens — the athlete must
	// re-authorize — but kept a distinct label so the runbook can tell "we
	// never had tokens" from "the tokens we had were revoked".
	rowSkipAuthRevoked = "auth_revoked"
	// rowSkipUnsupportedAspect: an aspect type outside create/update/delete.
	rowSkipUnsupportedAspect = "unsupported_aspect"
)

// Where a rowPublishError happened (the `detail` label on an error count).
// These are the values an alert on the error rate resolves to a cause, so keep
// them distinct enough to act on without reading logs first.
const (
	// rowErrorRefetch: Strava would not re-serve an activity that still
	// exists — an outage, a rate limit, a token problem. Deliberately an error
	// and not a skip: sustained, it means rows have stopped updating, which is
	// precisely what the error-rate alert exists to catch.
	rowErrorRefetch = "refetch"
	// rowErrorBuild: the activity payload could not be mapped onto a row.
	rowErrorBuild = "build"
	// rowErrorPublish: the row was built but Pub/Sub rejected it.
	rowErrorPublish = "publish"
	// rowErrorPanic: a bug in the mapping. Should never appear.
	rowErrorPanic = "panic"
)

// Outcomes of the deauth path (label values for the deauth_cleanup counter).
// Every detected athlete deauthorization records exactly one of the first six;
// deauthUnrecognizedAuthorized is recorded at detection instead, for an update
// that might be a deauthorization the detector does not recognize.
const (
	// deauthDeleted / deauthDeleteFailed: a confirmed deauth whose token deletion
	// succeeded / failed. deauthDeleteFailed is a privacy signal — see
	// recordDeauthCleanup.
	deauthDeleted      = "deleted"
	deauthDeleteFailed = "delete_failed"
	// deauthPublishFailed: the grant was confirmed revoked but the durable
	// handoff failed. Tokens are deliberately retained so a Strava redelivery
	// can verify and retry the publish.
	deauthPublishFailed = "publish_failed"
	// deauthRejectedForged: the athlete's grant still works, so the event is
	// spurious or forged; nothing was deleted or published. This is the counter
	// the forged-deauth defense drives.
	deauthRejectedForged = "rejected_forged"
	// deauthUnconfirmedNoTokens: no stored tokens to confirm the deauth against,
	// so it was dropped rather than acted on (protects an allowlisted-but-
	// unauthenticated athlete's footprint from a forged event).
	deauthUnconfirmedNoTokens = "unconfirmed_no_tokens"
	// deauthUnconfirmedError: Strava could not be reached to confirm; the event
	// was neither deleted nor rejected — returned 500 so Strava redelivers.
	deauthUnconfirmedError = "unconfirmed_error"
	// deauthUnrecognizedAuthorized: an athlete update carried an `authorized`
	// value that is neither recognizably true nor false. It is acknowledged
	// without confirmation or cleanup, so a sustained nonzero rate means Strava
	// may be sending a revocation in an encoding classifyAuthorizedUpdate misses.
	deauthUnrecognizedAuthorized = "unrecognized_authorized"
)

// Internal constants for recurring strings
const (
	hubModeSubscribe    = "subscribe"
	hubChallenge        = "hub.challenge"
	contentTypeJSON     = "application/json"
	webhookPublished    = "published"
	webhookAcknowledged = "acknowledged"
)

// maxChallengeLength is the maximum allowed length for hub.challenge.
// Strava sends short random strings; 256 bytes is generous.
const maxChallengeLength = 256

// handleEventDeadline bounds per-request work end-to-end so the worst-case
// product of Strava httpClientTimeout × retries and the PubSub publish
// timeout cannot compose past one budget. Strava's webhook spec wants 2s;
// 10s leaves headroom for one Strava call + one PubSub publish while
// staying well under Cloud Run's default 60s request timeout.
const handleEventDeadline = 10 * time.Second

// DefaultRowRefetchTimeout bounds the Strava re-fetch the activity-row publish
// makes for a metadata-only update. It is deliberately far tighter than
// handleEventDeadline: that budget exists for work the webhook depends on, and
// this call is best-effort for a table nothing reads. Left on the full budget, a
// slow Strava would spend seconds here after the webhook was already handled and
// push the response past the 2s Strava allows before redelivering.
//
// 1s against an observed ~288ms mean for an activity fetch — roughly 3× headroom
// for a normal call, while cutting off the pathological one. It also admits only
// a single attempt, since the client's retry backoff starts at 1s; retries belong
// on the primary path, not here.
const DefaultRowRefetchTimeout = 1 * time.Second

// deauthProcessingTimeout bounds confirmation plus durable handoff below
// Strava's two-second webhook response requirement. Local token deletion is
// best effort after that handoff and shares the same deadline.
const deauthProcessingTimeout = 1900 * time.Millisecond

// deauthVerificationTimeout leaves roughly half of Strava's two-second webhook
// response budget for the durable Pub/Sub handoff. A timeout is unconfirmed and
// therefore never authorizes deletion.
const deauthVerificationTimeout = 1 * time.Second

// Handler orchestrates the webhook processing.
type Handler struct {
	secretProvider       ports.SecretProvider
	publisher            ports.Publisher
	deauthPublisher      ports.DeauthPublisher
	rowPublisher         ports.RawPublisher
	stravaClient         ports.StravaClient
	tokenStore           ports.TokenStore
	connections          ports.ConnectionResolver
	allowlist            allowlist.Checker
	logger               *slog.Logger
	rateLimiter          *ratelimit.Limiter
	maxRequestBodySize   int64
	webhookCounter       metric.Int64Counter
	eventAgeHistogram    metric.Float64Histogram
	ownerCheckCounter    metric.Int64Counter
	deauthCleanupCounter metric.Int64Counter
	rowPublishCounter    metric.Int64Counter
	rowEncoding          bqrow.Encoding
	rowRefetchTimeout    time.Duration
	httpHistogram        metric.Float64Histogram
	callbackCounter      metric.Int64Counter
	callbackHash         [sha256.Size]byte
	callbackConfigured   bool
	tracer               trace.Tracer
	now                  func() time.Time
}

// HandlerConfig holds configuration for the HTTP handler.
type HandlerConfig struct {
	MaxRequestBodySize int64
	RateLimiter        *ratelimit.Limiter
	WebhookCounter     metric.Int64Counter
	// EventAgeHistogram records the non-negative difference between the
	// dispatcher's receive time and Strava's event_time in seconds. Its
	// direction label distinguishes past/equal events from future timestamps.
	// Optional; nil disables the metric.
	EventAgeHistogram metric.Float64Histogram
	OwnerCheckCounter metric.Int64Counter
	// DeauthCleanupCounter records the outcome of each athlete deauthorization,
	// from detection through confirmation, handoff and token deletion (see
	// recordDeauthCleanup). Optional; nil disables the metric.
	DeauthCleanupCounter metric.Int64Counter
	HTTPHistogram        metric.Float64Histogram
	// CallbackCapabilityCounter records accepted and rejected callback outcomes.
	// Optional; nil disables the metric.
	CallbackCapabilityCounter metric.Int64Counter
	// WebhookCallbackCapability is a 32-byte value encoded as 64 lowercase hex
	// characters. NewHandler retains only its SHA-256 digest.
	WebhookCallbackCapability string
	// RowPublisher enables the best-effort second publish of each activity as
	// a BigQuery CDC row. Nil — the default — disables it entirely; that is
	// what the feature flag being off looks like from in here.
	RowPublisher ports.RawPublisher
	// RowPublishCounter counts the outcome of every row publish attempt
	// (published / skipped / error). Optional; nil disables the metric.
	RowPublishCounter metric.Int64Counter
	// RowEncoding is the wire format for activity rows. Empty takes
	// bqrow.EncodingJSON, which is what the topic accepts until a schema is
	// attached to it.
	RowEncoding bqrow.Encoding
	// RowRefetchTimeout bounds the Strava re-fetch made for a metadata-only
	// update. Zero takes DefaultRowRefetchTimeout.
	RowRefetchTimeout time.Duration
	// Tracer is used for handler-level spans (e.g. allowlist check). If nil
	// at construction time the handler falls back to a no-op tracer; spans
	// inside the handler simply don't get emitted.
	Tracer trace.Tracer
	// Now supplies the receive timestamp. Nil takes time.Now. This is injected
	// only to make event-age boundary and direction behavior deterministic in
	// tests; production should leave it unset.
	Now func() time.Time
}

// NewHandler creates a new webhook handler with injected dependencies.
func NewHandler(publisher ports.Publisher, deauthPublisher ports.DeauthPublisher, secretProvider ports.SecretProvider, stravaClient ports.StravaClient, tokenStore ports.TokenStore, connections ports.ConnectionResolver, allowChecker allowlist.Checker, logger *slog.Logger, cfg *HandlerConfig) *Handler {
	if cfg == nil {
		cfg = &HandlerConfig{}
	}
	maxBodySize := config.DefaultMaxRequestBodySize
	if cfg.MaxRequestBodySize > 0 {
		maxBodySize = cfg.MaxRequestBodySize
	}
	rowEncoding := cfg.RowEncoding
	if !rowEncoding.Valid() {
		rowEncoding = bqrow.EncodingJSON
	}
	rowRefetchTimeout := DefaultRowRefetchTimeout
	if cfg.RowRefetchTimeout > 0 {
		rowRefetchTimeout = cfg.RowRefetchTimeout
	}
	tracer := cfg.Tracer
	if tracer == nil {
		// Fall back to the global tracer provider so the handler always has
		// a working tracer, including when callers construct it without a
		// HandlerConfig (e.g. some tests). This matches what otel.Setup()
		// registers globally; if OTel is disabled it's the no-op tracer.
		tracer = otel.Tracer(tracerScope)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	var callbackHash [sha256.Size]byte
	callbackConfigured := config.ValidateWebhookCallbackCapability(cfg.WebhookCallbackCapability) == nil
	if callbackConfigured {
		callbackHash = sha256.Sum256([]byte(cfg.WebhookCallbackCapability))
	}
	return &Handler{
		secretProvider:       secretProvider,
		publisher:            publisher,
		deauthPublisher:      deauthPublisher,
		rowPublisher:         cfg.RowPublisher,
		stravaClient:         stravaClient,
		tokenStore:           tokenStore,
		connections:          connections,
		allowlist:            allowChecker,
		logger:               logger,
		rateLimiter:          cfg.RateLimiter,
		maxRequestBodySize:   maxBodySize,
		webhookCounter:       cfg.WebhookCounter,
		eventAgeHistogram:    cfg.EventAgeHistogram,
		ownerCheckCounter:    cfg.OwnerCheckCounter,
		deauthCleanupCounter: cfg.DeauthCleanupCounter,
		rowPublishCounter:    cfg.RowPublishCounter,
		rowEncoding:          rowEncoding,
		rowRefetchTimeout:    rowRefetchTimeout,
		httpHistogram:        cfg.HTTPHistogram,
		callbackCounter:      cfg.CallbackCapabilityCounter,
		callbackHash:         callbackHash,
		callbackConfigured:   callbackConfigured,
		tracer:               tracer,
		now:                  now,
	}
}

// securityHeaders sets the baseline response headers for this endpoint.
//
// Deliberately narrower than the apigateway's SecurityHeaders
// (internal/server/middleware.go), which is not shared with it: that one guards
// a browser-facing API, this one guards a machine-to-machine webhook that Strava
// calls and no browser ever renders.
//
// Kept:
//   - X-Content-Type-Options, because the endpoint reflects one caller-supplied
//     value (hub.challenge) and nosniff is what stops a client from treating
//     that JSON as some other type.
//   - Referrer-Policy, which costs nothing and is correct for any origin.
//
// Omitted, so the difference is a recorded decision rather than an oversight:
// HSTS (Cloud Run terminates TLS and no browser holds a policy for this host),
// X-Frame-Options and CSP frame-ancestors (nothing here is framable), and
// Permissions-Policy (no document, so no feature policy to constrain).
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// RegisterRoutes configures the router with essential middleware and registers
// endpoints. Production callers that add HTTP instrumentation must use
// RegisterRoutesInstrumented so the callback capability is redacted before the
// instrumentation sees it.
func (h *Handler) RegisterRoutes() http.Handler {
	return h.RegisterRoutesInstrumented(nil)
}

// RegisterRoutesInstrumented builds the router and places instrument around it,
// inside the callback-capability boundary. This ordering is security-sensitive:
// an outer HTTP tracer would otherwise copy the bearer capability into its
// automatic url.path attribute before application middleware could redact it.
// A nil instrument behaves like RegisterRoutes.
func (h *Handler) RegisterRoutesInstrumented(instrument func(http.Handler) http.Handler) http.Handler {
	r := chi.NewRouter()

	r.Use(chiMiddleware.RequestID)
	r.Use(gcplog.BridgeRequestID)
	if h.rateLimiter != nil {
		// 429 rejections short-circuit here, before HTTPRequestLoggerWithMetrics —
		// by design, so a fast reject doesn't pollute the latency histogram. The
		// limiter self-reports rejections via its desirelines.io/ratelimit/rejected
		// counter instead.
		r.Use(h.rateLimiter.Middleware)
	}
	r.Use(gcplog.WithCloudTraceContext)
	r.Use(sharedotel.StampRequestID)
	r.Use(gcplog.HTTPRequestLoggerWithMetrics(h.logger, h.httpHistogram))
	r.Use(chiMiddleware.Recoverer)

	// Health check endpoint for Cloud Run / docker health checks
	r.Head("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
	})

	// Strava webhook endpoints. The outer callback boundary validates and
	// replaces a real capability segment with a fixed redacted segment before
	// this router, middleware, tracing, or handlers can observe it.
	h.registerWebhookRoute(r, "/webhook/{callback_capability}")

	var routed http.Handler = r
	if instrument != nil {
		routed = instrument(routed)
	}
	// Resolve the trusted Cloud Run client address before the capability boundary
	// so rejected probes retain useful, credential-free forensic context. This
	// middleware only rewrites RemoteAddr; it does not log, trace, or read a body.
	// Outermost, so the headers reach every response — chi's 404/405, a panic
	// recovered downstream, and the capability boundary's own rejections, which
	// never reach the router at all.
	return securityHeaders(gcplog.CloudRunRealIP(h.protectWebhookCallback(routed)))
}

func (h *Handler) registerWebhookRoute(r chi.Router, routePath string) {
	r.Get(routePath, h.handleVerification)
	r.Post(routePath, h.handleEvent)
}

// protectWebhookCallback is deliberately the outermost application boundary.
// It validates the raw escaped path, records only a bounded outcome, and either
// rejects immediately or gives downstream code a cloned request whose path no
// longer contains the bearer credential.
func (h *Handler) protectWebhookCallback(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escapedPath := r.URL.EscapedPath()
		if escapedPath == "/webhook" {
			// The plain route is retired. It is rejected here rather than left
			// unregistered so it cannot reach the router, middleware, or tracing.
			h.rejectCallbackCapability(w, r)
			return
		}

		candidate, isWebhookSubpath := strings.CutPrefix(escapedPath, "/webhook/")
		if !isWebhookSubpath {
			// Reject normalized route variants and capability-shaped values before
			// instrumentation. A credential copied under //webhook, /WEBHOOK, a
			// dot-segment path, an encoded prefix, an unrelated path, or a suffix
			// must not fall through into application logs or trace attributes.
			if isWebhookPathVariant(r.URL.Path) || containsCallbackCapabilityShape(
				r.URL.Path,
				r.URL.RawPath,
				r.RequestURI,
			) {
				h.rejectCallbackCapability(w, r)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		candidateHash := sha256.Sum256([]byte(candidate))
		validFormat := config.ValidateWebhookCallbackCapability(candidate) == nil
		matches := subtle.ConstantTimeCompare(candidateHash[:], h.callbackHash[:]) == 1
		if !validFormat || !h.callbackConfigured || !matches {
			h.rejectCallbackCapability(w, r)
			return
		}

		h.recordCallbackCapability(r.Context(), callbackCapabilityAccepted)
		next.ServeHTTP(w, redactWebhookPath(r))
	})
}

func (h *Handler) rejectCallbackCapability(w http.ResponseWriter, r *http.Request) {
	h.recordCallbackCapability(r.Context(), callbackCapabilityRejected)
	if h.logger != nil {
		h.logger.Warn("Webhook callback capability rejected",
			slog.Group("httpRequest",
				"requestMethod", boundedWebhookMethod(r.Method),
				"requestUrl", redactedWebhookPath,
				"remoteIp", boundedRemoteIP(r.RemoteAddr),
			),
			"result", callbackCapabilityRejected,
		)
	}
	http.NotFound(w, r)
}

func (h *Handler) recordCallbackCapability(ctx context.Context, result string) {
	if h.callbackCounter == nil {
		return
	}
	h.callbackCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

func redactWebhookPath(r *http.Request) *http.Request {
	redacted := r.Clone(r.Context())
	redacted.URL.Path = redactedWebhookPath
	redacted.URL.RawPath = ""
	// Deliberately omit the query from RequestURI even though URL.RawQuery is
	// preserved for Strava verification. RequestURI is not used for routing or
	// query parsing downstream, and hub.verify_token must not reach diagnostics.
	redacted.RequestURI = redactedWebhookPath
	return redacted
}

func isWebhookPathVariant(decodedPath string) bool {
	cleaned := strings.TrimPrefix(path.Clean(decodedPath), "/")
	firstSegment, _, _ := strings.Cut(cleaned, "/")
	return strings.EqualFold(firstSegment, "webhook")
}

func containsCallbackCapabilityShape(values ...string) bool {
	for _, value := range values {
		credentialUnits := 0
		for i := 0; i < len(value); i++ {
			if isASCIIHex(value[i]) {
				credentialUnits++
			} else if value[i] == '%' && i+2 < len(value) && isASCIIHex(value[i+1]) && isASCIIHex(value[i+2]) {
				// Treat one percent escape as one unit. This deliberately catches
				// nested encodings too: %2530 is scanned as %25, 3, 0, so a
				// recoverable encoded credential cannot reach telemetry.
				credentialUnits++
				i += 2
			} else {
				credentialUnits = 0
			}
			if credentialUnits >= 64 {
				return true
			}
		}
	}
	return false
}

func isASCIIHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func boundedWebhookMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost:
		return method
	default:
		return "OTHER"
	}
}

func boundedRemoteIP(remoteAddr string) string {
	if addrPort, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return addrPort.Addr().String()
	}
	if addr, err := netip.ParseAddr(remoteAddr); err == nil {
		return addr.String()
	}
	return "unknown"
}

// writeError builds a coded APIError and writes it with the handler's logger.
// An empty logMessage falls back to message inside apierrors.WriteError.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, status int, code, message, logMessage string) {
	apierrors.WriteCoded(w, r, h.logger, status, code, message, logMessage)
}

func (h *Handler) handleVerification(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("hub.mode")
	challenge := r.URL.Query().Get(hubChallenge)
	token := r.URL.Query().Get("hub.verify_token")

	if mode != hubModeSubscribe {
		h.writeError(w, r, http.StatusBadRequest, ErrCodeInvalidHubMode,
			"invalid hub.mode",
			fmt.Sprintf("Invalid hub.mode provided in verification request: %s", mode))
		return
	}

	if challenge == "" || len(challenge) > maxChallengeLength {
		h.writeError(w, r, http.StatusBadRequest, ErrCodeInvalidChallenge, "Invalid hub.challenge", "")
		return
	}

	// Get current verify token from secret provider
	verifyToken, _, err := h.secretProvider.GetSecrets()
	if err != nil {
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeConfigError,
			"Configuration error",
			fmt.Sprintf("Failed to get verify token: %v", err))
		return
	}

	// Defense-in-depth: subtle.ConstantTimeCompare returns 1 when both
	// slices are empty, so an empty configured verifyToken would let any
	// caller pass verification and echo hub.challenge. The secret loader
	// already rejects empty tokens; this guard makes the handler safe even
	// against a SecretProvider that returns ("", nil).
	if verifyToken == "" {
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeConfigError,
			"Configuration error", "Verify token is not configured")
		return
	}

	// Hash both sides to fixed-size 32-byte digests before the
	// constant-time compare. subtle.ConstantTimeCompare returns early
	// when input lengths differ — comparing the digests means the
	// compare always runs over the same byte count regardless of the
	// inbound token's length, eliminating any length-based timing
	// channel on the configured verifyToken.
	tokenHash := sha256.Sum256([]byte(token))
	verifyTokenHash := sha256.Sum256([]byte(verifyToken))
	if token == "" || subtle.ConstantTimeCompare(tokenHash[:], verifyTokenHash[:]) != 1 {
		h.writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidVerifyToken, "Invalid verify token", "")
		return
	}

	h.writeJSON(w, map[string]string{hubChallenge: challenge})
}

// handleEvent processes incoming Strava webhook POST events.
//
// Strava webhook spec (https://developers.strava.com/docs/webhooks/):
//   - object_type: "activity" or "athlete"
//   - aspect_type: "create", "update", or "delete"
//   - Activity updates contain: title, type, private
//   - Athlete deauth contains: updates={"authorized":"false"}
//   - Must respond 200 OK within 2 seconds; retried up to 3 total attempts on failure
//
// The orchestration is intentionally a flat sequence of "validate → enrich →
// route" stages, each in its own helper. Keeping handleEvent itself short
// keeps it under golangci-lint's gocyclo cap and makes the operational
// pipeline scannable at a glance.
func (h *Handler) handleEvent(w http.ResponseWriter, r *http.Request) {
	// Cap total per-request work under handleEventDeadline so downstream
	// timeouts (Strava client + retries, PubSub publish) compose under a
	// single budget instead of stacking independently.
	ctx, cancel := context.WithTimeout(r.Context(), handleEventDeadline)
	defer cancel()

	// Capture the receive timestamp before any work — this becomes the
	// anchor for SLO 3 (data freshness): the time from "Strava POSTed
	// the webhook" to "row visible in postgres." Stashing on the context
	// here lets the publisher stamp it as a Pub/Sub attribute later
	// without needing to thread the timestamp through every helper.
	receivedAt := h.now()
	ctx = pubsubadapter.WithWebhookReceivedAt(ctx, receivedAt)
	r = r.WithContext(ctx)

	body, ok := h.readAndValidateBody(w, r)
	if !ok {
		return
	}

	webhook, ok := h.parseAndValidateWebhook(w, r, body)
	if !ok {
		return
	}

	// Stamp identity before any authorization check so subscription-
	// mismatch (401) traces remain correlatable by athlete_id.
	stampWebhookIDsOnSpan(ctx, webhook)

	if !h.checkSubscriptionID(w, r, webhook) {
		return
	}

	correlationID := chiMiddleware.GetReqID(ctx)
	ctx = gcplog.WithCorrelationID(ctx, correlationID)

	h.recordWebhookMetric(ctx, webhook)
	h.recordEventAgeMetric(ctx, webhook, receivedAt)

	h.routeWebhookEvent(ctx, w, r.WithContext(ctx), webhook, body, correlationID)
}

// readAndValidateBody enforces the Content-Type contract and reads the body
// behind a MaxBytesReader. Returns (body, true) on success; on failure writes
// the appropriate 4xx error and returns (nil, false).
func (h *Handler) readAndValidateBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	ctx, spanDone := sharedotel.StartSpan(r.Context(), h.tracer, "dispatcher.webhook.validate_body")
	var spanErr error
	defer func() { spanDone(spanErr) }()

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != contentTypeJSON {
		spanErr = fmt.Errorf("unsupported content-type %q", r.Header.Get("Content-Type"))
		h.writeError(w, r, http.StatusUnsupportedMediaType, ErrCodeInvalidContentType,
			"Content-Type must be application/json", "")
		return nil, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxRequestBodySize)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		spanErr = err
		h.writeError(w, r, http.StatusBadRequest, ErrCodeReadFailed,
			"Failed to read request body",
			fmt.Sprintf("Read failed: %v", err))
		return nil, false
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int("desirelines.body_size_bytes", len(body)))
	return body, true
}

// parseAndValidateWebhook deserializes the JSON body into the proto type and
// runs proto-level validation. Returns (webhook, true) on success; on failure
// writes the appropriate 400 error and returns (nil, false).
func (h *Handler) parseAndValidateWebhook(w http.ResponseWriter, r *http.Request, body []byte) (*generated.WebhookEvent, bool) {
	ctx, spanDone := sharedotel.StartSpan(r.Context(), h.tracer, "dispatcher.webhook.parse")
	var spanErr error
	defer func() { spanDone(spanErr) }()

	webhook, err := webhookproto.ParseStravaWebhook(body)
	if err != nil {
		spanErr = err
		h.writeError(w, r, http.StatusBadRequest, ErrCodeInvalidJSON,
			"Invalid JSON payload",
			fmt.Sprintf("Proto parse failed: %v", err))
		return nil, false
	}
	if validateErr := webhookproto.Validate(webhook); validateErr != nil {
		spanErr = validateErr
		h.writeError(w, r, http.StatusBadRequest, ErrCodeValidationFailed,
			"Webhook validation failed",
			fmt.Sprintf("Validation error: %v", validateErr))
		return nil, false
	}
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("desirelines.aspect_type", webhook.AspectType.String()),
		attribute.String("desirelines.object_type", webhook.ObjectType.String()),
	)
	return webhook, true
}

// checkSubscriptionID looks up the configured Strava subscription ID and
// rejects any webhook that doesn't match. Returns true if the subscription
// matches; on mismatch or secret-fetch failure, writes the appropriate 4xx/5xx
// error and returns false.
func (h *Handler) checkSubscriptionID(w http.ResponseWriter, r *http.Request, webhook *generated.WebhookEvent) bool {
	ctx, spanDone := sharedotel.StartSpan(r.Context(), h.tracer, "dispatcher.webhook.check_subscription_id")
	var spanErr error
	defer func() { spanDone(spanErr) }()

	_, subscriptionID, err := h.secretProvider.GetSecrets()
	if err != nil {
		spanErr = err
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeConfigError,
			"Configuration error",
			fmt.Sprintf("Failed to get subscription ID: %v", err))
		return false
	}
	match := webhook.SubscriptionId == subscriptionID
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("desirelines.subscription_match", match))
	if !match {
		spanErr = fmt.Errorf("subscription_id mismatch")
		h.writeError(w, r, http.StatusUnauthorized, ErrCodeInvalidSubscriptionID, "Invalid subscription_id", "")
		return false
	}
	return true
}

// recordEventAgeMetric records the absolute offset between handler receive
// time and Strava's event_time. Keeping the value non-negative makes the
// duration-like histogram well behaved; direction preserves whether the
// measurement is ordinary delivery age or future clock skew. All labels have
// fixed, bounded vocabularies.
func (h *Handler) recordEventAgeMetric(ctx context.Context, webhook *generated.WebhookEvent, receivedAt time.Time) {
	if h.eventAgeHistogram == nil {
		return
	}

	// Subtract Unix seconds directly: time.Time.Sub returns a time.Duration and
	// can overflow its roughly 292-year range for a pathological event_time.
	receivedSeconds := float64(receivedAt.Unix()) + float64(receivedAt.Nanosecond())/float64(time.Second)
	offsetSeconds := receivedSeconds - float64(webhook.EventTime)
	direction := eventTimePast
	if offsetSeconds < 0 {
		direction = eventTimeFuture
		offsetSeconds = -offsetSeconds
	}

	h.eventAgeHistogram.Record(ctx, offsetSeconds,
		metric.WithAttributes(
			attribute.String("direction", direction),
			attribute.String("aspect_type", webhookproto.AspectTypeToString(webhook.AspectType)),
			attribute.String("object_type", webhookproto.ObjectTypeToString(webhook.ObjectType)),
		),
	)
}

// recordWebhookMetric increments the webhook-events counter labeled by
// aspect_type and object_type. No-op when no counter is configured.
func (h *Handler) recordWebhookMetric(ctx context.Context, webhook *generated.WebhookEvent) {
	if h.webhookCounter == nil {
		return
	}
	h.webhookCounter.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("aspect_type", webhookproto.AspectTypeToString(webhook.AspectType)),
			attribute.String("object_type", webhookproto.ObjectTypeToString(webhook.ObjectType)),
		),
	)
}

// recordOwnerCheck increments the ownership/admission counter labeled by
// the outcome (allowed / stray / orphan / error). No-op when no counter is
// configured. Used to drive a dashboard tile and the orphan-rate alert.
func (h *Handler) recordOwnerCheck(ctx context.Context, webhook *generated.WebhookEvent, result string) {
	if h.ownerCheckCounter == nil {
		return
	}
	h.ownerCheckCounter.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("result", result),
			attribute.String("aspect_type", webhookproto.AspectTypeToString(webhook.AspectType)),
		),
	)
}

// recordDeauthCleanup increments the deauth-cleanup counter labeled by outcome
// (deleted / delete_failed / publish_failed / rejected_forged /
// unconfirmed_no_tokens / unconfirmed_error / unrecognized_authorized). No-op
// when no counter is configured.
//
// delete_failed is a privacy signal, not just an error: a deauthorized athlete
// whose tokens survive is data we were asked to stop holding, so it needs a
// metric an alert can watch rather than a log line. rejected_forged is the
// counter the forged-deauth defense drives: a sustained nonzero rate means
// something is posting deauth events for athletes whose grants are still live.
// unrecognized_authorized makes the detector's blind spot visible: an update it
// could not classify, which might be a revocation it missed.
func (h *Handler) recordDeauthCleanup(ctx context.Context, outcome string) {
	if h.deauthCleanupCounter == nil {
		return
	}
	h.deauthCleanupCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// routeWebhookEvent dispatches by object_type. Athlete events go to the deauth
// path; activity events flow through enrich + publish; everything else is
// acknowledged without further work.
func (h *Handler) routeWebhookEvent(ctx context.Context, w http.ResponseWriter, r *http.Request, webhook *generated.WebhookEvent, body []byte, correlationID string) {
	switch webhook.ObjectType {
	case generated.ObjectType_OBJECT_TYPE_ATHLETE:
		h.handleAthleteEvent(ctx, w, r, webhook, body)
	case generated.ObjectType_OBJECT_TYPE_ACTIVITY:
		h.handleActivityEvent(ctx, w, r, webhook, correlationID)
	default:
		h.writeAcknowledged(w)
	}
}

// handleActivityEvent enriches CREATE events with the full Strava activity
// payload (best-effort if the activity was already deleted) and publishes the
// resulting EnrichedEvent. Other aspect types publish the bare webhook.
//
// Two-stage owner check:
//
//  1. Allowlist guard — drop strays before any Strava API call. Non-allowlisted
//     athletes can still hold a Strava OAuth grant against this app (the
//     apigateway rejects the callback but Strava retains the grant), and
//     their webhooks will keep arriving until they revoke at strava.com.
//  2. Token presence — if the athlete is allowlisted but has no Firestore
//     tokens, that's an orphan: real bug worth alerting on.
//
// Any deauth/re-auth race may briefly land in the orphan branch while tokens
// are being rewritten; we ack so Strava stops retrying and the next event
// processes normally once the new tokens are written.
// shouldFetchActivity reports whether this event needs the full Strava activity
// fetched and attached as EnrichedEvent.RawActivity.
//
// CREATE always needs it. A type-change UPDATE needs it too: Strava's webhook
// carries only the broad `type` ("Ride"), not the granular `sport_type`
// ("MountainBikeRide") that downstream persists in the `sport` column — so we
// re-fetch to recover it. Title/private-only updates (and deletes) do not.
func shouldFetchActivity(webhook *generated.WebhookEvent) bool {
	switch webhook.AspectType {
	case generated.AspectType_ASPECT_TYPE_CREATE:
		return true
	case generated.AspectType_ASPECT_TYPE_UPDATE:
		u := webhook.GetUpdates()
		return u != nil && u.Type != nil
	default:
		return false
	}
}

func (h *Handler) handleActivityEvent(ctx context.Context, w http.ResponseWriter, r *http.Request, webhook *generated.WebhookEvent, correlationID string) {
	enriched := &generated.EnrichedEvent{Event: webhook}

	// Track the owner-check outcome locally; defer the metric so each
	// request records exactly one result regardless of which branch returns.
	// Invariant: allowed + stray + orphan + error == total activity events.
	result := ownerCheckAllowed
	defer func() { h.recordOwnerCheck(ctx, webhook, result) }()

	owner, resolveErr := ports.ResolveOwner(ctx, h.connections, webhook.OwnerId)
	if resolveErr != nil {
		result = ownerCheckError
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeOwnershipCheckFailed, "Ownership check failed", fmt.Sprintf("Activity owner resolution failed: %v", resolveErr))
		return
	}
	// Span makes the allowlist read self-documenting in traces. Without it,
	// the underlying firestore.DocumentRef.Get span is visible but its
	// purpose ("guard non-allowlisted owners") is not.
	allowCtx, allowSpanDone := sharedotel.StartSpan(ctx, h.tracer, "dispatcher.allowlist_check",
		attribute.Int64("owner_id", webhook.OwnerId),
	)
	allowed, allowErr := h.allowlist.IsAllowed(allowCtx, owner.UID)
	allowSpanDone(allowErr)
	switch {
	case allowErr != nil:
		// Fail-closed on transient allowlist errors: 500 so Strava retries.
		// Strava's 3-attempt cap bounds the damage; better than silently
		// dropping a legitimate user's event because Firestore had a hiccup.
		result = ownerCheckError
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeAllowlistCheckFailed,
			"Allowlist check failed",
			fmt.Sprintf("Allowlist read failed for owner %d: %v", webhook.OwnerId, allowErr))
		return
	case !allowed:
		// Stray webhook — non-allowlisted athlete still has an active Strava
		// OAuth grant. Expected; ack quietly without calling Strava.
		result = ownerCheckStray
		h.logger.Info("Stray webhook for non-allowlisted owner, acknowledging",
			"correlation_id", correlationID,
			"owner_id", webhook.OwnerId,
			"object_id", webhook.ObjectId,
			"aspect_type", webhook.AspectType.String(),
		)
		h.writeAcknowledged(w)
		return
	}

	if shouldFetchActivity(webhook) {
		rawActivity, fetchErr := h.stravaClient.FetchActivity(ctx, owner, webhook.ObjectId)
		switch {
		case fetchErr == nil:
			enriched.RawActivity = rawActivity
		case errors.Is(fetchErr, ports.ErrActivityNotFound):
			// Activity was deleted before we could fetch it — publish without
			// activity data. Downstream then degrades gracefully: a CREATE
			// records the deletion, a type-change UPDATE falls back to a bare
			// metadata update (no sport clobber).
			h.logger.Warn("Activity not found in Strava, publishing without activity data",
				"correlation_id", correlationID,
				"object_id", webhook.ObjectId)
		case errors.Is(fetchErr, ports.ErrTokenNotFound):
			// Orphan: athlete is allowlisted but has no Firestore tokens.
			// This is a real bug (Firestore wipe, deauth/re-auth race, etc.).
			// Ack so Strava stops retrying, but log ERROR so the alert fires.
			result = ownerCheckOrphan
			h.logger.Error("Orphan tokens — allowlisted athlete has no tokens, dropping event",
				"correlation_id", correlationID,
				"owner_id", webhook.OwnerId,
				"object_id", webhook.ObjectId,
			)
			h.writeAcknowledged(w)
			return
		case errors.Is(fetchErr, activityconnection.ErrNotFound), errors.Is(fetchErr, activityconnection.ErrConflict):
			// The pair changed after admission, during credential validation or
			// refresh. Keep both the retry response and ownership-error signal.
			result = ownerCheckError
			h.writeError(w, r, http.StatusInternalServerError, ErrCodeOwnershipCheckFailed,
				"Ownership check failed", fmt.Sprintf("Credential ownership check failed: %v", fetchErr))
			return
		default:
			// Other Strava errors — return 500 so Strava retries (up to 3
			// total attempts per spec).
			h.writeError(w, r, http.StatusInternalServerError, ErrCodeStravaFetchFailed,
				"Failed to fetch activity from Strava",
				fmt.Sprintf("Strava fetch failed: %v", fetchErr))
			return
		}
	}

	if publishErr := h.publisher.Publish(ctx, enriched, owner, correlationID); publishErr != nil {
		h.writeError(w, r, http.StatusInternalServerError, ErrCodePublishFailed,
			"Failed to publish event",
			fmt.Sprintf("Publish failed: %v", publishErr))
		return
	}

	// Strictly after the primary publish has succeeded, and strictly unable to
	// change what happens next: see publishActivityRow.
	h.publishActivityRow(ctx, owner, enriched, correlationID)

	h.writeSuccess(w)
}

// publishActivityRow publishes the activity as a BigQuery CDC row on the side.
// It is best-effort by construction and reports nothing back: no return value,
// no error, no effect on the response already headed for Strava. Whatever
// happens in here — a malformed payload, a dead topic, a panic — is logged,
// counted, and dropped, because the webhook has already been handled
// successfully by the time it runs. Callers must keep it that way.
//
// A nil rowPublisher means the feature is switched off, which is the default.
//
// Dropping a row is not symmetric. A dropped create or update is made good by
// the activity's next event, if one comes, because that event upserts the whole
// row. A dropped DELETE has no later event to correct it: the deleted activity
// stays in activities_live permanently, since nothing reconciles that table
// today.
//
// It publishes synchronously, so it does spend webhook-response time: one more
// publish on a path that already makes one, bounded by whatever is left of
// handleEventDeadline. That fits inside Strava's 2s expectation with room to
// spare, and buys ordering that a detached goroutine would not — the row
// cannot overtake the primary event it followed.
func (h *Handler) publishActivityRow(ctx context.Context, owner ports.CredentialOwner, enriched *generated.EnrichedEvent, correlationID string) {
	if h.rowPublisher == nil {
		return
	}
	webhook := enriched.Event

	// The row mapping walks arbitrary JSON from Strava. A panic there would
	// otherwise unwind through a handler that has already done its job — the
	// primary publish is committed and the 200 is about to be written — and
	// turn a successful webhook into a failed one.
	defer func() {
		if recovered := recover(); recovered != nil {
			h.recordRowPublish(ctx, webhook, rowPublishError, rowErrorPanic)
			h.logger.Error("Panic in activity-row publish, ignoring",
				"correlation_id", correlationID,
				"object_id", webhook.ObjectId,
				"panic", recovered)
		}
	}()

	body, changeType, skipReason, errDetail := h.buildActivityRow(ctx, owner, enriched, correlationID)
	if skipReason != "" {
		h.recordRowPublish(ctx, webhook, rowPublishSkipped, skipReason)
		h.logger.Info("Skipping activity-row publish",
			"correlation_id", correlationID,
			"object_id", webhook.ObjectId,
			"aspect_type", webhookproto.AspectTypeToString(webhook.AspectType),
			"reason", skipReason)
		return
	}
	if errDetail != "" {
		// buildActivityRow already logged the failure.
		h.recordRowPublish(ctx, webhook, rowPublishError, errDetail)
		return
	}

	if err := h.rowPublisher.PublishRaw(ctx, body, correlationID); err != nil {
		h.recordRowPublish(ctx, webhook, rowPublishError, rowErrorPublish)
		h.logger.Error("Activity-row publish failed, ignoring",
			"correlation_id", correlationID,
			"object_id", webhook.ObjectId,
			"change_type", changeType,
			"error", err)
		return
	}

	h.recordRowPublish(ctx, webhook, rowPublishPublished, changeType)
	h.logger.Info("Published activity row",
		"correlation_id", correlationID,
		"object_id", webhook.ObjectId,
		"change_type", changeType)
}

// buildActivityRow maps a webhook event onto a CDC message body, re-fetching
// the activity when the event did not carry one. Exactly one of three outcomes
// is returned: a body with its change type, a skip reason for an event that
// legitimately produces no row, or an error detail naming what failed. Failures
// are logged here and counted by the caller.
func (h *Handler) buildActivityRow(ctx context.Context, owner ports.CredentialOwner, enriched *generated.EnrichedEvent, correlationID string) (body []byte, changeType, skipReason, errDetail string) {
	webhook := enriched.Event
	// Read once for the whole build: the sequence number's tiebreak orders
	// events Strava stamped in the same second, and now() is the closest thing
	// to their arrival order. The change type goes in too — it ranks a delete
	// above an upsert at the same event_time — so the number is built per branch
	// rather than up front.
	// h.now(), not time.Now(): builtAt is the section-2 nanosecond tiebreak in
	// bqrow.SequenceNumber below, so it participates in CDC ordering and must
	// share the handler's single injected clock for deterministic tests.
	builtAt := h.now()

	var err error
	switch webhook.AspectType {
	case generated.AspectType_ASPECT_TYPE_DELETE:
		changeType = bqrow.ChangeTypeDelete
		body, err = bqrow.BuildDelete(h.rowEncoding, webhook.ObjectId,
			bqrow.SequenceNumber(webhook.EventTime, changeType, builtAt))
	case generated.AspectType_ASPECT_TYPE_CREATE, generated.AspectType_ASPECT_TYPE_UPDATE:
		rawActivity := enriched.RawActivity
		if rawActivity == nil && webhook.AspectType == generated.AspectType_ASPECT_TYPE_UPDATE {
			// A metadata-only edit — a rename, a visibility change, a photo
			// added — arrives with no activity payload, because the primary
			// pipeline can apply it from the webhook alone. A CDC upsert
			// replaces the whole row, so the row publish needs the complete
			// activity or it cannot publish at all.
			//
			// Fetched here rather than by widening shouldFetchActivity: that
			// would attach the payload to the primary envelope too, turning
			// every rename into a full PostgreSQL row upsert plus a region
			// retag. Keeping the extra call inside the best-effort block means
			// this feature cannot change what the source of truth receives.
			var fetchErr error
			rawActivity, fetchErr = h.fetchActivityForRow(ctx, owner, webhook, correlationID)
			if fetchErr != nil {
				if skip := rowSkipReasonFor(fetchErr); skip != "" {
					return nil, "", skip, ""
				}
				// Not a settled athlete-side fact, so something is actually
				// wrong — see rowErrorRefetch.
				return nil, "", "", rowErrorRefetch
			}
		}
		if rawActivity == nil {
			// A CREATE whose fetch already found the activity gone.
			return nil, "", rowSkipNoActivity, ""
		}
		changeType = bqrow.ChangeTypeUpsert
		body, err = bqrow.BuildUpsert(h.rowEncoding, rawActivity,
			bqrow.SequenceNumber(webhook.EventTime, changeType, builtAt))
	default:
		return nil, "", rowSkipUnsupportedAspect, ""
	}

	if err != nil {
		h.logger.Error("Failed to build activity row, ignoring",
			"object_id", webhook.ObjectId,
			"aspect_type", webhookproto.AspectTypeToString(webhook.AspectType),
			"error", err)
		return nil, "", "", rowErrorBuild
	}
	return body, changeType, "", ""
}

// rowSkipReasonFor maps a re-fetch failure to a skip reason, or "" when the
// failure deserves to be counted as an error.
//
// The dividing line is whether retrying could ever help. An activity that no
// longer exists, an athlete with no stored tokens, and an athlete whose
// authorization Strava has revoked are all settled facts about the world: the
// row publish can do nothing about them and neither can an on-caller. A Strava
// outage, a rate limit or a timeout is a different thing entirely, and sustained
// it means rows have quietly stopped updating — which is what the error-rate
// alert exists to catch. Filing a permanent condition as an error would page
// someone for a user's account state.
func rowSkipReasonFor(err error) string {
	switch {
	case errors.Is(err, ports.ErrActivityNotFound):
		return rowSkipNoActivity
	case errors.Is(err, ports.ErrTokenNotFound):
		return rowSkipNoTokens
	case errors.Is(err, ports.ErrStravaAuthFailed):
		return rowSkipAuthRevoked
	default:
		return ""
	}
}

// fetchActivityForRow re-fetches an activity that its webhook did not carry, so
// a metadata-only edit can still produce a complete CDC row.
//
// The error is returned rather than flattened to nil because the caller has to
// tell two very different situations apart: an activity that no longer exists
// (nothing to publish, expected) from Strava refusing to serve one that does
// (the feature is failing). Logged at Warn either way — this runs after the
// webhook is already handled, and a missed row self-corrects on the next event
// carrying a payload.
func (h *Handler) fetchActivityForRow(ctx context.Context, owner ports.CredentialOwner, webhook *generated.WebhookEvent, correlationID string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, h.rowRefetchTimeout)
	defer cancel()

	rawActivity, err := h.stravaClient.FetchActivity(ctx, owner, webhook.ObjectId)
	if err != nil {
		h.logger.Warn("Activity re-fetch for row publish failed, skipping row",
			"correlation_id", correlationID,
			"object_id", webhook.ObjectId,
			"error", err)
		// %w, not %v: the caller classifies on ports.ErrActivityNotFound and a
		// flattened error would send every Strava outage down the "activity is
		// gone" branch.
		return nil, fmt.Errorf("re-fetch activity %d for row publish: %w", webhook.ObjectId, err)
	}
	return rawActivity, nil
}

// recordRowPublish increments the activity-row publish counter, labeled by
// outcome (published / skipped / error) and by a detail that reads differently
// per outcome: the change type for a publish, the reason otherwise. No-op when
// no counter is configured.
func (h *Handler) recordRowPublish(ctx context.Context, webhook *generated.WebhookEvent, result, detail string) {
	if h.rowPublishCounter == nil {
		return
	}
	h.rowPublishCounter.Add(ctx, 1,
		metric.WithAttributes(
			attribute.String("result", result),
			attribute.String("detail", detail),
			attribute.String("aspect_type", webhookproto.AspectTypeToString(webhook.AspectType)),
		),
	)
}

// authorizedUpdate classifies the `authorized` entry of an athlete update.
type authorizedUpdate int

const (
	// authorizedAbsent: no `authorized` key, so the update is about something else.
	authorizedAbsent authorizedUpdate = iota
	// authorizedGranted: a recognizably true value.
	authorizedGranted
	// authorizedRevoked: a recognizably false value, i.e. a deauthorization.
	authorizedRevoked
	// authorizedUnrecognized: an `authorized` key whose value is neither.
	authorizedUnrecognized
)

// classifyAuthorizedUpdate reads Strava's deauthorization signal from an
// athlete-update `updates` map, matching the key and value case-insensitively
// and ignoring surrounding whitespace. If several keys spell `authorized`, a
// revocation wins and an unrecognized value beats a granted one, so the result
// does not depend on map iteration order.
//
// The tolerance is deliberate and the asymmetry is the reason. Deauth cleanup is
// gated on verifyDeauthorization, which confirms with Strava that the grant is
// actually revoked before anything is deleted, so a false positive here costs
// one refused confirmation and nothing else. A false negative means retaining
// credentials a user revoked, which is a privacy failure and breaches the
// 48-hour deletion requirement in the Strava API Agreement (S5.4). Match
// loosely; let the grant check be the authority.
//
// Strava documents only `{"authorized": "false"}`, but the bare boolean
// `{"authorized": false}` is already known to ship, so the documented form is
// demonstrably not the only one. Numeric 0 is accepted for the same reason: it is
// unambiguous for a key named `authorized`, and costs nothing if it never arrives.
// Any other value is unrecognized, which the caller counts so a new encoding
// shows up as a metric instead of being acknowledged in silence.
func classifyAuthorizedUpdate(updates map[string]any) authorizedUpdate {
	result := authorizedAbsent
	for key, raw := range updates {
		if !strings.EqualFold(strings.TrimSpace(key), "authorized") {
			continue
		}
		val, valid := webhookproto.CoerceToString(raw)
		if !valid {
			result = authorizedUnrecognized
			continue
		}
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "false", "0":
			return authorizedRevoked
		case "true", "1":
			if result == authorizedAbsent {
				result = authorizedGranted
			}
		default:
			result = authorizedUnrecognized
		}
	}
	return result
}

// handleAthleteEvent processes athlete-type webhook events.
//
// Per Strava webhook docs (https://developers.strava.com/docs/webhooks/),
// deauthorization is signaled via object_type=athlete with
// updates={"authorized":"false"} (or the bare boolean {"authorized":false},
// which we coerce below). We also handle aspect_type=delete defensively in case
// Strava sends that form.
//
// Strava signs nothing, so a deauthorization webhook is an unauthenticated
// assertion. Before the destructive delete + publish, the grant is confirmed
// actually revoked (verifyDeauthorization): a forged event for a live athlete
// deletes nothing (dispatcher security assessment — an unauthenticated forged
// deauth otherwise purges an arbitrary athlete's data). Confirmation, not the
// allowlist, is what authorizes cleanup here.
//
// Deliberately NO allowlist gate (unlike handleActivityEvent). Cleanup must run
// regardless of *current* allowlist membership: an athlete who was allowlisted,
// is later removed, and then deauthorizes still has Firestore tokens + downstream
// data to purge, and — because they still have tokens — their revoked grant
// confirms. Gating on IsAllowed here would strand that data. This is an
// intentional design decision (see TestHandler_OwnerCheck_DeauthBypassesAllowlist),
// not a missing guard; please don't "mirror the activity-path gate" here.
func (h *Handler) handleAthleteEvent(ctx context.Context, w http.ResponseWriter, r *http.Request, webhook *generated.WebhookEvent, body []byte) {
	correlationID := gcplog.CorrelationIDFromContext(ctx)

	var isDeauth bool
	switch webhook.AspectType {
	case generated.AspectType_ASPECT_TYPE_DELETE:
		isDeauth = true
	case generated.AspectType_ASPECT_TYPE_UPDATE:
		// The proto parser only handles activity updates, so inspect the raw JSON
		// for the deauthorization signal. Decoding `updates` into map[string]any
		// keeps a bare boolean ({"authorized":false}) that a string unmarshal would
		// reject, which would leak the athlete's tokens.
		var payload struct {
			Updates map[string]any `json:"updates"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			h.logger.Warn("Failed to unmarshal athlete update payload",
				"correlation_id", correlationID,
				"error", err,
				"owner_id", webhook.OwnerId,
			)
			break
		}
		switch classifyAuthorizedUpdate(payload.Updates) {
		case authorizedRevoked:
			isDeauth = true
		case authorizedUnrecognized:
			h.recordDeauthCleanup(ctx, deauthUnrecognizedAuthorized)
			h.logger.Warn("Athlete update has an unrecognized authorized value; not treated as a deauthorization",
				"correlation_id", correlationID,
				"owner_id", webhook.OwnerId,
				"updates", payload.Updates,
			)
		case authorizedAbsent, authorizedGranted:
			// Not a deauthorization; acknowledged below.
		}
	default:
		// Non-deauth athlete events (e.g., create) are acknowledged.
	}

	if !isDeauth {
		h.writeAcknowledged(w)
		return
	}

	ctx, cancel := context.WithTimeout(ctx, deauthProcessingTimeout)
	defer cancel()

	h.logger.Info("Athlete deauthorization received",
		"owner_id", webhook.OwnerId,
		"correlation_id", correlationID,
		"aspect_type", webhook.AspectType.String(),
	)

	// Confirm the deauthorization is genuine before any destructive action. No
	// IsAllowed check on purpose — confirmation, not allowlist membership,
	// authorizes cleanup (see the function doc comment). Returns false when the
	// event was handled (rejected/unconfirmed) and the caller must stop.
	owner, resolveErr := ports.ResolveOwner(ctx, h.connections, webhook.OwnerId)
	if resolveErr != nil {
		h.recordDeauthCleanup(ctx, deauthUnconfirmedError)
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeOwnershipCheckFailed, "Ownership check failed", fmt.Sprintf("Deauth owner resolution failed: %v", resolveErr))
		return
	}
	if !h.verifyDeauthorization(ctx, owner, w, r, webhook, correlationID) {
		return
	}

	// Publish to the dedicated deauth topic. CONTRACT: the deauth signal is the *topic
	// identity*, not the body — the published payload carries the athlete event (owner_id,
	// aspect/object type) but no explicit `authorized:false` flag. Consumers act on receipt
	// from this topic; they must not depend on inspecting the body for deauth intent (it's
	// detected here from the raw webhook and deliberately not propagated).
	enriched := &generated.EnrichedEvent{Event: webhook}
	if publishErr := h.deauthPublisher.PublishDeauth(ctx, enriched, owner, correlationID); publishErr != nil {
		h.recordDeauthCleanup(ctx, deauthPublishFailed)
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeDeauthFailed,
			"Failed to publish deauth event",
			fmt.Sprintf("Publish failed: %v", publishErr))
		return
	}

	// The durable handoff must happen before local token deletion. If publish
	// fails, retaining the token lets Strava's retry re-confirm and retry the
	// handoff. After publish succeeds, downstream cleanup owns eventual deletion,
	// so this local delete is best effort and only shortens exposure.
	if deleteErr := h.tokenStore.DeleteTokens(ctx, owner); deleteErr != nil {
		h.recordDeauthCleanup(ctx, deauthDeleteFailed)
		h.logger.Warn("Failed to delete tokens during deauth (will be cleaned up by deletion job)",
			"correlation_id", correlationID,
			"owner_id", webhook.OwnerId,
			"error", deleteErr,
		)
	} else {
		h.recordDeauthCleanup(ctx, deauthDeleted)
	}

	// Drop any cached allowlist decision for this owner. The deletion service
	// removes the allowlist doc out of process (a few seconds later), which this
	// in-process cache can't observe; without this a straggler webhook in the
	// window would read a stale allowed=true, find tokens gone, and trip the HIGH
	// orphan alert. No-ops when the checker isn't a caching one.
	if inv, ok := h.allowlist.(allowlist.Invalidator); ok {
		inv.Invalidate(owner.UID)
	}

	h.writeAcknowledged(w)
}

// verifyDeauthorization confirms an athlete deauthorization is genuine before
// the caller performs the irreversible delete + publish. It returns true only
// when the grant is confirmed revoked; otherwise it has already written the
// response and the caller must return.
//
// Three non-proceed outcomes, each fail-closed toward NOT deleting:
//
//   - grant still active → the event is spurious or forged. Acknowledge (200) so
//     the sender stops retrying, and touch nothing.
//   - no stored tokens → nothing to confirm against and nothing in the token
//     store to purge. Acknowledge and drop, so a forged event cannot delete an
//     allowlisted-but-unauthenticated athlete's remaining footprint.
//   - transient error → Strava could not be reached to confirm. Return 500 so
//     Strava redelivers (bounded by its 3-attempt cap); a genuine deauth confirms
//     on a later attempt, while a forgery cannot force deletion by inducing an
//     error.
func (h *Handler) verifyDeauthorization(ctx context.Context, owner ports.CredentialOwner, w http.ResponseWriter, r *http.Request, webhook *generated.WebhookEvent, correlationID string) bool {
	ctx, spanDone := sharedotel.StartSpan(ctx, h.tracer, "dispatcher.webhook.verify_deauth")
	var spanErr error
	defer func() { spanDone(spanErr) }()

	verifyCtx, cancel := context.WithTimeout(ctx, deauthVerificationTimeout)
	defer cancel()
	status, err := h.stravaClient.VerifyGrant(verifyCtx, owner)
	switch {
	case errors.Is(err, ports.ErrTokenNotFound):
		h.recordDeauthCleanup(ctx, deauthUnconfirmedNoTokens)
		h.logger.Warn("Deauth for athlete with no stored tokens — cannot confirm, dropping",
			"correlation_id", correlationID,
			"owner_id", webhook.OwnerId,
		)
		h.writeAcknowledged(w)
		return false
	case err != nil:
		spanErr = err
		h.recordDeauthCleanup(ctx, deauthUnconfirmedError)
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeDeauthFailed,
			"Failed to confirm deauthorization",
			fmt.Sprintf("Deauth confirmation failed for owner %d: %v", webhook.OwnerId, err))
		return false
	case status == ports.GrantActive:
		h.recordDeauthCleanup(ctx, deauthRejectedForged)
		h.logger.Warn("Deauth rejected — athlete grant still active (spurious or forged event)",
			"correlation_id", correlationID,
			"owner_id", webhook.OwnerId,
		)
		h.writeAcknowledged(w)
		return false
	case status != ports.GrantRevoked:
		spanErr = fmt.Errorf("grant verification returned %s without an error", status)
		h.recordDeauthCleanup(ctx, deauthUnconfirmedError)
		h.writeError(w, r, http.StatusInternalServerError, ErrCodeDeauthFailed,
			"Failed to confirm deauthorization",
			fmt.Sprintf("Deauth confirmation returned %s for owner %d", status, webhook.OwnerId))
		return false
	}
	return true
}

// webhookResponse is the JSON response for successful webhook processing.
type webhookResponse struct {
	Success bool   `json:"success"`
	Action  string `json:"action"`
}

// writeSuccess returns 200 OK when a message is published to Pub/Sub.
//
// This used to return 201 Created, to distinguish "published to Pub/Sub" from
// "acknowledged but ignored", on the assumption that Strava accepts any 2xx.
// It does not: Strava's spec says 200, and anything else is treated as a failed
// delivery. Prod request logs settled it — every 201 was redelivered three
// times at 120s intervals despite sub-second latency, while a 200 was accepted
// on the spot and never redelivered. Three deliveries meant triple the Strava
// API calls and triple the downstream writes for every event.
//
// The published-vs-acknowledged distinction lives in the response body's
// `action` field, which is where a caller that cares can still read it.
func (h *Handler) writeSuccess(w http.ResponseWriter) {
	h.writeJSON(w, webhookResponse{Success: true, Action: webhookPublished})
}

// writeAcknowledged returns 200 OK per Strava's webhook spec requirement.
// Used for events that are received but need no further processing
// (e.g., non-deauth athlete events) and for successfully handled deauth events.
func (h *Handler) writeAcknowledged(w http.ResponseWriter) {
	h.writeJSON(w, webhookResponse{Success: true, Action: webhookAcknowledged})
}

// writeJSON writes body as a JSON 200 response. Every success response goes
// through it: the subscription challenge, and the published and acknowledged
// webhook replies.
func (h *Handler) writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		h.logger.Error("Failed to encode response", "error", err)
	}
}

// activitySourceStrava names the platform webhook activities come from, as
// span attribute `desirelines.source`.
const activitySourceStrava = "strava"

// stampWebhookIDsOnSpan attaches the parsed identifiers to the active OTel
// server span. Pulled out of handleEvent so the latter stays under the
// cyclomatic-complexity limit.
//
// `OwnerId` is the Strava athlete ID across all object types and is always
// stamped. `ObjectId` ONLY represents an activity when the event is
// `OBJECT_TYPE_ACTIVITY`; for athlete (deauth) events `ObjectId` is the
// athlete ID, so stamping it as the activity's ID would silently misclassify
// the trace. Hence it is gated on ObjectType.
//
// `ObjectId` is the activity's Strava ID, so it is stamped as
// `desirelines.external_id` with `desirelines.source`, the names the postgres
// writer uses for the same ID. `desirelines.activity_id` is reserved for the
// desirelines activity ID (apigateway's `/activities/{id}`), which can differ
// from the Strava ID. `enduser.id` is reserved for authenticated end-users;
// the dispatcher only handles Strava webhooks and does not authenticate
// end-users, so the athlete ID is namespaced under `desirelines.*` instead.
//
// No-op when no valid span is on the context.
func stampWebhookIDsOnSpan(ctx context.Context, webhook *generated.WebhookEvent) {
	span := trace.SpanFromContext(ctx)
	if !span.SpanContext().IsValid() {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.Int64("desirelines.athlete_id", webhook.OwnerId),
	}
	if webhook.ObjectType == generated.ObjectType_OBJECT_TYPE_ACTIVITY {
		attrs = append(attrs,
			attribute.Int64("desirelines.external_id", webhook.ObjectId),
			attribute.String("desirelines.source", activitySourceStrava),
		)
	}
	span.SetAttributes(attrs...)
}
