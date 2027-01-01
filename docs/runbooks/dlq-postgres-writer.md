# Alert: DLQ — PostgreSQL Writer has messages

**Symptom**: the postgres-writer dead-letter queue has ≥1 message. Activities
are failing to write to Postgres and have exhausted their delivery retries.
Fires as CRITICAL to email + Slack.

**Store divergence**: while this DLQ has traffic, PostgreSQL — the source of
truth — is missing events that reached BigQuery, so BigQuery is temporarily
ahead. Unlike the activity-rows (BigQuery CDC) DLQ, this **is**
product-affecting: reads come from PostgreSQL. Repair PG and reconcile via the backfill job. See
[PostgreSQL ↔ BigQuery Consistency](../architecture/postgres-bigquery-consistency.md).

**First place to look**:

- Inspect the message and original publish time without acknowledging it:

  ```bash
  gcloud pubsub subscriptions pull desirelines-postgres-writer-dlq-monitoring-<env> \
    --project=<project> --limit=5 \
    --format='yaml(message.attributes,message.data)'
  ```

  Use the source publish time to find the failure in the writer logs. See
  [DLQ diagnostics](dlq-redrive.md#before-you-replay).

- Or Console → Pub/Sub → Subscriptions →
  `desirelines-postgres-writer-dlq-monitoring-<env>` → **View messages**.
- Cloud Logging filter:

  ```
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-postgres-writer"
  severity>=ERROR
  ```

**Likely causes** (ranked):

1. Neon unavailable or compute suspended — connection refused / timeout.
2. Schema mismatch after a migration that the writer hasn't caught up to.
3. Connection pool exhaustion under load — see `postgres-pool-exhaustion.md`.
4. Constraint violation (NOT NULL, FK) from an unexpected payload shape.
5. Activity ownership mismatch: the athlete now belongs to another UID, or the
   [connection registry](../guides/activity-connection-registry.md#activity-events-and-backfill)
   pair is inconsistent. An event from a connection that has ended doesn't land
   here; the writer drops it and counts `stale_connection_dropped`.

**Quick mitigations**:

- Check Neon first: is the compute suspended or the project over quota?
- Read one DLQ message; the failure shape in the service logs (schema vs
  connection vs constraint vs ownership) tells you which of the causes above applies.
- If it was a transient Neon outage, messages replay cleanly once it recovers.

**If still stuck**: check `postgres-query-latency.md` (slow queries hold
connections and cause write timeouts) and `slo-2-webhook-ingest-success.md` —
SLO 2 measures exactly this DLQ, so it is probably burning too.

**Redrive**: once the writer is healthy, replay with `just dlq-replay
postgres-writer <env>` (dry run) then `--execute`. See
[Redriving a DLQ](dlq-redrive.md).
