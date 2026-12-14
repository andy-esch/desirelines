"""Parse Strava webhook JSON into the protobuf webhook types."""

from typing import Any, Final

from stravapipe.types.generated import webhook_pb2 as pb


def dict_to_webhook_event(data: dict[str, Any]) -> pb.WebhookEvent:
    """Convert a dict (from JSON) to a protobuf WebhookEvent.

    Args:
        data: Dictionary with Strava webhook fields (string enums).

    Returns:
        WebhookEvent protobuf message.

    Raises:
        ValueError: If aspect_type or object_type is invalid.
    """
    aspect_type = _parse_aspect_type(data.get("aspect_type", ""))
    object_type = _parse_object_type(data.get("object_type", ""))

    event = pb.WebhookEvent(
        aspect_type=aspect_type,
        object_type=object_type,
        object_id=data.get("object_id", 0),
        owner_id=data.get("owner_id", 0),
        event_time=data.get("event_time", 0),
        subscription_id=data.get("subscription_id", 0),
    )

    # Convert updates dict to typed ActivityUpdates for activity update events
    raw_updates = data.get("updates", {})
    if (
        object_type == pb.OBJECT_TYPE_ACTIVITY
        and aspect_type == pb.ASPECT_TYPE_UPDATE
        and raw_updates
    ):
        event.updates.CopyFrom(_parse_updates(raw_updates))

    return event


def _parse_updates(raw_updates: dict[str, Any]) -> pb.ActivityUpdates:
    """Convert Strava updates dict to typed ActivityUpdates message."""
    updates = pb.ActivityUpdates()

    if "title" in raw_updates:
        updates.title = str(raw_updates["title"])

    if "type" in raw_updates:
        updates.type = str(raw_updates["type"])

    if "private" in raw_updates:
        updates.private = str(raw_updates["private"]).lower() == "true"

    return updates


_ASPECT_TYPE_BY_STRING: Final[dict[str, "pb.AspectType"]] = {
    "create": pb.ASPECT_TYPE_CREATE,
    "update": pb.ASPECT_TYPE_UPDATE,
    "delete": pb.ASPECT_TYPE_DELETE,
}
_OBJECT_TYPE_BY_STRING: Final[dict[str, "pb.ObjectType"]] = {
    "activity": pb.OBJECT_TYPE_ACTIVITY,
    "athlete": pb.OBJECT_TYPE_ATHLETE,
}


def _parse_aspect_type(s: str) -> "pb.AspectType":
    """Convert Strava string aspect_type to proto enum."""
    result = _ASPECT_TYPE_BY_STRING.get(s)
    if result is None:
        raise ValueError(f"Invalid aspect_type: {s}")
    return result


def _parse_object_type(s: str) -> "pb.ObjectType":
    """Convert Strava string object_type to proto enum."""
    result = _OBJECT_TYPE_BY_STRING.get(s)
    if result is None:
        raise ValueError(f"Invalid object_type: {s}")
    return result
