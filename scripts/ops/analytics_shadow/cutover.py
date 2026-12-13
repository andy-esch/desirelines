"""Check a frozen analytics copy and its ordering seed before writer activation."""

import argparse
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
import json
from pathlib import Path
import re
from typing import Any

from google.cloud import bigquery
from ops.analytics_shadow.worker import SEQUENCE
from ops.dlq_replay import PubSub, ReplayError

from stravapipe.adapters.firestore.activity_connection import validate_generation
from stravapipe.domain.ownership import ActivityOwner

MAX_RECEIPTS = 1_000
MAX_BYTES_BILLED = 1024**3


@dataclass(frozen=True)
class Seed:
    id: int
    subject: int
    seq: str
    op: str


@dataclass(frozen=True)
class Evidence:
    native_delivered_through: datetime
    seeds: tuple[Seed, ...]
    pending: int


def timestamp(value: str) -> datetime:
    result = datetime.fromisoformat(value)
    if result.utcoffset() != UTC.utcoffset(None):
        raise ValueError("evidence timestamps must use UTC")
    return result


def read_evidence(raw: dict[str, Any], now: datetime) -> Evidence:
    start, end, delivered = (
        timestamp(raw[key])
        for key in ("capture_start", "capture_end", "native_delivered_through")
    )
    if not start < end <= now or not start <= delivered <= now:
        raise ValueError("invalid capture or native delivery boundary")
    receipts = raw["receipts"]
    count = raw["observed_publications"]
    if (
        not isinstance(receipts, list)
        or type(count) is not int
        or not 0 <= count <= MAX_RECEIPTS
        or len(receipts) != count
    ):
        raise ValueError("capture count differs from the independent publication count")

    identities: set[str] = set()
    sequences: set[tuple[int, str]] = set()
    owners: dict[int, ActivityOwner] = {}
    applied: list[Seed] = []
    pending = 0
    for receipt in receipts:
        message_id = receipt["message_id"]
        if (
            not isinstance(message_id, str)
            or not message_id
            or message_id in identities
        ):
            raise ValueError("capture must contain unique broker message IDs")
        identities.add(message_id)
        published = timestamp(receipt["published_at"])
        if not start <= published < end:
            raise ValueError("receipt outside the capture window")
        disposition = receipt["disposition"]
        if disposition == "hold":
            raise ValueError("capture contains a receipt that needs reconciliation")
        if disposition not in ("applied", "pending"):
            raise ValueError("unknown receipt disposition")

        owner = ActivityOwner(receipt["uid"], receipt["subject"], receipt["generation"])
        validate_generation(receipt["generation"])
        activity_id = int(receipt["id"])
        owner.validate_id(activity_id)
        if str(activity_id) != receipt["id"]:
            raise ValueError("activity ID must be a canonical decimal string")
        seq, op = receipt["seq"], receipt["op"]
        if not SEQUENCE.fullmatch(seq) or op not in ("UPSERT", "DELETE"):
            raise ValueError("invalid captured operation or sequence")
        if (
            owners.setdefault(activity_id, owner) != owner
            or (activity_id, seq) in sequences
        ):
            raise ValueError("conflicting ownership or sequence in capture")
        sequences.add((activity_id, seq))
        if disposition == "pending":
            pending += 1
            continue
        if published > delivered:
            raise ValueError("applied receipt lies after the native delivery bound")
        applied.append(Seed(activity_id, int(owner.subject), seq, op))
    latest = {seed.id: seed for seed in sorted(applied, key=lambda seed: seed.seq)}
    return Evidence(delivered, tuple(latest.values()), pending)


def native_route_frozen(pubsub: PubSub, subscription: str, topic: str) -> bool:
    try:
        return pubsub.request("GET", subscription).get("detached", False) is True
    except ReplayError as failure:
        if str(failure) != "Pub/Sub GET failed (HTTP 404)":
            raise
        attached = pubsub.request("GET", f"{topic}/subscriptions")
        return not attached.get("nextPageToken") and subscription not in attached.get(
            "subscriptions", []
        )


