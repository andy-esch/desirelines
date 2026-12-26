-- Pre-deploy and post-deploy verification for PostgreSQL Row-Level Security.
-- Read-only: makes no schema or privilege changes. Exits nonzero on any failed
-- invariant so it can gate stage-2 RLS activation and audit live environments.
--
-- Usage:
--   ./scripts/database/connect.sh dev --admin \
--     < schemas/database/scripts/verify-rls-readiness.sql
--
-- Checks:
--   1. row_security GUC is 'on'.
--   2. Every runtime login (apigateway, optional reader, writer, backfill,
--      deletion) lacks SUPERUSER, BYPASSRLS, and desirelines_ddl_grp membership.
--   3. Every tenant/tombstone table is owned by desirelines_ddl_grp (never by
--      an API or DML runtime login) and has FORCE RLS disabled so admin
--      operator inventories and SECURITY DEFINER functions keep working.
--   4. Every expected V0024 policy exists, and no policy grants ro_grp access
--      to activity_deletion_fences, deleted_activities, or
--      activity_connection_generations.
--   5. Reports current RLS activation state (prepared vs active) across all 7
--      protected tables and rejects partial activation (mixed on/off).

DO $$
DECLARE
    rls_guc TEXT;
    login_name TEXT;
    role_rec RECORD;
    tbl TEXT;
    cls_rec RECORD;
    expected_policy RECORD;
    ro_leak_count INTEGER;
    enabled_count INTEGER := 0;
    protected_tables CONSTANT TEXT[] := ARRAY[
        'activities',
        'activity_routes',
        'activity_regions',
        'activity_external_ids',
        'activity_deletion_fences',
        'deleted_activities',
        'activity_connection_generations'
    ];
    deny_ro_tables CONSTANT TEXT[] := ARRAY[
        'activity_deletion_fences',
        'deleted_activities',
        'activity_connection_generations'
    ];
