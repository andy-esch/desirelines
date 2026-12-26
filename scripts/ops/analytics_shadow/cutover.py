"""Check the analytics copy, ordering and connection seed before writer activation."""

import argparse
from collections.abc import Callable
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
from functools import partial
import json
import os
from pathlib import Path
import re
from typing import Any
from urllib.parse import urlencode

from google.cloud import bigquery, firestore_v1
from ops.analytics_shadow.bindings import REGISTRY_DATABASE, read_registry_bindings
from ops.dlq_replay import PubSub, ReplayError

from stravapipe.adapters.firestore.activity_connection import validate_generation
from stravapipe.adapters.gcp.guarded_analytics import SEQUENCE
from stravapipe.domain.ownership import ActivityOwner, ActivityOwnershipError

MAX_RECEIPTS = 1_000
MAX_BYTES_BILLED = 1024**3
BASELINE_AGE_DAYS = 7


@dataclass(frozen=True)
class Seed:
    id: int
    subject: int
    seq: str
    op: str


@dataclass(frozen=True)
class Evidence:
    native_apply_watermark: datetime
    seeds: tuple[Seed, ...]
    pending: int
    activity_owners: tuple[tuple[int, ActivityOwner], ...]
    topics: tuple[str, str]


def timestamp(value: str) -> datetime:
    result = datetime.fromisoformat(value)
    if result.utcoffset() != UTC.utcoffset(None):
        raise ValueError("evidence timestamps must use UTC")
    return result


def validate_receipt_topics(
    raw: dict[str, Any], receipts: list[dict[str, Any]]
) -> tuple[str, str]:
    native_topic = raw.get("native_topic")
    guarded_topic = raw.get("guarded_topic")
    if not (
        isinstance(native_topic, str)
        and native_topic.strip()
        and isinstance(guarded_topic, str)
        and guarded_topic.strip()
        and native_topic != guarded_topic
    ):
        raise ValueError("evidence requires two distinct capture topics")
    for receipt in receipts:
        topic = receipt.get("topic")
        if topic not in (native_topic, guarded_topic):
            raise ValueError("receipt outside the two capture topics")
        if receipt["disposition"] == "applied" and topic != native_topic:
            raise ValueError("only native-topic receipts can be applied")
    return native_topic, guarded_topic


def read_evidence(raw: dict[str, Any], now: datetime) -> Evidence:
    start = timestamp(raw["capture_start"])
    end = timestamp(raw["capture_end"])
    delivered = timestamp(raw["native_delivered_through"])
    watermark = timestamp(raw["native_apply_watermark"])
    if not (start < end <= now and start <= delivered <= watermark <= now):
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
    topics = validate_receipt_topics(raw, receipts)

    identities = [receipt["message_id"] for receipt in receipts]
    if (
        any(not isinstance(item, str) or not item for item in identities)
        or len(set(identities)) != count
    ):
        raise ValueError("capture must contain unique broker message IDs")
    sequences: set[tuple[int, str]] = set()
    owners: dict[int, ActivityOwner] = {}
    applied: list[Seed] = []
    pending = 0
    for receipt in receipts:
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
    return Evidence(
        watermark, tuple(latest.values()), pending, tuple(owners.items()), topics
    )


def native_routes_frozen(pubsub: PubSub, project: str, root: str) -> bool:
    path = f"projects/{project}/subscriptions"
    tables = {f"{root}.activities_live", f"{root}.activities_guarded"}
    suffix = ""
    while True:
        page = pubsub.request("GET", path + suffix)
        if any(
            not sub.get("detached")
            and sub.get("bigqueryConfig", {}).get("table") in tables
            for sub in page.get("subscriptions", [])
        ):
            return False
        token = page.get("nextPageToken")
        if not token:
            return True
        suffix = "?" + urlencode({"pageToken": token})


def binding_checks(root: str) -> str:
    """Compare the installed bindings and copied subjects with the registry snapshot."""
    return f""",
  (WITH expected_bindings AS (
    SELECT
      CAST(JSON_VALUE(item, '$.subject') AS INT64) AS subject,
      JSON_VALUE(item, '$.uid') AS uid,
      JSON_VALUE(item, '$.generation') AS generation
    FROM UNNEST(@bindings) AS item
  ), installed AS (
    SELECT provider, subject, uid, generation, active
    FROM `{root}.activities_guarded_connections`
  )
  SELECT AS STRUCT
    (SELECT COUNT(*) FROM expected_bindings e FULL JOIN installed g
      ON e.subject = g.subject AND g.provider = 'strava'
      WHERE e.subject IS NULL OR g.subject IS NULL OR e.uid IS DISTINCT FROM g.uid
        OR e.generation IS DISTINCT FROM g.generation OR g.active IS DISTINCT FROM TRUE
    ) AS connection_seed_differences,
    (SELECT COUNT(*) - COUNT(DISTINCT subject) FROM installed) AS duplicate_connection_subjects,
    (SELECT COUNT(*) FROM copy_rows AS c LEFT JOIN expected_bindings AS e USING (subject)
      WHERE e.subject IS NULL
    ) AS unbound_copy_rows
  ) AS binding_checks
"""  # noqa: S608


