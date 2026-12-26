-- Grant the activity logins their connection-fence functions, then check the
-- effective privileges of every runtime login. The reader login is optional.
--
-- Run as admin after migrations and after creating the logins:
--   ./scripts/database/connect.sh dev --admin \
--     < schemas/database/scripts/grant-activity-connection-access.sql
-- connect.sh runs it as one transaction, so a failed check leaves no grants.
-- Local compose applies it through Flyway. It is safe to rerun. Rerun it if a
-- migration drops and recreates one of these functions, which discards grants.
--
-- Opening a connection is an INSERT into activity_connection_generations. Only
-- desirelines_ddl_grp (the operator's admin login) can do that.
SET ROLE desirelines_ddl_grp;

GRANT EXECUTE ON FUNCTION
    desirelines.require_activity_connection_generation(TEXT, TEXT, TEXT, TEXT)
    TO writer, backfill;
GRANT EXECUTE ON FUNCTION
    desirelines.purge_activity_connection(TEXT, TEXT, TEXT, TEXT),
    desirelines.close_legacy_activity_connection(TEXT, TEXT, TEXT, TEXT)
    TO deletion;

RESET ROLE;

DO $$
DECLARE
    bindings CONSTANT TEXT := 'desirelines.activity_connection_generations';
    checked RECORD;
    data_table TEXT;
BEGIN
    FOR checked IN
        SELECT * FROM (VALUES
            ('writer',     TRUE,  FALSE, TRUE),
            ('backfill',   TRUE,  FALSE, TRUE),
            ('deletion',   FALSE, TRUE,  TRUE),
            ('apigateway', FALSE, FALSE, FALSE),
            ('reader',     FALSE, FALSE, FALSE)
        ) AS expected (login, can_check, can_close, can_write)
    LOOP
        -- No service uses reader, so an environment can leave it out. Any other
        -- missing login is an error.
        IF checked.login = 'reader'
           AND NOT EXISTS (SELECT FROM pg_roles WHERE rolname = checked.login)
        THEN
            RAISE NOTICE 'login reader does not exist, skipping its checks';
            CONTINUE;
        END IF;

        IF has_function_privilege(checked.login,
               'desirelines.require_activity_connection_generation(text,text,text,text)', 'EXECUTE')
               <> checked.can_check
           OR has_function_privilege(checked.login,
               'desirelines.purge_activity_connection(text,text,text,text)', 'EXECUTE')
               <> checked.can_close
           OR has_function_privilege(checked.login,
               'desirelines.close_legacy_activity_connection(text,text,text,text)', 'EXECUTE')
               <> checked.can_close
           OR has_function_privilege(checked.login,
               'desirelines.lock_activity_connection(text,text,boolean)', 'EXECUTE')
        THEN
            RAISE EXCEPTION 'login % has unexpected connection function access', checked.login;
        END IF;

        IF has_table_privilege(checked.login, bindings,
               'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER, MAINTAIN')
           OR has_any_column_privilege(checked.login, bindings,
               'SELECT, INSERT, UPDATE, REFERENCES')
           OR pg_has_role(checked.login, 'desirelines_ddl_grp', 'MEMBER')
        THEN
            RAISE EXCEPTION 'login % can reach connection bindings directly', checked.login;
        END IF;

        FOREACH data_table IN ARRAY ARRAY[
            'activities', 'activity_external_ids', 'activity_routes',
            'activity_regions'
        ] LOOP
            IF NOT has_table_privilege(checked.login, 'desirelines.' || data_table, 'SELECT')
               OR has_table_privilege(checked.login, 'desirelines.' || data_table, 'INSERT')
                   <> checked.can_write
               OR has_table_privilege(checked.login, 'desirelines.' || data_table, 'UPDATE')
                   <> checked.can_write
               OR has_table_privilege(checked.login, 'desirelines.' || data_table, 'DELETE')
                   <> checked.can_write
            THEN
                RAISE EXCEPTION 'login % has unexpected access to %', checked.login, data_table;
            END IF;
        END LOOP;

        -- Deletion fences and historical tombstones are write-pipeline tables;
        -- V0024 revokes SELECT from desirelines_ro_grp so read-only logins cannot reach them.
        FOREACH data_table IN ARRAY ARRAY[
            'activity_deletion_fences', 'deleted_activities'
        ] LOOP
            IF has_table_privilege(checked.login, 'desirelines.' || data_table, 'SELECT')
                   <> checked.can_write
               OR has_table_privilege(checked.login, 'desirelines.' || data_table, 'INSERT')
                   <> checked.can_write
               OR has_table_privilege(checked.login, 'desirelines.' || data_table, 'UPDATE')
                   <> checked.can_write
               OR has_table_privilege(checked.login, 'desirelines.' || data_table, 'DELETE')
                   <> checked.can_write
            THEN
                RAISE EXCEPTION 'login % has unexpected access to %', checked.login, data_table;
            END IF;
        END LOOP;
    END LOOP;
    RAISE NOTICE 'activity login privileges verified';
END;
$$;
