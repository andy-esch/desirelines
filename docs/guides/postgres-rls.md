# PostgreSQL Row-Level Security (RLS)

Row-Level Security adds an independent database-enforced tenant boundary behind
`apigateway`'s indexed `WHERE user_id = $1` predicates. If a gateway query omits
or mis-binds `user_id`, PostgreSQL still restricts reads to the authenticated
tenant or fails closed with zero rows. Application predicates remain required
for index selectivity and defense in depth.

## Trust Boundaries

Be explicit about what this boundary does and does not defend against:

- **What RLS guards against**: Application bugs in `apigateway` that omit or
  mis-bind a `WHERE user_id` predicate across `activities`, `activity_routes`,
  `activity_regions`, or `activity_external_ids`.
- **Caller-controlled GUC boundary**: `app.current_user_id` is a custom GUC
  that any `desirelines_ro_grp` session can set via `set_config`. RLS therefore
  does **not** protect against SQL injection inside `apigateway` or a leaked
  `apigateway` / `reader` database credential. Parameterized queries and secret
  isolation remain the controls for those threats.
- **Database owner / superuser boundary**: RLS does not protect against a
  compromised table owner (`flyway`, `admin`, `neondb_owner`, or `cloud_admin`),
  who can alter tables or drop policies regardless of `FORCE ROW LEVEL SECURITY`.

## Role and Ownership Inventory

Verified against both dev and prod Neon instances (`SHOW row_security` is `on`;
zero application logins hold `SUPERUSER`, `BYPASSRLS`, `CREATEROLE`, or
`CREATEDB`):

| Login | Group | Table Owner | `BYPASSRLS` | Endpoint | Effective RLS Behavior |
| --- | --- | --- | --- | --- | --- |
| `apigateway` | `desirelines_ro_grp` | No | No | `-pooler` | Subject to RLS (`SELECT` only, scoped by `app.current_user_id`) |
| `reader` (optional) | `desirelines_ro_grp` | No | No | `-pooler` | Same as `apigateway` (no active consumer; consider retiring if unused) |
| `writer` | `desirelines_dml_grp` | No | No | `-pooler` | Explicit per-table full-DML policies |
| `backfill` | `desirelines_dml_grp` | No | No | `-pooler` | Explicit per-table full-DML policies |
| `deletion` | `desirelines_dml_grp` | No | No | `-pooler` | Explicit per-table full-DML policies + `SECURITY DEFINER` purges |
| `flyway` | `desirelines_ddl_grp` | Yes (via group) | No | direct | Table owner; bypasses RLS for migrations |
| `admin` | `desirelines_ddl_grp` | Yes (via group) | No | direct | Table owner; bypasses RLS for ops and ownership inventory |

`desirelines_ddl_grp` owns every application table in the `desirelines` schema.
RLS uses `ENABLE ROW LEVEL SECURITY` **without** `FORCE ROW LEVEL SECURITY`:

