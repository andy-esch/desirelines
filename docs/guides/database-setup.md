# Database Setup Playbook

Step-by-step guide for setting up a new PostgreSQL database (Neon).

## Prerequisites

- Neon account with project created
- `gcloud` CLI authenticated
- `psql` from libpq 16 or later (needed for `sslrootcert=system`)

## 1. Create Database in Neon Console

1. Go to [Neon Console](https://console.neon.tech)
2. Create new project or use existing
3. Note the **pooled** connection string (hostname ends in `-pooler`) for the
   services and the **direct** one (same hostname without it) for Flyway and
   admin
4. Copy the `neondb_owner` password

## 2. Create Role Groups (as neondb_owner)

Connect as `neondb_owner`:

```sql
-- Role groups (NOLOGIN - these are permission containers)
CREATE ROLE desirelines_ddl_grp NOINHERIT;
CREATE ROLE desirelines_dml_grp NOINHERIT;
CREATE ROLE desirelines_ro_grp NOINHERIT;

-- Verify
\du desirelines_*
```

## 3. Create Schemas and Extensions (as neondb_owner)

```sql
-- Create schemas
CREATE SCHEMA IF NOT EXISTS desirelines;
CREATE SCHEMA IF NOT EXISTS extensions;

-- Install PostGIS (requires superuser, can't be done by Flyway)
CREATE EXTENSION IF NOT EXISTS postgis SCHEMA extensions;

-- Transfer ownership to ddl_grp (requires membership first)
GRANT desirelines_ddl_grp TO neondb_owner;
ALTER SCHEMA desirelines OWNER TO desirelines_ddl_grp;
ALTER SCHEMA extensions OWNER TO desirelines_ddl_grp;

-- Grant usage to other role groups
GRANT USAGE ON SCHEMA desirelines TO desirelines_dml_grp, desirelines_ro_grp;
GRANT USAGE ON SCHEMA extensions TO desirelines_dml_grp, desirelines_ro_grp;

-- Verify
\dn
SELECT extensions.PostGIS_Version();
```

## 4. Create Login Roles

Still as `neondb_owner`, create service accounts. This script is in [`scripts/create-login-roles.sql`](../../schemas/database/scripts/create-login-roles.sql) (production reference) and [`local/init-roles.sql`](../../schemas/database/local/init-roles.sql) (local dev with hardcoded passwords).

```sql
-- Flyway (runs migrations)
CREATE ROLE flyway WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_ddl_grp TO flyway;
ALTER ROLE flyway SET search_path = desirelines, extensions, public;

-- postgres-writer service
CREATE ROLE writer WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_dml_grp TO writer;
ALTER ROLE writer SET search_path = desirelines, extensions, public;

-- apigateway service (read-only)
CREATE ROLE apigateway WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_ro_grp TO apigateway;
ALTER ROLE apigateway SET search_path = desirelines, extensions, public;

-- reader (general read-only access)
CREATE ROLE reader WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_ro_grp TO reader;
ALTER ROLE reader SET search_path = desirelines, extensions, public;

-- Admin (manual ops)
CREATE ROLE admin WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_ddl_grp TO admin;
ALTER ROLE admin SET search_path = desirelines, extensions, public;
```

## 5. Store Credentials in Infisical

Connection strings are stored in Infisical and synced to GCP Secret Manager.

1. **Add connection strings to Infisical** (`/backend/secrets` folder, `dev` or `prod` environment):

   | Secret Name | Value Format |
   |-------------|--------------|
   | `POSTGRES_CONN_FLYWAY` | `postgresql://flyway:PASSWORD@HOST/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=flyway` |
   | `POSTGRES_CONN_WRITER` | `postgresql://writer:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=postgres-writer` |
   | `POSTGRES_CONN_APIGATEWAY` | `postgresql://apigateway:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=apigateway` |
   | `POSTGRES_CONN_READER` | `postgresql://reader:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=reader` |
   | `POSTGRES_CONN_ADMIN` | `postgresql://admin:PASSWORD@HOST/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=admin` |

   - **Scheme:** `postgresql://`; the services and scripts reject `postgres://`.
   - **Endpoint:** `HOST-pooler` is pooled, `HOST` direct (see
     [Connection Pooling](#connection-pooling)).
   - **TLS:** `sslmode=verify-full` checks Neon's certificate and hostname
     (`require` accepts any certificate); `sslrootcert=system` trusts the OS CA
     bundle. Outside local dev the services refuse to start with anything weaker.
   - **Flyway:** `migrate.sh` and the deploy pipeline translate these
     parameters to pgjdbc's names (`scripts/database/jdbc-url.sh`), mapping
     `sslrootcert=system` to the JVM's trust store, and refuse any they can't
     translate.

2. **Verify sync to GCP Secret Manager**:

   ```bash
   gcloud secrets list --project=desirelines-dev --filter="name:INFISICAL_POSTGRES"
   ```

See [secrets.md](./secrets.md) for details on secrets management.

## 6. Run Migrations

```bash
# Check status first
just db-migrate dev info

# Run migrations
just db-migrate dev

# Verify tables created
just db-connect dev
\dt desirelines.*
```

## 7. Verify Service Connectivity

```bash
# Test apigateway role (read-only)
psql "postgresql://apigateway:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require" \
  -c "SELECT count(*) FROM desirelines.activities;"

# Test writer role (should be able to insert)
psql "postgresql://writer:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require" \
  -c "SELECT count(*) FROM desirelines.activities;"
```

## Quick Reference

| Role         | Group   | Purpose                   |
| ------------ | ------- | ------------------------- |
| `flyway`     | ddl_grp | Migrations                |
| `writer`     | dml_grp | postgres-writer service   |
| `apigateway` | ro_grp  | API Gateway (read-only)   |
| `reader`     | ro_grp  | General read-only access  |
| `admin`      | ddl_grp | Manual admin access       |

| Just Recipe            | Description              |
| ---------------------- | ------------------------ |
| `db-migrate dev`       | Run migrations (dev)     |
| `db-migrate dev info`  | Check migration status   |
| `db-connect dev`       | Connect psql (read-only) |
| `db-connect dev admin` | Connect psql (admin)     |

## Connection Pooling

Neon's `-pooler` endpoints have built-in PgBouncer. The `postgres-writer` service auto-detects this and disables client-side pooling to avoid the "pool on pool" anti-pattern.

The pooler runs PgBouncer in transaction mode, so session state (`SET`,
session advisory locks, SQL `PREPARE`) doesn't persist between transactions.
Migrations, `pg_dump`/`pg_restore` and interactive admin work need a real
session, so the `flyway` and `admin` connection strings use the direct
endpoint, as Neon recommends.

**How it works:**

- Hostname contains `-pooler` → uses `NullPool` (Neon handles pooling)
- No `-pooler` in hostname → uses `QueuePool` (client-side pooling)

**Migrating to another provider?** Set `POSTGRES_POOL_STRATEGY`:

- `external` - You have PgBouncer or similar (uses NullPool)
- `internal` - Direct connection without external pooler (uses QueuePool)
- `auto` - Detect from hostname (default)

See [stravapipe README](../../packages/stravapipe/README.md#postgresql-connection-pooling) for full configuration options.
