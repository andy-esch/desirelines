-- Row-Level Security: prepare tenant-isolation policies
-- Migration: V0024
-- Concern: Defense-in-depth tenant isolation for read-only API roles
--          (desirelines_ro_grp: apigateway, reader) without disrupting
--          in-flight revisions during Flyway-before-deploy rollouts.
--
-- Rollout stage 1 (preparation):
--   This migration creates every RLS policy while leaving row-level security
--   disabled on the tables. Existing apigateway revisions that do not yet set
--   app.current_user_id keep serving traffic with zero empty-data window while
--   the transaction-local context seam rolls out to dev and prod.
--
--   A follow-up activation migration (stage 2) runs ALTER TABLE ... ENABLE ROW
--   LEVEL SECURITY after compatible apigateway revisions are verified in both
--   environments. See docs/guides/postgres-rls.md for the full role inventory,
--   child-table EXISTS rationale, rollout sequence, and rollback boundary.
--
-- Policy design:
--   * desirelines_ro_grp (apigateway, reader):
--       - activities: user_id must match the transaction-local setting
--         app.current_user_id. NULLIF(..., '') ensures missing, unset, or
--         post-transaction empty settings evaluate to NULL (fail closed: 0 rows).
--         Wrapping in a scalar subselect lets PostgreSQL evaluate the STABLE
--         setting once per query as an InitPlan.
--       - activity_routes, activity_regions, activity_external_ids: child
--         tables carry activity_id (no denormalized user_id); policies prove
--         ownership via EXISTS against desirelines.activities (1-hop DAG, zero
--         recursion risk, zero write amplification, PK-indexed lookup).
--       - activity_deletion_fences, deleted_activities,
--         activity_connection_generations: intentionally no ro_grp policy
--         (default-deny: 0 rows visible to API/read-only roles).
--   * desirelines_dml_grp (writer, backfill, deletion):
--       - Explicit per-table full-DML policies on tables dml_grp legitimately
--         writes, avoiding cluster-wide BYPASSRLS attributes.
--   * desirelines_ddl_grp (flyway, admin, table owner, SECURITY DEFINER funcs):
--       - Bypasses RLS as table owner (ENABLE without FORCE), preserving
--         migrations, operator inventories (checkOwnerVisibility), and
--         SECURITY DEFINER connection-fence functions.
--   * regions, activity_connection_write_policy, flyway_schema_history:
--       - Non-tenant global/metadata tables; intentionally exempt from RLS.

SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

-- =============================================================================
-- ACTIVITIES
-- =============================================================================

CREATE POLICY activities_ro_tenant_isolation
    ON desirelines.activities
    AS PERMISSIVE
    FOR SELECT
    TO desirelines_ro_grp
    USING (
        user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), ''))
    );

CREATE POLICY activities_dml_full_access
    ON desirelines.activities
    AS PERMISSIVE
    FOR ALL
    TO desirelines_dml_grp
    USING (true)
    WITH CHECK (true);

-- =============================================================================
-- ACTIVITY ROUTES (child table keyed by activity_id)
-- =============================================================================

CREATE POLICY activity_routes_ro_tenant_isolation
    ON desirelines.activity_routes
    AS PERMISSIVE
    FOR SELECT
    TO desirelines_ro_grp
    USING (
        EXISTS (
            SELECT 1
            FROM desirelines.activities a
            WHERE a.id = activity_routes.activity_id
              AND a.user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), ''))
        )
    );

CREATE POLICY activity_routes_dml_full_access
    ON desirelines.activity_routes
    AS PERMISSIVE
    FOR ALL
    TO desirelines_dml_grp
    USING (true)
    WITH CHECK (true);

-- =============================================================================
-- ACTIVITY REGIONS (child table keyed by activity_id)
-- =============================================================================

CREATE POLICY activity_regions_ro_tenant_isolation
    ON desirelines.activity_regions
    AS PERMISSIVE
    FOR SELECT
    TO desirelines_ro_grp
    USING (
        EXISTS (
            SELECT 1
            FROM desirelines.activities a
            WHERE a.id = activity_regions.activity_id
              AND a.user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), ''))
        )
    );

CREATE POLICY activity_regions_dml_full_access
    ON desirelines.activity_regions
    AS PERMISSIVE
    FOR ALL
    TO desirelines_dml_grp
    USING (true)
    WITH CHECK (true);

-- =============================================================================
-- ACTIVITY EXTERNAL IDS (child table keyed by activity_id)
-- =============================================================================

CREATE POLICY activity_external_ids_ro_tenant_isolation
    ON desirelines.activity_external_ids
    AS PERMISSIVE
    FOR SELECT
    TO desirelines_ro_grp
    USING (
        EXISTS (
            SELECT 1
            FROM desirelines.activities a
            WHERE a.id = activity_external_ids.activity_id
              AND a.user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), ''))
        )
    );

CREATE POLICY activity_external_ids_dml_full_access
    ON desirelines.activity_external_ids
    AS PERMISSIVE
    FOR ALL
    TO desirelines_dml_grp
    USING (true)
    WITH CHECK (true);

-- =============================================================================
-- DELETION FENCES & HISTORICAL TOMBSTONES (writer/deletion only; ro_grp denied)
-- =============================================================================

CREATE POLICY activity_deletion_fences_dml_full_access
    ON desirelines.activity_deletion_fences
    AS PERMISSIVE
    FOR ALL
    TO desirelines_dml_grp
    USING (true)
    WITH CHECK (true);

CREATE POLICY deleted_activities_dml_full_access
    ON desirelines.deleted_activities
    AS PERMISSIVE
    FOR ALL
    TO desirelines_dml_grp
    USING (true)
    WITH CHECK (true);

RESET ROLE;
