"""Exercise the guarded dev writer with the dispatcher's real Protobuf publisher."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from dataclasses import dataclass
from datetime import UTC, datetime
import json
from pathlib import Path
from secrets import randbits
import subprocess
import sys
import time
from typing import Any
from uuid import uuid4
from zlib import crc32

# The BigQuery client supplies google-api-core transitively.
from google.api_core.exceptions import BadRequest, NotFound  # pants: no-infer-dep

# The BigQuery client supplies google-auth transitively.
import google.auth  # pants: no-infer-dep
from google.auth import impersonated_credentials  # pants: no-infer-dep
from google.auth.transport.requests import Request  # pants: no-infer-dep
from google.cloud import bigquery
from ops.analytics_shadow.cutover import verify_physical_copy
from ops.dlq_replay import PubSub

from stravapipe.adapters.gcp.guarded_analytics import (
    ACTIVITY_TABLE,
    CLOSED_CONNECTION_DAYS,
    PROJECTS,
    GuardedWriter,
    decode,
    purge_guarded_connection,
)
from stravapipe.domain.ownership import ActivityOwner

ROOT = Path(__file__).resolve().parents[3]
PROTO = ROOT / "schemas/proto/desirelines/bigquery/cdc/v1/bq_activity_rows.proto"
SCHEMA = ROOT / "schemas/bigquery/activities_live.json"
PROJECT = PROJECTS["dev"]
GUARDED_TOPIC = "desirelines-activity-rows-guarded-dev"
LABELS = {"purpose": "synthetic-shadow-writer"}
OLD, NEW = "2026-12-01T00:00:00.123456781Z", "2026-12-01T00:00:00.123456782Z"
FUTURE = "2026-12-01T00:00:00.123456783Z"
A, B = 922000041, 922000042
UNKNOWN = 922000043
FIRST, KEEP, DELETE, UNSEEN = range(9007199254741001, 9007199254741005)
FROZEN_SECOND = 100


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


def require_scratch(worker: GuardedWriter) -> None:
    check(
        worker.scratch_suffix is not None
        and worker.dataset == f"{PROJECT}.scratch_shadow_{worker.scratch_suffix}",
        "rehearsal requires a disposable dev dataset",
    )


def provision(
    worker: GuardedWriter,
    pubsub: PubSub,
    schema: list[bigquery.SchemaField],
    cleanup: ExitStack,
) -> None:
    require_scratch(worker)
    db = worker.db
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
    activity = bigquery.Table(f"{worker.dataset}.{ACTIVITY_TABLE}", schema=schema)
    activity.clustering_fields = ["id"]
    db.create_table(activity, timeout=20)

    # SQL interpolates only generated scratch table names and fixture constants.
    worker.query(f"""
ALTER TABLE {worker.activity} ADD PRIMARY KEY (id) NOT ENFORCED;
CREATE TABLE {worker.connections} (provider STRING, subject INT64, uid STRING, generation STRING, active BOOL, revision INT64, closed_at TIMESTAMP);
CREATE TABLE {worker.order} (id INT64, subject INT64, seq STRING);
INSERT INTO {worker.connections} VALUES ('strava', {A}, 'fixture-{A}', '{OLD}', TRUE, 0, NULL),
                                        ('strava', {B}, 'fixture-{B}', '{OLD}', TRUE, 0, NULL);
""")  # noqa: S608
    rehearse_view_transition(worker)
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


def rehearse_view_transition(worker: GuardedWriter) -> None:
    """Copy a frozen fixture and resume after the reader name disappears."""
    require_scratch(worker)
    live = f"{worker.dataset}.activities_live"
    db = worker.db
    # Model the frozen source with a synthetic row, without a live CDC subscription.
    copy = worker.query(f"""
