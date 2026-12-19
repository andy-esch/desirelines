"""Pull and commit one batch from the staged guarded analytics subscription."""

import argparse
from collections.abc import Sequence
from functools import partial
from http import HTTPStatus
from typing import Any

# BigQuery supplies google-auth transitively.
import google.auth  # pants: no-infer-dep
from google.auth.transport.requests import AuthorizedSession  # pants: no-infer-dep
from google.cloud import bigquery

from stravapipe.adapters.gcp.guarded_analytics import (
    ACTIVITY_TABLE,
    DATASET,
    PROJECTS,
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
