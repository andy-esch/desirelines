// Package server provides HTTP server setup, middleware, and response helpers.
//
// Every endpoint is a GET except the POST routes under /v1/identity. Admission reads
// only the verified token. Account deletion and the sign-in link read a small JSON body
// and limit its size themselves, so do the same in any other handler that reads one. Query parameters
// are validated individually with length limits (see pkg/validate).
package server

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/andy-esch/desirelines/packages/apigateway/pkg/cors"
	"github.com/andy-esch/desirelines/packages/shared/gcplog"
	"github.com/andy-esch/desirelines/packages/shared/otel"
	"github.com/andy-esch/desirelines/packages/shared/ratelimit"
	"github.com/go-chi/chi/v5"
	chiMiddleware "github.com/go-chi/chi/v5/middleware"
)

// AuthMiddleware defines the interface for authentication middleware.
type AuthMiddleware interface {
	Middleware(next http.Handler) http.Handler
}

// RouterConfig holds the dependencies needed to configure routes.
type RouterConfig struct {
	CORSHandler    *cors.Handler
	AuthMiddleware AuthMiddleware
	// IdentityMiddleware verifies the login but not app access. It guards only
	// admission, which grants access, and account deletion, which ends it.
	IdentityMiddleware AuthMiddleware
	// ReadinessMiddleware protects the DB-touching /ready endpoint with
	// service-to-service OIDC. It may be nil only in local development/tests.
	ReadinessMiddleware AuthMiddleware
	RateLimiter         *ratelimit.Limiter // per-IP fallback for public/unauthenticated routes
	AuthRateLimiter     *ratelimit.Limiter // stricter per-IP limiter for OAuth state and callback
	IdentityRateLimiter *ratelimit.Limiter // per-login limiter for admission and deletion
	// SignInLinkRateLimiter is separate because anyone can use up a per-IP limit: requests
	// through Firebase Hosting share Google's addresses. People already signed in keep theirs.
	SignInLinkRateLimiter *ratelimit.Limiter
	UserRateLimiter       *ratelimit.Limiter // per-UID limiter on authenticated non-tile routes
	TileRateLimiter       *ratelimit.Limiter // higher-burst per-UID limiter on the MVT tile route
	HTTPMetrics           gcplog.RequestMetrics

	// EnableSyntheticFaults gates the synthetic-fault routes in
	// `internal/synthetic` — when true, `/v1/__synthetic_fault__` is
	// wired for SLO + security-alert rehearsal. Should be FALSE in
	// production: the route literally doesn't appear in the chi route
	// table when this is off. Production callers receive 404 (no
	// route), not 500.
	EnableSyntheticFaults bool
}

// Handlers groups the gateway's feature handlers. The identity routes require
// Admission and IdentityMiddleware. SignInLink, AccountDeletion and SyntheticFault are
// optional.
type Handlers struct {
	Health          HealthHandler
	Sports          SportsHandler
	Auth            AuthHandler
	Activities      ActivitiesHandler
	Admission       AdmissionHandler
	AccountDeletion AccountDeletionHandler
	SignInLink      SignInLinkHandler
	SyntheticFault  SyntheticHandler
}

// HealthHandler serves liveness and readiness probes.
type HealthHandler interface {
	HandleLive(http.ResponseWriter, *http.Request)
	HandleReady(http.ResponseWriter, *http.Request)
}

// SportsHandler serves the public sport configuration.
type SportsHandler interface {
	HandleConfig(http.ResponseWriter, *http.Request)
}

// AuthHandler handles the Strava OAuth flow.
type AuthHandler interface {
	HandleInitiate(http.ResponseWriter, *http.Request)
	HandleInitiateStart(http.ResponseWriter, *http.Request)
	HandleCallback(http.ResponseWriter, *http.Request)
}

// ActivitiesHandler serves authenticated activity and map requests.
type ActivitiesHandler interface {
	HandleMetadata(http.ResponseWriter, *http.Request)
	HandleMetrics(http.ResponseWriter, *http.Request)
	HandleSource(http.ResponseWriter, *http.Request)
	HandleMapTile(http.ResponseWriter, *http.Request)
	HandleMapTileJSON(http.ResponseWriter, *http.Request)
	HandleMapRegions(http.ResponseWriter, *http.Request)
	HandleMapDataset(http.ResponseWriter, *http.Request)
	HandleActivitySummary(http.ResponseWriter, *http.Request)
	HandleListActivities(http.ResponseWriter, *http.Request)
	HandleGetActivity(http.ResponseWriter, *http.Request)
}

// AdmissionHandler admits a verified login.
type AdmissionHandler interface {
	HandleAdmission(http.ResponseWriter, *http.Request)
}

// AccountDeletionHandler accepts deletion requests even after access ends.
type AccountDeletionHandler interface {
	HandleDeletion(http.ResponseWriter, *http.Request)
}

// SignInLinkHandler emails sign-in links to people who have access or an invitation.
type SignInLinkHandler interface {
	HandleSignInLink(http.ResponseWriter, *http.Request)
}

