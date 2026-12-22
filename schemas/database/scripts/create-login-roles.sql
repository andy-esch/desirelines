-- PRODUCTION REFERENCE: Login roles for Desirelines services.
-- Copy and run manually in Neon console (dev and prod separately).
-- Replace GENERATE_SECURE_32CHAR_PASSWORD with actual secure passwords.
--
-- These are LOGIN roles (can authenticate), unlike role GROUPS (NOLOGIN).
-- Role groups must be created first - see docs/guides/database-setup.md Section 2.
--
-- After migrations, run scripts/grant-activity-connection-access.sql to give the
-- activity logins their connection-fence functions.
--
-- See: local/init-roles.sql for the local dev equivalent (with hardcoded passwords)
--
-- Connection strings are stored in Infisical (/backend/secrets) and synced to
-- GCP Secret Manager under the same names. See docs/guides/secrets.md.

-- =============================================================================
-- Flyway migrations (DDL via ddl_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_FLYWAY
-- =============================================================================
CREATE ROLE flyway WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_ddl_grp TO flyway;
ALTER ROLE flyway SET search_path = desirelines, extensions, public;
COMMENT ON ROLE flyway IS 'Flyway database migrations';

-- =============================================================================
-- postgres-writer service (read/write via dml_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_WRITER
-- =============================================================================
CREATE ROLE writer WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_dml_grp TO writer;
ALTER ROLE writer SET search_path = desirelines, extensions, public;
COMMENT ON ROLE writer IS 'postgres-writer Cloud Run service';

-- =============================================================================
-- backfill job (read/write via dml_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_BACKFILL
-- =============================================================================
CREATE ROLE backfill WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_dml_grp TO backfill;
ALTER ROLE backfill SET search_path = desirelines, extensions, public;
COMMENT ON ROLE backfill IS 'backfill Cloud Run job';

-- =============================================================================
-- deletion-service (read/write via dml_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_DELETION
-- =============================================================================
CREATE ROLE deletion WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_dml_grp TO deletion;
ALTER ROLE deletion SET search_path = desirelines, extensions, public;
COMMENT ON ROLE deletion IS 'deletion-service Cloud Run service';

-- =============================================================================
-- apigateway service (read-only via ro_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_APIGATEWAY
-- =============================================================================
CREATE ROLE apigateway WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_ro_grp TO apigateway;
ALTER ROLE apigateway SET search_path = desirelines, extensions, public;
COMMENT ON ROLE apigateway IS 'apigateway Cloud Run service (read-only)';

-- =============================================================================
-- Reader (general read-only access via ro_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_READER
-- =============================================================================
CREATE ROLE reader WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_ro_grp TO reader;
ALTER ROLE reader SET search_path = desirelines, extensions, public;
COMMENT ON ROLE reader IS 'General read-only access';

-- =============================================================================
-- Admin access for manual operations (DDL via ddl_grp)
-- Infisical: INFISICAL_POSTGRES_CONN_ADMIN
-- =============================================================================
CREATE ROLE admin WITH LOGIN PASSWORD 'GENERATE_SECURE_32CHAR_PASSWORD';
GRANT desirelines_ddl_grp TO admin;
ALTER ROLE admin SET search_path = desirelines, extensions, public;
COMMENT ON ROLE admin IS 'Manual admin access (psql, debugging)';
