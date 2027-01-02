// Package main provides the HTTP server entrypoint for the API Gateway.
// Designed for Cloud Run deployment with graceful shutdown support.
//
// This file serves as the composition root - it wires together all dependencies
// following hexagonal architecture principles. Dependencies flow inward:
//
//	main.go → handlers → repository interface → adapters/postgres
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"
	firebase "firebase.google.com/go/v4"
	firebaseauth "firebase.google.com/go/v4/auth"
	firebaseadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/firebase"
	firestoreadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/firestore"
	mockadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/mock"
	"github.com/andy-esch/desirelines/packages/apigateway/adapters/postgres"
	pubsubadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/pubsub"
	smtpadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/smtp"
	stravaadapter "github.com/andy-esch/desirelines/packages/apigateway/adapters/strava"
	"github.com/andy-esch/desirelines/packages/apigateway/config"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/accountdeletion"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/activities"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/auth"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/health"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/invitation"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/server"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/signinlink"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/sports"
	"github.com/andy-esch/desirelines/packages/apigateway/internal/synthetic"
	"github.com/andy-esch/desirelines/packages/apigateway/middleware"
	"github.com/andy-esch/desirelines/packages/apigateway/pkg/cors"
	"github.com/andy-esch/desirelines/packages/apigateway/repository"
	"github.com/andy-esch/desirelines/packages/shared/activityconnection"
	"github.com/andy-esch/desirelines/packages/shared/allowlist"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
	"github.com/andy-esch/desirelines/packages/shared/secrets"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/api/idtoken"
)

func main() {
	// Logger configured for GCP Cloud Logging. See packages/shared/gcplog/README.md
	log := gcplog.NewWithLevel(config.ParseLogLevel())
	// Mirror onto the slog default so library code (e.g.,
	// config.SportConfig.GetCategoryForStravaType, which emits the
	// "Unknown Strava sport_type detected" WARNING the log-based metric
	// alerts on) writes through the same GCP-formatted JSON handler.
	slog.SetDefault(log)
	log.Info("Starting API Gateway")

	if err := run(log); err != nil {
		log.Error("Application failed", "error", err)
		os.Exit(1)
	}
	log.Info("Server exited gracefully")
}

// otelSetupTimeout bounds OTel initialization; see its use in run().
const otelSetupTimeout = 10 * time.Second

