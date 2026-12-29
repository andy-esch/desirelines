"""Exercise each runtime login's grants, using the shipped role scripts."""

from datetime import UTC, datetime
import os
import subprocess
from uuid import uuid4

import pytest
from sqlalchemy import text
from sqlalchemy.exc import DBAPIError, ProgrammingError
from sqlalchemy.orm import sessionmaker

from stravapipe.adapters.postgres import (
    SqlAlchemyActivityRepository,
    SqlAlchemyUnitOfWork,
)
from stravapipe.domain import StandardActivity
from stravapipe.domain.activity import MetaAthlete
from stravapipe.domain.ownership import ActivityOwner, ActivityOwnershipError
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

OWNER = ActivityOwner("app-alpha", "222")
BINDING = {
    "source": "strava",
    "subject": OWNER.subject,
    "uid": OWNER.uid,
    "generation": "2026-12-11T00:00:00.123456781Z",
}
OPEN = text("""
    INSERT INTO desirelines.activity_connection_generations
        (source, external_owner_id, user_id, generation)
    VALUES (:source, :subject, :uid, :generation)
""")
CHECK = text("""
    SELECT desirelines.require_activity_connection_generation(:source, :subject, :uid, :generation)
""")
CLOSE = text("""
    SELECT desirelines.purge_activity_connection(:source, :subject, :uid, :generation)
""")
LEGACY_CLOSE = text("""
    SELECT desirelines.close_legacy_activity_connection(:source, :subject, :uid, :generation)
""")
GRANTS = "scripts/grant-activity-connection-access.sql"
ROUTE = '{"type":"LineString","coordinates":[[-73.99,40.73],[-73.98,40.74]]}'
# As written in docs/guides/database-setup.md, run from the repository root.
GRANT_COMMAND = (
    "./scripts/database/connect.sh dev --admin"
    " < schemas/database/scripts/grant-activity-connection-access.sql"
)
DELETION_CAN_CLOSE = text("""
    SELECT has_function_privilege('deletion',
        'desirelines.purge_activity_connection(text,text,text,text)', 'EXECUTE')
""")
ENABLE_WRITE_GUARD = text("""
    UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE
""")
RUNTIME_LOGINS = ("writer", "backfill", "deletion", "apigateway", "reader")


@pytest.fixture(scope="module")
def engine(db_url):
    with migrated_database(db_url, 24) as isolated:
        yield isolated


@pytest.fixture
def logins(db_session):
    """Create the logins inside the rolled-back transaction; roles are cluster-wide."""
    for script in ("local/init-roles.sql", GRANTS):
        db_session.execute(text(database_resource(script).read_text()))
    db_session.execute(OPEN, BINDING)
    return db_session


@pytest.fixture
def run_grant_command(engine, tmp_path):
    """Commit the logins, then run the documented command as a throwaway operator."""
    operator = f"operator_{uuid4().hex}"
    logins_sql = "SELECT rolname FROM pg_roles WHERE rolcanlogin"
    with engine.connect() as connection:
        existing = set(connection.execute(text(logins_sql)).scalars())
    gcloud = tmp_path / "gcloud"
    gcloud.write_text(
        '#!/bin/sh\ncase "$*" in *secrets*) printf "%s\\n" "$TEST_DSN" ;; esac\n'
    )
    gcloud.chmod(0o755)
    url = engine.url.set(
        drivername="postgresql", username=operator, password="operator_test", query={}
    )

    def run():
        return subprocess.run(
            ["/bin/bash", "-c", GRANT_COMMAND],
            cwd=database_resource(GRANTS).parents[3],
            env=os.environ
            | {
                "PATH": f"{tmp_path}:{os.environ['PATH']}",
                "TEST_DSN": url.render_as_string(hide_password=False),
            },
            capture_output=True,
            text=True,
            check=False,
        )

    try:
        with engine.begin() as connection:
            script = database_resource("local/init-roles.sql").read_text()
            connection.execute(text(script))
            connection.execute(
                text(f"""
                CREATE ROLE {operator} LOGIN PASSWORD 'operator_test'
                    IN ROLE desirelines_ddl_grp
            """)
            )
        yield run
    finally:
        # Roles are cluster-wide: drop only the ones this test added.
        with engine.begin() as connection:
            added = set(connection.execute(text(logins_sql)).scalars()) - existing
            for login in added & {*RUNTIME_LOGINS, "flyway", "admin", operator}:
                connection.execute(text(f"DROP OWNED BY {login}"))
                connection.execute(text(f"DROP ROLE {login}"))


