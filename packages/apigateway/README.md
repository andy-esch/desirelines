# API Gateway (Go)

REST API serving activity data from PostgreSQL to the web frontend.

## Quick Start

```bash
# Run tests
go test ./...

# Run locally (requires POSTGRES_CONNECTION_STRING with application_name parameter)
# Example: postgresql://user:pass@localhost:5432/dbname?application_name=apigateway
export POSTGRES_CONNECTION_STRING="postgresql://..."
export ALLOWED_ORIGINS="http://localhost:3000"
export GCP_PROJECT_ID="your-project-id"  # or GOOGLE_CLOUD_PROJECT
export FRONTEND_URL="http://localhost:3000"
export AUTH_CALLBACK_URL="http://localhost:8084/api/auth/callback"
export FIREBASE_AUTH_EMULATOR_HOST="localhost:9099"  # required: boot fails without auth
go run ./cmd/apigateway

# Build
go build ./cmd/apigateway
```

## API Endpoints

See [`openapi.yaml`](./openapi.yaml) for the full API specification — endpoints, query parameters, request/response schemas, and status codes. This is the canonical contract, validated in CI.

All documented operations can return a `429` JSON error with `Retry-After` in
seconds. OAuth state issuance and callback have a stricter rate limiter. Vector tiles
use a dedicated limiter. Deployed `/ready` probes require a Google-signed ID
token for the configured service-account subject and audience; Firebase ID
tokens do not authorize this probe. Local development omits readiness
authentication. `/health` and `/v1/sports/config` remain public.
Authenticated routes check [session admission](../../docs/architecture/authentication.md#session-admission).
Denial returns `403` and an unavailable authorization lookup returns `503`.

### OpenAPI validation

From the repository root, run the same check used by CI:

```bash
just openapi-lint --format=github-actions
```

The recommended Redocly rules remain enabled. The root
[`.redocly.lint-ignore.yaml`](../../.redocly.lint-ignore.yaml) contains
[location-specific exceptions](https://redocly.com/docs/cli/commands/lint#generate-ignore-file)
for three OAuth operations whose normal success response is a browser redirect,
the actual localhost development server, and missing license metadata while the
repository/API has no declared license. Revisit the license exception when that
policy is decided. Keep exceptions tied to these locations and reasons; fix
inaccurate response/security definitions directly.

`just go-test` also checks the spec against the code. `TestRoutesMatchOpenAPISpec`
compares documented paths and methods with the router. `TestOpenAPISchemaFieldsMatchProtoJSON`
compares each protobuf-backed response schema with the message's protojson field
names in both directions, and rejects a proto3 `optional` field listed as
`required`. Adding a field to a response message therefore means documenting it
in `openapi.yaml` too.

## Architecture

This package follows **hexagonal architecture** (ports and adapters pattern):

```
packages/apigateway/
├── cmd/apigateway/
│   └── main.go              # Composition root - wires all dependencies
├── internal/                # Application layer (not importable externally)
│   ├── activities/
│   │   └── handler.go       # Activity endpoints (/activities/*)
│   ├── auth/
│   │   ├── handler.go       # Strava OAuth endpoints (/auth/strava[/start], /auth/callback)
│   │   ├── state.go         # CSRF state token (JWT) generation/validation
│   │   ├── session.go       # Admission policy for verified Firebase sessions
│   │   ├── interfaces.go    # Port interfaces (StravaOAuthClient, TokenStore, etc.)
│   │   └── types.go         # OAuth data types (token response, athlete profile)
│   ├── health/
│   │   └── handler.go       # Health check endpoint
│   ├── sports/
│   │   └── handler.go       # Sport config endpoint
│   └── server/
│       ├── router.go        # Route registration with chi
│       ├── middleware.go     # CORS middleware
│       └── response.go      # JSON response helpers
├── pkg/                     # Shared utilities (importable)
│   ├── validate/            # Date, year, input validation
│   └── cors/                # CORS origin handling
├── repository/              # Domain interfaces (ports)
│   ├── activities.go        # ActivityRepository interface
│   └── types.go             # Domain types (Activity, SportMetrics, etc.)
├── adapters/                # Infrastructure implementations (adapters)
│   ├── postgres/
│   │   ├── activities.go    # PostgreSQL repository implementation
│   │   └── pool.go          # Connection pool management
│   ├── strava/
│   │   └── oauth.go         # Strava OAuth token exchange client
│   └── firestore/
│       └── auth_store.go    # Firestore allowlist + token/profile storage
├── middleware/
│   └── auth.go              # Firebase JWT verification
├── config/
│   ├── sport_config.go      # Sport category mappings
│   └── sport_types.json     # Embedded sport configuration
├── handler_test.go          # Integration tests
└── README.md
```

### Hexagonal Architecture Overview

```
                    ┌─────────────────────────────────────┐
                    │           main.go                   │
                    │      (Composition Root)             │
                    │  Creates and wires all dependencies │
                    └─────────────────┬───────────────────┘
                                      │
         ┌────────────────────────────┼────────────────────────────┐
         │                            │                            │
         ▼                            ▼                            ▼
┌─────────────────┐      ┌─────────────────────┐      ┌─────────────────┐
│ internal/health │      │ internal/activities │      │ internal/sports │
│    Handler      │      │      Handler        │      │    Handler      │
└────────┬────────┘      └──────────┬──────────┘      └─────────────────┘
         │                          │
         │                          ▼
         │               ┌─────────────────────┐
         │               │ repository.Activity │  ◄── Port (interface)
         │               │     Repository      │
         │               └──────────┬──────────┘
         │                          │
         │                          ▼
         │               ┌─────────────────────┐
         └──────────────►│ adapters/postgres   │  ◄── Adapter (implementation)
                         │ ActivityRepository  │
                         └─────────────────────┘
```

### Key Directories

**`cmd/apigateway/main.go`** - Composition root

- Creates all dependencies (config, auth, database pool)
- Wires handlers with their dependencies
- Builds and starts the HTTP server
- Single place where all wiring happens

**`internal/`** - Feature-based HTTP handlers

- Each feature (health, sports, activities) has its own package
- Handlers receive dependencies via constructor injection
- `server/` contains shared HTTP utilities (router, middleware, response helpers)

**`pkg/validate/`** - Shared validation

- Reusable validation functions (year, date, date range)
- Can be imported by any package

**`repository/`** - Domain interfaces (ports)

- `activities.go` - Interface defining all data operations
- `types.go` - Domain types (Activity, SportMetrics, etc.)
- Add new query methods here first

**`adapters/postgres/`** - PostgreSQL implementation (adapter)

- Implements `repository.ActivityRepository`
- All SQL queries live here

**`adapters/strava/`** - Strava API adapter

- `OAuthClient` implements `auth.StravaOAuthClient` for token exchange
- HTTP client with 10s timeout, response body limited to 64KB

**`adapters/firestore/`** - Firestore adapter

- `AuthStore` checks session admission, resolves provider ownership and implements `auth.TokenStore`
- `InvitationStore` issues, revokes and claims invitations
- Atomic writes via Firestore transactions (tokens + profile succeed or fail together)

### Adding a New Endpoint

1. **Define types** in `repository/types.go` (if needed)
2. **Add interface method** to `repository/activities.go`
3. **Implement query** in `adapters/postgres/activities.go`
4. **Create/update handler** in appropriate `internal/*/handler.go`
5. **Register route** in `internal/server/router.go`
6. **Wire in main.go** if new handler package
7. **Add tests** in `handler_test.go`
8. **Update `openapi.yaml`** with the new endpoint

## Environment Variables

```bash
# Server
PORT=8080                          # HTTP port (default: 8080)

# Database (required)
# Local development:
POSTGRES_CONNECTION_STRING=postgresql://user:pass@host:port/db?application_name=apigateway
# Cloud Run (uses secret mount):
# /etc/secrets/INFISICAL_POSTGRES_CONN_APIGATEWAY/value
# Note: Connection string MUST include application_name parameter for observability
# Note: Outside local it MUST also set sslmode=verify-full (see docs/guides/database-setup.md)

# Database pool tuning (optional - sensible defaults for Cloud Run + Neon)
# DB_POOL_MAX_CONNS=5                # Maximum connections (default: 5)
# DB_POOL_MIN_CONNS=0                # Minimum connections to maintain (default: 0)
# DB_POOL_MAX_CONN_LIFETIME_MINUTES=30  # Connection refresh interval (default: 30)
# DB_POOL_MAX_CONN_IDLE_MINUTES=5    # Idle connection timeout (default: 5)
# DB_POOL_HEALTH_CHECK_MINUTES=1     # Health check interval (default: 1)
# DB_SLOW_QUERY_THRESHOLD_MS=500     # WARN log threshold for slow queries (default: 500, 0 disables)

# Authentication (Firebase)
GCP_PROJECT_ID=your-project-id     # Google Cloud project ID (or GOOGLE_CLOUD_PROJECT)
# Required for local development (boot fails without it), the Firebase emulator:
FIREBASE_AUTH_EMULATOR_HOST=localhost:9099

# Operational readiness
ENVIRONMENT=local                 # local (the default, except on Cloud Run), dev, or prod
# Required in dev/prod; omitted in local development:
# READINESS_AUDIENCE=https://desirelines.andyes.ch/api/ready  # Exact OIDC aud claim
# READINESS_CALLER_SUBJECT=123456789012345678901  # Service account's immutable numeric ID
# READINESS_TIMEOUT=10             # Per-attempt DB timeout in seconds (default: 10)

# Strava OAuth (required for /auth/* endpoints)
# Cloud Run: loaded from Infisical secret mounts
# Local development: set as environment variables
STRAVA_CLIENT_ID=your-strava-client-id
STRAVA_CLIENT_SECRET=your-strava-client-secret
AUTH_STATE_SECRET=your-32-byte-secret       # HMAC key for CSRF state tokens
FRONTEND_URL=https://app.example.com        # Where to redirect after OAuth
AUTH_CALLBACK_URL=https://api.example.com/auth/callback  # Strava redirect_uri

# Sign-in email (optional; the endpoint is off without a sender)
# Local development always prints the email to the log instead.
# SIGN_IN_EMAIL_FROM="Desirelines <signin@mail.example.com>"
# SMTP_ADDRESS=smtp.example.com:465  # TLS from the first byte
# SMTP_USERNAME=user
# Password: /etc/secrets/INFISICAL_SMTP_PASSWORD/value

# CORS
ALLOWED_ORIGINS=http://localhost:3000,https://app.example.com  # Comma-separated origins
```

## Testing

```bash
# All tests
go test ./...

# With coverage
go test ./... -cover
```

### Test Structure

- **Integration tests** (`handler_test.go`): Test full HTTP request/response flow with mocked repository
  - Uses `mockActivityRepository` to simulate database responses
  - Tests route registration, validation, error handling, CORS
- **Validation tests** (`handler_test.go`): Test `pkg/validate` functions directly
- **Database tests** (`adapters/postgres/*_test.go`): Test PostgreSQL queries

## Deployment

### Build and Publish

```bash
# Build and publish all images
just build-publish
```

### Deploy to Cloud Run

Deploy by merging to main (triggers CI → deploy repo), or manually from the `desirelines-deploy` repo.

### Liveness and readiness

Cloud Run uses `/health` for process liveness. It does not probe the database:

```json
{
  "status": "healthy"
}
```

The authenticated deployed `/ready` probe checks database connectivity. A healthy
response includes `"database": "healthy"`; a failed check returns `503` with
`"status": "unhealthy"` and `"database": "unhealthy"`. See the
[readiness runbook](../../docs/runbooks/apigateway-readiness-failing.md) for
operational checks. Local development omits the probe's OIDC authentication.

## Protobuf Types

API response types are generated from `schemas/proto/`:

```
types/generated/
├── sports_metrics.pb.go  # SportMetrics, CumulativeMetricsEntry
└── user_config.pb.go     # UserConfig, Goal, Annotation
```

Run `just proto-gen-backend` to regenerate. See [`schemas/proto/README.md`](../../schemas/proto/README.md).

## Package Documentation

Each package has GoDoc documentation viewable via `go doc`:

| Package | Description |
|---------|-------------|
| [internal/auth](./internal/auth/) | Strava OAuth2 flow (initiate, callback, state tokens) |
| [pkg/validate](./pkg/validate/) | Input validation (dates, years, sports, cursors) |
| [pkg/cors](./pkg/cors/) | CORS origin handling |
| [middleware](./middleware/) | Firebase JWT authentication |
| [internal/invitation](./internal/invitation/) | Invitation rules and the email admission endpoint |
| [internal/accountdeletion](./internal/accountdeletion/) | Account deletion rules and endpoint |
| [internal/signinlink](./internal/signinlink/) | [Sign-in email](../../docs/architecture/authentication.md#sign-in-email): who gets one, its text and the endpoint |
| [cmd/identity-invite](./cmd/identity-invite/) | Owner command to invite people by email |
| [config](./config/) | Sport category configuration |
| [repository](./repository/) | Domain interfaces (ActivityRepository) |
| [adapters/strava](./adapters/strava/) | Strava API OAuth client |
| [adapters/firebase](./adapters/firebase/) | Firebase login lookup for the admission check, and sign-in links |
| [adapters/smtp](./adapters/smtp/) | Sends email through a mail provider |
| [adapters/firestore](./adapters/firestore/) | Session admission, invitations, sign-in email limits, account deletion, ownership and credential storage |
| [adapters/pubsub](./adapters/pubsub/) | Account deletion requests to the deletion service |

Logging uses the shared [gcplog](../shared/gcplog/) package.

## Related Documentation

- [Frontend API Client](../web/src/api/README.md) - TypeScript client error handling patterns
- [Deployment Guide](../../docs/guides/deployment.md)
- [Docker Guide](../../docs/guides/docker.md)
