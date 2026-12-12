from pathlib import Path
from unittest.mock import ANY, Mock, call

from google.cloud import bigquery
from google.protobuf.message import Message
from ops.analytics_shadow.rehearse import OLD, Fixture
from ops.analytics_shadow.worker import (
    GUARDED_TARGET,
    GUARDED_TOPIC,
    PROJECT,
    ShadowWriter,
    WriterTarget,
)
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
        WriterTarget.scratch("0123456789ab"),
        schema,
        Message,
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
    job.result.side_effect = error

    calls = [
        call.db.query(ANY, timeout=ANY, job_retry=None, job_config=ANY),
        call.db.query().result(timeout=ANY, job_retry=None),
    ]
    if error is None:
        assert writer.run_batch(deliveries) is job
        calls.append(call.pubsub.ack(writer.subscription, ["lease"]))
    else:
        with pytest.raises(TimeoutError, match="commit outcome unknown"):
            writer.run_batch(deliveries)
    assert clients.mock_calls == calls


@pytest.mark.parametrize("uid", ["fixture-123", "unrelated-owner"])
def test_staged_pull_only_accepts_this_run(
    monkeypatch: pytest.MonkeyPatch, uid: str
) -> None:
    clients = Mock()
    clients.db.project = PROJECT
    worker = ShadowWriter(clients.db, clients.pubsub, GUARDED_TARGET, [], Message)
    fixture = Fixture(worker, Path("publish-rows"), GUARDED_TOPIC, [], {456: 123})
    deliveries = [{"ackId": "lease", "message": {"messageId": "a"}}]
    clients.pubsub.pull.return_value = deliveries
    monkeypatch.setattr(
        "ops.analytics_shadow.rehearse.decode",
        lambda *_: {"id": "456", "subject": "123", "uid": uid, "generation": OLD},
    )
    if uid == "fixture-123":
        assert fixture.pull(1) == deliveries
    else:
        with pytest.raises(RuntimeError, match="this run's synthetic deliveries"):
            fixture.pull(1)
    assert clients.mock_calls == [
        call.pubsub.pull(
            "projects/desirelines-dev/subscriptions/desirelines-activity-rows-guarded-writer-dev"
        )
    ]