func run(log *slog.Logger) error {
	// Load configuration
	cfg, err := config.LoadConfig()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Boot-time configuration log. Operational fields only — secrets are
	// loaded out-of-band via secrets.LoadFromMount and intentionally never
	// touch this struct.
	log.Info("apigateway boot config", cfg.LogAttrs()...)

	// Split the single shutdown budget across the two sequential phases, so the
	// drain and the flush together stay inside Cloud Run's termination grace
	// period instead of each claiming the whole timeout.
	drainBudget, flushBudget := cfg.ShutdownBudgets()

	ctx := context.Background()

	// Initialize OTel metrics + tracing (warn and continue with no-ops on failure).
	//
	// Bounded: Setup() passes its context to GCP resource detection (a
	// metadata-server call) and to trace-exporter construction, so an
	// unreachable metadata service or a stuck exporter would otherwise hang
	// startup indefinitely — before the HTTP server is listening, so Cloud Run
	// sees a container that never becomes ready. On timeout Setup errors and the
	// branch below falls back to NoopProviders: serve traffic unobserved rather
	// than not at all.
	otelCtx, otelCancel := context.WithTimeout(ctx, otelSetupTimeout)
	providers, otelShutdown, otelErr := otel.Setup(otelCtx, log, "desirelines-api-gateway")
	otelCancel()
	if otelErr != nil {
		log.Warn("OTel disabled, using no-op providers", "error", otelErr)
		providers = otel.NoopProviders()
	} else {
		defer func() {
			// Bound the flush: otelShutdown joins the span/metric exporter
			// flushes, which block on Cloud Trace/Monitoring. Without a deadline
			// a slow/unreachable backend during deploy blocks until Cloud Run
			// SIGKILLs the container — and this error log never runs.
			//
			// This runs after the HTTP drain below (deferred, so it fires as run
			// returns), which is why it gets the remainder of the budget rather
			// than a copy of the whole thing. Giving both phases the full
			// ShutdownTimeout is what let them overrun the grace period and lose
			// the shutdown's own telemetry.
			shutdownCtx, cancel := context.WithTimeout(context.Background(), flushBudget)
			defer cancel()
			if shutdownErr := otelShutdown(shutdownCtx); shutdownErr != nil {
				log.Error("OTel shutdown error", "error", shutdownErr)
			}
		}()
	}

	// Initialize all dependencies
	deps, err := initDependencies(ctx, cfg, log, providers.Meter, providers.Tracer)
	if err != nil {
		return fmt.Errorf("failed to initialize dependencies: %w", err)
	}
	defer deps.Close()

	// Build router with all routes. Wrap with StripPrefix so requests proxied
	// through Firebase Hosting at /api/... have the prefix removed before
	// reaching the chi router. All traffic arrives via /api/... (both dev and
	// prod route through Firebase Hosting rewrites).
	//
	// Wrap the whole stack with otelhttp so Cloud Trace gets a server span per
	// request and the gcplog middleware adopts its trace_id for log correlation.
	// Span names are refined to "METHOD /route/pattern" by SpanNameFromChiRoute
	// middleware inside the chi stack (see server/router.go).
	//
	// Skip /api/health and /api/ready: Cloud Run probes /api/health on every
	// container, the GCP uptime check fans it out from multiple regions, and
	// Cloud Scheduler hits /api/ready hourly. None of these need traces, and
	// the spans add noise and export cost without diagnostic value. Path
	// matches the public URL because otelhttp sits outside StripPrefix.
	//
	// WithPublicEndpointFn: apigateway is internet-facing via Firebase
	// Hosting, so callers can inject arbitrary traceparent /
	// X-Cloud-Trace-Context headers. Without this option otelhttp would
	// *continue* that trace, letting a user pollute our trace tree or
	// collide their request with a real internal trace_id. This option
	// creates a fresh root span per request and *links* the caller's span
	// context, preserving the correlation handle without trusting the ID
	// for our tree. Returning true unconditionally is correct here because
	// every path served by this handler is reached from the public
	// internet via Firebase Hosting. (otelhttp deprecated the no-arg
	// WithPublicEndpoint in favor of this function variant.) Dispatcher
	// does NOT need this — it's authenticated by Cloud Run IAM and receives
	// only trusted internal callers (PubSub push, Cloud Scheduler).
	router := otelhttp.NewHandler(
		http.StripPrefix("/api", buildRouter(deps)),
		"apigateway",
		otelhttp.WithPublicEndpointFn(func(_ *http.Request) bool { return true }),
		otelhttp.WithFilter(func(r *http.Request) bool {
			p := r.URL.Path
			return p != "/api/health" && p != "/api/ready"
		}),
	)

	// Start server with configurable timeouts
	port := config.GetEnvOrDefault("PORT", "8080")
	log.Info("Server listening", "port", port)

	// Create server with configurable timeouts for security
	// #nosec G114 - Timeouts are configured via environment variables
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           router,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}

	// Error channel to capture server errors
	serverErrors := make(chan error, 1)
	// Signal channel for graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		if serverErr := srv.ListenAndServe(); serverErr != nil && serverErr != http.ErrServerClosed {
			serverErrors <- fmt.Errorf("server failed: %w", serverErr)
		}
	}()

	// Block until signal or error
	select {
	case srvErr := <-serverErrors:
		return srvErr
	case <-quit:
		log.Info("Shutting down server...")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), drainBudget)
	defer cancel()

	if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
		return fmt.Errorf("server forced to shutdown: %w", shutdownErr)
	}

	return nil
}

// Dependencies holds all initialized dependencies for the application.
type Dependencies struct {
	repo                  repository.ActivityRepository
	tenantCanary          health.TenantCanaryChecker
	readinessCanaryUserID string
	authMiddleware        server.AuthMiddleware
	identity              server.AuthMiddleware
	admission             *invitation.Handler
	accountDeletion       *accountdeletion.Handler
	signInLink            *signinlink.Handler
	deletionRequests      *pubsubadapter.AccountDeletionPublisher
	readinessAuth         server.AuthMiddleware
	corsHandler           *cors.Handler
	sportConfig           *config.SportConfig
	rateLimiter           *ratelimit.Limiter
	authRateLimiter       *ratelimit.Limiter
	signInLinkRateLimiter *ratelimit.Limiter
	identityRateLimiter   *ratelimit.Limiter
	userRateLimiter       *ratelimit.Limiter
	tileRateLimiter       *ratelimit.Limiter
	firestoreClient       *firestore.Client
	authHandler           *auth.Handler
	logger                *slog.Logger
	httpMetrics           gcplog.RequestMetrics
	readinessTimeout      time.Duration

	// enableSyntheticFaults gates the SLO-rehearsal endpoints in
	// `internal/synthetic`. True for any non-production environment.
	// See internal/synthetic/handler.go for context + removal steps.
	enableSyntheticFaults bool
}

// Close releases all dependency resources.
func (d *Dependencies) Close() {
	if d.repo != nil {
		if err := d.repo.Close(); err != nil {
			d.logger.Error("Error closing repository", "error", err)
		}
	}
	if d.deletionRequests != nil {
		if err := d.deletionRequests.Close(); err != nil {
			d.logger.Error("Error closing account deletion publisher", "error", err)
		}
	}
	if d.firestoreClient != nil {
		if err := d.firestoreClient.Close(); err != nil {
			d.logger.Error("Error closing Firestore client", "error", err)
		}
	}
}

