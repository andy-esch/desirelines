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

-- backfill job
CREATE ROLE backfill WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_dml_grp TO backfill;
ALTER ROLE backfill SET search_path = desirelines, extensions, public;

-- deletion-service
CREATE ROLE deletion WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_dml_grp TO deletion;
ALTER ROLE deletion SET search_path = desirelines, extensions, public;

-- apigateway service (read-only)
CREATE ROLE apigateway WITH LOGIN PASSWORD 'GENERATE_32CHAR';
GRANT desirelines_ro_grp TO apigateway;
ALTER ROLE apigateway SET search_path = desirelines, extensions, public;

-- reader (general read-only access; optional, no service uses it)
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

1. **Add connection strings to Infisical** (`/backend/secrets` folder, `dev` or `prod` environment).
   The sync copies key names unchanged, so include the `INFISICAL_` prefix:

   | Secret Name | Value Format |
   |-------------|--------------|
   | `INFISICAL_POSTGRES_CONN_FLYWAY` | `postgresql://flyway:PASSWORD@HOST/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=flyway` |
   | `INFISICAL_POSTGRES_CONN_WRITER` | `postgresql://writer:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=postgres-writer` |
   | `INFISICAL_POSTGRES_CONN_BACKFILL` | `postgresql://backfill:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=backfill` |
   | `INFISICAL_POSTGRES_CONN_DELETION` | `postgresql://deletion:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=deletion-service` |
   | `INFISICAL_POSTGRES_CONN_APIGATEWAY` | `postgresql://apigateway:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=apigateway` |
   | `INFISICAL_POSTGRES_CONN_READER` | `postgresql://reader:PASSWORD@HOST-pooler/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=reader` |
   | `INFISICAL_POSTGRES_CONN_ADMIN` | `postgresql://admin:PASSWORD@HOST/desirelines?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=admin` |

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

Then grant the activity logins their connection-fence functions. The script is
safe to rerun. If any runtime login has more or less access than the table in
[Activity logins](#activity-logins), it exits nonzero and leaves no new grants.
Every login in that table must exist except `reader`:

```bash
./scripts/database/connect.sh dev --admin \
  < schemas/database/scripts/grant-activity-connection-access.sql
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
| `backfill`   | dml_grp | backfill job              |
| `deletion`   | dml_grp | deletion-service          |
| `apigateway` | ro_grp  | API Gateway (read-only)   |
| `reader`     | ro_grp  | General read-only access  |
| `admin`      | ddl_grp | Manual admin access       |

| Just Recipe            | Description              |
| ---------------------- | ------------------------ |
| `db-migrate dev`       | Run migrations (dev)     |
| `db-migrate dev info`  | Check migration status   |
| `db-connect dev`       | Connect psql (read-only) |
| `db-connect dev admin` | Connect psql (admin)     |

## Activity logins

Three workloads write activity data, each with its own login. All three have
the `dml_grp` table access. They differ in which functions they can call on the
[connection fence](../../schemas/database/migrations/V0021__stage_activity_connection_fence.sql):

| Login | Check a generation | Close a connection | Open a connection |
| --- | --- | --- | --- |
| `writer`, `backfill` | Yes | No | No |
| `deletion` | No | Yes | No |
| `apigateway`, `reader` | No | No | No |
| `admin` (operator) | Yes | Yes | Yes |

Each workload can read only its own secret, so the three passwords can be
rotated separately. In a new environment, create the logins
([section 4](#4-create-login-roles)), store their connection strings
([section 5](#5-store-credentials-in-infisical)) and run the
[grant script](#6-run-migrations).

### Check the logins

Compare each stored connection string with the environment's reviewed target,
which is `verification.postgres_target` in the deployment repository's
`environments/ENV/identity-bootstrap.json`. A login name alone also matches on
the wrong Neon branch.

```bash
for login in writer backfill deletion; do
  ./scripts/database/connect.sh dev --$login --verify HOST-pooler:5432/desirelines || break
done
```

Deletion-service `/ready` checks only BigQuery and Firestore, so it says nothing
about its PostgreSQL login.

### Recover a secret the sync recreated

The `infisical-sync` service account holds least-privilege permissions
(`secretmanager.viewer` plus `INFISICAL_`-conditioned `secretVersionManager` and
`secretAccessor`) and cannot create or delete secret containers — Terraform owns
container lifecycle, and Infisical's sync should keep **Disable Secret Deletion**
enabled. If a secret container was deleted and recreated manually (or by an older
over-privileged sync configuration), the workload fails with "permission denied"
on the secret:

1. In Infisical, turn off auto-sync for this environment's Secret Manager sync,
   and check that the key has a value. No other secret change reaches this
   environment until step 4.
2. Run a Terraform plan. It should only restore the missing secret, labels or
   accessor grants. Stop if it shows anything else.
3. Apply it. If Terraform reports that the secret already exists, the sync
   created it first. Import it, then plan and apply again:

   ```bash
   terraform import module.desirelines.google_secret_manager_secret.postgres_conn_backfill \
     projects/PROJECT_ID/secrets/INFISICAL_POSTGRES_CONN_BACKFILL
   ```

   For the other two, use `postgres_conn_writer` with
   `INFISICAL_POSTGRES_CONN_WRITER`, or `postgres_conn_deletion` with
   `INFISICAL_POSTGRES_CONN_DELETION`.
4. Trigger the sync by hand and wait for it to succeed. Check that the secret has
   an enabled version and its workload's accessor, and that a new Terraform plan
   is empty. Then turn auto-sync back on.

   ```bash
   gcloud secrets versions list SECRET_NAME --project=PROJECT_ID --filter=state=ENABLED
   gcloud secrets get-iam-policy SECRET_NAME --project=PROJECT_ID
   ```

5. [Check the logins](#check-the-logins), then redeploy the affected workload.

## Related Guides

- **[PostgreSQL Row-Level Security](./postgres-rls.md)** — role/table RLS
  inventory, PgBouncer transaction-local context, staged rollout, and rollback.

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
