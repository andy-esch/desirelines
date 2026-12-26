from contextlib import ExitStack
from pathlib import Path
from unittest.mock import ANY, Mock, call

from google.cloud import bigquery
from ops.analytics_shadow.rehearse import (
    GUARDED_TOPIC,
    OLD,
    PROJECT,
    Fixture,
    exercise_staged,
    provision,
    rehearse_view_transition,
)
import pytest

from stravapipe.adapters.gcp.guarded_analytics import (
    GuardedWriter,
    purge_guarded_connection,
)
from stravapipe.domain.ownership import ActivityOwner

Harness = tuple[GuardedWriter, Mock]


@pytest.fixture
def harness() -> Harness:
    clients = Mock()
    clients.db.project = PROJECT
    schema = [bigquery.SchemaField("id", "INTEGER")]
    return GuardedWriter(
        clients.db,
        clients.pubsub.ack,
        schema,
        scratch_suffix="0123456789ab",
    ), clients


def test_unbound_message_is_not_acknowledged(harness: Harness) -> None:
    writer, clients = harness
    with pytest.raises(ValueError, match="unsupported activity ownership"):
        writer.run_batch([{"ackId": "lease", "message": {}}])
    assert clients.mock_calls == []


def test_fixture_purge_uses_the_writers_scratch_tables(harness: Harness) -> None:
    writer, clients = harness
    fixture = Fixture(writer, clients.pubsub, Path("publish-rows"), "scratch-topic", [])

    fixture.purge(ActivityOwner("fixture-123", "123", OLD))

    sql = clients.db.query.call_args.args[0]
    assert f"UPDATE {writer.connections}" in sql
    assert f"DELETE FROM `{writer.dataset}.activities_guarded`" in sql
    assert f"DELETE FROM {writer.order}" in sql


def test_scratch_rehearsal_refuses_staged_dev_before_any_cloud_calls() -> None:
    clients = Mock()
    clients.db.project = PROJECT
    writer = GuardedWriter(
        clients.db, clients.pubsub.ack, [bigquery.SchemaField("id", "INTEGER")]
    )

    with (
        ExitStack() as cleanup,
        pytest.raises(RuntimeError, match="disposable dev dataset"),
    ):
        provision(writer, clients.pubsub, [], cleanup)
    with pytest.raises(RuntimeError, match="disposable dev dataset"):
        rehearse_view_transition(writer)

    assert clients.mock_calls == []


def test_view_rehearsal_keeps_source_when_copy_lacks_a_key(harness: Harness) -> None:
    writer, clients = harness
    clients.db.get_table.side_effect = [
        bigquery.Table(f"{writer.dataset}.activities_live"),
        bigquery.Table(f"{writer.dataset}.activities_guarded"),
    ]

    with pytest.raises(ValueError, match="activity primary key"):
        rehearse_view_transition(writer)

    clients.db.delete_table.assert_not_called()
    clients.db.create_table.assert_not_called()


def test_scratch_reader_rejects_duplicate_ids_in_the_view(harness: Harness) -> None:
    writer, clients = harness
    fixture = Fixture(writer, clients.pubsub, Path("publish-rows"), "scratch-topic", [])
    row = bigquery.Row((123,), {"id": 0})
    clients.db.query.return_value.result.return_value = [row, row]

    with pytest.raises(RuntimeError, match="duplicate activity IDs"):
        fixture.read()

    assert clients.db.query.call_args.args[0] == (
        f"SELECT * FROM `{writer.dataset}.activities_live`"
    )


def test_expiry_deletes_only_connections_closed_past_the_limit(
    harness: Harness,
) -> None:
    writer, clients = harness
    clients.db.query.return_value.num_dml_affected_rows = 2

    assert writer.delete_expired_connections() == 2

    query = clients.db.query.call_args
    assert query.args[0] == (
        f"DELETE FROM {writer.connections} WHERE NOT active "
        "AND closed_at < TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL @days DAY)"
    )
    assert query.kwargs["job_config"].query_parameters == [
        bigquery.ScalarQueryParameter("days", "INT64", 14)
    ]