BEGIN
    SELECT current_setting('row_security') INTO rls_guc;
    IF rls_guc <> 'on' THEN
        RAISE EXCEPTION 'row_security must be on, got %', rls_guc;
    END IF;

    -- Verify runtime login attributes: no superuser, no BYPASSRLS, no owner group.
    FOREACH login_name IN ARRAY ARRAY[
        'apigateway', 'reader', 'writer', 'backfill', 'deletion'
    ] LOOP
        SELECT rolsuper, rolbypassrls, rolcreaterole, rolcreatedb
        INTO role_rec
        FROM pg_roles
        WHERE rolname = login_name;

        IF NOT FOUND THEN
            IF login_name = 'reader' THEN
                RAISE NOTICE 'optional login reader does not exist, skipping';
                CONTINUE;
            END IF;
            RAISE EXCEPTION 'required runtime login % does not exist', login_name;
        END IF;

        IF role_rec.rolsuper OR role_rec.rolbypassrls
           OR role_rec.rolcreaterole OR role_rec.rolcreatedb
        THEN
            RAISE EXCEPTION 'runtime login % has elevated attributes (super=%, bypassrls=%, createrole=%, createdb=%)',
                login_name, role_rec.rolsuper, role_rec.rolbypassrls,
                role_rec.rolcreaterole, role_rec.rolcreatedb;
        END IF;

        IF pg_has_role(login_name, 'desirelines_ddl_grp', 'MEMBER') THEN
            RAISE EXCEPTION 'runtime login % must not be a member of desirelines_ddl_grp', login_name;
        END IF;
    END LOOP;

    -- API read-only logins must not hold DML group membership either.
    FOREACH login_name IN ARRAY ARRAY['apigateway', 'reader'] LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = login_name)
           AND pg_has_role(login_name, 'desirelines_dml_grp', 'MEMBER')
        THEN
            RAISE EXCEPTION 'read-only login % must not be a member of desirelines_dml_grp', login_name;
        END IF;
    END LOOP;

    -- Verify table ownership and RLS state consistency across all protected tables.
    FOREACH tbl IN ARRAY protected_tables LOOP
        SELECT pg_get_userbyid(c.relowner) AS owner,
               c.relrowsecurity,
               c.relforcerowsecurity
        INTO cls_rec
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'desirelines' AND c.relname = tbl;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'expected table desirelines.% does not exist', tbl;
        END IF;

        IF cls_rec.owner <> 'desirelines_ddl_grp' THEN
            RAISE EXCEPTION 'table desirelines.% is owned by %, expected desirelines_ddl_grp',
                tbl, cls_rec.owner;
        END IF;

        IF cls_rec.relforcerowsecurity THEN
            RAISE EXCEPTION 'table desirelines.% has FORCE ROW LEVEL SECURITY enabled (breaks owner inventory/SECURITY DEFINER assumptions)', tbl;
        END IF;

        IF cls_rec.relrowsecurity THEN
            enabled_count := enabled_count + 1;
        END IF;
    END LOOP;

    IF enabled_count <> 0 AND enabled_count <> array_length(protected_tables, 1) THEN
        RAISE EXCEPTION 'partial RLS activation detected (% of % tables enabled)',
            enabled_count, array_length(protected_tables, 1);
    END IF;

    -- Verify every expected policy is present on its target table and role.
    FOR expected_policy IN
        SELECT * FROM (VALUES
            ('activities',               'activities_ro_tenant_isolation',             'SELECT', 'desirelines_ro_grp'),
            ('activities',               'activities_dml_full_access',                 'ALL',    'desirelines_dml_grp'),
            ('activity_routes',          'activity_routes_ro_tenant_isolation',        'SELECT', 'desirelines_ro_grp'),
            ('activity_routes',          'activity_routes_dml_full_access',            'ALL',    'desirelines_dml_grp'),
            ('activity_regions',         'activity_regions_ro_tenant_isolation',       'SELECT', 'desirelines_ro_grp'),
            ('activity_regions',         'activity_regions_dml_full_access',           'ALL',    'desirelines_dml_grp'),
            ('activity_external_ids',    'activity_external_ids_ro_tenant_isolation',  'SELECT', 'desirelines_ro_grp'),
            ('activity_external_ids',    'activity_external_ids_dml_full_access',      'ALL',    'desirelines_dml_grp'),
            ('activity_deletion_fences', 'activity_deletion_fences_dml_full_access',   'ALL',    'desirelines_dml_grp'),
            ('deleted_activities',       'deleted_activities_dml_full_access',         'ALL',    'desirelines_dml_grp')
        ) AS p (tablename, policyname, cmd, role_name)
    LOOP
        IF NOT EXISTS (
            SELECT 1
            FROM pg_policies
            WHERE schemaname = 'desirelines'
              AND tablename = expected_policy.tablename
              AND policyname = expected_policy.policyname
              AND permissive = 'PERMISSIVE'
              AND cmd = expected_policy.cmd
              AND roles = ARRAY[expected_policy.role_name]::name[]
        ) THEN
            RAISE EXCEPTION 'missing or mismatched policy %.% (% TO %)',
                expected_policy.tablename, expected_policy.policyname,
                expected_policy.cmd, expected_policy.role_name;
        END IF;
    END LOOP;

    -- Confirm default-deny tables have zero policies targeting ro_grp or PUBLIC.
    SELECT count(*)
    INTO ro_leak_count
    FROM pg_policies
    WHERE schemaname = 'desirelines'
      AND tablename = ANY(deny_ro_tables)
      AND (roles && ARRAY['desirelines_ro_grp', 'apigateway', 'reader', 'public']::name[]);

    IF ro_leak_count > 0 THEN
        RAISE EXCEPTION 'unexpected read-only/public policy found on default-deny table(s)';
    END IF;

    IF enabled_count = 0 THEN
        RAISE NOTICE 'RLS readiness verified: stage 1 (policies prepared, RLS not yet enabled on % tables)',
            array_length(protected_tables, 1);
    ELSE
        RAISE NOTICE 'RLS readiness verified: stage 2 (RLS active on all % protected tables)',
            enabled_count;
    END IF;
END;
$$;
