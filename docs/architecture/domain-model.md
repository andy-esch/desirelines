# Domain Model

A cross-package glossary mapping core concepts to their type names in each package. Use this as a Rosetta Stone when tracing data through the pipeline.

## Data Flow

```
Strava API
  |
  v
dispatcher (Go) ── webhook receipt, activity enrichment
  |
  v  (Pub/Sub: EnrichedEvent as JSON)
stravapipe (Python) ── activity transformation, storage
  |
  v  (PostgreSQL + BigQuery)
apigateway (Go) ── read-only API serving
  |
  v  (JSON/Protobuf over HTTPS)
web (TypeScript) ── dashboard rendering
```

## Core Types by Package

### Activity

The central domain object. Represents one activity. Ingestion currently comes from Strava; persisted activity identity belongs to desirelines.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Strava API response (detailed) | stravapipe | `DetailedStravaActivity` | `packages/stravapipe/src/stravapipe/domain/activity.py` |
| Strava API response (summary) | stravapipe | `SummaryStravaActivity` | `packages/stravapipe/src/stravapipe/domain/activity.py` |
| Normalized for DB write | stravapipe | `StandardActivity` | `packages/stravapipe/src/stravapipe/domain/activity.py` |
| Database table | PostgreSQL | `desirelines.activities` | `schemas/database/migrations/` |
| Persistence compatibility | schemas | Field disposition manifest | `schemas/activities/persisted_activity_contract.json` |
| BigQuery row | dispatcher | `bigquery.cdc.v1.ActivityRow` | `schemas/proto/desirelines/bigquery/cdc/v1/bq_activity_rows.proto` |
| API response (full) | apigateway | `activitiesv1.Activity` | `packages/apigateway/types/generated/activitiesv1/activities.pb.go` |
| API response (list item) | apigateway | `activitiesv1.ActivitySummary` | `packages/apigateway/types/generated/activitiesv1/activities.pb.go` |
| Frontend | web | `Activity` | `packages/web/src/types/generated/activities.ts` |
| Frontend (list item) | web | `ActivitySummary` | `packages/web/src/types/generated/activities.ts` |

No single protobuf is canonical across activity ingestion, both databases, and
read APIs. The webhook protobuf owns event metadata while `raw_activity`
remains Strava JSON; the generated BigQuery protobuf owns the row published to
the CDC topic; and `activities.proto` owns read DTOs. The
[persisted activity compatibility contract](../../schemas/activities/) joins
those boundaries with the detailed and summary Pydantic source models,
PostgreSQL write mapping, live behavior, backfill behavior, and required
historical-data decision.

### Activity Identity

`desirelines.activities.id` is an opaque bigint allocated from a desirelines
identity sequence. API DTOs, route/region foreign keys, tiles, pagination,
app links and the optional annotation `activity_id` reference this internal ID.
`activities.source` identifies the platform the activity was ingested from.
Annotations add `activity_id` on protobuf tag 10. Deprecated tag 6 keeps the
legacy `strava_activity_id` name and external-ID meaning for compatibility;
consumers preserve it without treating it as an internal ID.

`desirelines.activity_external_ids` maps `(source, external_id)` to `activity_id`
and carries the platform owner ID separately. Writers claim this mapping first,
then insert the activity under its allocated ID with `OVERRIDING SYSTEM VALUE`;
V0015 enforces `GENERATED ALWAYS`. Source URLs come from the API's mapped source
link, never from the internal ID. The mapping permits several platform keys
for an activity; cross-source matching/merging remains future work.

`StandardActivity.id`, webhook `object_id`, and BigQuery archive/CDC `id` remain
external Strava IDs. Dispatcher/writer telemetry calls them `external_id`; read
API telemetry uses the internal `activity_id`. Their numeric ranges can overlap,
so resolve through the mapping rather than comparing or guessing the IDs.
`activities.user_id` is the captured app UID; `external_owner_id` is the Strava
subject. Python writers require this trusted pair for every individual SQL
operation and reject conflicting mappings, including routes and region tags.
Provider payloads cannot choose the UID.

Deletion removes the activity and its mappings. Writers check historical global
`(source, external_id)` tombstones plus their exact owner-scoped fence; new
fences retain both ownership identifiers. See the [rollout gates](../guides/activity-ownership-fences.md).
Re-importing a deleted
activity allocates a new internal ID; Neon restore preserves existing identity.

### Webhook Event

