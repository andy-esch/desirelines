# Pub/Sub Subscription Architecture

## Overview

Separate Pub/Sub topics deliver activity and deauthorization events to Cloud Run
push subscriptions. BigQuery consumes its CDC topic directly.

## Architecture

```
Strava Webhook → Dispatcher (Cloud Run)
                    │
                    ├── Activity events (create/update/delete)
                    │   → [enrich via Strava API]
                    │   → activity_events topic
                    │   │   └── Push → postgres-writer (Cloud Run) → PostgreSQL
                    │   → activity_rows topic (protobuf CDC row)
                    │       └── BigQuery subscription → activities_live
                    │           (no service — Pub/Sub writes the row itself)
                    │
                    └── Deauth events (user disconnects app)
                        → [confirm the Strava grant was revoked]
                        → deauth_events topic
                            └── Push → deletion-service (Cloud Run)
                                    ├── PostgreSQL (DELETE, CASCADE)
                                    ├── BigQuery (subject-scoped deletes)
                                    └── Firestore (tokens, profile, config, allowlist)
```

The dispatcher fetches the activity for creates and type changes so the writer
gets the full payload, including Strava's granular `sport_type`. Title and privacy
changes and deletes can be published to the writer from the webhook alone. See
the [activity binding](../guides/activity-connection-registry.md#activity-events-and-backfill)
and [deauthorization contract](../guides/deauthorization-cleanup.md).

## Event Delivery Pattern

Push subscriptions deliver PubSub messages to Cloud Run services as **CloudEvents** with:

- Headers: `ce-type`, `ce-id`, `ce-source`, `ce-time`
- Body: PubSub message envelope with base64-encoded data
- Query parameter: `__GCP_CloudEventsMode=CUSTOM_PUBSUB_{topic_id}`

Services parse CloudEvents via `stravapipe.cloudrun.pubsub.parse_pubsub_cloudevent()`.

## Terraform Implementation

The [push subscriptions](../../terraform/modules/desirelines/pubsub_subscriptions.tf)
define OIDC, retry policy, and acknowledgment deadlines for the Cloud Run services.
The [BigQuery export subscription](../../terraform/modules/desirelines/bigquery_subscription.tf)
has its own delivery settings. Subscriptions disable expiration so quiet periods
cannot remove the subscription or its DLQ inspection path.

### Subscriptions

| Subscription | Topic | Target | Purpose |
|-------------|-------|--------|---------|
| `postgres-writer` | `activity_events` | postgres-writer service | Sync activities to PostgreSQL |
| `activities-live-writer` | `activity_rows` | BigQuery `activities_live` | CDC upsert/delete, no subscriber code |
| `deletion-service` | `deauth_events` | deletion-service | Delete user data on deauth |
| `account-deletion` | `account-deletion` | deletion-service (`/account-deletion`) | Delete an account that has no provider |
| `*-dlq-monitoring` | that consumer's own `*-dlq` topic | Pull (manual inspection) | Debug failed messages |

### Dead-letter queues: one per subscription

Each subscription dead-letters to **its own** topic, inspected by its own
`*-dlq-monitoring` pull subscription. A dead-letter topic fans out to every
subscription attached to it, so a shared topic would deliver every service's
failures to every service's inspection subscription — and make the per-service
depth alerts in `alerts.tf` fire on any one service's failure. Attribution
follows the consumer that failed, not the topic it read from, so a topic that
gains a second consumer needs a second DLQ rather than sharing the first's.

## Local Development

The PubSub emulator doesn't send CloudEvent headers. A **CloudEvent Adapter** bridges the gap:

```
PubSub Emulator → CloudEvent Adapter → [adds ce-* headers] → Services
```

See `local-dev/containers/cloudevent-adapter/cloudevent_adapter.py`.

## Related Files

- `terraform/modules/desirelines/cloud_run.tf` - Service definitions
- `terraform/modules/desirelines/main.tf` - Topic definitions
- `packages/stravapipe/src/stravapipe/cloudrun/pubsub.py` - CloudEvent parsing