// newDurationHistogram creates a "ms"-unit duration histogram. Errors are
// non-fatal: the OTel API returns a usable (no-op-on-failure) instrument plus an
// error, so we log a warning and return the instrument. Centralizing the
// WithUnit("ms") invariant that terraform/.../alerts.tf relies on keeps it in
// one place instead of copy-pasted per instrument.
func newDurationHistogram(meter otelmetric.Meter, log *slog.Logger, name, desc string) otelmetric.Float64Histogram {
	h, err := meter.Float64Histogram(name, otelmetric.WithUnit("ms"), otelmetric.WithDescription(desc))
	if err != nil {
		log.Warn("Failed to create histogram", "name", name, "error", err)
	}
	return h
}

// newCounter creates an Int64Counter. Errors are non-fatal, as in
// newDurationHistogram.
func newCounter(meter otelmetric.Meter, log *slog.Logger, name, desc string) otelmetric.Int64Counter {
	c, err := meter.Int64Counter(name, otelmetric.WithDescription(desc))
	if err != nil {
		log.Warn("Failed to create counter", "name", name, "error", err)
	}
	return c
}

// initDependencies creates and wires all application dependencies.
// This is the composition root following hexagonal architecture.
func initDependencies(ctx context.Context, cfg *config.Config, log *slog.Logger, meter otelmetric.Meter, tracer trace.Tracer) (*Dependencies, error) {
	deps := &Dependencies{
		logger:                log,
		readinessTimeout:      cfg.ReadinessTimeout,
		readinessCanaryUserID: cfg.ReadinessCanaryUserID,
		enableSyntheticFaults: !cfg.Environment.IsProduction(),
	}

	// 1. Load sport configuration (embedded in binary via go:embed)
	sportConfig, err := config.LoadSportConfig("")
	if err != nil {
		return nil, fmt.Errorf("failed to load sport config: %w", err)
	}
	log.Info("Loaded sport config", "sport_count", len(sportConfig.ListSports()))
	deps.sportConfig = sportConfig

	// 2. Create OTel instruments (errors are non-fatal; instruments will be no-op on failure)
	postgresHist := newDurationHistogram(meter, log, "desirelines.io/postgres/query.duration", "PostgreSQL query duration")
	// Name matches the `auth.verify_id_token` span emitted by AuthMiddleware
	// so the convention "histogram operation == span name" stays 1:1 across
	// the apigateway. Old metric `auth/firebase_verify.duration` predates the
	// span and is no longer written; query the new name going forward.
	authHist := newDurationHistogram(meter, log, "desirelines.io/auth/verify_id_token.duration", "Firebase ID token verification duration")
	// Separate from authHist: the allowlist re-check hits a different backend
	// (Firestore, or its TTL cache) and was previously traced but never metered,
	// so there was no time-series to alert a degraded allowlist on.
	accessHist := newDurationHistogram(meter, log, "desirelines.io/auth/check_access.duration", "Allowlist access-check duration")
	oauthHist := newDurationHistogram(meter, log, "desirelines.io/strava/oauth_exchange.duration", "Strava OAuth exchange duration")
	deps.httpMetrics = gcplog.RequestMetrics{
		Duration: newDurationHistogram(meter, log, "desirelines.io/http/request.duration", "HTTP request duration"),
		// For a good/total-ratio SLO (/v1 availability), which can't read the histogram.
		Count: newCounter(meter, log, "desirelines.io/http/requests", "HTTP requests served, excluding probes"),
	}

	// 3. Initialize CORS handler. Strict in any non-local environment so a
	// missing ALLOWED_ORIGINS fails the deploy at boot rather than
	// silently rejecting every cross-origin request after rollout.
	corsHandler, err := cors.NewHandler(cfg.AllowedOrigins, log, !cfg.Environment.IsLocal())
	if err != nil {
		return nil, fmt.Errorf("init CORS: %w", err)
	}
	deps.corsHandler = corsHandler

	// The service is public for Firebase Hosting rewrites, but /ready performs
	// a real Postgres probe and must not be an unauthenticated cost/DoS lever.
	// Cloud Scheduler presents a Google-signed ID token; the middleware checks
	// both its configured audience and the scheduler SA's immutable subject.
	deps.readinessAuth, err = initReadinessAuth(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	// 4–7. Auth setup: Firebase (via emulator in local dev) + Strava (mock in local dev)
	if authErr := initAuth(ctx, cfg, deps, log, authHist, accessHist, oauthHist, tracer); authErr != nil {
		return nil, authErr
	}

	// 8. Initialize rate limiters (per-IP for public/auth, per-UID for /v1/activities/**)
	initRateLimiters(ctx, deps, log, meter)

	// 9. Initialize PostgreSQL repository (required dependency)
	connString, err := getConnectionString(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get database connection string: %w", err)
	}

	pool, poolErr := postgres.NewPool(ctx, connString, log, tracer)
	if poolErr != nil {
		return nil, fmt.Errorf("failed to initialize database pool: %w", poolErr)
	}
	repo := postgres.NewActivityRepository(pool, postgresHist, tracer)
	deps.repo = repo
	deps.tenantCanary = repo
	log.Info("Database repository initialized")

	// 9a. Local-only sanity check: warn (don't fail) if MOCK_ATHLETE_ID has
	// no rows in the seed DB. Saves a "why is the dashboard blank?" debug
	// session for new contributors. Production envs skip this entirely.
	if cfg.Environment.IsLocal() {
		checkMockAthleteSeedData(ctx, repo, log)
	}

	// 10. Register async pool gauge callback
	poolGauge, gaugeErr := meter.Int64ObservableGauge("desirelines.io/postgres/pool.connections",
		otelmetric.WithDescription("PostgreSQL connection pool state"))
	if gaugeErr != nil {
		log.Warn("Failed to create pool gauge", "error", gaugeErr)
	}
	if poolGauge != nil {
		stateAttr := attribute.Key("state")
		if _, cbErr := meter.RegisterCallback(func(_ context.Context, o otelmetric.Observer) error {
			stat := pool.Stat()
			o.ObserveInt64(poolGauge, int64(stat.IdleConns()), otelmetric.WithAttributes(stateAttr.String("idle")))
			o.ObserveInt64(poolGauge, int64(stat.AcquiredConns()), otelmetric.WithAttributes(stateAttr.String("in_use")))
			o.ObserveInt64(poolGauge, int64(stat.TotalConns()), otelmetric.WithAttributes(stateAttr.String("total")))
			return nil
		}, poolGauge); cbErr != nil {
			log.Warn("Failed to register pool gauge callback", "error", cbErr)
		}
	}

	return deps, nil
}

func initRateLimiters(ctx context.Context, deps *Dependencies, log *slog.Logger, meter otelmetric.Meter) {
	// Root per-IP fallback for public/unauthenticated routes (/health, /ready,
	// /auth/*, /v1/sports/config). Skips routes that have a per-login limit, so
	// shared Firebase Hosting proxy egress IPs cannot throttle across users.
	deps.rateLimiter = ratelimit.New(ctx, &ratelimit.Config{
		Rate:  10,
		Burst: 20,
		Skip:  server.HasPerLoginLimit,
		Name:  "default",
		Meter: meter,
	}, log)

	// Stricter per-IP limiter for OAuth state issuance and the callback.
	deps.authRateLimiter = ratelimit.New(ctx, &ratelimit.Config{
		Rate:  10.0 / 60.0, // 10 per minute
		Burst: 5,           // small burst for retries
		Name:  "auth",
		Meter: meter,
	}, log)

	deps.signInLinkRateLimiter = ratelimit.New(ctx, &ratelimit.Config{
		Rate:  10.0 / 60.0,
		Burst: 5,
		Name:  "sign_in_link",
		Meter: meter,
	}, log)

	// Admission and deletion. Each page load by an email login needs admission, so
	// the burst covers several tabs and reloads. GetUserID is empty on these routes.
	deps.identityRateLimiter = ratelimit.New(ctx, &ratelimit.Config{
		Rate:  30.0 / 60.0,
		Burst: 10,
		KeyFunc: func(r *http.Request) string {
			session, _ := middleware.GetSession(r.Context())
			return session.UID
		},
		Name:  "identity",
		Meter: meter,
	}, log)

	// Authenticated /v1/activities/** limiters key by verified Firebase UID so
	// rotating proxy egress IPs share one bucket per user and users behind a
	// shared proxy IP cannot throttle each other.
	userKey := func(r *http.Request) string {
		return middleware.GetUserID(r.Context())
	}

	deps.userRateLimiter = ratelimit.New(ctx, &ratelimit.Config{
		Rate:    10,
		Burst:   20,
		KeyFunc: userKey,
		Name:    "user",
		Meter:   meter,
	}, log)

	deps.tileRateLimiter = ratelimit.New(ctx, &ratelimit.Config{
		Rate:    30,  // sustained tiles/sec per UID — far above human pan/zoom
		Burst:   150, // absorbs a full zoomed-out viewport's tile fan-out
		KeyFunc: userKey,
		Name:    "tile",
		Meter:   meter,
	}, log)
}

func initReadinessAuth(ctx context.Context, cfg *config.Config, log *slog.Logger) (server.AuthMiddleware, error) {
	if cfg.Environment.IsLocal() {
		return nil, nil
	}
	validator, err := idtoken.NewValidator(ctx)
	if err != nil {
		return nil, fmt.Errorf("init readiness OIDC validator: %w", err)
	}
	return middleware.NewOIDCAuthMiddleware(
		validator,
		cfg.ReadinessAudience,
		cfg.ReadinessCallerSubject,
		log,
	), nil
}

// buildRouter creates the HTTP router with all handlers wired up.
func buildRouter(deps *Dependencies) http.Handler {
	handlers := &server.Handlers{
		Health: health.NewHandlerWithTimeout(deps.repo, deps.logger, deps.readinessTimeout).
			WithTenantCanary(deps.tenantCanary, deps.readinessCanaryUserID),
		Sports:         sports.NewHandler(deps.logger, deps.sportConfig),
		Activities:     activities.NewHandler(deps.repo, deps.sportConfig, deps.logger),
		Auth:           deps.authHandler,
		Admission:      deps.admission,
		SyntheticFault: synthetic.NewHandler(deps.logger),
	}
	// Keep the interfaces nil when these are disabled. A typed nil pointer
	// would otherwise register the route.
	if deps.accountDeletion != nil {
		handlers.AccountDeletion = deps.accountDeletion
	}
	if deps.signInLink != nil {
		handlers.SignInLink = deps.signInLink
	}

	routerCfg := &server.RouterConfig{
		CORSHandler:           deps.corsHandler,
		AuthMiddleware:        deps.authMiddleware,
		IdentityMiddleware:    deps.identity,
		ReadinessMiddleware:   deps.readinessAuth,
		RateLimiter:           deps.rateLimiter,
		AuthRateLimiter:       deps.authRateLimiter,
		SignInLinkRateLimiter: deps.signInLinkRateLimiter,
		IdentityRateLimiter:   deps.identityRateLimiter,
		UserRateLimiter:       deps.userRateLimiter,
		TileRateLimiter:       deps.tileRateLimiter,
		HTTPMetrics:           deps.httpMetrics,
		EnableSyntheticFaults: deps.enableSyntheticFaults,
	}

	return server.NewRouter(routerCfg, handlers, deps.logger)
}

// initAuthHandler creates the OAuth auth handler with all its dependencies.
func initAuthHandler(cfg *config.Config, authClient auth.FirebaseAuthClient, authStore *firestoreadapter.AuthStore, allowChecker allowlist.Checker, log *slog.Logger, oauthHist otelmetric.Float64Histogram) (*auth.Handler, error) {
	// Load Strava OAuth credentials from Infisical mounts
	stravaClientID, err := secrets.LoadFromMount(config.SecretPathStravaClientID, "STRAVA_CLIENT_ID")
	if err != nil {
		return nil, fmt.Errorf("strava client_id: %w", err)
	}

	stravaClientSecret, err := secrets.LoadFromMount(config.SecretPathStravaClientSecret, "STRAVA_CLIENT_SECRET")
	if err != nil {
		return nil, fmt.Errorf("strava client_secret: %w", err)
	}

	stateSecret, err := secrets.LoadFromMount(config.SecretPathAuthStateSecret, "AUTH_STATE_SECRET")
	if err != nil {
		return nil, fmt.Errorf("auth state secret: %w", err)
	}

	stravaOAuth := stravaadapter.NewOAuthClient(stravaClientID, stravaClientSecret, log, nil, oauthHist)
	handler, err := auth.NewHandler(&auth.HandlerConfig{
		Strava:       stravaOAuth,
		Tokens:       authStore,
		Connections:  authStore,
		Allowlist:    allowChecker,
		Firebase:     authClient,
		StateSecret:  []byte(stateSecret),
		FrontendURL:  cfg.FrontendURL,
		ClientID:     stravaClientID,
		RedirectURI:  cfg.AuthCallbackURL,
		RequireHTTPS: !cfg.Environment.IsLocal(),
		Logger:       log,
	})
	if err != nil {
		return nil, fmt.Errorf("create auth handler: %w", err)
	}

	log.Info("OAuth auth handler initialized")
	return handler, nil
}

// newFirebaseAuthClient initializes a Firebase app and returns its Auth client.
// Shared by the production and local-dev auth setups; each caller keeps its own
// success log line (prod logs project_id, local logs the emulator host).
func newFirebaseAuthClient(ctx context.Context, projectID string) (*firebaseauth.Client, error) {
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: projectID})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Firebase app: %w", err)
	}
	client, err := app.Auth(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize Firebase Auth client: %w", err)
	}
	return client, nil
}

