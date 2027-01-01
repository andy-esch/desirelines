#!/usr/bin/env python
"""
Print a BigQuery table's schema as the JSON array `bq mk` takes.

`bq mk` also accepts an inline `name:type,...` schema. This script doesn't emit
one: that format cannot state a mode, so a REQUIRED column silently becomes
NULLABLE, and it cannot express RECORD or REPEATED columns at all.

Usage:
    uv run schemas/bigquery/scripts/schema_to_bq.py activities > schema.json
    bq mk --table --schema=schema.json <dataset>.<table>
"""

import argparse
from collections.abc import Sequence
import json
from pathlib import Path
import sys
from typing import Any


def load_table_schema(table_name: str) -> dict[str, Any]:
    """Load table schema from JSON file."""
    # Navigate from schemas/bigquery/scripts/ to schemas/bigquery/
    schema_file = Path(__file__).parent.parent / f"{table_name}.json"

    if not schema_file.exists():
        raise FileNotFoundError(f"Schema file not found: {schema_file}")

    with schema_file.open() as f:
        data: dict[str, Any] = json.load(f)
    return data


def main(argv: Sequence[str] | None = None) -> None:
    parser = argparse.ArgumentParser(
        description="Print a BigQuery table's schema as the JSON array `bq mk` takes."
    )
    parser.add_argument(
        "table_name", help="table whose <table_name>_full.json to print"
    )
    parser.add_argument(
        "--json",
        action="store_true",
        help="accepted for existing commands; JSON is the only format",
    )
    args = parser.parse_args(argv)

    try:
        schema_data = load_table_schema(f"{args.table_name}_full")
        print(json.dumps(schema_data["schema"], indent=2))
    except FileNotFoundError as e:
        print(f"Error: {e}", file=sys.stderr)
        sys.exit(1)
    except Exception as e:
        print(f"Error processing schema: {e}", file=sys.stderr)
        sys.exit(1)


if __name__ == "__main__":
    main()
