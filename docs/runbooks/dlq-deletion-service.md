# Alert: DLQ — Deletion Service has messages

Pub/Sub could not confirm cleanup. Use the original event and publish time
to assess the remaining cleanup window. Inspect without acknowledging:

```bash
gcloud pubsub subscriptions pull desirelines-deletion-service-dlq-monitoring-<env> \
  --project=<project> --limit=5 --format='yaml(message.attributes,message.data)'
```

Check Cloud Logging for the delivery and failing store:

```text
resource.type="cloud_run_revision"
resource.labels.service_name="desirelines-deletion-service"
(severity>=WARNING OR httpRequest.status>=400)
```

Leave messages with missing or conflicting ownership on the DLQ for prompt
owner review. Use the original body and captured binding as evidence. See the
[ownership contract](../guides/deauthorization-cleanup.md#consumer-behavior).

For valid bindings after a store failure, resolve the dependency and follow
[Redriving a DLQ](dlq-redrive.md). The bulk command stops when it encounters
missing or unsupported binding attributes. The consumer checks the body and
registry on delivery. Confirm cleanup across PostgreSQL, BigQuery, Firebase Auth
and Firestore after replay. See [Python readiness failures](python-readiness-failing.md) if
the service is unhealthy.

## Recover an account deletion

This covers two alerts for
[account deletion without a provider](../guides/deauthorization-cleanup.md#account-deletion-without-a-provider):
messages in `desirelines-account-deletion-dlq-monitoring-<env>`, and a request that the
gateway couldn't finish.
The person has already lost access. `users/<uid>` stays in Firestore with `state`
set to `deleting` until cleanup finishes.

After a store failure, resolve it and [redrive](dlq-redrive.md) `account-deletion`. For a
409, look for a provider connection, registry lookup, cleanup receipt or documents under
`users/<uid>/private`, or a row in `activity_connection_generations`. Leave those
for owner review: the grant and the provider's data need the disconnect cleanup first.
Never set `state` by hand to make a message pass.

If the message is gone, or the gateway couldn't finish, find the UID in the gateway log:

```text
resource.type="cloud_run_revision"
resource.labels.service_name="desirelines-api-gateway"
jsonPayload.account_deletion="incomplete"
```

If `users/<uid>` has `state` set to `deleting`, publish `{}` to
`desirelines-account-deletion-<env>` with the version and UID
[attributes](../guides/deauthorization-cleanup.md#account-deletion-without-a-provider).
If the account is still active, nothing happened and the person can try again.
Confirm that `users/<uid>` is gone afterwards.

## Recover a disconnect hold

In [scoped cleanup mode](../guides/deauthorization-cleanup.md#disconnect-hold-preparation),
a failed purge leaves both Firestore claims `disconnected`. Resolve the store
failure and replay the original V2 event with its captured generation. After a
BigQuery timeout, use the job ID from the deletion log to check the outcome.
A lost finalization
response can leave both claims absent. Confirm the purges before closing the alert.

Replay within 14 days of the first BigQuery purge. After that its closed
connection is deleted and a retry fails with `guarded purge requires one exact
connection`. The rows were already purged, so leave the hold for owner review.

Leave conflicting claims or missing replay evidence for owner review. Keep the
hold in place until the consumer can verify successful cleanup.

## Recover a pending cleanup receipt

With the legacy consumer serving in the affected environment, open the
`desirelines-user-configs` Firestore database and inspect
`deauthorization_cleanup_pending`. Each document records
cleanup the consumer already started. Use the document ID as the UID and copy
its `subject` and `generation`. Review the deletion logs and resolve the store
failure. If the original message is still on the DLQ, use the replay above.

If the original message is unrecoverable, confirm the V2 consumer is serving in
the same project and both `provider_accounts/strava:<subject>` and
`users/<uid>/connections/strava` are absent. If the receipt is missing,
malformed, or coexists with either registry document, stop for owner review.

Publish one message to `desirelines_deauth_events` in that project. Use the
[V2 ownership attributes](../guides/deauthorization-cleanup.md), taking the UID,
subject, and generation from the receipt. Add a fresh UUID as `correlation_id`
for log lookup. Replace `123` with the exact, unquoted subject in the message
body. [Publish message with attributes](https://docs.cloud.google.com/pubsub/docs/publisher#use_attributes_to_publish_a_message)

```json
{"object_type":"athlete","aspect_type":"update","owner_id":123}
```

Use the correlation ID to confirm successful cleanup in the deletion service
logs and verify the receipt disappeared. The consumer clears it after success.
Leave a remaining receipt in place and investigate the failure before retrying.