// initFirebaseAuth initializes Firebase, Firestore, and OAuth dependencies.
// Extracted from initDependencies for cyclomatic complexity.
// initAuth wires the auth middleware and the OAuth handler: real Firebase and
// Strava in dev/prod, the Firebase Auth emulator and a mock Strava in local dev.
// It returns an error unless both end up set, so the service never serves
// without authentication.
func initAuth(ctx context.Context, cfg *config.Config, deps *Dependencies, log *slog.Logger, authHist, accessHist, oauthHist otelmetric.Float64Histogram, tracer trace.Tracer) error {
	var err error
	switch {
	case !cfg.Environment.IsLocal():
		err = initFirebaseAuth(ctx, cfg, deps, log, authHist, accessHist, oauthHist, tracer)
	case os.Getenv("FIREBASE_AUTH_EMULATOR_HOST") != "":
		err = initLocalDevAuth(ctx, cfg, deps, log, authHist, accessHist, tracer)
	default:
		return errors.New("no authentication configured: local dev needs FIREBASE_AUTH_EMULATOR_HOST " +
			"(the Firebase Auth emulator, as in docker-compose.yml)")
	}
	if err != nil {
		return err
	}
	if deps.authMiddleware == nil || deps.authHandler == nil || deps.identity == nil || deps.admission == nil {
		return errors.New("auth setup left the auth middleware, OAuth handler or admission check unset")
	}
	return nil
}

