"""Verify tenant RLS policies, readiness checks, and every non-API login under active RLS."""

from datetime import UTC, datetime
import os
import subprocess
from uuid import uuid4

import pytest
from sqlalchemy import text
from sqlalchemy.exc import DBAPIError, ProgrammingError

from stravapipe.adapters.postgres import SqlAlchemyActivityRepository
from stravapipe.domain import StandardActivity
from stravapipe.domain.activity import MetaAthlete
from stravapipe.domain.ownership import ActivityOwner
from stravapipe.ports.out.postgres import (
    BackfillUpsertResult,
    DeleteResult,
    InsertResult,
)
from tests.integration.helpers import (
    activity_id_for,
    database_resource,
    migrated_database,
)

OWNER_A = ActivityOwner("app-rls-alpha", "22201")
OWNER_B = ActivityOwner("app-rls-beta", "22202")
GEN_A = "2026-12-25T00:00:00.111111111Z"
GEN_B = "2026-12-25T00:00:00.222222222Z"

ROUTE = '{"type":"LineString","coordinates":[[-73.99,40.73],[-73.98,40.74]]}'
GRANTS_SCRIPT = "scripts/grant-activity-connection-access.sql"
READINESS_SCRIPT = "scripts/verify-rls-readiness.sql"
SUBPROCESS_TIMEOUT_SECONDS = 30

PROTECTED_TABLES = (
    "activities",
    "activity_routes",
    "activity_regions",
    "activity_external_ids",
    "activity_deletion_fences",
    "deleted_activities",
    "activity_connection_generations",
)

# Exact visibility check used by packages/apigateway/internal/connectionbootstrap/inventory.go.
OWNER_VISIBILITY_SQL = text("""
    SELECT NOT c.relrowsecurity
           OR r.rolsuper
           OR r.rolbypassrls
           OR (NOT c.relforcerowsecurity AND pg_has_role(c.relowner, 'USAGE'))
    FROM pg_class c
    CROSS JOIN pg_roles r
    WHERE c.oid = 'desirelines.activities'::regclass
      AND r.rolname = current_user
""")


@pytest.fixture(scope="module")
def engine(db_url):
    with migrated_database(db_url, 9999) as isolated:
        yield isolated


@pytest.fixture
def logins(db_session):
    """Apply local logins + connection-fence grants inside the rolled-back tx."""
    for script in ("local/init-roles.sql", GRANTS_SCRIPT):
        db_session.execute(text(database_resource(script).read_text()))
    return db_session


def set_rls(session, action: str) -> None:
    """ENABLE or DISABLE RLS on every protected table (DISABLE is the rollback)."""
    session.execute(text("SET LOCAL ROLE desirelines_ddl_grp"))
    for table in PROTECTED_TABLES:
        session.execute(
            text(f"ALTER TABLE desirelines.{table} {action} ROW LEVEL SECURITY")
        )
    session.execute(text("RESET ROLE"))


def become(session, login: str) -> None:
    session.execute(text("RESET ROLE"))
    session.execute(text(f"SET LOCAL ROLE {login}"))


def make_activity(
    external_id: int, subject: str, name: str = "RLS check"
) -> StandardActivity:
    return StandardActivity(
        id=external_id,
        athlete=MetaAthlete(id=int(subject), resource_state=1),
        name=name,
        type="Run",
        sport_type="Run",
        start_date_local=datetime(2026, 12, 1, tzinfo=UTC),
        distance=1000,
        moving_time=100,
        elapsed_time=100,
        total_elevation_gain=0,
    )


def open_binding(session, owner: ActivityOwner, generation: str) -> None:
    session.execute(
        text("""
            INSERT INTO desirelines.activity_connection_generations
                (source, external_owner_id, user_id, generation)
            VALUES ('strava', :subject, :uid, :generation)
        """),
        {"subject": owner.subject, "uid": owner.uid, "generation": generation},
    )


