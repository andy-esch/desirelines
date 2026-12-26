"""Drain the guarded analytics subscription and delete expired connections."""

import argparse
from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from functools import partial
from http import HTTPStatus
import time
from typing import Any

# BigQuery supplies google-api-core and google-auth transitively.
from google.api_core.exceptions import BadRequest  # pants: no-infer-dep
import google.auth  # pants: no-infer-dep
from google.auth.transport.requests import AuthorizedSession  # pants: no-infer-dep
from google.cloud import bigquery
from google.protobuf.message import DecodeError

from stravapipe.adapters.gcp.guarded_analytics import (
    ACTIVITY_TABLE,
    DATASET,
    PROJECTS,
    GuardedWriter,
    decode,
)
from stravapipe.domain.ownership import ActivityOwnershipError
from stravapipe.shared.logging import setup_logging

logger = setup_logging(__name__)
PUBSUB_API = "https://pubsub.googleapis.com/v1"
MAX_MESSAGES = 50
# Stop starting work here. The last pull, write and dead-lettering can need about
# 160 seconds more, and the Cloud Run job times out at 600.
WORK_SECONDS = 400
# How long a rejected row waits for a repair before the job dead-letters it.
# Pub/Sub can't do this: it resets a row's delivery count while no subscriber is
# pulling, so between hourly runs the count never reaches a limit.
DEAD_LETTER_AFTER = timedelta(hours=10)
# A delivery that can't be decoded, doesn't match its owner, or is refused by
# BigQuery. Anything else, such as an outage or a missing grant, stops the run.
REJECTED = (ValueError, KeyError, DecodeError, ActivityOwnershipError, BadRequest)


def _pull(session: AuthorizedSession, subscription: str) -> list[dict[str, Any]]:
    response = session.post(
        f"{PUBSUB_API}/{subscription}:pull",
        json={"maxMessages": MAX_MESSAGES},
        allow_redirects=False,
        timeout=45,
    )
    if response.status_code != HTTPStatus.OK:
        raise RuntimeError(f"Pub/Sub pull returned HTTP {response.status_code}")
    if not response.content:
        return []
    result = response.json()
    messages = result.get("receivedMessages", []) if isinstance(result, dict) else None
    if not isinstance(messages, list) or any(not isinstance(m, dict) for m in messages):
        raise ValueError("Invalid guarded Pub/Sub pull response")
    return messages


def _acknowledge(
    session: AuthorizedSession, subscription: str, ack_ids: list[str]
) -> None:
    response = session.post(
        f"{PUBSUB_API}/{subscription}:acknowledge",
        json={"ackIds": ack_ids},
        allow_redirects=False,
        timeout=15,
    )
    if response.status_code != HTTPStatus.OK:
        raise RuntimeError(f"Pub/Sub acknowledge returned HTTP {response.status_code}")


def _dead_letter(
    session: AuthorizedSession,
    writer: GuardedWriter,
    topic: str,
    held: list[dict[str, Any]],
) -> None:
    """Move held deliveries older than ``DEAD_LETTER_AFTER`` to ``topic``.

    Younger ones stay unacknowledged, so Pub/Sub redelivers them to later runs.
    """
    cutoff = datetime.now(UTC) - DEAD_LETTER_AFTER
    expired = [
        item
        for item in held
        if datetime.fromisoformat(item["message"]["publishTime"]) <= cutoff
    ]
    for start in range(0, len(expired), MAX_MESSAGES):
        batch = expired[start : start + MAX_MESSAGES]
        response = session.post(
            f"{PUBSUB_API}/{topic}:publish",
            json={
                "messages": [
                    {
                        key: item["message"][key]
                        for key in ("data", "attributes")
                        if key in item["message"]
                    }
                    for item in batch
                ]
            },
            allow_redirects=False,
            timeout=15,
        )
        if response.status_code != HTTPStatus.OK:
            raise RuntimeError(
                f"Pub/Sub dead-letter publish returned HTTP {response.status_code}"
            )
        # Acknowledge only after the copy is stored. Stopping in between leaves a
        # duplicate, which the writer's sequence check makes safe to replay.
        writer.acknowledge(writer.subscription, [item["ackId"] for item in batch])
        logger.error(
            "Dead-lettered guarded analytics deliveries %s", _message_ids(batch)
        )


