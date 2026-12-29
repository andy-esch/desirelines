# Alert: apigateway PostgreSQL tenant context / RLS error

**Symptom**: `apigateway` emitted a structured `postgres_tenant_rls_error`
ERROR log (`invalid_tenant_context`, `set_tenant_context_failed`,
`postgres_42501`, or `readiness_canary_empty`). Fires as CRITICAL to email +
Slack on the first event in 5m (renotifies every 24h while open).

**First place to look**:

- The alert's `reason` label identifies the failure class.
- Cloud Logging filter for `operation`, `table_name`, `pg_message`, and
  `has_activities` / `has_routes` / `has_external_ids` (no user IDs are logged
  or extracted into metrics):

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
4. `readiness_canary_empty` — `/api/ready`'s tenant-read canary executed cleanly
   under active RLS but returned zero activities (`has_activities=false`), zero
   joined routes/regions (`has_routes=false`), or zero external-ID mappings
   (`has_external_ids=false`). Either `app.current_user_id` is missing or
   mis-set, an RLS policy broke, or `READINESS_CANARY_USER_ID` is stale (for
   example, after an account UID move or canary account cleanup).

**Quick mitigations**:

1. Run the read-only Stage 2 readiness check against the affected environment:

   ```bash
   (set -o pipefail; \
     { printf "SET LOCAL app.expected_rls_stage = 'stage2';\n"; \
       cat schemas/database/scripts/verify-rls-readiness.sql; } \
     | ./scripts/database/connect.sh <env> --admin)
   ```

2. For `readiness_canary_empty`, verify whether `READINESS_CANARY_USER_ID` in
   deployment configuration still matches a populated account in Postgres before
   assuming a policy regression. If the canary UID is valid, inspect recent
   `apigateway` or migration deployments immediately — users are likely seeing
   empty HTTP 200 responses.
3. Fix the offending grant, migration, handler wiring, or canary configuration
   via a forward-fix PR. Never widen `apigateway` grants, add `apigateway` to
   DML/DDL groups, or grant `BYPASSRLS`.

**If still stuck**: follow the emergency rollback procedure in
[`docs/guides/postgres-rls.md`](../guides/postgres-rls.md#emergency-rollback).
