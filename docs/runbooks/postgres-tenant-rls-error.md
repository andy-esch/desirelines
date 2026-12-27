# Alert: apigateway PostgreSQL tenant context / RLS error

**Symptom**: `apigateway` emitted a structured `postgres_tenant_rls_error`
ERROR log (`invalid_tenant_context`, `set_tenant_context_failed`, or
`postgres_42501`). Fires as CRITICAL to email + Slack on the first event in 5m
(renotifies every 24h while open).

**First place to look**:

- The alert's `reason` label identifies the failure class.
- Cloud Logging filter for `operation`, `table_name`, and `pg_message` (no user
  IDs are logged or extracted into metrics):

  ```text
  resource.type="cloud_run_revision"
  resource.labels.service_name="desirelines-api-gateway"
  jsonPayload.event="postgres_tenant_rls_error"
  ```

**Likely causes** (by `reason`):

1. `postgres_42501` — a recent migration revoked or omitted a `SELECT` /
   `EXECUTE` grant for `desirelines_ro_grp`, or a query hit a default-deny table
   (`activity_deletion_fences`, `deleted_activities`,
   `activity_connection_generations`).
2. `invalid_tenant_context` — an auth middleware or handler wiring bug passed an
   empty, whitespace-padded, or malformed UID into `ActivityRepository`.
3. `set_tenant_context_failed` — PostgreSQL or PgBouncer rejected
   `set_config('app.current_user_id', ...)` (excludes normal client
   cancellations and statement timeouts).

**Quick mitigations**:

1. Run the read-only readiness check against the affected environment:

   ```bash
   ./scripts/database/connect.sh <env> --admin \
     < schemas/database/scripts/verify-rls-readiness.sql
   ```

2. Fix the offending grant, migration, or handler wiring via a forward-fix PR.
   Never widen `apigateway` grants, add `apigateway` to DML/DDL groups, or
   grant `BYPASSRLS`.

**If still stuck**: follow the emergency rollback procedure in
[`docs/guides/postgres-rls.md`](../guides/postgres-rls.md#emergency-rollback).