def snapshot_bindings(
    project: str,
    dataset: str,
    evidence: Evidence,
    read_bindings: Callable[[], frozenset[ActivityOwner]] | None,
) -> frozenset[ActivityOwner] | None:
    if dataset == "desirelines":
        environment = project.removeprefix("desirelines-")
        prefix = f"projects/{project}/topics/"
        topics = tuple(topic.removeprefix(prefix) for topic in evidence.topics)
        if topics != (
            f"desirelines-activity-rows-{environment}",
            f"desirelines-activity-rows-guarded-{environment}",
        ):
            raise ValueError(
                "capture topics differ from the live environment's activity-row topics"
            )
    if read_bindings is None:
        if dataset == "desirelines":
            raise ValueError("the live dataset requires a sealed registry read")
        return None
    bindings = read_bindings()
    if any(owner not in bindings for _, owner in evidence.activity_owners):
        raise ValueError("captured owners differ from active registry bindings")
    return bindings


def verify_physical_copy(source: bigquery.Table, copy: bigquery.Table) -> None:
    constraints = copy.table_constraints
    key = constraints.primary_key if constraints is not None else None
    if (
        source.table_type != "TABLE"
        or copy.table_type != "TABLE"
        or source.schema != copy.schema
        or source.clustering_fields != copy.clustering_fields
        or key is None
        or key.columns != ["id"]
    ):
        raise ValueError(
            "the physical copy must preserve schema, clustering and the activity primary key"
        )


