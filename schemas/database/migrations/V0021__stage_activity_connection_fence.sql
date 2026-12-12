SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

CREATE FUNCTION desirelines.lock_activity_connection(
    p_source TEXT, p_external_owner_id TEXT, p_exclusive BOOLEAN
) RETURNS VOID
LANGUAGE plpgsql VOLATILE STRICT
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    -- The two-integer key space is separate from the bigint per-activity locks.
    lock_namespace CONSTANT INTEGER := hashtext('desirelines.activity_connection_generations');
    lock_key CONSTANT INTEGER := hashtext(jsonb_build_array(p_source, p_external_owner_id)::TEXT);
BEGIN
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'activity connection locking requires read committed isolation';
    END IF;

    IF p_exclusive THEN
        PERFORM pg_advisory_xact_lock(lock_namespace, lock_key);
    ELSE
        PERFORM pg_advisory_xact_lock_shared(lock_namespace, lock_key);
    END IF;
END;
$$;

CREATE FUNCTION desirelines.require_activity_connection_generation(
    p_source TEXT, p_external_owner_id TEXT, p_user_id TEXT, p_generation TEXT
) RETURNS VOID
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    IF NULLIF(p_source, '') IS NULL OR NULLIF(p_external_owner_id, '') IS NULL
        OR NULLIF(p_user_id, '') IS NULL OR NULLIF(p_generation, '') IS NULL
    THEN
        RAISE EXCEPTION 'activity connection requires a complete binding' USING ERRCODE = '22023';
    END IF;

    PERFORM desirelines.lock_activity_connection(p_source, p_external_owner_id, FALSE);
    -- Read in a separate statement for a fresh snapshot after any lock wait.
    IF NOT EXISTS (
        SELECT 1 FROM desirelines.activity_connection_generations
        WHERE source = p_source AND external_owner_id = p_external_owner_id
          AND user_id = p_user_id AND generation = p_generation
    ) THEN
        RAISE EXCEPTION 'activity connection generation does not match';
    END IF;
END;
$$;

CREATE FUNCTION desirelines.purge_activity_connection(
    p_source TEXT, p_external_owner_id TEXT, p_user_id TEXT, p_generation TEXT
) RETURNS BIGINT
LANGUAGE plpgsql VOLATILE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    binding_matches BOOLEAN;
    has_owned_activities BOOLEAN;
    deleted_count BIGINT;
BEGIN
    IF NULLIF(p_source, '') IS NULL OR NULLIF(p_external_owner_id, '') IS NULL
        OR NULLIF(p_user_id, '') IS NULL OR NULLIF(p_generation, '') IS NULL
    THEN
        RAISE EXCEPTION 'activity connection requires a complete binding' USING ERRCODE = '22023';
    END IF;

    PERFORM desirelines.lock_activity_connection(p_source, p_external_owner_id, TRUE);
    SELECT user_id = p_user_id AND generation = p_generation INTO binding_matches
    FROM desirelines.activity_connection_generations
    WHERE source = p_source AND external_owner_id = p_external_owner_id;
    IF binding_matches IS FALSE THEN
        RAISE EXCEPTION 'activity connection generation does not match';
    END IF;

    -- Match the full-account purge's mapping lock order within this source.
    PERFORM 1 FROM desirelines.activity_external_ids m
    JOIN desirelines.activities a ON a.id = m.activity_id
    WHERE m.source = p_source AND m.external_owner_id = p_external_owner_id
      AND a.user_id = p_user_id
    ORDER BY m.external_id COLLATE "C"
    FOR UPDATE OF m;
    has_owned_activities := FOUND;

    -- Require reconciliation when ownership is unknown or a cascade could
    -- remove another connection's alias.
    IF EXISTS (
        SELECT 1 FROM desirelines.activities a
        LEFT JOIN desirelines.activity_external_ids m
            ON m.activity_id = a.id AND m.source = p_source
        WHERE a.user_id = p_user_id
          AND (a.source = p_source OR m.activity_id IS NOT NULL)
          AND NULLIF(m.external_owner_id, '') IS NULL
    ) OR EXISTS (
        SELECT 1 FROM desirelines.activity_external_ids m
        JOIN desirelines.activities a ON a.id = m.activity_id
        WHERE m.source = p_source AND m.external_owner_id = p_external_owner_id
          AND a.user_id = p_user_id
          AND (a.source <> p_source OR EXISTS (
              SELECT 1 FROM desirelines.activity_external_ids alias
              WHERE alias.activity_id = a.id
                AND (alias.source, alias.external_owner_id)
                    IS DISTINCT FROM (p_source, p_external_owner_id)
          ))
    ) THEN
        RAISE EXCEPTION 'activity connection has ambiguous mappings';
    END IF;

    -- A retry after commit may see no binding. Check for a completed purge.
    IF binding_matches IS NULL THEN
        IF has_owned_activities OR EXISTS (
            SELECT 1 FROM desirelines.activity_deletion_fences
            WHERE source = p_source AND external_owner_id = p_external_owner_id
              AND user_id = p_user_id
        ) THEN
            RAISE EXCEPTION 'activity connection binding is missing with scoped data remaining';
        END IF;
        RETURN 0;
    END IF;

    DELETE FROM desirelines.activities a
    USING desirelines.activity_external_ids m
    WHERE a.id = m.activity_id AND a.user_id = p_user_id AND a.source = p_source
      AND m.source = p_source AND m.external_owner_id = p_external_owner_id;
    GET DIAGNOSTICS deleted_count = ROW_COUNT;

    DELETE FROM desirelines.activity_deletion_fences
    WHERE source = p_source AND external_owner_id = p_external_owner_id AND user_id = p_user_id;

    DELETE FROM desirelines.activity_connection_generations
    WHERE source = p_source AND external_owner_id = p_external_owner_id;

    RETURN deleted_count;
END;
$$;

REVOKE ALL ON FUNCTION desirelines.lock_activity_connection(TEXT, TEXT, BOOLEAN),
    desirelines.require_activity_connection_generation(TEXT, TEXT, TEXT, TEXT),
    desirelines.purge_activity_connection(TEXT, TEXT, TEXT, TEXT)
    FROM PUBLIC, desirelines_dml_grp, desirelines_ro_grp;

RESET ROLE;
