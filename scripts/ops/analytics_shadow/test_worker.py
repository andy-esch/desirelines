from unittest.mock import Mock

from google.cloud import bigquery
from google.protobuf.message import Message
from ops.analytics_shadow.worker import PROJECT, ShadowWriter
from ops.dlq_replay import PubSub
import pytest


@pytest.fixture
def db() -> Mock:
    return Mock(spec=bigquery.Client, project=PROJECT)


@pytest.fixture
def pubsub() -> Mock:
    return Mock(spec=PubSub)


@pytest.fixture
def worker(db: Mock, pubsub: Mock) -> ShadowWriter:
    return ShadowWriter(
        db,
        pubsub,
        "0123456789ab",
        [bigquery.SchemaField("id", "INTEGER")],
        Message,
    )


def test_empty_pull_submits_no_query(
    worker: ShadowWriter, db: Mock, pubsub: Mock
) -> None:
    pubsub.pull.return_value = []
    assert worker.run_batch() is None
    db.query.assert_not_called()
    pubsub.ack.assert_not_called()


def test_unbound_message_is_not_acknowledged(
    worker: ShadowWriter, db: Mock, pubsub: Mock
) -> None:
    pubsub.pull.return_value = [{"ackId": "lease", "message": {}}]
    with pytest.raises(ValueError, match="unsupported activity ownership"):
        worker.run_batch()
    db.query.assert_not_called()
    pubsub.ack.assert_not_called()


@pytest.mark.parametrize("commit_confirmed", [True, False])
def test_ack_requires_confirmed_commit(
    worker: ShadowWriter,
    db: Mock,
    pubsub: Mock,
    monkeypatch: pytest.MonkeyPatch,
    *,
    commit_confirmed: bool,
) -> None:
    pubsub.pull.return_value = [
        {"ackId": "lease-a", "message": {"messageId": "a"}},
        {"ackId": "lease-b", "message": {"messageId": "b"}},
    ]
    monkeypatch.setattr("ops.analytics_shadow.worker.decode", lambda msg, _: msg)
    job = db.query.return_value

    def confirm_commit(*, timeout: int, job_retry: None) -> None:
        assert timeout > 0
        assert job_retry is None
        pubsub.ack.assert_not_called()
        if not commit_confirmed:
            raise TimeoutError("commit outcome unknown")

    job.result.side_effect = confirm_commit
    if commit_confirmed:
        assert worker.run_batch() is job
        pubsub.ack.assert_called_once_with(worker.subscription, ["lease-a", "lease-b"])
    else:
        with pytest.raises(TimeoutError, match="commit outcome unknown"):
            worker.run_batch()
        pubsub.ack.assert_not_called()
    job.result.assert_called_once()