def verify(
    db: bigquery.Client,
    pubsub: PubSub,
    dataset: str,
    evidence: Evidence,
) -> str:
    environment = db.project.removeprefix("desirelines-")
    if db.project not in {"desirelines-dev", "desirelines-prod"}:
        raise ValueError("expected a Desirelines project")
    if dataset == "desirelines":
        subscription = f"desirelines-activities-live-writer-{environment}"
        topic = f"desirelines-activity-rows-{environment}"
    elif environment == "dev" and re.fullmatch(r"scratch_shadow_[0-9a-f]{12}", dataset):
        topic = f"scratch-shadow-{dataset.removeprefix('scratch_shadow_')}"
        subscription = f"{topic}-native"
    else:
        raise ValueError("expected the Desirelines dataset or a disposable dev dataset")
    native = f"projects/{db.project}/subscriptions/{subscription}"
    source_topic = f"projects/{db.project}/topics/{topic}"
    if not native_route_frozen(pubsub, native, source_topic):
        raise ValueError("freeze the native subscription before checking the copy")

    root = f"{db.project}.{dataset}"
    source = db.get_table(f"{root}.activities_live", timeout=15)
    copy = db.get_table(f"{root}.activities_guarded", timeout=15)
    if (
        source.table_type != "TABLE"
        or copy.table_type != "TABLE"
        or source.schema != copy.schema
        or source.clustering_fields != copy.clustering_fields
        or copy.table_constraints is None
        or copy.table_constraints.primary_key is None
        or copy.table_constraints.primary_key.columns != ["id"]
    ):
        raise ValueError(
            "the physical copy must preserve schema, clustering and the activity primary key"
        )

    # Identifiers are fixed names in an allowlisted project/dataset. Receipts are bound data.
    sql = f"""
WITH expected AS (
  SELECT
    CAST(JSON_VALUE(item, '$.id') AS INT64) AS id,
    CAST(JSON_VALUE(item, '$.subject') AS INT64) AS subject,
    JSON_VALUE(item, '$.seq') AS seq,
    JSON_VALUE(item, '$.op') AS op
  FROM UNNEST(@seeds) AS item
),
source_rows AS (
  SELECT t.id, TO_JSON_STRING(t) AS body FROM `{root}.activities_live` AS t
),
copy_rows AS (
  SELECT t.id, t.athlete.id AS subject, TO_JSON_STRING(t) AS body
  FROM `{root}.activities_guarded` AS t
),
ordering AS (
  SELECT id, subject, seq FROM `{root}.activities_guarded_order`
),
watermarks AS (
  SELECT table_name, upsert_stream_apply_watermark AS watermark
  FROM `{root}.INFORMATION_SCHEMA.TABLES`
  WHERE table_name IN ('activities_live', 'activities_guarded')
)
SELECT
  (SELECT watermark FROM watermarks WHERE table_name = 'activities_live') AS source_watermark,
  (SELECT watermark FROM watermarks WHERE table_name = 'activities_guarded') AS copy_watermark,
  (SELECT COUNT(*) - COUNT(DISTINCT id) FROM source_rows) AS invalid_source_keys,
  (SELECT COUNT(*) - COUNT(DISTINCT id) FROM copy_rows) AS invalid_copy_keys,
  (SELECT COUNT(*) - COUNT(DISTINCT id) FROM ordering) AS invalid_seed_keys,
  (SELECT COUNT(*) FROM source_rows AS s FULL JOIN copy_rows AS c USING (id)
    WHERE s.body IS DISTINCT FROM c.body) AS row_differences,
  (SELECT COUNT(*) FROM expected AS e FULL JOIN ordering AS o USING (id)
    WHERE e.subject IS DISTINCT FROM o.subject OR e.seq IS DISTINCT FROM o.seq) AS seed_differences,
  (SELECT COUNT(*) FROM expected AS e LEFT JOIN copy_rows AS c USING (id)
    WHERE (e.op = 'DELETE' AND c.id IS NOT NULL)
       OR (e.op = 'UPSERT' AND c.subject IS DISTINCT FROM e.subject)) AS terminal_differences
"""  # noqa: S608
    job = db.query(
        sql,
        timeout=20,
        job_retry=None,
        job_config=bigquery.QueryJobConfig(
            use_query_cache=False,
            maximum_bytes_billed=MAX_BYTES_BILLED,
            labels={"purpose": "analytics-cutover-check"},
            query_parameters=[
                bigquery.ArrayQueryParameter(
                    "seeds",
                    "STRING",
                    [json.dumps(asdict(seed)) for seed in evidence.seeds],
                )
            ],
        ),
    )
    report = dict(next(iter(job.result(timeout=65, job_retry=None))).items())
    watermark = report.pop("source_watermark")
    if watermark is None or watermark < evidence.native_delivered_through:
        raise ValueError(
            f"native CDC apply watermark has not reached the delivery bound (job {job.job_id})"
        )
    if report.pop("copy_watermark") is not None:
        raise ValueError(f"the guarded copy already has CDC history (job {job.job_id})")
    failures = ", ".join(f"{key}={value}" for key, value in report.items() if value)
    if failures:
        raise ValueError(f"copy or seed mismatch (job {job.job_id}): {failures}")
    if not native_route_frozen(pubsub, native, source_topic):
        raise ValueError("native subscription resumed during the check")
    return str(job.job_id)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("evidence", type=Path)
    parser.add_argument("--environment", choices=("dev", "prod"), default="dev")
    parser.add_argument("--dataset", default="desirelines")
    args = parser.parse_args()
    evidence = read_evidence(json.loads(args.evidence.read_text()), datetime.now(UTC))
    with bigquery.Client(
        project=f"desirelines-{args.environment}", location="US"
    ) as db:
        job = verify(db, PubSub(), args.dataset, evidence)
    print(
        f"PASS: frozen copy and {len(evidence.seeds)} ordering seeds match. "
        f"{evidence.pending} captured events remain pending. BigQuery job {job}."
    )


if __name__ == "__main__":
    main()
