# PostgreSQL Row-Level Security (RLS)

Row-Level Security adds an independent database-enforced tenant boundary behind
`apigateway`'s indexed `WHERE user_id = $1` predicates. If a gateway query omits
or mis-binds `user_id`, PostgreSQL still restricts reads to the authenticated
tenant or fails closed with zero rows. Application predicates remain required
for index selectivity and defense in depth.

## Role and Ownership Inventory

Verified against both dev and prod Neon instances (`SHOW row_security` is `on`;
zero application logins hold `SUPERUSER`, `BYPASSRLS`, `CREATEROLE`, or
`CREATEDB`):

| Login | Group | Table Owner | `BYPASSRLS` | Endpoint | Effective RLS Behavior |
| --- | --- | --- | --- | --- | --- |
| `apigateway` | `desirelines_ro_grp` | No | No | `-pooler` | Subject to RLS (`SELECT` only, scoped by `app.current_user_id`) |
| `reader` (optional) | `desirelines_ro_grp` | No | No | `-pooler` | Same as `apigateway` |
| `writer` | `desirelines_dml_grp` | No | No | `-pooler` | Explicit per-table full-DML policies |
| `backfill` | `desirelines_dml_grp` | No | No | `-pooler` | Explicit per-table full-DML policies |
| `deletion` | `desirelines_dml_grp` | No | No | `-pooler` | Explicit per-table full-DML policies + `SECURITY DEFINER` purges |
| `flyway` | `desirelines_ddl_grp` | Yes (via group) | No | direct | Table owner; bypasses RLS for migrations |
| `admin` | `desirelines_ddl_grp` | Yes (via group) | No | direct | Table owner; bypasses RLS for ops and ownership inventory |

`desirelines_ddl_grp` owns every application table in the `desirelines` schema.
RLS uses `ENABLE ROW LEVEL SECURITY` **without** `FORCE ROW LEVEL SECURITY`:

- **Trust boundary**: RLS does not protect against a compromised table owner
  (`flyway`, `admin`, `neondb_owner`, or `cloud_admin`), who can alter tables or
  drop policies regardless of `FORCE`.
