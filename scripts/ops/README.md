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
| `count-unstamped-goals.py` | Read-only: count stored goal sections without the canonical-units stamp (`storageVersion: 2`) |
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

Run `just bq-shadow-rehearse` with the repo-pinned `uv`, Go, a gcloud
login, and Application Default Credentials with BigQuery and Pub/Sub access in
`desirelines-dev`. The command creates and cleans up its own scratch resources.

The [rehearsal](analytics_shadow/rehearse.py) compares stored rows with the
original synthetic inputs. It checks batch ordering, scoped purge and broker
redelivery after commit. Output includes BigQuery job IDs, billed bytes and
elapsed time from the first publication in each batch through commit and any ACK.

After the [guarded writer module](../../terraform/modules/desirelines/bigquery_guarded_writer.tf)
applies in dev, run `just bq-guarded-dev-rehearse` with Application Default
Credentials for the configured developer. Run one rehearsal at a time. The
command impersonates the scoped writer, checks redelivery and purge, and
removes its fixture rows. It skips unrelated deliveries and leaves them
unacknowledged. After an interruption, the printed fixture and job IDs can
help locate residual rows or deliveries.

The on-demand dev job uses the same transaction under the scoped writer
identity. With the module and its matching pipeline image deployed, run one
execution at a time and keep the staged rehearsal idle.

```sh
gcloud run jobs execute desirelines-guarded-analytics \
  --project=desirelines-dev --region=us-central1 --wait
```

Each execution pulls up to 50 deliveries from the guarded dev queue and
acknowledges them after BigQuery commits. An unknown owner, ambiguous binding,
or generation ahead of the stored binding stops the batch. Reconcile the
binding before retrying within the queue's seven-day retention window.

## Analytics cutover gate

Drain and detach direct BigQuery subscriptions for the source and copy. Keep
writers paused, including on-demand job executions. Set
`@@max_staleness_override = INTERVAL 7 DAY` in the BigQuery
script that copies the applied rows with `INSERT ... SELECT`. Then run
`just bq-guarded-cutover-check evidence.json prod`. The copy must match both
the applied and fresh source reads. Keep the evidence JSON in a protected local
file. The check needs permission to list project subscriptions.

| Field | Required evidence |
| --- | --- |
| `capture_start`, `capture_end` | Inclusive start and exclusive end in UTC. |
| `observed_publications` | Independently verified publication count for the window. |
| `native_delivered_through`, `native_apply_watermark` | UTC delivery upper bound and exact frozen [apply watermark](https://docs.cloud.google.com/bigquery/docs/change-data-capture#monitor-table-upsert-operation-progress) from the past seven days. |
| `receipts` | Per-message `message_id`, UTC `published_at`, and `disposition` (`applied`, `pending`, `hold`). Include decoded `id`, `subject`, `uid`, `generation`, `seq`, and `op` for applied and pending messages. IDs and subjects are decimal strings. |

Seed the highest reviewed applied sequence per activity, including deletes.
Keep pending events queued and reconcile holds before rerunning the check.
Retain the check summary for the handoff.

## Related

- [Bootstrap Guide](../../docs/guides/bootstrap.md) - Full environment setup walkthrough
- [Deployment Guide](../../docs/guides/deployment.md) - Deployment procedures
- [Database Setup](../../docs/guides/database-setup.md) - Database migrations
