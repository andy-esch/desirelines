"""GCP adapters."""

from stravapipe.adapters.gcp._clients import BigQueryClientWrapper


def make_bigquery_client_wrapper(*, project_id: str) -> BigQueryClientWrapper:
    """Create a BigQuery client wrapper for the given project."""
    return BigQueryClientWrapper(project_id=project_id)


__all__ = ["BigQueryClientWrapper", "make_bigquery_client_wrapper"]
