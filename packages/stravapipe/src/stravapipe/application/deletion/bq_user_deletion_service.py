"""Submit athlete-scoped BigQuery deletes on Strava deauthorization.

See docs/guides/deauthorization-cleanup.md for CDC limits and retries.
"""

from google.cloud.bigquery import ScalarQueryParameter

from stravapipe.adapters.gcp import BigQueryClientWrapper
from stravapipe.shared.logging import get_logger

logger = get_logger(__name__)

# The live analytics table. The deletion service's readiness check probes it too.
LIVE_ACTIVITIES_TABLE = "activities_live"


class BQUserDeletionService:
    """Submit deletes against the athlete's live analytics table."""

    def __init__(self, client: BigQueryClientWrapper, *, dataset_id: str):
        self._client = client
        self._dataset_id = dataset_id

    def _table(self, name: str) -> str:
        return f"`{self._client.project_id}.{self._dataset_id}.{name}`"

    def run(self, subject: str, correlation_id: str, event_time: int) -> int:
        """Delete rows matching the captured Strava subject.

        Args:
            subject: Strava athlete ID (string)
            correlation_id: Request correlation ID for tracing
            event_time: Strava webhook event_time (Unix timestamp)

        Returns:
            The number of deleted rows

        Raises:
            BigQueryError: If the delete fails (triggers Pub/Sub retry)
        """
        deleted = self._client.execute_dml_query(
            f"""
            DELETE FROM {self._table(LIVE_ACTIVITIES_TABLE)}
            WHERE CAST(athlete.id AS STRING) = @subject
            """,  # noqa: S608 -- fixed table name; subject is bound
            [ScalarQueryParameter("subject", "STRING", subject)],
        )

        # The deletion record: who, when, how much — and none of what was
        # deleted. Retained in Cloud Logging.
        logger.info(
            "Deleted BigQuery data for athlete %s: live=%d",
            subject,
            deleted,
            extra={"correlation_id": correlation_id, "event_time": event_time},
        )
        return deleted
