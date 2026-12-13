#!/usr/bin/env python3
"""Generate the activity-row proto and live table schema from the BigQuery schema.

Input:   schemas/bigquery/activities_full.json
Outputs: schemas/proto/desirelines/bigquery/cdc/v1/bq_activity_rows.proto
         schemas/bigquery/activities_live.json
         schemas/bigquery/cdc_field_numbers.json

The dispatcher publishes the proto to a schema-bound Pub/Sub topic, and a
BigQuery subscription writes the rows to ``activities_live``. The just recipe
``proto-gen-backend`` runs this generator before invoking Pants. CI's
``verify-schemas`` re-runs it and diffs against the committed output.

Run: ``just generate-bq-proto``

**The generated proto is the live topic schema.** Any change to its text,
comments included, commits a new Pub/Sub schema revision on deploy. See
docs/runbooks/activity-row-schema-changes.md.

Type mapping (BQ → proto2):
    INTEGER   → int64
    FLOAT     → double  (BQ FLOAT is 64-bit; proto's `float` is 32-bit)
    STRING    → string
    BOOLEAN   → bool
    TIMESTAMP → string  (Pub/Sub maps a string to a TIMESTAMP column if it is a
                         valid BigQuery timestamp, which Strava's RFC 3339 is)
    JSON      → string  (JSON-encoded text)
    RECORD    → nested message (recursive)

Mode mapping (BQ → proto2):
    REPEATED     any  → ``repeated``
    primary key       → ``required``
    anything else     → ``optional``

A field with no ``mode`` is treated as NULLABLE, which is what BigQuery
does with the same input.
"""

from __future__ import annotations

from dataclasses import dataclass
import json
from pathlib import Path
import sys
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[2]
BQ_SCHEMA_PATH = REPO_ROOT / "schemas/bigquery/activities_full.json"
OUTPUT_PATH = (
    REPO_ROOT / "schemas/proto/desirelines/bigquery/cdc/v1/bq_activity_rows.proto"
)
PROTO_PACKAGE = "desirelines.bigquery.cdc.v1"
MESSAGE_NAME = "ActivityRow"
# The Pants target sets a matching `go_mod_address`. With one and not the other,
# Pants cannot tell which go_mod target owns the generated Go and every broad
# goal fails. See schemas/proto/BUILD.
GO_PACKAGE = "github.com/andy-esch/desirelines/packages/dispatcher/types/generated"


# Intentionally incomplete: only the BQ scalar types that activities_full.json
# actually uses are mapped. An unmapped type (BYTES, DATE, DATETIME, NUMERIC,
# BIGNUMERIC, GEOGRAPHY, …) is a fail-fast in _emit_field — add it here
# explicitly when a new type appears in the schema.
_BQ_TO_PROTO_SCALAR: dict[str, str] = {
    "INTEGER": "int64",
    "FLOAT": "double",
    "STRING": "string",
    "BOOLEAN": "bool",
    "TIMESTAMP": "string",
    "JSON": "string",  # JSON-encoded; see module docstring
}

# The CDC pseudocolumns, shaped like BQ columns so the normal field emitter
# handles them. They are not columns in activities_full.json — BigQuery
# consumes them as operation metadata rather than storing them — so they are
# appended here rather than added to the table schema.
#
# Their field numbers are pinned far above the column range, so the table can
# grow without ever reaching them.
_CDC_FIELD_NUMBER = "_proto_field_number"
_CDC_COLUMNS: list[dict[str, Any]] = [
    {
        "name": "_CHANGE_TYPE",
        "mode": "NULLABLE",
        "type": "STRING",
        "description": "CDC operation: UPSERT or DELETE",
        _CDC_FIELD_NUMBER: 998,
    },
    {
        "name": "_CHANGE_SEQUENCE_NUMBER",
        "mode": "NULLABLE",
        "type": "STRING",
        "description": "CDC ordering key; hex sections compared as unsigned numbers",
        _CDC_FIELD_NUMBER: 999,
    },
]

# Committed field-number assignments.
#
# Rows are published as binary against a Pub/Sub topic schema, where a field's
# NUMBER is its wire identity. Numbering by position would make appending a column
# safe but inserting or reordering one silently destructive: every following
# field shifts and in-flight messages decode into the wrong fields. Locking the assignments makes position irrelevant — a column can move
# anywhere in the BQ schema and keep its number.
#
# Regenerating updates this file: existing paths keep their number, new ones get
# the next free one in their message. Numbers are never reused.
FIELD_NUMBERS_PATH = REPO_ROOT / "schemas/bigquery/cdc_field_numbers.json"

