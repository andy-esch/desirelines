"""Write batches and purge exact connections in guarded BigQuery analytics."""

import base64
from collections.abc import Callable, Sequence
import json
import re
from typing import Any

# The BigQuery client supplies google-api-core transitively.
from google.api_core.exceptions import RetryError  # pants: no-infer-dep
from google.cloud import bigquery
from google.protobuf import json_format

from stravapipe.adapters.firestore.activity_connection import validate_generation
from stravapipe.domain.ownership import ActivityOwner
from stravapipe.types.generated.bq_activity_rows_pb2 import ActivityRow

PROJECTS = {"dev": "desirelines-dev", "prod": "desirelines-prod"}
DATASET = "desirelines"
ACTIVITY_TABLE = "activities_guarded"
GUARDED_TABLE_NAMES = (
    ACTIVITY_TABLE,
    "activities_guarded_connections",
    "activities_guarded_order",
)
SEQUENCE = re.compile(r"[0-9A-F]{16}/[0-9A-F]{16}")
# Without a retry timeout, the client library retries a failing or hanging
# BigQuery for up to 10 minutes per call, whatever ``timeout`` says.
SUBMIT_SECONDS = 20
RESULT_SECONDS = 65
# Google can recover a deleted row for up to 14 more days (time travel, then
# fail-safe), so the last copy is gone within Strava's 30-day deletion limit.
CLOSED_CONNECTION_DAYS = 14
QueryParameters = tuple[
    bigquery.ArrayQueryParameter | bigquery.ScalarQueryParameter, ...
]


def _guarded_tables(
    project: str, environment: str, scratch_suffix: str | None
) -> tuple[str, str, str, str]:
    expected_project = PROJECTS.get(environment)
    if expected_project is None or expected_project != project:
        raise ValueError("BigQuery project does not match the guarded analytics target")
    if scratch_suffix is None:
        dataset = f"{project}.{DATASET}"
        activity, connections, order = GUARDED_TABLE_NAMES
    else:
        if environment != "dev" or not re.fullmatch(r"[0-9a-f]{12}", scratch_suffix):
            raise ValueError("scratch mode requires a disposable dev suffix")
        dataset = f"{project}.scratch_shadow_{scratch_suffix}"
        activity, connections, order = (
            "activities_live",
            "connections",
            "activity_order",
        )
    return (
        dataset,
        f"`{dataset}.{activity}`",
        f"`{dataset}.{connections}`",
        f"`{dataset}.{order}`",
    )


def _query(
    db: bigquery.Client, sql: str, params: QueryParameters, *, purpose: str
) -> bigquery.QueryJob:
    job = db.query(
        sql,
        retry=bigquery.DEFAULT_RETRY.with_timeout(SUBMIT_SECONDS),
        job_retry=None,
        timeout=SUBMIT_SECONDS,
        job_config=bigquery.QueryJobConfig(
            maximum_bytes_billed=256 * 1024**2,
            query_parameters=list(params),
            labels={"purpose": purpose},
        ),
    )
    try:
        job.result(
            retry=bigquery.DEFAULT_RETRY.with_timeout(RESULT_SECONDS),
            timeout=RESULT_SECONDS,
            job_retry=None,
        )
    except (TimeoutError, RetryError) as error:
        error.add_note(f"BigQuery job {job.job_id} may still be running.")
        raise
    return job


def purge_guarded_connection(
    db: bigquery.Client,
    owner: ActivityOwner,
    *,
    environment: str,
    scratch_suffix: str | None = None,
) -> bigquery.QueryJob:
    """Close a connection and purge its rows with the writer's fence.

    The caller verifies revocation and holds reconnect through cleanup.
    """
    _, activity, connections, order = _guarded_tables(
        db.project, environment, scratch_suffix
    )
    generation = owner.generation
    if generation is None:
        raise ValueError("guarded purge requires a connection generation")
    validate_generation(generation)
    return _query(
        db,
        f"""
BEGIN TRANSACTION;
ASSERT (
  SELECT COUNT(*) = 1 AND COUNTIF(uid = @uid AND generation = @generation) = 1
  FROM {connections} WHERE provider = 'strava' AND subject = @subject
) AS 'guarded purge requires one exact connection';

-- Touch the binding even on retry to serialize against writes and reconnect.
-- A retry keeps the first closing time. A reopened binding gets a new one.
UPDATE {connections} SET active = FALSE, revision = revision + 1,
  closed_at = IF(active, CURRENT_TIMESTAMP(), closed_at)
WHERE provider = 'strava' AND subject = @subject AND uid = @uid AND generation = @generation;
DELETE FROM {activity} WHERE athlete.id = @subject;
DELETE FROM {order} WHERE subject = @subject;
COMMIT TRANSACTION;
""",  # noqa: S608 -- fixed guarded table names and bound owner values
        (
            bigquery.ScalarQueryParameter("subject", "INT64", int(owner.subject)),
            bigquery.ScalarQueryParameter("uid", "STRING", owner.uid),
            bigquery.ScalarQueryParameter("generation", "STRING", generation),
        ),
        purpose="guarded-analytics-purge",
    )


