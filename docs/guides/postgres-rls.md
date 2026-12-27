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

### Child-Table `EXISTS` Trade-Offs and Stage 2 Performance Gate

`activity_routes`, `activity_regions`, and `activity_external_ids` carry
`activity_id` without a `user_id` column. V0024 proves ownership through
`EXISTS (SELECT 1 FROM desirelines.activities a WHERE a.id = child.activity_id AND a.user_id = ...)`:

- **Strengths**: Single source of truth (`activities.user_id`), 1-hop DAG (no
  recursion), zero write amplification in `stravapipe`, unchanged cascades, and
  inline `(SELECT NULLIF(...))` evaluates once per query as an `InitPlan`.
- **Known performance blocker for Stage 2**:
  - PostGIS `&&` (`geometry_overlaps`) and `ST_Intersects` are not marked
    `LEAKPROOF`, so when RLS is active on `activity_routes`, PostgreSQL refuses
    to push spatial predicates into `idx_activity_routes_geom`. High-zoom tile
    queries scan all of the tenant's routes instead of using the GiST index
    (measured at ~0.8 ms / 50 buffers → ~22 ms / 55k buffers for a 5,000-activity
    tenant).
  - Correlated `EXISTS` child policies across `activity_regions`,
    `activity_routes`, and `activity_external_ids` push `GetMapDataset` from
    hash joins to per-row nested loops (~35 ms → ~281 ms at 5,000 activities).
  - **Stage 2 must not ship** until this regression is resolved (e.g.,
    denormalizing `user_id` onto child tables, serving tiles through a
    tenant-filtering owner view, or measuring acceptable headroom on a Neon
    branch of prod).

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

### Stage 2 Prerequisites (Before Enabling RLS)

Stage 2 rolls out in three migrations so child-table denormalization, writer
compatibility, and RLS activation stay independently verifiable and reversible:

- **`V0025` (Expand)**: Add nullable `user_id` to `activity_routes`,
  `activity_regions`, and `activity_external_ids`, backfill existing rows, and
  deploy `writer_protocol: 3` `stravapipe` writers that populate child `user_id`
  on every insert.
- **`V0026` (Contract + dormant policies)**: Gated by
  `required_writer_protocol: 3` once the live `activity_writers` floor is raised
  to `3`. Backfill any remaining `NULL` child rows, add `UNIQUE (id, user_id)`
  on `activities`, enforce `NOT NULL` and deferrable composite FKs
  `(activity_id, user_id)`, replace dormant child `EXISTS` policies with direct
  `user_id` equality, and ship the benchmarked map-tile strategy.
- **`V0027` (Enable RLS)**: Run `ALTER TABLE ... ENABLE ROW LEVEL SECURITY` on
  all 7 protected tables only after `V0026`'s dormant policies are verified in
  production.

Do **not** ship `V0027` until all prerequisites are complete:

1. **Prod deployed on Stage 1 + `#1355`**: Confirm both dev and prod serve
   `apigateway` builds at or above `c16eeed6` (Stage 1 `set_config` plus
   qualified `activities.user_id`).
2. **Map-query performance resolved & benchmarked**: Measure `GetMapTile` (z14
   lines and low-zoom points) and `GetMapDataset` with `EXPLAIN (ANALYZE, BUFFERS)`
   as `apigateway` on a Neon branch of prod with RLS on vs. off.
3. **Rollback guards**:
   - `apigateway`: Confirm `APIGATEWAY_RLS_BASELINE` in
     `desirelines-deploy/.github/scripts/identity-rollout-guard.js` pins
     `apigateway` at or above `c16eeed6` so rollbacks, retries, and forced
     rollouts cannot deploy an incompatible `apigateway` image. Never re-run a
     workflow created before that floor merged (reruns reuse their original
     checkout).
   - `stravapipe`: Gate `V0026` with `writer_protocol: 3` /
     `required_writer_protocol: 3` in `scripts/ci/identity-rollout.json` so
     pre-`V0025` writers cannot run against `NOT NULL` child `user_id` columns.
4. **Alerts & live verification**: Confirm the log-based alert
   `postgres_tenant_rls_error` (backed by
   `google_logging_metric.postgres_tenant_rls_errors` matching
   `jsonPayload.event="postgres_tenant_rls_error"` in
   `terraform/modules/desirelines/monitoring.tf`) is applied, run
   `verify-rls-readiness.sql` with `SET LOCAL app.expected_rls_stage = 'stage2'`,
   and run `python3 scripts/ops/bola_smoke.py --env dev` against the deployed
   dev environment (the alert catches `42501` and `set_config` errors, not
   silent 0-row responses under missing context, so the live smoke run remains
   the empty-data check).

### Emergency Rollback

Never widen `apigateway` grants, add `apigateway` to `desirelines_dml_grp` or
`desirelines_ddl_grp`, or grant `BYPASSRLS` to recover availability.

- **Before Stage 2**: Rolling back `apigateway` is lossless; `V0024` policies
  remain dormant and `apigateway` never reads the revoked fence/tombstone tables.
- **After Stage 2**: Pre-Stage-1 `apigateway` images are incompatible with
  active RLS. Prefer a forward-fix release. If an emergency availability restore
  is required while rolling back, connect as `admin` and temporarily run
  `ALTER TABLE desirelines.<table> DISABLE ROW LEVEL SECURITY` on all 7
  protected tables in a single transaction, drain the broken revision, and
  re-enable via a forward-fix migration once resolved.

## Verification

- Go unit tests: `tenant_tx_test.go`, `tracer_test.go`, `pool_test.go` (all 12
  repository methods, `buildSetConfigQuery`, invalid tenant ID rejection,
  `42501` structured logging without PII, `pgx.BatchTracer`, `CacheDescribe`).
- Go adversarial Postgres integration tests: `rls_integration_test.go`
  (stage-1 dormancy + post-enable omitted-predicate proof, direct cross-tenant
  PK lookups, child-table isolation, `42501` on fences/tombstones/bindings,
  fail-closed malformed contexts, privilege-escalation blocking, 1-connection
  pool reuse through `poolBackend` across commit/SQL error/cancel/panic, full
  repository matrix including filtered/cursor-swap pagination as a
  `desirelines_ro_grp` login, and `EXPLAIN (ANALYZE, BUFFERS)` on captured
  production queries with scattered routes).
- Python integration tests: `test_tenant_rls.py` (strict stage gating and
  regression checks for `verify-rls-readiness.sql`, default-privilege function
  revocation, plus `writer`, `backfill`, `deletion`, `SECURITY DEFINER` purges,
  `admin`, `apigateway`, and `reader` under active RLS).