def test_readiness_script_passes_prepared_and_active_and_catches_regressions(logins):
    readiness = text(database_resource(READINESS_SCRIPT).read_text())

    def assert_rejected(setup_stmts: tuple[str, ...], match: str) -> None:
        with logins.begin_nested() as sp:
            for stmt in setup_stmts:
                logins.execute(text(stmt))
            with pytest.raises(DBAPIError, match=match):
                logins.execute(readiness)
            sp.rollback()

    # The migrations alone must leave RLS active.
    with logins.begin_nested() as sp:
        logins.execute(text("SET LOCAL app.expected_rls_stage = 'stage2'"))
        logins.execute(readiness)
        sp.rollback()

    # Stage 1: policies prepared, RLS disabled (also the emergency-rollback state).
    # Verify under both search_path configurations because PostgreSQL deparses child
    # FROM clauses qualified or unqualified depending on whether desirelines is on
    # search_path.
    set_rls(logins, "DISABLE")
    logins.execute(readiness)
    for sp_setting in ("desirelines, public", "public"):
        with logins.begin_nested() as sp:
            logins.execute(text(f"SET LOCAL search_path = {sp_setting}"))
            logins.execute(text("SET LOCAL app.expected_rls_stage = 'stage1'"))
            logins.execute(readiness)
            sp.rollback()
    assert_rejected(
        ("SET LOCAL app.expected_rls_stage = 'stage2'",),
        "expected stage2",
    )

    # Partial activation (only one table enabled) must be rejected.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            "ALTER TABLE desirelines.activities ENABLE ROW LEVEL SECURITY",
            "RESET ROLE",
        ),
        "partial RLS activation",
    )

    # Stage 2: all 7 tables enabled.
    set_rls(logins, "ENABLE")
    logins.execute(readiness)
    with logins.begin_nested() as sp:
        logins.execute(text("SET LOCAL app.expected_rls_stage = 'stage2'"))
        logins.execute(readiness)
        sp.rollback()
    assert_rejected(
        ("SET LOCAL app.expected_rls_stage = 'stage1'",),
        "expected stage1",
    )

    # FORCE ROW LEVEL SECURITY breaks operator inventory/SECURITY DEFINER assumptions.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            "ALTER TABLE desirelines.activities FORCE ROW LEVEL SECURITY",
            "RESET ROLE",
        ),
        "FORCE ROW LEVEL SECURITY",
    )

    # Dropping a required policy must fail.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            "DROP POLICY activity_routes_ro_tenant_isolation ON desirelines.activity_routes",
            "RESET ROLE",
        ),
        "unexpected total policy count",
    )

    # Weakening an existing ro_grp policy predicate — including tautologies, inverted
    # comparisons, and child policies that drop the tenant filter — must all fail.
    for weakened_alter in (
        "ALTER POLICY activities_ro_tenant_isolation ON desirelines.activities USING (true)",
        (
            "ALTER POLICY activities_ro_tenant_isolation ON desirelines.activities "
            "USING (user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), '')) OR true)"
        ),
        (
            "ALTER POLICY activities_ro_tenant_isolation ON desirelines.activities "
            "USING (user_id = (SELECT NULLIF(current_setting('app.current_user_id', true), '')) OR user_id IS NOT NULL)"
        ),
        (
            "ALTER POLICY activities_ro_tenant_isolation ON desirelines.activities "
            "USING (user_id <> (SELECT NULLIF(current_setting('app.current_user_id', true), '')))"
        ),
        (
            "ALTER POLICY activity_routes_ro_tenant_isolation ON desirelines.activity_routes "
            "USING (EXISTS (SELECT 1 FROM desirelines.activities a WHERE a.id = activity_routes.activity_id) "
            "OR (SELECT NULLIF(current_setting('app.current_user_id', true), '')) IS NOT NULL)"
        ),
    ):
        assert_rejected(
            (
                "SET LOCAL ROLE desirelines_ddl_grp",
                weakened_alter,
                "RESET ROLE",
            ),
            "weakened or unexpected predicate",
        )

    # Adding an extra permissive policy on a tenant table (OR'd with tenant policy) must fail.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            (
                "CREATE POLICY allow_all_leak ON desirelines.activities "
                "FOR SELECT TO PUBLIC USING (true)"
            ),
            "RESET ROLE",
        ),
        "unexpected total policy count",
    )

    # Escalating apigateway into dml_grp, BYPASSRLS, or group-level BYPASSRLS must fail.
    assert_rejected(
        ("GRANT desirelines_dml_grp TO apigateway",),
        "desirelines_dml_grp",
    )
    assert_rejected(
        ("ALTER ROLE apigateway BYPASSRLS",),
        "elevated attributes",
    )
    assert_rejected(
        ("ALTER ROLE desirelines_ro_grp BYPASSRLS",),
        "elevated attributes",
    )

    # Persisted row_security = off override on a runtime role must fail, including
    # PostgreSQL's abbreviated boolean spellings.
    for off in ("off", "'f'", "'n'"):
        assert_rejected(
            (f"ALTER ROLE apigateway SET row_security = {off}",),
            "persisted row_security override",
        )

    # Grants beyond the group's SELECT must fail: direct, per-column, or MAINTAIN.
    for grant in (
        "SELECT ON desirelines.activity_deletion_fences TO apigateway",
        "SELECT ON desirelines.activity_connection_generations TO apigateway",
        "UPDATE ON desirelines.activities TO apigateway",
        "SELECT (user_id) ON desirelines.activity_deletion_fences TO desirelines_ro_grp",
        "UPDATE (name) ON desirelines.activities TO desirelines_ro_grp",
        "MAINTAIN ON desirelines.activities TO desirelines_ro_grp",
    ):
        assert_rejected((f"GRANT {grant}",), "has unexpected privileges")

    # Unclassified new table in desirelines must fail.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            "CREATE TABLE desirelines.unclassified_tenant_data (id BIGINT PRIMARY KEY)",
            "RESET ROLE",
        ),
        "unclassified table desirelines.unclassified_tenant_data",
    )

    # Non-security_invoker view readable by ro_grp (via V0001 default privileges) must fail.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            "CREATE VIEW desirelines.unsafe_activities_view AS SELECT id FROM desirelines.activities",
            "RESET ROLE",
        ),
        "without security_invoker=true",
    )

    # SECURITY DEFINER function without pinned search_path or callable by PUBLIC must fail.
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            (
                "CREATE FUNCTION desirelines.unsafe_definer() RETURNS INT "
                "LANGUAGE sql SECURITY DEFINER AS $$ SELECT 1 $$"
            ),
            "RESET ROLE",
        ),
        "must pin search_path",
    )
    assert_rejected(
        (
            "SET LOCAL ROLE desirelines_ddl_grp",
            (
                "CREATE FUNCTION desirelines.exposed_definer() RETURNS INT "
                "LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp "
                "AS $$ SELECT 1 $$"
            ),
            "GRANT EXECUTE ON FUNCTION desirelines.exposed_definer() TO desirelines_ro_grp",
            "RESET ROLE",
        ),
        "executable by PUBLIC or read-only roles",
    )


