from datetime import UTC, datetime
import json
from pathlib import Path
from typing import Any

import pytest

from stravapipe.domain import (
    MetaAthlete,
    StandardActivity,
    is_non_geographic_activity,
)


def _fixture(name: str) -> dict[str, Any]:
    path = Path(__file__).parent.parent.parent / "fixtures" / name
    return json.loads(path.read_text(encoding="utf-8"))


class TestStandardActivity:
    @pytest.mark.parametrize(
        ("fixture", "activity_id", "type_"),
        [
            ("activity_1.json", 12345678987654321, "Ride"),
            ("activity_2.json", 8726373550, "VirtualRide"),
        ],
    )
    def test_validates_a_strava_activity(
        self, fixture: str, activity_id: int, type_: str
    ):
        """A Strava activity validates into the fields the writer stores."""
        activity = StandardActivity.model_validate(_fixture(fixture))

        assert activity.id == activity_id
        assert activity.type == type_

    def test_computes_sport_and_year_without_inferring_app_uid(self):
        """Provider payloads carry no trusted application UID."""
        activity = StandardActivity.model_validate(_fixture("activity_1.json"))

        assert not hasattr(activity, "user_id")
        assert activity.sport == activity.sport_type
        assert isinstance(activity.year, int)


@pytest.mark.parametrize(
    ("type_", "sport_type", "trainer", "manual", "expected"),
    [
        ("Ride", "Ride", False, False, False),
        ("Ride", "VirtualRide", False, False, True),
        ("VirtualRide", "VirtualRide", False, False, True),
        ("VirtualRun", "Run", False, False, True),
        ("Run", "Run", True, False, True),
        ("Run", "Run", False, True, True),
    ],
)
def test_is_non_geographic_activity(
    type_: str,
    sport_type: str,
    trainer: bool,
    manual: bool,
    expected: bool,
):
    """The shared predicate covers modern, legacy, trainer, and manual cases."""
    activity = StandardActivity(
        id=1,
        athlete=MetaAthlete(id=999, resource_state=1),
        name="x",
        type=type_,
        sport_type=sport_type,
        start_date_local=datetime(2024, 1, 1, tzinfo=UTC),
        distance=1.0,
        moving_time=1,
        elapsed_time=1,
        trainer=trainer,
        manual=manual,
    )

    assert is_non_geographic_activity(activity) is expected
