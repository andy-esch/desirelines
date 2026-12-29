# Deauthorization ownership handoff

The [dispatcher](../../packages/dispatcher/adapters/http/handler.go) resolves the
server-owned UID, Strava subject and generation, confirms grant revocation,
[publishes the event](../../packages/dispatcher/adapters/pubsub/publisher.go),
then best-effort deletes the captured owner's tokens. A publish failure retains
tokens so redelivery can confirm and retry.

The ownership binding uses Pub/Sub attributes.

| Pub/Sub attribute | Value |
|---|---|
| `deletion_owner_version` | `2` for new deliveries, `1` for legacy cleanup of unbound accounts |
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
transaction. PostgreSQL, Firebase Auth and Firestore use the UID and BigQuery
uses the Strava subject. Legacy cleanup attempts the remaining stores after a
store failure.
Ownership conflicts stop the attempt. Both can lead to DLQ delivery.

Legacy cleanup deletes the whole account, including its Firebase Auth login.
Strava is the only way to sign in, so the account couldn't be opened again, and
older UIDs are Strava athlete IDs. The login goes before the Firestore step, so
that a failure is retried like any other store's. Terraform sets
`ENABLE_LEGACY_LOGIN_DELETION` together with the role it needs. Scoped cleanup
keeps the login.
Each finished legacy cleanup alerts the operator to
[confirm it in writing](../runbooks/account-deleted.md).

