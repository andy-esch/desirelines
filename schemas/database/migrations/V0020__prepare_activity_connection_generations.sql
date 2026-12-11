-- Prepare private storage for the active PostgreSQL connection binding.
SET ROLE desirelines_ddl_grp;
SET LOCAL lock_timeout = '5s';

CREATE TABLE desirelines.activity_connection_generations (
    source            TEXT NOT NULL CHECK (source <> ''),
    external_owner_id TEXT NOT NULL CHECK (external_owner_id <> ''),
    user_id           TEXT NOT NULL CHECK (char_length(user_id) BETWEEN 1 AND 128),
    generation        TEXT COLLATE "C" NOT NULL CHECK (generation <> ''),
    PRIMARY KEY (source, external_owner_id)
);

COMMENT ON TABLE desirelines.activity_connection_generations IS
    'Prepared storage for one active PostgreSQL binding per provider account.';
COMMENT ON COLUMN desirelines.activity_connection_generations.generation IS
    'Exact Firestore lookup creation timestamp in canonical UTC RFC 3339. '
    'Keep full precision for equality checks.';

-- Override V0001's default table grants in the same migration transaction.
REVOKE ALL ON TABLE desirelines.activity_connection_generations
    FROM PUBLIC, desirelines_dml_grp, desirelines_ro_grp;

RESET ROLE;
