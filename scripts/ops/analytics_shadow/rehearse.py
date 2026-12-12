"""Exercise the scratch writer with the dispatcher's real Protobuf publisher."""

from contextlib import ExitStack
from dataclasses import dataclass
from datetime import UTC, datetime
import json
from pathlib import Path
import subprocess
import sys
import time
from typing import Any
from uuid import uuid4
from zlib import crc32

# The BigQuery client supplies google-api-core transitively.
from google.api_core.exceptions import BadRequest  # pants: no-infer-dep
from google.cloud import bigquery
from ops.analytics_shadow.worker import (
    LABELS,
    PROJECT,
    ShadowWriter,
    WriterTarget,
    decode,
    row_message,
)
from ops.dlq_replay import PubSub

from stravapipe.domain.ownership import ActivityOwner

ROOT = Path(__file__).resolve().parents[3]
PROTO = ROOT / "schemas/proto/desirelines/bigquery/cdc/v1/bq_activity_rows.proto"
SCHEMA = ROOT / "schemas/bigquery/activities_live.json"
OLD, NEW = "2026-12-01T00:00:00.123456781Z", "2026-12-01T00:00:00.123456782Z"
A, B = 922000041, 922000042
FIRST, KEEP, DELETE, UNSEEN = range(9007199254741001, 9007199254741005)


def sample(field: bigquery.SchemaField, path: str) -> Any:
    kind = field.field_type
    if field.mode == "REPEATED":
        scalar = bigquery.SchemaField(field.name, kind, fields=field.fields)
        return [sample(scalar, f"{path}/{i}") for i in range(2)]
    if kind == "RECORD":
        return {f.name: sample(f, f"{path}/{f.name}") for f in field.fields}
    marker = crc32(path.encode()) % 60_000
    return {
        "STRING": path,
        "INTEGER": marker,
        "FLOAT": marker / 8,
        "BOOLEAN": marker % 2 == 0,
        "TIMESTAMP": datetime.fromtimestamp(1_760_000_000 + marker, UTC),
        "JSON": {"100": "https://example.invalid/photo"},
    }[kind]


def provision(
    worker: ShadowWriter, schema: list[bigquery.SchemaField], cleanup: ExitStack
) -> None:
    db, pubsub = worker.db, worker.pubsub
    name = worker.subscription.rsplit("/", 1)[1]
    root = f"projects/{PROJECT}"
    schema_path, topic = f"{root}/schemas/{name}", f"{root}/topics/{name}"
    dataset = bigquery.Dataset(worker.dataset)
    dataset.location = "US"
    dataset.default_table_expiration_ms = 86_400_000
    dataset.labels = LABELS
    db.create_dataset(dataset, timeout=20)
    cleanup.callback(
        db.delete_dataset, dataset, delete_contents=True, not_found_ok=True, timeout=20
    )
    activity = bigquery.Table(f"{worker.dataset}.activities_live", schema=schema)
    activity.clustering_fields = ["id"]
    db.create_table(activity, timeout=20)

    # SQL interpolates only generated scratch table names and fixture constants.
    worker.query(f"""
ALTER TABLE {worker.activity} ADD PRIMARY KEY (id) NOT ENFORCED;
CREATE TABLE {worker.connections} (provider STRING, subject INT64, uid STRING, generation STRING, active BOOL, revision INT64);
CREATE TABLE {worker.order} (id INT64, subject INT64, seq STRING);
INSERT INTO {worker.connections} VALUES ('strava', {A}, 'fixture-{A}', '{OLD}', TRUE, 0),
                                        ('strava', {B}, 'fixture-{B}', '{OLD}', TRUE, 0);
""")  # noqa: S608
    pubsub.request(
        "POST",
        f"{root}/schemas?schemaId={name}",
        {
            "type": "PROTOCOL_BUFFER",
            "definition": PROTO.read_text(),
        },
    )
    cleanup.callback(pubsub.request, "DELETE", schema_path)
    pubsub.request(
        "PUT",
        topic,
        {
            "schemaSettings": {"schema": schema_path, "encoding": "BINARY"},
            "labels": LABELS,
        },
    )
    cleanup.callback(pubsub.request, "DELETE", topic)
    pubsub.request(
        "PUT",
        worker.subscription,
        {
            "topic": topic,
            "ackDeadlineSeconds": 120,
            "messageRetentionDuration": "3600s",
            "expirationPolicy": {"ttl": "86400s"},
            "labels": LABELS,
        },
    )
    cleanup.callback(pubsub.request, "DELETE", worker.subscription)
    # Allow the newly created topic's schema binding to propagate.
    time.sleep(3)


