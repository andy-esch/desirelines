# stravapipe

Strava data pipeline: writes activities to PostgreSQL, backfills history, and deletes user data on deauthorization.

## Services

This package provides two Cloud Run services and one Cloud Run job:

| Service | Type | Description | Trigger |
|---------|------|-------------|---------|
| `postgres-writer` | Service | Syncs activities to PostgreSQL | Pub/Sub push (`activity_events`) |
| `deletion-service` | Service | Deletes all user data on Strava deauthorization | Pub/Sub push (`deauth_events`) |
| `backfill` | Job | Backfills historical activities to PG | Manual (`gcloud run jobs execute`) |

See the [deauthorization handoff](../../docs/guides/deauthorization-cleanup.md)
for ownership validation, cleanup and rollback.

## Architecture

```
packages/stravapipe/
├── src/stravapipe/
│   ├── cloudrun/               # Cloud Run entrypoints
│   │   ├── postgres_writer_app.py  # FastAPI service
│   │   ├── deletion_service_app.py # FastAPI service (user data deletion)
│   │   ├── backfill_job.py     # Batch job (runs to completion)
│   │   └── pubsub.py           # CloudEvent parsing
│   ├── application/            # Business logic
│   │   ├── backfill/           # Historical activity backfill
│   │   ├── deletion/           # User data deletion (deauthorization)
│   │   └── postgres_sync/      # PostgreSQL sync services
│   ├── adapters/               # External service clients
│   │   ├── strava/             # Strava API
│   │   ├── firestore/          # Per-user token storage
│   │   ├── gcp/                # BigQuery client (deauthorization deletes)
│   │   ├── postgres/           # Activity repository
│   │   └── proto/              # Protobuf adapters (webhook)
│   ├── domain/                 # Domain models
│   ├── ports/                  # Interfaces the adapters implement
│   ├── shared/                 # Logging, tracing, correlation, response models
│   ├── types/                  # Type definitions
│   │   └── generated/          # Protobuf generated code
│   ├── config/                 # Configuration
│   ├── exceptions.py
│   └── retry.py                # HTTP retry policy
├── tests/
└── Dockerfile                 # Mono-image for all services (CMD overridden per-service)
```

**Type Definitions:** Webhook and sports metrics types are defined in `schemas/proto/` and shared with Go services. Generated code lives in `types/generated/`. See `just proto-gen-backend`.

## Development

```bash
cd packages/stravapipe

# Install dependencies, including the test and lint tools
uv sync --extra dev

just py-test
just py-typecheck
just py-lint
```

### Local with docker-compose

```bash
# Start backend (includes all services + PubSub emulator)
just start-backend

# View logs
just logs postgres-writer
```

### Running the backfill job

The backfill job fetches historical Strava activities and writes them to
PostgreSQL.

```bash
# Cloud Run. "^;^" makes ";" the separator, because the year list has commas.
gcloud run jobs execute desirelines-backfill \
  --project=<project-id> --region=us-central1 \
  --update-env-vars='^;^ATHLETE_ID=12345;BACKFILL_YEARS=2023,2024,2025'

# Local, against a deployed Firestore (the registry and Strava tokens live there)
ATHLETE_ID=12345 BACKFILL_YEARS=2024,2025 \
  GCP_PROJECT_ID=<project-id> FIRESTORE_DATABASE=<database-id> \
  STRAVA_CLIENT_ID=... STRAVA_CLIENT_SECRET=... \
  POSTGRES_CONNECTION_STRING="postgresql://...?application_name=backfill" \
  GOOGLE_APPLICATION_CREDENTIALS=path/to/sa.json \
    uv run python -m stravapipe.cloudrun.backfill_job
```

`BACKFILL_YEARS` defaults to the current year.

## Deployment

```bash
# Build the mono-image
docker build -t stravapipe .

# Run individual services with command overrides
docker run stravapipe uvicorn stravapipe.cloudrun.postgres_writer_app:app --host 0.0.0.0 --port 8080
docker run stravapipe uvicorn stravapipe.cloudrun.deletion_service_app:app --host 0.0.0.0 --port 8080
docker run stravapipe python -m stravapipe.cloudrun.backfill_job
```

See [Docker Guide](../../docs/guides/docker.md) and [Deployment Guide](../../docs/guides/deployment.md).

## Configuration

Each service has its own config class in `config/`:

- `PostgresWriterConfig` - GCP project, PostgreSQL connection string, Firestore database
- `DeletionServiceConfig` - GCP project, PG connection, BigQuery dataset, Firestore database
- `BackfillConfig` - Athlete ID, years, PG connection, Firestore database, Strava client creds

The event-driven services (postgres-writer, deletion-service) load from environment variables with Secret Manager integration. Strava API credentials are **not** needed by these services — the dispatcher enriches events with activity data before publishing to PubSub.

The backfill job loads client credentials from secret mounts. `ATHLETE_ID` stays
a Strava subject; the [registry](../../docs/guides/activity-connection-registry.md)
selects the app UID for token access. In-memory token use rechecks the captured
ownership pair; [refresh writes](src/stravapipe/adapters/firestore/token_store.py)
revalidate that pair and compare `last_refreshed` before committing [rotation](https://developers.strava.com/docs/authentication/);
an ownership or persistence failure aborts remaining work; earlier committed
years remain intact. Optional token
timestamps decode to Go's zero time. The existing named-database configuration
and backfill `roles/datastore.user` permission support these transactions.

[Backfill](src/stravapipe/cloudrun/backfill_job.py) passes the resolved pair to
the activity repository. PostgreSQL stores the app UID as owner and the Strava
subject in the external mapping. Independent enrollment remains disabled.

### PostgreSQL Connection Security

A secret-mounted connection string must set `sslmode=verify-full` or the
service refuses to start; the local `POSTGRES_CONNECTION_STRING` fallback is
not checked. Formats: [database setup guide](../../docs/guides/database-setup.md#5-store-credentials-in-infisical).

### PostgreSQL Connection Pooling

The postgres-writer auto-detects whether to use client-side pooling based on your database provider:

| Provider | Detection | Pooling |
|----------|-----------|---------|
| Neon (pooled) | `-pooler` in hostname | None (NullPool) |
| Neon (direct) | No `-pooler` | Client-side (QueuePool) |
| Self-hosted + PgBouncer | Manual config | None (NullPool) |
| Self-hosted direct | Manual config | Client-side (QueuePool) |

**Environment variables** (all optional):

```bash
# Strategy: "auto" (default), "external", or "internal"
POSTGRES_POOL_STRATEGY=auto

# Only used when strategy=internal:
POSTGRES_POOL_SIZE=2        # Base connections per instance
POSTGRES_MAX_OVERFLOW=3     # Burst capacity (5 total max)
```

**When to override:**

- Switching from Neon to Cloud SQL? Set `POSTGRES_POOL_STRATEGY=internal`
- Using PgBouncer in front of self-hosted? Set `POSTGRES_POOL_STRATEGY=external`

The PostgreSQL writer resolves the event's Strava subject through the server-owned
connection registry. Backfill captures the same UID/subject pair, revalidates it
before each batch, and aborts on ownership failure. PostgreSQL stores the
app UID; BigQuery retains the source athlete ID. See the
[ownership rollout gates](../../docs/guides/activity-ownership-fences.md) before
deploying these changes: DELETEs retry until the separate fence activation.
