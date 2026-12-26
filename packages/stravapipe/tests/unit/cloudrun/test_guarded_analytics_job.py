import base64
from datetime import UTC, datetime, timedelta
import json
from typing import Any
from unittest.mock import ANY, MagicMock, Mock, call

from google.api_core.exceptions import BadRequest, Forbidden
from google.cloud import bigquery
import pytest

from stravapipe.adapters.gcp.guarded_analytics import GuardedWriter
from stravapipe.cloudrun import guarded_analytics_job as job
from stravapipe.types.generated.bq_activity_rows_pb2 import ActivityRow

DEV_PROJECT = "desirelines-dev"


@pytest.fixture
def clients(monkeypatch: pytest.MonkeyPatch) -> MagicMock:
    clients = MagicMock()
    clients.db.project = DEV_PROJECT
    clients.db.get_table.return_value.schema = [bigquery.SchemaField("id", "INTEGER")]
    clients.cloud_db.return_value.__enter__.return_value = clients.db
    clients.authorized_session.return_value.__enter__.return_value = clients.pubsub
    clients.adc.return_value = (clients.credentials, DEV_PROJECT)
    monkeypatch.setattr(job.google.auth, "default", clients.adc)
    monkeypatch.setattr(job, "AuthorizedSession", clients.authorized_session)
    monkeypatch.setattr(job.bigquery, "Client", clients.cloud_db)
    clients.expire.return_value = 0
    monkeypatch.setattr(GuardedWriter, "delete_expired_connections", clients.expire)
    return clients


def published(age: timedelta) -> str:
    # Pub/Sub's format: UTC with a Z suffix.
    return (datetime.now(UTC) - age).isoformat().replace("+00:00", "Z")


def delivery(
    activity_id: int = 9007199254741001,
    lease: str = "lease",
    age: timedelta = timedelta(0),
) -> dict[str, Any]:
    row = ActivityRow(
        id=activity_id,
        _CHANGE_TYPE="DELETE",
        _CHANGE_SEQUENCE_NUMBER="0000000000000064/0000000000000001",
    )
    return {
        "ackId": lease,
        "message": {
            "messageId": "delivery",
            "publishTime": published(age),
            "data": base64.b64encode(row.SerializeToString()).decode(),
            "attributes": {
                "activity_owner_version": "1",
                "activity_owner_provider": "strava",
                "activity_owner_uid": "uid",
                "activity_owner_subject": "123",
                "activity_owner_generation": "2026-12-01T00:00:00.123456781Z",
            },
        },
    }


@pytest.mark.parametrize("environment", ["dev", "prod"])
@pytest.mark.parametrize("commit_times_out", [False, True])
def test_acknowledges_only_after_bigquery_commit(
    clients: MagicMock, environment: str, commit_times_out: bool
) -> None:
    project_id = f"desirelines-{environment}"
    args = [] if environment == "dev" else ["--environment", environment]
    clients.adc.return_value = (clients.credentials, project_id)
    clients.db.project = project_id
    subscription = (
        f"{job.PUBSUB_API}/projects/{project_id}/subscriptions/"
        f"desirelines-activity-rows-guarded-writer-{environment}"
    )

    response = clients.pubsub.post.return_value
    response.status_code = 200
    response.json.side_effect = [{"receivedMessages": [delivery()]}, {}]
    clients.db.query.return_value.job_id = "write-job"
    if commit_times_out:
        clients.db.query.return_value.result.side_effect = TimeoutError(
            "commit outcome unknown"
        )
        with pytest.raises(TimeoutError, match="commit outcome unknown") as failure:
            job.main(args)
        assert failure.value.__notes__ == [
            "BigQuery job write-job may still be running."
        ]
    else:
        job.main(args)

    clients.cloud_db.assert_called_once_with(
        project=project_id, location="US", credentials=clients.credentials
    )
    clients.db.get_table.assert_called_once_with(
        f"{project_id}.desirelines.activities_guarded", timeout=15
    )
    sql = clients.db.query.call_args.args[0]
    for table in (
        "activities_guarded",
        "activities_guarded_connections",
        "activities_guarded_order",
    ):
        assert f"`{project_id}.desirelines.{table}`" in sql
    config = clients.db.query.call_args.kwargs["job_config"]
    assert json.loads(config.query_parameters[0].values[0])["id"] == "9007199254741001"
    observed = [
        item
        for item in clients.mock_calls
        if item[0] in {"pubsub.post", "db.query", "db.query().result"}
    ]
    expected = [
        call.pubsub.post(
            f"{subscription}:pull",
            json={"maxMessages": 50},
            allow_redirects=False,
            timeout=45,
        ),
        call.db.query(ANY, retry=ANY, job_retry=None, timeout=20, job_config=ANY),
        call.db.query().result(retry=ANY, timeout=65, job_retry=None),
    ]
    if not commit_times_out:
        expected += [
            call.pubsub.post(
                f"{subscription}:acknowledge",
                json={"ackIds": ["lease"]},
                allow_redirects=False,
                timeout=15,
            ),
            expected[0],
        ]
    assert observed == expected


