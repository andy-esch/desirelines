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
--   It also tightens two defense-in-depth defaults immediately (both safe for
--   existing revisions):
--     1. Revokes unused SELECT on activity_deletion_fences and
--        deleted_activities from desirelines_ro_grp (apigateway never reads
--        fences or tombstones), so access fails with SQLSTATE 42501 even
--        before RLS is enabled or during an emergency DISABLE rollback.
--     2. Revokes default PUBLIC EXECUTE on future functions created by
--        desirelines_ddl_grp so a new SECURITY DEFINER helper cannot
--        accidentally become callable by apigateway/reader.
--
--   Stage 2 (ALTER TABLE ... ENABLE ROW LEVEL SECURITY) is intentionally
--   deferred until Stage 1 is live in dev and prod AND map-query performance
--   under RLS (PostGIS non-LEAKPROOF && / child-table EXISTS probes) is
--   resolved and verified on a prod-sized branch. See docs/guides/postgres-rls.md.

SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

-- =============================================================================
-- PRIVILEGE HARDENING (safe immediately for all existing services)
-- =============================================================================

-- apigateway/reader never read deletion fences or legacy tombstones.
REVOKE SELECT ON TABLE
    desirelines.activity_deletion_fences,
    desirelines.deleted_activities
    FROM desirelines_ro_grp;

-- Prevent future SECURITY DEFINER functions owned by desirelines_ddl_grp from
-- inheriting PostgreSQL's built-in global PUBLIC EXECUTE grant. (PostgreSQL's
-- default PUBLIC EXECUTE on functions is global, so REVOKE must omit IN SCHEMA.)
ALTER DEFAULT PRIVILEGES FOR ROLE desirelines_ddl_grp
    REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;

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
