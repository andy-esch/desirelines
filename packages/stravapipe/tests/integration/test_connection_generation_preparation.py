"""Apply the additive connection binding migration to a V0019 database."""

import pytest
from sqlalchemy import text
from sqlalchemy.exc import IntegrityError

from tests.integration.helpers import (
    database_resource,
    insert_mapped_activity,
    migrated_database,
)

TABLE = "desirelines.activity_connection_generations"
MIGRATION = "migrations/V0020__prepare_activity_connection_generations.sql"
INSERT_BINDING = text(f"""
    INSERT INTO {TABLE} (source, external_owner_id, user_id, generation)
    VALUES (:source, :subject, :uid, :generation)
""")


@pytest.fixture(scope="module")
def engine(db_url):
    with migrated_database(db_url, 19) as historical:
        yield historical


def prepare(session):
    session.execute(text(database_resource(MIGRATION).read_text()))


def test_preparation_keeps_existing_activity_and_fence_data(db_session):
    insert_mapped_activity(db_session, 555, 100)
    db_session.execute(
        text("""
        INSERT INTO desirelines.activity_deletion_fences
            (source, external_id, user_id, external_owner_id, deletion_event_time)
        VALUES ('strava', '556', '999', '999', 200)
    """)
    )
    tables = ("activities", "activity_external_ids", "activity_deletion_fences")
    before = {
        table: db_session.execute(text(f"SELECT * FROM desirelines.{table}")).all()
        for table in tables
    }

    prepare(db_session)

    for table, rows in before.items():
        assert (
            db_session.execute(text(f"SELECT * FROM desirelines.{table}")).all() == rows
        )
    assert db_session.execute(text(f"SELECT count(*) FROM {TABLE}")).scalar_one() == 0

    db_session.execute(text("SET LOCAL ROLE desirelines_dml_grp"))
    insert_mapped_activity(db_session, 557, 201)
    assert (
        db_session.execute(
            text("SELECT count(*) FROM desirelines.activities")
        ).scalar_one()
        == 2
    )


def test_prepared_table_revokes_default_access(db_session):
    db_session.execute(text("SET LOCAL ROLE desirelines_ddl_grp"))
    db_session.execute(
        text("""
        ALTER DEFAULT PRIVILEGES IN SCHEMA desirelines GRANT ALL ON TABLES TO PUBLIC
    """)
    )
    db_session.execute(text("RESET ROLE"))

    prepare(db_session)

    for role in ("desirelines_dml_grp", "desirelines_ro_grp"):
        assert not db_session.execute(
            text(
                "SELECT has_table_privilege(:role, :table, "
                "'SELECT, INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER, MAINTAIN')"
            ),
            {"role": role, "table": TABLE},
        ).scalar_one()


def test_binding_uniqueness_and_exact_generation(db_session):
    prepare(db_session)
    first = {
        "source": "strava",
        "subject": "222",
        "uid": "app-alpha",
        "generation": "2026-12-11T00:00:00.123456781Z",
    }
    other = first | {
        "source": "fixture-source",
        "generation": "2026-12-11T00:00:00.123456782Z",
    }
    db_session.execute(INSERT_BINDING, [first, other])
    assert db_session.execute(
        text(f"SELECT DISTINCT generation FROM {TABLE} ORDER BY generation")
    ).scalars().all() == [
        first["generation"],
        other["generation"],
    ]

    with pytest.raises(IntegrityError), db_session.begin_nested():
        db_session.execute(INSERT_BINDING, first | {"uid": "app-beta"})
