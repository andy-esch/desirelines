from pathlib import Path
from unittest.mock import ANY, Mock, call

from google.cloud import bigquery
from google.protobuf.message import Message
from ops.analytics_shadow.rehearse import GUARDED_TOPIC, OLD, Fixture, exercise_staged
from ops.analytics_shadow.worker import PROJECT, ShadowWriter
import pytest

Harness = tuple[ShadowWriter, Mock]


@pytest.fixture
def harness() -> Harness:
    clients = Mock()
    clients.db.project = PROJECT
    schema = [bigquery.SchemaField("id", "INTEGER")]
    return ShadowWriter(
        clients.db,
        clients.pubsub,
        schema,
        Message,
        scratch_suffix="0123456789ab",
    ), clients


def test_empty_batch(harness: Harness) -> None:
    writer, clients = harness
    assert writer.run_batch([]) is None
    assert clients.mock_calls == []


def test_unbound_message_is_not_acknowledged(harness: Harness) -> None:
    writer, clients = harness
    with pytest.raises(ValueError, match="unsupported activity ownership"):
        writer.run_batch([{"ackId": "lease", "message": {}}])
    assert clients.mock_calls == []


@pytest.mark.parametrize("error", [None, TimeoutError("commit outcome unknown")])
def test_ack_requires_confirmed_commit(
    harness: Harness, monkeypatch: pytest.MonkeyPatch, error: TimeoutError | None
) -> None:
    writer, clients = harness
    deliveries = [{"ackId": "lease", "message": {"messageId": "a"}}]
    monkeypatch.setattr("ops.analytics_shadow.worker.decode", lambda msg, _: msg)
    job = clients.db.query.return_value
    job.job_id = "write-job"
    job.result.side_effect = error

    calls = [
        call.db.query(ANY, timeout=ANY, job_retry=None, job_config=ANY),
        call.db.query().result(timeout=ANY, job_retry=None),
    ]
    if error is None:
        assert writer.run_batch(deliveries) is job
        calls.append(call.pubsub.ack(writer.subscription, ["lease"]))
    else:
        with pytest.raises(TimeoutError, match="commit outcome unknown") as failure:
            writer.run_batch(deliveries)
        assert failure.value.__notes__ == [
            "BigQuery job write-job may still be running."
        ]
    assert clients.mock_calls == calls


@pytest.mark.parametrize("activity_id", ["456", "999"])
def test_staged_pull_skips_foreign_deliveries_and_checks_fixture_binding(
    monkeypatch: pytest.MonkeyPatch, activity_id: str
) -> None:
    clients = Mock()
    clients.db.project = PROJECT
    worker = ShadowWriter(clients.db, clients.pubsub, [], Message, scratch_suffix=None)
    fixture = Fixture(worker, Path("publish-rows"), GUARDED_TOPIC, [], {456: 123})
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
        call(earlier["message"], Message),
        call(own["message"], Message),
    ]
    assert clients.mock_calls == [call.pubsub.pull(worker.subscription)] * 2


def test_staged_publish_failure_cleans_up_only_its_fixtures(
    harness: Harness, monkeypatch: pytest.MonkeyPatch
) -> None:
    writer, clients = harness
    monkeypatch.setattr(Fixture, "send", Mock(side_effect=TimeoutError("publish")))

    with pytest.raises(TimeoutError, match="publish"):
        exercise_staged(writer, Path("publish-rows"), GUARDED_TOPIC, [])

    seed, cleanup = clients.db.query.call_args_list
    assert (
        seed.kwargs["job_config"].query_parameters
        == cleanup.kwargs["job_config"].query_parameters
    )
    assert "DELETE FROM" in cleanup.args[0]
    clients.pubsub.ack.assert_not_called()