def test_ack_failure_reports_failed_execution(clients: MagicMock) -> None:
    pull = Mock(status_code=200, content=b"deliveries")
    pull.json.return_value = {"receivedMessages": [delivery()]}
    clients.pubsub.post.side_effect = [pull, Mock(status_code=503)]
    clients.db.query.return_value.job_id = "write-job"
    with pytest.raises(RuntimeError, match="acknowledge returned HTTP 503") as failure:
        job.main([])
    assert failure.value.__notes__ == [
        "BigQuery job write-job committed before acknowledgement failed."
    ]
    clients.db.query.return_value.result.assert_called_once()


@pytest.mark.parametrize("content", [b"", b"{}"])
def test_empty_pull_avoids_bigquery_write(clients: MagicMock, content: bytes) -> None:
    clients.pubsub.post.return_value.status_code = 200
    clients.pubsub.post.return_value.content = content
    clients.pubsub.post.return_value.json.return_value = {}
    job.main([])
    clients.db.query.assert_not_called()
    assert clients.pubsub.post.call_count == 1


@pytest.mark.parametrize("body", [[], {"receivedMessages": ["not a delivery"]}])
def test_malformed_pull_stops_without_acknowledging(
    clients: MagicMock, body: object
) -> None:
    clients.pubsub.post.return_value.status_code = 200
    clients.pubsub.post.return_value.json.return_value = body
    with pytest.raises(ValueError, match="Invalid guarded Pub/Sub pull response"):
        job.main([])
    clients.db.query.assert_not_called()
    assert clients.pubsub.post.call_count == 1


@pytest.mark.parametrize(
    ("environment", "adc_project"),
    [("dev", "desirelines-prod"), ("prod", "desirelines-dev"), ("prod", None)],
)
def test_refuses_mismatched_adc_project_before_opening_clients(
    clients: MagicMock, environment: str, adc_project: str | None
) -> None:
    clients.adc.return_value = (clients.credentials, adc_project)
    with pytest.raises(
        ValueError, match=f"Expected ADC project desirelines-{environment}"
    ):
        job.main(["--environment", environment])
    clients.authorized_session.assert_not_called()
    clients.cloud_db.assert_not_called()


def test_refuses_unknown_environment_before_requesting_credentials(
    clients: MagicMock,
) -> None:
    with pytest.raises(SystemExit) as failure:
        job.main(["--environment", "other"])
    assert failure.value.code == 2
    clients.adc.assert_not_called()


def test_refuses_production_scratch_target(clients: MagicMock) -> None:
    clients.db.project = "desirelines-prod"
    with pytest.raises(
        ValueError, match="scratch mode requires a disposable dev suffix"
    ):
        GuardedWriter(
            clients.db,
            clients.pubsub.ack,
            [],
            environment="prod",
            scratch_suffix="0123456789ab",
        )