CREATE TABLE `{live}` LIKE {worker.activity};
INSERT INTO `{live}` (id, athlete, name)
VALUES ({FIRST}, STRUCT({A} AS id, 2 AS resource_state), 'before cutover');
INSERT INTO {worker.activity} SELECT * FROM `{live}`;
INSERT INTO {worker.order} (id, subject, seq)
VALUES ({FIRST}, {A}, '{FROZEN_SECOND:016X}/0000000000000001');
ASSERT (
  SELECT COUNT(*) = 1 AND COUNTIF(TO_JSON_STRING(s) = TO_JSON_STRING(c)) = 1
  FROM `{live}` s FULL JOIN {worker.activity} c USING (id)
) AS 'the frozen copy must match before retirement';
""")  # noqa: S608 -- generated scratch table names and fixture constants
    native = db.get_table(live, timeout=15)
    guarded = db.get_table(f"{worker.dataset}.{ACTIVITY_TABLE}", timeout=15)
    verify_physical_copy(native, guarded)

    db.delete_table(native, timeout=20)
    try:
        db.get_table(live, timeout=15)
    except NotFound:
        pass
    else:
        raise RuntimeError("The native table still occupies the reader name")

    view = bigquery.Table(live)
    view.view_query = f"SELECT * FROM {worker.activity}"  # noqa: S608 -- generated scratch table
    view.view_use_legacy_sql = False
    db.create_table(view, timeout=20)
    restored = db.get_table(live, timeout=15)
    # Views expose even required columns as nullable. Compare SQL types, including
    # nested fields and arrays, and check the key on the physical table above.
    check(
        restored.table_type == "VIEW"
        and restored.view_query == view.view_query
        and not restored.view_use_legacy_sql
        and [f.to_standard_sql() for f in restored.schema]
        == [f.to_standard_sql() for f in native.schema],
        "the reader view exposes the original columns from the guarded table",
    )
    print(f"Frozen copy: {copy.job_id}", flush=True)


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
    worker: GuardedWriter
    pubsub: PubSub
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

    def pull(
        self, count: int, *, event_second: int | None = None
    ) -> list[dict[str, Any]]:
        scope = self.subjects_by_id
        uids = {f"fixture-{subject}" for subject in (scope or {}).values()}
        prefix = None if event_second is None else f"{event_second:016X}/"
        messages = []
        for _ in range(3):
            for item in self.pubsub.pull(self.worker.subscription):
                if scope is not None:
                    message = item["message"]
                    if (
                        message.get("attributes", {}).get("activity_owner_uid")
                        not in uids
                    ):
                        continue
                    row = decode(message)
                    subject = scope.get(int(row["id"]))
                    check(
                        subject is not None
                        and (row["subject"], row["uid"], row["generation"])
                        == (str(subject), f"fixture-{subject}", OLD),
                        "unexpected payload for this run's fixture owner",
                    )
                    if prefix is not None and not row["seq"].startswith(prefix):
                        continue
                messages.append(item)
            if len(messages) >= count:
                check(len(messages) == count, f"expected {count} fixture deliveries")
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

    def read(self, label: str | None = None) -> dict[int, dict[str, Any]]:
        table = self.worker.activity
        if self.worker.scratch_suffix is not None:
            table = f"`{self.worker.dataset}.activities_live`"
        sql = f"SELECT * FROM {table}"  # noqa: S608 -- fixed dev table
        params: tuple[bigquery.ArrayQueryParameter, ...] = ()
        if self.subjects_by_id is not None:
            sql += " WHERE id IN UNNEST(@ids)"
            params = (
                bigquery.ArrayQueryParameter("ids", "INT64", list(self.subjects_by_id)),
            )
        job = self.worker.query(sql, params)
        if label:
            print(f"{label}: {job.job_id}", flush=True)
        rows = {}
        for row in job.result():
            check(row.id not in rows, "reader returned duplicate activity IDs")
            rows[row.id] = dict(row.items())
        return rows

    def purge(self, owner: ActivityOwner) -> bigquery.QueryJob:
        return purge_guarded_connection(
            self.worker.db,
            owner,
            environment="dev",
            scratch_suffix=self.worker.scratch_suffix,
        )


def verify_redelivery(fixture: Fixture, rows: dict[int, dict[str, Any]]) -> None:
    worker = fixture.worker
    original = fixture.pull(len(rows))
    first_job = worker.commit_batch(original)
    report("write before ACK", first_job, original)
    check(fixture.read() == rows, "all fixture columns queryable before ACK")
    fixture.pubsub.release(worker.subscription, [item["ackId"] for item in original])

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


def expect_purge_rejected(fixture: Fixture, owner: ActivityOwner) -> None:
    try:
        fixture.purge(owner)
    except BadRequest as exc:
        if "guarded purge requires one exact connection" not in str(exc):
            raise
    else:
        raise RuntimeError("Purge accepted an outdated or ambiguous binding")


def verify_overlapping_purges(fixture: Fixture, owner: ActivityOwner) -> None:
    """A retry can start while a timed-out purge is still running."""
    with ThreadPoolExecutor() as pool:
        purges = [pool.submit(fixture.purge, owner) for _ in range(2)]
    errors = [error for purge in purges if (error := purge.exception())]
    check(len(errors) < len(purges), "at least one overlapping purge commits")
    check(
        all(isinstance(error, BadRequest) for error in errors),
        "BigQuery rejects an overlapping purge it cannot serialize",
    )


def verify_reconnect(fixture: Fixture, other: dict[str, Any]) -> None:
    worker = fixture.worker
    revoked = ActivityOwner(f"fixture-{A}", str(A), OLD)
    verify_overlapping_purges(fixture, revoked)
    for label in ("generation purge", "same-generation purge retry"):
        purge = fixture.purge(revoked)
        print(f"{label}: {purge.job_id}", flush=True)
        check(fixture.read() == {KEEP: other}, "purge preserves the other owner")
        # The first purge sets the closing time. The retry must not move it.
        worker.query(f"""