def become(session, login):
    session.execute(text("RESET ROLE"))
    session.execute(text(f"SET LOCAL ROLE {login}"))


def denied(session, statement):
    with (
        pytest.raises(ProgrammingError, match="permission denied"),
        session.begin_nested(),
    ):
        session.execute(statement, BINDING)


def activity(external_id, name="Login check"):
    return StandardActivity(
        id=external_id,
        athlete=MetaAthlete(id=int(OWNER.subject), resource_state=1),
        name=name,
        type="Run",
        sport_type="Run",
        start_date_local=datetime(2026, 12, 1, tzinfo=UTC),
        distance=1000,
        moving_time=100,
        elapsed_time=100,
        total_elevation_gain=0,
    )


def test_staged_writer_accepts_legacy_event_with_no_sql_binding(logins):
    logins.execute(text("DELETE FROM desirelines.activity_connection_generations"))
    become(logins, "writer")
    factory = sessionmaker(
        logins.connection(), join_transaction_mode="create_savepoint"
    )

    with SqlAlchemyUnitOfWork(factory, owner=OWNER) as uow:
        assert uow.activities.insert(activity(751), 200) is InsertResult.INSERTED
        uow.commit()


@pytest.mark.parametrize("login", ["writer", "backfill"])
def test_ingestion_rejects_missing_and_stale_generations(logins, login):
    logins.execute(ENABLE_WRITE_GUARD)
    become(logins, login)
    denied(
        logins,
        text(
            "UPDATE desirelines.activity_connection_write_policy SET enforce_generation = FALSE"
        ),
    )
    factory = sessionmaker(
        logins.connection(), join_transaction_mode="create_savepoint"
    )

    for generation, error in [
        (None, "requires a complete binding"),
        ("2026-12-11T00:00:00.123456782Z", "generation does not match"),
    ]:
        owner = ActivityOwner(OWNER.uid, OWNER.subject, generation)
        with (
            pytest.raises(DBAPIError, match=error) as failure,
            SqlAlchemyUnitOfWork(factory, owner=owner) as uow,
        ):
            uow.activities.insert(activity(752), 200)
        assert owner.uid not in str(failure.value)

    owner = ActivityOwner(OWNER.uid, OWNER.subject, BINDING["generation"])
    with SqlAlchemyUnitOfWork(factory, owner=owner) as uow:
        assert uow.activities.insert(activity(752), 200) is InsertResult.INSERTED
        uow.commit()


def test_deletion_cannot_use_guard_to_check_a_binding(logins):
    logins.execute(ENABLE_WRITE_GUARD)
    become(logins, "deletion")
    owner = ActivityOwner(OWNER.uid, OWNER.subject, BINDING["generation"])
    factory = sessionmaker(
        logins.connection(), join_transaction_mode="create_savepoint"
    )
    with (
        pytest.raises(ProgrammingError, match="permission denied"),
        SqlAlchemyUnitOfWork(factory, owner=owner) as uow,
    ):
        uow.activities.insert(activity(753), 200)


def test_postgres_writer_keeps_its_operations(logins):
    become(logins, "writer")
    repository = SqlAlchemyActivityRepository(logins, owner=OWNER)

    logins.execute(CHECK, BINDING)
    assert repository.insert(activity(55), 200) is InsertResult.INSERTED
    assert repository.upsert(activity(55, "Renamed"), 201)
    assert repository.insert_route(55, ROUTE)
    repository.tag_activity_regions(55)
    repository.clear_activity_regions(55)
    assert repository.delete(55, 202, "login-check") is DeleteResult.DELETED
    assert activity_id_for(logins, 55) is None