# The destination table schema for the CDC path, derived from
# activities_full.json with every mode except the primary key relaxed.
#
# Two independent reasons, both discovered the hard way:
#
#   1. A CDC delete is addressed by primary key alone. Under use_table_schema
#      the subscription validates each message against the table, so any
#      REQUIRED column a delete cannot supply rejects the delete outright.
#   2. Under use_topic_schema Pub/Sub compares the two *schemas* statically,
#      before any message exists. Every field is `optional` in proto2, so a
#      REQUIRED column at any depth fails with INCOMPATIBLE_MODE — including
#      the primary key, and including nested fields, which reason (1) alone
#      would have left alone.
#
# Every column is relaxed EXCEPT the primary key, which BigQuery will not let
# go: relaxing it on an existing table fails with
#
#   "Key column id cannot be modified or removed.
#    column's mode changed: REQUIRED -> NULLABLE"
#
# (A table can be *created* with a nullable primary key, but not altered into
# one, and replacing this table is not worth it.) Compatibility is restored from
# the other side instead: the CDC proto labels the primary key `required`, so
# both schemas agree it is non-null. See _PRIMARY_KEY below.
#
# Generated rather than transformed in HCL: the nesting is three deep, HCL
# cannot recurse, and merge() would inject a null `fields` key onto scalars.
LIVE_SCHEMA_PATH = REPO_ROOT / "schemas/bigquery/activities_live.json"

# The primary key. Kept REQUIRED in the table because BigQuery will not relax a
# key column, and labelled `required` in the CDC proto so the two schemas match.
#
# proto2 `required` is normally worth avoiding — it cannot be removed later
# without breaking every consumer on the wire. It is right here: this is the CDC
# key, every message must carry it (an upsert and a delete alike), and the
# producer already refuses to build a row without one (bqrow.ErrNoActivityID).
# The label states an invariant that already holds rather than adding one.
_PRIMARY_KEY = "id"

# Numbers _locked_number must never hand to a column.
_PINNED_FIELD_NUMBERS: frozenset[int] = frozenset(
    col[_CDC_FIELD_NUMBER] for col in _CDC_COLUMNS
)


def _to_message_name(field_name: str) -> str:
    """snake_case → PascalCase for nested message types."""
    return "".join(part.capitalize() for part in field_name.split("_"))


@dataclass
class _Emit:
    """Mutable accumulator for the recursive emit step."""

    lines: list[str]
    # Locked `Message.field` → number assignments, mutated as new fields are
    # allocated.
    numbers: dict[str, int]
    indent: int = 0
    # Message nesting depth; 0 is the row message itself. Distinguishes the
    # top-level primary key from same-named `id` fields on nested records.
    depth: int = 0

    def write(self, line: str = "") -> None:
        if line:
            self.lines.append("  " * self.indent + line)
        else:
            self.lines.append("")


def _emit_message(
    schema: list[dict[str, Any]],
    name: str,
    out: _Emit,
) -> None:
    """Emit `message <name> { ... }` from a BQ field list.

    Recurses on RECORD types via `nested_type` definitions inside the
    parent message's scope.
    """
    out.write(f"message {name} {{")
    out.indent += 1

    # First pass: emit nested message types so they're in scope for fields.
    for col in schema:
        if col["type"] == "RECORD":
            nested_name = _to_message_name(col["name"])
            out.depth += 1
            _emit_message(col["fields"], nested_name, out)
            out.depth -= 1
            out.write()

    # Second pass: emit field declarations.
    for col in schema:
        number = col.get(_CDC_FIELD_NUMBER)
        if number is None:
            number = _locked_number(out.numbers, name, col["name"])
        _emit_field(col, number, out)

    out.indent -= 1
    out.write("}")


def _locked_number(numbers: dict[str, int], message: str, field: str) -> int:
    """Return this field's locked number, allocating one if it is new.

    Allocation is per-message and takes the next free number above whatever that
    message already uses, so a new column can never take a number an existing
    one has held. Numbers are never reused, so removing a column leaves a gap
    rather than handing its number to something else.
    """
    key = f"{message}.{field}"
    if key in numbers:
        return numbers[key]

    prefix = f"{message}."
    used = {n for k, n in numbers.items() if k.startswith(prefix)}
    candidate = 1
    while candidate in used or candidate in _PINNED_FIELD_NUMBERS:
        candidate += 1
    numbers[key] = candidate
    return candidate


