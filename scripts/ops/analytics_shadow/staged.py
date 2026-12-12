"""Run a synthetic checkpoint against the staged dev writer."""

from pathlib import Path
from secrets import randbits
import sys

# The BigQuery client supplies google-auth transitively.
import google.auth  # pants: no-infer-dep
from google.auth import impersonated_credentials  # pants: no-infer-dep
from google.auth.transport.requests import Request  # pants: no-infer-dep
from google.cloud import bigquery
from ops.analytics_shadow.rehearse import (
    OLD,
    Fixture,
    activity_schema,
    check,
    verify_redelivery,
)
from ops.analytics_shadow.worker import (
    GUARDED_TARGET,
    GUARDED_TOPIC,
    PROJECT,
    ShadowWriter,
    row_message,
)
from ops.dlq_replay import PubSub

from stravapipe.domain.ownership import ActivityOwner


def exercise(
    worker: ShadowWriter,
    publisher: Path,
    topic: str,
    schema: list[bigquery.SchemaField],
) -> None:
    # Keep all values distinct and above the exact range of JSON doubles.
    start = (1 << 59) + (randbits(56) << 3)
    a, b, first, keep = range(start, start + 4)
    print(f"Synthetic subjects {a}, {b}; activity IDs {first}, {keep}", flush=True)
    fixture = Fixture(worker, publisher, topic, schema, {first: a, keep: b})
    params = (
        bigquery.ArrayQueryParameter("subjects", "INT64", [a, b]),
        bigquery.ArrayQueryParameter("ids", "INT64", [first, keep]),
        bigquery.ScalarQueryParameter("generation", "STRING", OLD),
    )
    seed = worker.query(
        f"""
BEGIN TRANSACTION;
ASSERT NOT EXISTS (SELECT 1 FROM {worker.connections} WHERE subject IN UNNEST(@subjects))
AND NOT EXISTS (SELECT 1 FROM {worker.activity} WHERE id IN UNNEST(@ids) OR athlete.id IN UNNEST(@subjects))
AND NOT EXISTS (SELECT 1 FROM {worker.order} WHERE id IN UNNEST(@ids) OR subject IN UNNEST(@subjects))
AS 'synthetic IDs must be unused';
INSERT INTO {worker.connections} (provider, subject, uid, generation, active, revision)
SELECT 'strava', subject, CONCAT('fixture-', CAST(subject AS STRING)), @generation, TRUE, 0
FROM UNNEST(@subjects) AS subject;
COMMIT TRANSACTION;
""",  # noqa: S608 -- fixed dev tables, bound fixtures
        params,
    )
    print(f"Fixture bindings: {seed.job_id}", flush=True)

    try:
        initial = fixture.send(a, first, 100, rich=True)
        other = fixture.send(b, keep, 100)
        verify_redelivery(fixture, {first: initial, keep: other})

        purge = worker.purge(ActivityOwner(f"fixture-{a}", str(a), OLD))
        print(f"Fixture purge: {purge.job_id}", flush=True)
        check(
            fixture.read() == {keep: other}, "purge preserves the other fixture owner"
        )
        fixture.send(a, first, 110)
        fixture.apply("post-purge delivery", fixture.pull(1))
        check(
            fixture.read() == {keep: other},
            "late delivery cannot recreate the purged row",
        )
    finally:
        cleanup = worker.query(
            f"""
BEGIN TRANSACTION;
DELETE FROM {worker.activity} WHERE id IN UNNEST(@ids) AND athlete.id IN UNNEST(@subjects);
DELETE FROM {worker.order} WHERE id IN UNNEST(@ids) AND subject IN UNNEST(@subjects);
DELETE FROM {worker.connections}
WHERE provider = 'strava' AND subject IN UNNEST(@subjects) AND generation = @generation
AND uid = CONCAT('fixture-', CAST(subject AS STRING));
COMMIT TRANSACTION;
""",  # noqa: S608 -- fixed dev tables, bound fixtures
            params,
        )
        print(f"Fixture cleanup: {cleanup.job_id}", flush=True)


def rehearse_staged(scratch: Path) -> None:
    scopes = ["https://www.googleapis.com/auth/cloud-platform"]
    source, _ = google.auth.default(scopes=scopes)
    credentials = impersonated_credentials.Credentials(  # type: ignore[no-untyped-call]
        source_credentials=source,
        target_principal=f"guarded-analytics-writer@{PROJECT}.iam.gserviceaccount.com",
        target_scopes=scopes,
        lifetime=900,
    )
    credentials.refresh(Request())  # type: ignore[no-untyped-call]
    pubsub = PubSub()
    pubsub.token = credentials.token
    check(
        bool(pubsub.token), "writer impersonation must provide a Pub/Sub access token"
    )
    schema = activity_schema()
    with bigquery.Client(project=PROJECT, location="US", credentials=credentials) as db:
        worker = ShadowWriter(
            db, pubsub, GUARDED_TARGET, schema, row_message(scratch / "row.pb")
        )
        exercise(worker, scratch / "publish-rows", GUARDED_TOPIC, schema)
    print(
        "PASS: staged dev replay and purge verified; fixture rows removed.", flush=True
    )


if __name__ == "__main__":
    rehearse_staged(Path(sys.argv[1]))