def test_default_privileges_revoke_public_execute_on_new_functions(logins):
    """V0024 revokes default PUBLIC EXECUTE on new desirelines_ddl_grp functions."""
    logins.execute(text("SET LOCAL ROLE desirelines_ddl_grp"))
    logins.execute(
        text("""
            CREATE FUNCTION desirelines.new_internal_helper() RETURNS INT
            LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
            AS $$ SELECT 1 $$
        """)
    )
    logins.execute(text("RESET ROLE"))

    for role in ("public", "desirelines_ro_grp", "apigateway"):
        assert (
            logins.execute(
                text(
                    "SELECT has_function_privilege(:role, 'desirelines.new_internal_helper()', 'EXECUTE')"
                ),
                {"role": role},
            ).scalar_one()
            is False
        )


def test_writer_and_backfill_keep_full_multi_tenant_operations_under_active_rls(logins):
    # Seed a legacy tombstone row to prove both:
    # (1) writer/backfill still see legacy tombstones under active RLS to block resurrection,
    # (2) apigateway/reader are denied SELECT (42501) on deleted_activities and fences.
    logins.execute(
        text("""
            INSERT INTO desirelines.deleted_activities
                (source, external_id, deletion_event_time)
            VALUES ('strava', '99001', 500)
        """)
    )

    # Writer ingests, updates, routes, tags, and deletes for two users without app.current_user_id.
    become(logins, "writer")
    repo_a = SqlAlchemyActivityRepository(logins, owner=OWNER_A)
    repo_b = SqlAlchemyActivityRepository(logins, owner=OWNER_B)

    # Legacy tombstone blocks resurrection under active RLS.
    assert (
        repo_a.insert(make_activity(99001, OWNER_A.subject, "Resurrection"), 400)
        is InsertResult.RESURRECTION_BLOCKED
    )

    assert (
        repo_a.insert(make_activity(9101, OWNER_A.subject, "Alpha Run"), 200)
        is InsertResult.INSERTED
    )
    assert repo_a.upsert(make_activity(9101, OWNER_A.subject, "Alpha Renamed"), 201)
    assert repo_a.insert_route(9101, ROUTE)
    repo_a.tag_activity_regions(9101)
    repo_a.clear_activity_regions(9101)
    repo_a.tag_activity_regions(9101)

    assert (
        repo_b.insert(make_activity(9201, OWNER_B.subject, "Beta Run"), 200)
        is InsertResult.INSERTED
    )
    assert repo_b.insert_route(9201, ROUTE)
    repo_b.tag_activity_regions(9201)

    # Delete one activity and explicitly prove its deletion fence persists & blocks resurrection.
    assert (
        repo_a.insert(make_activity(9102, OWNER_A.subject, "Alpha Temp"), 200)
        is InsertResult.INSERTED
    )
    assert repo_a.delete(9102, 202, "rls-delete") is DeleteResult.DELETED
    assert activity_id_for(logins, 9102) is None
    assert (
        logins.execute(
            text("SELECT count(*) FROM desirelines.activity_deletion_fences")
        ).scalar_one()
        == 1
    )
    assert (
        repo_a.insert(make_activity(9102, OWNER_A.subject, "Alpha Reborn"), 202)
        is InsertResult.RESURRECTION_BLOCKED
    )

    # Backfill reads existing IDs and upserts routes/regions for both users.
    become(logins, "backfill")
    bf_a = SqlAlchemyActivityRepository(logins, owner=OWNER_A)
    bf_b = SqlAlchemyActivityRepository(logins, owner=OWNER_B)
    assert bf_a.get_existing_ids([9101, 9103]) == {9101}
    assert (
        bf_a.upsert_backfill(
            make_activity(9103, OWNER_A.subject, "Alpha Backfill"), 200
        )
        is BackfillUpsertResult.APPLIED
    )
    assert bf_a.insert_route(9103, ROUTE)
    bf_a.tag_activity_regions(9103)
    assert bf_b.get_existing_ids([9201]) == {9201}

    # Verify apigateway and reader see exact tenant counts (and 0 rows when unset).
    for ro_login in ("apigateway", "reader"):
        become(logins, ro_login)
        assert logins.execute(OWNER_VISIBILITY_SQL).scalar_one() is False
        assert (
            logins.execute(
                text("SELECT count(*) FROM desirelines.activities")
            ).scalar_one()
            == 0
        )

        with logins.begin_nested() as sp:
            logins.execute(
                text("SELECT set_config('app.current_user_id', :uid, true)"),
                {"uid": OWNER_A.uid},
            )
            assert (
                logins.execute(
                    text("SELECT count(*) FROM desirelines.activities")
                ).scalar_one()
                == 2
            )
            assert (
                logins.execute(
                    text("SELECT count(*) FROM desirelines.activity_routes")
                ).scalar_one()
                == 2
            )
            # Exact count (not >= 2): OWNER_A has 2 activities x 1 earth tag = 2;
            # OWNER_B has 1 tag (3 total). Leaking OWNER_B would yield 3 and fail.
            assert (
                logins.execute(
                    text("SELECT count(*) FROM desirelines.activity_regions")
                ).scalar_one()
                == 2
            )
            assert (
                logins.execute(
                    text("SELECT count(*) FROM desirelines.activity_external_ids")
                ).scalar_one()
                == 2
            )
            sp.rollback()

        for denied_sql in (
            "SELECT count(*) FROM desirelines.activity_deletion_fences",
            "SELECT count(*) FROM desirelines.deleted_activities",
            "DELETE FROM desirelines.activities",
        ):
            with (
                pytest.raises(ProgrammingError, match="permission denied"),
                logins.begin_nested(),
            ):
                logins.execute(text(denied_sql))

    # Operator admin login retains full cross-tenant visibility for inventory/ops.
    become(logins, "admin")
    assert logins.execute(OWNER_VISIBILITY_SQL).scalar_one() is True
    assert (
        logins.execute(text("SELECT count(*) FROM desirelines.activities")).scalar_one()
        == 3
    )
    assert (
        logins.execute(
            text("SELECT count(*) FROM desirelines.activity_regions")
        ).scalar_one()
        == 3
    )
    assert (
        logins.execute(
            text("SELECT count(*) FROM desirelines.activity_deletion_fences")
        ).scalar_one()
        == 1
    )
    assert (
        logins.execute(
            text("SELECT count(*) FROM desirelines.deleted_activities")
        ).scalar_one()
        == 1
    )


