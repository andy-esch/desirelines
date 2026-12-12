"""Exercise the scratch writer with the dispatcher's real Protobuf publisher."""

from contextlib import ExitStack
from datetime import UTC, datetime
from functools import partial
import json
from pathlib import Path
import subprocess
import sys
import time
from typing import Any
from uuid import uuid4

from google.cloud import bigquery
from ops.analytics_shadow.worker import (
    LABELS,
    PROJECT,
    ShadowWriter,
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
FIRST, KEEP, DELETE = 9007199254741001, 9007199254741002, 9007199254741003


class FixturePubSub(PubSub):
    lose_ack = False

    def pull(self, subscription: str) -> list[dict[str, Any]]:
        self.received = super().pull(subscription)
        return self.received

    def ack(self, subscription: str, ack_ids: list[str]) -> None:
        if self.lose_ack:
            self.lose_ack = False
            self.release(subscription, ack_ids)
            print("Withheld ACK after the write completed", flush=True)
            return
        super().ack(subscription, ack_ids)


def sample(field: dict[str, Any]) -> Any:
    if field.get("mode") == "REPEATED":
        return [sample(field | {"mode": "NULLABLE"})] * 2
    if field["type"] == "RECORD":
        return {child["name"]: sample(child) for child in field["fields"]}
    return {
        "STRING": "synthetic",
        "INTEGER": 17,
        "FLOAT": 1.25,
        "BOOLEAN": False,
        "TIMESTAMP": "2026-12-01T14:57:09Z",
        "JSON": {"100": "https://example.invalid/photo"},
    }[field["type"]]


def canonical(field: dict[str, Any], value: Any) -> Any:
    if field.get("mode") == "REPEATED":
        return [canonical(field | {"mode": "NULLABLE"}, item) for item in value or []]
    if value is None:
        return None
    if field["type"] == "RECORD":
        return canonical_row(field["fields"], value)
    kind = field["type"]
    if kind == "JSON" and isinstance(value, str):
        value = json.loads(value)
    elif kind == "INTEGER":
        value = int(value)
    elif kind == "TIMESTAMP":
        value = datetime.fromisoformat(value)
    return value


def canonical_row(schema: list[dict[str, Any]], row: dict[str, Any]) -> dict[str, Any]:
    return {field["name"]: canonical(field, row.get(field["name"])) for field in schema}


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
        db.delete_dataset,
        dataset,
        delete_contents=True,
        not_found_ok=True,
        timeout=20,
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


def apply_batch(
    worker: ShadowWriter, pubsub: FixturePubSub, label: str
) -> dict[str, Any]:
    for _ in range(3):
        job = worker.run_batch()
        if job is not None:
            check(
                len(pubsub.received) == 1,
                f"expected exactly one delivery for {label}",
            )
            message: dict[str, Any] = pubsub.received[0]["message"]
            published = datetime.fromisoformat(message["publishTime"])
            elapsed = (datetime.now(UTC) - published).total_seconds()
            print(
                f"{label}: {job.job_id} | {job.total_bytes_billed} bytes | {elapsed:.1f}s",
                flush=True,
            )
            return message
    raise RuntimeError(f"No delivered fixture for {label}")


def exercise(
    worker: ShadowWriter,
    pubsub: FixturePubSub,
    scratch: Path,
    name: str,
    fields: list[dict[str, Any]],
) -> None:
    def send(
        subject: int,
        activity_id: int,
        second: int,
        *,
        rich: bool = False,
        delete: bool = False,
        generation: str = OLD,
    ) -> None:
        row = {field["name"]: sample(field) for field in fields} if rich else {}
        if rich:
            row["workout_type"] = 3
        row.update(id=activity_id, athlete={"id": subject, "resource_state": 2})
        subprocess.run(  # noqa: S603 -- fixture binary built by the just recipe
            [str(scratch / "publish-rows"), name],
            input=json.dumps(
                [
                    {
                        "owner": {
                            "uid": f"fixture-{subject}",
                            "subject": subject,
                            "generation": generation,
                        },
                        "id": activity_id,
                        "second": second,
                        "delete": delete,
                        "raw": row,
                    }
                ]
            ),
            text=True,
            check=True,
            timeout=50,
        )

    apply = partial(apply_batch, worker, pubsub)

    def read() -> dict[int, dict[str, Any]]:
        job = worker.query(
            f"SELECT id, TO_JSON_STRING(t) AS stored FROM {worker.activity} t"  # noqa: S608 -- generated scratch table
        )
        return {
            item.id: canonical_row(fields, json.loads(item.stored))
            for item in job.result()
        }

    send(A, FIRST, 100, rich=True)
    pubsub.lose_ack = True
    original = apply("unacknowledged write")
    expected = canonical_row(fields, decode(original, worker.row_type)["row"])
    check(
        expected["id"] == FIRST and expected["workout_type"] == "3",
        "preserve exact IDs and enum values",
    )
    check(
        expected["photos"]["primary"]["urls"]
        == {"100": "https://example.invalid/photo"},
        "preserve photo URL JSON",
    )
    check(
        bool(expected["laps"] and expected["segment_efforts"]),
        "populate repeated nested records",
    )
    check(read() == {FIRST: expected}, "write queryable before ACK")
    redelivered = apply("same-message replay")
    check(
        original["messageId"] == redelivered["messageId"],
        "redeliver the same broker message",
    )
    check(read() == {FIRST: expected}, "replay preserves the committed row")

    send(B, KEEP, 100, rich=True)
    apply("full upsert")
    send(B, KEEP, 110)
    edit = apply("sparse replacement")
    edited = canonical_row(fields, decode(edit, worker.row_type)["row"])
    check(
        edited["map"] is None and edited["photos"] is None and not edited["laps"],
        "clear omitted fields",
    )
    check(read() == {FIRST: expected, KEEP: edited}, "edit replaces the full snapshot")

    send(B, DELETE, 100)
    apply("seed row for delete")
    send(B, DELETE, 110, delete=True)
    apply("key-only activity delete")
    send(B, DELETE, 110)
    apply("same-second upsert behind delete")
    check(read() == {FIRST: expected, KEEP: edited}, "delete wins at the same second")

    purge = worker.purge(ActivityOwner(f"fixture-{A}", str(A), OLD))
    print(f"generation purge: {purge.job_id}", flush=True)
    check(read() == {KEEP: edited}, "purge preserves the other owner")
    worker.query(f"""
UPDATE {worker.connections} SET active = TRUE, generation = '{NEW}'
WHERE subject = {A} AND generation = '{OLD}' AND NOT active
""")  # noqa: S608
    send(A, FIRST, 999)
    apply("stale generation after reconnect")
    check(read() == {KEEP: edited}, "reconnect rejects the old generation")
    send(A, FIRST, 120, generation=NEW)
    replacement = apply("replacement generation")
    latest = canonical_row(fields, decode(replacement, worker.row_type)["row"])
    check(read() == {FIRST: latest, KEEP: edited}, "apply the replacement generation")


def rehearse(scratch: Path) -> None:
    suffix = uuid4().hex[:12]
    name = f"scratch-shadow-{suffix}"
    fields = json.loads(SCHEMA.read_text())["schema"]
    schema = [bigquery.SchemaField.from_api_repr(field) for field in fields]
    db = bigquery.Client(project=PROJECT, location="US")
    pubsub = FixturePubSub()
    worker = ShadowWriter(db, pubsub, suffix, schema, row_message(scratch / "row.pb"))

    print(f"Creating disposable resources {name} in {PROJECT}", flush=True)
    with ExitStack() as cleanup:
        provision(worker, schema, cleanup)
        exercise(worker, pubsub, scratch, name, fields)
    print(
        f"PASS: verified {len(fields)} columns, redelivery, replacement, delete and purge; scratch resources removed",
        flush=True,
    )


if __name__ == "__main__":
    rehearse(Path(sys.argv[1]))