def test_backfill_keeps_its_operations(logins):
    become(logins, "backfill")
    repository = SqlAlchemyActivityRepository(logins, owner=OWNER)

    logins.execute(CHECK, BINDING)
    assert repository.get_existing_ids([65]) == set()
    assert repository.upsert_backfill(activity(65), 200) is BackfillUpsertResult.APPLIED
    assert repository.insert_route(65, ROUTE)
    repository.tag_activity_regions(65)
    assert repository.get_existing_ids([65]) == {65}


def test_deletion_keeps_its_purge_and_can_close(logins):
    become(logins, "writer")
    SqlAlchemyActivityRepository(logins, owner=OWNER).insert(activity(75), 200)

    become(logins, "deletion")
    repo = SqlAlchemyActivityRepository(logins)
    with logins.begin_nested() as savepoint:
        assert repo.delete_by_user(OWNER.uid) == 1
        savepoint.rollback()

    owner = ActivityOwner(OWNER.uid, OWNER.subject, BINDING["generation"])
    with pytest.raises(
        ActivityOwnershipError, match="requires PostgreSQL write enforcement"
    ):
        repo.purge_connection(owner)
    assert activity_id_for(logins, 75) is not None

    logins.execute(text("RESET ROLE"))
    logins.execute(ENABLE_WRITE_GUARD)
    become(logins, "deletion")
    assert repo.purge_connection(owner) == 1
    assert repo.purge_connection(owner) == 0
    assert activity_id_for(logins, 75) is None


@pytest.mark.parametrize("granted", [False, True])
def test_legacy_close_upgrade_preserves_deletion_privilege(db_url, granted):
    with migrated_database(db_url, 22) as old, old.connect() as connection:
        connection.execute(text(database_resource("local/init-roles.sql").read_text()))
        if granted:
            connection.execute(
                text("""
                GRANT EXECUTE ON FUNCTION
                    desirelines.purge_activity_connection(TEXT, TEXT, TEXT, TEXT)
                    TO deletion
            """)
            )
        migration = database_resource(
            "migrations/V0023__close_legacy_activity_connection.sql"
        )
        connection.execute(text(migration.read_text()))
        assert (
            connection.execute(
                text("""
            SELECT has_function_privilege('deletion',
                'desirelines.close_legacy_activity_connection(text,text,text,text)', 'EXECUTE')
        """)
            ).scalar_one()
            is granted
        )


def test_legacy_cleanup_closes_only_the_captured_binding_and_retries(logins):
    other = BINDING | {"uid": "other", "subject": "333"}
    logins.execute(OPEN, other)
    become(logins, "writer")
    SqlAlchemyActivityRepository(logins, owner=OWNER).insert(activity(76), 200)
    become(logins, "deletion")
    repo = SqlAlchemyActivityRepository(logins)
    captured = ActivityOwner(OWNER.uid, OWNER.subject, BINDING["generation"])

    with logins.begin_nested() as savepoint:
        assert repo.delete_by_user(OWNER.uid, connection=captured) == 1
        savepoint.rollback()
    assert activity_id_for(logins, 76) is not None
    become(logins, "writer")
    logins.execute(CHECK, BINDING)
    become(logins, "deletion")
    assert repo.delete_by_user(OWNER.uid, connection=captured) == 1
    assert repo.delete_by_user(OWNER.uid, connection=captured) == 0
    assert activity_id_for(logins, 76) is None
    become(logins, "writer")
    logins.execute(CHECK, other)
    with pytest.raises(DBAPIError, match="generation does not match"):
        logins.execute(CHECK, BINDING)


def test_account_deletion_check_refuses_a_binding_and_closes_none(logins):
    become(logins, "deletion")
    repo = SqlAlchemyActivityRepository(logins)
    repo.require_no_connection("never-connected")
    with pytest.raises(ActivityOwnershipError, match="still has"):
        repo.require_no_connection(OWNER.uid)
    become(logins, "writer")
    logins.execute(CHECK, BINDING)


