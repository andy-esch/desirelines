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

Run `just bq-shadow-rehearse` with the repo-pinned `uv`, Go, `protoc`, a gcloud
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

## Analytics cutover gate

After quiescing native publishing, draining and detaching its subscription,
and preparing the guarded copy and ordering seed, run
`just bq-guarded-cutover-check evidence.json prod`. Keep writers paused
through verification. The command reads `activities_live`,
`activities_guarded`, and `activities_guarded_order` from the same dataset
and returns nonzero if the copy, native apply watermark, or seed disagrees
with the reviewed capture.

The evidence JSON uses these fields:

| Field | Required evidence |
| --- | --- |
| `capture_start`, `capture_end` | Inclusive start and exclusive end in UTC. |
| `observed_publications` | Independently verified publication count for the window. |
| `native_delivered_through` | UTC upper bound from native delivery and drain evidence. |
| `receipts` | One entry per broker message, with `message_id`, `published_at` (UTC) and `disposition` (`applied`, `pending` or `hold`). Applied and pending receipts also carry the decoded `id`, `subject`, `uid`, `generation`, `seq` and `op`. Use decimal strings for `id` and `subject`. |

Use a protected local file and retain only the check summary. The gate trusts
the reviewed receipt classifications. It requires the highest applied sequence
for each activity, including deletes. Pending receipts stay out of the seed.
A hold blocks the gate until reconciliation. A successful check is one
checkpoint before switching readers or enabling the guarded writer.

## Related

- [Bootstrap Guide](../../docs/guides/bootstrap.md) - Full environment setup walkthrough
- [Deployment Guide](../../docs/guides/deployment.md) - Deployment procedures
- [Database Setup](../../docs/guides/database-setup.md) - Database migrations
