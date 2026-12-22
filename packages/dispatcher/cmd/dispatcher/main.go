// Package main provides the HTTP server entrypoint for the Strava webhook dispatcher.
// Designed for Cloud Run deployment with graceful shutdown support.
//
// This file serves as the composition root - it wires together all dependencies
// following hexagonal architecture principles. Dependencies flow inward:
//
//	main.go → handler → port interfaces → adapters (pubsub, strava, env, firestore)
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/andy-esch/desirelines/packages/dispatcher/adapters/bqrow"
	cacheadapter "github.com/andy-esch/desirelines/packages/dispatcher/adapters/cache"
	envadapter "github.com/andy-esch/desirelines/packages/dispatcher/adapters/env"
	firestoreadapter "github.com/andy-esch/desirelines/packages/dispatcher/adapters/firestore"
	httpadapter "github.com/andy-esch/desirelines/packages/dispatcher/adapters/http"
	"github.com/andy-esch/desirelines/packages/dispatcher/adapters/pubsub"
	"github.com/andy-esch/desirelines/packages/dispatcher/adapters/strava"
	"github.com/andy-esch/desirelines/packages/dispatcher/config"
	"github.com/andy-esch/desirelines/packages/dispatcher/ports"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
	"github.com/andy-esch/desirelines/packages/shared/secrets"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const (
	// otelSetupTimeout bounds OTel initialization. Setup() passes its context to
	// GCP resource detection (a metadata-server call) and to trace-exporter
	// construction, so an unreachable metadata service or a stuck exporter would
	// otherwise hang process startup indefinitely — before the HTTP server is
	// listening, so Cloud Run sees a container that never becomes ready. On
	// timeout Setup returns an error and the existing otelErr branch falls back
	// to NoopProviders, which is the right trade: serve traffic unobserved
	// rather than not at all.
	otelSetupTimeout = 10 * time.Second

	// startupTimeout is the maximum time allowed for initializing dependencies
	// (e.g., PubSub gRPC connection). Prevents indefinite hang if GCP metadata
	// service is unreachable.
	startupTimeout = 10 * time.Second

	// shutdownTimeout is the maximum time allowed for graceful shutdown.
	shutdownTimeout = 10 * time.Second

	// closeTimeout is the maximum time allowed for closing resources. It is a
	// budget for the whole Close sequence, not per resource: one context is
	// shared across every publisher Close, and Publisher.Close bounds its
	// in-flight drain on it. So a publisher that burns the full budget draining
	// leaves none for the ones after it, which then tear down without draining.
	// That is deliberate — Cloud Run's termination grace period is a total
	// budget too, and per-resource timeouts would multiply past it. It does mean
	// close order is a priority order: the activity publisher goes first because
	// it carries webhook events, and losing one of those costs an ingest.
	closeTimeout = 5 * time.Second
)

func main() {
	// Logger configured for GCP Cloud Logging. See packages/shared/gcplog/README.md
	log := gcplog.NewWithLevel(config.ParseLogLevel())
	log.Info("Starting dispatcher service")

	if err := run(log); err != nil {
		log.Error("Application failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	// Load configuration
	cfg, err := config.LoadConfig()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Initialize OTel metrics + tracing (warn and continue with no-ops on failure)
	otelCtx, otelCancel := context.WithTimeout(context.Background(), otelSetupTimeout)
	providers, otelShutdown, otelErr := otel.Setup(otelCtx, log, "desirelines-dispatcher")
	otelCancel()
	if otelErr != nil {
		log.Warn("OTel disabled, using no-op providers", "error", otelErr)
		providers = otel.NoopProviders()
	} else {
		defer func() {
			// Bound the flush so a stuck span/metric exporter cannot hang
			// process exit indefinitely. Reuse the same budget as the HTTP
			// server shutdown below.
			shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			if shutdownErr := otelShutdown(shutdownCtx); shutdownErr != nil {
				log.Error("OTel shutdown error", "error", shutdownErr)
			}
		}()
	}

	// Initialize all dependencies
	deps, err := initDependencies(cfg, log, providers.Meter, providers.Tracer)
	if err != nil {
		return fmt.Errorf("failed to initialize dependencies: %w", err)
	}
	defer deps.Close()

	// Build the router with otelhttp inside the handler's callback-capability
	// boundary. The boundary validates and redacts the bearer path before OTel
	// derives either the span name or its automatic url.path attribute.
	//
	// Unlike apigateway, dispatcher does NOT use WithPublicEndpointFn. Preserve
	// the existing trace-parent behavior here; callback sender authentication is
	// handled separately by the capability boundary.
	router := buildDispatcherRouter(deps.handler)

	port := config.GetEnvOrDefault("PORT", "8080")
	log.Info("Server listening", "port", port)

	// Create server with configurable timeouts for security
	// #nosec G114 - Timeouts are configured via environment variables
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           router,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
	}

	// Error channel to capture server errors
	serverErrors := make(chan error, 1)
	// Signal channel for graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		if serverErr := server.ListenAndServe(); serverErr != nil && serverErr != http.ErrServerClosed {
			serverErrors <- fmt.Errorf("server error: %w", serverErr)
		}
	}()

	// Block until signal or error
	select {
	case srvErr := <-serverErrors:
		return srvErr
	case <-sigChan:
		log.Info("Shutting down gracefully...")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
		return fmt.Errorf("server shutdown error: %w", shutdownErr)
	}

	log.Info("Shutdown complete")
	return nil
}

