"""Regression tests for check-strava-sports.py exit-code contract.

Parsing and exit-code tests load the hyphenated script through importlib and stub
the fetch. CLI tests force an upstream fetch failure with an unreachable
``file://`` URL, so nothing here uses the network. ``--allow-fetch-failure`` must
downgrade outages only: a moved file, an unreadable response or a bad registry
means the check is broken, and has to fail even when the flag is set.

Run:
    python3 -m pytest scripts/ops/test_check_strava_sports.py
"""

from __future__ import annotations

from email.message import Message
from http.client import IncompleteRead
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
from types import ModuleType
from typing import Any
import urllib.error

import pytest

SCRIPT = Path(__file__).with_name("check-strava-sports.py")
# A well-formed but nonexistent file:// URL → urllib raises URLError, which is
# exactly the "upstream fetch failure" path, with no network dependency.
BAD_URL = "file:///nonexistent/desirelines/swagger.json"


def _script_module() -> ModuleType:
    spec = importlib.util.spec_from_file_location("check_strava_sports", SCRIPT)
    assert spec is not None
    assert spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_registry_reads_strava_mapping_and_omits_sentinel(tmp_path: Path) -> None:
    registry = {
        "version": "2.0",
        "sportCategories": {
            "cycling": {
                "mappings": {
                    "strava.sport_type": {
                        "types": ["Ride", "__unmapped_sport_type__"],
                        "excludedTypes": ["EBikeRide"],
                    }
                }
            }
        },
    }
    path = tmp_path / "registry.json"
    path.write_text(json.dumps(registry))
    assert _script_module().load_registry_types(path) == {"Ride", "EBikeRide"}


@pytest.mark.parametrize(
    "mapping",
    [
        {},
        {"strava.type": {"types": ["Ride"], "excludedTypes": []}},
        {"strava.sport_type": {"types": "Ride", "excludedTypes": []}},
        {"strava.sport_type": {"types": [], "excludedTypes": []}},
    ],
)
def test_malformed_registry_is_rejected(
    tmp_path: Path, mapping: dict[str, dict[str, list[str] | str]]
) -> None:
    path = tmp_path / "registry.json"
    path.write_text(
        json.dumps(
            {"version": "2.0", "sportCategories": {"cycling": {"mappings": mapping}}}
        )
    )
    with pytest.raises((ValueError, KeyError)):
        _script_module().load_registry_types(path)


@pytest.mark.parametrize("extra_args", [[], ["--allow-fetch-failure"]])
def test_cli_does_not_downgrade_local_registry_errors(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    extra_args: list[str],
) -> None:
    module = _script_module()
    monkeypatch.setattr(
        module,
        "fetch_swagger",
        lambda *_args: {"definitions": {"SportType": {"enum": ["Ride"]}}},
    )
    path = tmp_path / "registry.json"
    path.write_text('{"version":"2.0","sportCategories":{"cycling":{}}}')
    assert module.main(["--registry", str(path), *extra_args]) == 2
    assert "failed to read registry" in capsys.readouterr().err


@pytest.mark.parametrize(
    "document",
    [
        {"SportType": {"type": "string", "enum": ["Ride", "Sail"]}},
        {"definitions": {"SportType": {"enum": ["Ride", "Sail"]}}},
        {"components": {"schemas": {"SportType": {"enum": ["Ride", "Sail"]}}}},
    ],
    ids=["own-file", "swagger-2", "openapi-3"],
)
def test_enum_is_found_in_each_published_shape(document: dict[str, Any]) -> None:
    assert _script_module().extract_strava_sport_types(document) == {"Ride", "Sail"}


def _main_with_fetch(
    monkeypatch: pytest.MonkeyPatch, result: dict[str, Any] | Exception, *args: str
) -> int:
    """Run main() with the fetch stubbed."""
    module = _script_module()

    def fetch(*_args: object) -> dict[str, Any]:
        if isinstance(result, Exception):
            raise result
        return result

    monkeypatch.setattr(module, "fetch_swagger", fetch)
    exit_code: int = module.main(list(args))
    return exit_code


def _http_error(status: int) -> urllib.error.HTTPError:
    return urllib.error.HTTPError("https://example.test", status, "", Message(), None)


@pytest.mark.parametrize(
    ("enum", "args", "expected"),
    [
        (["Ride"], ["--strict"], 0),
        (["Ride", "NewSport"], [], 0),
        (["Ride", "NewSport"], ["--strict"], 1),
        (["Ride", "NewSport"], ["--strict", "--allow-fetch-failure"], 1),
    ],
)
def test_drift_fails_only_in_strict_mode(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    enum: list[str],
    args: list[str],
    expected: int,
) -> None:
    path = tmp_path / "registry.json"
    mappings = {"strava.sport_type": {"types": ["Ride"]}}
    path.write_text(
        json.dumps(
            {"version": "2.0", "sportCategories": {"cycling": {"mappings": mappings}}}
        )
    )
    document = {"SportType": {"enum": enum}}
    result = _main_with_fetch(monkeypatch, document, "--registry", str(path), *args)
    assert result == expected


@pytest.mark.parametrize("extra_args", [[], ["--allow-fetch-failure"]])
@pytest.mark.parametrize(
    "result",
    [
        {"swagger": "2.0", "paths": {}},
        {"SportType": {"enum": []}},
        _http_error(404),
        _http_error(403),
        json.JSONDecodeError("Expecting value", "<html>", 0),
        TypeError("swagger document is not a JSON object"),
    ],
    ids=["no-enum", "empty-enum", "404", "403", "not-json", "not-an-object"],
)
def test_broken_check_exits_2_even_with_allow_flag(
    monkeypatch: pytest.MonkeyPatch,
    result: dict[str, Any] | Exception,
    extra_args: list[str],
) -> None:
    assert _main_with_fetch(monkeypatch, result, "--strict", *extra_args) == 2


@pytest.mark.parametrize(
    "error",
    [
        _http_error(408),
        _http_error(429),
        _http_error(503),
        urllib.error.URLError("no route to host"),
        ConnectionResetError(),
        TimeoutError(),
        IncompleteRead(b""),
    ],
    ids=["408", "429", "503", "unreachable", "reset", "timeout", "cut-off"],
)
def test_outage_exits_0_only_with_allow_flag(
    monkeypatch: pytest.MonkeyPatch, error: Exception
) -> None:
    assert _main_with_fetch(monkeypatch, error, "--strict") == 2
    assert (
        _main_with_fetch(monkeypatch, error, "--strict", "--allow-fetch-failure") == 0
    )


def _run(*extra: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [
            sys.executable,
            str(SCRIPT),
            "--swagger-url",
            BAD_URL,
            "--timeout",
            "2",
            *extra,
        ],
        capture_output=True,
        text=True,
        check=False,  # tests assert on returncode; a non-zero exit is expected
    )


def test_fetch_failure_exits_2_by_default() -> None:
    result = _run()
    assert result.returncode == 2
    assert "failed to fetch Strava swagger" in result.stderr


def test_fetch_failure_exits_0_with_allow_flag() -> None:
    result = _run("--allow-fetch-failure")
    assert result.returncode == 0
    # Still reports the failure on stderr — it's downgraded, not silenced.
    assert "failed to fetch Strava swagger" in result.stderr


def test_allow_flag_does_not_mask_a_strict_run_signature() -> None:
    # --strict alongside --allow-fetch-failure is the intended CI invocation;
    # a fetch failure must still exit 0 (drift, not outage, is what --strict guards).
    result = _run("--strict", "--allow-fetch-failure")
    assert result.returncode == 0