@pytest.mark.parametrize("environment", ["dev", "prod"])
def test_purge_binds_the_captured_generation_on_the_guarded_tables(
    environment: str,
) -> None:
    db = Mock(project=f"desirelines-{environment}")
    owner = ActivityOwner("app-uid", "9007199254741001", OLD)

    purge_guarded_connection(db, owner, environment=environment)

    query = db.query.call_args
    dataset = f"{db.project}.desirelines"
    assert f"UPDATE `{dataset}.activities_guarded_connections`" in query.args[0]
    assert f"DELETE FROM `{dataset}.activities_guarded`" in query.args[0]
    assert f"DELETE FROM `{dataset}.activities_guarded_order`" in query.args[0]
    assert query.kwargs["job_config"].query_parameters == [
        bigquery.ScalarQueryParameter("subject", "INT64", 9007199254741001),
        bigquery.ScalarQueryParameter("uid", "STRING", "app-uid"),
        bigquery.ScalarQueryParameter("generation", "STRING", OLD),
    ]
    db.query.return_value.result.assert_called_once_with(
        retry=ANY, timeout=65, job_retry=None
    )


@pytest.mark.parametrize(
    ("project", "environment", "suffix", "generation", "error"),
    [
        (PROJECT, "dev", None, None, "requires a connection generation"),
        (
            PROJECT,
            "dev",
            None,
            "2026-12-01T00:00:00.000000Z",
            "invalid activity connection generation",
        ),
        (PROJECT, "prod", None, OLD, "does not match"),
        ("desirelines-prod", "prod", "0123456789ab", OLD, "disposable dev suffix"),
    ],
)
def test_purge_rejects_unverified_inputs_before_querying(
    project: str,
    environment: str,
    suffix: str | None,
    generation: str | None,
    error: str,
) -> None:
    db = Mock(project=project)
    with pytest.raises(ValueError, match=error):
        purge_guarded_connection(
            db,
            ActivityOwner("app-uid", "123", generation),
            environment=environment,
            scratch_suffix=suffix,
        )
    db.query.assert_not_called()


@pytest.mark.parametrize("activity_id", ["456", "999"])
def test_staged_pull_skips_foreign_deliveries_and_checks_fixture_binding(
    monkeypatch: pytest.MonkeyPatch, activity_id: str
) -> None:
    clients = Mock()
    clients.db.project = PROJECT
    worker = GuardedWriter(clients.db, clients.pubsub.ack, [])
    fixture = Fixture(
        worker, clients.pubsub, Path("publish-rows"), GUARDED_TOPIC, [], {456: 123}
    )
    foreign = {"ackId": "foreign", "message": {}}
    own = {
        "ackId": "own",
        "message": {"attributes": {"activity_owner_uid": "fixture-123"}},
    }
    earlier = {**own, "ackId": "earlier"}
    clients.pubsub.pull.side_effect = [[foreign, earlier], [own]]
    binding = {"id": "456", "subject": "123", "uid": "fixture-123", "generation": OLD}
    decode = Mock(
        side_effect=[
            {**binding, "seq": "0000000000000064/0000000000000001"},
            {**binding, "id": activity_id, "seq": "000000000000006E/0000000000000001"},
        ]
    )
    monkeypatch.setattr("ops.analytics_shadow.rehearse.decode", decode)
    if activity_id == "456":
        assert fixture.pull(1, event_second=110) == [own]
    else:
        with pytest.raises(RuntimeError, match="unexpected payload for this run"):
            fixture.pull(1, event_second=110)
    assert decode.call_args_list == [
        call(earlier["message"]),
        call(own["message"]),
    ]
    assert clients.mock_calls == [call.pubsub.pull(worker.subscription)] * 2


def test_staged_publish_failure_cleans_up_only_its_fixtures(
    harness: Harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    writer, clients = harness
    monkeypatch.setattr(Fixture, "send", Mock(side_effect=TimeoutError("publish")))

    with pytest.raises(TimeoutError, match="publish"):
        exercise_staged(writer, clients.pubsub, Path("publish-rows"), GUARDED_TOPIC, [])

    seed, cleanup = clients.db.query.call_args_list
    assert (
        seed.kwargs["job_config"].query_parameters
        == cleanup.kwargs["job_config"].query_parameters
    )
    assert "DELETE FROM" in cleanup.args[0]
    clients.pubsub.ack.assert_not_called()
