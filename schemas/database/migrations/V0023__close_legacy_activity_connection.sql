-- Legacy account cleanup runs before scoped disconnect is enabled. Close the
-- captured binding in the same transaction as the UID-wide activity purge.
SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

CREATE FUNCTION desirelines.close_legacy_activity_connection(
    p_source TEXT, p_external_owner_id TEXT, p_user_id TEXT, p_generation TEXT
) RETURNS BOOLEAN
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF NULLIF(p_source, '') IS NULL OR NULLIF(p_external_owner_id, '') IS NULL
        OR NULLIF(p_user_id, '') IS NULL THEN
        RAISE EXCEPTION 'legacy cleanup requires a provider account and UID';
    END IF;

    PERFORM desirelines.lock_activity_connection(p_source, p_external_owner_id, TRUE);

    -- A UID-wide purge must not cross a different connection. A V1 delivery
    -- cannot prove a generation, so it can only clean up an unbound account.
    IF EXISTS (
        SELECT 1 FROM desirelines.activity_connection_generations
        WHERE (user_id = p_user_id
               OR (source = p_source AND external_owner_id = p_external_owner_id))
          AND (source, external_owner_id, user_id, generation)
              IS DISTINCT FROM (p_source, p_external_owner_id, p_user_id, p_generation)
    ) THEN
        RETURN FALSE;
    END IF;

    -- An absent binding is valid before bootstrap and on retry after commit.
    DELETE FROM desirelines.activity_connection_generations
    WHERE source = p_source AND external_owner_id = p_external_owner_id
      AND user_id = p_user_id AND generation = p_generation;
    RETURN TRUE;
END;
$$;

REVOKE ALL ON FUNCTION desirelines.close_legacy_activity_connection(TEXT, TEXT, TEXT, TEXT)
    FROM PUBLIC, desirelines_dml_grp, desirelines_ro_grp;

-- Existing deployments already grant scoped closure to the deletion login.
-- Fresh installs can create their logins later via the separate grant script.
DO $$
BEGIN
    IF EXISTS (
        SELECT FROM pg_roles
        WHERE rolname = 'deletion'
          AND has_function_privilege(oid,
              'desirelines.purge_activity_connection(text,text,text,text)', 'EXECUTE')
    ) THEN
        GRANT EXECUTE ON FUNCTION desirelines.close_legacy_activity_connection(TEXT, TEXT, TEXT, TEXT)
            TO deletion;
    END IF;
END;
$$;

RESET ROLE;
