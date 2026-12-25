"""Drain the guarded analytics subscription and delete expired connections."""

import argparse
from collections.abc import Sequence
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
# Stop starting work here. The last write can need about 150 seconds more,
# and the Cloud Run job times out at 600.
WORK_SECONDS = 400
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


def _write_separately(
    writer: GuardedWriter, messages: list[dict[str, Any]], stop_at: float
) -> int:
    """Commit each activity on its own and return how many deliveries are held.

    Held deliveries stay unacknowledged. Pub/Sub redelivers them to later runs,
    then dead-letters them.
    """
    held = 0
    activities: dict[str, list[dict[str, Any]]] = {}
    for item in messages:
        try:
            activity_id = decode(item["message"])["id"]
        except REJECTED as error:
            held += 1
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
            held += len(items)
            _log_held(items, error)
    return held


def _log_held(items: list[dict[str, Any]], error: Exception) -> None:
    logger.error(
        "Holding guarded analytics deliveries %s: %s",
        [item.get("message", {}).get("messageId") for item in items],
        error,
    )


def _drain(session: AuthorizedSession, writer: GuardedWriter) -> None:
    stop_at = time.monotonic() + WORK_SECONDS
    held = 0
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
        raise RuntimeError(f"Held {held} guarded analytics deliveries")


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
            _drain(session, writer)
        finally:
            # Held rows fail the run, but must not stop expired bindings going.
            deleted = writer.delete_expired_connections()
            logger.info("Deleted %d expired guarded connections", deleted)


if __name__ == "__main__":
    main()
