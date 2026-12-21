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
checks ownership before cleanup and again in the Firestore purge transaction.
PostgreSQL and Firestore use the UID. BigQuery uses the Strava subject. Every
store gets a cleanup attempt. Conflicts, invalid bindings and store failures
retry and can reach the DLQ.

The [BigQuery purge](../../packages/stravapipe/src/stravapipe/application/deletion/bq_user_deletion_service.py)
attempts subject-scoped deletes on `activities`, `activities_staging`, and
`activities_live`. BigQuery blocks the delete on `activities_live` while CDC
streams or unapplied changes remain. Reconnect also requires a fence against
delayed or replayed upserts.
[BigQuery CDC limitations](https://docs.cloud.google.com/bigquery/docs/change-data-capture#limitations)

V1 remains usable after registry removal, including when a store fails or an
ACK is lost. Desirelines targets cleanup within 48 hours of revocation. See
[Strava's API Policy §7.4](https://www.strava.com/legal/api_policy).

### BigQuery purge grants

In an environment with an existing dataset grant, stage the table grants on
[`tf-220`](https://github.com/andy-esch/desirelines/tree/tf-220) with
`stage_deletion_service_bigquery_table_grants = true`. Use
`bq get-iam-policy --table PROJECT:desirelines.TABLE` to confirm a direct
`roles/bigquery.dataEditor` grant for the deletion service on each purge table.

Keep the flag enabled when upgrading to the module that revokes the dataset
grant. The rollout plan should remove only that grant. Keep the scoped module
pin and flag during application rollbacks. Pinning `tf-220` again restores
dataset-wide access.

After apply, confirm the dataset grant is gone and the direct grants remain.
Before loading the production copy, check as the deletion identity that
`bigquery.tables.updateData` is granted on the purge tables and absent on the
guarded tables.
[BigQuery table permission check](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/testIamPermissions)

The [guarded purge](../../packages/stravapipe/src/stravapipe/adapters/gcp/guarded_analytics.py)
closes an exact generation and deletes its analytics rows and ordering keys
in one transaction. The [dev rehearsal](../../scripts/ops/README.md#analytics-shadow-rehearsal)
exercises it. Production activation requires connecting it to V2 cleanup and
handling the frozen native table and retained copies.

### Generation-aware delivery

V2 requires a complete registry pair with the captured generation or a matching
retry receipt. The [Firestore purge](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py)
saves that receipt with registry removal if another store fails. Completion
clears the receipt. A delivery with neither registry record nor a receipt is
acknowledged without writes. The [DLQ replay tool](../../scripts/ops/dlq_replay.py)
preserves the captured binding.

### Disconnect hold preparation

The [staged hold](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py)
marks both registry records `disconnected` in place after confirmed revocation.
Their generation and claim keys stay reserved through cleanup. The current
consumer retries deliveries targeting a held pair. A legacy receipt must finish
through the existing flow before hold-based cleanup can start.

The [cross-store test](../../packages/stravapipe/tests/firestore/test_registry_deletion.py)
rehearses SQL rollback and retry after commit. Wiring the hold into live
deauthorization requires the [PostgreSQL rollout gates](activity-ownership-fences.md#connection-generation-preparation)
and a finalizer that releases only the same-generation pair after all required
stores confirm cleanup.

## Deployment and rollback

Verify V2 consumer and replay support in each environment before switching the
dispatcher from V1. Triage unresolved messages and review receipt recovery in
the [deletion DLQ runbook](../runbooks/dlq-deletion-service.md).

After V2 publication starts, any rollback must retain support for V2 deliveries
on the source subscription and DLQ, even if the dispatcher returns to V1.
Watch for publish failures, consumer conflicts and errors, and aging messages
or pending cleanup receipts. For a live V2 delivery, filter the dispatcher log
on `jsonPayload.deletion_owner_version="2"` and match its `message_id` to the
consumer's `pubsub_message_id`.

Strava deauthorization still triggers full-account cleanup. Before enabling
independent enrollment or reconnect, gate claims on pending cleanup, fence
cross-store mutations, and drain older deliveries and workers.
