SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

-- The operator owns this singleton. Stage compatible writers before enabling it.
CREATE TABLE desirelines.activity_connection_write_policy (
    singleton BOOLEAN PRIMARY KEY CHECK (singleton),
    enforce_generation BOOLEAN NOT NULL
);
INSERT INTO desirelines.activity_connection_write_policy VALUES (TRUE, FALSE);
REVOKE ALL ON TABLE desirelines.activity_connection_write_policy
    FROM PUBLIC, desirelines_dml_grp, desirelines_ro_grp;
GRANT SELECT ON TABLE desirelines.activity_connection_write_policy TO desirelines_dml_grp;

CREATE FUNCTION desirelines.guard_activity_connection_write(
    p_source TEXT, p_external_owner_id TEXT, p_user_id TEXT, p_generation TEXT
) RETURNS VOID
LANGUAGE plpgsql VOLATILE SECURITY INVOKER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    enforce BOOLEAN;
BEGIN
    SELECT enforce_generation INTO STRICT enforce
    FROM desirelines.activity_connection_write_policy WHERE singleton;

    IF enforce THEN
        -- Keep the existing generation-check grant as the permission boundary.
        PERFORM desirelines.require_activity_connection_generation(
            p_source, p_external_owner_id, p_user_id, p_generation
        );
    END IF;
END;
$$;

REVOKE ALL ON FUNCTION desirelines.guard_activity_connection_write(TEXT, TEXT, TEXT, TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION desirelines.guard_activity_connection_write(TEXT, TEXT, TEXT, TEXT)
    TO desirelines_dml_grp;

RESET ROLE;