- **Why no `FORCE`**: Keeping table owners exempt preserves Flyway migrations,
  the operator inventory check
  (`connectionbootstrap`'s `checkOwnerVisibility`), and the three
  `SECURITY DEFINER` connection-fence functions owned by `desirelines_ddl_grp`
  (`require_activity_connection_generation`, `purge_activity_connection`,
  `close_legacy_activity_connection`). All three pin `SET search_path = pg_catalog, pg_temp`
  and revoke `EXECUTE` from `PUBLIC` and `desirelines_ro_grp`.
- **Why explicit `desirelines_dml_grp` policies instead of `BYPASSRLS`**:
  Per-table policies live in Flyway migrations, stay scoped to tables DML roles
  legitimately write, and require no cluster-wide role attribute grants in Neon.

## Table Coverage and Child-Table Strategy

Every table in the `desirelines` schema is classified explicitly:

| Table | `desirelines_ro_grp` Policy | `desirelines_dml_grp` Policy | Notes |
| --- | --- | --- | --- |
| `activities` | `user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), ''))` | `USING (true) WITH CHECK (true)` | Fails closed on unset or empty setting |
| `activity_routes` | `EXISTS` ownership check on `activities` | `USING (true) WITH CHECK (true)` | Keyed by `activity_id` |
| `activity_regions` | `EXISTS` ownership check on `activities` | `USING (true) WITH CHECK (true)` | Keyed by `activity_id` |
| `activity_external_ids` | `EXISTS` ownership check on `activities` | `USING (true) WITH CHECK (true)` | Keyed by `activity_id` |
| `activity_deletion_fences` | None (default-deny: 0 rows) | `USING (true) WITH CHECK (true)` | Never read by `apigateway` |
| `deleted_activities` | None (default-deny: 0 rows) | `USING (true) WITH CHECK (true)` | Legacy tombstones; never read by `apigateway` |
| `activity_connection_generations` | None (zero grants + default-deny) | None (zero grants + default-deny) | Accessed only via `SECURITY DEFINER` functions |
| `regions` | Exempt (no RLS) | Exempt | Public boundary geometries; no user data |
| `activity_connection_write_policy` | Exempt (no RLS; zero grants to `ro_grp`) | Exempt (`SELECT` only) | Global boolean singleton |
| `flyway_schema_history` | Exempt (no RLS; owned by `flyway`) | Exempt | Migration metadata |

### Why `EXISTS` Instead of Denormalizing `user_id`

`activity_routes`, `activity_regions`, and `activity_external_ids` are keyed by
`activity_id` and carry no `user_id` column. Proving ownership through
`EXISTS (SELECT 1 FROM desirelines.activities a WHERE a.id = child.activity_id AND a.user_id = ...)`
was chosen over denormalizing `user_id` onto child tables:

- **Correctness & drift**: `activities.user_id` remains the single source of
  truth with no triggers or composite FKs to maintain.
- **Recursion**: Strictly a 1-hop DAG (`child -> activities`); `activities`'s
  policy never reads any child table.
- **Write & cascade cost**: Zero extra columns, indexes, or write amplification
  in `stravapipe`, and `ON DELETE CASCADE` / `ON UPDATE CASCADE` are unchanged.
- **Planner & indexes**: Wrapping `NULLIF(current_setting('app.current_user_id', true), '')`
  in a scalar subselect evaluates it once per query as an `InitPlan`. Child-table
  probes hit `activities_pkey`, and activity scans stay on `idx_activities_user_date`
  or `activities_pkey` (verified by `EXPLAIN (ANALYZE, BUFFERS)` integration
  tests).

## PgBouncer-Safe Transaction Seam (`apigateway`)

Neon's `-pooler` endpoints run PgBouncer in transaction mode, so session-level
`SET` is unsafe across pooled checkouts. In
[`packages/apigateway/adapters/postgres/tenant_tx.go`](../../packages/apigateway/adapters/postgres/tenant_tx.go):

- `ActivityRepository` holds no raw pool query field; every tenant-scoped read
  runs through `withTenantTx(ctx, userID, fn)`.
- `withTenantTx` validates `userID` (non-empty, trimmed, valid UTF-8, no control
  characters, `<= 128` runes), opens a `READ ONLY` transaction, binds
  `SELECT set_config('app.current_user_id', $1, true)` (transaction-local), runs
  and scans the query, and commits.
- Errors, context cancellations, and panics roll back using a bounded
  non-cancelled context so connections return clean. PostgreSQL clears
  `SET LOCAL` at transaction end, and `NULLIF(..., '')` ensures the empty
  post-transaction string evaluates to `NULL` (0 rows).
- Only the server-authenticated Firebase UID from auth middleware is passed to
  `withTenantTx`; client path/query/body inputs never set the RLS context.

## Staged Rollout and Rollback

Deployments apply Flyway migrations **before** updating Cloud Run revisions.
Enabling RLS before the compatible `apigateway` revision is live would create a
window where old revisions (which do not call `set_config`) return empty data.

### Stage 1: Preparation (Zero-Downtime)

1. Apply [V0024](../../schemas/database/migrations/V0024__prepare_tenant_rls_policies.sql)
   and deploy `apigateway` with `withTenantTx` to **dev** and **prod**. Policies
   exist in catalog metadata while `relrowsecurity` stays `false`, so in-flight
   old revisions continue serving uninterrupted.
2. Run the read-only readiness check against each environment:

   ```bash
   ./scripts/database/connect.sh dev --admin \
     < schemas/database/scripts/verify-rls-readiness.sql
   ```

   Expect `RLS readiness verified: stage 1`.
3. Confirm the deployed `apigateway` revision in both dev and prod serves real
   traffic with no `rejected invalid tenant context` or `42501` errors.

### Stage 2: Activation

1. Only after Stage 1 `apigateway` revisions are serving in **both dev and prod**
   and older revisions are drained, ship the follow-up activation migration
   (`ALTER TABLE desirelines.<tbl> ENABLE ROW LEVEL SECURITY` on all 7 protected
   tables).
2. Re-run `verify-rls-readiness.sql` (expect `RLS readiness verified: stage 2`)
   and run the two-identity live canary against dev and prod.

### Emergency Rollback

Never widen `apigateway` grants, add `apigateway` to `desirelines_dml_grp` or
`desirelines_ddl_grp`, or grant `BYPASSRLS` to recover availability.

- **Before Stage 2**: Rolling back `apigateway` is lossless; `V0024` policies
  remain dormant.
- **After Stage 2**: Prefer a forward-fix `apigateway` release. If an emergency
  availability restore is required while rolling back `apigateway`, connect as
  `admin` and temporarily run `ALTER TABLE desirelines.<table> DISABLE ROW LEVEL SECURITY`
  on the 7 protected tables in a single transaction, drain the broken revision,
  and re-enable via a forward-fix migration once fixed.

## Verification

- Go unit tests: `tenant_tx_test.go` (all 12 repository methods, invalid tenant
  ID rejection, rollback on error/cancel/panic).
- Go adversarial Postgres integration tests: `rls_integration_test.go`
  (before-vs-after omitted-predicate proof, direct cross-tenant PK lookups,
  child-table isolation, fail-closed malformed contexts, privilege-escalation
  blocking, 1-connection pool reuse across commit/rollback/error/cancel, full
  repository matrix as a `desirelines_ro_grp` login, and `EXPLAIN (ANALYZE, BUFFERS)`
  index checks).
- Python integration tests: `test_tenant_rls.py` (`verify-rls-readiness.sql`
  regression checks plus `writer`, `backfill`, `deletion`, `SECURITY DEFINER`
  purges, `admin`, `apigateway`, and `reader` under active RLS).
