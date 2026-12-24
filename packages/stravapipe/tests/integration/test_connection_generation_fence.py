"""Test the staged PostgreSQL connection fence against real transactions."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import UTC, datetime

import pytest
from sqlalchemy import text
from sqlalchemy.exc import DBAPIError
from sqlalchemy.orm import Session, sessionmaker

from stravapipe.adapters.postgres import (
    SqlAlchemyActivityRepository,
    SqlAlchemyUnitOfWork,
)
from stravapipe.domain import StandardActivity
from stravapipe.domain.activity import MetaAthlete
from stravapipe.domain.ownership import ActivityOwner
from stravapipe.ports.out.postgres import InsertResult
from tests.integration.helpers import (
    activity_id_for,
    migrated_database,
    upsert_mapped_tombstone,
    wait_until_waiting_on_a_lock,
)

OWNER = ActivityOwner("app-alpha", "222")
BINDING = {
    "source": "strava",
    "subject": OWNER.subject,
    "uid": OWNER.uid,
    "generation": "2026-12-11T00:00:00.123456781Z",
}
GATE = "desirelines.activity_connection_generations"
OWNED_FENCES = "desirelines.activity_deletion_fences"
INSERT_BINDING = text(f"""
    INSERT INTO {GATE} (source, external_owner_id, user_id, generation)
    VALUES (:source, :subject, :uid, :generation)
""")
REQUIRE_BINDING = text("""
    SELECT desirelines.require_activity_connection_generation(:source, :subject, :uid, :generation)
""")
PURGE = text("""
    SELECT desirelines.purge_activity_connection(:source, :subject, :uid, :generation)
""")
ENABLE_WRITE_GUARD = text("""
    UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE
""")
INSERT_FENCE = text(f"""
    INSERT INTO {OWNED_FENCES} (source, external_id, user_id, external_owner_id, deletion_event_time)
    VALUES (:source, '56', :uid, :subject, 100)
