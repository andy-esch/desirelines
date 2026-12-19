"""User deletion application services."""

from stravapipe.application.deletion.bq_user_deletion_service import (
    LIVE_ACTIVITIES_TABLE,
    BQUserDeletionService,
)

__all__ = [
    "LIVE_ACTIVITIES_TABLE",
    "BQUserDeletionService",
]