// initAdmission wires the endpoint that lets a verified email login claim access.
func initAdmission(ctx context.Context, projectID string, deps *Dependencies, authClient *firebaseauth.Client, admitter invitation.Admitter, log *slog.Logger, authHist otelmetric.Float64Histogram, tracer trace.Tracer) error {
	identity, err := middleware.NewIdentityMiddleware(authClient, log, authHist, tracer)
	if err != nil {
		return fmt.Errorf("init identity middleware: %w", err)
	}
	logins, err := firebaseadapter.NewLoginReader(ctx, projectID, os.Getenv("FIREBASE_AUTH_EMULATOR_HOST"))
	if err != nil {
		return fmt.Errorf("init admission: %w", err)
	}
	handler, err := invitation.NewHandler(admitter, logins, log)
	if err != nil {
		return fmt.Errorf("init admission handler: %w", err)
	}
	deps.identity, deps.admission = identity, handler
	return nil
}

// initAccountDeletion wires the deletion endpoint if a topic is configured.
func initAccountDeletion(ctx context.Context, cfg *config.Config, deps *Dependencies, store accountdeletion.Store, log *slog.Logger) error {
	if cfg.AccountDeletionTopic == "" {
		return nil
	}
	publisher, err := pubsubadapter.NewAccountDeletionPublisher(ctx, cfg.GCPProjectID, cfg.AccountDeletionTopic)
	if err != nil {
		return fmt.Errorf("init account deletion: %w", err)
	}
	deps.deletionRequests = publisher
	deps.accountDeletion, err = accountdeletion.NewHandler(store, publisher, log)
	if err != nil {
		return fmt.Errorf("init account deletion handler: %w", err)
	}
	return nil
}