""")


@pytest.fixture(scope="module")
def engine(db_url):
    with migrated_database(db_url, 22) as isolated:
        yield isolated


def make_activity(external_id, owner=OWNER):
    return StandardActivity(
        id=external_id,
        athlete=MetaAthlete(id=int(owner.subject), resource_state=1),
        name="Connection fence",
        type="Run",
        sport_type="Run",
        start_date_local=datetime(2026, 12, 1, tzinfo=UTC),
        distance=1000,
        moving_time=100,
        elapsed_time=100,
        total_elevation_gain=0,
    )


def insert_activity(session, external_id, owner=OWNER):
    repo = SqlAlchemyActivityRepository(session, owner=owner)
    assert repo.insert(make_activity(external_id, owner), 200) is InsertResult.INSERTED


def test_staged_functions_are_callable_only_by_the_migration_role(db_session):
    names = (
        "lock_activity_connection",
        "require_activity_connection_generation",
        "purge_activity_connection",
    )
    assert db_session.execute(
        text("""
        SELECT p.proname::text, acl.grantee::regrole::text, acl.privilege_type
        FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
        CROSS JOIN LATERAL aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) acl
        WHERE n.nspname = 'desirelines' AND p.proname::text = ANY(:names)
        ORDER BY p.proname
        """),
        {"names": list(names)},
    ).all() == [(name, "desirelines_ddl_grp", "EXECUTE") for name in sorted(names)]

    db_session.execute(INSERT_BINDING, BINDING)
    db_session.execute(text("SET LOCAL ROLE desirelines_ddl_grp"))
    db_session.execute(REQUIRE_BINDING, BINDING)
    assert db_session.execute(PURGE, BINDING).scalar_one() == 0


def test_purge_is_atomic_and_preserves_other_connections(db_session):
    db_session.execute(INSERT_BINDING, BINDING)
    insert_activity(db_session, 55)
    insert_activity(db_session, 65, ActivityOwner(OWNER.uid, "333"))
    insert_activity(db_session, 75, ActivityOwner("app-beta", OWNER.subject))
    insert_activity(db_session, 85)
    other_provider_id = activity_id_for(db_session, 85)
    for table in ("activities", "activity_external_ids"):
        key = "id" if table == "activities" else "activity_id"
        db_session.execute(
            text(f"UPDATE desirelines.{table} SET source = 'canary' WHERE {key} = :id"),
            {"id": other_provider_id},
        )
    db_session.execute(
        INSERT_FENCE,
        [
            BINDING,
            BINDING | {"source": "canary"},
            BINDING | {"uid": "app-beta"},
            BINDING | {"subject": "333"},
        ],
    )
    upsert_mapped_tombstone(db_session, 56, 100)

    with db_session.begin_nested() as savepoint:
        assert db_session.execute(PURGE, BINDING).scalar_one() == 1
        savepoint.rollback()

    db_session.execute(REQUIRE_BINDING, BINDING)
    assert activity_id_for(db_session, 55) is not None
    assert db_session.execute(PURGE, BINDING).scalar_one() == 1
    assert db_session.execute(PURGE, BINDING).scalar_one() == 0
    assert db_session.execute(
        text(
            "SELECT source, external_id FROM desirelines.activity_external_ids ORDER BY external_id"
        )
    ).all() == [("strava", "65"), ("strava", "75"), ("canary", "85")]
    assert db_session.execute(
        text(
            f"SELECT source, user_id, external_owner_id FROM {OWNED_FENCES} ORDER BY 1, 2, 3"
        )
    ).all() == [
        ("canary", "app-alpha", "222"),
        ("strava", "app-alpha", "333"),
        ("strava", "app-beta", "222"),
    ]
    assert (
        db_session.execute(
            text("SELECT external_id FROM desirelines.deleted_activities")
        ).scalar_one()
        == "56"
    )


@pytest.mark.parametrize("remnant", ["activity", "fence"])
def test_missing_binding_with_scoped_data_stops_purge(db_session, remnant):
    if remnant == "activity":
        insert_activity(db_session, 55)
    else:
        db_session.execute(INSERT_FENCE, BINDING)
    with pytest.raises(DBAPIError, match="missing with scoped data"):
        db_session.execute(PURGE, BINDING)


@pytest.mark.parametrize(
    "mapping_change",
    [
        "DELETE FROM desirelines.activity_external_ids WHERE activity_id = :id",
        "UPDATE desirelines.activity_external_ids SET external_owner_id = NULL WHERE activity_id = :id",
        "UPDATE desirelines.activities SET source = 'canary' WHERE id = :id",
        """INSERT INTO desirelines.activity_external_ids (source, external_id, activity_id, external_owner_id)
           VALUES ('canary', '11', :id, '333')""",
    ],
    ids=["unmapped", "unknown-subject", "different-activity-source", "different-alias"],
)
def test_ambiguous_mapping_stops_purge(db_session, mapping_change):
    db_session.execute(INSERT_BINDING, BINDING)
    insert_activity(db_session, 55)
    db_session.execute(text(mapping_change), {"id": activity_id_for(db_session, 55)})
    with (
        pytest.raises(DBAPIError, match="ambiguous mappings"),
        db_session.begin_nested(),
    ):
        db_session.execute(PURGE, BINDING)
    db_session.execute(REQUIRE_BINDING, BINDING)


@pytest.mark.parametrize("binding_present", [True, False], ids=["active", "retry"])
@pytest.mark.parametrize(
    ("activity_source", "unknown_owner"),
    [("strava", None), ("canary", "")],
    ids=["same-source", "cross-source"],
)
def test_known_mapping_does_not_hide_unknown_alias(
    db_session, binding_present, activity_source, unknown_owner
):
    if binding_present:
        db_session.execute(INSERT_BINDING, BINDING)
    insert_activity(db_session, 55, ActivityOwner(OWNER.uid, "333"))
    activity_id = activity_id_for(db_session, 55)
    db_session.execute(
        text("UPDATE desirelines.activities SET source = :source WHERE id = :id"),
        {"id": activity_id, "source": activity_source},
    )
    db_session.execute(
        text(
            "UPDATE desirelines.activity_external_ids SET source = :source WHERE activity_id = :id"
        ),
        {"id": activity_id, "source": activity_source},
    )
    db_session.execute(
        text("""
        INSERT INTO desirelines.activity_external_ids
            (source, external_id, activity_id, external_owner_id)
        VALUES ('strava', '56', :id, :owner)
        """),
        {"id": activity_id, "owner": unknown_owner},
    )

    with (
        pytest.raises(DBAPIError, match="ambiguous mappings"),
        db_session.begin_nested(),
    ):
        db_session.execute(PURGE, BINDING)
    assert activity_id_for(db_session, 56) == activity_id
    if binding_present:
        db_session.execute(REQUIRE_BINDING, BINDING)


@pytest.mark.parametrize("operation", [REQUIRE_BINDING, PURGE], ids=["write", "purge"])
def test_binding_must_match_uid_and_exact_generation(db_session, operation):
    db_session.execute(INSERT_BINDING, BINDING)
    for difference in (
        {"uid": "app-beta"},
        {"generation": "2026-12-11T00:00:00.123456782Z"},
    ):
        with (
            pytest.raises(DBAPIError, match="generation does not match"),
            db_session.begin_nested(),
        ):
            db_session.execute(operation, BINDING | difference)
    for malformed in ({"generation": None}, {"subject": ""}):
        with (
            pytest.raises(DBAPIError, match="requires a complete binding"),
            db_session.begin_nested(),
        ):
            db_session.execute(operation, BINDING | malformed)
    db_session.execute(REQUIRE_BINDING, BINDING)


def test_fence_rejects_transaction_snapshots_that_can_go_stale(engine):
    with (
        engine.connect().execution_options(
            isolation_level="REPEATABLE READ"
        ) as connection,
        pytest.raises(DBAPIError, match="requires read committed"),
    ):
        connection.execute(REQUIRE_BINDING, BINDING)


@pytest.mark.parametrize(
    "purge_first", [False, True], ids=["write-first", "purge-first"]
)
def test_writer_and_purge_serialize_through_commit(engine, purge_first):
    binding = BINDING | {"subject": "444" if purge_first else "555"}
    owner = ActivityOwner(binding["uid"], binding["subject"], binding["generation"])
    external_id = int(owner.subject)
    with (
        Session(engine) as first,
        engine.connect() as waiting_connection,
        Session(waiting_connection, join_transaction_mode="control_fully") as second,
        ExitStack() as stack,
    ):
        first.execute(INSERT_BINDING, binding)
        first.execute(ENABLE_WRITE_GUARD)
        first.commit()

        def write():
            with SqlAlchemyUnitOfWork(lambda: second, owner=owner) as uow:
                assert (
                    uow.activities.insert(make_activity(external_id, owner), 200)
                    is InsertResult.INSERTED
                )
                uow.commit()

        def purge(session):
            return session.execute(PURGE, binding).scalar_one()

        writer = None
        if purge_first:
            assert purge(first) == 0
        else:
            writer = stack.enter_context(
                SqlAlchemyUnitOfWork(lambda: first, owner=owner)
            )
            assert (
                writer.activities.insert(make_activity(external_id, owner), 200)
                is InsertResult.INSERTED
            )

        waiting_connection.execute(text("SET LOCAL statement_timeout = '12s'"))
        pid = waiting_connection.execute(text("SELECT pg_backend_pid()")).scalar_one()
        with ThreadPoolExecutor(max_workers=1) as pool:
            waiting = pool.submit(write) if purge_first else pool.submit(purge, second)
            wait_until_waiting_on_a_lock(engine, pid)
            if writer is None:
                first.commit()
            else:
                writer.commit()
            if purge_first:
                with pytest.raises(DBAPIError, match="generation does not match"):
                    waiting.result(timeout=15)
            else:
                assert waiting.result(timeout=15) == 1
                second.commit()

    with engine.connect() as observer:
        assert activity_id_for(observer, external_id) is None
        assert observer.execute(PURGE, binding).scalar_one() == 0


@pytest.mark.parametrize("commit", [True, False], ids=["commit", "rollback"])
def test_next_transaction_rechecks_generation_after_purge(engine, commit):
    binding = BINDING | {"subject": "666" if commit else "777"}
    owner = ActivityOwner(binding["uid"], binding["subject"], binding["generation"])
    external_id = int(owner.subject)
    with engine.begin() as operator:
        operator.execute(INSERT_BINDING, binding)
        operator.execute(ENABLE_WRITE_GUARD)

    activity = make_activity(external_id, owner)
    with SqlAlchemyUnitOfWork(sessionmaker(engine), owner=owner) as uow:
        assert uow.activities.insert(activity, 200) is InsertResult.INSERTED
        if commit:
            uow.commit()
        else:
            uow.rollback()
        with engine.begin() as operator:
            operator.execute(PURGE, binding)
        with pytest.raises(DBAPIError, match="generation does not match"):
            uow.activities.insert(activity, 201)

    with engine.connect() as connection:
        assert activity_id_for(connection, external_id) is None