def check(condition: bool, expectation: str) -> None:
    if not condition:
        raise RuntimeError(f"Rehearsal failed: {expectation}")


def report(
    label: str, job: bigquery.QueryJob, deliveries: list[dict[str, Any]]
) -> None:
    published = min(
        datetime.fromisoformat(item["message"]["publishTime"]) for item in deliveries
    )
    elapsed = (datetime.now(UTC) - published).total_seconds()
    print(
        f"{label}: {job.job_id} | {job.total_bytes_billed} bytes | {elapsed:.1f}s",
        flush=True,
    )


@dataclass(frozen=True)
class Fixture:
    worker: ShadowWriter
    publisher: Path
    topic: str
    schema: list[bigquery.SchemaField]
    subjects_by_id: dict[int, int] | None = None

    def send(
        self,
        subject: int,
        activity_id: int,
        second: int,
        *,
        rich: bool = False,
        delete: bool = False,
        generation: str = OLD,
    ) -> dict[str, Any]:
        raw = {f.name: sample(f, f.name) for f in self.schema} if rich else {}
        raw.update(id=activity_id, athlete={"id": subject, "resource_state": 2})
        if rich:
            raw["workout_type"] = 3
        fixture = {
            "owner": {
                "uid": f"fixture-{subject}",
                "subject": subject,
                "generation": generation,
            },
            "id": activity_id,
            "second": second,
            "delete": delete,
            "raw": raw,
        }
        subprocess.run(  # noqa: S603 -- fixture binary built by the just recipe
            [str(self.publisher), self.topic],
            input=json.dumps(fixture, default=datetime.isoformat),
            text=True,
            check=True,
            timeout=50,
        )
        # Check storage against the original input, including fields the producer
        # could omit. Strava sends workout_type as a number; storage uses a string.
        expected = {
            f.name: raw.get(f.name, [] if f.mode == "REPEATED" else None)
            for f in self.schema
        }
        if rich:
            expected["workout_type"] = "3"
        return expected

    def pull(self, count: int) -> list[dict[str, Any]]:
        messages = []
        for _ in range(3):
            messages.extend(self.worker.pubsub.pull(self.worker.subscription))
            if len(messages) >= count:
                check(len(messages) == count, f"expected {count} fixture deliveries")
                if self.subjects_by_id is not None:
                    for item in messages:
                        row = decode(item["message"], self.worker.row_type)
                        subject = self.subjects_by_id.get(int(row["id"]))
                        check(
                            subject is not None
                            and (row["subject"], row["uid"], row["generation"])
                            == (str(subject), f"fixture-{subject}", OLD),
                            "expected only this run's synthetic deliveries",
                        )
                return messages
        raise RuntimeError(
            f"Expected {count} fixture deliveries, received {len(messages)}"
        )

    def apply(self, label: str, deliveries: list[dict[str, Any]]) -> bigquery.QueryJob:
        job = self.worker.run_batch(deliveries)
        if job is None:
            raise RuntimeError("Missing query for the fixture batch")
        report(label, job, deliveries)
        return job

    def read(self) -> dict[int, dict[str, Any]]:
        sql = f"SELECT * FROM {self.worker.activity}"  # noqa: S608 -- fixed dev table
        params: tuple[bigquery.ArrayQueryParameter, ...] = ()
        if self.subjects_by_id is not None:
            sql += " WHERE id IN UNNEST(@ids)"
            params = (
                bigquery.ArrayQueryParameter("ids", "INT64", list(self.subjects_by_id)),
            )
        job = self.worker.query(sql, params)
        return {row.id: dict(row.items()) for row in job.result()}