// initSignInLink wires the endpoint that emails sign-in links. The links open the web
// app's email page.
func initSignInLink(ctx context.Context, cfg *config.Config, deps *Dependencies, store signinlink.Store, mailer signinlink.Mailer, log *slog.Logger) error {
	page := strings.TrimRight(cfg.FrontendURL, "/") + "/auth/email"
	links, err := firebaseadapter.NewLinkMaker(ctx, cfg.GCPProjectID, os.Getenv("FIREBASE_AUTH_EMULATOR_HOST"), page)
	if err != nil {
		return fmt.Errorf("init sign-in link: %w", err)
	}
	if deps.signInLink, err = signinlink.NewHandler(store, links, mailer, log); err != nil {
		return fmt.Errorf("init sign-in link handler: %w", err)
	}
	return nil
}

// initSignInEmail turns on the sign-in link endpoint if a sender is configured.
func initSignInEmail(ctx context.Context, cfg *config.Config, deps *Dependencies, store signinlink.Store, log *slog.Logger) error {
	if cfg.SignInEmail.From == "" {
		return nil
	}
	password, err := secrets.LoadFromMount(config.SecretPathSMTPPassword, "")
	if err != nil {
		return fmt.Errorf("mail provider password: %w", err)
	}
	mailer, err := smtpadapter.NewMailer(&smtpadapter.Config{
		Address: cfg.SignInEmail.SMTPAddress, Username: cfg.SignInEmail.SMTPUsername, Password: password, From: cfg.SignInEmail.From,
	})
	if err != nil {
		return fmt.Errorf("init sign-in email: %w", err)
	}
	return initSignInLink(ctx, cfg, deps, store, mailer, log)
}