@pytest.mark.parametrize(
    "field",
    [
        bigquery.SchemaField("new_column", "STRING"),
        bigquery.SchemaField(
            "athlete", "RECORD", fields=[bigquery.SchemaField("new_column", "STRING")]
        ),
    ],
)
def test_schema_ahead_of_decoder_stops_before_pull(
    clients: MagicMock, field: bigquery.SchemaField
) -> None:
    clients.db.get_table.return_value.schema.append(field)
    with pytest.raises(
        ValueError, match="ActivityRow cannot project guarded table field new_column"
    ):
        job.main([])
    clients.db.query.assert_not_called()
    clients.pubsub.post.assert_not_called()


@pytest.fixture
def queue(clients: MagicMock) -> MagicMock:
    """Serve pulls from ``batches`` and reject writes that include a ``bad`` ID."""
    queue = MagicMock(
        batches=[], bad=set(), acked=[], writes=[], dead=[], publish_status=200
    )

    def post(url: str, *, json: dict[str, object], **_: object) -> Mock:
        response = Mock(status_code=200, content=b"{}")
        if url.endswith(":acknowledge"):
            queue.acked += json["ackIds"]
        elif url.endswith(":publish"):
            response.status_code = queue.publish_status
            queue.dead.append((url, json["messages"], list(queue.acked)))
        else:
            batch = queue.batches.pop(0) if queue.batches else []
            response.json.return_value = {"receivedMessages": batch}
        return response

    def query(_sql: str, *, job_config: bigquery.QueryJobConfig, **_: object) -> Mock:
        rows = job_config.query_parameters[0].values
        ids = {int(json.loads(row)["id"]) for row in rows}
        queue.writes.append(ids)
        result = Mock(job_id="write-job")
        if ids & queue.bad:
            result.result.side_effect = BadRequest("each delivery needs a connection")
        return result

    clients.pubsub.post.side_effect = post
    clients.db.query.side_effect = query
    return queue


def test_drains_every_batch(queue: MagicMock) -> None:
    queue.batches = [[delivery(1, "a")], [delivery(2, "b")]]
    job.main([])
    assert queue.writes == [{1}, {2}]
    assert queue.acked == ["a", "b"]


def test_holds_only_the_rejected_activity(queue: MagicMock) -> None:
    undecodable = {
        "ackId": "junk",
        "message": {"messageId": "junk", "publishTime": published(timedelta(0))},
    }
    queue.batches = [
        [delivery(1, "a"), delivery(2, "b"), delivery(2, "b2"), undecodable],
        [delivery(3, "c")],
    ]
    queue.bad = {2}
    with pytest.raises(RuntimeError, match="Held 3 guarded analytics deliveries"):
        job.main([])
    # The undecodable row stops the first batch before it reaches BigQuery.
    assert queue.writes == [{1}, {2}, {3}]
    assert queue.acked == ["a", "c"]


@pytest.mark.parametrize("held", [False, True])
def test_expired_connections_are_deleted_after_the_drain(
    clients: MagicMock, queue: MagicMock, held: bool
) -> None:
    queue.batches = [[delivery(1, "a")]]
    queue.bad = {1} if held else set()
    clients.expire.side_effect = lambda: queue.writes.append("expire") or 0
    if held:
        with pytest.raises(RuntimeError, match="Held 1 guarded"):
            job.main([])
    else:
        job.main([])
    assert queue.writes[-1] == "expire"
    clients.expire.assert_called_once_with()


def test_a_fully_held_batch_does_not_block_later_rows(queue: MagicMock) -> None:
    """Pub/Sub may return one message per pull, so a batch can be one bad row."""
    queue.batches = [[delivery(2, "bad")], [delivery(1, "good")]]
    queue.bad = {2}
    with pytest.raises(RuntimeError, match="Held 1 guarded analytics deliveries"):
        job.main([])
    assert queue.acked == ["good"]


