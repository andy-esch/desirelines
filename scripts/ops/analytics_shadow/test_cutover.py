from datetime import UTC, datetime
from unittest.mock import Mock

from ops.analytics_shadow.cutover import native_route_frozen, read_evidence, verify
from ops.dlq_replay import ReplayError
import pytest

NOW = datetime(2026, 12, 13, 13, tzinfo=UTC)
NATIVE = "projects/desirelines-dev/subscriptions/desirelines-activities-live-writer-dev"
TOPIC = "projects/desirelines-dev/topics/desirelines-activity-rows-dev"


def receipt(op: str, sequence: int, disposition: str = "applied") -> dict[str, str]:
    return {
        "message_id": str(sequence),
        "published_at": "2026-12-13T12:37:00Z"
        if disposition == "applied"
        else "2026-12-13T12:42:00Z",
        "disposition": disposition,
        "uid": "fixture",
        "subject": "31",
        "generation": "2026-12-01T00:00:00.123456781Z",
        "id": "9007199254741001",
        "seq": f"{sequence:016X}/0000000000000001",
        "op": op,
    }


def capture(*receipts: dict[str, str]) -> dict[str, object]:
    return {
        "observed_publications": len(receipts),
        "capture_start": "2026-12-13T12:34:00Z",
        "capture_end": "2026-12-13T12:45:00Z",
        "native_delivered_through": "2026-12-13T12:40:00Z",
        "receipts": list(receipts),
    }


def test_latest_applied_delete_is_the_seed_and_pending_stays_out() -> None:
    initial = receipt("UPSERT", 1)
    deletion = receipt("DELETE", 2)
    pending = receipt("UPSERT", 3, "pending")
    evidence = read_evidence(capture(pending, deletion, initial), NOW)

    (seed,) = evidence.seeds
    assert (seed.id, seed.subject, seed.op, seed.seq) == (
        9007199254741001,
        31,
        "DELETE",
        deletion["seq"],
    )
    assert evidence.pending == 1


@pytest.mark.parametrize(
    ("raw", "message"),
    [
        (
            {**capture(receipt("UPSERT", 1)), "observed_publications": 2},
            "independent publication count",
        ),
        (
            capture(
                {
                    "message_id": "1",
                    "published_at": "2026-12-13T12:37:00Z",
                    "disposition": "hold",
                }
            ),
            "needs reconciliation",
        ),
        (
            capture(receipt("UPSERT", 1), receipt("UPSERT", 1)),
            "unique broker message IDs",
        ),
        (
            capture(receipt("UPSERT", 1), {**receipt("DELETE", 2), "subject": "32"}),
            "conflicting ownership",
        ),
        (
            capture({**receipt("UPSERT", 1), "published_at": "2026-12-13T12:42:00Z"}),
            "after the native delivery bound",
        ),
        (
            capture({**receipt("UPSERT", 1), "published_at": "2026-12-13T12:45:00Z"}),
            "outside the capture window",
        ),
    ],
)
def test_ambiguous_or_incomplete_capture_stops(
    raw: dict[str, object], message: str
) -> None:
    with pytest.raises(ValueError, match=message):
        read_evidence(raw, NOW)


def test_missing_native_subscription_is_checked_against_the_source_topic() -> None:
    pubsub = Mock()
    pubsub.request.side_effect = [
        ReplayError("Pub/Sub GET failed (HTTP 404)"),
        {"subscriptions": [NATIVE]},
    ]

    assert not native_route_frozen(pubsub, NATIVE, TOPIC)


def test_active_native_subscription_stops_before_bigquery() -> None:
    clients = Mock()
    clients.db.project = "desirelines-prod"
    clients.pubsub.request.return_value = {"detached": False}

    with pytest.raises(ValueError, match="freeze the native subscription"):
        verify(clients.db, clients.pubsub, "desirelines", read_evidence(capture(), NOW))

    clients.db.query.assert_not_called()
    clients.db.get_table.assert_not_called()
