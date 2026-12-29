"""PostgreSQL repository port for activity data.

Defines the contract for PostgreSQL-backed activity repository.
Used by the PostgreSQL writer, backfill job and deletion service.
Activities are named by their Strava ID (``external_id``); implementations
resolve it to the activity through the external-ID mapping.

Error Handling Pattern:
    These methods return bool for "not found" scenarios instead of raising
    exceptions. This is intentional for webhook processing where:
    - Events can be duplicated (CREATE twice for same activity)
    - Events can arrive out of order (DELETE before CREATE)
    - Activities can predate our sync
    - Idempotency is preferred over strict error handling
"""

from abc import ABC, abstractmethod
from enum import StrEnum
from typing import Any

from stravapipe.domain import StandardActivity
from stravapipe.domain.ownership import ActivityOwner


class InsertResult(StrEnum):
    """Outcome of ``ActivityRepository.insert`` (the CREATE path).

    ``RESURRECTION_BLOCKED`` (a tombstone for this id has a
    ``deletion_event_time`` >= the incoming CREATE's event_time) is distinguished
    from ``ALREADY_EXISTS`` so a prevented resurrection is observable. Both are
    classified atomically in one statement.
    """

    INSERTED = "inserted"
    ALREADY_EXISTS = "already_exists"
    RESURRECTION_BLOCKED = "resurrection_blocked"


class BackfillUpsertResult(StrEnum):
    """Outcome of ``ActivityRepository.upsert_backfill`` (the batch path).

    ``SKIPPED`` means a live event newer than the backfill run's start watermark
    already owns the row (a newer live UPDATE via ``last_event_time``, or a newer
    live DELETE via the tombstone) — the backfill write is intentionally not
    applied. This is a normal outcome, not an error.
    """

    APPLIED = "applied"
    SKIPPED = "skipped"


class DeleteResult(StrEnum):
    """Outcome of ``ActivityRepository.delete`` (the DELETE path).

    ``STALE`` means the live row is newer than the delete's event_time (a
    reordered/stale DELETE), so the row is left intact and no tombstone is
    written. ``DELETED`` and ``NOT_FOUND`` both write/refresh the tombstone.
    """

    DELETED = "deleted"
    NOT_FOUND = "not_found"
    STALE = "stale"


class MetadataUpdateResult(StrEnum):
    """Outcome of ``ActivityRepository.update_metadata``.

    Distinguishes the three DB outcomes that a plain bool conflates — in
    particular ``STALE`` (row present, event_time older than the stored fence)
    versus ``NOT_FOUND`` (no such row). These are resolved atomically in one
    statement so a concurrent CREATE can't flip the classification.
    """

    UPDATED = "updated"
    STALE = "stale"
    NOT_FOUND = "not_found"
    NO_VALID_UPDATES = "no_valid_updates"


