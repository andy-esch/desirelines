"""Run connect.sh with stub gcloud and psql; never contact a database."""

import json
import os
from pathlib import Path
import pty
import subprocess
import sys

import pytest

_CONNECT = Path(__file__).with_name("connect.sh")
_TARGET = "h-pooler.example:5432/db"
_BATCH = ["--set", "ON_ERROR_STOP=1", "--single-transaction", "--file", "-"]


def _connect(
    tmp_path: Path,
    *args: str,
    dsn: str = "postgresql://deletion:s3cret-canary@h-pooler.example/db?sslmode=verify-full",
    login: str = "deletion",
    stdin: int = subprocess.DEVNULL,
) -> tuple[subprocess.CompletedProcess[str], list[str] | None]:
    """Return the script's result and the arguments psql received, if it ran."""
    calls = tmp_path / "psql.json"
    stubs = {
        "gcloud": '#!/bin/sh\ncase "$*" in *secrets*) printf "%s\\n" "$TEST_DSN" ;; esac\n',
        "psql": (
            f"#!{sys.executable}\n"
            "import json, os, sys\n"
            "open(os.environ['TEST_CALLS'], 'w').write(json.dumps(sys.argv[1:]))\n"
            "print(os.environ['TEST_LOGIN'])\n"
        ),
    }
    for name, content in stubs.items():
        stub = tmp_path / name
        stub.write_text(content)
        stub.chmod(0o755)
    result = subprocess.run(
        ["/bin/bash", str(_CONNECT), "dev", *args],
        env=os.environ
        | {
            "PATH": f"{tmp_path}:{os.defpath}",
            "TEST_DSN": dsn,
            "TEST_CALLS": str(calls),
            "TEST_LOGIN": login,
        },
        stdin=stdin,
        capture_output=True,
        text=True,
        check=False,
    )
    assert "s3cret-canary" not in result.stdout + result.stderr
    return result, json.loads(calls.read_text()) if calls.exists() else None


def test_redirected_sql_runs_as_one_transaction_that_stops_on_error(
    tmp_path: Path,
) -> None:
    result, psql = _connect(tmp_path, "--admin")

    assert result.returncode == 0, result.stdout + result.stderr
    assert psql is not None
    assert psql[-len(_BATCH) :] == _BATCH


def test_terminal_session_stays_interactive(tmp_path: Path) -> None:
    controller, terminal = pty.openpty()
    try:
        result, psql = _connect(tmp_path, "--admin", stdin=terminal)
    finally:
        os.close(terminal)
        os.close(controller)

    assert result.returncode == 0, result.stdout + result.stderr
    assert psql == [
        "postgresql://h-pooler.example/db?sslmode=verify-full",
        "--username",
        "deletion",
    ]


def test_verify_accepts_the_reviewed_target_and_login(tmp_path: Path) -> None:
    result, _ = _connect(tmp_path, "--deletion", "--verify", _TARGET)

    assert result.returncode == 0, result.stdout + result.stderr
    assert f"logs in as deletion on {_TARGET}" in result.stdout


@pytest.mark.parametrize(
    ("url", "reason"),
    [
        ("other-pooler.example/db", "does not point at"),
        ("h-pooler.example/other", "does not point at"),
        ("h-pooler.example:6543/db", "does not point at"),
        ("h-pooler.example/db?host=other", "overrides its target"),
        (
            "h-pooler.example/db?sslmode=verify-full&hostaddr=192.0.2.1",
            "overrides its target",
        ),
        ("h-pooler.example,other/db", "unsupported target form"),
    ],
)
def test_verify_refuses_another_target_before_connecting(
    tmp_path: Path, url: str, reason: str
) -> None:
    result, psql = _connect(
        tmp_path,
        "--deletion",
        "--verify",
        _TARGET,
        dsn=f"postgresql://deletion:s3cret-canary@{url}",
    )

    assert result.returncode == 1
    assert reason in result.stdout
    assert psql is None


def test_verify_refuses_another_login(tmp_path: Path) -> None:
    result, _ = _connect(tmp_path, "--deletion", "--verify", _TARGET, login="writer")

    assert result.returncode == 1
    assert "logs in as 'writer', expected 'deletion'" in result.stdout


@pytest.mark.parametrize("extra", [["--verify"], ["--check", _TARGET]])
def test_incomplete_or_unknown_options_never_connect(
    tmp_path: Path, extra: list[str]
) -> None:
    result, psql = _connect(tmp_path, "--deletion", *extra)

    assert result.returncode == 1
    assert psql is None
