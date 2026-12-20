from datetime import UTC, datetime, timedelta
import json
from typing import TypedDict
from unittest.mock import Mock, call

from ops.analytics_shadow.cutover import Evidence, read_evidence, verify
import pytest

from stravapipe.domain.ownership import ActivityOwner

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


class GateReport(TypedDict):
    source_watermark: datetime
    copy_watermark: datetime | None
    applied_row_differences: int
    captured_owner_differences: int
    binding_checks: dict[str, int]


def frozen_clients(evidence: Evidence) -> tuple[Mock, GateReport]:
    clients = Mock()
    clients.db.project = PROJECT
    clients.pubsub.request.return_value = {}
    table = clients.db.get_table.return_value
    table.table_type = "TABLE"
    table.table_constraints.primary_key.columns = ["id"]
    job = clients.db.query.return_value
    job.job_id = "sample-job"
    report: GateReport = {
        "source_watermark": evidence.native_apply_watermark,
        "copy_watermark": None,
        "applied_row_differences": 0,
        "captured_owner_differences": 0,
        "binding_checks": {
            "connection_seed_differences": 0,
            "duplicate_connection_subjects": 0,
            "unbound_copy_rows": 0,
        },
    }
    job.result.return_value = [report]
    return clients, report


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
    evidence = read_evidence(capture(), NOW)
    clients, report = frozen_clients(evidence)
    report["source_watermark"] += timedelta(seconds=seconds)
    report["applied_row_differences"] = applied_differences
    with pytest.raises(ValueError, match=message):
        verify(
            clients.db, clients.pubsub, "desirelines", evidence, read_bindings=frozenset
        )


OWNER = ActivityOwner(UPSERT["uid"], UPSERT["subject"], UPSERT["generation"])


@pytest.mark.parametrize("qualified_topics", [False, True])
def test_live_gate_checks_connection_seed_against_two_registry_reads(
    qualified_topics: bool,
) -> None:
    pending = {**receipt("DELETE", 2, "pending"), "id": "9007199254741002"}
    raw = capture(UPSERT, pending)
    if qualified_topics:
        prefix = f"projects/{PROJECT}/topics/"
        raw = {
            **raw,
            "native_topic": prefix + NATIVE_TOPIC,
            "guarded_topic": prefix + GUARDED_TOPIC,
            "receipts": [
                {**event, "topic": prefix + event["topic"]}
                for event in (UPSERT, pending)
            ],
        }
    evidence = read_evidence(raw, NOW)
    clients, _ = frozen_clients(evidence)
    other = ActivityOwner("other", "32", OWNER.generation)
    reader = Mock(return_value=frozenset({OWNER, other}))

    assert (
        verify(
            clients.db, clients.pubsub, "desirelines", evidence, read_bindings=reader
        )
        == "sample-job"
    )
    assert reader.call_count == 2
    sql = clients.db.query.call_args.args[0]
    assert "activities_guarded_connections" in sql
    assert "unbound_copy_rows" in sql
    params = clients.db.query.call_args.kwargs["job_config"].query_parameters
    expected = next(param for param in params if param.name == "bindings")
    assert [json.loads(value)["subject"] for value in expected.values] == ["31", "32"]
    captured = next(param for param in params if param.name == "captured")
    assert [json.loads(value) for value in captured.values] == [
        {"id": 9007199254741001, "subject": "31"},
        {"id": 9007199254741002, "subject": "31"},
    ]


@pytest.mark.parametrize(
    ("native_topic", "guarded_topic"),
    [
        ("temporary-dev-capture", GUARDED_TOPIC),
        (
            NATIVE_TOPIC,
            "projects/desirelines-dev/topics/desirelines-activity-rows-guarded-prod",
        ),
        (GUARDED_TOPIC, NATIVE_TOPIC),
    ],
)
def test_live_gate_rejects_wrong_capture_topics(
    native_topic: str, guarded_topic: str
) -> None:
    raw = {**capture(), "native_topic": native_topic, "guarded_topic": guarded_topic}
    evidence = read_evidence(raw, NOW)
    clients, _ = frozen_clients(evidence)
    reader = Mock()

    with pytest.raises(
        ValueError, match="capture topics differ from the live environment"
    ):
        verify(
            clients.db, clients.pubsub, "desirelines", evidence, read_bindings=reader
        )
    reader.assert_not_called()
    clients.db.query.assert_not_called()


def test_live_gate_rejects_captured_activity_owned_by_another_copied_subject() -> None:
    evidence = read_evidence(capture(receipt("DELETE", 2, "pending")), NOW)
    clients, report = frozen_clients(evidence)
    report["captured_owner_differences"] = 1
    other = ActivityOwner("other", "32", OWNER.generation)

    with pytest.raises(ValueError, match="captured_owner_differences=1"):
        verify(
            clients.db,
            clients.pubsub,
            "desirelines",
            evidence,
            read_bindings=lambda: frozenset({OWNER, other}),
        )


@pytest.mark.parametrize(
    "registry",
    [
        frozenset(),
        frozenset({ActivityOwner("different-uid", OWNER.subject, OWNER.generation)}),
        frozenset({ActivityOwner(OWNER.uid, OWNER.subject, "2026-12-02T00:00:00Z")}),
    ],
)
def test_live_gate_rejects_unresolved_pending_receipts(
    registry: frozenset[ActivityOwner],
) -> None:
    evidence = read_evidence(capture(receipt("DELETE", 2, "pending")), NOW)
    clients, _ = frozen_clients(evidence)

    with pytest.raises(ValueError, match="captured owners differ"):
        verify(
            clients.db,
            clients.pubsub,
            "desirelines",
            evidence,
            read_bindings=lambda: registry,
        )
    clients.db.query.assert_not_called()


@pytest.mark.parametrize(
    "problem",
    [
        "connection_seed_differences",
        "duplicate_connection_subjects",
        "unbound_copy_rows",
    ],
)
def test_live_gate_rejects_missing_or_conflicting_seed_coverage(problem: str) -> None:
    evidence = read_evidence(capture(UPSERT), NOW)
    clients, report = frozen_clients(evidence)
    report["binding_checks"][problem] = 1

    with pytest.raises(ValueError, match=f"{problem}=1"):
        verify(
            clients.db,
            clients.pubsub,
            "desirelines",
            evidence,
            read_bindings=lambda: frozenset({OWNER}),
        )


def test_live_gate_rejects_a_registry_change_after_the_copy_check() -> None:
    evidence = read_evidence(capture(UPSERT), NOW)
    clients, _ = frozen_clients(evidence)
    reader = Mock(side_effect=[frozenset({OWNER}), frozenset()])

    with pytest.raises(ValueError, match="registry bindings changed during the check"):
        verify(
            clients.db, clients.pubsub, "desirelines", evidence, read_bindings=reader
        )
