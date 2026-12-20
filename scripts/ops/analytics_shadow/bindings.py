"""Read the active Strava bindings from the sealed connection registry."""

from typing import cast

from google.cloud import firestore_v1
from google.protobuf.timestamp_pb2 import Timestamp

from stravapipe.adapters.firestore.activity_connection import (
    LOOKUPS_COLLECTION,
    PENDING_DEAUTH_COLLECTION,
    PROVIDER,
    ConnectionConflictError,
    ConnectionNotFoundError,
    ConnectionResolver,
)
from stravapipe.domain.ownership import ActivityOwner

REGISTRY_DATABASE = "desirelines-user-configs"


def read_registry_bindings(
    client: firestore_v1.Client, sealed_control_update_time: str
) -> frozenset[ActivityOwner]:
    """Read control, active pairs and cleanup markers in one read-only snapshot."""
    expected_seal = Timestamp()
    expected_seal.FromJsonString(sealed_control_update_time)
    resolver = ConnectionResolver(client)

    @firestore_v1.transactional
    def read(transaction: firestore_v1.Transaction) -> frozenset[ActivityOwner]:
        control = client.document("identity_migration/legacy_admissions").get(
            transaction=transaction, timeout=15
        )
        state = control.to_dict() or {}
        if (
            state.get("frozen") is not True
            or state.get("rollback_allowed") is not False
            or control.update_time is None
            or control.update_time.timestamp_pb() != expected_seal
        ):
            raise ValueError("live registry control differs from the reviewed seal")

        pending = client.collection(PENDING_DEAUTH_COLLECTION).limit(1)
        if next(pending.stream(transaction=transaction, timeout=15), None) is not None:
            raise ValueError("a pending connection cleanup needs reconciliation")

        prefix = f"{PROVIDER}:"
        lookups = client.collection(LOOKUPS_COLLECTION).select([])
        try:
            return frozenset(
                resolver.resolve_in_transaction(
                    transaction, lookup.id.removeprefix(prefix)
                )
                for lookup in lookups.stream(transaction=transaction, timeout=15)
                if lookup.id.startswith(prefix)
            )
        except (ConnectionConflictError, ConnectionNotFoundError, ValueError) as exc:
            raise ValueError(
                "the registry contains an unresolved Strava binding"
            ) from exc

    return cast(frozenset[ActivityOwner], read(client.transaction(read_only=True)))