// SyntheticHandler serves the opt-in fault endpoint.
type SyntheticHandler interface {
	Fault(http.ResponseWriter, *http.Request)
}

const (
	admissionPath = "/identity/admission"
	deletionPath  = "/identity/deletion"
)

// HasPerLoginLimit reports whether r targets a route that checks the login first and
// then limits by it: /v1/activities (including MVT tiles), admission and deletion.
// Wired into the root per-IP limiter's Skip hook so shared proxy egress IPs (e.g.
// Firebase Hosting rewrites) cannot throttle across users.
func HasPerLoginLimit(r *http.Request) bool {
	switch r.URL.Path {
	case "/v1/activities", "/v1" + admissionPath, "/v1" + deletionPath:
		return true
	}
	return strings.HasPrefix(r.URL.Path, "/v1/activities/")
}

// NewRouter creates a configured chi router with all routes registered.
//
// The returned router assumes the caller wraps it in otelhttp.NewHandler so
// the OTel-dependent middleware (otel.SpanNameFromChiRoute, otel.StampRequestID)
// has an active server span — without that wrap they silently no-op and traces
// disappear. The wrap lives at the composition root (cmd/apigateway/main.go)
// rather than here because it must sit OUTSIDE http.StripPrefix("/api", ...)
// so otelhttp's WithFilter can match the public path (/api/health, /api/ready)
// before chi sees the stripped path.
func NewRouter(cfg *RouterConfig, handlers *Handlers, logger *slog.Logger) chi.Router {
	r := chi.NewRouter()

	// MIDDLEWARE ORDER CONTRACT. chi runs Use-registered middleware
	// outermost-first, so anything registered *after* the limiter is skipped when
	// the limiter rejects (it writes the 429 and returns without calling next).
	// Three constraints pin this order:
	//
	//  1. CloudRunRealIP must precede the limiter — per-IP buckets key off
	//     r.RemoteAddr and would otherwise share one bucket across callers.
	//  2. SecurityHeaders + CORS must precede the limiter, so a global 429 carries
	//     Access-Control-Allow-Origin and a browser can actually read it (and the
	//     Retry-After the limiter computes). Registered after, the response is
	//     opaque cross-origin and surfaces as a network error instead of a 429.
	//     Neither depends on the client IP, so they sit safely between the two.
	//     This matches the user/tile limiters (scoped inside /v1) and the auth
	//     limiter (inside /auth), all of which already reject inside CORS coverage.
	//  3. The logger/metrics + span-stamp middleware stay *inside* the limiter, so
	//     a 429 short-circuits before them. Deliberate, and the same call the
	//     dispatcher documents at its own r.Use(rateLimiter.Middleware): folding
	//     fast rejects into http/request.duration would drag the latency
	//     distribution toward zero exactly during a flood. Rejections are observable
	//     via desirelines.io/ratelimit/rejected{reason,limiter} instead.
	//
	// Consequence of (2): CORSMiddleware short-circuits OPTIONS preflight, so
	// preflights no longer consume rate-limit tokens. Intended — a preflight does
	// no downstream work, and a rate-limited preflight fails opaquely and takes the
	// real request down with it. Same behavior the tile/auth limiters already have.
	// Outermost: a panic in any middleware above chi's Recoverer (innermost,
	// below) still ends in a structured 500 and a histogram entry.
	r.Use(RecoverOutermost(logger, cfg.HTTPMetrics))
	r.Use(chiMiddleware.RequestID)
	r.Use(gcplog.BridgeRequestID)
	r.Use(gcplog.CloudRunRealIP)
	r.Use(SecurityHeaders)
	r.Use(CORSMiddleware(cfg.CORSHandler))
	if cfg.RateLimiter != nil {
		r.Use(cfg.RateLimiter.Middleware)
	}
	r.Use(gcplog.WithCloudTraceContext)
	r.Use(otel.SpanNameFromChiRoute)
	r.Use(otel.StampRequestID)
	// Stamp X-Trace-Id on every response so the frontend can correlate a
	// browser-side log/error to a Cloud Trace, even on the success path
	// (apierrors only emits trace_id in error response bodies). Exposed
	// cross-origin via CORS Access-Control-Expose-Headers in CORSMiddleware.
	r.Use(otel.TraceIDResponseHeader)
	r.Use(gcplog.HTTPRequestLoggerWithMetrics(logger, cfg.HTTPMetrics))
	r.Use(chiMiddleware.Recoverer)

	// Root-level endpoints (health checks)
	r.Get("/health", handlers.Health.HandleLive)
	if cfg.ReadinessMiddleware != nil {
		// Keep auth failures and dependency results out of intermediary/browser
		// caches. NoCacheHeaders must wrap the OIDC check to cover its 401s.
		r.With(NoCacheHeaders, cfg.ReadinessMiddleware.Middleware).Get("/ready", handlers.Health.HandleReady)
	} else {
		r.Get("/ready", handlers.Health.HandleReady)
	}

	// Keep the two canonical redirects under the global limiter. Charging
	// both to the OAuth bucket would exhaust it on an immediate retry.
	r.Route("/auth", func(r chi.Router) {
		// OAuth redirects carry state and, on completion, a custom token in the
		// URL fragment. Prevent browsers/intermediaries caching any flow response.
		r.Use(NoCacheHeaders)
		r.Get("/strava", handlers.Auth.HandleInitiate)
		if cfg.AuthRateLimiter != nil {
			r = r.With(cfg.AuthRateLimiter.Middleware)
		}
		r.Get("/strava/start", handlers.Auth.HandleInitiateStart)
		r.Get("/callback", handlers.Auth.HandleCallback)
	})

	// Versioned API routes
	r.Route("/v1", func(r chi.Router) {
		// Public endpoints (no auth required)
		r.Get("/sports/config", handlers.Sports.HandleConfig)

		// Nobody is signed in yet, so the per-IP limiter is the only check before the
		// handler. It applies its own limits to each address.
		if handlers.SignInLink != nil {
			r.Group(func(r chi.Router) {
				r.Use(NoCacheHeaders)
				if cfg.SignInLinkRateLimiter != nil {
					r.Use(cfg.SignInLinkRateLimiter.Middleware)
				}
				r.Post("/identity/sign-in-link", handlers.SignInLink.HandleSignInLink)
			})
		}

		// A verified login asks for access here, before AuthMiddleware would let it in.
		// The limiter needs the login, so it runs after the check. A per-IP limiter here
		// would let a stranger block every page load through the shared proxy IPs.
		if cfg.IdentityMiddleware != nil && handlers.Admission != nil {
			r.Group(func(r chi.Router) {
				r.Use(NoCacheHeaders)
				r.Use(cfg.IdentityMiddleware.Middleware)
				if cfg.IdentityRateLimiter != nil {
					r.Use(cfg.IdentityRateLimiter.Middleware)
				}
				r.Post(admissionPath, handlers.Admission.HandleAdmission)
				if handlers.AccountDeletion != nil {
					r.Post(deletionPath, handlers.AccountDeletion.HandleDeletion)
				}
			})
		}

		// Authenticated route group
		r.Group(func(r chi.Router) {
			// no-store must wrap auth so 401/403/503/429 responses are not cacheable;
			// chi executes Use-registered middleware outermost-first.
			r.Use(NoCacheHeaders)
			r.Use(cfg.AuthMiddleware.Middleware)

			// Bursty MVT tile route gets its own higher-burst per-UID limiter
			// outside UserRateLimiter so viewport fan-out doesn't trip the JSON
			// burst cap, while still sitting inside root CORS + NoCacheHeaders.
			if cfg.TileRateLimiter != nil {
				r.With(cfg.TileRateLimiter.Middleware).
					Get("/activities/map/tiles/{z}/{x}/{y}", handlers.Activities.HandleMapTile)
			} else {
				r.Get("/activities/map/tiles/{z}/{x}/{y}", handlers.Activities.HandleMapTile)
			}

			// All other authenticated routes share the per-UID JSON limiter.
			r.Group(func(r chi.Router) {
				if cfg.UserRateLimiter != nil {
					r.Use(cfg.UserRateLimiter.Middleware)
				}

				// Multi-sport endpoints (PostgreSQL backed)
				r.Get("/activities/{year}/metadata", handlers.Activities.HandleMetadata)
				r.Get("/activities/{year}/metrics", handlers.Activities.HandleMetrics)
				r.Get("/activities/{year}/source", handlers.Activities.HandleSource)

				// Map subsystem: per-region viewport summary + TileJSON + dataset.
				r.Get("/activities/map/regions", handlers.Activities.HandleMapRegions)
				r.Get("/activities/map/tiles.json", handlers.Activities.HandleMapTileJSON)
				r.Get("/activities/map/dataset", handlers.Activities.HandleMapDataset)

				// Monthly (month × sport × geographic) aggregate for the charts view.
				// Static segment, so chi matches it ahead of the {id} wildcard below.
				r.Get("/activities/summary", handlers.Activities.HandleActivitySummary)

				// Individual activity endpoints
				// Note: {id} occupies the same path segment as {year} above. Routes stay
				// unambiguous because every {year} route has a sub-path (/metadata,
				// /metrics, /source) and {id} has none; an /activities/{id}/... route
				// would collide with them.
				r.Get("/activities", handlers.Activities.HandleListActivities)
				r.Get("/activities/{id}", handlers.Activities.HandleGetActivity)

				// Synthetic-fault endpoint for SLO alert rehearsal. Conditional
				// registration ensures it doesn't appear in the prod route table
				// at all — see `internal/synthetic/handler.go` for context +
				// removal steps. Auth-gated so random internet callers can't
				// burn the SLO budget; only the developer (logged in) can hit it.
				if cfg.EnableSyntheticFaults && handlers.SyntheticFault != nil {
					r.Get("/__synthetic_fault__", handlers.SyntheticFault.Fault)
				}
			})
		})
	})

	return r
}