ASSERT (SELECT COUNTIF(closed_at IS NOT NULL) = 1 FROM {worker.connections} WHERE subject = {A})
AND (SELECT COUNTIF(closed_at < TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 23 HOUR)) = {int("retry" in label)}
  FROM {worker.connections} WHERE subject = {A}) AS 'a purge retry keeps the closing time';
UPDATE {worker.connections} SET closed_at = TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 DAY)
WHERE subject = {A};
""")  # noqa: S608 -- generated scratch table and fixture constants

    fixture.send(A, FIRST, 950, rich=True)
    fixture.send(A, UNSEEN, 950)
    fixture.apply("delayed deliveries while disconnected", fixture.pull(2))
    check(fixture.read() == {KEEP: other}, "closed binding fences late deliveries")
    worker.query(f"""
ASSERT NOT EXISTS (SELECT 1 FROM {worker.order} WHERE subject = {A})
AND EXISTS (SELECT 1 FROM {worker.order} WHERE id = {KEEP} AND subject = {B})
AS 'purge and late replay preserve only the other owner ordering keys';
""")  # noqa: S608 -- generated scratch table and fixture constants

    worker.query(f"""
UPDATE {worker.connections} SET active = TRUE, generation = '{NEW}'
WHERE subject = {A} AND generation = '{OLD}' AND NOT active
""")  # noqa: S608 -- generated scratch table and fixture constants
    fixture.send(A, FIRST, 999, rich=True)
    fixture.send(A, UNSEEN, 999)
    fresh = fixture.send(A, FIRST, 120, generation=NEW)
    fixture.apply("old and replacement generations", fixture.pull(3))
    expected = {FIRST: fresh, KEEP: other}
    check(fixture.read() == expected, "apply only the replacement generation")

    expect_purge_rejected(fixture, revoked)
    worker.query(f"""
INSERT INTO {worker.connections}
VALUES ('strava', {A}, 'fixture-{A}', '{FUTURE}', FALSE, 0, CURRENT_TIMESTAMP());
""")  # noqa: S608 -- generated scratch table and fixture constants
    expect_purge_rejected(fixture, ActivityOwner(revoked.uid, revoked.subject, NEW))
    worker.query(f"""
DELETE FROM {worker.connections}
WHERE provider = 'strava' AND subject = {A} AND generation = '{FUTURE}';
""")  # noqa: S608 -- generated scratch table and fixture constants
    check(fixture.read() == expected, "rejected purges preserve both owners")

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


def verify_expiry(fixture: Fixture) -> None:
    """Delete only the binding past its limit. A later step sends it a late row."""
    worker = fixture.worker
    recent, reopened = UNKNOWN + 1, UNKNOWN + 2
    expired_days = CLOSED_CONNECTION_DAYS + 1
    worker.query(f"""
INSERT INTO {worker.connections}
SELECT 'strava', subject, CONCAT('fixture-', CAST(subject AS STRING)), '{OLD}', active, 1,
  TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL days DAY)
FROM UNNEST([STRUCT({UNKNOWN} AS subject, FALSE AS active, {expired_days} AS days),
             ({recent}, FALSE, {CLOSED_CONNECTION_DAYS - 1}),
             ({reopened}, TRUE, {expired_days})]);
""")  # noqa: S608 -- generated scratch table and fixture constants
    # A reopened binding still has its old closing time. Closing it again resets that.
    fixture.purge(ActivityOwner(f"fixture-{reopened}", str(reopened), OLD))
    check(worker.delete_expired_connections() == 1, "delete one expired binding")
    check(worker.delete_expired_connections() == 0, "nothing else has expired")
    worker.query(f"""
ASSERT (SELECT COUNT(*) = 4 AND COUNTIF(subject IN ({A}, {B}, {recent}, {reopened})) = 4
  FROM {worker.connections}) AS 'expiry keeps active and recently closed bindings';
