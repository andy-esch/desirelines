"""Configuration for PostgreSQL writer cloud function.

The writer needs no Strava API credentials: the dispatcher puts the activity
data in each event before publishing to Pub/Sub.
"""

from pydantic import Field

from stravapipe.config._postgres_service import (
    PostgresServiceConfig,
    load_postgres_service_config,
)


class PostgresWriterConfig(PostgresServiceConfig):
    """Configuration for the PostgreSQL writer cloud function.

    Loads configuration from environment variables and optionally from .env file.

    Shared settings (gcp_project_id, log_level, postgres_connection_string,
    readiness_timeout) come from PostgresServiceConfig.
    """

    enable_cloud_logging: bool = False
    firestore_database: str = Field(
        default="desirelines-user-configs",
        description="Server-owned connection registry database",
    )


def load_postgres_writer_config() -> PostgresWriterConfig:
    """Load and validate configuration for the PostgreSQL writer function.

    Priority order:
    1. Environment variables
    2. .env file (if present)

    Returns:
        Validated PostgresWriterConfig object.

    Raises:
        ValidationError: If required configuration is missing or invalid.
        ConnectionStringError: If PostgreSQL connection string is missing or invalid.
    """
    return load_postgres_service_config(PostgresWriterConfig)