func initFirebaseAuth(ctx context.Context, cfg *config.Config, deps *Dependencies, log *slog.Logger, authHist, accessHist, oauthHist otelmetric.Float64Histogram, tracer trace.Tracer) error {
	authClient, err := newFirebaseAuthClient(ctx, cfg.GCPProjectID)
	if err != nil {
		return err
	}
	log.Info("Firebase app initialized", "project_id", cfg.GCPProjectID)

	firestoreClient, err := firestore.NewClientWithDatabase(ctx, cfg.GCPProjectID, cfg.FirestoreDatabase)
	if err != nil {
		return fmt.Errorf("failed to initialize Firestore client: %w", err)
	}
	deps.firestoreClient = firestoreClient
	log.Info("Firestore client initialized", "database", cfg.FirestoreDatabase)

	rawAllowChecker := allowlist.NewFirestoreChecker(firestoreClient)
	authStore := firestoreadapter.NewAuthStore(firestoreClient)
	var access middleware.AccessChecker = authStore
	if cfg.AllowlistCacheTTL > 0 {
		access = allowlist.NewCachingChecker(access, cfg.AllowlistCacheTTL, 0)
	}
	log.Info("API allowlist cache configured", "ttl", cfg.AllowlistCacheTTL)
	authMiddleware, err := middleware.NewAuthMiddleware(authClient, access, log, authHist, accessHist, tracer)
	if err != nil {
		return fmt.Errorf("init auth middleware: %w", err)
	}
	deps.authMiddleware = authMiddleware
	if admissionErr := initAdmission(ctx, cfg.GCPProjectID, deps, authClient, firestoreadapter.NewInvitationStore(firestoreClient), log, authHist, tracer); admissionErr != nil {
		return admissionErr
	}
	if deletionErr := initAccountDeletion(ctx, cfg, deps, firestoreadapter.NewAccountDeletionStore(firestoreClient), log); deletionErr != nil {
		return deletionErr
	}
	if emailErr := initSignInEmail(ctx, cfg, deps, firestoreadapter.NewSignInLinkStore(firestoreClient), log); emailErr != nil {
		return emailErr
	}

	// Pass the uncached checker to the OAuth callback handler: logins are
	// infrequent and must never observe a stale positive allowlist cache entry.
	authHandler, err := initAuthHandler(cfg, authClient, authStore, rawAllowChecker, log, oauthHist)
	if err != nil {
		return fmt.Errorf("failed to initialize auth handler: %w", err)
	}
	deps.authHandler = authHandler

	return nil
}

// initLocalDevAuth sets up auth for local development using the Firebase Auth
// emulator (for real JWT minting/verification) and a mock Strava adapter (to
// skip the real Strava OAuth redirect). The full auth middleware runs on every
// request, exactly as in production.
// defaultMockAthleteID is the seed athlete used in local dev; matches the
// seed-data script (just db-migrate-local).
const defaultMockAthleteID int64 = 123456789

// resolveMockAthleteID returns the configured mock athlete ID, defaulting to
// defaultMockAthleteID when MOCK_ATHLETE_ID is unset. Callers keep their own
// error policy (fail-boot vs. warn-and-skip).
func resolveMockAthleteID() (int64, error) {
	envID := os.Getenv("MOCK_ATHLETE_ID")
	if envID == "" {
		return defaultMockAthleteID, nil
	}
	id, err := strconv.ParseInt(envID, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", envID, err)
	}
	return id, nil
}