Represents a notification from Strava about an activity change.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Proto definition | schemas | `WebhookEvent` | `schemas/proto/desirelines/webhook/v1/webhook.proto` |
| Incoming JSON | dispatcher | `StravaWebhookJSON` | `packages/dispatcher/adapters/proto/webhook_adapter.go` |
| Proto (Go) | dispatcher | `generated.WebhookEvent` | `packages/dispatcher/types/generated/webhook.pb.go` |
| Enriched with raw activity | dispatcher | `generated.EnrichedEvent` | `packages/dispatcher/types/generated/webhook.pb.go` |
| JSON for Pub/Sub | dispatcher | `EnrichedEventJSON` | `packages/dispatcher/adapters/proto/webhook_adapter.go` |
| Proto (Python) | stravapipe | `webhook_pb2.WebhookEvent` | `packages/stravapipe/src/stravapipe/types/generated/webhook_pb2.py` |
| Proto (Python) | stravapipe | `webhook_pb2.EnrichedEvent` | `packages/stravapipe/src/stravapipe/types/generated/webhook_pb2.py` |
| Pub/Sub envelope | stravapipe | `PubSubEnvelope` / `PubSubMessage` | `packages/stravapipe/src/stravapipe/cloudrun/pubsub.py` |

### Sport Configuration

Desirelines owns sport categories (e.g., `cycling`, `running`) and their metric
metadata. The version-2.0 registry maps the `strava.sport_type` vocabulary (e.g.,
`Ride`, `Run`) through each category's `mappings` entry. Source of truth:
`schemas/sports/sport_types.json`. Only Strava is supported; a vocabulary names
the classification field, independently of retrieval service or activity origin.
Stored `sport`/`type` values are unchanged. The public `/v1/sports/config` response
retains version `1.0`, deriving `stravaTypes` and `excludedTypes` from that mapping.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Canonical schema | schemas | JSON file (17 sport categories) | `schemas/sports/sport_types.json` |
| Go config | apigateway | `config.SportConfig` / `config.SportCategory` | `packages/apigateway/config/sport_config.go` |
| Python schema validation | stravapipe | `SportConfigModel` / `SportCategoryModel` | `packages/stravapipe/src/stravapipe/config/sport_config.py` |
| Python runtime | stravapipe | `SportConfig` / `SportCategory` | `packages/stravapipe/src/stravapipe/config/sport_config.py` |
| Frontend (API response) | web | `SportConfig` | `packages/web/src/api/activities.ts` |

### Cumulative Metrics

Year-to-date cumulative metrics per sport (distance, time, elevation, activity count).

| Stage | Package | Type | File |
|-------|---------|------|------|
| Proto definition | schemas | `SportMetrics`, `CumulativeMetricsEntry` | `schemas/proto/desirelines/sports/v1/sports_metrics.proto` |
| Go (proto-generated) | apigateway | `SportMetrics`, `CumulativeMetricsEntry` | `packages/apigateway/types/generated/sports_metrics.pb.go` |
| Go (multi-sport) | apigateway | `AllSportsMetrics` | `packages/apigateway/types/generated/sports_metrics.pb.go` |
| Python (proto-generated) | stravapipe | `sports_metrics_pb2.SportMetrics` | `packages/stravapipe/src/stravapipe/types/generated/sports_metrics_pb2.py` |
| Frontend (proto-generated) | web | `SportMetrics`, `CumulativeMetricsEntry` | `packages/web/src/types/generated/sports_metrics.ts` |
| Frontend (multi-sport) | web | `AllSportsMetrics` | `packages/web/src/types/generated/sports_metrics.ts` |

### Activity Bucket

One aggregated (month × sport × geographic) group with summed measures, backing the
Charts view. Aggregated in SQL by `GET /v1/activities/summary`; demo mode (signed
out, no backend) produces the same shape client-side via `aggregateActivities`.
`geographic` is decided server-side by the full predicate — no `trainer`/`manual`
flag, not a `Virtual%` type, and a stored `activity_routes` row — so a virtual ride
with a fake polyline classifies as indoor/virtual.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Proto definition | schemas | `ActivityBucket`, `AggregateActivitiesResponse` | `schemas/proto/desirelines/activities/v1/activities.proto` |
| Database query | apigateway | `AggregateActivities` (GROUP BY) | `packages/apigateway/adapters/postgres/activities.go` |
| Go (proto-generated) | apigateway | `activitiesv1.ActivityBucket` | `packages/apigateway/types/generated/activitiesv1/activities.pb.go` |
| Frontend (proto-generated) | web | `ActivityBucket` | `packages/web/src/types/generated/activities.ts` |
| Frontend (client aggregation, demo) | web | `aggregateActivities` | `packages/web/src/utils/activityBuckets.ts` |

### Daily Summary

