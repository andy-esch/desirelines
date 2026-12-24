from collections.abc import Sequence
from typing import Any

from google.api_core.exceptions import BadRequest
from google.cloud.bigquery import Client as BigQueryClient
from google.cloud.bigquery import QueryJobConfig, ScalarQueryParameter

from stravapipe.adapters.gcp.guarded_analytics import purge_guarded_connection
from stravapipe.domain.ownership import ActivityOwner
from stravapipe.exceptions import BigQueryError, StreamingBufferDMLError
from stravapipe.shared.logging import get_logger

# BigQuery's error message when a DML targets rows in the streaming buffer.
# Matched as a substring because the surrounding message includes the table
# name and verbiage that varies. Documented at:
#   https://cloud.google.com/bigquery/docs/reference/standard-sql/dml-syntax#limitations
_STREAMING_BUFFER_ERROR_FRAGMENT = "would affect rows in the streaming buffer"

logger = get_logger(__name__)


class BigQueryClientWrapper:
    def __init__(self, *, project_id: str):
        self.project_id = project_id
        self._client = BigQueryClient(project=project_id)

    def get_table(self, table_id: str) -> Any:
        """Fetch table metadata. Used as a lightweight readiness probe."""
        return self._client.get_table(table_id)

    def purge_guarded_connection(
        self, owner: ActivityOwner, *, environment: str
    ) -> str:
        """Return the guarded purge's BigQuery job ID after its commit."""
        job = purge_guarded_connection(self._client, owner, environment=environment)
        return str(job.job_id)

    def execute_dml_query(
        self,
        query: str,
        query_parameters: Sequence[ScalarQueryParameter] | None = None,
    ) -> int:
        """Execute DML query (DELETE, INSERT, UPDATE).

        Args:
            query: SQL DML query string with optional @param placeholders
            query_parameters: List of BigQuery query parameters

        Returns:
            Number of rows affected
        """
        job_config = QueryJobConfig(query_parameters=query_parameters or [])
        job = self._client.query(query, job_config=job_config)

        try:
            _ = job.result()
            # None when the statement affected no rows.
            rows_affected = job.num_dml_affected_rows or 0
        except Exception as e:
            if isinstance(e, BadRequest) and _STREAMING_BUFFER_ERROR_FRAGMENT in str(e):
                # Expected condition: rows are still in BigQuery's streaming
                # buffer (~90 min after streaming insert). Don't log here —
                # the typed exception lets caller handle without alert noise.
                raise StreamingBufferDMLError(
                    f"DML rejected: rows in streaming buffer (job_id={job.job_id})"
                ) from e
            logger.exception("DML query failed", extra={"job_id": str(job.job_id)})
            raise BigQueryError(f"Failed to execute DML query: {e!s}") from e
        logger.debug(
            "DML query completed",
            extra={
                "operation": "bigquery_dml",
                "rows_affected": rows_affected,
                "job_id": job.job_id,
            },
        )
        return int(rows_affected)