""")  # noqa: S608 -- generated scratch table and fixture constants


def exercise(fixture: Fixture) -> None:
    frozen = fixture.read("View readback")
    check(
        frozen.keys() == {FIRST}
        and frozen[FIRST]["athlete"]["id"] == A
        and frozen[FIRST]["name"] == "before cutover",
        "the view reads the frozen copy",
    )
    # The first delivery must lose to the ordering seed from the frozen copy.
    fixture.send(A, FIRST, FROZEN_SECOND - 1, rich=True)
    other = fixture.send(B, KEEP, 100, rich=True)
    disposable = fixture.send(B, DELETE, 100)
    verify_redelivery(fixture, {**frozen, KEEP: other, DELETE: disposable})

    edited = fixture.send(B, KEEP, 110)
    fixture.send(B, KEEP, 105, rich=True)
    fixture.send(B, DELETE, 110, delete=True)
    fixture.apply("sparse edit, stale edit, and activity delete", fixture.pull(3))
    check(
        fixture.read() == {**frozen, KEEP: edited},
        "latest edit wins and DELETE removes row",
    )
    fixture.send(B, DELETE, 110)
    fixture.apply("same-second upsert behind delete", fixture.pull(1))
    check(fixture.read() == {**frozen, KEEP: edited}, "delete wins at the same second")

    verify_reconnect(fixture, edited)
    verify_expiry(fixture)

    # Run these last. The disposable queue keeps the unacknowledged deliveries.
    for label, subject, generation in [
        ("expired connection", UNKNOWN, OLD),
        ("newer generation", A, FUTURE),
    ]:
        fixture.send(subject, FIRST, 130, generation=generation)
        fixture.send(B, KEEP, 130, rich=True)
        try:
            fixture.apply(label, fixture.pull(2))
        except BadRequest as exc:
            if "each delivery needs a unique current or newer connection" not in str(
                exc
            ):
                raise
        else:
            raise RuntimeError(f"Batch with {label} was accepted")
        check(fixture.read()[KEEP] == edited, f"{label} leaves the batch uncommitted")


def rehearse(scratch: Path) -> None:
    suffix = uuid4().hex[:12]
    name = f"scratch-shadow-{suffix}"
    schema = activity_schema()
    db = bigquery.Client(project=PROJECT, location="US")
    pubsub = PubSub()
    worker = GuardedWriter(db, pubsub.ack, schema, scratch_suffix=suffix)

    print(f"Creating disposable resources {name} in {PROJECT}", flush=True)
    with ExitStack() as cleanup:
        provision(worker, pubsub, schema, cleanup)
        exercise(Fixture(worker, pubsub, scratch / "publish-rows", name, schema))
    print(
        f"PASS: verified {len(schema)} columns, replay, ordering and purge. Scratch resources removed.",
        flush=True,
    )


def activity_schema() -> list[bigquery.SchemaField]:
    return [
        bigquery.SchemaField.from_api_repr(field)
        for field in json.loads(SCHEMA.read_text())["schema"]
    ]


def exercise_staged(
    worker: GuardedWriter,
    pubsub: PubSub,
    publisher: Path,
    topic: str,
    schema: list[bigquery.SchemaField],
) -> None:
    # Keep all values distinct and above the exact range of JSON doubles.
    start = (1 << 59) + (randbits(56) << 3)
    a, b, first, keep = range(start, start + 4)
    print(f"Synthetic subjects {a}, {b}; activity IDs {first}, {keep}", flush=True)
    fixture = Fixture(worker, pubsub, publisher, topic, schema, {first: a, keep: b})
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

        purge = fixture.purge(ActivityOwner(f"fixture-{a}", str(a), OLD))
        print(f"Fixture purge: {purge.job_id}", flush=True)
        check(
            fixture.read() == {keep: other}, "purge preserves the other fixture owner"
        )
        late_second = 110
        fixture.send(a, first, late_second)
        fixture.apply("post-purge delivery", fixture.pull(1, event_second=late_second))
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
        worker = GuardedWriter(db, pubsub.ack, schema)
        exercise_staged(worker, pubsub, scratch / "publish-rows", GUARDED_TOPIC, schema)
    print(
        "PASS: staged dev replay and purge verified; fixture rows removed.", flush=True
    )


if __name__ == "__main__":
    run = {"scratch": rehearse, "staged": rehearse_staged}[sys.argv[2]]
    run(Path(sys.argv[1]))
