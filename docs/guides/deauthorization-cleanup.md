# Deauthorization ownership handoff

The [dispatcher](../../packages/dispatcher/adapters/http/handler.go) resolves the
server-owned UID, Strava subject and generation, confirms grant revocation,
[publishes the event](../../packages/dispatcher/adapters/pubsub/publisher.go),
then best-effort deletes the captured owner's tokens. A publish failure retains
tokens so redelivery can confirm and retry.

The ownership binding uses Pub/Sub attributes.

| Pub/Sub attribute | Value |
|---|---|
| `deletion_owner_version` | `2` for new deliveries, `1` accepted during rollout |
| `deletion_owner_uid` | Captured app UID; opaque, even when numeric |
| `deletion_owner_provider` | `strava` |
| `deletion_owner_subject` | Captured canonical Strava athlete ID |
| `deletion_owner_generation` | V2 only, from the [verified lookup](activity-connection-registry.md#connection-generation) |

The subject must match the athlete event's `owner_id`. The JSON body retains
provider IDs and the existing envelope. The dispatcher publishes the binding
used for grant confirmation. Publication, consumption and replay share a
[contract fixture](../../schemas/test-fixtures/deletion_ownership.json).

## Trust boundary

[Topic IAM](../../terraform/modules/desirelines/main.tf) grants the dispatcher
publish access. Inherited project grants and replay operators are trusted too.
[Push OIDC](../../terraform/modules/desirelines/pubsub_subscriptions.tf)
authenticates delivery to the [internal Cloud Run service](../../terraform/modules/desirelines/cloud_run.tf).
Publisher identity is outside that OIDC assertion. Review resource and inherited
grants before rollout, including the
[`/ready`-only scheduler grant](../../terraform/modules/desirelines/readiness_probes.tf).

## Consumer behavior

The [deletion consumer](../../packages/stravapipe/src/stravapipe/cloudrun/deletion_service_app.py)
checks ownership before legacy cleanup and again in the Firestore purge
transaction. PostgreSQL and Firestore use the UID and BigQuery uses the Strava
subject. Every legacy store gets a cleanup attempt. Conflicts, invalid bindings
and store failures retry and can reach the DLQ.

The [BigQuery purge](../../packages/stravapipe/src/stravapipe/application/deletion/bq_user_deletion_service.py)
attempts a subject-scoped delete on `activities_live`. BigQuery blocks it while
CDC streams or unapplied changes remain. Reconnect also requires a fence against
delayed or replayed upserts.
[BigQuery CDC limitations](https://docs.cloud.google.com/bigquery/docs/change-data-capture#limitations)

The [guarded analytics rehearsal](../../scripts/ops/README.md#analytics-shadow-rehearsal)
exercises the generation fence for purge, delayed replay and reconnect.

V1 remains usable after registry removal, including when a store fails or an
ACK is lost. Desirelines targets cleanup within 48 hours of revocation. See
[Strava's API Policy §7.4](https://www.strava.com/legal/api_policy).

### BigQuery purge grants

In an environment with an existing dataset grant, stage the table grants on
[`tf-220`](https://github.com/andy-esch/desirelines/tree/tf-220) with
`stage_deletion_service_bigquery_table_grants = true`. Use
`bq get-iam-policy --table PROJECT:desirelines.TABLE` to confirm a direct
`roles/bigquery.dataEditor` grant for the deletion service on `activities_live`.

Keep the flag enabled when upgrading to the module that revokes the dataset
grant. The rollout plan should remove only that grant. Keep the scoped module
pin and flag during application rollbacks. Pinning `tf-220` again restores
dataset-wide access.

After apply, confirm the dataset grant is gone and the direct grant remains.
Before loading the production copy, check as the deletion identity that
`bigquery.tables.updateData` is granted on `activities_live` and absent on the
guarded tables.
[BigQuery table permission check](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/testIamPermissions)

### Generation-aware delivery

On the legacy cleanup path, V2 requires the captured registry pair or a matching
retry receipt. The [Firestore purge](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py)
saves that receipt with registry removal if another store fails. Completion
clears the receipt. A delivery with neither registry record nor a receipt is
acknowledged without writes. The [DLQ replay tool](../../scripts/ops/dlq_replay.py)
preserves the captured binding.

### Disconnect hold preparation

The [deletion service](../../packages/stravapipe/src/stravapipe/config/deletion.py)
defaults `ENABLE_CONNECTION_SCOPED_CLEANUP` to off. Scoped cleanup accepts
only V2 and requires the PostgreSQL writer fence. The consumer holds
the exact [Firestore pair](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py),
purges that generation in PostgreSQL and guarded BigQuery, then releases the
hold and removes the Strava profile and tokens. App admission and preferences
survive. A failed or uncertain downstream purge keeps the hold for retry.
If finalization commits and its response is lost, replay skips a missing claim
or rejects a replacement generation. See the [deletion DLQ runbook](../runbooks/dlq-deletion-service.md#recover-a-disconnect-hold).

Before serving live disconnects with scoped cleanup:

- Meet the [PostgreSQL rollout gates](activity-ownership-fences.md#connection-generation-preparation)
  and drain legacy requests, receipts and V1 deliveries. Rollbacks must retain the
  V2 dispatcher, scoped consumer and writer fence.
- Verify guarded analytics routing and bindings. Check grants for all three purge
  tables as the deletion identity. Scoped `/ready` checks table metadata.
- Resolve Strava-derived data left on legacy surfaces, including the native CDC
  archive. See the [store inventory](#store-queue-and-cache-inventory).
- Align the [Cloud Run response timeout](../../terraform/modules/desirelines/cloud_run.tf)
  and [Pub/Sub ack deadline](../../terraform/modules/desirelines/pubsub_subscriptions.tf)
  with the full cleanup budget. The [BigQuery result wait](../../packages/stravapipe/src/stravapipe/adapters/gcp/guarded_analytics.py)
  alone can exceed the current response deadline. Verify a hosted disconnect,
  retry and reconnect with a disposable owner.

## Deployment and rollback

Verify V2 consumer and replay support in each environment before switching the
dispatcher from V1. Triage unresolved messages and review receipt recovery in
the [deletion DLQ runbook](../runbooks/dlq-deletion-service.md).

While legacy cleanup is active, rollbacks must retain V2 consumption and replay
support after V2 publication starts. Watch for publish failures, consumer
conflicts and errors, and aging messages or pending cleanup receipts. For a live V2 delivery, filter the dispatcher log
on `jsonPayload.deletion_owner_version="2"` and match its `message_id` to the
consumer's `pubsub_message_id`.

Independent enrollment and reconnect depend on the
[scoped cleanup rollout](#disconnect-hold-preparation).

## Store, queue, and cache inventory

[`schemas/activities/deauthorization_store_inventory.json`](../../schemas/activities/deauthorization_store_inventory.json)
is the single source of truth for every PostgreSQL table, BigQuery table,
Firestore collection/rule path, Firebase Auth profile field, Pub/Sub
topic/subscription, and service cache TTL, including each item's deletion mechanism or known gap.
[`test_deauthorization_inventory_drift.py`](../../packages/stravapipe/tests/unit/test_deauthorization_inventory_drift.py)
enforces it in CI against migrations, Terraform, `firestore.rules`, and code.

Strava names and photos are stored only in `users/{uid}/private/profile`. A name
or photo on a Firebase Auth account comes from that account's own sign-in
provider or an operator, so disconnect leaves it alone.

### Residual cache serving windows

| Cache | Default TTL | Post-deauth invalidation | Bounded residual window |
|---|---|---|---|
| API gateway allowlist (`API_ALLOWLIST_CACHE_TTL`) | `30s` | Positive-only TTL expiry; `/auth/callback` uncached (`0s`) | `<= 30s` per warm instance after `allowlist/{uid}` delete |
| Dispatcher allowlist (`ALLOWLIST_CACHE_TTL`) | `5m` | Immediate `Invalidate(uid)` on handling instance; TTL on peers | `0s` same instance; `<= 5m` peer warm instances |
| Dispatcher tokens (`TOKEN_CACHE_TTL`) | `5m` | Evicted by `DeleteTokens`; `GetTokens` runs uncached `ValidateOwner` first | `0s` once Firestore registry pair is removed or held |
| Web HTTP & TanStack Query | `no-store` (HTTP); `5m`/`Infinity` (memory) | `Cache-Control: no-store`; `queryClient.clear()` on sign-out; Firestore listeners fail closed on `allowlist/{uid}` delete | `0s` HTTP/CDN; `0s` on sign-out; `< 1s` Firestore rules |

When adding a table, Firestore collection/rule, queue, or cache TTL, update
`deauthorization_store_inventory.json` and run
`just py-test tests/unit/test_deauthorization_inventory_drift.py`.
