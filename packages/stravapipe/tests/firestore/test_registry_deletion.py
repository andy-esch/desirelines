"""Firestore deletion tests against the emulator, including bootstrap races."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import os
from unittest.mock import MagicMock, call, patch

from google.cloud.firestore_v1 import Client, Transaction, transactional
import pytest
from sqlalchemy import text
from sqlalchemy.engine import make_url
from sqlalchemy.orm import sessionmaker

from stravapipe.adapters.firestore.activity_connection import (
    PENDING_DEAUTH_COLLECTION,
    ConnectionConflictError,
    ConnectionNotFoundError,
    ConnectionResolver,
    delete_user_documents,
    finalize_connection_cleanup,
    hold_connection_for_cleanup,
    verify_deletion_owner,
)
from stravapipe.adapters.postgres import SqlAlchemyUnitOfWork
from stravapipe.cloudrun.deletion_service_app import (
    DeletionResult,
    _delete_all_stores,
    _delete_connection,
    _DeletionDeps,
)
from stravapipe.domain.ownership import ActivityOwner
from tests.integration.helpers import (
    activity_id_for,
    insert_mapped_activity,
    migrated_database,
)


def account(uid: str) -> dict:
    return {"state": "active", "sign_in_email": f"{uid}@example.com"}


def seed(client: Client, uid: str, subject: str) -> dict:
    record = {
        "schema_version": 1,
        "uid": uid,
        "provider": "strava",
        "subject": subject,
        "scopes": [],
        "status": "active",
        "provenance": "legacy_uid" if uid == subject else "oauth",
        "bootstrap_id": "test",
    }
    client.document(f"allowlist/{uid}").set({})
    client.document(f"users/{uid}").set(account(uid))
    client.document(f"users/{uid}/private/strava_tokens").set({"canary": "private"})
    client.document(f"users/{uid}/private/profile").set(
        {"strava_athlete_id": int(subject)}
    )
    client.document(f"users/{uid}/config/v1").set({"canary": "config"})
    client.document(f"provider_accounts/strava:{subject}").set(record)
    client.document(f"users/{uid}/connections/strava").set(record)
    return record


def test_deletion_is_idempotent_and_preserves_other_owner(client: Client) -> None:
    seed(client, "app-user", "111")
    other = seed(client, "111", "222")
    verify_deletion_owner(client, "app-user", "111")
    assert delete_user_documents(client, "app-user", "111") == 7
    verify_deletion_owner(client, "app-user", "111")  # Reply lost after commit.
    assert delete_user_documents(client, "app-user", "111") == 5
    for path in (
        "allowlist/app-user",
        "provider_accounts/strava:111",
        "users/app-user/connections/strava",
        "users/app-user/private/strava_tokens",
        "users/app-user/private/profile",
        "users/app-user/config/v1",
    ):
        assert not client.document(path).get().exists
    assert client.document("provider_accounts/strava:222").get().to_dict() == other
    assert client.document("users/111/private/strava_tokens").get().to_dict() == {
        "canary": "private"
    }


def _generation(client: Client, subject: str) -> str:
    snapshot = client.document(f"provider_accounts/strava:{subject}").get()
    assert snapshot.create_time is not None
    stamp = snapshot.create_time.timestamp_pb().ToJsonString().removesuffix("Z")
    seconds, _, fraction = stamp.partition(".")
    fraction = fraction.rstrip("0")
    return f"{seconds}.{fraction}Z" if fraction else f"{seconds}Z"


def test_v2_partial_cleanup_resumes_from_its_receipt(client: Client) -> None:
    seed(client, "app-user", "111")
    generation = _generation(client, "111")
    receipt = client.collection(PENDING_DEAUTH_COLLECTION).document("app-user")
    assert verify_deletion_owner(client, "app-user", "111", generation=generation)

    assert (
        delete_user_documents(
            client, "app-user", "111", generation=generation, retry_pending=True
        )
        == 7
    )
    assert not client.document("provider_accounts/strava:111").get().exists
    assert not client.document("users/app-user/connections/strava").get().exists
    assert receipt.get().to_dict() == {"subject": "111", "generation": generation}
    with pytest.raises(ConnectionConflictError):
        verify_deletion_owner(
            client, "app-user", "111", generation="2026-10-02T00:00:00.123456789Z"
        )

    assert verify_deletion_owner(client, "app-user", "111", generation=generation)
    assert (
        delete_user_documents(
            client, "app-user", "111", generation=generation, retry_pending=True
        )
        == 0
    )
    assert receipt.get().exists
    assert delete_user_documents(client, "app-user", "111", generation=generation) == 0
    assert not receipt.get().exists
    # A lost ACK after completion has no authority to perform another purge.
    assert not verify_deletion_owner(client, "app-user", "111", generation=generation)
    assert (
        delete_user_documents(
            client, "app-user", "111", generation=generation, retry_pending=True
        )
        == 0
    )
    assert not receipt.get().exists


def test_v2_pending_receipt_cannot_authorize_cleanup_of_replacement(
    client: Client,
) -> None:
    seed(client, "app-user", "111")
    old_generation = _generation(client, "111")
    delete_user_documents(
        client, "app-user", "111", generation=old_generation, retry_pending=True
    )
    # Install a replacement directly to exercise a race or manual repair.
    seed(client, "app-user", "111")
    replacement_generation = _generation(client, "111")
    assert replacement_generation != old_generation

    with pytest.raises(ConnectionConflictError, match="connection generation"):
        verify_deletion_owner(client, "app-user", "111", generation=old_generation)
    with pytest.raises(ConnectionConflictError, match="connection generation"):
        delete_user_documents(client, "app-user", "111", generation=old_generation)
    with pytest.raises(ConnectionConflictError, match="pending cleanup"):
        verify_deletion_owner(
            client, "app-user", "111", generation=replacement_generation
        )
    assert client.document("users/app-user/private/strava_tokens").get().exists
    assert client.document("allowlist/app-user").get().exists


def test_v2_requires_both_registry_records_on_initial_delivery(client: Client) -> None:
    seed(client, "app-user", "111")
    generation = _generation(client, "111")
    client.document("provider_accounts/strava:111").delete()

    with pytest.raises(ConnectionConflictError, match="incomplete registry pair"):
        verify_deletion_owner(client, "app-user", "111", generation=generation)
    assert client.document("users/app-user/private/strava_tokens").get().exists


@pytest.mark.parametrize(
    ("path", "conflict"),
    [
        ("provider_accounts/strava:111", {"uid": "other"}),
        ("users/app-user/connections/strava", {"subject": "222"}),
        ("provider_accounts/strava:111", {"schema_version": 999}),
        ("users/app-user/connections/strava", {"status": "disconnected"}),
    ],
)
def test_conflict_aborts_all_firestore_deletes_and_can_retry(
    client: Client, path: str, conflict: dict
) -> None:
    record = seed(client, "app-user", "111")
    ref = client.document(path)
    verify_deletion_owner(client, "app-user", "111")
    ref.update(conflict)  # Change after the initial check, before purge.
    with pytest.raises(ConnectionConflictError):
        verify_deletion_owner(client, "app-user", "111")
    with pytest.raises(ConnectionConflictError):
        delete_user_documents(client, "app-user", "111")
    assert client.document("allowlist/app-user").get().exists
    assert client.document("users/app-user/private/strava_tokens").get().exists
    ref.set(record)
    assert delete_user_documents(client, "app-user", "111") == 7


def test_bootstrap_racing_deletion_cannot_resurrect_mapping(client: Client) -> None:
    for value in range(111, 116):
        uid = str(value)
        record = seed(client, uid, uid)

        @transactional
        def bootstrap(tx: Transaction, subject: str, entry: dict) -> None:
            if not client.document(f"allowlist/{subject}").get(transaction=tx).exists:
                return
            tx.set(client.document(f"provider_accounts/strava:{subject}"), entry)
            tx.set(client.document(f"users/{subject}/connections/strava"), entry)

        with ThreadPoolExecutor(max_workers=2) as pool:
            apply = pool.submit(bootstrap, client.transaction(), uid, record)
            purge = pool.submit(delete_user_documents, client, uid, uid)
            apply.result(timeout=30)
            purge.result(timeout=30)
        assert not client.document(f"allowlist/{uid}").get().exists
        assert not client.document(f"provider_accounts/strava:{uid}").get().exists
        assert not client.document(f"users/{uid}/connections/strava").get().exists


def test_disconnect_hold_reserves_pair_and_blocks_legacy_cleanup(
    client: Client,
) -> None:
    record = seed(client, "app-user", "111")
    generation = _generation(client, "111")
    lookup = client.document("provider_accounts/strava:111")
    connection = client.document("users/app-user/connections/strava")

    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    held = lookup.get()
    assert (
        held.to_dict()
        == connection.get().to_dict()
        == record | {"status": "disconnected"}
    )
    assert _generation(client, "111") == generation
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    assert lookup.get().update_time == held.update_time
    with pytest.raises(ConnectionNotFoundError):
        ConnectionResolver(client).resolve("111")

    for legacy_generation in (None, generation):
        with pytest.raises(ConnectionConflictError, match="disconnect hold"):
            verify_deletion_owner(
                client, "app-user", "111", generation=legacy_generation
            )
        with pytest.raises(ConnectionConflictError, match="disconnect hold"):
            delete_user_documents(
                client, "app-user", "111", generation=legacy_generation
            )
    assert lookup.get().to_dict() == held.to_dict()
    assert connection.get().exists
    assert client.document("allowlist/app-user").get().exists
    assert client.document("users/app-user/private/strava_tokens").get().exists
    assert client.document("users/app-user/config/v1").get().exists


def test_disconnect_hold_requires_exact_generation_and_complete_pair(
    client: Client,
) -> None:
    original = seed(client, "app-user", "111")
    generation = _generation(client, "111")
    lookup = client.document("provider_accounts/strava:111")
    lookup.delete()
    with pytest.raises(ConnectionConflictError, match="incomplete registry pair"):
        hold_connection_for_cleanup(client, "app-user", "111", generation=generation)

    seed(client, "app-user", "111")
    with pytest.raises(ConnectionConflictError, match="connection generation"):
        hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    assert lookup.get().to_dict() == original
    assert (
        client.document("users/app-user/connections/strava").get().to_dict() == original
    )


def test_disconnect_hold_does_not_consume_legacy_receipt(client: Client) -> None:
    seed(client, "app-user", "111")
    generation = _generation(client, "111")
    delete_user_documents(
        client, "app-user", "111", generation=generation, retry_pending=True
    )
    with pytest.raises(ConnectionConflictError, match="legacy cleanup receipt"):
        hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    assert verify_deletion_owner(client, "app-user", "111", generation=generation)
    delete_user_documents(client, "app-user", "111", generation=generation)
    assert not hold_connection_for_cleanup(
        client, "app-user", "111", generation=generation
    )


def test_finalization_purges_strava_documents_and_preserves_app_data(
    client: Client,
) -> None:
    seed(client, "app-user", "111")
    other = seed(client, "111", "222")
    generation = _generation(client, "111")
    app_profile = client.document("users/app-user/profile/v1")
    app_profile.set({"displayName": "app profile"})
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)

    assert finalize_connection_cleanup(client, "app-user", "111", generation=generation)
    for path in (
        "provider_accounts/strava:111",
        "users/app-user/connections/strava",
        "users/app-user/private/strava_tokens",
        "users/app-user/private/profile",
    ):
        assert not client.document(path).get().exists
    assert not finalize_connection_cleanup(
        client, "app-user", "111", generation=generation
    )

    assert client.document("allowlist/app-user").get().exists
    assert app_profile.get().to_dict() == {"displayName": "app profile"}
    assert client.document("users/app-user/config/v1").get().to_dict() == {
        "canary": "config"
    }
    assert client.document("provider_accounts/strava:222").get().to_dict() == other
    assert client.document("users/111/private/strava_tokens").get().exists


def _stored(client: Client, *roots: str) -> dict[str, dict | None]:
    """Read every document below ``roots``, including ones no test names."""
    found: dict[str, dict | None] = {}
    pending = [client.document(root) for root in roots]
    while pending:
        ref = pending.pop()
        snapshot = ref.get()
        if snapshot.exists:
            found[ref.path] = snapshot.to_dict()
        for collection in ref.collections():
            pending.extend(collection.list_documents())
    return found


APP_NOTE = {"id": "a", "label": "Trip to Rome"}
APP_CONFIG = {
    "schemaVersion": "2.0",
    "userId": "app-user",
    "goals": {"2026": {"sports": {"cycling": {"goals": [{"value": 5_000_000}]}}}},
    "annotations": {"2026": {"annotations": [APP_NOTE]}},
    "preferences": {"theme": "miami", "distanceUnit": "kilometers"},
}
LINKED_CONFIG = APP_CONFIG | {
    "annotations": {"2026": {"annotations": [APP_NOTE | {"stravaActivityId": "55"}]}}
}


@pytest.mark.parametrize("scoped", [True, False], ids=["scoped", "legacy"])
def test_cleanup_leaves_only_app_owned_documents(client: Client, scoped: bool) -> None:
    seed(client, "app-user", "111")
    seed(client, "111", "222")  # An unrelated UID equals the Strava subject.
    config = client.document("users/app-user/config/v1")
    before_update = config.set(APP_CONFIG).update_time
    unrelated = ("allowlist/111", "provider_accounts/strava:222", "users/111")
    before = _stored(client, *unrelated)
    assert len(before) == 7
    generation = _generation(client, "111")

    if scoped:
        hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)
        assert config.get().update_time == before_update
    else:
        delete_user_documents(client, "app-user", "111", generation=generation)

    remaining = _stored(
        client,
        "allowlist/app-user",
        "provider_accounts/strava:111",
        "users/app-user",
        f"{PENDING_DEAUTH_COLLECTION}/app-user",
    )
    assert remaining == (
        {
            "allowlist/app-user": {},
            "users/app-user": account("app-user"),
            "users/app-user/config/v1": APP_CONFIG,
        }
        if scoped
        else {}
    )
    assert _stored(client, *unrelated) == before


@pytest.mark.parametrize("scoped", [True, False], ids=["scoped", "legacy"])
def test_only_account_deletion_removes_its_claimed_invitation(
    client: Client, scoped: bool
) -> None:
    seed(client, "app-user", "111")
    invitations = {
        "invitations/mine": {"status": "claimed", "claimed_uid": "app-user"},
        "invitations/other": {"status": "claimed", "claimed_uid": "111"},
        # Go writes an empty UID until an invitation is claimed.
        "invitations/pending": {"status": "pending", "claimed_uid": ""},
    }
    for path, invitation in invitations.items():
        client.document(path).set(invitation)
    generation = _generation(client, "111")

    if scoped:
        hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)
    else:
        delete_user_documents(client, "app-user", "111", generation=generation)
        del invitations["invitations/mine"]
    assert _stored(client, *invitations, "invitations/mine") == invitations


def test_scoped_cleanup_removes_strava_links_from_annotations(client: Client) -> None:
    seed(client, "app-user", "111")
    config = client.document("users/app-user/config/v1")
    legacy = {"id": "a", "label": "Trip to Rome", "description": "my own words"}
    internal = {"id": "b", "label": "Race", "custom": {"color": "blue"}}
    unlinked = {"id": "c", "label": "Rest day"}
    both = {"id": "d", "label": "Ride"}
    config.set(
        APP_CONFIG
        | {
            "annotations": {
                "2025": {"annotations": [legacy | {"stravaActivityId": "123"}]},
                "2026": {
                    "annotations": [
                        internal | {"activityId": "456"},
                        unlinked,
                        None,
                        both | {"stravaActivityId": "789", "activityId": "1234"},
                    ],
                    "extra": "keep",
                },
                "2027": {},
            }
        }
    )
    generation = _generation(client, "111")
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    assert finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    assert config.get().to_dict() == APP_CONFIG | {
        "annotations": {
            "2025": {"annotations": [legacy]},
            "2026": {"annotations": [internal, unlinked, None, both], "extra": "keep"},
            "2027": {},
        }
    }


def test_scoped_cleanup_does_not_create_missing_config(client: Client) -> None:
    seed(client, "app-user", "111")
    config = client.document("users/app-user/config/v1")
    config.delete()
    generation = _generation(client, "111")
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    assert finalize_connection_cleanup(client, "app-user", "111", generation=generation)
    assert not config.get().exists


def test_finalization_requires_a_hold(client: Client) -> None:
    record = seed(client, "app-user", "111")
    generation = _generation(client, "111")

    with pytest.raises(
        ConnectionConflictError, match="finalization requires a disconnect hold"
    ):
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    assert client.document("provider_accounts/strava:111").get().to_dict() == record
    assert client.document("users/app-user/private/strava_tokens").get().exists


def test_finalization_rejects_a_legacy_receipt_on_a_held_pair(client: Client) -> None:
    seed(client, "app-user", "111")
    generation = _generation(client, "111")
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    receipt = client.collection(PENDING_DEAUTH_COLLECTION).document("app-user")
    saved = {"subject": "111", "generation": generation}
    receipt.set(saved)

    with pytest.raises(ConnectionConflictError, match="legacy cleanup receipt"):
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    assert receipt.get().to_dict() == saved
    assert (
        client.document("provider_accounts/strava:111").get().get("status")
        == "disconnected"
    )
    assert client.document("users/app-user/connections/strava").get().exists
    assert client.document("users/app-user/private/profile").get().exists


def test_finalization_rejects_an_incomplete_hold(client: Client) -> None:
    seed(client, "app-user", "111")
    generation = _generation(client, "111")
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    client.document("provider_accounts/strava:111").delete()

    with pytest.raises(ConnectionConflictError, match="incomplete registry pair"):
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    assert client.document("users/app-user/connections/strava").get().exists
    assert client.document("users/app-user/private/strava_tokens").get().exists


def test_old_finalization_cannot_touch_a_replacement(client: Client) -> None:
    seed(client, "app-user", "111")
    generation = _generation(client, "111")
    assert hold_connection_for_cleanup(client, "app-user", "111", generation=generation)
    assert finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    replacement = seed(client, "app-user", "111")
    assert _generation(client, "111") != generation
    config = client.document("users/app-user/config/v1")
    replacement_config = {
        "annotations": {"2026": {"annotations": [{"activityId": "1"}]}}
    }
    config.set(replacement_config)
    with pytest.raises(ConnectionConflictError, match="connection generation"):
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    assert config.get().to_dict() == replacement_config
    assert (
        client.document("provider_accounts/strava:111").get().to_dict() == replacement
    )
    assert client.document("users/app-user/private/strava_tokens").get().exists
    assert client.document("users/app-user/private/profile").get().exists


@pytest.fixture
def seeded_connection(client: Client):
    db_url = os.environ.get("POSTGRES_TEST_CONNECTION_STRING")
    if not db_url:
        if os.environ.get("CI") == "true":
            pytest.fail("POSTGRES_TEST_CONNECTION_STRING required in CI")
        pytest.skip("disposable PostgreSQL required for cross-store recovery")
    assert make_url(db_url).host in {"localhost", "127.0.0.1"}

    uid, subject = "app-user", "999"
    seed(client, uid, subject)
    client.document(f"users/{uid}/profile/v1").set({"canary": "app-profile"})
    generation = _generation(client, subject)
    with migrated_database(db_url, 23) as engine:
        with sessionmaker(engine).begin() as operator:
            operator.execute(
                text("""
                    INSERT INTO desirelines.activity_connection_generations
                        (source, external_owner_id, user_id, generation)
                    VALUES ('strava', :subject, :uid, :generation)
                """),
                {"uid": uid, "subject": subject, "generation": generation},
            )
            insert_mapped_activity(operator, 55, 100, uid=uid, subject=subject)
            insert_mapped_activity(operator, 56, 100, uid=subject, subject="111")
        deps = _DeletionDeps(
            sessionmaker(engine), MagicMock(), client, None, None, MagicMock()
        )
        yield engine, ActivityOwner(uid, subject, generation), deps


@pytest.fixture
def scoped_connection(client: Client, seeded_connection):
    engine, owner, _ = seeded_connection
    client.document(f"users/{owner.uid}/config/v1").set(LINKED_CONFIG)
    with engine.begin() as operator:
        operator.execute(
            text("""
                UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE
            """)
        )
    return seeded_connection


def assert_disconnect_held(client: Client, owner: ActivityOwner) -> None:
    user = f"users/{owner.uid}"
    lookup = client.document(f"provider_accounts/strava:{owner.subject}")
    connection = client.document(f"{user}/connections/strava")
    assert lookup.get().get("status") == "disconnected"
    assert connection.get().get("status") == "disconnected"
    assert client.document(f"{user}/private/strava_tokens").get().exists
    assert client.document(f"{user}/config/v1").get().to_dict() == LINKED_CONFIG
    assert _generation(client, owner.subject) == owner.generation


def assert_scoped_cleanup_finalized(client: Client, owner: ActivityOwner) -> None:
    user = f"users/{owner.uid}"
    for path in (
        f"provider_accounts/strava:{owner.subject}",
        f"{user}/connections/strava",
        f"{user}/private/strava_tokens",
        f"{user}/private/profile",
    ):
        assert not client.document(path).get().exists
    assert client.document(f"{user}/config/v1").get().to_dict() == APP_CONFIG
    assert client.document(f"allowlist/{owner.uid}").get().exists
    assert client.document(f"{user}/profile/v1").get().get("canary") == "app-profile"


@pytest.mark.parametrize(
    ("failure_at", "failed_store"),
    [
        ("before-sql-commit", "postgres"),
        ("after-sql-commit", "postgres"),
        ("bigquery", "bigquery"),
        ("before-firestore-commit", "firestore_docs"),
    ],
)
def test_scoped_cleanup_holds_claims_through_partial_failure(
    client: Client, scoped_connection, failure_at: str, failed_store: str
) -> None:
    engine, owner, deps = scoped_connection
    uid, subject = owner.uid, owner.subject
    other = seed(client, subject, "111")  # An unrelated UID equals the Strava subject.
    lookup = client.document(f"provider_accounts/strava:{subject}")

    def purge_while_held(captured: ActivityOwner) -> str:
        assert captured == owner
        assert_disconnect_held(client, owner)
        return "guarded-purge-fixture"

    analytics = MagicMock(side_effect=purge_while_held)
    commit = SqlAlchemyUnitOfWork.commit

    def interrupt_sql(uow: SqlAlchemyUnitOfWork) -> None:
        if failure_at == "after-sql-commit":
            commit(uow)
        raise RuntimeError("interrupted SQL purge")

    result = DeletionResult(uid)
    with ExitStack() as attempt:
        if failed_store == "bigquery":
            analytics.side_effect = TimeoutError("guarded purge result unavailable")
        elif failed_store == "firestore_docs":
            # Interrupt finalization after the annotation update is staged.
            attempt.enter_context(
                patch.object(
                    Transaction,
                    "delete",
                    side_effect=RuntimeError("interrupted Firestore finalization"),
                )
            )
        else:
            attempt.enter_context(
                patch.object(SqlAlchemyUnitOfWork, "commit", interrupt_sql)
            )
        assert _delete_connection(result, deps, owner, analytics)

    assert result.errors == [failed_store]
    assert analytics.call_count == int(failed_store != "postgres")
    assert_disconnect_held(client, owner)
    with engine.connect() as observer:
        assert (activity_id_for(observer, 55) is not None) == (
            failure_at == "before-sql-commit"
        )

    analytics.reset_mock()
    analytics.side_effect = purge_while_held
    retry = DeletionResult(uid)
    assert _delete_connection(retry, deps, owner, analytics)
    analytics.assert_called_once_with(owner)
    assert not retry.has_errors
    with engine.connect() as observer:
        assert activity_id_for(observer, 55) is None
        assert activity_id_for(observer, 56) is not None
    assert_scoped_cleanup_finalized(client, owner)
    assert client.document("provider_accounts/strava:111").get().to_dict() == other

    analytics.reset_mock()
    assert not _delete_connection(DeletionResult(uid), deps, owner, analytics)
    replacement = seed(client, uid, subject)
    with pytest.raises(ConnectionConflictError, match="connection generation"):
        _delete_connection(DeletionResult(uid), deps, owner, analytics)
    analytics.assert_not_called()
    assert lookup.get().to_dict() == replacement
    assert client.document(f"users/{uid}/private/strava_tokens").get().exists


def test_scoped_retry_skips_after_finalization_commits_without_a_response(
    client: Client, scoped_connection
) -> None:
    engine, owner, deps = scoped_connection
    analytics = MagicMock(return_value="guarded-purge-fixture")

    def lose_commit_response(
        client: Client, uid: str, subject: str, *, generation: str
    ):
        assert finalize_connection_cleanup(client, uid, subject, generation=generation)
        raise RuntimeError("lost Firestore commit response")

    result = DeletionResult(owner.uid)
    with patch(
        "stravapipe.cloudrun.deletion_service_app.finalize_connection_cleanup",
        side_effect=lose_commit_response,
    ):
        assert _delete_connection(result, deps, owner, analytics)
    assert result.errors == ["firestore_docs"]
    with engine.connect() as observer:
        assert activity_id_for(observer, 55) is None
    assert_scoped_cleanup_finalized(client, owner)

    assert not _delete_connection(DeletionResult(owner.uid), deps, owner, analytics)
    analytics.assert_called_once_with(owner)


@pytest.mark.parametrize("failed_store", ["bigquery", "firebase_auth"])
def test_v2_retry_orchestration_converges_against_real_firestore(
    client: Client, seeded_connection, failed_store: str
) -> None:
    """Retry from a Firestore receipt after PostgreSQL commits and a store fails."""
    engine, owner, deps = seeded_connection
    other = seed(client, owner.subject, "111")
    receipt = client.collection(PENDING_DEAUTH_COLLECTION).document(owner.uid)
    bq = MagicMock()
    bq.run.side_effect = [2, 0, 0]
    deps.bq_service = bq
    deps.delete_login = MagicMock(side_effect=[True, False, False])
    failed = bq.run if failed_store == "bigquery" else deps.delete_login
    failed.side_effect = [RuntimeError("store unavailable"), *failed.side_effect]

    def attempt() -> DeletionResult | None:
        if not verify_deletion_owner(
            client, owner.uid, owner.subject, generation=owner.generation
        ):
            return None
        result = DeletionResult(owner.uid)
        _delete_all_stores(result, deps, owner, "corr", 1704067200)
        return result

    first = attempt()
    assert first is not None
    assert first.errors == [failed_store]
    assert first.pg_deleted == 1
    assert receipt.get().to_dict() == {
        "subject": owner.subject,
        "generation": owner.generation,
    }
    with engine.connect() as observer:
        assert activity_id_for(observer, 55) is None
        assert activity_id_for(observer, 56) is not None
        bindings = observer.execute(
            text("SELECT count(*) FROM desirelines.activity_connection_generations")
        ).scalar_one()
        assert bindings == 0

    with patch.object(
        SqlAlchemyUnitOfWork, "commit", side_effect=RuntimeError("pg blip")
    ):
        retry = attempt()
    assert retry is not None
    assert retry.errors == ["postgres"]
    assert receipt.get().exists

    completed = attempt()
    assert completed is not None
    assert not completed.has_errors
    assert completed.pg_deleted == 0
    assert not receipt.get().exists
    assert attempt() is None  # Lost-ACK redelivery has no remaining authority.
    assert bq.run.call_count == 3
    assert deps.delete_login.call_args_list == [call(owner.uid)] * 3
    assert client.document("provider_accounts/strava:111").get().to_dict() == other
    assert client.document(f"allowlist/{owner.subject}").get().exists
    assert client.document(f"users/{owner.subject}/private/strava_tokens").get().exists
