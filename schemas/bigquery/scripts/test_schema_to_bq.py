"""Unit tests for the BQ schema printer.

Its output becomes a table definition, so a column's mode and nested fields have
to survive, and a mistyped command has to fail instead of printing something else.

Run via:
    cd schemas/bigquery/scripts && python3 -m pytest test_schema_to_bq.py
"""

import json

import pytest
from schema_to_bq import load_table_schema, main


@pytest.mark.parametrize("argv", [["activities"], ["activities", "--json"]])
def test_prints_the_schema_unchanged(argv, capsys):
    main(argv)
    printed = json.loads(capsys.readouterr().out)

    assert printed == load_table_schema("activities_full")["schema"]
    # The modes the old inline format dropped or could not hold.
    assert {"REQUIRED", "REPEATED"} <= {field.get("mode") for field in printed}


def test_flag_before_the_table_is_not_read_as_the_table(capsys):
    main(["--json", "activities"])
    assert json.loads(capsys.readouterr().out)


@pytest.mark.parametrize("argv", [[], ["--json"], ["activities", "--minimal"]])
def test_bad_usage_is_an_error(argv, capsys):
    with pytest.raises(SystemExit) as excinfo:
        main(argv)
    assert excinfo.value.code == 2
    captured = capsys.readouterr()
    assert captured.out == ""
    assert "usage:" in captured.err


def test_help_exits_cleanly(capsys):
    with pytest.raises(SystemExit) as excinfo:
        main(["--help"])
    assert excinfo.value.code == 0
    assert "table_name" in capsys.readouterr().out


def test_unknown_table_names_the_missing_file(capsys):
    with pytest.raises(SystemExit) as excinfo:
        main(["nope"])
    assert excinfo.value.code == 1
    assert "nope_full.json" in capsys.readouterr().err
