"""Unit tests for BQUserDeletionService."""

from unittest.mock import MagicMock

import pytest

from stravapipe.application.deletion import BQUserDeletionService
from stravapipe.exceptions import BigQueryError


@pytest.fixture
def mock_client():
    client = MagicMock()
    client.project_id = "test-project"
    return client


@pytest.fixture
def service(mock_client):
    return BQUserDeletionService(
        client=mock_client,
        dataset_id="test_dataset",
    )


class TestBQUserDeletionService:
    def test_purges_only_the_live_table(self, service, mock_client):
        """The retired tables are gone; a delete against one would fail cleanup."""
        mock_client.execute_dml_query.return_value = 5

        assert service.run("12345", "corr-123", 1704067200) == 5

        (query, _), _ = mock_client.execute_dml_query.call_args
        mock_client.execute_dml_query.assert_called_once()
        assert "DELETE FROM `test-project.test_dataset.activities_live`" in query

    def test_retains_no_copy_of_the_deleted_data(self, service, mock_client):
        """No archive table: a copy of the rows would defeat the deletion."""
        mock_client.execute_dml_query.return_value = 1
        service.run("12345", "corr-123", 1704067200)

        queries = [c.args[0] for c in mock_client.execute_dml_query.call_args_list]
        assert not any("INSERT" in q.upper() for q in queries)
        assert not any("deleted_activities" in q for q in queries)

    def test_handles_no_data_to_delete(self, service, mock_client):
        mock_client.execute_dml_query.return_value = 0

        assert service.run("99999", "corr-456", 1704067200) == 0

    def test_uses_parameterized_queries(self, service, mock_client):
        """The athlete id reaches BigQuery as a bound parameter, never inlined."""
        mock_client.execute_dml_query.return_value = 0

        service.run("12345", "corr-123", 1704067200)

        for call in mock_client.execute_dml_query.call_args_list:
            query, params = call.args
            assert [(p.name, p.value) for p in params] == [("subject", "12345")]
            assert "12345" not in query

    def test_raises_on_bq_failure(self, service, mock_client):
        mock_client.execute_dml_query.side_effect = BigQueryError("BQ error")

        with pytest.raises(BigQueryError, match="BQ error"):
            service.run("12345", "corr-123", 1704067200)
