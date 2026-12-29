"""Firestore side of deleting an account that has no connected provider.

The gateway sets ``users/{uid}.state`` to ``deleting`` and removes admission before
it asks for cleanup. That record authorizes the cleanup and every retry, so it is
deleted last.
"""

from google.cloud.firestore_v1 import Client, FieldFilter, Transaction, transactional

from stravapipe.adapters.firestore.activity_connection import (
    CONNECTIONS_COLLECTION,
    LOOKUPS_COLLECTION,
    PENDING_DEAUTH_COLLECTION,
    ConnectionConflictError,
    claimed_invitations,
    validate_uid,
)

DELETING = "deleting"
# What an account without a provider can store below users/{uid}.
USER_COLLECTIONS = ("config",)
# Only provider sign-in writes "private", so anything there means provider data may
# exist elsewhere too.
PROVIDER_COLLECTIONS = (CONNECTIONS_COLLECTION, "private")
# The rules don't limit how many config documents a person can create.
PURGE_BATCH = 100


def _is_deleting(transaction: Transaction, client: Client, uid: str) -> bool:
    """Return False once the account is gone. Refuse any other unsafe state."""
    user = client.collection("users").document(uid)
    account = user.get(transaction=transaction)
    if not account.exists:
        return False
    if (account.to_dict() or {}).get("state") != DELETING:
        raise ConnectionConflictError("account deletion was not requested")
    # Provider data needs the disconnect cleanup, which also covers BigQuery.
    # Keep this in step with AccountDeletionStore.connected in the gateway.
    lookups = client.collection(LOOKUPS_COLLECTION)
    receipt = client.collection(PENDING_DEAUTH_COLLECTION).document(uid)
    if (
        any(
            user.collection(name).limit(1).get(transaction=transaction)
            for name in PROVIDER_COLLECTIONS
        )
        or lookups.where(filter=FieldFilter("uid", "==", uid))
        .limit(1)
        .get(transaction=transaction)
        or receipt.get(transaction=transaction).exists
    ):
        raise ConnectionConflictError("account still has provider data")
    return True


def verify_account_deletion(client: Client, uid: str) -> bool:
    """Authorize cleanup from stored state. Return False if it already finished."""
    validate_uid(uid)
    check = transactional(_is_deleting)
    return bool(check(client.transaction(read_only=True), client, uid))


def purge_account_documents(client: Client, uid: str) -> int:
    """Delete everything except the ``deleting`` record. Safe to repeat.

    Work in batches, without reading contents, so that no number or size of
    documents can exceed Firestore's transaction limits.
    """
    validate_uid(uid)
    user = client.collection("users").document(uid)

    @transactional
    def purge_batch(transaction: Transaction, name: str) -> int:
        if not _is_deleting(transaction, client, uid):
            return 0
        documents = (
            user.collection(name)
            .select(["__name__"])
            .limit(PURGE_BATCH)
            .get(transaction=transaction)
        )
        for document in documents:
            transaction.delete(document.reference)
        return len(documents)

    @transactional
    def purge_admission(transaction: Transaction) -> int:
        if not _is_deleting(transaction, client, uid):
            return 0
        refs = claimed_invitations(transaction, client, uid)
        refs.append(client.collection("allowlist").document(uid))
        for ref in refs:
            transaction.delete(ref)
        return len(refs)

    total = 0
    for name in USER_COLLECTIONS:
        while deleted := purge_batch(client.transaction(), name):
            total += deleted
    return total + int(purge_admission(client.transaction()))


def finish_account_deletion(client: Client, uid: str) -> None:
    """Delete the ``deleting`` record. Every other store must be finished first."""
    validate_uid(uid)

    @transactional
    def finish(transaction: Transaction) -> None:
        if _is_deleting(transaction, client, uid):
            transaction.delete(client.collection("users").document(uid))

    finish(client.transaction())
