from pathlib import Path
from unittest.mock import Mock, call

from google.cloud import bigquery
from ops.analytics_shadow.rehearse import (
    GUARDED_TOPIC,
    OLD,
    PROJECT,
    Fixture,
    exercise_staged,
)
import pytest

from stravapipe.adapters.gcp.guarded_analytics import GuardedWriter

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
