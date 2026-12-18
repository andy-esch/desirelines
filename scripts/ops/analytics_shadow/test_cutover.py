from datetime import UTC, datetime, timedelta
from unittest.mock import Mock, call

from ops.analytics_shadow.cutover import read_evidence, verify
import pytest

NOW = datetime(2026, 12, 13, 13, tzinfo=UTC)
PROJECT = "desirelines-prod"
NATIVE_TOPIC = "desirelines-activity-rows-prod"
GUARDED_TOPIC = "desirelines-activity-rows-guarded-prod"


def receipt(op: str, sequence: int, disposition: str = "applied") -> dict[str, str]:
    return {
        "message_id": str(sequence),
        "published_at": "2026-12-13T12:37:00Z"
        if disposition == "applied"
        else "2026-12-13T12:42:00Z",
        "disposition": disposition,
        "topic": NATIVE_TOPIC if disposition == "applied" else GUARDED_TOPIC,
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
        "native_topic": NATIVE_TOPIC,
        "guarded_topic": GUARDED_TOPIC,
        "capture_start": "2026-12-13T12:34:00Z",
        "capture_end": "2026-12-13T12:45:00Z",
        "native_delivered_through": "2026-12-13T12:40:00Z",
        "native_apply_watermark": "2026-12-13T12:41:00Z",
        "receipts": list(receipts),
    }


UPSERT = receipt("UPSERT", 1)
DELETE = receipt("DELETE", 2)


def test_latest_applied_delete_is_the_seed_and_pending_stays_out() -> None:
    pending = {
        **receipt("UPSERT", 3, "pending"),
        "published_at": UPSERT["published_at"],
    }
    evidence = read_evidence(capture(pending, DELETE, UPSERT), NOW)

    (seed,) = evidence.seeds
    assert (seed.id, seed.subject, seed.op, seed.seq) == (
        9007199254741001,
        31,
        "DELETE",
        DELETE["seq"],
    )
    assert evidence.pending == 1


def test_guarded_update_before_native_drain_cannot_advance_seed() -> None:
    guarded = {**receipt("UPSERT", 3), "topic": GUARDED_TOPIC}
    with pytest.raises(ValueError, match="only native-topic receipts can be applied"):
        read_evidence(capture(UPSERT, guarded), NOW)


@pytest.mark.parametrize(
    ("raw", "message"),
    [
        (
            {**capture(UPSERT), "observed_publications": 2},
            "independent publication count",
        ),
        (
            capture({**UPSERT, "disposition": "hold"}),
            "needs reconciliation",
        ),
        (
            capture({**UPSERT, "topic": "another-topic"}),
            "outside the two capture topics",
        ),
        (
            {**capture(UPSERT), "guarded_topic": NATIVE_TOPIC},
            "two distinct capture topics",
        ),
        (
            capture(UPSERT, UPSERT),
            "unique broker message IDs",
        ),
        (
            capture(UPSERT, {**DELETE, "subject": "32"}),
            "conflicting ownership",
        ),
        (
            capture({**UPSERT, "published_at": "2026-12-13T12:42:00Z"}),
            "after the native delivery bound",
        ),
        (
            capture({**UPSERT, "published_at": "2026-12-13T12:45:00Z"}),
            "outside the capture window",
        ),
    ],
)
def test_ambiguous_or_incomplete_capture_stops(
    raw: dict[str, object], message: str
) -> None:
    with pytest.raises(ValueError, match=message):
        read_evidence(raw, NOW)


@pytest.mark.parametrize("table", ["activities_live", "activities_guarded"])
def test_renamed_direct_subscription_stops_before_bigquery(table: str) -> None:
    clients = Mock()
    clients.db.project = PROJECT
    subscriptions = f"projects/{PROJECT}/subscriptions"
    alias = {
        "name": "alternate",
        "bigqueryConfig": {"table": f"{PROJECT}.desirelines.{table}"},
    }
    clients.pubsub.request.side_effect = [
        {"nextPageToken": "next/+page"},
        {"subscriptions": [alias]},
    ]

    with pytest.raises(ValueError, match="detach direct BigQuery subscriptions"):
        verify(clients.db, clients.pubsub, "desirelines", read_evidence(capture(), NOW))

    assert clients.pubsub.request.call_args_list == [
        call("GET", subscriptions),
        call("GET", subscriptions + "?pageToken=next%2F%2Bpage"),
    ]
    clients.db.query.assert_not_called()
    clients.db.get_table.assert_not_called()


@pytest.mark.parametrize(
    ("seconds", "applied_differences", "message"),
    [
        (-1, 0, "watermark differs"),
        (1, 0, "watermark differs"),
        (0, 1, "applied_row_differences=1"),
    ],
)
def test_gate_requires_the_reviewed_applied_baseline(
    seconds: int, applied_differences: int, message: str
) -> None:
    clients = Mock()
    clients.db.project = PROJECT
    clients.pubsub.request.return_value = {}
    table = clients.db.get_table.return_value
    table.table_type = "TABLE"
    table.table_constraints.primary_key.columns = ["id"]
    evidence = read_evidence(capture(), NOW)
    clients.db.query.return_value.result.return_value = [
        {
            "source_watermark": evidence.native_apply_watermark
            + timedelta(seconds=seconds),
            "copy_watermark": None,
            "applied_row_differences": applied_differences,
            "row_differences": 0,
        }
    ]
    with pytest.raises(ValueError, match=message):
        verify(clients.db, clients.pubsub, "desirelines", evidence)