class ActivityRepository(ABC):
    """Repository for PostgreSQL activity operations.

    This port is used with the Unit of Work pattern - implementations
    receive their database session from the UoW, not from __init__.

    Methods return bool for success/not-found to support idempotent webhook
    processing. Database errors still raise exceptions.
    """

    @abstractmethod
    def insert(
        self, activity: StandardActivity, event_time: int | None
    ) -> InsertResult:
        """Insert activity to PostgreSQL, ignore if already exists.

        Used for CREATE webhooks - writes all activity fields.
        Uses ON CONFLICT DO NOTHING - duplicates are not errors. Also rejects a
        CREATE whose ``event_time`` is not strictly newer than an existing
        deletion tombstone (see ``delete``), so a late/reordered CREATE cannot
        resurrect a deleted activity. Records ``event_time`` as the
        ``last_event_time`` fence token so a later UPDATE can reject events older
        than this CREATE. Existence, the tombstone check, and the write are
        classified in one statement (no race with a concurrent delete).

        Args:
            activity: StandardActivity domain model
            event_time: webhook event_time (unix seconds). ``None`` (backfill)
                stores a NULL token and skips the tombstone guard — the row stays
                unfenced until a live write sets one.

        Returns:
            An :class:`InsertResult` (``INSERTED`` / ``ALREADY_EXISTS`` /
            ``RESURRECTION_BLOCKED``).
        """
        raise NotImplementedError

    @abstractmethod
    def upsert(self, activity: StandardActivity, event_time: int | None) -> bool:
        """Insert activity, or refresh every column if it already exists.

        Used for enriched UPDATE webhooks (a type change), where the dispatcher
        re-fetched the full Strava activity so we can recover the granular
        ``sport_type`` the webhook omits. Unlike ``insert`` (ON CONFLICT DO
        NOTHING), this refreshes all columns from authoritative Strava data,
        preserving the original ``created_at``. (Backfill uses
        ``upsert_backfill``, which fences on the run-start watermark.)

        The conflict branch is fenced on ``last_event_time``: a live event older
        than the stored token is rejected (returns False). ``event_time=None`` is
        an unfenced upsert (applies unconditionally, never advances the token).

        Args:
            activity: StandardActivity domain model (full, freshly fetched)
            event_time: webhook event_time (unix seconds). ``None`` disables
                fencing (the write applies unconditionally) and preserves —
                never advances or wipes — the stored token.

        Returns:
            True if the row was inserted or updated; False if a stale live event
            was rejected by the fence guard.
        """
        raise NotImplementedError

    @abstractmethod
    def upsert_backfill(
        self, activity: StandardActivity, watermark: int
    ) -> BackfillUpsertResult:
        """Upsert an activity from a backfill run, fenced on the run watermark.

        The batch counterpart to ``upsert``. A backfill fetched its activities as
        of the run's start (``watermark``, unix seconds), so it must not overwrite
        state a *newer* live event already wrote. The write is skipped when the
        row's ``last_event_time`` is strictly newer than ``watermark`` (a live
        UPDATE landed after the run started) or a deletion tombstone's
        ``deletion_event_time`` is strictly newer than ``watermark`` (a live
        DELETE landed after the run started — don't resurrect it). Otherwise it
        refreshes all activity columns from the fetched data.

        Unlike ``upsert``, this never fabricates or advances ``last_event_time``
        — that column stays the live path's authority (a backfilled row keeps its
        existing token, and a newly-inserted backfill row gets NULL).

        Args:
            activity: StandardActivity domain model (from the backfill fetch)
            watermark: the backfill run's start time (unix seconds)

        Returns:
            A :class:`BackfillUpsertResult` (``APPLIED`` / ``SKIPPED``).
        """
        raise NotImplementedError

    @abstractmethod
    def exists(self, external_id: int) -> bool:
        """Check if activity exists in database.

        Used by UPDATE handler to determine if activity needs to be
        fetched from Strava (for activities predating our PostgreSQL setup).

        Args:
            external_id: the activity's Strava ID

        Returns:
            True if exists, False otherwise
        """
        raise NotImplementedError

    @abstractmethod
    def get_existing_ids(self, external_ids: list[int]) -> set[int]:
        """Filter Strava IDs down to those of activities that already exist.

        Used in batch processing to separate inserts and updates. One query
        returns the existing IDs, but the PostgreSQL adapter first takes an
        advisory lock and runs an ownership check for each ID, so the cost
        grows with the batch size.

        Args:
            external_ids: Strava IDs of the activities to check

        Returns:
            The Strava IDs of the activities already present in the database
        """
        raise NotImplementedError

    @abstractmethod
    def update_metadata(
        self, external_id: int, updates: dict[str, Any], event_time: int | None
    ) -> MetadataUpdateResult:
        """Update only metadata fields (name, type).

        Used for UPDATE webhooks - only updates changed fields.
        Does NOT require fetching from Strava API. Fenced on ``last_event_time``
        and classified atomically in one statement, so ``STALE`` (row present,
        event older than the stored token) is never confused with ``NOT_FOUND``
        even if a CREATE commits concurrently. ``event_time=None`` disables
        fencing (applies unconditionally) and preserves the stored token.

        Args:
            external_id: the activity's Strava ID
            updates: Dict with optional keys: 'title', 'type'
            event_time: webhook event_time (unix seconds); ``None`` skips fencing

        Returns:
            A :class:`MetadataUpdateResult`: ``UPDATED``, ``STALE`` (fence
            rejected), ``NOT_FOUND``, or ``NO_VALID_UPDATES`` (empty/unrecognized
            updates).

        Raises:
            ValueError: If updates contains unrecognized keys
        """
        raise NotImplementedError

    @abstractmethod
    def insert_route(self, external_id: int, geojson: str) -> bool:
        """Insert activity route geometry, ignore if already exists.

        Uses ON CONFLICT DO NOTHING to match activity insert behavior.

        Args:
            external_id: the activity's Strava ID (the activity must exist)
            geojson: GeoJSON LineString or MultiLineString string for
                ST_GeomFromGeoJSON(). The column is MultiLineString, so a
                LineString is stored as a 1-part MultiLineString.

        Returns:
            True if inserted, False if already existed (conflict)
        """
        raise NotImplementedError

    @abstractmethod
    def tag_activity_regions(self, external_id: int) -> int:
        """Tag an activity with every region its route intersects (many-to-many).

        Writes ``activity_regions`` rows for each region any part of the route
        intersects, falling back to the builtin ``earth`` region when the route
        matches no specific boundary. Idempotent and atomic (clears and rewrites
        inside a savepoint, preserving existing tags on a transient failure).
        Must only be called for geo-bearing (non-virtual/indoor) activities. A
        route may already exist, may have been written in the current transaction,
        or may be absent (in which case the method clears stale tags and returns 0).
        If spatial matching fails for a newly inserted routed activity, the
        implementation may recover it to the global fallback without replacing
        any tags restored by the savepoint rollback.

        Args:
            external_id: the activity's Strava ID

        Returns:
            Number of region rows written (0 if the activity has no route)
        """
        raise NotImplementedError

    @abstractmethod
    def clear_activity_regions(self, external_id: int) -> int:
        """Remove all region tags for an activity.

        Used on the enriched UPDATE path when an activity becomes virtual/indoor
        (a Strava type change), so a now-non-geographic activity stops appearing
        on the map.

        Args:
            external_id: the activity's Strava ID

        Returns:
            Number of region rows deleted
        """
        raise NotImplementedError

    @abstractmethod
    def delete(
        self, external_id: int, event_time: int, correlation_id: str | None = None
    ) -> DeleteResult:
        """Delete activity by ID and record a deletion tombstone.

        Used for DELETE webhooks - hard delete of the activity row plus an
        upsert into ``activity_deletion_fences`` carrying its ``event_time``.
        The tombstone is written even when no live row exists (a DELETE that
        arrives before its CREATE), so a later CREATE not strictly newer than
        ``event_time`` is rejected by ``insert`` and cannot resurrect the
        activity. On a repeated/reordered delete the tombstone keeps the newest
        ``event_time``.

        Fenced on ``last_event_time``: if the live row is newer than
        ``event_time`` (a reordered/stale DELETE, e.g. arriving after a genuine
        re-creation), the row is left intact and no tombstone is written
        (``STALE``). The row read is locked ``FOR UPDATE`` to serialize
        concurrent writers.

        Args:
            external_id: the activity's Strava ID
            event_time: webhook event_time (unix seconds) of the delete; stored
                as the tombstone's ``deletion_event_time``
            correlation_id: trace id for the delete, stored for diagnostics

        Returns:
            A :class:`DeleteResult` (``DELETED`` / ``NOT_FOUND`` / ``STALE``).
        """
        raise NotImplementedError

    @abstractmethod
    def delete_by_user(
        self, user_id: str, *, connection: ActivityOwner | None = None
    ) -> int:
        """Delete all PostgreSQL activity data owned by ``user_id``.

        Hard-deletes rows from ``desirelines.activities`` (cascading
        ``activity_routes``, ``activity_regions``, and ``activity_external_ids``
        via ``ON DELETE CASCADE`` after locking mappings ``FOR UPDATE``) and
        clears ``desirelines.activity_deletion_fences`` by ``user_id``.

        Legacy ``desirelines.deleted_activities`` tombstones (keyed only by
        ``(source, external_id)``, no ``user_id`` or PII) are not purged here.
        See ``schemas/activities/deauthorization_store_inventory.json``.

        Args:
            user_id: trusted app UID (string)
            connection: Captured legacy deauthorization. Close its exact SQL
                binding before the UID purge and reject conflicting ownership.

        Returns:
            Count of deleted activity rows
        """
        raise NotImplementedError

    @abstractmethod
    def require_connection_write_enforcement(self) -> None:
        """Refuse connection cleanup until generation checks are enabled."""
        raise NotImplementedError

    @abstractmethod
    def require_no_connection(self, user_id: str) -> None:
        """Raise ActivityOwnershipError if a provider connection is still bound."""
        raise NotImplementedError

    @abstractmethod
    def purge_connection(self, owner: ActivityOwner) -> int:
        """Close the captured connection and purge its owned activity rows."""
        raise NotImplementedError