def _emit_field(col: dict[str, Any], field_number: int, out: _Emit) -> None:
    """Emit a single proto field declaration with the appropriate label."""
    name = col["name"]
    # `mode` is optional in BigQuery's schema JSON and defaults to NULLABLE
    # there, so a field that omits it is well-formed input, not a bug — match
    # BQ rather than raising a bare KeyError. relax_schema reads it the same way.
    mode = col.get("mode", "NULLABLE")
    bq_type = col["type"]

    description = col.get("description", "").strip()
    if description:
        # Emit the description as a single comment line above the field.
        # Flatten any embedded line breaks: a multi-line BQ description would
        # otherwise spill its second line below the `//`, where protoc reads
        # it as an orphan token and fails with a misleading parse error.
        # splitlines() handles \n, \r\n, and \r uniformly without the
        # double-space a chained .replace() would leave on \r\n.
        flattened = " ".join(description.splitlines())
        out.write(f"// {flattened}")

    if bq_type == "RECORD":
        type_name = _to_message_name(name)
    else:
        try:
            type_name = _BQ_TO_PROTO_SCALAR[bq_type]
        except KeyError:
            raise RuntimeError(
                f"BQ type {bq_type!r} on field {name!r} has no proto mapping; "
                "add it to _BQ_TO_PROTO_SCALAR"
            ) from None

    # Proto2: every non-repeated field needs an explicit label. Everything but
    # the key is `optional`, even fields BQ declares REQUIRED, because a delete
    # carries only the key.
    if mode == "REPEATED":
        prefix = "repeated "
    elif out.depth == 0 and name == _PRIMARY_KEY:
        # Matches the table's REQUIRED key column, which BigQuery will not let
        # us relax. See _PRIMARY_KEY.
        prefix = "required "
    else:
        prefix = "optional "

    # Add a tag comment for TIMESTAMP/JSON so readers know the BQ semantics.
    #
    # Exactly ONE space before `//`: this file is generated, but it still lives
    # under schemas/proto, so `just format` runs `buf format -w` over it. buf
    # normalizes trailing comments to a single space, so emitting two would make
    # format and `--check` disagree — running `just format` would leave this file
    # dirty and fail `just verify-schemas` until it was regenerated. Keep the
    # generator's output byte-identical to buf's canonical form.
    suffix = ""
    if bq_type == "TIMESTAMP":
        suffix = (
            " // BQ TIMESTAMP — RFC 3339 string; "
            "Pub/Sub maps string to a TIMESTAMP column"
        )
    elif bq_type == "JSON":
        suffix = " // BQ JSON — JSON-encoded string"

    out.write(f"{prefix}{type_name} {name} = {field_number};{suffix}")


def relax_schema(fields: list[dict[str, Any]], depth: int = 0) -> list[dict[str, Any]]:
    """Return the schema with every REQUIRED mode relaxed to NULLABLE.

    The top-level primary key is the one exception — BigQuery refuses to relax a
    key column — and the CDC proto labels it `required` to match. REPEATED is
    left alone: it is a cardinality rather than a nullability, and proto
    `repeated` matches it.
    """
    relaxed: list[dict[str, Any]] = []
    for field in fields:
        copy = dict(field)
        is_primary_key = depth == 0 and copy["name"] == _PRIMARY_KEY
        if copy.get("mode") == "REQUIRED" and not is_primary_key:
            copy["mode"] = "NULLABLE"
        if copy.get("fields"):
            copy["fields"] = relax_schema(copy["fields"], depth + 1)
        relaxed.append(copy)
    return relaxed


def load_field_numbers() -> dict[str, int]:
    """Read the committed field-number lock, or start empty on first run.

    The shape is checked rather than trusted. This file is committed and
    editable by hand, and these numbers are wire identity — a bad entry that
    slipped through would surface as a mis-numbered field on a live topic
    rather than as a failed generation.
    """
    if not FIELD_NUMBERS_PATH.exists():
        return {}

    raw = json.loads(FIELD_NUMBERS_PATH.read_text())
    if not isinstance(raw, dict):
        raise TypeError(
            f"{FIELD_NUMBERS_PATH.name} must be a JSON object mapping "
            f"'Message.field' to a field number, got {type(raw).__name__}"
        )

    numbers: dict[str, int] = {}
    for key, value in raw.items():
        # bool is an int subclass, and `true` in the JSON would otherwise
        # silently become field number 1.
        if isinstance(value, bool) or not isinstance(value, int):
            raise TypeError(
                f"{FIELD_NUMBERS_PATH.name}: {key!r} maps to {value!r}; "
                "field numbers must be integers"
            )
        if value < 1:
            raise ValueError(
                f"{FIELD_NUMBERS_PATH.name}: {key!r} maps to {value}; "
                "field numbers start at 1"
            )
        numbers[str(key)] = value
    return numbers


