# Alert: apigateway /api/ready failing

**Symptom**: 3 consecutive hourly readiness probes against `/api/ready` have
failed in the last 4 hours. Fires as HIGH to email + Slack. Readiness (unlike
health) checks PostgreSQL connectivity (`database`) and, when
`READINESS_CANARY_USER_ID` is configured, runs a tenant-scoped read canary
(`tenant_read`) verifying non-empty activity and route reads under active RLS.

**First place to look**:

- Neon dashboard — is the compute suspended or down?
- Cloud Logging filter:

  ```text
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-api-gateway"
  jsonPayload.event="readiness_db_unhealthy"
  ```

  The app emits this once per probe, and only after its internal retry is
  exhausted (covering both the DB `Ping` and transient DB/transport errors from
  the tenant canary). Each occurrence is already a genuine failure — recovered
  cold-start retries are excluded by construction, and the metric counts the
  event rather than the Scheduler HTTP status.
- If `/api/ready` returns HTTP 503 with `tenant_read: "unhealthy"` while
  `database` is `"healthy"`, the tenant canary observed a clean zero-row read
  under RLS. That path pages immediately via `postgres_tenant_rls_error`
  (`reason="readiness_canary_empty"`) rather than waiting 3 hours — see
  [`postgres-tenant-rls-error.md`](./postgres-tenant-rls-error.md).

**Likely causes** (ranked):

1. Neon (Postgres) is down or the compute is suspended.
2. Connection pool misconfiguration or broken `apigateway` DB credentials.
3. A bug in the readiness handler or tenant canary wiring.

**Quick mitigations**:

- Check Neon first — a suspended compute is the common case.
- Trigger the authenticated job with
  `gcloud scheduler jobs run desirelines-<environment>-apigateway-readiness --location=<region> --project=<project-id>`,
  then inspect the job result and API Gateway logs. A direct unauthenticated
  `curl` should return `401` and deliberately does not test PostgreSQL.

**If still stuck**: cross-check `python-readiness-failing.md`. Concurrent
failures across apigateway and postgres-writer indicate a shared Neon outage
rather than a service bug. If health passes but readiness fails, the process is
fine and the dependency is not — see `apigateway-uptime-failing.md`.
