"""Tests for check-strava-sports.py, mainly its exit codes.

The network is stubbed at ``urlopen``. ``--allow-fetch-failure`` must excuse
outages only: a moved file, an unreadable response or a bad registry means the
check is broken, and has to fail even when the flag is set.
"""

from __future__ import annotations

from email.message import Message
from http.client import IncompleteRead
import importlib.util
import io
import json
from pathlib import Path
from typing import Any
import urllib.error
import urllib.request

import pytest

SCRIPT = Path(__file__).with_name("check-strava-sports.py")
_spec = importlib.util.spec_from_file_location("check_strava_sports", SCRIPT)
assert _spec is not None
assert _spec.loader is not None
css = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(css)


def _registry(tmp_path: Path, mappings: dict[str, Any]) -> Path:
    path = tmp_path / "registry.json"
    categories = {"cycling": {"mappings": mappings}}
    path.write_text(json.dumps({"version": "2.0", "sportCategories": categories}))
    return path


def _run(
    monkeypatch: pytest.MonkeyPatch, response: bytes | Exception, *args: str
) -> int:
    """Run the check against a stubbed Strava response."""

    def urlopen(*_args: object, **_kwargs: object) -> io.BytesIO:
        if isinstance(response, Exception):
            raise response
        return io.BytesIO(response)

    monkeypatch.setattr(urllib.request, "urlopen", urlopen)
    exit_code: int = css.main(list(args))
    return exit_code


def _http_error(status: int) -> urllib.error.HTTPError:
    return urllib.error.HTTPError("https://example.test", status, "", Message(), None)


def test_registry_reads_strava_mapping_and_omits_sentinel(tmp_path: Path) -> None:
    mapping = {
        "types": ["Ride", "__unmapped_sport_type__"],
        "excludedTypes": ["EBikeRide"],
    }
    path = _registry(tmp_path, {"strava.sport_type": mapping})
    assert css.load_registry_types(path) == {"Ride", "EBikeRide"}


@pytest.mark.parametrize(
    "mappings",
    [
        {},
        {"strava.type": {"types": ["Ride"], "excludedTypes": []}},
        {"strava.sport_type": {"types": "Ride", "excludedTypes": []}},
        {"strava.sport_type": {"types": [], "excludedTypes": []}},
    ],
)
def test_malformed_registry_exits_2_even_with_allow_flag(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    mappings: dict[str, Any],
) -> None:
    args = ["--registry", str(_registry(tmp_path, mappings)), "--allow-fetch-failure"]
    assert _run(monkeypatch, b'{"SportType": {"enum": ["Ride"]}}', *args) == 2
    assert "failed to read registry" in capsys.readouterr().err


@pytest.mark.parametrize(
    ("enum", "args", "expected"),
    [
        (["Ride"], ["--strict"], 0),
        (["Ride", "NewSport"], [], 0),
        (["Ride", "NewSport"], ["--strict"], 1),
        (["Ride", "NewSport"], ["--strict", "--allow-fetch-failure"], 1),
    ],
)
def test_missing_types_fail_only_in_strict_mode(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    enum: list[str],
    args: list[str],
    expected: int,
) -> None:
    path = _registry(tmp_path, {"strava.sport_type": {"types": ["Ride"]}})
    response = json.dumps({"SportType": {"type": "string", "enum": enum}}).encode()
    assert _run(monkeypatch, response, "--registry", str(path), *args) == expected
    assert ("- NewSport" in capsys.readouterr().out) == ("NewSport" in enum)


@pytest.mark.parametrize(
    "response",
    [
        b'{"swagger": "2.0", "paths": {}}',
        b'{"SportType": {"enum": []}}',
        b"[]",
        b"<html></html>",
        _http_error(403),
        _http_error(404),
    ],
    ids=["no-enum", "empty-enum", "not-an-object", "not-json", "403", "404"],
)
def test_broken_check_exits_2_even_with_allow_flag(
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    response: bytes | Exception,
) -> None:
    assert _run(monkeypatch, response, "--strict", "--allow-fetch-failure") == 2
    # A missing registry also exits 2, so check which failure this was.
    assert "ERROR: failed to read https://" in capsys.readouterr().err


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
    monkeypatch: pytest.MonkeyPatch,
    capsys: pytest.CaptureFixture[str],
    error: Exception,
) -> None:
    assert _run(monkeypatch, error, "--strict") == 2
    assert _run(monkeypatch, error, "--strict", "--allow-fetch-failure") == 0
    # Excused, but still reported both times.
    assert capsys.readouterr().err.count("ERROR: failed to read https://") == 2