def verify_redelivery(fixture: Fixture, rows: dict[int, dict[str, Any]]) -> None:
    worker = fixture.worker
    original = fixture.pull(len(rows))
    first_job = worker.commit_batch(original)
    report("write before ACK", first_job, original)
    check(fixture.read() == rows, "all fixture columns queryable before ACK")
    worker.pubsub.release(worker.subscription, [item["ackId"] for item in original])

    replay = fixture.pull(len(rows))
    check(
        {item["message"]["messageId"] for item in replay}
        == {item["message"]["messageId"] for item in original},
        "redeliver the same broker messages",
    )
    replay_job = fixture.apply("same-message replay", replay)
    for job, expected in [(first_job, 2), (replay_job, 0)]:
        merges = sum(
            child.statement_type == "MERGE"
            for child in worker.db.list_jobs(parent_job=job.job_id)
        )
        check(merges == expected, f"job {job.job_id} should run {expected} MERGEs")
    check(fixture.read() == rows, "replay preserves the committed rows")


def verify_reconnect(fixture: Fixture, other: dict[str, Any]) -> None:
    worker = fixture.worker
    purge = worker.purge(ActivityOwner(f"fixture-{A}", str(A), OLD))
    print(f"generation purge: {purge.job_id}", flush=True)
    check(fixture.read() == {KEEP: other}, "purge preserves the other owner")
    worker.query(f"""
UPDATE {worker.connections} SET active = TRUE, generation = '{NEW}'
WHERE subject = {A} AND generation = '{OLD}' AND NOT active
""")  # noqa: S608 -- generated scratch table and fixture constants
    fixture.send(A, FIRST, 999, rich=True)
    fresh = fixture.send(A, FIRST, 120, generation=NEW)
    fixture.apply("old and replacement generations", fixture.pull(2))
    expected = {FIRST: fresh, KEEP: other}
    check(fixture.read() == expected, "apply only the replacement generation")

    fixture.send(A, UNSEEN, 120, generation=NEW)
    fixture.send(B, UNSEEN, 130)
    try:
        fixture.apply("conflicting owners", fixture.pull(2))
    except BadRequest as exc:
        if "activity ID belongs to another owner" not in str(exc):
            raise
    else:
        raise RuntimeError("Conflicting owners were accepted")
    check(
        fixture.read() == expected,
        "reject conflicting owners without applying either row",
    )


def exercise(fixture: Fixture) -> None:
    first = fixture.send(A, FIRST, 100, rich=True)
    other = fixture.send(B, KEEP, 100, rich=True)
    disposable = fixture.send(B, DELETE, 100)
    verify_redelivery(fixture, {FIRST: first, KEEP: other, DELETE: disposable})

    edited = fixture.send(B, KEEP, 110)
    fixture.send(B, KEEP, 105, rich=True)
    fixture.send(B, DELETE, 110, delete=True)
    fixture.apply("sparse edit, stale edit, and activity delete", fixture.pull(3))
    check(
        fixture.read() == {FIRST: first, KEEP: edited},
        "latest edit wins and DELETE removes row",
    )
    fixture.send(B, DELETE, 110)
    fixture.apply("same-second upsert behind delete", fixture.pull(1))
    check(
        fixture.read() == {FIRST: first, KEEP: edited}, "delete wins at the same second"
    )

    verify_reconnect(fixture, edited)


def rehearse(scratch: Path) -> None:
    suffix = uuid4().hex[:12]
    name = f"scratch-shadow-{suffix}"
    schema = activity_schema()
    db = bigquery.Client(project=PROJECT, location="US")
    worker = ShadowWriter(
        db,
        PubSub(),
        WriterTarget.scratch(suffix),
        schema,
        row_message(scratch / "row.pb"),
    )

    print(f"Creating disposable resources {name} in {PROJECT}", flush=True)
    with ExitStack() as cleanup:
        provision(worker, schema, cleanup)
        exercise(Fixture(worker, scratch / "publish-rows", name, schema))
    print(
        f"PASS: verified {len(schema)} columns, replay, ordering and purge. Scratch resources removed.",
        flush=True,
    )


def activity_schema() -> list[bigquery.SchemaField]:
    return [
        bigquery.SchemaField.from_api_repr(field)
        for field in json.loads(SCHEMA.read_text())["schema"]
    ]


if __name__ == "__main__":
    rehearse(Path(sys.argv[1]))
