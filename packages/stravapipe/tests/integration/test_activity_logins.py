"""Exercise each runtime login's grants, using the shipped role scripts."""

from datetime import UTC, datetime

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
GRANTS = "scripts/grant-activity-connection-access.sql"
ROUTE = '{"type":"LineString","coordinates":[[-73.99,40.73],[-73.98,40.74]]}'
RUNTIME_LOGINS = ("writer", "backfill", "deletion", "apigateway", "reader")


@pytest.fixture(scope="module")
def engine(db_url):
    with migrated_database(db_url, 21) as isolated:
        yield isolated


@pytest.fixture
def logins(db_session):
    """Create the logins inside the rolled-back transaction; roles are cluster-wide."""
    for script in ("local/init-roles.sql", GRANTS):
        db_session.execute(text(database_resource(script).read_text()))
    db_session.execute(OPEN, BINDING)
    return db_session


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
    with logins.begin_nested() as savepoint:
        assert SqlAlchemyActivityRepository(logins).delete_by_user(OWNER.uid) == 1
        savepoint.rollback()
    assert logins.execute(CLOSE, BINDING).scalar_one() == 1
    assert activity_id_for(logins, 75) is None


@pytest.mark.parametrize("login", ["writer", "backfill"])
def test_ingestion_cannot_close_a_connection(logins, login):
    become(logins, login)
    denied(logins, CLOSE)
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
