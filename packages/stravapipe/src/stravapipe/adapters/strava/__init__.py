"""Strava adapters.

Provides a layered architecture for Strava API access:

    StravaTokenRepo      - Refreshes tokens via Strava OAuth API
    StravaTokenManager   - Manages token state + thread-safety
    StravaApiClient      - HTTP calls, 401 retry, error translation
    StravaActivitiesRepo - Domain model conversion

Use create_strava_activities_repo to create a fully wired repository.
"""

from stravapipe.adapters.strava._repositories import (
    StravaActivitiesRepo,
    StravaApiClient,
    StravaTokenManager,
    StravaTokenRepo,
    create_strava_activities_repo,
)

__all__ = [
    "StravaActivitiesRepo",
    "StravaApiClient",
    "StravaTokenManager",
    "StravaTokenRepo",
    "create_strava_activities_repo",
]
