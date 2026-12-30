"""Server-owned registry contract shared with Go's activityconnection package."""

from dataclasses import dataclass, fields
import re
from typing import Any, cast
from unicodedata import category

from google.api_core.datetime_helpers import DatetimeWithNanoseconds
from google.cloud.firestore_v1 import Client, FieldFilter, Transaction, transactional
from google.cloud.firestore_v1.document import DocumentReference

from stravapipe.domain.ownership import ActivityOwner
from stravapipe.exceptions import StravaPipeError

LOOKUPS_COLLECTION = "provider_accounts"
CONNECTIONS_COLLECTION = "connections"
PENDING_DEAUTH_COLLECTION = "deauthorization_cleanup_pending"
INVITATIONS_COLLECTION = "invitations"
PROVIDER = "strava"
DISCONNECTED = "disconnected"
MAX_UID_LENGTH = 128
MAX_STRAVA_SUBJECT_LENGTH = 19
MAX_STRAVA_ID = 2**63 - 1


def validate_uid(uid: str) -> None:
    """Validate an opaque Firebase UID used as a Firestore document key."""
    if (
        not isinstance(uid, str)
        or not 1 <= len(uid) <= MAX_UID_LENGTH
        or uid in {".", ".."}
        or "/" in uid
        or any(category(c) in {"Cc", "Cs"} for c in uid)
    ):
        raise ValueError("invalid Firebase UID document key")


def lookup_key(subject: str) -> str:
    """Reject ambiguous or path-shaped Strava subjects."""
    if (
        not isinstance(subject, str)
        or not subject.isascii()
        or not subject.isdecimal()
        or subject.startswith("0")
        or len(subject) > MAX_STRAVA_SUBJECT_LENGTH
        or int(subject) > MAX_STRAVA_ID
    ):
        raise ValueError("Strava subject must be a canonical positive int64")
    return f"{PROVIDER}:{subject}"


def _format_generation(created_at: DatetimeWithNanoseconds) -> str:
    # The SDK pads whole seconds, while Go's RFC3339Nano omits them.
    stamp = cast(str, created_at.rfc3339())  # type: ignore[no-untyped-call]
    return stamp.replace(".000000Z", "Z")


def validate_generation(generation: str) -> None:
    """Require the canonical timestamp used by the registry and dispatcher."""
    created_at = DatetimeWithNanoseconds.from_rfc3339(generation)  # type: ignore[no-untyped-call]
    if _format_generation(created_at) != generation:
        raise ValueError("invalid activity connection generation")


@dataclass(frozen=True)
class ConnectionRecord:
    schema_version: int
    uid: str
    provider: str
    subject: str
    scopes: list[str]
    status: str
    provenance: str
    bootstrap_id: str

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> "ConnectionRecord":
        """Fail closed on missing, unknown or malformed fields."""
        if set(data) != {field.name for field in fields(cls)}:
            raise ValueError("unexpected connection fields")
        if any(
            not isinstance(data[name], str)
            for name in ("provider", "status", "provenance", "bootstrap_id")
        ):
            raise ValueError("invalid connection string fields")
        record = cls(**data)
        lookup_key(record.subject)
        validate_uid(record.uid)
        if (
            type(record.schema_version) is not int
            or record.schema_version != 1
            or record.provider != PROVIDER
            or record.status not in {"active", DISCONNECTED}
            or record.provenance
            not in {"legacy_uid", "owner_move", "oauth", "dev_fixture"}
            or not isinstance(record.scopes, list)
            or any(
                not isinstance(s, str) or re.fullmatch(r"[a-z0-9_:]+", s) is None
                for s in record.scopes
            )
            or len(record.scopes) != len(set(record.scopes))
            or not isinstance(record.bootstrap_id, str)
            or len(record.bootstrap_id.encode("utf-8")) > MAX_UID_LENGTH
            or any(c in record.bootstrap_id for c in "/\r\n")
        ):
            raise ValueError("invalid connection record")
        if record.provenance == "legacy_uid" and (
            record.uid != record.subject or not record.bootstrap_id
        ):
            raise ValueError("legacy connection requires original UID and bootstrap ID")
        if record.provenance == "owner_move" and (
            record.uid == record.subject or not record.bootstrap_id
        ):
            raise ValueError(
                "invalid moved connection: needs a new UID and migration ID"
            )
        return record


class ConnectionNotFoundError(StravaPipeError):
    """No active lookup exists for this provider subject."""


class ConnectionConflictError(StravaPipeError):
    """The persisted ownership pair is incomplete, malformed or inconsistent."""


