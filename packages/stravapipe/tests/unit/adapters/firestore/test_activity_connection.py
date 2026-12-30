"""Cross-language registry decoding and hostile wire-shape checks."""

from dataclasses import fields
from datetime import UTC
import json
from pathlib import Path
from unittest.mock import MagicMock, patch

from google.api_core.datetime_helpers import DatetimeWithNanoseconds
import pytest

from stravapipe.adapters.firestore.activity_connection import (
    ConnectionConflictError,
    ConnectionRecord,
    ConnectionResolver,
    lookup_key,
)
from stravapipe.domain.ownership import ActivityOwner

FIXTURE = (
    Path(__file__).resolve().parents[6]
    / "schemas/test-fixtures/activity_connection.json"
)


def test_shared_contract() -> None:
    data = json.loads(FIXTURE.read_text())
    record = ConnectionRecord.from_dict(data)
    assert {f.name for f in fields(ConnectionRecord)} == set(data)
    assert record.uid != record.subject
    assert record.scopes == ["activity:read_all", "read"]


@pytest.mark.parametrize(
    "subject", ["", "0", "01", "+1", "-1", "1/2", "\uff11\uff12", "9223372036854775808"]
)
def test_invalid_subject(subject: str) -> None:
    with pytest.raises(ValueError, match=r"Strava subject|invalid|unexpected|legacy"):
        lookup_key(subject)


@pytest.mark.parametrize(
    "change",
    [
        {"uid": "../other"},
        {"uid": ""},
        {"uid": "x" * 129},
        {"uid": "line\nbreak"},
        {"schema_version": 2},
        {"schema_version": True},
        {"scopes": None},
        {"scopes": [" read"]},
        {"scopes": [123]},
        {"scopes": ["read", "read"]},
        {"status": "unknown"},
        {"status": []},
        {"provenance": []},
        {"provider": "other"},
        {"provenance": "legacy_uid", "bootstrap_id": "x"},
        {"extra": "future-field"},
        {"bootstrap_id": "../operation"},
        {"bootstrap_id": "x" * 129},
        {"bootstrap_id": "é" * 65},
        {"uid": "222", "provenance": "legacy_uid", "bootstrap_id": ""},
        {"provenance": "owner_move", "bootstrap_id": ""},
        {
            "uid": "222",
            "subject": "222",
            "provenance": "owner_move",
            "bootstrap_id": "x",
        },
    ],
)
def test_reject_invalid_record(change: dict) -> None:
    data = json.loads(FIXTURE.read_text()) | change
    with pytest.raises(ValueError, match=r"Strava subject|invalid|unexpected|legacy"):
        ConnectionRecord.from_dict(data)


def test_moved_account_keeps_its_subject_under_a_new_uid() -> None:
    moved = {"provenance": "owner_move", "bootstrap_id": "migration"}
    record = ConnectionRecord.from_dict(json.loads(FIXTURE.read_text()) | moved)
    assert record.uid != record.subject


@pytest.mark.parametrize(
    "case",
    json.loads(FIXTURE.with_name("activity_connection_scopes.json").read_text()),
    ids=lambda case: case["name"],
)
def test_shared_scope_contract(case: dict) -> None:
    data = json.loads(FIXTURE.read_text()) | {"scopes": case["scopes"]}
    if case["valid"]:
        assert ConnectionRecord.from_dict(data).scopes == case["scopes"]
    else:
        with pytest.raises(ValueError, match="invalid connection record"):
            ConnectionRecord.from_dict(data)


def test_resolve_uses_a_read_only_transaction():
    client = MagicMock()
    with patch(
        "stravapipe.adapters.firestore.activity_connection.transactional"
    ) as decorate:
        record = ConnectionResolver(client).resolve("222")
    client.transaction.assert_called_once_with(read_only=True)
    assert record is decorate.return_value.return_value
    decorate.return_value.assert_called_once_with(
        client.transaction.return_value, "222"
    )


def test_owner_generation_requires_the_lookup_creation_time() -> None:
    data = json.loads(FIXTURE.read_text())
    client = MagicMock()
    lookup = client.collection("provider_accounts").document(
        lookup_key(data["subject"])
    )
    connection = (
        client.collection("users")
        .document(data["uid"])
        .collection("connections")
        .document("strava")
    )
    for ref in (lookup, connection):
        ref.get.return_value.exists = True
        ref.get.return_value.to_dict.return_value = data
    lookup.get.return_value.create_time = DatetimeWithNanoseconds(
        2026, 12, 3, nanosecond=123456780, tzinfo=UTC
    )
    transaction = client.transaction.return_value
    resolver = ConnectionResolver(client)
    assert resolver.resolve_in_transaction(
        transaction, data["subject"]
    ) == ActivityOwner(data["uid"], data["subject"], "2026-12-03T00:00:00.12345678Z")

    lookup.get.return_value.create_time = None
    with pytest.raises(ConnectionConflictError, match="lacks a generation"):
        resolver.resolve_in_transaction(transaction, data["subject"])
