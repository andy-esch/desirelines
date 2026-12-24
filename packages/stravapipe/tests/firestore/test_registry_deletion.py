"""Firestore deletion tests against the emulator, including bootstrap races."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import os
from unittest.mock import MagicMock, patch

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
from stravapipe.application.deletion.bq_user_deletion_service import BQDeletionResult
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
    assert delete_user_documents(client, "app-user", "111") == 6
    verify_deletion_owner(client, "app-user", "111")  # Reply lost after commit.
    assert delete_user_documents(client, "app-user", "111") == 4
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
        == 6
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
    assert delete_user_documents(client, "app-user", "111") == 6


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
    with pytest.raises(ConnectionConflictError, match="connection generation"):
        finalize_connection_cleanup(client, "app-user", "111", generation=generation)

    assert (
        client.document("provider_accounts/strava:111").get().to_dict() == replacement
    )
    assert client.document("users/app-user/private/strava_tokens").get().exists
    assert client.document("users/app-user/private/profile").get().exists


@pytest.fixture
def scoped_connection(client: Client):
    db_url = os.environ.get("POSTGRES_TEST_CONNECTION_STRING")
    if not db_url:
        if os.environ.get("CI") == "true":
            pytest.fail("POSTGRES_TEST_CONNECTION_STRING required in CI")
        pytest.skip("disposable PostgreSQL required for cross-store recovery")
    assert make_url(db_url).host in {"localhost", "127.0.0.1"}

    uid = subject = "999"  # The historical SQL activity fixture uses this owner.
    seed(client, uid, subject)
    generation = _generation(client, subject)
    with migrated_database(db_url, 22) as engine:
        with sessionmaker(engine).begin() as operator:
            operator.execute(
                text("""
                    INSERT INTO desirelines.activity_connection_generations
                        (source, external_owner_id, user_id, generation)
                    VALUES ('strava', :subject, :uid, :generation)
                """),
                {"uid": uid, "subject": subject, "generation": generation},
            )
            insert_mapped_activity(operator, 55, 100)
            operator.execute(
                text("""
                UPDATE desirelines.activity_connection_write_policy SET enforce_generation = TRUE
            """)
            )
        yield engine, ActivityOwner(uid, subject, generation)


@pytest.mark.parametrize(
    "failure_at",
    ["before-sql-commit", "after-sql-commit", "bigquery", "firestore_docs"],
)
def test_scoped_cleanup_holds_claims_through_partial_failure(
    client: Client, scoped_connection, failure_at: str
) -> None:
    engine, owner = scoped_connection
    uid, subject = owner.uid, owner.subject
    other = seed(client, "other-owner", "111")
    lookup = client.document(f"provider_accounts/strava:{subject}")
    connection = client.document(f"users/{uid}/connections/strava")
    deps = _DeletionDeps(sessionmaker(engine), MagicMock(), client, None, None)

    def purge_while_held(captured: ActivityOwner):
        assert captured == owner
        assert lookup.get().get("status") == "disconnected"
        assert connection.get().get("status") == "disconnected"
        return MagicMock(job_id="guarded-purge-fixture")

    analytics = MagicMock(side_effect=purge_while_held)
    commit = SqlAlchemyUnitOfWork.commit

    def interrupt_sql(uow: SqlAlchemyUnitOfWork) -> None:
        if failure_at == "after-sql-commit":
            commit(uow)
        raise RuntimeError("interrupted SQL purge")

    result = DeletionResult(uid)
    with ExitStack() as attempt:
        if failure_at == "bigquery":
            analytics.side_effect = TimeoutError("guarded purge result unavailable")
        elif failure_at == "firestore_docs":
            attempt.enter_context(
                patch(
                    "stravapipe.cloudrun.deletion_service_app.finalize_connection_cleanup",
                    side_effect=RuntimeError(
                        "finalization interrupted after the analytics commit"
                    ),
                )
            )
        else:
            attempt.enter_context(
                patch.object(SqlAlchemyUnitOfWork, "commit", interrupt_sql)
            )
        assert _delete_connection(result, deps, owner, analytics)

    expected_store = "postgres" if failure_at.endswith("sql-commit") else failure_at
    assert result.errors == [expected_store]
    assert analytics.call_count == int(expected_store != "postgres")
    assert lookup.get().get("status") == "disconnected"
    assert connection.get().get("status") == "disconnected"
    assert _generation(client, subject) == owner.generation
    with engine.connect() as observer:
        assert (activity_id_for(observer, 55) is not None) == (
            failure_at == "before-sql-commit"
        )

    analytics.side_effect = purge_while_held
    retry = DeletionResult(uid)
    assert _delete_connection(retry, deps, owner, analytics)
    assert not retry.has_errors
    for doc in (
        lookup,
        connection,
        client.document(f"users/{uid}/private/strava_tokens"),
        client.document(f"users/{uid}/private/profile"),
    ):
        assert not doc.get().exists
    assert client.document(f"users/{uid}/config/v1").get().exists
    assert client.document(f"allowlist/{uid}").get().exists
    assert client.document("provider_accounts/strava:111").get().to_dict() == other

    analytics.reset_mock()
    assert not _delete_connection(DeletionResult(uid), deps, owner, analytics)
    replacement = seed(client, uid, subject)
    with pytest.raises(ConnectionConflictError, match="connection generation"):
        _delete_connection(DeletionResult(uid), deps, owner, analytics)
    analytics.assert_not_called()
    assert lookup.get().to_dict() == replacement
    assert client.document(f"users/{uid}/private/strava_tokens").get().exists


def test_v2_retry_orchestration_converges_against_real_firestore(
    client: Client,
) -> None:
    """Exercise real _delete_all_stores + verify_deletion_owner + delete_user_documents
    against the Firestore emulator across multi-attempt partial failures with two
    synthetic owners, proving receipt retention, final convergence, post-completion
    no-op, and zero impact on the unrelated owner.
    """
    seed(client, "synth-owner-a", "990001")
    other = seed(client, "synth-owner-b", "990002")
    gen_a = _generation(client, "990001")
    receipt = client.collection(PENDING_DEAUTH_COLLECTION).document("synth-owner-a")

    uow = MagicMock()
    uow.__enter__.return_value = uow
    uow.__exit__.return_value = False
    uow.activities.delete_by_user.side_effect = [2, RuntimeError("pg blip"), 0]

    bq = MagicMock()
    bq.run.side_effect = [
        RuntimeError("bq cdc conflict"),
        BQDeletionResult(activities_deleted=2, staging_deleted=0, live_deleted=2),
        BQDeletionResult(activities_deleted=0, staging_deleted=0, live_deleted=0),
    ]
    deps = _DeletionDeps(MagicMock(), bq, client, tracer=None, deletion_hist=None)

    def attempt() -> DeletionResult | None:
        if not verify_deletion_owner(
            client, "synth-owner-a", "990001", generation=gen_a
        ):
            return None
        res = DeletionResult(user_id="synth-owner-a")
        _delete_all_stores(res, deps, "990001", "corr", 1704067200, gen_a)
        return res

    with patch(
        "stravapipe.cloudrun.deletion_service_app.SqlAlchemyUnitOfWork",
        return_value=uow,
    ):
        # Attempt 1: BQ fails -> Firestore docs purged and V2 receipt saved.
        r1 = attempt()
        assert r1 is not None
        assert r1.has_errors
        assert receipt.get().to_dict() == {"subject": "990001", "generation": gen_a}

        # Attempt 2: PG fails -> BQ completes, receipt stays until all stores pass.
        r2 = attempt()
        assert r2 is not None
        assert r2.has_errors
        assert receipt.get().exists

        # Attempt 3: All stores pass -> receipt cleared.
        r3 = attempt()
        assert r3 is not None
        assert not r3.has_errors
        assert not receipt.get().exists

        # Attempt 4: Lost-ACK redelivery has no remaining authority.
        assert attempt() is None

    # Synthetic owner B is untouched across every Firestore document.
    assert client.document("provider_accounts/strava:990002").get().to_dict() == other
    assert client.document("allowlist/synth-owner-b").get().exists
    assert client.document("users/synth-owner-b/private/strava_tokens").get().exists