def _decode_record(data: dict[str, Any]) -> ConnectionRecord:
    try:
        return ConnectionRecord.from_dict(data)
    except (TypeError, ValueError) as exc:
        raise ConnectionConflictError("malformed activity connection") from exc


class ConnectionResolver:
    """Read server-owned Strava ownership without inferring a UID from a subject."""

    def __init__(self, client: Client):
        self._client = client

    def resolve(self, subject: str) -> ActivityOwner:
        """Read both active records in one transaction; never read credentials."""
        lookup_key(subject)  # Reject invalid subjects before creating a transaction.
        read = transactional(self.resolve_in_transaction)
        return cast(
            ActivityOwner, read(self._client.transaction(read_only=True), subject)
        )

    def resolve_in_transaction(
        self, transaction: Transaction, subject: str
    ) -> ActivityOwner:
        """Use the caller's snapshot, including subsequent credential reads.

        Finish all reads before scheduling writes; OAuth/Auth calls must remain
        outside retryable transaction callbacks.
        """
        lookup = self._client.collection(LOOKUPS_COLLECTION).document(
            lookup_key(subject)
        )
        snapshot = lookup.get(transaction=transaction)
        if not snapshot.exists:
            raise ConnectionNotFoundError("active activity connection not found")
        record = _decode_record(snapshot.to_dict() or {})
        if record.status != "active":
            raise ConnectionNotFoundError("active activity connection not found")
        connection = (
            self._client.collection("users")
            .document(record.uid)
            .collection(CONNECTIONS_COLLECTION)
            .document(PROVIDER)
        ).get(transaction=transaction)
        if (
            not connection.exists
            or _decode_record(connection.to_dict() or {}) != record
            or record.subject != subject
        ):
            raise ConnectionConflictError("activity connection ownership conflict")
        created_at = snapshot.create_time
        if created_at is None:
            raise ConnectionConflictError("activity connection lacks a generation")
        return ActivityOwner(record.uid, record.subject, _format_generation(created_at))


def _owned_registry_pair(
    transaction: Transaction,
    client: Client,
    uid: str,
    subject: str,
    generation: str | None,
) -> tuple[list[DocumentReference], ConnectionRecord | None]:
    lookup = client.collection(LOOKUPS_COLLECTION).document(lookup_key(subject))
    connection = client.document(f"users/{uid}/{CONNECTIONS_COLLECTION}/{PROVIDER}")
    refs = []
    matched: ConnectionRecord | None = None
    for ref in (lookup, connection):
        snapshot = ref.get(transaction=transaction)
        if snapshot.exists:
            record = _decode_record(snapshot.to_dict() or {})
            if (record.uid, record.subject) != (uid, subject) or (
                matched is not None and record != matched
            ):
                raise ConnectionConflictError(
                    "deletion conflicts with registry ownership"
                )
            if ref is lookup and generation is not None:
                created_at = snapshot.create_time
                if created_at is None or _format_generation(created_at) != generation:
                    raise ConnectionConflictError(
                        "deletion conflicts with the connection generation"
                    )
            matched = record
            refs.append(ref)
    if generation is not None and len(refs) == 1:
        raise ConnectionConflictError("incomplete registry pair for deauthorization")
    return refs, matched


def _disconnect_cleanup_targets(
    transaction: Transaction, client: Client, uid: str, subject: str, generation: str
) -> tuple[list[DocumentReference], ConnectionRecord | None]:
    refs, record = _owned_registry_pair(transaction, client, uid, subject, generation)
    pending = client.collection(PENDING_DEAUTH_COLLECTION).document(uid)
    if pending.get(transaction=transaction).exists:
        raise ConnectionConflictError(
            "disconnect cleanup conflicts with a legacy cleanup receipt"
        )
    return refs, record


def hold_connection_for_cleanup(
    client: Client, uid: str, subject: str, *, generation: str
) -> bool:
    """Hold the exact pair after confirmed revocation, including on retry.

    Both claim keys stay reserved and the lookup retains its creation time.
    An absent pair cannot authorize cleanup. Legacy receipts must finish through
    their existing flow before activating hold-based cleanup.
    """
    validate_uid(uid)
    validate_generation(generation)

    @transactional
    def hold(transaction: Transaction) -> bool:
        refs, record = _disconnect_cleanup_targets(
            transaction, client, uid, subject, generation
        )
        if record is None:
            return False
        if record.status != DISCONNECTED:
            for ref in refs:
                transaction.update(ref, {"status": DISCONNECTED})
        return True

    return bool(hold(client.transaction()))


def _strava_private_refs(user: DocumentReference) -> tuple[DocumentReference, ...]:
    private = user.collection("private")
    return private.document("profile"), private.document("strava_tokens")