def verify(
    db: bigquery.Client,
    pubsub: PubSub,
    dataset: str,
    evidence: Evidence,
    *,
    read_bindings: Callable[[], frozenset[ActivityOwner]] | None = None,
) -> str:
    if db.project not in {"desirelines-dev", "desirelines-prod"}:
        raise ValueError("expected a Desirelines project")
    scratch = db.project == "desirelines-dev" and re.fullmatch(
        r"scratch_shadow_[0-9a-f]{12}", dataset
    )
    if dataset != "desirelines" and not scratch:
        raise ValueError("expected the Desirelines dataset or a disposable dev dataset")

    root = f"{db.project}.{dataset}"
    if not native_routes_frozen(pubsub, db.project, root):
        raise ValueError(
            "detach direct BigQuery subscriptions before checking the copy"
        )
    bindings = snapshot_bindings(db.project, dataset, evidence, read_bindings)

    source = db.get_table(f"{root}.activities_live", timeout=15)
    copy = db.get_table(f"{root}.activities_guarded", timeout=15)
    verify_physical_copy(source, copy)

    # The applied snapshot can lag the reported watermark. Require both read
    # modes to agree with the copy before accepting the ordering seed.
    sql = f"""
DECLARE applied_differences INT64;
SET @@max_staleness_override = INTERVAL {BASELINE_AGE_DAYS} DAY;
SET applied_differences = (
  SELECT COUNT(*)
  FROM `{root}.activities_live` AS s FULL JOIN `{root}.activities_guarded` AS c USING (id)
  WHERE TO_JSON_STRING(s) IS DISTINCT FROM TO_JSON_STRING(c)
);
SET @@max_staleness_override = INTERVAL 0 SECOND;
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
  (SELECT watermark FROM watermarks WHERE table_name = 'activities_live'
    AND watermark >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL {BASELINE_AGE_DAYS} DAY)) AS source_watermark,
  (SELECT watermark FROM watermarks WHERE table_name = 'activities_guarded') AS copy_watermark,
  (SELECT COUNT(*) - COUNT(DISTINCT id) FROM source_rows) AS invalid_source_keys,
  (SELECT COUNT(*) - COUNT(DISTINCT id) FROM copy_rows) AS invalid_copy_keys,
  (SELECT COUNT(*) - COUNT(DISTINCT id) FROM ordering) AS invalid_seed_keys,
  applied_differences AS applied_row_differences,
  (SELECT COUNT(*) FROM source_rows AS s FULL JOIN copy_rows AS c USING (id)
    WHERE s.body IS DISTINCT FROM c.body) AS row_differences,
  (SELECT COUNT(*) FROM expected AS e FULL JOIN ordering AS o USING (id)
    WHERE e.subject IS DISTINCT FROM o.subject OR e.seq IS DISTINCT FROM o.seq) AS seed_differences,
  (SELECT COUNT(*) FROM expected AS e LEFT JOIN copy_rows AS c USING (id)
    WHERE (e.op = 'DELETE' AND c.id IS NOT NULL)
       OR (e.op = 'UPSERT' AND c.subject IS DISTINCT FROM e.subject)) AS terminal_differences,
  (SELECT COUNT(*) FROM copy_rows c JOIN UNNEST(@captured) AS item
    ON c.id = CAST(JSON_VALUE(item, '$.id') AS INT64)
    WHERE c.subject IS DISTINCT FROM CAST(JSON_VALUE(item, '$.subject') AS INT64)
  ) AS captured_owner_differences
{binding_checks(root) if bindings is not None else ""}
"""  # noqa: S608
    params = [
        bigquery.ArrayQueryParameter(
            "seeds", "STRING", [json.dumps(asdict(seed)) for seed in evidence.seeds]
        ),
        bigquery.ArrayQueryParameter(
            "captured",
            "STRING",
            [
                json.dumps({"id": activity_id, "subject": owner.subject})
                for activity_id, owner in evidence.activity_owners
            ],
        ),
    ]
    if bindings is not None:
        params.append(
            bigquery.ArrayQueryParameter(
                "bindings",
                "STRING",
                [
                    json.dumps(asdict(owner))
                    for owner in sorted(bindings, key=lambda owner: owner.subject)
                ],
            )
        )
    job = db.query(
        sql,
        timeout=20,
        job_retry=None,
        job_config=bigquery.QueryJobConfig(
            use_query_cache=False,
            maximum_bytes_billed=MAX_BYTES_BILLED,
            labels={"purpose": "analytics-cutover-check"},
            query_parameters=params,
        ),
    )
    report = dict(next(iter(job.result(timeout=65, job_retry=None))).items())
    if report.pop("source_watermark") != evidence.native_apply_watermark:
        raise ValueError(
            f"native apply watermark differs from the reviewed baseline or is too old (job {job.job_id})"
        )
    if report.pop("copy_watermark") is not None:
        raise ValueError(f"the guarded copy already has CDC history (job {job.job_id})")
    if bindings is not None:
        report.update(report.pop("binding_checks"))
    failures = ", ".join(f"{key}={value}" for key, value in report.items() if value)
    if failures:
        raise ValueError(f"copy or seed mismatch (job {job.job_id}): {failures}")
    if read_bindings is not None and bindings != read_bindings():
        raise ValueError("registry bindings changed during the check")
    if not native_routes_frozen(pubsub, db.project, root):
        raise ValueError("a direct BigQuery subscription resumed during the check")
    return str(job.job_id)


def live_registry_reader(
    project: str, seal: object
) -> Callable[[], frozenset[ActivityOwner]]:
    if not isinstance(seal, str):
        raise TypeError("live evidence requires a sealed_control_update_time string")
    validate_generation(seal)
    if os.environ.get("FIRESTORE_EMULATOR_HOST"):
        raise ValueError("the live registry check requires Cloud Firestore")
    registry = firestore_v1.Client(project=project, database=REGISTRY_DATABASE)
    return partial(read_registry_bindings, registry, seal)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("evidence", type=Path)
    parser.add_argument("--environment", choices=("dev", "prod"), default="dev")
    parser.add_argument("--dataset", default="desirelines")
    args = parser.parse_args()
    try:
        raw = json.loads(args.evidence.read_text())
        evidence = read_evidence(raw, datetime.now(UTC))
        project = f"desirelines-{args.environment}"
        read_bindings = (
            live_registry_reader(project, raw.get("sealed_control_update_time"))
            if args.dataset == "desirelines"
            else None
        )
        with bigquery.Client(project=project, location="US") as db:
            job = verify(
                db, PubSub(), args.dataset, evidence, read_bindings=read_bindings
            )
    except (ActivityOwnershipError, ReplayError, TypeError, ValueError) as failure:
        raise SystemExit(f"Cutover blocked: {failure}") from None
    checks = f"copy and {len(evidence.seeds)} ordering seeds"
    if read_bindings is not None:
        checks += " and the connection seed"
    print(
        f"PASS: desirelines-{args.environment}.{args.dataset} {checks} match. "
        f"{evidence.pending} captured events remain pending. BigQuery job {job}."
    )


if __name__ == "__main__":
    main()
