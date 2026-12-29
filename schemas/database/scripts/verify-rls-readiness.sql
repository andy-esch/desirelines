-- Pre-deploy and post-deploy verification for PostgreSQL Row-Level Security.
-- Read-only: makes no schema or privilege changes. Exits nonzero on any failed
-- invariant so it can gate Stage 2 RLS activation and audit live environments.
--
-- Usage (default 'any' mode: accepts uniform 0/7 stage1 or 7/7 stage2):
--   ./scripts/database/connect.sh dev --admin \
--     < schemas/database/scripts/verify-rls-readiness.sql
--
-- Strict stage gate (connect.sh runs piped stdin inside --single-transaction;
-- do NOT run SET LOCAL in an interactive autocommit session, where PostgreSQL
-- warns and silently falls back to 'any' mode, and enable pipefail so a missing
-- or unreadable SQL file cannot let psql commit a bare SET LOCAL and exit 0):
--   (set -o pipefail; \
--     { printf "SET LOCAL app.expected_rls_stage = 'stage2';\n"; \
--       cat schemas/database/scripts/verify-rls-readiness.sql; } \
--     | ./scripts/database/connect.sh dev --admin)
--
-- Supported values for app.expected_rls_stage:
--   'stage1'      -- requires RLS off on all 7 protected tables
--   'stage2'      -- requires RLS on on all 7 protected tables
--   unset / 'any' -- accepts uniform stage1 (0/7) or uniform stage2 (7/7),
--                    rejecting partial activation
--
-- Invariants checked:
--   1. row_security is 'on' in this session AND no database- or role-level
--      pg_db_role_setting disables row_security for any runtime login or group.
--   2. Every runtime login (apigateway, optional reader, writer, backfill,
--      deletion), both runtime groups (desirelines_ro_grp, desirelines_dml_grp),
--      and every role transitively granted to them lack SUPERUSER, BYPASSRLS,
--      CREATEROLE, CREATEDB, and desirelines_ddl_grp membership.
--   3. Every table in schema desirelines is explicitly classified as either
--      protected (7 tables) or exempt (3 non-tenant/metadata tables).
--   4. Every protected table is owned by desirelines_ddl_grp, has FORCE RLS
--      disabled, has zero PUBLIC privileges, and grants ro_grp and the read-only
--      logins (table-wide, per-column or directly) only SELECT on
--      the 4 API-readable tables (zero privileges on fences, tombstones, and
--      connection bindings).
--   5. No view without security_invoker=true and no materialized view in
--      desirelines is readable by PUBLIC or read-only roles.
--   6. Every SECURITY DEFINER function in desirelines pins
--      search_path=pg_catalog, pg_temp and denies EXECUTE to PUBLIC and
--      read-only roles.
--   7. Exact policy set (10 policies total across desirelines — no stray
--      permissive policies on ANY table) with verified qual and with_check
--      predicates.

