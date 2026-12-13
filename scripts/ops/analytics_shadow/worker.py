"""Commit and acknowledge a batch against guarded dev tables."""

import base64
import json
from pathlib import Path
import re
from typing import Any

from google.cloud import bigquery
from google.protobuf import (
    descriptor_pb2,
    descriptor_pool,
    json_format,
    message_factory,
)
from google.protobuf.message import Message
from ops.dlq_replay import PubSub

from stravapipe.adapters.firestore.activity_connection import validate_generation
from stravapipe.domain.ownership import ActivityOwner

PROJECT = "desirelines-dev"
LABELS = {"purpose": "synthetic-shadow-writer"}
SEQUENCE = re.compile(r"[0-9A-F]{16}/[0-9A-F]{16}")


def row_message(descriptor: Path) -> type[Message]:
    files = descriptor_pb2.FileDescriptorSet.FromString(descriptor.read_bytes())
    pool = descriptor_pool.DescriptorPool()
    for file in files.file:
        pool.Add(file)
    return message_factory.GetMessageClass(
        pool.FindMessageTypeByName("desirelines.bigquery.cdc.v1.ActivityRow")
    )


def decode(message: dict[str, Any], row_type: type[Message]) -> dict[str, Any]:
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
        row_type.FromString(base64.b64decode(message["data"], validate=True)),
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


def project(field: bigquery.SchemaField, node: str, depth: int = 0) -> str:
    if field.mode == "REPEATED":
        item = f"item{depth}"
        offset = f"offset{depth}"
        scalar = bigquery.SchemaField(field.name, field.field_type, fields=field.fields)
        return (
            f"ARRAY(SELECT {project(scalar, item, depth + 1)} "  # noqa: S608 -- checked-in schema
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


class ShadowWriter:
    def __init__(
        self,
        db: bigquery.Client,
        pubsub: PubSub,
        schema: list[bigquery.SchemaField],
        row_type: type[Message],
        *,
        scratch_suffix: str | None,
    ) -> None:
        if db.project != PROJECT:
            raise ValueError("expected a dev shadow writer")
        self.db = db
        self.pubsub = pubsub
        self.row_type = row_type
        if scratch_suffix is None:
            self.dataset = f"{PROJECT}.desirelines"
            subscription = "desirelines-activity-rows-guarded-writer-dev"
            activity, connections, order = (
                "activities_guarded",
                "activities_guarded_connections",
                "activities_guarded_order",
            )
        else:
            if not re.fullmatch(r"[0-9a-f]{12}", scratch_suffix):
                raise ValueError("expected a scratch dev suffix")
            self.dataset = f"{PROJECT}.scratch_shadow_{scratch_suffix}"
            subscription = f"scratch-shadow-{scratch_suffix}"
            activity, connections, order = (
                "activities_live",
                "connections",
                "activity_order",
            )
        self.subscription = f"projects/{PROJECT}/subscriptions/{subscription}"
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
        # SQL interpolates only generated table names and the checked-in schema.
        self.write_sql = f"""
BEGIN TRANSACTION;
CREATE TEMP TABLE incoming AS SELECT
  CAST(JSON_VALUE(p, '$.id') AS INT64) AS id,
  CAST(JSON_VALUE(p, '$.subject') AS INT64) AS subject,
  JSON_VALUE(p, '$.uid') AS uid, JSON_VALUE(p, '$.generation') AS generation,
  JSON_VALUE(p, '$.seq') AS seq, JSON_VALUE(p, '$.op') AS op,
  JSON_VALUE(p, '$.message_id') AS message_id, PARSE_JSON(JSON_QUERY(p, '$.row')) AS row_json
FROM UNNEST(@batch) AS p;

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
                labels=LABELS,
            ),
        )
        try:
            job.result(timeout=65, job_retry=None)
        except TimeoutError as error:
            error.add_note(f"BigQuery job {job.job_id} may still be running.")
            raise
        return job

    def commit_batch(self, received: list[dict[str, Any]]) -> bigquery.QueryJob:
        batch = [
            json.dumps(decode(item["message"], self.row_type)) for item in received
        ]
        return self.query(
            self.write_sql, (bigquery.ArrayQueryParameter("batch", "STRING", batch),)
        )

    def run_batch(self, received: list[dict[str, Any]]) -> bigquery.QueryJob | None:
        if not received:
            return None
        ack_ids = [item["ackId"] for item in received]
        job = self.commit_batch(received)
        self.pubsub.ack(self.subscription, ack_ids)
        return job

    def purge(self, owner: ActivityOwner) -> bigquery.QueryJob:
        return self.query(
            f"""
BEGIN TRANSACTION;
UPDATE {self.connections} SET active = FALSE, revision = revision + 1
WHERE provider = 'strava' AND subject = @subject AND uid = @uid AND generation = @generation;
ASSERT @@row_count = 1 AS 'purge requires the exact connection';
DELETE FROM {self.activity} WHERE athlete.id = @subject;
DELETE FROM {self.order} WHERE subject = @subject;
COMMIT TRANSACTION;
""",  # noqa: S608
            (
                bigquery.ScalarQueryParameter("subject", "INT64", int(owner.subject)),
                bigquery.ScalarQueryParameter("uid", "STRING", owner.uid),
                bigquery.ScalarQueryParameter("generation", "STRING", owner.generation),
            ),
        )