def decode(message: dict[str, Any]) -> dict[str, Any]:
    attrs = message.get("attributes", {})
    if (attrs.get("activity_owner_version"), attrs.get("activity_owner_provider")) != (
        "1",
        "strava",
    ):
        raise ValueError("unsupported activity ownership envelope")
    uid = attrs["activity_owner_uid"]
    subject = attrs["activity_owner_subject"]
    generation = attrs["activity_owner_generation"]
    owner = ActivityOwner(uid, subject, generation)
    validate_generation(generation)

    row = json_format.MessageToDict(
        ActivityRow.FromString(base64.b64decode(message["data"], validate=True)),
        preserving_proto_field_name=True,
    )
    operation = row.pop("_CHANGE_TYPE")
    sequence = row.pop("_CHANGE_SEQUENCE_NUMBER")
    if not SEQUENCE.fullmatch(sequence):
        raise ValueError("invalid activity change sequence")
    activity_id = int(row["id"])
    if operation == "UPSERT":
        owner.validate_activity(activity_id, int(row.get("athlete", {}).get("id", 0)))
    elif operation == "DELETE" and row.keys() == {"id"}:
        owner.validate_id(activity_id)
    else:
        raise ValueError("expected a full UPSERT or a key-only DELETE")
    return {
        "id": row["id"],
        "uid": uid,
        "subject": subject,
        "generation": generation,
        "op": operation,
        "seq": sequence,
        "message_id": message["messageId"],
        "row": row,
    }


def _validate_schema(schema: Sequence[bigquery.SchemaField]) -> None:
    pending = [(schema, ActivityRow.DESCRIPTOR)]
    while pending:
        fields, descriptor = pending.pop()
        for field in fields:
            wire = descriptor.fields_by_name.get(field.name)
            if (
                wire is None
                or wire.is_repeated != (field.mode == "REPEATED")
                or (wire.message_type is not None) != (field.field_type == "RECORD")
            ):
                raise ValueError(
                    f"ActivityRow cannot project guarded table field {field.name}"
                )
            if wire.message_type is not None:
                pending.append((field.fields, wire.message_type))


def project(field: bigquery.SchemaField, node: str, depth: int = 0) -> str:
    if not re.fullmatch(r"[A-Za-z_][A-Za-z_0-9]*", field.name):
        raise ValueError("Unsupported guarded table field name")
    if field.mode == "REPEATED":
        item = f"item{depth}"
        offset = f"offset{depth}"
        scalar = bigquery.SchemaField(field.name, field.field_type, fields=field.fields)
        return (
            f"ARRAY(SELECT {project(scalar, item, depth + 1)} "  # noqa: S608 -- validated schema
            f"FROM UNNEST(JSON_QUERY_ARRAY({node})) {item} "
            f"WITH OFFSET {offset} ORDER BY {offset})"
        )
    if field.field_type == "RECORD":
        members = []
        for member in field.fields:
            expr = project(member, f"JSON_QUERY({node}, '$.{member.name}')", depth + 1)
            members.append(f"{expr} AS `{member.name}`")
        return f"IF(JSON_TYPE({node}) = 'object', STRUCT({', '.join(members)}), NULL)"
    if field.field_type == "JSON":
        return f"PARSE_JSON(JSON_VALUE({node}))"
    kind = {"INTEGER": "INT64", "FLOAT": "FLOAT64", "BOOLEAN": "BOOL"}.get(
        field.field_type, field.field_type
    )
    return f"CAST(JSON_VALUE({node}) AS {kind})"