@pytest.mark.parametrize(
    "conflict", ["row belongs to another athlete", "invalid owner"]
)
def test_conflicting_ownership_does_not_block_other_owners(
    queue: MagicMock, conflict: str
) -> None:
    held = delivery(2, "conflict")
    if conflict == "invalid owner":
        held["message"]["attributes"]["activity_owner_uid"] = ""
    else:
        row = ActivityRow(
            id=2,
            athlete={"id": 999},
            _CHANGE_TYPE="UPSERT",
            _CHANGE_SEQUENCE_NUMBER="0000000000000064/0000000000000001",
        )
        held["message"]["data"] = base64.b64encode(row.SerializeToString()).decode()
    other_owner = delivery(1, "same-pull")
    other_owner["message"]["attributes"] |= {
        "activity_owner_uid": "other",
        "activity_owner_subject": "456",
    }
    queue.batches = [[held, other_owner], [delivery(3, "next-pull")]]
    with pytest.raises(RuntimeError, match="Held 1 guarded analytics deliveries"):
        job.main([])
    assert queue.acked == ["same-pull", "next-pull"]


def test_other_bigquery_errors_stop_the_run(
    clients: MagicMock, queue: MagicMock
) -> None:
    queue.batches = [[delivery(1, "a"), delivery(2, "b")]]
    clients.db.query.side_effect = Forbidden("missing grant")
    with pytest.raises(Forbidden):
        job.main([])
    clients.db.query.assert_called_once()
    assert queue.acked == []


def test_stops_starting_work_when_time_runs_out(
    queue: MagicMock, monkeypatch: pytest.MonkeyPatch
) -> None:
    clock = iter([0, 0, job.WORK_SECONDS])
    monkeypatch.setattr(job.time, "monotonic", lambda: next(clock))
    queue.batches = [[delivery(1, "a")], [delivery(2, "b")]]
    job.main([])
    assert queue.acked == ["a"]
    assert len(queue.batches) == 1


OLD = job.DEAD_LETTER_AFTER + timedelta(minutes=1)
RECENT = job.DEAD_LETTER_AFTER - timedelta(minutes=1)


@pytest.mark.parametrize("environment", ["dev", "prod"])
def test_dead_letters_only_old_rejected_rows(
    clients: MagicMock, queue: MagicMock, environment: str
) -> None:
    project_id = f"desirelines-{environment}"
    clients.adc.return_value = (clients.credentials, project_id)
    clients.db.project = project_id
    old_bad = delivery(2, "old-bad", OLD)
    undecodable = {
        "ackId": "old-junk",
        "message": {
            "messageId": "junk",
            "publishTime": published(OLD),
            "attributes": {"kept": "yes"},
        },
    }
    queue.batches = [
        [delivery(1, "old-good", OLD), old_bad, undecodable],
        [delivery(3, "recent-bad", RECENT), delivery(4, "good")],
    ]
    queue.bad = {2, 3}
    # The run still fails, because these rows were not written.
    with pytest.raises(RuntimeError, match="Held 3 guarded analytics deliveries"):
        job.main(["--environment", environment])
    [(url, messages, acked_before)] = queue.dead
    assert url == (
        f"{job.PUBSUB_API}/projects/{project_id}/topics/"
        f"desirelines-activity-rows-guarded-dlq-{environment}:publish"
    )
    assert messages == [
        {"attributes": {"kept": "yes"}},
        {key: old_bad["message"][key] for key in ("data", "attributes")},
    ]
    # Good rows are finished first, and nothing is removed before it is copied.
    assert acked_before == ["old-good", "good"]
    assert queue.acked == ["old-good", "good", "old-junk", "old-bad"]


def test_dead_letters_in_bounded_batches(queue: MagicMock) -> None:
    ids = range(1, job.MAX_MESSAGES + 2)
    queue.batches = [[delivery(i, str(i), OLD)] for i in ids]
    queue.bad = set(ids)
    with pytest.raises(RuntimeError, match=f"Held {len(ids)} guarded"):
        job.main([])
    assert [len(messages) for _, messages, _ in queue.dead] == [job.MAX_MESSAGES, 1]
    assert queue.acked == [str(i) for i in ids]


def test_failed_dead_letter_keeps_the_row_and_finishes_the_run(
    clients: MagicMock, queue: MagicMock
) -> None:
    queue.batches = [[delivery(2, "bad", OLD)], [delivery(1, "good")]]
    queue.bad = {2}
    queue.publish_status = 403
    with pytest.raises(RuntimeError, match="dead-letter publish returned HTTP 403"):
        job.main([])
    assert queue.acked == ["good"]
    clients.expire.assert_called_once_with()