Per-day activity breakdown used for bar charts and calendars.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Proto definition | schemas | `DailyActivity`, `DailySummary` | `schemas/proto/desirelines/sports/v1/sports_metrics.proto` |
| Go (proto-generated) | apigateway | `DailyActivity`, `DailySummary`, `AllSportsDailySummary` | `packages/apigateway/types/generated/sports_metrics.pb.go` |
| Frontend (proto-generated) | web | `DailyActivity`, `DailySummary`, `AllSportsDailySummary` | `packages/web/src/types/generated/sports_metrics.ts` |

### Year Metadata

Per-year summary: available sports, totals, and aggregation version.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Proto definition | schemas | `YearMetadata`, `SportMetadata`, `SportTotals` | `schemas/proto/desirelines/sports/v1/sports_metrics.proto` |
| Go (proto-generated) | apigateway | `YearMetadata`, `SportMetadata`, `SportTotals` | `packages/apigateway/types/generated/sports_metrics.pb.go` |
| Frontend (proto-generated) | web | `YearMetadata`, `SportMetadata`, `SportTotals` | `packages/web/src/types/generated/sports_metrics.ts` |

### User Configuration

User preferences, goals, and annotations. Stored in Firestore.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Proto definition | schemas | `UserConfig`, `Preferences`, `Goal`, `Annotation` | `schemas/proto/desirelines/config/v1/user_config.proto` |
| Go (proto-generated) | apigateway | `UserConfig`, `Preferences`, `Goal`, `Annotation` | `packages/apigateway/types/generated/user_config.pb.go` |
| Frontend (proto-generated) | web | `UserConfig`, `Preferences`, `Goal`, `Annotation` | `packages/web/src/types/generated/user_config.ts` |
| Frontend (service layer) | web | `UserConfigService` | `packages/web/src/services/userConfigService.ts` |
| Frontend (store) | web | `UserConfigProvider`, `ConfigAdapter` | `packages/web/src/contexts/UserConfigProvider.tsx`, `packages/web/src/services/config/` |
| Frontend (section hooks) | web | `usePreferences`, `useGoals`, `useAnnotations` | `packages/web/src/hooks/usePreferences.ts`, `useGoals.ts`, `useAnnotations.ts` |

### Strava Tokens

Per-user OAuth tokens for Strava API access. Stored in Firestore.

| Stage | Package | Type | File |
|-------|---------|------|------|
| Firestore document | shared | `stravatoken.Data` | `packages/shared/stravatoken/types.go` |
| OAuth exchange response | apigateway | `auth.StravaTokenResponse` | `packages/apigateway/internal/auth/types.go` |
| Token refresh | dispatcher | `strava.tokenResponse` (unexported) | `packages/dispatcher/adapters/strava/client.go` |
| Python token set | stravapipe | `StravaTokenSet` | `packages/stravapipe/src/stravapipe/domain/auth.py` |

### Activity Routes

Decoded GPS route geometry (PostGIS `MULTILINESTRING`, so a stopped-and-restarted
activity can be stored as separate legs), served to the slippy map as
Mapbox Vector Tiles (`GET /activities/map/tiles/{z}/{x}/{y}`). Tile bytes come
straight from `ST_AsMVT`, so no Go route type sits in between; the per-activity
attributes the map cross-filters on travel separately as the map dataset
(`GET /activities/map/dataset`).

| Stage | Package | Type | File |
|-------|---------|------|------|
| Database table | PostgreSQL | `desirelines.activity_routes` | `schemas/database/migrations/V0003__add_activity_routes.sql`, `V0009__activity_routes_multilinestring.sql` |
| Tile query | apigateway | `repository.ActivityRepository.GetMapTile` (MVT bytes) | `packages/apigateway/repository/activities.go` |
| Map dataset row | apigateway | `activitiesv1.MapActivity` | `packages/apigateway/types/generated/activitiesv1/activities.pb.go` |
| Frontend | web | `MapActivity` | `packages/web/src/types/generated/activities.ts` |

### Regions & Region Tagging

Geographic context Strava doesn't provide: boundary polygons (US Census CBSA +
county to start; a builtin `earth` global fallback) and a many-to-many tag of which
region(s) each activity crosses. Tagged at ingestion (postgres-writer) via
`ST_Intersects`; virtual/indoor activities are intentionally untagged. Powers the
map's region filter and the densest-region default viewport
(`GET /activities/map/regions`).

| Stage | Package | Type | File |
|-------|---------|------|------|
| Boundary table | PostgreSQL | `desirelines.regions` | `schemas/database/migrations/V0005__add_region_boundaries_and_tags.sql` |
| Tag junction | PostgreSQL | `desirelines.activity_regions` | `schemas/database/migrations/V0005__add_region_boundaries_and_tags.sql` |
| Boundary loader | ops | `load_census_regions.py` | `scripts/ops/regions/` |
| Ingestion tagging | stravapipe | `tag_activity_regions` | `packages/stravapipe/src/stravapipe/adapters/postgres/_repository.py` |
| Go repository | apigateway | `repository.RegionSummary` | `packages/apigateway/repository/types.go` |

