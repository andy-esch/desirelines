# Alert: apigateway /api/ready failing

**Symptom**: At least 3 `readiness_db_unhealthy` events were logged by
`/api/ready` in the last 4 hours (which can fire in fewer than 3 hourly runs
when Cloud Scheduler retries a failing probe). Fires as HIGH to email + Slack.
Readiness (unlike health) checks PostgreSQL connectivity (`database`) and, when
`READINESS_CANARY_USER_ID` is configured, runs a tenant-scoped read canary
(`tenant_read`) verifying visible rows across `activities`, `activity_routes`,
`activity_regions`, and `activity_external_ids` under active RLS.

**First place to look**:

- Neon dashboard — is the compute suspended or down?
- Cloud Logging filter by structured event (do not filter only on the ping log
  message, because canary DB/transport failures and a miswired nil canary
  checker also emit `readiness_db_unhealthy`):

  ```text
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-api-gateway"
  (jsonPayload.event="readiness_db_unhealthy" OR jsonPayload.event="postgres_tenant_rls_error")
  ```

  Branch on `event` and `reason`:
  - `event="readiness_db_unhealthy"`: emitted once per probe after internal
    retry is exhausted for DB `Ping` failures, transient canary DB/transport
    errors (`error_class`), or a nil canary checker (`database="healthy"`,
    `tenant_read="unhealthy"`). Recovered cold-start retries are excluded by
    construction.
  - `event="postgres_tenant_rls_error"` (`reason="readiness_canary_empty"`,
    `postgres_42501`, or `set_tenant_context_failed`): emitted at `ERROR`
    severity immediately with HTTP 503 (`database="healthy"`,
    `tenant_read="unhealthy"`) without retrying or incrementing
    `readiness_db_unhealthy` — see
    [`postgres-tenant-rls-error.md`](./postgres-tenant-rls-error.md).

**Likely causes** (ranked):

1. Neon (Postgres) is down or the compute is suspended.
2. Connection pool misconfiguration or broken `apigateway` DB credentials.
3. A bug in the readiness handler or tenant canary wiring (for example a nil
   canary checker with `READINESS_CANARY_USER_ID` set).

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
