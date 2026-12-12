# Ops Scripts

Operational scripts for setup, deployment, data management, and webhook administration.

## Subdirectories

| Directory | Purpose |
|-----------|---------|
| [`setup/`](setup/README.md) | Environment bootstrapping (local dev, cloud projects) |
| [`deploy/`](deploy/README.md) | Deployment scripts (web frontend, secrets, Docker images) |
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
login, and Application Default Credentials authorized for BigQuery and Pub/Sub
in `desirelines-dev`. The command creates a fresh dataset, schema, topic and
subscription for synthetic rows, then removes them on exit. It prints BigQuery
job IDs, billed bytes, and elapsed time from publication through commit and
any ACK. The forced replay timing includes the first attempt and the readback
between deliveries.

The [worker](analytics_shadow/worker.py) validates the captured connection,
preserves activity ordering, and acknowledges only after a confirmed commit.
Malformed deliveries fail the batch and remain unacknowledged. The
[rehearsal](analytics_shadow/rehearse.py) checks actual broker redelivery and
scoped purge. This command takes no live topic or table arguments.

## Related

- [Bootstrap Guide](../../docs/guides/bootstrap.md) - Full environment setup walkthrough
- [Deployment Guide](../../docs/guides/deployment.md) - Deployment procedures
- [Database Setup](../../docs/guides/database-setup.md) - Database migrations
