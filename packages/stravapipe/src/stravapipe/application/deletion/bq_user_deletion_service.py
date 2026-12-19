"""Submit athlete-scoped BigQuery deletes on Strava deauthorization.

See docs/guides/deauthorization-cleanup.md for CDC limits and retries.
"""

from dataclasses import dataclass

from google.cloud.bigquery import ScalarQueryParameter

from stravapipe.adapters.gcp import BigQueryClientWrapper
from stravapipe.shared.logging import get_logger

logger = get_logger(__name__)

# The live analytics table. The deletion service's readiness check probes it too.
LIVE_ACTIVITIES_TABLE = "activities_live"


@dataclass
class BQDeletionResult:
    """Result of BigQuery user data deletion."""

    activities_deleted: int
    staging_deleted: int
    live_deleted: int


class BQUserDeletionService:
    """Submit deletes against the athlete's legacy and live analytics tables."""

    def __init__(self, client: BigQueryClientWrapper, *, dataset_id: str):
        self._client = client
        self._dataset_id = dataset_id

    def _table(self, name: str) -> str:
        return f"`{self._client.project_id}.{self._dataset_id}.{name}`"

    def run(
        self, subject: str, correlation_id: str, event_time: int
    ) -> BQDeletionResult:
        """Delete rows matching the captured Strava subject from each table.

        Args:
            subject: Strava athlete ID (string)
            correlation_id: Request correlation ID for tracing
            event_time: Strava webhook event_time (Unix timestamp)

        Returns:
            BQDeletionResult with counts of affected rows

        Raises:
            BigQueryError: If any BQ operation fails (triggers Pub/Sub retry)
        """
        subject_param = ScalarQueryParameter("subject", "STRING", subject)

        def purge(table: str) -> int:
            """Delete the athlete's rows from one table."""
            return self._client.execute_dml_query(
                f"""
                DELETE FROM {self._table(table)}
                WHERE CAST(athlete.id AS STRING) = @subject
                """,  # noqa: S608 -- table name from hardcoded purge() args; subject is bound
                [subject_param],
            )

        activities_deleted = purge("activities")
        staging_deleted = purge("activities_staging")
        live_deleted = purge(LIVE_ACTIVITIES_TABLE)

        # The deletion record: who, when, how much — and none of what was
        # deleted. Retained in Cloud Logging.
        logger.info(
            "Deleted BigQuery data for athlete %s: activities=%d staging=%d live=%d",
            subject,
            activities_deleted,
            staging_deleted,
            live_deleted,
            extra={"correlation_id": correlation_id, "event_time": event_time},
        )

        return BQDeletionResult(
            activities_deleted=activities_deleted,
            staging_deleted=staging_deleted,
            live_deleted=live_deleted,
        )