DO $$
DECLARE
    rls_guc TEXT;
    expected_stage TEXT;
    login_name TEXT;
    role_rec RECORD;
    setting_rec RECORD;
    tbl TEXT;
    cls_rec RECORD;
    ro_role TEXT;
    unclassified_tbl TEXT;
    bad_view RECORD;
    bad_func RECORD;
    expected_policy RECORD;
    actual_policy RECORD;
    normalized_qual TEXT;
    expected_unqualified TEXT;
    expected_qualified TEXT;
    total_policy_count INTEGER;
    enabled_count INTEGER := 0;

    -- Canonical PostgreSQL 17 pg_policies.qual fragment (verified on Neon PG 17.12).
    -- Exact matching prevents substring bypasses such as `... OR true` or `user_id <> ...`.
    ro_tenant_predicate CONSTANT TEXT :=
        '( SELECT NULLIF(current_setting(''app.current_user_id''::text, true), ''''::text) AS "nullif")';

    protected_tables CONSTANT TEXT[] := ARRAY[
        'activities',
        'activity_routes',
        'activity_regions',
        'activity_external_ids',
        'activity_deletion_fences',
        'deleted_activities',
        'activity_connection_generations'
    ];
    api_readable_tables CONSTANT TEXT[] := ARRAY[
        'activities',
        'activity_routes',
        'activity_regions',
        'activity_external_ids'
    ];
    deny_ro_tables CONSTANT TEXT[] := ARRAY[
        'activity_deletion_fences',
        'deleted_activities',
        'activity_connection_generations'
    ];
    exempt_tables CONSTANT TEXT[] := ARRAY[
        'regions',
        'activity_connection_write_policy',
        'flyway_schema_history'
    ];
    runtime_logins CONSTANT TEXT[] := ARRAY[
        'apigateway', 'reader', 'writer', 'backfill', 'deletion'
    ];
BEGIN
    expected_stage := COALESCE(NULLIF(current_setting('app.expected_rls_stage', true), ''), 'any');
    IF expected_stage NOT IN ('any', 'stage1', 'stage2') THEN
        RAISE EXCEPTION 'invalid app.expected_rls_stage: %, expected any|stage1|stage2', expected_stage;
    END IF;

    -- 1. Session and persisted row_security settings.
    SELECT current_setting('row_security') INTO rls_guc;
    IF rls_guc <> 'on' THEN
        RAISE EXCEPTION 'row_security must be on, got %', rls_guc;
    END IF;

    FOR setting_rec IN
        SELECT COALESCE(r.rolname, '<database>') AS target, s AS setting
        FROM pg_db_role_setting drs
        LEFT JOIN pg_roles r ON r.oid = drs.setrole
        CROSS JOIN LATERAL unnest(drs.setconfig) AS s
        WHERE (drs.setdatabase = 0 OR drs.setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database()))
          AND (
              drs.setrole = 0
              OR r.rolname = ANY(runtime_logins || ARRAY['desirelines_ro_grp', 'desirelines_dml_grp'])
          )
          AND split_part(s, '=', 1) = 'row_security'
          AND NOT split_part(s, '=', 2)::boolean
    LOOP
        RAISE EXCEPTION 'persisted row_security override on %: %', setting_rec.target, setting_rec.setting;
    END LOOP;

    -- 2. Runtime logins, runtime groups, and all transitively granted roles.
    FOREACH login_name IN ARRAY runtime_logins LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = login_name) THEN
            IF login_name = 'reader' THEN
                RAISE NOTICE 'optional login reader does not exist, skipping';
                CONTINUE;
            END IF;
            RAISE EXCEPTION 'required runtime login % does not exist', login_name;
        END IF;

        IF pg_has_role(login_name, 'desirelines_ddl_grp', 'MEMBER') THEN
            RAISE EXCEPTION 'runtime login % must not be a member of desirelines_ddl_grp', login_name;
        END IF;

        -- Check the login itself AND every role transitively granted to it.
        FOR role_rec IN
            SELECT r.rolname, r.rolsuper, r.rolbypassrls, r.rolcreaterole, r.rolcreatedb
            FROM pg_roles r
            WHERE pg_has_role(login_name, r.oid, 'MEMBER')
        LOOP
            IF role_rec.rolsuper OR role_rec.rolbypassrls
               OR role_rec.rolcreaterole OR role_rec.rolcreatedb
            THEN
                RAISE EXCEPTION 'runtime login % inherits elevated attributes via role % (super=%, bypassrls=%, createrole=%, createdb=%)',
                    login_name, role_rec.rolname, role_rec.rolsuper,
                    role_rec.rolbypassrls, role_rec.rolcreaterole, role_rec.rolcreatedb;
            END IF;
        END LOOP;
    END LOOP;

    -- Check group roles directly (even if reader is absent or no login yet).
    FOR role_rec IN
        SELECT rolname, rolsuper, rolbypassrls, rolcreaterole, rolcreatedb
        FROM pg_roles
        WHERE rolname IN ('desirelines_ro_grp', 'desirelines_dml_grp')
    LOOP
        IF role_rec.rolsuper OR role_rec.rolbypassrls
           OR role_rec.rolcreaterole OR role_rec.rolcreatedb
        THEN
            RAISE EXCEPTION 'runtime group % has elevated attributes (super=%, bypassrls=%, createrole=%, createdb=%)',
                role_rec.rolname, role_rec.rolsuper, role_rec.rolbypassrls,
                role_rec.rolcreaterole, role_rec.rolcreatedb;
        END IF;
    END LOOP;

    -- Read-only logins must not hold DML group membership.
    FOREACH login_name IN ARRAY ARRAY['apigateway', 'reader'] LOOP
        IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = login_name)
           AND pg_has_role(login_name, 'desirelines_dml_grp', 'MEMBER')
        THEN
            RAISE EXCEPTION 'read-only login % must not be a member of desirelines_dml_grp', login_name;
        END IF;
    END LOOP;

    -- 3. Table classification exhaustiveness: no unclassified tables in desirelines.
    SELECT c.relname
    INTO unclassified_tbl
    FROM pg_class c
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = 'desirelines'
      AND c.relkind IN ('r', 'p')
      AND NOT (c.relname = ANY(protected_tables))
      AND NOT (c.relname = ANY(exempt_tables))
    LIMIT 1;

    IF unclassified_tbl IS NOT NULL THEN
        RAISE EXCEPTION 'unclassified table desirelines.%: add RLS policies or add to exempt_tables',
            unclassified_tbl;
    END IF;

    -- 4. Protected table ownership, RLS flags, and table-level privilege hygiene.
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

        IF has_any_column_privilege('public', 'desirelines.' || tbl,
                'SELECT, INSERT, UPDATE, REFERENCES')
           OR has_table_privilege('public', 'desirelines.' || tbl,
                'DELETE, TRUNCATE, TRIGGER, MAINTAIN') THEN
            RAISE EXCEPTION 'PUBLIC has unexpected privileges on desirelines.%', tbl;
        END IF;

        -- Check the logins as well as the group, to catch direct grants.
        -- has_any_column_privilege covers both table-wide and column grants.
        FOR ro_role IN
            SELECT rolname FROM pg_roles
            WHERE rolname IN ('desirelines_ro_grp', 'apigateway', 'reader')
        LOOP
            IF has_any_column_privilege(ro_role, 'desirelines.' || tbl,
                    'INSERT, UPDATE, REFERENCES')
               OR has_table_privilege(ro_role, 'desirelines.' || tbl,
                    'DELETE, TRUNCATE, TRIGGER, MAINTAIN')
               OR (tbl = ANY(deny_ro_tables)
                   AND has_any_column_privilege(ro_role, 'desirelines.' || tbl, 'SELECT'))
               OR (tbl = ANY(api_readable_tables)
                   AND NOT has_table_privilege(ro_role, 'desirelines.' || tbl, 'SELECT'))
            THEN
                RAISE EXCEPTION '% has unexpected privileges on desirelines.%', ro_role, tbl;
            END IF;
        END LOOP;

        IF cls_rec.relrowsecurity THEN
            enabled_count := enabled_count + 1;
        END IF;
    END LOOP;

    IF enabled_count <> 0 AND enabled_count <> array_length(protected_tables, 1) THEN
        RAISE EXCEPTION 'partial RLS activation detected (% of % tables enabled)',
            enabled_count, array_length(protected_tables, 1);
    END IF;
    IF expected_stage = 'stage1' AND enabled_count <> 0 THEN
        RAISE EXCEPTION 'expected stage1 (RLS disabled), but % tables have RLS enabled', enabled_count;
    END IF;
    IF expected_stage = 'stage2' AND enabled_count <> array_length(protected_tables, 1) THEN
        RAISE EXCEPTION 'expected stage2 (RLS active on all % tables), but only % enabled',
            array_length(protected_tables, 1), enabled_count;
    END IF;

    -- 5. Views and materialized views must not bypass RLS for read-only roles.
    FOR bad_view IN
        SELECT c.relname, c.relkind, c.reloptions
        FROM pg_class c
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'desirelines'
          AND c.relkind IN ('v', 'm')
          AND (
              has_table_privilege('public', c.oid, 'SELECT')
              OR has_table_privilege('desirelines_ro_grp', c.oid, 'SELECT')
              OR has_table_privilege('apigateway', c.oid, 'SELECT')
              OR (EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reader')
                  AND has_table_privilege('reader', c.oid, 'SELECT'))
          )
    LOOP
        IF bad_view.relkind = 'm' THEN
            RAISE EXCEPTION 'materialized view desirelines.% is readable by read-only/PUBLIC roles (bypasses RLS)',
                bad_view.relname;
        END IF;
        IF bad_view.reloptions IS NULL OR NOT ('security_invoker=true' = ANY(bad_view.reloptions)) THEN
            RAISE EXCEPTION 'view desirelines.% is readable by read-only/PUBLIC roles without security_invoker=true',
                bad_view.relname;
        END IF;
    END LOOP;

    -- 6. SECURITY DEFINER functions must pin search_path and deny PUBLIC/ro_grp EXECUTE.
    FOR bad_func IN
        SELECT p.oid, p.proname, p.proconfig
        FROM pg_proc p
        JOIN pg_namespace n ON n.oid = p.pronamespace
        WHERE n.nspname = 'desirelines'
          AND p.prosecdef = TRUE
    LOOP
        IF bad_func.proconfig IS NULL
           OR NOT ('search_path=pg_catalog, pg_temp' = ANY(bad_func.proconfig))
        THEN
            RAISE EXCEPTION 'SECURITY DEFINER function desirelines.% must pin search_path=pg_catalog, pg_temp',
                bad_func.proname;
        END IF;

        IF has_function_privilege('public', bad_func.oid, 'EXECUTE')
           OR has_function_privilege('desirelines_ro_grp', bad_func.oid, 'EXECUTE')
           OR has_function_privilege('apigateway', bad_func.oid, 'EXECUTE')
           OR (EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'reader')
               AND has_function_privilege('reader', bad_func.oid, 'EXECUTE'))
        THEN
            RAISE EXCEPTION 'SECURITY DEFINER function desirelines.% is executable by PUBLIC or read-only roles',
                bad_func.proname;
        END IF;
    END LOOP;

    -- 7. Exact policy set (10 policies total) and predicate verification.
    SELECT count(*)
    INTO total_policy_count
    FROM pg_policies
    WHERE schemaname = 'desirelines';

    IF total_policy_count <> 10 THEN
        RAISE EXCEPTION 'unexpected total policy count in schema desirelines: got %, expected 10',
            total_policy_count;
    END IF;

    FOR expected_policy IN
        SELECT * FROM (VALUES
            ('activities',               'activities_ro_tenant_isolation',            'SELECT', 'desirelines_ro_grp',  TRUE,  FALSE),
            ('activities',               'activities_dml_full_access',                'ALL',    'desirelines_dml_grp', FALSE, FALSE),
            ('activity_routes',          'activity_routes_ro_tenant_isolation',       'SELECT', 'desirelines_ro_grp',  TRUE,  TRUE),
            ('activity_routes',          'activity_routes_dml_full_access',           'ALL',    'desirelines_dml_grp', FALSE, FALSE),
            ('activity_regions',         'activity_regions_ro_tenant_isolation',      'SELECT', 'desirelines_ro_grp',  TRUE,  TRUE),
            ('activity_regions',         'activity_regions_dml_full_access',          'ALL',    'desirelines_dml_grp', FALSE, FALSE),
            ('activity_external_ids',    'activity_external_ids_ro_tenant_isolation', 'SELECT', 'desirelines_ro_grp',  TRUE,  TRUE),
            ('activity_external_ids',    'activity_external_ids_dml_full_access',     'ALL',    'desirelines_dml_grp', FALSE, FALSE),
            ('activity_deletion_fences', 'activity_deletion_fences_dml_full_access',  'ALL',    'desirelines_dml_grp', FALSE, FALSE),
            ('deleted_activities',       'deleted_activities_dml_full_access',        'ALL',    'desirelines_dml_grp', FALSE, FALSE)
        ) AS p (tablename, policyname, cmd, role_name, is_ro_tenant, is_child_table)
    LOOP
        SELECT permissive, cmd, roles, qual, with_check
        INTO actual_policy
        FROM pg_policies
        WHERE schemaname = 'desirelines'
          AND tablename = expected_policy.tablename
          AND policyname = expected_policy.policyname;

        IF NOT FOUND
           OR actual_policy.permissive <> 'PERMISSIVE'
           OR actual_policy.cmd <> expected_policy.cmd
           OR actual_policy.roles <> ARRAY[expected_policy.role_name]::name[]
        THEN
            RAISE EXCEPTION 'missing or mismatched policy %.% (% TO %)',
                expected_policy.tablename, expected_policy.policyname,
                expected_policy.cmd, expected_policy.role_name;
        END IF;

        IF expected_policy.is_ro_tenant THEN
            normalized_qual := regexp_replace(btrim(COALESCE(actual_policy.qual, '')), '\s+', ' ', 'g');
            IF expected_policy.is_child_table THEN
                expected_unqualified := '(EXISTS ( SELECT 1 FROM activities a WHERE ((a.id = '
                    || expected_policy.tablename
                    || '.activity_id) AND ((a.user_id)::text = '
                    || ro_tenant_predicate || '))))';
                expected_qualified := '(EXISTS ( SELECT 1 FROM desirelines.activities a WHERE ((a.id = '
                    || expected_policy.tablename
                    || '.activity_id) AND ((a.user_id)::text = '
                    || ro_tenant_predicate || '))))';
            ELSE
                expected_unqualified := '((user_id)::text = ' || ro_tenant_predicate || ')';
                expected_qualified := expected_unqualified;
            END IF;

            IF actual_policy.qual IS NULL
               OR actual_policy.with_check IS NOT NULL
               OR normalized_qual NOT IN (expected_unqualified, expected_qualified)
            THEN
                RAISE EXCEPTION 'policy %.% has weakened or unexpected predicate: qual=% with_check=%',
                    expected_policy.tablename, expected_policy.policyname,
                    actual_policy.qual, actual_policy.with_check;
            END IF;
        ELSE
            IF actual_policy.qual IS DISTINCT FROM 'true'
               OR actual_policy.with_check IS DISTINCT FROM 'true'
            THEN
                RAISE EXCEPTION 'DML policy %.% has unexpected predicate: qual=% with_check=%',
                    expected_policy.tablename, expected_policy.policyname,
                    actual_policy.qual, actual_policy.with_check;
            END IF;
        END IF;
    END LOOP;

    IF enabled_count = 0 THEN
        RAISE NOTICE 'RLS readiness verified: stage 1 (policies prepared, RLS not yet enabled on % tables)',
            array_length(protected_tables, 1);
    ELSE
        RAISE NOTICE 'RLS readiness verified: stage 2 (RLS active on all % protected tables)',
            enabled_count;
    END IF;
END;
$$;
