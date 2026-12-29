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
# Everything the apps store below users/{uid}, apart from provider connections.
USER_COLLECTIONS = ("private", "config")


def _is_deleting(transaction: Transaction, client: Client, uid: str) -> bool:
    """Return False once the account is gone. Refuse any other unsafe state."""
    user = client.collection("users").document(uid)
    account = user.get(transaction=transaction)
    if not account.exists:
        return False
    if (account.to_dict() or {}).get("state") != DELETING:
        raise ConnectionConflictError("account deletion was not requested")
    # A connection has a provider grant to revoke and provider data elsewhere, which
    # this cleanup doesn't cover. Tokens alone can still hold a live grant.
    lookups = client.collection(LOOKUPS_COLLECTION)
    if (
        user.collection(CONNECTIONS_COLLECTION).limit(1).get(transaction=transaction)
        or lookups.where(filter=FieldFilter("uid", "==", uid))
        .limit(1)
        .get(transaction=transaction)
        or client.collection(PENDING_DEAUTH_COLLECTION)
        .document(uid)
        .get(transaction=transaction)
        .exists
        or user.collection("private")
        .document("strava_tokens")
        .get(transaction=transaction)
        .exists
    ):
        raise ConnectionConflictError("account still has a provider connection")
    return True


def verify_account_deletion(client: Client, uid: str) -> bool:
    """Authorize cleanup from stored state. Return False if it already finished."""
    validate_uid(uid)
    check = transactional(_is_deleting)
    return bool(check(client.transaction(read_only=True), client, uid))


def purge_account_documents(client: Client, uid: str) -> int:
    """Delete everything except the ``deleting`` record. Safe to repeat."""
    validate_uid(uid)
    user = client.collection("users").document(uid)

    @transactional
    def purge(transaction: Transaction) -> int:
        if not _is_deleting(transaction, client, uid):
            return 0
        # The rules let the web app write any config version, so list them.
        refs = [
            document.reference
            for name in USER_COLLECTIONS
            for document in user.collection(name).get(transaction=transaction)
        ]
        refs += claimed_invitations(transaction, client, uid)
        refs.append(client.collection("allowlist").document(uid))
        for ref in refs:
            transaction.delete(ref)
        return len(refs)

    return int(purge(client.transaction()))


def finish_account_deletion(client: Client, uid: str) -> None:
    """Delete the ``deleting`` record. Every other store must be finished first."""
    validate_uid(uid)

    @transactional
    def finish(transaction: Transaction) -> None:
        if _is_deleting(transaction, client, uid):
            transaction.delete(client.collection("users").document(uid))

    finish(client.transaction())
