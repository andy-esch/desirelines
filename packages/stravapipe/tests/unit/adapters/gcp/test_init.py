from unittest.mock import patch

from stravapipe.adapters.gcp import BigQueryClientWrapper, make_bigquery_client_wrapper


@patch("stravapipe.adapters.gcp._clients.BigQueryClient")
def test_make_bigquery_client_wrapper_returns_correct_type(mock_client):
    result = make_bigquery_client_wrapper(project_id="test-project")
    assert isinstance(result, BigQueryClientWrapper)
    assert result.project_id == "test-project"