## Shared Schemas

### Protobuf Definitions

All proto files live in `schemas/proto/desirelines/` and are the source of truth for cross-package types.

| Proto File | Used By | Purpose |
|------------|---------|---------|
| `webhook/v1/webhook.proto` | dispatcher, stravapipe | Webhook events, enriched events |
| `sports/v1/sports_metrics.proto` | apigateway, web | Metrics, daily summaries, year metadata |
| `activities/v1/activities.proto` | apigateway, web | Activity list/detail API contracts |
| `config/v1/user_config.proto` | apigateway, web | User preferences, goals, annotations |

### JSON Schemas

| File | Used By | Purpose |
|------|---------|---------|
| `schemas/sports/sport_types.json` | apigateway, stravapipe, web (via API) | Canonical sport category registry |

### Shared Go Library

`packages/shared/` provides cross-cutting concerns used by both Go services:

| Package | Purpose |
|---------|---------|
| `gcplog` | Structured logging and standardized HTTP error responses (`APIError`) |
| `stravatoken` | Firestore document schema for Strava OAuth tokens (`Data`) |
| `ratelimit` | Per-IP rate limiting middleware |
| `secrets` | Secret loading from file mounts with env var fallback |
| `otel` | OpenTelemetry setup for GCP |

## Key Naming Differences

| Concept | Database Column | Go Field | Python Field | TypeScript Field |
|---------|----------------|----------|--------------|------------------|
| Activity type (Strava) | `type` | `Type` | `type` | `type` |
| Sport category (app) | `sport` | `Sport` | `sport` | `sport` |
| Start time | `start_date_local` | `StartDateLocal` | `start_date_local` | `startDateLocal` |
| Distance | `distance` (meters) | `DistanceMeters` | `distance` (meters) | `distanceMeters` |
| Moving time | `moving_time` (seconds) | `MovingTimeSeconds` | `moving_time` (seconds) | `movingTimeSeconds` |
| Elevation | `total_elevation_gain` (meters) | `ElevationMeters` | `total_elevation_gain` (meters) | `elevationMeters` |
| Average speed | `average_speed` (m/s) | `AverageSpeedMps` | `average_speed` (m/s) | `averageSpeedMps` |

## Enums

### MetricType

Defines the type of metric being tracked.

| Value | Proto | Go | Python | TypeScript |
|-------|-------|----|--------|------------|
| Distance (meters) | `METRIC_TYPE_DISTANCE_METERS` | `MetricType_METRIC_TYPE_DISTANCE_METERS` | `MetricType.METRIC_TYPE_DISTANCE_METERS` | `MetricType.DISTANCE_METERS` |
| Time (minutes) | `METRIC_TYPE_TIME_MINUTES` | `MetricType_METRIC_TYPE_TIME_MINUTES` | `MetricType.METRIC_TYPE_TIME_MINUTES` | `MetricType.TIME_MINUTES` |
| Elevation (meters) | `METRIC_TYPE_ELEVATION_METERS` | `MetricType_METRIC_TYPE_ELEVATION_METERS` | `MetricType.METRIC_TYPE_ELEVATION_METERS` | `MetricType.ELEVATION_METERS` |
| Activity count | `METRIC_TYPE_ACTIVITIES` | `MetricType_METRIC_TYPE_ACTIVITIES` | `MetricType.METRIC_TYPE_ACTIVITIES` | `MetricType.ACTIVITIES` |

### AspectType (Webhook)

| Value | Proto | Go/Python |
|-------|-------|-----------|
| Create | `ASPECT_TYPE_CREATE` | `AspectType_ASPECT_TYPE_CREATE` |
| Update | `ASPECT_TYPE_UPDATE` | `AspectType_ASPECT_TYPE_UPDATE` |
| Delete | `ASPECT_TYPE_DELETE` | `AspectType_ASPECT_TYPE_DELETE` |

### AnnotationType (User Config)

| Value | Proto | Go/Python | TypeScript |
|-------|-------|-----------|------------|
| Event | `ANNOTATION_TYPE_EVENT` | `AnnotationType_ANNOTATION_TYPE_EVENT` | `AnnotationType.EVENT` |
| Period | `ANNOTATION_TYPE_PERIOD` | `AnnotationType_ANNOTATION_TYPE_PERIOD` | `AnnotationType.PERIOD` |
| Note | `ANNOTATION_TYPE_NOTE` | `AnnotationType_ANNOTATION_TYPE_NOTE` | `AnnotationType.NOTE` |