The [BigQuery purge](../../packages/stravapipe/src/stravapipe/application/deletion/bq_user_deletion_service.py)
attempts a subject-scoped delete on `activities_live`. BigQuery blocks it while
CDC streams or unapplied changes remain. Reconnect also requires a fence against
delayed or replayed upserts.
[BigQuery CDC limitations](https://docs.cloud.google.com/bigquery/docs/change-data-capture#limitations)

The [guarded analytics rehearsal](../../scripts/ops/README.md#analytics-shadow-rehearsal)
exercises the generation fence for purge, delayed replay and reconnect.

Desirelines targets cleanup within 48 hours of revocation. See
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

The [legacy PostgreSQL purge](../../schemas/database/migrations/V0023__close_legacy_activity_connection.sql)
closes the captured SQL binding in the same transaction as the UID-wide purge.
An absent binding permits a retry. A different owner or generation returns HTTP
409 before BigQuery or Firestore cleanup. V1 can retry an unbound account but
cannot close a seeded binding. Review conflicts using the [DLQ runbook](../runbooks/dlq-deletion-service.md).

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
the exact [Firestore pair](../../packages/stravapipe/src/stravapipe/adapters/firestore/activity_connection.py)
while it purges that generation in PostgreSQL and guarded BigQuery. One transaction
then releases the hold, deletes the Strava profile and tokens, and clears
activity links from annotations. App admission, notes and preferences survive.
A failed or uncertain downstream purge keeps the hold for retry.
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
- Deploy the [cleanup deadlines](#cleanup-deadlines) and confirm the live values.
- Verify a hosted disconnect, retry and reconnect with a disposable owner.

### Cleanup deadlines

Cleanup runs PostgreSQL, BigQuery and Firestore in sequence, so each outer limit
must be longer than everything inside it:

| Limit | Value | Covers |
| --- | --- | --- |
| [BigQuery submit, then result](../../packages/stravapipe/src/stravapipe/adapters/gcp/guarded_analytics.py) | 20s, then 65s | One purge, including the client library's retries |
| [Cloud Run request](../../terraform/modules/desirelines/cloud_run.tf) | 300s | All stores |
| [Pub/Sub acknowledgment](../../terraform/modules/desirelines/pubsub_subscriptions.tf) | 600s, the maximum | A cold start, then the request |

Measured in December 2026:

- A full cleanup of 1,500 activities took 7 to 9 seconds. All but 0.2 seconds was
  BigQuery. PostgreSQL and Firestore ran locally, so expect them to be slower when
  hosted. Earlier BigQuery purges in dev took up to 27 seconds.
- With BigQuery failing or hanging, a submit gave up within 20 seconds and a result
  wait within 70. Each can run somewhat longer, because an attempt that has already
  started is allowed to finish.
- PostgreSQL connections that got no answer gave up after 130 seconds, and
  Firestore after 60. A store that fails ends the delivery, so these waits don't
  add up.
- Requests to the deployed service that hit a cold start took up to 126 seconds
  and still succeeded. Cloud Run's request timeout didn't cut them off, but
  Pub/Sub's deadline includes that time. Some cold starts failed with a 503 after
  135 to 145 seconds, which uses up one delivery attempt.

Two rare cases have no short limit: a PostgreSQL connection that goes silent after
connecting, and BigQuery accepting a submit whose reply is lost. Cloud Run ends the
request at 300 seconds and Pub/Sub retries it.

Check both live values before activation:

```bash
gcloud run services describe desirelines-deletion-service \
  --project=<project> --region=<region> --format='value(spec.template.spec.timeoutSeconds)'
gcloud pubsub subscriptions describe desirelines-deletion-service-<env> \
  --project=<project> --format='value(ackDeadlineSeconds)'
```

**Retry after an uncertain commit.** A timeout doesn't show whether the store
committed. The hold stays in place and Pub/Sub redelivers:

| Response lost after | The next delivery |
| --- | --- |
| PostgreSQL or BigQuery commits | Purges again, finds nothing left, and finishes |
| Firestore finalization commits | Finds no claim and skips |
| Nothing committed, or the purge is still running | BigQuery may reject the overlap. The delivery fails and a later one finishes |

The hourly analytics job deletes a closed BigQuery connection after 14 days, so
its last recoverable copy is gone within 30. A purge retried after that fails
because the connection is missing, so replay a stuck deletion before then.

A late retry can't affect a reconnected athlete, because the purge requires the
original generation. After five failed deliveries the message moves to the
[deletion DLQ](../runbooks/dlq-deletion-service.md) and the hold stays until it's
replayed.

## Account deletion without a provider

The same consumer deletes an account that has no connected provider. A person who
signed up by email and never connected Strava has no athlete event to trigger the
cleanup above. The gateway publishes the request when that person
[deletes their account](../architecture/authentication.md#account-deletion). Tests on both
sides share a [contract fixture](../../schemas/test-fixtures/account_deletion.json).

| Pub/Sub attribute | Value |
|---|---|
| `account_deletion_version` | `1` |
| `account_deletion_uid` | The app UID |
| `correlation_id` | Optional ID for log lookup |

The body is an empty JSON object.

**These requests have [their own topic](../../terraform/modules/desirelines/account_deletion.tf)**,
delivered to `/account-deletion`. The gateway faces the internet and must never be able
to publish to the deauthorization topic, because the consumer trusts the Strava ownership
in those messages. Each route rejects the other's messages.

**The message grants nothing by itself.** The gateway first removes `allowlist/{uid}`
and sets `users/{uid}.state` to `deleting` in one transaction. Firestore rules refuse
that state at once. The API can still accept the session until its admission cache
expires.

The [consumer](../../packages/stravapipe/src/stravapipe/adapters/firestore/account_deletion.py)
returns HTTP 409 for any other state. It also returns 409 while the account has a
connection, a registry lookup, a cleanup receipt, anything under `users/{uid}/private`,
or a PostgreSQL connection binding, because those need the provider cleanup.

Cleanup stops at the first failure and starts again on redelivery:

1. PostgreSQL rows for the UID.
2. Firestore preferences, in batches, then admission and the claimed invitation.
3. The Firebase Auth login, which ends every session.
4. The `users/{uid}` record. It authorizes each retry, so it goes last.

A message for an account that no longer exists is acknowledged. BigQuery is skipped,
because its rows are keyed by athlete. If the person once connected Strava, disconnecting
already deleted those rows. BigQuery can still recover them for up to 14 days after that.
The final log entry has
`cleanup_scope="account"`, which doesn't send the
[written confirmation alert](../runbooks/account-deleted.md) for Strava disconnects.

To turn this on, deploy with `enable_account_deletion` off first. That creates the queue
and the consumer route. Then set it to true. To roll back, set it to false and wait for
the queue and its dead-letter queue to empty before deploying a deletion service without
the route.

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
provider or an operator. Legacy cleanup removes it with the login. Scoped cleanup
leaves it alone.

### Residual cache serving windows

| Cache | Default TTL | Post-deauth invalidation | Bounded residual window |
|---|---|---|---|
| API gateway allowlist (`API_ALLOWLIST_CACHE_TTL`) | `30s` | Positive-only TTL expiry; `/auth/callback` uncached (`0s`) | `<= 30s` per warm instance after `allowlist/{uid}` delete |
| Dispatcher allowlist (`ALLOWLIST_CACHE_TTL`) | `5m` | Immediate `Invalidate(uid)` on handling instance; TTL on peers | `0s` same instance; `<= 5m` peer warm instances |
| Dispatcher tokens (`TOKEN_CACHE_TTL`) | `5m` | Evicted by `DeleteTokens`; `GetTokens` runs uncached `ValidateOwner` first | `0s` once Firestore registry pair is removed or held |
| Web HTTP & TanStack Query | `no-store` (HTTP); `5m`/`Infinity` (memory) | `Cache-Control: no-store`; `queryClient.clear()` on sign-out; Firestore listeners fail closed on `allowlist/{uid}` delete | `0s` HTTP/CDN; `0s` on sign-out; `< 1s` Firestore rules |

When adding a table, Firestore collection/rule, queue, or cache TTL, update
`deauthorization_store_inventory.json` and run
`just py-test -k deauthorization_inventory_drift`.
