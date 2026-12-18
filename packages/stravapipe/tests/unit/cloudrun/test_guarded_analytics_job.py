import base64
import json
from unittest.mock import ANY, MagicMock, Mock, call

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
    return clients


def delivery() -> dict[str, object]:
    row = ActivityRow(
        id=9007199254741001,
        _CHANGE_TYPE="DELETE",
        _CHANGE_SEQUENCE_NUMBER="0000000000000064/0000000000000001",
    )
    return {
        "ackId": "lease",
        "message": {
            "messageId": "delivery",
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
    response.json.return_value = {"receivedMessages": [delivery()]}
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
        call.db.query(ANY, job_retry=None, timeout=20, job_config=ANY),
        call.db.query().result(timeout=65, job_retry=None),
    ]
    if not commit_times_out:
        expected.append(
            call.pubsub.post(
                f"{subscription}:acknowledge",
                json={"ackIds": ["lease"]},
                allow_redirects=False,
                timeout=15,
            )
        )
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
    ("environment", "credential_project"),
    [("dev", "desirelines-prod"), ("prod", "desirelines-dev"), ("prod", None)],
)
def test_refuses_mismatched_credentials_before_opening_clients(
    clients: MagicMock, environment: str, credential_project: str | None
) -> None:
    clients.adc.return_value = (clients.credentials, credential_project)
    with pytest.raises(
        ValueError, match=f"requires desirelines-{environment} credentials"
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