def test_deletion_and_security_definer_purges_work_under_active_rls(logins):
    open_binding(logins, OWNER_A, GEN_A)
    open_binding(logins, OWNER_B, GEN_B)
    logins.execute(
        text(
            "UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE"
        )
    )

    become(logins, "writer")
    SqlAlchemyActivityRepository(logins, owner=OWNER_A).insert(
        make_activity(9301, OWNER_A.subject, "Alpha Purge"), 200
    )
    SqlAlchemyActivityRepository(logins, owner=OWNER_B).insert(
        make_activity(9401, OWNER_B.subject, "Beta Keep"), 200
    )

    become(logins, "deletion")
    deletion_repo = SqlAlchemyActivityRepository(logins)

    # Full-account delete_by_user removes only OWNER_A.
    with logins.begin_nested() as sp:
        assert deletion_repo.delete_by_user(OWNER_A.uid) == 1
        assert activity_id_for(logins, 9301) is None
        assert activity_id_for(logins, 9401) is not None
        sp.rollback()

    # Scoped purge_activity_connection (SECURITY DEFINER) removes only OWNER_A.
    scoped_a = ActivityOwner(OWNER_A.uid, OWNER_A.subject, GEN_A)
    assert deletion_repo.purge_connection(scoped_a) == 1
    assert deletion_repo.purge_connection(scoped_a) == 0
    assert activity_id_for(logins, 9301) is None
    assert activity_id_for(logins, 9401) is not None

    # Legacy close_legacy_activity_connection (SECURITY DEFINER) closes OWNER_B cleanly.
    captured_b = ActivityOwner(OWNER_B.uid, OWNER_B.subject, GEN_B)
    assert deletion_repo.delete_by_user(OWNER_B.uid, connection=captured_b) == 1
    assert activity_id_for(logins, 9401) is None