// buildDispatcherRouter owns the security-sensitive production ordering between
// the callback boundary and automatic HTTP instrumentation. Keeping it as one
// testable composition function prevents a future main refactor from wrapping
// RegisterRoutes outside the redaction boundary.
func buildDispatcherRouter(handler *httpadapter.Handler, options ...otelhttp.Option) http.Handler {
	return handler.RegisterRoutesInstrumented(func(inner http.Handler) http.Handler {
		instrumentOptions := make([]otelhttp.Option, 0, 1+len(options))
		instrumentOptions = append(instrumentOptions,
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				return r.Method + " " + r.URL.Path
			}),
		)
		instrumentOptions = append(instrumentOptions, options...)
		return otelhttp.NewHandler(inner, "dispatcher", instrumentOptions...)
	})
}

// Dependencies holds all initialized dependencies for the dispatcher.
type Dependencies struct {
	publisher       *pubsub.Publisher
	deauthPublisher *pubsub.Publisher
	// rowPublisher is nil unless the activity-row publish is enabled.
	rowPublisher    *pubsub.Publisher
	firestoreClient *firestore.Client
	handler         *httpadapter.Handler
	logger          *slog.Logger
}

// Close releases all dependency resources. A client that was never opened is
// nil and skipped, so Close also cleans up after a partly failed
// initDependencies.
func (d *Dependencies) Close() {
	closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	// Close order is a priority order under the shared closeTimeout budget: the
	// activity publisher carries webhook events, so it drains first.
	publishers := []struct {
		pub  *pubsub.Publisher
		name string
	}{
		{d.publisher, "publisher"},
		{d.deauthPublisher, "deauth publisher"},
		{d.rowPublisher, "activity-row publisher"},
	}
	for _, p := range publishers {
		if p.pub == nil {
			continue
		}
		if err := p.pub.Close(closeCtx); err != nil {
			d.logger.Error("Failed to close "+p.name, "error", err)
		}
	}
	if d.firestoreClient != nil {
		if err := d.firestoreClient.Close(); err != nil {
			d.logger.Error("Failed to close Firestore client", "error", err)
		}
	}
}

// newHistogram creates a millisecond-unit Float64Histogram, warning
// (non-fatally) on failure. The returned instrument is usable regardless —
// OTel returns a no-op on error.
func newHistogram(meter metric.Meter, log *slog.Logger, name, desc string) metric.Float64Histogram {
	return newHistogramWithUnit(meter, log, name, desc, "ms")
}

// newHistogramWithUnit creates a Float64Histogram with the supplied UCUM unit,
// warning (non-fatally) on failure. It is used for non-millisecond
// distributions such as webhook event age.
func newHistogramWithUnit(meter metric.Meter, log *slog.Logger, name, desc, unit string) metric.Float64Histogram {
	h, err := meter.Float64Histogram(name, metric.WithUnit(unit), metric.WithDescription(desc))
	if err != nil {
		log.Warn("Failed to create histogram", "name", name, "error", err)
	}
	return h
}

// newCounter creates an Int64Counter, warning (non-fatally) on failure.
// The returned instrument is usable regardless — OTel returns a no-op on error.
func newCounter(meter metric.Meter, log *slog.Logger, name, desc string) metric.Int64Counter {
	c, err := meter.Int64Counter(name, metric.WithDescription(desc))
	if err != nil {
		log.Warn("Failed to create counter", "name", name, "error", err)
	}
	return c
}

