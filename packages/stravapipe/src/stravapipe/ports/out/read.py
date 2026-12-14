"""Contracts for read adapters"""

# pylint: disable=too-few-public-methods
from abc import ABC, abstractmethod
from collections.abc import Sequence

from stravapipe.domain import StravaTokenSet, SummaryStravaActivity


class ReadStravaToken(ABC):
    """Read Strava access token"""

    @abstractmethod
    def refresh(self) -> StravaTokenSet:
        """Generate a new Strava refresh token"""


class ReadActivities(ABC):
    """Read Strava activities"""

    @abstractmethod
    def read_activities_by_year(self, year: int) -> Sequence[SummaryStravaActivity]:
        """Read all activities in a year from the list endpoint"""