def generate(
    bq_schema_path: Path = BQ_SCHEMA_PATH,
    numbers: dict[str, int] | None = None,
) -> str:
    """Produce the full `.proto` file content from the BQ JSON schema.

    ``numbers`` is the field-number lock. It is mutated in place as new fields
    are allocated so the caller can persist it.
    """
    # Appended, not merged into the table schema: BigQuery consumes these as
    # operation metadata rather than storing them as columns.
    schema = json.loads(bq_schema_path.read_text())["schema"] + _CDC_COLUMNS

    rel_input = bq_schema_path.relative_to(REPO_ROOT).as_posix()

    header = [
        "// Code generated by schemas/bigquery/generate_proto.py. DO NOT EDIT.",
        f"// Source: {rel_input}",
        "//",
        "// Mirrors the BigQuery `activities` table schema for the Pub/Sub",
        "// BigQuery subscription (use_topic_schema), plus the CDC",
        "// pseudocolumns. Timestamps are strings here, not micros: the",
        "// subscription accepts a string for a TIMESTAMP column, so the",
        "// producer forwards Strava's RFC 3339 values unchanged.",
        "//",
        "// Field numbering is sequential per-message; consumers match by name,",
        "// not number, so reordering is safe.",
        "//",
        "// Syntax is proto2 (NOT proto3) because Storage Write rejects",
        "// descriptors carrying the [proto3_optional=true] annotation that",
        "// proto3's `optional` keyword emits. Every non-repeated field is",
        "// labeled `optional`; BQ enforces REQUIRED at insert time.",
        "//",
        "// Regenerate: just generate-bq-proto    Verify in CI: just verify-schemas",
        "",
        'syntax = "proto2";',
        "",
        f"package {PROTO_PACKAGE};",
        "",
        "// Generates Go; the Pants target sets a matching `go_mod_address`.",
        f'option go_package = "{GO_PACKAGE}";',
        "",
    ]

    if numbers is None:
        numbers = load_field_numbers()
    out = _Emit(lines=header, numbers=numbers)
    _emit_message(schema, MESSAGE_NAME, out)

    # Trailing newline for POSIX hygiene.
    return "\n".join(out.lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    """Regenerate every output and write. With ``--check``, regenerate
    in-memory and exit non-zero if any output differs from its committed
    file. ``--check`` is the form `verify-schemas` calls in CI.
    """
    args = argv if argv is not None else sys.argv[1:]
    check_only = "--check" in args

    failed = False
    numbers = load_field_numbers()
    content = generate(numbers=numbers)
    rel_output = OUTPUT_PATH.relative_to(REPO_ROOT).as_posix()
    if check_only:
        existing = OUTPUT_PATH.read_text() if OUTPUT_PATH.exists() else ""
        if existing != content:
            print(
                f"FAIL: {rel_output} is out of sync with activities_full.json.\n"
                "   Run: just generate-bq-proto",
                file=sys.stderr,
            )
            failed = True
        else:
            print(f"OK: {rel_output} is in sync")
    else:
        OUTPUT_PATH.parent.mkdir(parents=True, exist_ok=True)
        OUTPUT_PATH.write_text(content)
        print(f"OK: generated {rel_output} ({len(content)} bytes)")

    live_schema = (
        json.dumps(
            {"schema": relax_schema(json.loads(BQ_SCHEMA_PATH.read_text())["schema"])},
            indent=2,
        )
        + "\n"
    )
    rel_live = LIVE_SCHEMA_PATH.relative_to(REPO_ROOT).as_posix()
    if check_only:
        existing = LIVE_SCHEMA_PATH.read_text() if LIVE_SCHEMA_PATH.exists() else ""
        if existing != live_schema:
            print(
                f"FAIL: {rel_live} is out of sync with activities_full.json.\n"
                "   Run: just generate-bq-proto",
                file=sys.stderr,
            )
            failed = True
        else:
            print(f"OK: {rel_live} is in sync")
    else:
        LIVE_SCHEMA_PATH.write_text(live_schema)
        print(f"OK: generated {rel_live} ({len(live_schema)} bytes)")

    if not check_only:
        FIELD_NUMBERS_PATH.write_text(
            json.dumps(dict(sorted(numbers.items())), indent=2) + "\n"
        )
    elif numbers != load_field_numbers():
        print(
            f"FAIL: {FIELD_NUMBERS_PATH.relative_to(REPO_ROOT).as_posix()} is out of sync.\n"
            "   Run: just generate-bq-proto",
            file=sys.stderr,
        )
        failed = True

    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