def _extract_documented_stage2_command() -> str:
    """Parse the exact piped stage2 readiness command from verify-rls-readiness.sql."""
    lines = database_resource(READINESS_SCRIPT).read_text().splitlines()
    cmd_lines: list[str] = []
    collecting = False
    for line in lines:
        if line.startswith("--   (set -o pipefail;"):
            collecting = True
        if collecting:
            if not line.startswith("--   "):
                break
            cmd_lines.append(line.removeprefix("--").strip())
    assert cmd_lines, "strict stage2 command missing from verify-rls-readiness.sql"
    return "\n".join(cmd_lines)


def test_documented_stage2_readiness_command_enforces_active_rls(engine, tmp_path):
    """Execute the exact piped stage2 readiness command via connect.sh.

    Requires a disposable PostgreSQL cluster because local/init-roles.sql creates
    cluster-wide runtime logins outside the rolled-back per-test transaction.
    """
    command = _extract_documented_stage2_command()
    repo_root = database_resource(READINESS_SCRIPT).parents[3]

    # When running in a full checkout (outside a minimal Pants sandbox), ensure
    # docs/guides/postgres-rls.md carries the exact same command verbatim.
    guide = repo_root / "docs" / "guides" / "postgres-rls.md"
    if guide.exists():
        normalized_guide = " ".join(guide.read_text().split())
        normalized_cmd = " ".join(command.split())
        assert normalized_cmd in normalized_guide, (
            "postgres-rls.md strict stage2 command drifted from verify-rls-readiness.sql"
        )

    operator = f"operator_{uuid4().hex}"
    operator_pw = uuid4().hex
    logins_sql = "SELECT rolname FROM pg_roles WHERE rolcanlogin"
    with engine.connect() as connection:
        existing = set(connection.execute(text(logins_sql)).scalars())

    gcloud = tmp_path / "gcloud"
    gcloud.write_text(
        '#!/bin/sh\ncase "$*" in *secrets*) printf "%s\\n" "$TEST_DSN" ;; esac\n'
    )
    gcloud.chmod(0o755)
    url = engine.url.set(
        drivername="postgresql", username=operator, password=operator_pw, query={}
    )

    def run_cmd(cmd: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            ["/bin/bash", "-c", cmd],
            cwd=repo_root,
            env=os.environ
            | {
                "PATH": f"{tmp_path}:{os.environ['PATH']}",
                "TEST_DSN": url.render_as_string(hide_password=False),
            },
            capture_output=True,
            text=True,
            check=False,
            timeout=SUBPROCESS_TIMEOUT_SECONDS,
        )

    def toggle_rls(action: str) -> None:
        with engine.begin() as connection:
            connection.execute(text("SET LOCAL ROLE desirelines_ddl_grp"))
            for table in PROTECTED_TABLES:
                connection.execute(
                    text(f"ALTER TABLE desirelines.{table} {action} ROW LEVEL SECURITY")
                )
            connection.execute(text("RESET ROLE"))

    try:
        with engine.begin() as connection:
            for script in ("local/init-roles.sql", GRANTS_SCRIPT):
                connection.execute(text(database_resource(script).read_text()))
            connection.execute(
                text(f"""
                CREATE ROLE {operator} LOGIN PASSWORD '{operator_pw}'
                    IN ROLE desirelines_ddl_grp;
                ALTER ROLE {operator} SET search_path = desirelines, extensions, public;
            """)
            )

        try:
            # With V0025 active, the documented piped command must pass stage2.
            passed = run_cmd(command)
            assert passed.returncode == 0, passed.stdout + passed.stderr
            assert "RLS readiness verified: stage 2" in passed.stderr

            # With RLS disabled, the piped SET LOCAL must stay in the same transaction
            # and fail with expected stage2 (never silently falling back to 'any').
            toggle_rls("DISABLE")
            rejected = run_cmd(command)
            assert rejected.returncode != 0
            assert "expected stage2" in rejected.stderr

            # If the SQL script cannot be read, pipefail must fail non-zero rather
            # than letting psql commit a bare SET LOCAL and exit 0.
            missing_file_cmd = command.replace(
                "schemas/database/scripts/verify-rls-readiness.sql",
                "schemas/database/scripts/does-not-exist.sql",
            )
            missing = run_cmd(missing_file_cmd)
            assert missing.returncode != 0
            assert "RLS readiness verified" not in missing.stderr
        finally:
            toggle_rls("ENABLE")
    finally:
        # Independent cleanup block: even if re-enabling RLS failed, drop every
        # managed login created by this test.
        managed_logins = {
            "writer",
            "backfill",
            "deletion",
            "apigateway",
            "reader",
            "flyway",
            "admin",
            operator,
        }
        with engine.begin() as connection:
            added = set(connection.execute(text(logins_sql)).scalars()) - existing
            for role in sorted(added & managed_logins):
                connection.execute(text(f"DROP OWNED BY {role}"))
                connection.execute(text(f"DROP ROLE {role}"))