@pytest.mark.parametrize(
    "captured",
    [
        OWNER,
        ActivityOwner(OWNER.uid, OWNER.subject, "2026-12-11T00:00:00.123456782Z"),
        ActivityOwner(OWNER.uid, "333", BINDING["generation"]),
        ActivityOwner("other", OWNER.subject, BINDING["generation"]),
    ],
    ids=["v1", "stale-generation", "different-subject", "different-uid"],
)
def test_legacy_cleanup_rejects_unproven_binding(logins, captured):
    become(logins, "writer")
    SqlAlchemyActivityRepository(logins, owner=OWNER).insert(activity(77), 200)
    become(logins, "deletion")
    with pytest.raises(ActivityOwnershipError, match="conflicting SQL"):
        SqlAlchemyActivityRepository(logins).delete_by_user(
            captured.uid, connection=captured
        )
    assert activity_id_for(logins, 77) is not None
    become(logins, "writer")
    logins.execute(CHECK, BINDING)


@pytest.mark.parametrize("generation", [None, BINDING["generation"]], ids=["v1", "v2"])
def test_legacy_cleanup_still_purges_unseeded_accounts(logins, generation):
    logins.execute(text("DELETE FROM desirelines.activity_connection_generations"))
    become(logins, "writer")
    SqlAlchemyActivityRepository(logins, owner=OWNER).insert(activity(78), 200)
    become(logins, "deletion")
    repo = SqlAlchemyActivityRepository(logins)
    captured = ActivityOwner(OWNER.uid, OWNER.subject, generation)
    assert repo.delete_by_user(OWNER.uid, connection=captured) == 1


@pytest.mark.parametrize("login", ["writer", "backfill"])
def test_ingestion_cannot_close_a_connection(logins, login):
    become(logins, login)
    denied(logins, CLOSE)
    denied(logins, LEGACY_CLOSE)
    logins.execute(CHECK, BINDING)


@pytest.mark.parametrize("login", RUNTIME_LOGINS)
def test_no_runtime_login_can_open_a_connection(logins, login):
    become(logins, login)
    denied(logins, OPEN)


@pytest.mark.parametrize("login", ["apigateway", "reader"])
def test_read_only_logins_stay_read_only(logins, login):
    become(logins, login)
    logins.execute(text("SELECT count(*) FROM desirelines.activities"))
    for statement in (
        CHECK,
        CLOSE,
        LEGACY_CLOSE,
        text("UPDATE desirelines.activities SET name = name"),
        text("DELETE FROM desirelines.activity_external_ids"),
    ):
        denied(logins, statement)


def test_operator_can_open_a_connection(logins):
    become(logins, "admin")
    logins.execute(OPEN, BINDING | {"subject": "333"})


def test_grant_script_reruns_and_rejects_excess_access(logins):
    script = text(database_resource(GRANTS).read_text())
    logins.execute(script)

    logins.execute(
        text("""
        GRANT EXECUTE ON FUNCTION
            desirelines.purge_activity_connection(TEXT, TEXT, TEXT, TEXT) TO writer
    """)
    )
    with (
        pytest.raises(DBAPIError, match="login writer has unexpected"),
        logins.begin_nested(),
    ):
        logins.execute(script)


def test_grant_script_requires_every_login_except_reader(logins):
    script = text(database_resource(GRANTS).read_text())

    logins.execute(text("ALTER ROLE reader RENAME TO absent_reader"))
    logins.execute(script)

    logins.execute(text("ALTER ROLE apigateway RENAME TO absent_apigateway"))
    with (
        pytest.raises(DBAPIError, match='role "apigateway" does not exist'),
        logins.begin_nested(),
    ):
        logins.execute(script)


def test_documented_grant_command_rolls_back_a_failed_check(engine, run_grant_command):
    excess = "FUNCTION desirelines.purge_activity_connection(TEXT, TEXT, TEXT, TEXT)"
    with engine.begin() as connection:
        connection.execute(text(f"GRANT EXECUTE ON {excess} TO writer"))

    rejected = run_grant_command()

    assert rejected.returncode != 0
    assert "login writer has unexpected" in rejected.stderr
    with engine.begin() as connection:
        assert connection.execute(DELETION_CAN_CLOSE).scalar_one() is False
        connection.execute(text(f"REVOKE EXECUTE ON {excess} FROM writer"))

    accepted = run_grant_command()

    assert accepted.returncode == 0, accepted.stdout + accepted.stderr
    with engine.connect() as connection:
        assert connection.execute(DELETION_CAN_CLOSE).scalar_one() is True
