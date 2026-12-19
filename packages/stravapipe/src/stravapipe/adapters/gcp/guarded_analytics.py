"""Commit and acknowledge a batch against the guarded analytics tables."""

import base64
from collections.abc import Callable, Sequence
import json
import re
from typing import Any

from google.cloud import bigquery
from google.protobuf import json_format

from stravapipe.adapters.firestore.activity_connection import validate_generation
from stravapipe.domain.ownership import ActivityOwner
from stravapipe.types.generated.bq_activity_rows_pb2 import ActivityRow

PROJECTS = {"dev": "desirelines-dev", "prod": "desirelines-prod"}
DATASET = "desirelines"
ACTIVITY_TABLE = "activities_guarded"
SEQUENCE = re.compile(r"[0-9A-F]{16}/[0-9A-F]{16}")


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
        project_id = PROJECTS.get(environment)
        if project_id is None or db.project != project_id:
            raise ValueError(
                "BigQuery project does not match the guarded writer target"
            )
        if scratch_suffix is not None and (
            environment != "dev" or not re.fullmatch(r"[0-9a-f]{12}", scratch_suffix)
        ):
            raise ValueError("scratch mode requires a disposable dev suffix")

        _validate_schema(schema)
        self.db = db
        self.acknowledge = acknowledge
        if scratch_suffix is None:
            self.dataset = f"{project_id}.{DATASET}"
            subscription = f"desirelines-activity-rows-guarded-writer-{environment}"
            activity, connections, order = (
                ACTIVITY_TABLE,
                "activities_guarded_connections",
                "activities_guarded_order",
            )
        else:
            self.dataset = f"{project_id}.scratch_shadow_{scratch_suffix}"
            subscription = f"scratch-shadow-{scratch_suffix}"
            activity, connections, order = (
                "activities_live",
                "connections",
                "activity_order",
            )
        self.subscription = f"projects/{project_id}/subscriptions/{subscription}"
        self.activity = f"`{self.dataset}.{activity}`"
        self.connections = f"`{self.dataset}.{connections}`"
        self.order = f"`{self.dataset}.{order}`"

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
        params: tuple[
            bigquery.ArrayQueryParameter | bigquery.ScalarQueryParameter, ...
        ] = (),
    ) -> bigquery.QueryJob:
        job = self.db.query(
            sql,
            job_retry=None,
            timeout=20,
            job_config=bigquery.QueryJobConfig(
                maximum_bytes_billed=256 * 1024**2,
                query_parameters=list(params),
                labels={"purpose": "guarded-analytics-writer"},
            ),
        )
        try:
            job.result(timeout=65, job_retry=None)
        except TimeoutError as error:
            error.add_note(f"BigQuery job {job.job_id} may still be running.")
            raise
        return job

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