def _user_config_ref(user: DocumentReference) -> DocumentReference:
    config: DocumentReference = user.collection("config").document("v1")
    return config


def _remove_annotation_links(
    transaction: Transaction, config: DocumentReference
) -> None:
    """Unlink both ID formats while Strava is the only activity source."""
    snapshot = config.get(field_paths=["annotations"], transaction=transaction)
    years = (snapshot.to_dict() or {}).get("annotations")
    if not isinstance(years, dict):
        return

    link_fields = {"stravaActivityId", "activityId"}
    changed = False
    for section in years.values():
        notes = section.get("annotations") if isinstance(section, dict) else None
        if not isinstance(notes, list):
            continue
        for note in notes:
            if not isinstance(note, dict):
                continue
            for field in link_fields.intersection(note):
                del note[field]
                changed = True
    if changed:
        # Firestore can't update individual elements of an array.
        transaction.update(config, {"annotations": years})


def finalize_connection_cleanup(
    client: Client, uid: str, subject: str, *, generation: str
) -> bool:
    """Release the exact hold, remove Strava documents and unlink annotations.

    The caller must complete every downstream cleanup step first. A retry
    after the pair has been removed returns false without deleting anything.
    """
    validate_uid(uid)
    validate_generation(generation)
    user = client.collection("users").document(uid)

    @transactional
    def finalize(transaction: Transaction) -> bool:
        refs, record = _disconnect_cleanup_targets(
            transaction, client, uid, subject, generation
        )
        if record is None:
            return False
        if record.status != DISCONNECTED:
            raise ConnectionConflictError("finalization requires a disconnect hold")
        _remove_annotation_links(transaction, _user_config_ref(user))
        for ref in (*refs, *_strava_private_refs(user)):
            transaction.delete(ref)
        return True

    return bool(finalize(client.transaction()))


def _deletion_targets(
    transaction: Transaction,
    client: Client,
    uid: str,
    subject: str,
    generation: str | None,
) -> tuple[list[DocumentReference], DocumentReference | None] | None:
    refs, record = _owned_registry_pair(transaction, client, uid, subject, generation)
    if record is not None and record.status == DISCONNECTED:
        raise ConnectionConflictError(
            "disconnect hold requires connection-scoped cleanup"
        )
    if generation is None:
        return refs, None

    pending = client.collection(PENDING_DEAUTH_COLLECTION).document(uid)
    receipt = pending.get(transaction=transaction)
    if receipt.exists:
        if refs or receipt.to_dict() != {"subject": subject, "generation": generation}:
            raise ConnectionConflictError("deletion conflicts with a pending cleanup")
    elif not refs:
        return None
    return refs, pending


def verify_deletion_owner(
    client: Client, uid: str, subject: str, *, generation: str | None = None
) -> bool:
    """Authorize cross-store cleanup from the captured binding and live state."""
    validate_uid(uid)
    check = transactional(_deletion_targets)
    return (
        check(client.transaction(read_only=True), client, uid, subject, generation)
        is not None
    )


def claimed_invitations(
    transaction: Transaction, client: Client, uid: str
) -> list[DocumentReference]:
    """Find by UID, because the key is a digest of an address we may not have."""
    invitations = client.collection(INVITATIONS_COLLECTION)
    claimed = invitations.where(filter=FieldFilter("claimed_uid", "==", uid))
    return [
        invitations.document(snapshot.id)
        for snapshot in claimed.get(transaction=transaction)
    ]


def delete_user_documents(
    client: Client,
    uid: str,
    subject: str,
    *,
    generation: str | None = None,
    retry_pending: bool = False,
) -> int:
    """Purge app documents and matching registry records in one transaction.

    A V2 partial purge records its retry authority in the same commit. Once
    Firestore is purged, retries only need to clear that receipt on success.
    """
    validate_uid(uid)
    user = client.collection("users").document(uid)

    @transactional
    def purge(transaction: Transaction) -> int:
        targets = _deletion_targets(transaction, client, uid, subject, generation)
        if targets is None:
            return 0
        registry_refs, pending = targets
        if pending is not None and not registry_refs:
            if not retry_pending:
                transaction.delete(pending)
            return 0

        refs = [
            *_strava_private_refs(user),
            _user_config_ref(user),
            client.collection("allowlist").document(uid),
            user,  # Firestore doesn't delete a parent with its subcollections.
            *claimed_invitations(transaction, client, uid),
            *registry_refs,
        ]
        for ref in refs:
            transaction.delete(ref)
        if pending is not None and retry_pending:
            transaction.set(pending, {"subject": subject, "generation": generation})
        return len(refs)

    return int(purge(client.transaction()))
