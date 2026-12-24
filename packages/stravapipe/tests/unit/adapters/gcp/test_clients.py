import time
from unittest.mock import MagicMock, patch

from google.api_core.exceptions import BadRequest, RetryError, ServiceUnavailable
from google.auth.credentials import AnonymousCredentials
from google.cloud import bigquery
from google.cloud.bigquery import ScalarQueryParameter
import pytest

from stravapipe.adapters.gcp import guarded_analytics
from stravapipe.adapters.gcp._clients import BigQueryClientWrapper
from stravapipe.domain.ownership import ActivityOwner
from stravapipe.exceptions import BigQueryError, StreamingBufferDMLError


class TestBigQueryClientWrapper:
    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_init(self, mock_client_class):
        # This test covers lines 12-13: constructor
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance

        wrapper = BigQueryClientWrapper(project_id="test-project")

        assert wrapper.project_id == "test-project"
        assert wrapper._client == mock_client_instance
        mock_client_class.assert_called_once_with(project="test-project")

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_guarded_purge_targets_the_bound_generation_and_waits_for_commit(
        self, mock_client_class
    ):
        client = mock_client_class.return_value
        client.project = "desirelines-dev"
        wrapper = BigQueryClientWrapper(project_id=client.project)
        owner = ActivityOwner("app-owner", "222", "2026-12-23T00:00:00Z")

        job = client.query.return_value
        job.job_id = "guarded-purge"
        assert wrapper.purge_guarded_connection(owner, environment="dev") == job.job_id

        query, kwargs = client.query.call_args
        assert "`desirelines-dev.desirelines.activities_guarded`" in query[0]
        assert {
            param.name: param.value for param in kwargs["job_config"].query_parameters
        } == {
            "subject": 222,
            "uid": owner.uid,
            "generation": owner.generation,
        }
        job.result.assert_called_once()

    @pytest.mark.parametrize("failing_call", ["POST", "GET"])
    def test_guarded_purge_stops_retrying_when_bigquery_stays_down(
        self, monkeypatch, failing_call
    ):
        """The library's own limit is 10 minutes, longer than Cloud Run's."""
        monkeypatch.setattr(guarded_analytics, "SUBMIT_SECONDS", 0.05)
        monkeypatch.setattr(guarded_analytics, "RESULT_SECONDS", 0.05)
        running = {
            "jobReference": {"projectId": "desirelines-dev", "jobId": "purge"},
            "configuration": {"query": {"query": "purge"}},
            "status": {"state": "RUNNING"},
        }

        def api_request(*, method, **_):
            if method == failing_call:
                raise ServiceUnavailable("BigQuery is down")
            return running

        client = bigquery.Client(
            project="desirelines-dev", credentials=AnonymousCredentials()
        )
        monkeypatch.setattr(client._connection, "api_request", api_request)
        owner = ActivityOwner("app-owner", "222", "2026-12-23T00:00:00Z")

        started = time.monotonic()
        with pytest.raises(RetryError) as failure:
            guarded_analytics.purge_guarded_connection(client, owner, environment="dev")
        assert time.monotonic() - started < 5
        # Once submitted, the purge may still commit.
        notes = getattr(failure.value, "__notes__", [])
        assert any("may still be running" in note for note in notes) == (
            failing_call == "GET"
        )

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_execute_dml_query_streaming_buffer_raises_typed_error(
        self, mock_client_class, caplog
    ):
        """Streaming-buffer rejection raises StreamingBufferDMLError silently.

        The boundary must NOT log at ERROR for this case — it's an expected
        condition during the ~90-min buffer window after a streaming insert.
        The caller decides log severity.
        """
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance

        mock_job = MagicMock()
        mock_job.job_id = "test-job-123"
        mock_job.result.side_effect = BadRequest(
            "UPDATE or DELETE statement over table x.y.z would affect "
            "rows in the streaming buffer, which is not supported"
        )
        mock_client_instance.query.return_value = mock_job

        wrapper = BigQueryClientWrapper(project_id="test-project")

        with caplog.at_level("ERROR"), pytest.raises(StreamingBufferDMLError):
            wrapper.execute_dml_query("DELETE FROM x.y.z WHERE id = @id")

        assert not caplog.records, (
            "execute_dml_query must not log at ERROR for streaming-buffer "
            f"rejections; caller decides severity. Got: {caplog.records}"
        )

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_execute_dml_query_other_bad_request_logs_and_wraps(
        self, mock_client_class, caplog
    ):
        """Non-streaming-buffer BadRequest still logs ERROR and raises BigQueryError."""
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance

        mock_job = MagicMock()
        mock_job.job_id = "test-job-456"
        mock_job.result.side_effect = BadRequest(
            "Syntax error: Unexpected keyword FROM"
        )
        mock_client_instance.query.return_value = mock_job

        wrapper = BigQueryClientWrapper(project_id="test-project")

        with caplog.at_level("ERROR"), pytest.raises(BigQueryError) as exc_info:
            wrapper.execute_dml_query("DELETE BROKEN")

        assert not isinstance(exc_info.value, StreamingBufferDMLError)
        assert any(r.levelname == "ERROR" for r in caplog.records), (
            "Non-streaming-buffer BadRequest should log at ERROR"
        )

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_execute_dml_query_generic_failure_logs_and_wraps(
        self, mock_client_class, caplog
    ):
        """Non-BadRequest exception is logged at ERROR and wrapped as BigQueryError."""
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance

        mock_job = MagicMock()
        mock_job.job_id = "test-job-789"
        mock_job.result.side_effect = RuntimeError("connection refused")
        mock_client_instance.query.return_value = mock_job

        wrapper = BigQueryClientWrapper(project_id="test-project")

        with caplog.at_level("ERROR"), pytest.raises(BigQueryError) as exc_info:
            wrapper.execute_dml_query("DELETE FROM x.y.z")

        assert "Failed to execute DML query" in str(exc_info.value)
        assert any(r.levelname == "ERROR" for r in caplog.records)

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_execute_dml_query_success_returns_rows_affected(self, mock_client_class):
        """Happy path: returns num_dml_affected_rows from the job."""
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance

        mock_job = MagicMock()
        mock_job.job_id = "test-job-ok"
        mock_job.result.return_value = None
        mock_job.num_dml_affected_rows = 7
        mock_client_instance.query.return_value = mock_job

        wrapper = BigQueryClientWrapper(project_id="test-project")
        rows = wrapper.execute_dml_query("DELETE FROM x.y.z WHERE id = @id")

        assert rows == 7

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_rows_affected_is_zero_when_bigquery_reports_none(self, mock_client_class):
        """A statement that affects no rows reports None, which counts as 0."""
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance

        mock_job = MagicMock()
        mock_job.job_id = "test-job-none"
        mock_job.result.return_value = None
        mock_job.num_dml_affected_rows = None
        mock_client_instance.query.return_value = mock_job

        wrapper = BigQueryClientWrapper(project_id="test-project")

        assert wrapper.execute_dml_query("DELETE FROM x.y.z WHERE id = @id") == 0

    @patch("stravapipe.adapters.gcp._clients.BigQueryClient")
    def test_queries_carry_their_parameters(self, mock_client_class):
        """Parameters reach the job, or none when given none."""
        mock_client_instance = MagicMock()
        mock_client_class.return_value = mock_client_instance
        mock_job = MagicMock()
        mock_job.num_dml_affected_rows = 1
        mock_client_instance.query.return_value = mock_job
        params = [ScalarQueryParameter("id", "INT64", 1)]

        wrapper = BigQueryClientWrapper(project_id="test-project")
        wrapper.execute_dml_query("DELETE FROM x.y.z WHERE id = @id", params)
        wrapper.execute_dml_query("DELETE FROM x.y.z")

        with_params, without_params = mock_client_instance.query.call_args_list
        assert with_params.args == ("DELETE FROM x.y.z WHERE id = @id",)
        assert with_params.kwargs["job_config"].query_parameters == params
        assert without_params.args == ("DELETE FROM x.y.z",)
        assert without_params.kwargs["job_config"].query_parameters == []
