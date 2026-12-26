# Alerts: Guarded activity rows waiting, or in the DLQ

**Symptom**: The guarded analytics job isn't writing some activity rows to
BigQuery. The waiting alert (HIGH) fires once a row has waited three hours. The
DLQ alert (CRITICAL) fires once the job has moved a row there, which it does when
it rejects a row that is over 10 hours old. Both repeat daily while they're open.

Product reads use PostgreSQL and aren't affected. Rows are lost if they stay in
the queue for 7 days or in the DLQ for 14.

**First place to look**: the job's recent runs, then its logs. A held row logs
`Holding guarded analytics deliveries` with its message ID and the reason. A row
moved to the DLQ also logs `Dead-lettered guarded analytics deliveries` with that
ID; its copy in the DLQ has a new one.

```bash
gcloud run jobs executions list --job=desirelines-guarded-analytics \
  --project=<project> --region=<region> --limit=5
gcloud logging read 'resource.type="cloud_run_job"
  resource.labels.job_name="desirelines-guarded-analytics" severity>=WARNING' \
  --project=<project> --freshness=1d --limit=20
```

**Likely causes** (ranked):

1. `each delivery needs a unique current or newer connection`: the athlete's
   connection is missing, duplicated or older than the row in
   `activities_guarded_connections`. Compare it with the
   [connection registry](../guides/activity-connection-registry.md). If the
   athlete disconnected more than 14 days ago, their connection was deleted on
   schedule. Discard the row; don't restore the connection.
2. `activity ID belongs to another owner`: two athletes claim one activity. Find
   out why before changing either row.
3. `activity payload differs from trusted ownership/event` or
   `invalid trusted activity ownership`: the row was published with the wrong
   owner or an invalid one. Replaying it fails the same way, so fix the publisher
   first.
4. No recent runs: `guarded_analytics_schedule` is unset, or the Cloud Scheduler
   job is paused or failing.
5. `Pub/Sub dead-letter publish returned HTTP 403`: the job can't publish to the
   DLQ. The row is still in the queue and the next run tries again.
6. Every run fails before writing: a BigQuery outage, a missing grant or a table
   schema the image doesn't know. The last traceback says which.

**Quick mitigations**: After fixing the cause, run the job once by hand. Rows
still in the queue are retried for you. For rows in the DLQ, use the
[replay procedure](dlq-redrive.md):

```bash
just dlq-replay activity-rows-guarded dev            # dry run
just dlq-replay activity-rows-guarded dev --execute
```

Replaying is safe for a disconnected athlete: the writer drops rows for a closed
connection, and holds them once that connection has been deleted.
