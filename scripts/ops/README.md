# Ops Scripts

Operational scripts for setup, deployment, data management, and webhook administration.

## Subdirectories

| Directory | Purpose |
|-----------|---------|
| [`setup/`](setup/README.md) | Environment bootstrapping (local dev, cloud projects) |
| [`deploy/`](deploy/README.md) | Deployment scripts (web frontend, Docker images) |
| [`regions/`](regions/README.md) | Region boundary reference-data loader (Census) |
| [`routes/`](routes/README.md) | Temporary read-only route-geometry diagnostics |

## Scripts

| Script | Purpose |
|--------|---------|
| `webhook-management.sh` | Manage Strava webhook subscriptions (create, view, delete) |
| `dlq-replay.sh` / `dlq_replay.py` | Replay JSON or BINARY dead-lettered messages onto their source topic |
| `email_bot_check.py` | Show or change the [bot check on emailed sign-in links](../../docs/guides/operations.md#change-the-email-bot-check) |
| `count-unstamped-goals.py` | Read-only: count stored goal sections without the canonical-units stamp (`storageVersion: 2`) |
| `bola_smoke.py` | Dev-only two-identity live BOLA smoke runner (numeric + independent `dev_fixture` + empty + unallowlisted UIDs, decoded MVT tiles, deterministic cleanup) |
| `_gcp_env.sh` | Sourced helper: environment/project guards and destructive-action confirmation |

The webhook and DLQ scripts are invoked via just: `just webhook <action> <env>` and
`just dlq-replay <service> <env> [--execute]`. See the
[Strava Webhook Guide](../../docs/guides/strava-webhook.md) and
[Redriving a DLQ](../../docs/runbooks/dlq-redrive.md).

`count-unstamped-goals.py` runs directly, with your gcloud login:
`python3 scripts/ops/count-unstamped-goals.py --env prod`. It exits 1 and lists each
section still in display units, or exits 0 when there are none. The web app's goal-unit
migration was retired once the count reached zero, and the app now reads every account
section as canonical, so a non-zero count means something wrote an unstamped section.

## Analytics shadow rehearsal

Run `just bq-shadow-rehearse` with the repo-pinned `uv`, Go, a gcloud login and
Application Default Credentials for BigQuery and Pub/Sub in `desirelines-dev`.
The [rehearsal](analytics_shadow/rehearse.py) creates and removes scratch resources.
It verifies a synthetic copy, replaces the scratch `activities_live` table with
a view and checks stale writes, edits, deletes, replay, purge and reconnect
through it. The view exposes nullable `id`. Check the key and clustering on
`activities_guarded`. The script reports BigQuery job IDs, bytes billed and elapsed time.

On staged dev resources, use `just bq-guarded-dev-rehearse` as the developer
configured in the [writer module](../../terraform/modules/desirelines/bigquery_guarded_writer.tf).
The rehearsal impersonates the scoped writer, cleans up fixture rows, and
leaves unrelated deliveries unacknowledged. Run one rehearsal at a time. After
an interruption, use its fixture and job IDs to locate residual rows or deliveries.

### On-demand dev job

With the module and matching pipeline image deployed, run one execution at a
time. Keep the staged rehearsal idle because it shares the queue.

```sh
gcloud run jobs execute desirelines-guarded-analytics \
  --project=desirelines-dev --region=us-central1 --wait
```

The job drains the guarded queue and acknowledges each batch after BigQuery
commits. If BigQuery rejects a batch, the job writes each activity separately, so
only the bad rows are held. A run that holds rows exits with an error. Held rows
are retried by later runs and then dead-lettered; see the
[runbook](../../docs/runbooks/guarded-activity-rows.md). If ACK fails after commit, use the logged BigQuery job ID to verify
the write before retrying.

### Staging the production job

Pin the released module with `enable_guarded_analytics_staging` enabled.
Confirm the dispatcher service account has `roles/pubsub.publisher` on the
guarded topic before switching routes.

```sh
gcloud pubsub topics get-iam-policy desirelines-activity-rows-guarded-prod \
  --project=desirelines-prod
```

Rehearse the job in dev and promote its pipeline image before enabling
`enable_guarded_analytics_prod_job`.
Use the [deployment readback](../../docs/guides/deployment.md#verify-deployment)
to verify its digest, readiness and guarded writer identity. Confirm zero
executions, an idle guarded queue, and native CDC delivery to `activities_live`.

The job runs on demand until `guarded_analytics_schedule` is set. Use an hourly
schedule such as `"20 * * * *"`: the dead-letter limit assumes one run an hour.

Keep the prod job idle until the cutover review verifies connection bindings,
accounts for pending deliveries and holds, and passes the cutover gate below.

## Rehearse the dispatcher route in dev

Deploy the default native route first to stage the guarded publisher grant.
Verify the grant, pull subscription and existing protobuf encoding before
setting `route_activity_rows_to_guarded = true` in dev. With publishing off,
verify the dispatcher revision serving all traffic targets the guarded topic.

For a delivery rehearsal, start on the native route with publishing enabled.
Use a dev webhook fixture with an active
[connection binding](../../docs/guides/activity-connection-registry.md#activity-events-and-backfill).
Create separate capture subscriptions on both topics before switching. Verify
the fixture's publication and binding on the guarded topic. Keep publishing
and both captures active while restoring native routing and draining in-flight
guarded requests. Reconcile guarded deliveries and restore the prior publishing
setting.

## Analytics cutover gate

Drain and detach direct BigQuery subscriptions for the source and copy. Keep
writers paused, including on-demand job executions. Set
`@@max_staleness_override = INTERVAL 7 DAY` in the BigQuery
script that copies the applied rows with `INSERT ... SELECT`. Then run
`just bq-guarded-cutover-check evidence.json prod`. The copy must match both
the applied and fresh source reads. For the live dataset, the check also
compares the installed seed and captured owners with the sealed Firestore
registry and checks that every copied subject has a binding. Captured
activities already in the copy must have matching subjects. Keep the evidence
JSON in a protected local file. The check needs Firestore, Pub/Sub and BigQuery
read access and permission to run BigQuery jobs.

| Field | Required evidence |
| --- | --- |
| `capture_start`, `capture_end` | Inclusive start and exclusive end in UTC. |
| `native_topic`, `guarded_topic` | The environment's native and guarded activity-row topics for a live check. Use the same topic names in receipts. |
| `observed_publications` | Independently verified publication count across both topics for the window. |
| `sealed_control_update_time` | Required for the live dataset. Copy the UTC seal timestamp from the environment's reviewed GitOps identity bootstrap checkpoint. |
| `native_delivered_through`, `native_apply_watermark` | UTC delivery upper bound and exact frozen [apply watermark](https://docs.cloud.google.com/bigquery/docs/change-data-capture#monitor-table-upsert-operation-progress) from the past seven days. |
| `receipts` | Per-message `topic`, `message_id`, UTC `published_at`, and `disposition` (`applied`, `pending`, `hold`). Only native-topic receipts can be `applied`. Include decoded `id`, `subject`, `uid`, `generation`, `seq`, and `op` for applied and pending messages. IDs and subjects are decimal strings. |

Seed the highest reviewed applied sequence per activity, including deletes.
Name the `id`, `subject`, and `seq` destination columns in the insert. Keep
pending events queued and reconcile holds or pending connection cleanups
before rerunning the check. Retain the check summary for the handoff.

## Related

- [Bootstrap Guide](../../docs/guides/bootstrap.md) - Full environment setup walkthrough
- [Deployment Guide](../../docs/guides/deployment.md) - Deployment procedures
- [Database Setup](../../docs/guides/database-setup.md) - Database migrations