// initDependencies creates and wires all application dependencies.
// This is the composition root following hexagonal architecture.
func initDependencies(cfg *config.Config, log *slog.Logger, meter metric.Meter, tracer trace.Tracer) (_ *Dependencies, err error) {
	startupCtx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	defer cancel()

	// Each client is recorded here as it opens. If a later step fails, the ones
	// already open are closed on the way out; on success the caller owns them
	// through Dependencies.Close.
	deps := &Dependencies{logger: log}
	defer func() {
		if err != nil {
			deps.Close()
		}
	}()

	// 1. Create OTel instruments first so they can be injected into adapters.
	// Errors are non-fatal; instruments will be no-op on failure.
	stravaHist := newHistogram(meter, log, "desirelines.io/strava/api.duration", "Strava API call duration")
	// The breaker previously announced open/half-open transitions only via
	// logger.Warn, so an open breaker was invisible to alerting — findable only
	// by reading logs after the fact.
	stravaBreakerCounter := newCounter(meter, log, "desirelines.io/strava/breaker_state_change", "Strava circuit breaker state transitions (labeled from/to)")
	firestoreHist := newHistogram(meter, log, "desirelines.io/firestore/operation.duration", "Firestore operation duration")
	pubsubHist := newHistogram(meter, log, "desirelines.io/pubsub/publish.duration", "PubSub publish duration")
	webhookCounter := newCounter(meter, log, "desirelines.io/webhook/events", "Webhook events processed")
	eventAgeHistogram := newHistogramWithUnit(meter, log, "desirelines.io/webhook/event_age", "Absolute offset between dispatcher receive time and Strava event_time", "s")
	ownerCheckCounter := newCounter(meter, log, "desirelines.io/webhook/owner_check", "Webhook ownership/admission outcomes (allowed/stray/orphan/error)")
	deauthCleanupCounter := newCounter(meter, log, "desirelines.io/webhook/deauth_cleanup", "Deauth verification, durable-handoff, and token-cleanup outcomes")
	callbackCapabilityCounter := newCounter(meter, log, "desirelines.io/webhook/callback_capability", "Webhook callback capability outcomes (accepted/rejected)")
	rowPublishCounter := newCounter(meter, log, "desirelines.io/bigquery/row_publish", "BigQuery activity-row publish outcomes (published/skipped/error)")
	httpMetrics := gcplog.RequestMetrics{
		Duration: newHistogram(meter, log, "desirelines.io/http/request.duration", "HTTP request duration"),
		Count:    newCounter(meter, log, "desirelines.io/http/requests", "HTTP requests served, excluding probes"),
	}

	// 2. Initialize infrastructure adapters
	publisher, err := pubsub.NewPublisher(startupCtx, cfg.GCPProjectID, cfg.GCPPubSubTopicID, log, pubsubHist, tracer)
	if err != nil {
		return nil, fmt.Errorf("pubsub publisher: %w", err)
	}
	deps.publisher = publisher

	deauthPublisher, err := pubsub.NewPublisher(startupCtx, cfg.GCPProjectID, cfg.GCPPubSubDeauthTopicID, log, pubsubHist, tracer)
	if err != nil {
		return nil, fmt.Errorf("pubsub deauth publisher: %w", err)
	}
	deps.deauthPublisher = deauthPublisher

	// The activity-row publisher exists only while the feature is enabled;
	// otherwise no client is created and the handler never sees a publisher.
	// Kept as a typed nil here and widened to the port interface below —
	// assigning a nil *Publisher straight into the interface field would
	// produce a non-nil interface and defeat the handler's own nil check.
	var rowPublisher *pubsub.Publisher
	var rowPublisherPort ports.ActivityRowPublisher
	if cfg.ActivityRowPublishEnabled {
		rowPublisher, err = pubsub.NewPublisher(startupCtx, cfg.GCPProjectID, cfg.GCPPubSubActivityRowsTopicID, log, pubsubHist, tracer)
		if err != nil {
			return nil, fmt.Errorf("pubsub activity-row publisher: %w", err)
		}
		deps.rowPublisher = rowPublisher
		rowPublisherPort = rowPublisher
	}
	log.Info("Activity-row publish configured",
		"enabled", cfg.ActivityRowPublishEnabled,
		"topic", cfg.GCPPubSubActivityRowsTopicID,
		"encoding", cfg.ActivityRowEncoding)

	firestoreClient, err := firestore.NewClientWithDatabase(startupCtx, cfg.GCPProjectID, cfg.FirestoreDatabase)
	if err != nil {
		return nil, fmt.Errorf("firestore client: %w", err)
	}
	deps.firestoreClient = firestoreClient
	log.Info("Firestore client initialized", "database", cfg.FirestoreDatabase)

	// Cache UID admission and credentials on the synchronous webhook path.
	// Ownership itself is never cached: even credential hits recheck the pair.
	//
	// Each cache can be disabled independently by setting its TTL env var to "0",
	// so a suspected staleness bug is one redeploy away from being ruled out.
	var tokenStore ports.TokenStore = firestoreadapter.NewTokenStore(firestoreClient, firestoreHist, tracer)
	if cfg.TokenCacheTTL > 0 {
		// IMPORTANT: one instance, shared by the Strava client (which reads and
		// refreshes tokens) and the HTTP handler (which deletes them on deauth).
		// Two wrappers would mean the handler's DeleteTokens invalidates a cache
		// the Strava client never reads — a deauthed athlete's webhooks would keep
		// succeeding against a dead grant until the TTL lapsed.
		tokenStore = cacheadapter.NewTokenStore(tokenStore, cfg.TokenCacheTTL, 0)
	}

	var allowChecker allowlist.Checker = allowlist.NewFirestoreChecker(firestoreClient)
	if cfg.AllowlistCacheTTL > 0 {
		allowChecker = allowlist.NewCachingChecker(allowChecker, cfg.AllowlistCacheTTL, 0)
	}
	log.Info("Firestore lookup caches configured",
		"allowlist_cache_ttl", cfg.AllowlistCacheTTL,
		"token_cache_ttl", cfg.TokenCacheTTL,
	)

	secretProvider := envadapter.NewDefaultSecretCache(log)
	// The callback capability is loaded once at boot from an explicitly pinned
	// Secret Manager version. Its rotation cannot take effect independently of a
	// Strava subscription recreation and controlled route-mode rollout, so both
	// hot-reloading it and mounting "latest" would create a misleading partial
	// rotation path. Verify token and subscription ID retain their existing
	// SecretCache refresh behavior.
	webhookCallbackCapability, err := loadWebhookCallbackCapability()
	if err != nil {
		return nil, err
	}

	// Application credentials are loaded once, at boot, and deliberately do NOT
	// hot-reload the way the verify-token/subscription-ID cache above does: a
	// rotation takes effect on the next container, not mid-process. They change
	// approximately never, and the read-only mount has no rotation signal worth
	// polling for. Decided 2026-08-11; don't wire these into SecretCache "for
	// consistency" — the two have different lifecycles on purpose.
	//
	// Per-user Strava tokens are a different thing again: they rotate on every
	// refresh and live in Firestore behind ports.TokenStore, which has the write
	// path, per-key invalidation, and optimistic concurrency that SecretCache
	// lacks.
	stravaClientID, err := secrets.LoadFromMount(config.SecretPathStravaClientID, "STRAVA_CLIENT_ID")
	if err != nil {
		return nil, fmt.Errorf("strava client_id: %w", err)
	}
	stravaClientSecret, err := secrets.LoadFromMount(config.SecretPathStravaClientSecret, "STRAVA_CLIENT_SECRET")
	if err != nil {
		return nil, fmt.Errorf("strava client_secret: %w", err)
	}

	stravaClient := strava.NewClient(stravaClientID, stravaClientSecret, tokenStore, log, stravaHist, stravaBreakerCounter, tracer)

	// Rate limiter: 5 req/s, burst 10 (Strava sends a few events/day normally)
	// Uses Background context (not startupCtx) because the cleanup goroutine must
	// run for the lifetime of the process — startupCtx is canceled after 10s.
	rateLimiter := ratelimit.New(context.Background(), &ratelimit.Config{
		Rate:  5,
		Burst: 10,
		Name:  "dispatcher",
		Meter: meter,
		// Exempt liveness/health probes so GCP uptime checks + Cloud Run probes
		// (every ~60s, from many regional IPs) never consume rate-limit tokens.
		// Mirrors requestLogger's probe-path exclusion.
		Skip: func(r *http.Request) bool {
			return r.URL.Path == "/health" || (r.Method == http.MethodHead && r.URL.Path == "/")
		},
	}, log)

	handler := httpadapter.NewHandler(publisher, deauthPublisher, secretProvider, stravaClient, tokenStore, activityconnection.Store{Client: firestoreClient}, allowChecker, log, &httpadapter.HandlerConfig{
		MaxRequestBodySize:        cfg.MaxRequestBodySize,
		RateLimiter:               rateLimiter,
		WebhookCounter:            webhookCounter,
		EventAgeHistogram:         eventAgeHistogram,
		OwnerCheckCounter:         ownerCheckCounter,
		DeauthCleanupCounter:      deauthCleanupCounter,
		CallbackCapabilityCounter: callbackCapabilityCounter,
		HTTPMetrics:               httpMetrics,
		WebhookCallbackCapability: webhookCallbackCapability,
		RowPublisher:              rowPublisherPort,
		RowPublishCounter:         rowPublishCounter,
		RowEncoding:               bqrow.Encoding(cfg.ActivityRowEncoding),
		Tracer:                    tracer,
	})

	deps.handler = handler
	return deps, nil
}

func loadWebhookCallbackCapability() (string, error) {
	capability, err := secrets.LoadFromMount(
		config.SecretPathWebhookCallbackCapability,
		"STRAVA_WEBHOOK_CALLBACK_CAPABILITY",
	)
	if err != nil {
		return "", fmt.Errorf("webhook callback capability: %w", err)
	}
	if validateErr := config.ValidateWebhookCallbackCapability(capability); validateErr != nil {
		return "", fmt.Errorf("webhook callback capability: %w", validateErr)
	}
	return capability, nil
}
