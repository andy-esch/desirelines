"""Account deletion without a provider, against the Firestore emulator."""

from contextlib import nullcontext
from unittest.mock import MagicMock, patch

from google.cloud.firestore_v1 import Client
import pytest

from stravapipe.adapters.firestore import account_deletion
from stravapipe.adapters.firestore.account_deletion import (
    finish_account_deletion,
    purge_account_documents,
    verify_account_deletion,
)
from stravapipe.adapters.firestore.activity_connection import ConnectionConflictError
from stravapipe.cloudrun.deletion_service_app import (
    DeletionResult,
    _delete_account,
    _DeletionDeps,
)

UID = "app-user"
OTHER = "other-user"


def seed(client: Client, uid: str, state: str = "deleting") -> None:
    documents = {
        f"allowlist/{uid}": {"source": "invitation"},
        f"users/{uid}": {"state": state, "sign_in_email": f"{uid}@example.com"},
        f"users/{uid}/config/v1": {"userId": uid},
        f"users/{uid}/config/v2": {"userId": uid},
        f"invitations/{uid}": {"status": "claimed", "claimed_uid": uid},
    }
    for path, data in documents.items():
        client.document(path).set(data)


def stored(client: Client) -> dict[str, dict | None]:
    """Read every document in the database, including ones no test names."""
    found: dict[str, dict | None] = {}
    pending = [ref for top in client.collections() for ref in top.list_documents()]
    while pending:
        ref = pending.pop()
        snapshot = ref.get()
        if snapshot.exists:
            found[ref.path] = snapshot.to_dict()
        for collection in ref.collections():
            pending.extend(collection.list_documents())
    return found


def deps(client: Client, delete_login: MagicMock) -> _DeletionDeps:
    return _DeletionDeps(
        session_factory=MagicMock(),
        bq_service=MagicMock(),
        firestore_client=client,
        tracer=None,
        deletion_hist=None,
        delete_account_login=delete_login,
    )


def test_deletes_every_document_of_one_account(client: Client) -> None:
    seed(client, OTHER, state="active")
    unrelated = stored(client)
    seed(client, UID)

    assert verify_account_deletion(client, UID)
    assert purge_account_documents(client, UID) == 4
    account = {"state": "deleting", "sign_in_email": f"{UID}@example.com"}
    assert stored(client) == unrelated | {f"users/{UID}": account}

    finish_account_deletion(client, UID)
    assert stored(client) == unrelated
    # A lost reply after completion finds no authority to do anything.
    assert not verify_account_deletion(client, UID)
    assert purge_account_documents(client, UID) == 0
    finish_account_deletion(client, UID)
    assert stored(client) == unrelated


@pytest.mark.parametrize(
    "change",
    [
        {f"users/{UID}": {"state": "active"}},
        {f"users/{UID}": {}},
        {f"users/{UID}/connections/strava": {"status": "active"}},
        {f"users/{UID}/connections/another": {"status": "active"}},
        {"provider_accounts/strava:111": {"uid": UID}},
        {f"deauthorization_cleanup_pending/{UID}": {"subject": "111"}},
        {f"users/{UID}/private/strava_tokens": {"access_token": "live"}},
        {f"users/{UID}/private/profile": {"strava_athlete_id": 1}},
    ],
    ids=[
        "active",
        "stateless",
        "strava",
        "other",
        "lookup",
        "receipt",
        "tokens",
        "profile",
    ],
)
def test_refuses_an_unsafe_account_without_writing(
    client: Client, change: dict
) -> None:
    seed(client, UID)
    for path, data in change.items():
        client.document(path).set(data)
    before = stored(client)
    for action in (
        verify_account_deletion,
        purge_account_documents,
        finish_account_deletion,
    ):
        with pytest.raises(ConnectionConflictError):
            action(client, UID)
    assert stored(client) == before


def test_purges_more_documents_than_one_batch(
    client: Client, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(account_deletion, "PURGE_BATCH", 2)
    seed(client, UID)
    for number in range(5):
        client.document(f"users/{UID}/config/extra-{number}").set({"n": number})
    commits = MagicMock(wraps=client.transaction)
    monkeypatch.setattr(client, "transaction", commits)

    assert purge_account_documents(client, UID) == 9
    assert list(stored(client)) == [f"users/{UID}"]
    # Seven documents in batches of two, an empty batch, then admission.
    assert commits.call_count == 6


@pytest.mark.parametrize("failing", ["postgres", "firestore_docs", "firebase_auth"])
def test_failed_store_keeps_the_record_and_a_retry_finishes(
    client: Client, failing: str
) -> None:
    seed(client, OTHER, state="active")
    unrelated = stored(client)
    seed(client, UID)
    login = MagicMock(return_value=True)
    app = "stravapipe.cloudrun.deletion_service_app"

    with patch(f"{app}.SqlAlchemyUnitOfWork") as uow:
        uow.return_value.__enter__.return_value.activities.delete_by_user.return_value = 0
        faults = {
            "postgres": patch(f"{app}.SqlAlchemyUnitOfWork", side_effect=OSError),
            "firestore_docs": patch(
                f"{app}.purge_account_documents", side_effect=OSError
            ),
            "firebase_auth": nullcontext(),
        }
        login.side_effect = OSError if failing == "firebase_auth" else None
        first = DeletionResult(user_id=UID)
        with faults[failing]:
            assert _delete_account(first, deps(client, login))
        login.side_effect = None
        assert first.errors == [failing]
        assert verify_account_deletion(client, UID)
        assert login.called == (failing == "firebase_auth")

        second = DeletionResult(user_id=UID)
        assert _delete_account(second, deps(client, login))
    assert second.errors == []
    assert stored(client) == unrelated