// randomSecret returns a base64-encoded, cryptographically-random secret of n
// bytes. Used to mint an ephemeral OAuth state-signing secret for local dev when
// AUTH_STATE_SECRET is unset.
func randomSecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func initLocalDevAuth(ctx context.Context, cfg *config.Config, deps *Dependencies, log *slog.Logger, authHist, accessHist otelmetric.Float64Histogram, tracer trace.Tracer) error {
	log.Info("Local dev auth: Firebase emulator + mock Strava")

	// Firebase Admin SDK auto-detects FIREBASE_AUTH_EMULATOR_HOST
	authClient, err := newFirebaseAuthClient(ctx, cfg.GCPProjectID)
	if err != nil {
		return err
	}
	log.Info("Firebase Auth emulator connected", "host", os.Getenv("FIREBASE_AUTH_EMULATOR_HOST"))

	// Local dev signs the OAuth state JWT within this single process for one mock
	// round-trip, so a provisioned secret isn't required here — fall back to an
	// ephemeral random one (with a warning) rather than failing the boot. Prod and
	// dev read the mounted INFISICAL_AUTH_STATE_SECRET via the non-local code path.
	stateSecret := os.Getenv("AUTH_STATE_SECRET")
	if stateSecret == "" {
		ephemeral, secretErr := randomSecret(32)
		if secretErr != nil {
			return fmt.Errorf("generate ephemeral AUTH_STATE_SECRET: %w", secretErr)
		}
		stateSecret = ephemeral
		log.Warn("AUTH_STATE_SECRET not set; using an ephemeral per-process secret for local dev " +
			"(in-flight OAuth state won't survive a gateway restart). Set AUTH_STATE_SECRET to silence.")
	}

	// Mock athlete ID — configurable via MOCK_ATHLETE_ID, defaults to
	// defaultMockAthleteID (matches seed data).
	mockAthleteID, err := resolveMockAthleteID()
	if err != nil {
		return fmt.Errorf("invalid MOCK_ATHLETE_ID: %w", err)
	}

	// Mock Strava: redirects through the gateway's own callback URL
	mockStrava := stravaadapter.NewMockOAuthClient(
		cfg.AuthCallbackURL,
		mockAthleteID,
		"Dev",     // first name
		"Athlete", // last name
	)

	// Mock auth store + allowlist checker: always allows, discards token writes
	mockStore := mockadapter.NewAuthStore(log)
	mockAllowlist := mockadapter.NewAllowlistChecker(log)
	// Local development uses the same middleware with an emulator-only custom session.
	authMiddleware, err := middleware.NewAuthMiddleware(authClient, mockStore, log, authHist, accessHist, tracer)
	if err != nil {
		return fmt.Errorf("init local dev auth middleware: %w", err)
	}
	deps.authMiddleware = authMiddleware
	if admissionErr := initAdmission(ctx, cfg.GCPProjectID, deps, authClient, mockadapter.Admitter{}, log, authHist, tracer); admissionErr != nil {
		return admissionErr
	}
	if linkErr := initSignInLink(ctx, cfg, deps, mockadapter.SignInLinkStore{}, mockadapter.NewMailer(log), log); linkErr != nil {
		return linkErr
	}

	handler, err := auth.NewHandler(&auth.HandlerConfig{
		Strava: mockStrava,
		Tokens: mockStore,
		Connections: &mockadapter.ConnectionResolver{Owner: activityconnection.Record{
			SchemaVersion: 1, UID: strconv.FormatInt(mockAthleteID, 10), Provider: activityconnection.Provider,
			Subject: strconv.FormatInt(mockAthleteID, 10), Scopes: []string{}, Status: activityconnection.Active, Provenance: "dev_fixture",
		}},
		Allowlist:   mockAllowlist,
		Firebase:    authClient,
		StateSecret: []byte(stateSecret),
		FrontendURL: cfg.FrontendURL,
		ClientID:    "mock-client-id",
		RedirectURI: cfg.AuthCallbackURL,
		Logger:      log,
	})
	if err != nil {
		return fmt.Errorf("create local dev auth handler: %w", err)
	}
	deps.authHandler = handler

	log.Info("Local dev auth initialized (mock Strava + Firebase emulator)")
	return nil
}

// checkMockAthleteSeedData warns (without failing boot) when MOCK_ATHLETE_ID
// has zero activities in the local database. The check is local-dev-only —
// callers must gate it on cfg.Environment.IsLocal().
//
// A failed query is logged at WARN (the DB might not be reachable yet) but
// boot continues. A zero-row result hints at the seed-data script. Both
// outcomes are recoverable: legitimate use of an empty DB (fresh-DB testing)
// is supported, so this never returns an error.
func checkMockAthleteSeedData(ctx context.Context, repo *postgres.ActivityRepository, log *slog.Logger) {
	mockAthleteID, err := resolveMockAthleteID()
	if err != nil {
		log.Warn("MOCK_ATHLETE_ID sanity check skipped",
			"error", err,
			"hint", "MOCK_ATHLETE_ID must be a base-10 integer")
		return
	}

	userID := strconv.FormatInt(mockAthleteID, 10)
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	count, err := repo.CountUserActivities(checkCtx, userID)
	switch {
	case err != nil:
		log.Warn("MOCK_ATHLETE_ID sanity check failed",
			"error", err,
			"mock_athlete_id", mockAthleteID,
			"hint", "DB may not be reachable yet")
	case count == 0:
		log.Warn("MOCK_ATHLETE_ID has no activities in DB",
			"mock_athlete_id", mockAthleteID,
			"hint", "run `just db-migrate-local` to apply seed data, or set MOCK_ATHLETE_ID to match an existing user_id")
	default:
		log.Debug("MOCK_ATHLETE_ID has activities in DB",
			"mock_athlete_id", mockAthleteID,
			"count", count)
	}
}

// getConnectionString reads PostgreSQL connection string from secret mount.
// In local development, falls back to POSTGRES_CONNECTION_STRING env var.
func getConnectionString(cfg *config.Config) (string, error) {
	// Only allow env var fallback in local development. Cloud Run always sets
	// ENVIRONMENT to "dev" or "prod", so this branch is taken only locally.
	envFallback := ""
	if cfg.Environment.IsLocal() {
		envFallback = "POSTGRES_CONNECTION_STRING"
	}

	conn, err := secrets.LoadFromMount(config.SecretPathPostgresConn, envFallback)
	if err != nil {
		return "", fmt.Errorf("load postgres connection string: %w", err)
	}

	// Deployed connections reach Neon over the public internet, so the server
	// certificate must be verified. Local Postgres runs without TLS.
	if !cfg.Environment.IsLocal() {
		if tlsErr := postgres.RequireVerifiedTLS(conn); tlsErr != nil {
			return "", fmt.Errorf("postgres connection string: %w", tlsErr)
		}
	}
	return conn, nil
}