- **Why no `FORCE`**: Keeping table owners exempt preserves Flyway migrations,
  the operator inventory check (`connectionbootstrap`'s `checkOwnerVisibility`),
  and the three `SECURITY DEFINER` connection-fence functions owned by
  `desirelines_ddl_grp` (`require_activity_connection_generation`,
  `purge_activity_connection`, `close_legacy_activity_connection`). All three
  pin `SET search_path = pg_catalog, pg_temp` and revoke `EXECUTE` from
  `PUBLIC` and `desirelines_ro_grp`.
- **Why explicit `desirelines_dml_grp` policies instead of `BYPASSRLS`**:
  Per-table policies live in Flyway migrations, stay scoped to tables DML roles
  legitimately write, and require no cluster-wide `neon_superuser` grants.

## Table Coverage and Child-Table Strategy

Every table in the `desirelines` schema is classified explicitly (enforced by
[`verify-rls-readiness.sql`](../../schemas/database/scripts/verify-rls-readiness.sql)):

| Table | `desirelines_ro_grp` Access & Policy | `desirelines_dml_grp` Policy | Notes |
| --- | --- | --- | --- |
| `activities` | `SELECT`; `user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), ''))` | `USING (true) WITH CHECK (true)` | Fails closed on unset or empty setting |
| `activity_routes` | `SELECT`; `EXISTS` ownership check on `activities` | `USING (true) WITH CHECK (true)` | Keyed by `activity_id` |
| `activity_regions` | `SELECT`; `EXISTS` ownership check on `activities` | `USING (true) WITH CHECK (true)` | Keyed by `activity_id` |
| `activity_external_ids` | `SELECT`; `EXISTS` ownership check on `activities` | `USING (true) WITH CHECK (true)` | Keyed by `activity_id` |
| `activity_deletion_fences` | None (`SELECT` revoked in V0024 + no policy) | `USING (true) WITH CHECK (true)` | Returns SQLSTATE `42501` even without RLS |
| `deleted_activities` | None (`SELECT` revoked in V0024 + no policy) | `USING (true) WITH CHECK (true)` | Legacy tombstones; returns `42501` even without RLS |
| `activity_connection_generations` | None (zero grants + no policy) | None (zero grants + no policy) | Accessed only via `SECURITY DEFINER` functions |
| `regions` | Exempt (no RLS; `SELECT`) | Exempt | Public boundary geometries; no user data |
| `activity_connection_write_policy` | Exempt (no RLS; zero grants) | Exempt (`SELECT` only) | Global boolean singleton |
| `flyway_schema_history` | Exempt (no RLS; owned by `flyway`) | Exempt | Migration metadata |

[V0024](../../schemas/database/migrations/V0024__prepare_tenant_rls_policies.sql)
also runs `ALTER DEFAULT PRIVILEGES FOR ROLE desirelines_ddl_grp REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`
so future `SECURITY DEFINER` functions do not inherit PostgreSQL's default
`PUBLIC EXECUTE` grant.

### Child-Table `EXISTS` Trade-Offs and Performance

`activity_routes`, `activity_regions`, and `activity_external_ids` carry
`activity_id` without a `user_id` column. V0024 proves ownership through
`EXISTS (SELECT 1 FROM desirelines.activities a WHERE a.id = child.activity_id AND a.user_id = ...)`:

- **Strengths**: Single source of truth (`activities.user_id`), 1-hop DAG (no
  recursion), zero write amplification in `stravapipe`, unchanged cascades, and
  inline `(SELECT NULLIF(...))` evaluates once per query as an `InitPlan`.
- **Known performance cost under RLS**: PostGIS `&&` (`geometry_overlaps`) and
  `ST_Intersects` are not marked `LEAKPROOF`, so PostgreSQL cannot push spatial
  predicates into `idx_activity_routes_geom`. Every tile request scans all of
  the tenant's routes instead.

Measured on a Neon branch of prod as `apigateway` (0.25 CU, a few
thousand activities, under 1,000 routes). Milliseconds, planning plus execution:

| Query | Warm median, off / on | Cold, RLS off | Cold, RLS on | Limit (warm / cold) |
| --- | --- | --- | --- | --- |
| z14 lines, busiest tile | 44 / 46 | 88, 98, 105 | 181, 104, 88 | 100 / 250 |
| z12 and z10 lines, busiest tile | 50 / 52, 44 / 46 | waived (unmeasured) | waived (unmeasured) | 100 / 250 |
| z8 lines, busiest tile | 41 / 43 | 98, 184, 86 | 104, 98, 188 | 100 / 250 |
| z7 points | 8 / 10 | waived (unmeasured) | waived (unmeasured) | 100 / 250 |
| z4 points | 8 / 10 | 50, 298, 61 | 71, 63, **416** | 100 / 250 |
| z14 sparse or empty tile | 0.9 / 2.3, 0.6 / 1.9 | waived (unmeasured) | waived (unmeasured) | 100 / 250 |
| `GetMapDataset` | 10 / 13 | 33, 37, 39 | 43, 40, 66 | 250 / 500 |
| `GetMapRegionSummary` | 11 / 12 | 34, 40, 37 | 73, 39, 39 | 250 / 500 |

Every warm result meets its limit. Cold z4 tiles do not: one of three runs
exceeded it with RLS on, and one of three with RLS off. Three runs are too few to
say whether RLS made the slow run slower. Cold sparse and empty tiles, which lose
the most from the missing index, were not measured. On 2026-12-29, the owner
accepted this cold-tile gap for production at current scale (under 1,000 routes)
rather than delaying RLS activation.

Tile cost grows with routes per tenant: a local, emulated 5,000-activity tenant
took about 26 ms per z14 tile, against under 1 ms without RLS. **Re-measurement
trigger**: re-measure cold and warm tiles (including sparse and empty z14 tiles)
before any tenant exceeds **2,000 routes**; if tiles miss the latency limits,
move tile reads into allowlisted `SECURITY DEFINER` functions.

## PgBouncer-Safe 1-RTT Transaction Seam (`apigateway`)

Neon's `-pooler` endpoints run PgBouncer in transaction mode, so session-level
`SET` is unsafe across pooled checkouts. In
[`packages/apigateway/adapters/postgres/tenant_tx.go`](../../packages/apigateway/adapters/postgres/tenant_tx.go)
and [`pool.go`](../../packages/apigateway/adapters/postgres/pool.go):

- `ActivityRepository` holds no raw connection pool field; every tenant-scoped
  read executes through `queryTenantRows` via `tenantBackend`.
- `queryTenantRows` validates `userID` fail-closed (non-empty, trimmed, valid
  UTF-8, no control characters, `<= 128` runes) before acquiring a connection.
- `poolBackend` pipelines all four statements in a **single 1-RTT `pgx.Batch`**
  using `pgx.QueryExecModeCacheDescribe` (unnamed `ExecParams`, immune to
  PgBouncer server-side prepared-statement cache state):
  1. `BEGIN READ ONLY`
  2. `SELECT set_config('app.current_user_id', $1, true)` plus transaction-local
     `statement_timeout` and `idle_in_transaction_session_timeout` (when > 0),
     guaranteeing timeout enforcement under PgBouncer transaction pooling
  3. The parameterized `SELECT` query
  4. `COMMIT`
- Errors, context cancellations, and panics close the batch, run a bounded (2s)
  `ROLLBACK` whenever `TxStatus() != 'I'`, and release the connection clean.
  PostgreSQL clears `SET LOCAL` at transaction end, and `NULLIF(..., '')` turns
  the empty post-transaction string into `NULL` (0 rows).
- Only the server-authenticated Firebase UID from auth middleware reaches
  `queryTenantRows`; client path/query/body inputs never set the RLS context.

## Staged Rollout and Rollback

Deployments apply Flyway migrations **before** updating Cloud Run revisions.
Enabling RLS before the compatible `apigateway` revision is serving in **both**
dev and prod (or skipping straight from a pre-Stage-1 prod release to Stage 2)
creates an empty-data window while older revisions run without `set_config`.

### Stage 1: Preparation (Zero-Downtime)

1. Apply [V0024](../../schemas/database/migrations/V0024__prepare_tenant_rls_policies.sql)
   and deploy `apigateway` with the 1-RTT `queryTenantRows` seam to **dev** and
   **prod**. Policies stay dormant (`relrowsecurity = false`), so in-flight old
   revisions continue serving uninterrupted.
2. Run the read-only readiness check against each environment:

   ```bash
   ./scripts/database/connect.sh dev --admin \
     < schemas/database/scripts/verify-rls-readiness.sql
   ```

   Expect `RLS readiness verified: stage 1`.
3. Monitor `apigateway` P95 latency, SLO 5 budget, and
   `jsonPayload.event="postgres_tenant_rls_error"` logs in prod (see
   [`postgres-tenant-rls-error.md`](../runbooks/postgres-tenant-rls-error.md)).

### Stage 2: Enable RLS (Active in Dev and Prod)

[V0025](../../schemas/database/migrations/V0025__enable_tenant_rls.sql) enables
RLS on all 7 protected tables with the V0024 policies unchanged, and is active
in both dev and prod. All warm
[measurements](#child-table-exists-trade-offs-and-performance) meet the latency
limits; the cold-tile gap was accepted for production at current scale (under
1,000 routes) with a 2,000-route per-tenant re-measurement trigger.

If V0025 is applied to a new environment and hits its 5 second lock timeout
behind a slow read, it changes nothing; re-run the deployment.

If tiles later exceed the limit, move them into `SECURITY DEFINER` functions.
Those bypass RLS, so they must read the tenant only from `app.current_user_id`
(never a parameter) and return an empty tile when it is unset. Pin
`search_path`, account for PostGIS living in `public` locally and `extensions`
on Neon, grant `EXECUTE` to `desirelines_ro_grp` explicitly, and allowlist only
those functions in `verify-rls-readiness.sql`, which otherwise rejects them.

Prerequisites before enabling RLS in any environment:

1. **Compatible gateway**: Confirm the environment serves `apigateway` builds at
   or above `c16eeed6` (`#1355`).
2. **Rollback guard**: Confirm the deployment rollback guard pins `apigateway`
   at or above `c16eeed6`. Older images could pass `/api/ready` while silently
   returning empty data. Never re-run a workflow created before that floor
   merged, because reruns use their original checkout.
3. **Alert & tenant-read canary**: Confirm `postgres_tenant_rls_error` (backed
   by `google_logging_metric.postgres_tenant_rls_errors` in
   `terraform/modules/desirelines/monitoring.tf`) is applied, and configure
   `readiness_canary_user_id` (`READINESS_CANARY_USER_ID`, sourced from
   deployment configuration) with a populated tenant UID that has stored
   activities, routes, regions, and external-ID mappings. When set, `/api/ready`
   executes a single 1-RTT warm-path read with bounded output (`LIMIT 1` per
   branch) through `queryTenantRows` across `activities`, `activity_routes`,
   `activity_regions`, and `activity_external_ids`, returning
   `tenant_read: "healthy"` and logging a UID-free `readiness_canary_healthy`
   event. If RLS silently filters any branch to zero rows, `/api/ready` fails
   closed immediately with HTTP 503 and emits `postgres_tenant_rls_error` with
   `reason="readiness_canary_empty"` (never logging the UID or returning user
   data; Terraform's `sensitive = true` redacts the UID from standard plan
   output, while Terraform state and Cloud Run revision metadata still retain
   the configured value). Before migrating the canary account's UID across a
   deploy freeze, switch the canary to another populated tenant or disable it
   until the migrated rows are verified.

To verify active Stage 2 RLS in dev or prod, pipe `SET LOCAL` and the readiness
script together into `connect.sh` (which runs piped stdin inside
`--single-transaction` with `ON_ERROR_STOP=1`) with `pipefail` enabled so an
unreadable SQL file cannot commit a bare `SET LOCAL` and exit zero:

```bash
(set -o pipefail; \
  { printf "SET LOCAL app.expected_rls_stage = 'stage2';\n"; \
    cat schemas/database/scripts/verify-rls-readiness.sql; } \
  | ./scripts/database/connect.sh dev --admin)
```

Expect `RLS readiness verified: stage 2`; `stage 1` output or a missing script
fails the gate and exits non-zero. Do **not** type `SET LOCAL` inside an
interactive `connect.sh` session without `BEGIN`, because psql autocommits and
silently falls back to `any` mode.

In dev, also run `python3 scripts/ops/bola_smoke.py --env dev`, which checks
end-to-end HTTP + `AuthMiddleware` + cross-tenant isolation across all
endpoints, for both Strava and email sign-in. It creates temporary logins, so
expect a new-login alert. In prod, repeat the piped `stage2` readiness check (replacing `dev`
with `prod`), confirm the authenticated `/api/ready` probe succeeded with
`tenant_read: "healthy"` (`readiness_canary_healthy`), and sign in to confirm
that the activity list and map still render data. The `/api/ready` canary is a
positive database visibility check that catches missing `app.current_user_id` or
broken policies on the four API-readable RLS tables without granting CI
user-impersonation IAM (`signJwt`) or exporting GPS route PII to CI runners; it
does not replace the `stage2` readiness audit, `AuthMiddleware` verification,
or the owner UI check for end-to-end serialization and MVT rendering.

### Emergency Rollback

Never widen `apigateway` grants, add `apigateway` to `desirelines_dml_grp` or
`desirelines_ddl_grp`, or grant `BYPASSRLS` to recover availability.

- **Before Stage 2**: Rolling back `apigateway` is lossless; the policies are
  dormant and `apigateway` never reads the revoked fence/tombstone tables.
- **After Stage 2**: Pre-Stage-1 `apigateway` images are incompatible with
  active RLS. Prefer a forward-fix release. If an emergency availability restore
  is required while rolling back, connect as `admin`, run the transaction below,
  drain the broken revision, and re-enable via a forward-fix migration once
  resolved. The deploy guard does not cover traffic moved by hand: never shift
  traffic to a revision older than `c16eeed6` while RLS is on.

```sql
BEGIN;
SET LOCAL lock_timeout = '5s';
ALTER TABLE desirelines.activity_connection_generations DISABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_external_ids DISABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activities DISABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_deletion_fences DISABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.deleted_activities DISABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_routes DISABLE ROW LEVEL SECURITY;
ALTER TABLE desirelines.activity_regions DISABLE ROW LEVEL SECURITY;
COMMIT;
```

If any statement fails, `COMMIT` rolls everything back; run it again.

## Verification

- Go unit tests: `tenant_tx_test.go`, `tracer_test.go`, `pool_test.go`,
  `internal/health/handler_test.go`, `config/config_test.go` (all 13 repository
  methods including `CheckTenantCanary`, `buildSetConfigQuery`, invalid tenant
  ID rejection, `42501` and `readiness_canary_empty` structured logging without
  PII, `pgx.BatchTracer`, `CacheDescribe`, and `/api/ready` canary retry and
  fail-closed behavior).
- Go adversarial Postgres integration tests: `rls_integration_test.go`
  (RLS enabled by the migrations, omitted-predicate proof, direct cross-tenant
  PK lookups, child-table isolation, `42501` on fences/tombstones/bindings,
  fail-closed malformed contexts, privilege-escalation blocking, 1-connection
  pool reuse through `poolBackend` across commit/SQL error/cancel/panic, full
  repository matrix including filtered/cursor-swap pagination as a
  `desirelines_ro_grp` login, `/api/ready` tenant canary under healthy active
  RLS, simulated missing `app.current_user_id` context, and zero-activity user
  isolation, plus `EXPLAIN (ANALYZE, BUFFERS)` on captured production queries
  with scattered routes).
- Terraform contract tests: `application_alerts.tftest.hcl` (logging metric
  filter/labels, alert policy contract, conditional `READINESS_CANARY_USER_ID`
  env wiring, and input validation).
- Python integration tests: `test_tenant_rls.py` (strict stage gating and
  regression checks for `verify-rls-readiness.sql`, default-privilege function
  revocation, plus `writer`, `backfill`, `deletion`, `SECURITY DEFINER` purges,
  `admin`, `apigateway`, and `reader` under active RLS).