def _write_separately(
    writer: GuardedWriter, messages: list[dict[str, Any]], stop_at: float
) -> list[dict[str, Any]]:
    """Commit each activity on its own and return the held deliveries."""
    held: list[dict[str, Any]] = []
    activities: dict[str, list[dict[str, Any]]] = {}
    for item in messages:
        try:
            activity_id = decode(item["message"])["id"]
        except REJECTED as error:
            held.append(item)
            _log_held([item], error)
        else:
            # Keep one activity's deliveries together so that rows claiming it for
            # different owners are held, instead of the first one winning.
            activities.setdefault(activity_id, []).append(item)
    for items in activities.values():
        if time.monotonic() >= stop_at:
            logger.warning("Out of time; the remaining deliveries will be redelivered")
            break
        try:
            writer.run_batch(items)
        except REJECTED as error:
            held += items
            _log_held(items, error)
    return held


def _log_held(items: list[dict[str, Any]], error: Exception) -> None:
    logger.error(
        "Holding guarded analytics deliveries %s: %s", _message_ids(items), error
    )


def _message_ids(items: list[dict[str, Any]]) -> list[str | None]:
    return [item.get("message", {}).get("messageId") for item in items]


def _drain(
    session: AuthorizedSession, writer: GuardedWriter, dead_letter_topic: str
) -> None:
    stop_at = time.monotonic() + WORK_SECONDS
    held: list[dict[str, Any]] = []
    while time.monotonic() < stop_at:
        messages = _pull(session, writer.subscription)
        if not messages:
            logger.info("No more guarded analytics deliveries")
            break
        try:
            job = writer.run_batch(messages)
        except REJECTED as error:
            logger.warning(
                "Batch rejected; writing each activity separately: %s", error
            )
            held += _write_separately(writer, messages, stop_at)
        else:
            logger.info(
                "Committed and acknowledged %d guarded analytics deliveries in BigQuery job %s",
                len(messages),
                job.job_id if job else None,
            )
    if held:
        # Last, so that a failure here can't keep other rows from being written.
        _dead_letter(session, writer, dead_letter_topic, held)
        raise RuntimeError(f"Held {len(held)} guarded analytics deliveries")


def main(argv: Sequence[str] | None = None) -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--environment", choices=PROJECTS, default="dev")
    environment = parser.parse_args(argv).environment
    expected_project = PROJECTS[environment]

    credentials, adc_project = google.auth.default(
        scopes=["https://www.googleapis.com/auth/cloud-platform"]
    )
    if adc_project != expected_project:
        raise ValueError(
            f"Expected ADC project {expected_project}, got {adc_project!r}"
        )
    with (
        AuthorizedSession(credentials) as session,  # type: ignore[no-untyped-call]
        bigquery.Client(
            project=expected_project, location="US", credentials=credentials
        ) as db,
    ):
        table = db.get_table(
            f"{expected_project}.{DATASET}.{ACTIVITY_TABLE}", timeout=15
        )
        writer = GuardedWriter(
            db, partial(_acknowledge, session), table.schema, environment=environment
        )
        try:
            _drain(
                session,
                writer,
                f"projects/{expected_project}/topics/"
                f"desirelines-activity-rows-guarded-dlq-{environment}",
            )
        finally:
            # Held rows fail the run, but must not stop expired bindings going.
            deleted = writer.delete_expired_connections()
            logger.info("Deleted %d expired guarded connections", deleted)


if __name__ == "__main__":
    main()
