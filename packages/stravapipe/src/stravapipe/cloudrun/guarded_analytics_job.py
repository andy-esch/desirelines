"""Pull and commit one batch from the staged dev analytics subscription."""

from functools import partial
from http import HTTPStatus
from typing import Any

# BigQuery supplies google-auth transitively.
import google.auth  # pants: no-infer-dep
from google.auth.transport.requests import AuthorizedSession  # pants: no-infer-dep
from google.cloud import bigquery

from stravapipe.adapters.gcp.guarded_analytics import (
    ACTIVITY_TABLE,
    PROJECT,
    GuardedWriter,
)
from stravapipe.shared.logging import setup_logging

logger = setup_logging(__name__)
PUBSUB_API = "https://pubsub.googleapis.com/v1"
MAX_MESSAGES = 50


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


def main() -> None:
    credentials, project = google.auth.default(
        scopes=["https://www.googleapis.com/auth/cloud-platform"]
    )
    if project != PROJECT:
        raise ValueError("The guarded analytics job requires dev credentials")
    with (
        AuthorizedSession(credentials) as session,  # type: ignore[no-untyped-call]
        bigquery.Client(project=PROJECT, location="US", credentials=credentials) as db,
    ):
        table = db.get_table(ACTIVITY_TABLE, timeout=15)
        writer = GuardedWriter(db, partial(_acknowledge, session), table.schema)
        messages = _pull(session, writer.subscription)
        job = writer.run_batch(messages)
        if job is None:
            logger.info("No guarded analytics deliveries received")
        else:
            logger.info(
                "Committed and acknowledged %d guarded analytics deliveries in BigQuery job %s",
                len(messages),
                job.job_id,
            )


if __name__ == "__main__":
    main()