class GuardedWriter:
    def __init__(
        self,
        db: bigquery.Client,
        acknowledge: Callable[[str, list[str]], None],
        schema: list[bigquery.SchemaField],
        *,
        environment: str = "dev",
        scratch_suffix: str | None = None,
    ) -> None:
        self.dataset, self.activity, self.connections, self.order = _guarded_tables(
            db.project, environment, scratch_suffix
        )
        _validate_schema(schema)
        self.db = db
        self.acknowledge = acknowledge
        self.scratch_suffix = scratch_suffix
        if scratch_suffix is None:
            subscription = f"desirelines-activity-rows-guarded-writer-{environment}"
        else:
            subscription = f"scratch-shadow-{scratch_suffix}"
        self.subscription = f"projects/{db.project}/subscriptions/{subscription}"

        columns = [f"`{field.name}`" for field in schema]
        projection = ", ".join(
            f"{project(field, f"JSON_QUERY(i.row_json, '$.{field.name}')")} AS `{field.name}`"
            for field in schema
        )
        assignments = ", ".join(
            f"{col} = s.snapshot.{col}" for col in columns if col != "`id`"
        )
        values = ", ".join(f"s.snapshot.{col}" for col in columns)
        # Table names are fixed and the projection validates each schema field.
        self.write_sql = f"""
BEGIN TRANSACTION;
CREATE TEMP TABLE incoming AS SELECT
  CAST(JSON_VALUE(p, '$.id') AS INT64) AS id,
  CAST(JSON_VALUE(p, '$.subject') AS INT64) AS subject,
  JSON_VALUE(p, '$.uid') AS uid, JSON_VALUE(p, '$.generation') AS generation,
  JSON_VALUE(p, '$.seq') AS seq, JSON_VALUE(p, '$.op') AS op,
  JSON_VALUE(p, '$.message_id') AS message_id, PARSE_JSON(JSON_QUERY(p, '$.row')) AS row_json
FROM UNNEST(@batch) AS p;

-- Preserve deliveries for unknown owners, ambiguous bindings or unseeded generations.
-- Strip Z so canonical UTC timestamps sort by time, including fractional seconds.
ASSERT NOT EXISTS (
  SELECT 1 FROM (SELECT DISTINCT subject, uid, generation FROM incoming) i
  LEFT JOIN {self.connections} g ON g.provider = 'strava' AND g.subject = i.subject
  GROUP BY i.subject, i.uid, i.generation
  HAVING COUNT(g.subject) != 1 OR COUNTIF(
    g.uid = i.uid AND RTRIM(g.generation, 'Z') >= RTRIM(i.generation, 'Z')
  ) != 1
) AS 'each delivery needs a unique current or newer connection';

-- Mutate the same table as purge to serialize the binding check with the write.
UPDATE {self.connections} g SET revision = revision + 1
WHERE provider = 'strava' AND active AND EXISTS (
  SELECT 1 FROM incoming i WHERE i.subject = g.subject AND i.uid = g.uid AND i.generation = g.generation
);
CREATE TEMP TABLE candidates AS
SELECT i.*,
  COUNT(DISTINCT i.subject) OVER (PARTITION BY i.id) > 1
    OR (v.subject IS NOT NULL AND v.subject != i.subject) AS owner_conflict
FROM incoming i JOIN {self.connections} g
  ON g.provider = 'strava' AND g.active AND i.subject = g.subject
  AND i.uid = g.uid AND i.generation = g.generation
LEFT JOIN {self.order} v ON v.id = i.id
WHERE v.id IS NULL OR v.subject != i.subject OR i.seq > v.seq
QUALIFY ROW_NUMBER() OVER (PARTITION BY i.id ORDER BY i.seq DESC, i.message_id) = 1;

IF EXISTS (SELECT 1 FROM candidates) THEN
  ASSERT NOT EXISTS (
    SELECT 1 FROM candidates c LEFT JOIN {self.activity} t ON c.id = t.id
    WHERE c.owner_conflict OR (t.id IS NOT NULL AND t.athlete.id IS DISTINCT FROM c.subject)
  ) AS 'activity ID belongs to another owner';
  MERGE {self.activity} t USING (
    SELECT id, op, STRUCT({projection}) AS snapshot FROM candidates i
  ) s ON t.id = s.id
  WHEN MATCHED AND s.op = 'DELETE' THEN DELETE
  WHEN MATCHED THEN UPDATE SET {assignments}
  WHEN NOT MATCHED AND s.op = 'UPSERT' THEN INSERT ({", ".join(columns)}) VALUES ({values});
  MERGE {self.order} v USING candidates c ON v.id = c.id
  WHEN MATCHED THEN UPDATE SET seq = c.seq
  WHEN NOT MATCHED THEN INSERT (id, subject, seq) VALUES (c.id, c.subject, c.seq);
END IF;
COMMIT TRANSACTION;
"""  # noqa: S608

    def query(
        self,
        sql: str,
        params: QueryParameters = (),
    ) -> bigquery.QueryJob:
        return _query(self.db, sql, params, purpose="guarded-analytics-writer")

    def delete_expired_connections(self) -> int:
        """Delete bindings closed more than ``CLOSED_CONNECTION_DAYS`` ago.

        A row that arrives later is held rather than written, because no
        connection matches it.
        """
        job = self.query(
            f"DELETE FROM {self.connections} WHERE NOT active "  # noqa: S608 -- fixed table name
            "AND closed_at < TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL @days DAY)",
            (bigquery.ScalarQueryParameter("days", "INT64", CLOSED_CONNECTION_DAYS),),
        )
        return job.num_dml_affected_rows or 0

    def commit_batch(self, received: list[dict[str, Any]]) -> bigquery.QueryJob:
        batch = [json.dumps(decode(item["message"])) for item in received]
        return self.query(
            self.write_sql, (bigquery.ArrayQueryParameter("batch", "STRING", batch),)
        )

    def run_batch(self, received: list[dict[str, Any]]) -> bigquery.QueryJob | None:
        if not received:
            return None
        ack_ids = [item["ackId"] for item in received]
        if any(not isinstance(ack_id, str) or not ack_id for ack_id in ack_ids):
            raise ValueError("Guarded delivery is missing an acknowledgement ID")
        job = self.commit_batch(received)
        try:
            self.acknowledge(self.subscription, ack_ids)
        except Exception as error:
            error.add_note(
                f"BigQuery job {job.job_id} committed before acknowledgement failed."
            )
            raise
        return job
