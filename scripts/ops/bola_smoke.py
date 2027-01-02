#!/usr/bin/env python3
"""Repeatable dev-only live two-identity BOLA smoke runner.

Exercises the deployed development ``apigateway`` with synthetic Firebase
identities: a legacy numeric UID with Strava sign-in (User A), a nonnumeric UID
that signs in by emailed link, as an account does after its move (User B), an
allowlisted empty UID (User E), and an unallowlisted UID (User D). Covers every authenticated read
endpoint and decoded Mapbox Vector Tile (lines + density points), then checks
that sessions which don't match their account are refused by the API and by the
Firestore rules. Cleans up all synthetic Postgres, Firestore, and Firebase Auth
fixtures.

No email is sent: Firebase returns the sign-in links to this script. Each run
creates logins, so it can trigger the new-login alert.

Safety invariants:
  * Lives outside ``packages/apigateway`` (no production image or coverage impact).
  * Never hardcodes live Cloud Run URLs; resolves dev URL at runtime via gcloud.
  * Refuses production projects/hosts by default (explicit dev/local allowlist).
  * Caps HTTP request rate and never logs raw tokens, API keys, or DSNs.
  * Cleans up all synthetic fixtures in ``finally`` and verifies zero rows left.

Usage:
    python3 scripts/ops/bola_smoke.py --env dev
    python3 scripts/ops/bola_smoke.py --env dev --min-interval-ms 150

Auth: active ``gcloud`` login pointing at ``desirelines-dev`` with access to
Cloud Run describe, Secret Manager (``INFISICAL_POSTGRES_CONN_ADMIN``),
Firestore (``desirelines-user-configs``), IAM ``signJwt`` on
``api-gateway@desirelines-dev.iam.gserviceaccount.com``, and Firebase Auth.

Stdlib only (plus ``gcloud`` and ``psql`` CLI tools for live dev runs).
"""

from __future__ import annotations

import argparse
import base64
from collections.abc import Callable
from dataclasses import dataclass, field
from datetime import UTC, datetime
from http import HTTPStatus
import json
import math
import os
import secrets
import shutil
import struct
import subprocess
import sys
import time
from typing import Any
import urllib.error
import urllib.parse
import urllib.request

ALLOWED_PROJECTS: frozenset[str] = frozenset({"desirelines-dev"})
LOCAL_HOSTS: frozenset[str] = frozenset({"localhost", "127.0.0.1", "::1"})
DEFAULT_REGION = "us-central1"
DEFAULT_SERVICE = "desirelines-api-gateway"
DEFAULT_FIRESTORE_DB = "desirelines-user-configs"
DEFAULT_ADMIN_SECRET = "INFISICAL_POSTGRES_CONN_ADMIN"  # noqa: S105 -- Secret Manager secret name, not a secret value
DEFAULT_MIN_INTERVAL_MS = 100
HTTP_TIMEOUT_S = 15

# Shared NYC coordinates so User A and User B fall in the exact same high-zoom
# (z14 lines) and low-zoom (z7 points, below TileLineMinZoom=8) vector tiles.
ROUTE_LNG = -73.9857
ROUTE_LAT = 40.7484
TILE_Z_LINES = 14
TILE_Z_POINTS = 7
NONEXISTENT_ACTIVITY_ID = 999_999_999

# Protobuf wire types & MVT v2.1 field numbers.
_MAX_VARINT_BITS = 64
_WIRE_VARINT = 0
_WIRE_64BIT = 1
_WIRE_BYTES = 2
_WIRE_32BIT = 5
_BYTES_32BIT = 4
_BYTES_64BIT = 8
_PAIR_STEP = 2

_MVT_TILE_LAYER = 3
_MVT_LAYER_NAME = 1
_MVT_LAYER_FEATURE = 2
_MVT_LAYER_KEY = 3
_MVT_LAYER_VALUE = 4
_MVT_FEATURE_TAGS = 2
_MVT_VAL_STRING = 1
_MVT_VAL_FLOAT = 2
_MVT_VAL_DOUBLE = 3
_MVT_VAL_INT = 4
_MVT_VAL_UINT = 5
_MVT_VAL_SINT = 6
_MVT_VAL_BOOL = 7

_SEED_POSTGRES_SQL = """
BEGIN;
WITH ins_a AS (
    INSERT INTO desirelines.activities (
        user_id, name, type, sport, start_date_local, year,
        distance, moving_time, elapsed_time, total_elevation_gain,
        source, trainer, manual
    ) VALUES (
        :'uid_a', :'name_a', 'Ride', 'Ride',
        TIMESTAMP '2024-05-10 08:00:00', :year,
        :distance_a, 600, 620, 50, 'strava', false, false
    ) RETURNING id
),
ins_b AS (
    INSERT INTO desirelines.activities (
        user_id, name, type, sport, start_date_local, year,
        distance, moving_time, elapsed_time, total_elevation_gain,
        source, trainer, manual
    ) VALUES (
        :'uid_b', :'name_b', 'Ride', 'Ride',
        TIMESTAMP '2024-05-10 08:00:00', :year,
        :distance_b, 2400, 2450, 200, 'strava', false, false
    ) RETURNING id
),
ext_a AS (
    INSERT INTO desirelines.activity_external_ids (source, external_id, activity_id, external_owner_id)
    SELECT 'strava', :'ext_id_a', id, :'uid_a' FROM ins_a
),
ext_b AS (
    INSERT INTO desirelines.activity_external_ids (source, external_id, activity_id, external_owner_id)
    SELECT 'strava', :'ext_id_b', id, :'subject_b' FROM ins_b
),
rt_a AS (
    INSERT INTO desirelines.activity_routes (activity_id, route)
    SELECT id, ST_SetSRID(ST_GeomFromText(:'wkt_a'), 4326) FROM ins_a
),
rt_b AS (
    INSERT INTO desirelines.activity_routes (activity_id, route)
    SELECT id, ST_SetSRID(ST_GeomFromText(:'wkt_b'), 4326) FROM ins_b
),
reg_a AS (
    INSERT INTO desirelines.activity_regions (activity_id, region_id)
    SELECT ins_a.id, r.id FROM ins_a
    JOIN desirelines.regions r ON r.source = 'builtin' AND r.region_code = 'earth'
),
reg_b AS (
    INSERT INTO desirelines.activity_regions (activity_id, region_id)
    SELECT ins_b.id, r.id FROM ins_b
    JOIN desirelines.regions r ON r.source = 'builtin' AND r.region_code = 'earth'
)
SELECT ins_a.id || ',' || ins_b.id FROM ins_a, ins_b;
COMMIT;
"""

_CLEANUP_POSTGRES_SQL = """
BEGIN;
DELETE FROM desirelines.activities
WHERE (user_id = :'uid_a' AND name = :'name_a')
   OR (user_id = :'uid_b' AND name = :'name_b');
SELECT count(*) FROM desirelines.activities
WHERE user_id IN (:'uid_a', :'uid_b', :'uid_empty');
COMMIT;
"""


class SmokeError(Exception):
    """Operational or safety failure without leaking credentials or tokens."""


@dataclass(frozen=True)
class SyntheticIdentities:
    run_id: str
    uid_a: str  # legacy numeric UID
    uid_b: str  # independent nonnumeric UID with dev_fixture connection
    subject_b: str  # canonical positive int64 Strava subject for uid_b
    uid_empty: str  # allowlisted user with zero Postgres rows
    uid_deny: str  # unallowlisted user (valid token, expects 403)
    uid_stranger: str  # email login without an account
    uid_mismatch: str  # email login whose account names User B's address
    uid_deleting: str  # email login whose account is being deleted
    name_a: str
    name_b: str
    distance_a: int = 11473
    distance_b: int = 77839
    year: int = 2024
    start_date_local: str = "2024-05-10T08:00:00Z"

    @property
    def email_uids(self) -> tuple[str, ...]:
        return (self.uid_b, self.uid_stranger, self.uid_mismatch, self.uid_deleting)


def fixture_email(uid: str) -> str:
    """An address in a domain reserved for examples, so it can't reach anyone."""
    return f"{uid}@example.com"


def build_identities(run_id: str | None = None) -> SyntheticIdentities:
    rid = run_id or secrets.token_hex(4)
    num = int(rid[:6], 16) % 900_000 + 100_000
    return SyntheticIdentities(
        run_id=rid,
        uid_a=f"990{num}",
        uid_b=f"bola-smoke-indep-{rid}",
        subject_b=f"991{num}",
        uid_empty=f"bola-smoke-empty-{rid}",
        uid_deny=f"bola-smoke-deny-{rid}",
        uid_stranger=f"bola-smoke-stranger-{rid}",
        uid_mismatch=f"bola-smoke-mismatch-{rid}",
        uid_deleting=f"bola-smoke-deleting-{rid}",
        name_a=f"BOLA-Smoke-A-{rid}",
        name_b=f"BOLA-Smoke-B-{rid}",
    )


def lng_lat_to_tile(lng: float, lat: float, zoom: int) -> tuple[int, int]:
    """Convert WGS84 lng/lat to Web Mercator slippy tile (x, y)."""
    n = 1 << zoom
    x = int((lng + 180.0) / 360.0 * n)
    lat_rad = math.radians(lat)
    y = int((1.0 - math.asinh(math.tan(lat_rad)) / math.pi) / 2.0 * n)
    return x, y


def validate_project(project: str) -> str:
    """Enforce explicit dev-only project allowlist; refuse prod unconditionally."""
    cleaned = project.strip()
    if "prod" in cleaned.lower():
        raise SmokeError(f"refusing production project {cleaned!r}")
    if cleaned not in ALLOWED_PROJECTS:
        raise SmokeError(
            f"project {cleaned!r} is not in dev allowlist {sorted(ALLOWED_PROJECTS)}"
        )
    return cleaned


def is_local_url(url: str) -> bool:
    parsed = urllib.parse.urlparse(url.strip())
    return (parsed.hostname or "").lower() in LOCAL_HOSTS


def validate_base_url(url: str, *, resolved_dev_url: str | None = None) -> str:
    """Allow only clean local loopback URLs or the exact gcloud-resolved dev URL."""
    cleaned = url.strip().rstrip("/")
    parsed = urllib.parse.urlparse(cleaned)
    if (
        parsed.scheme not in ("http", "https")
        or not parsed.hostname
        or parsed.username
        or parsed.password
        or parsed.query
        or parsed.fragment
    ):
        raise SmokeError("invalid base URL")
    host = parsed.hostname.lower()
    if "prod" in host or "prod" in parsed.path.lower():
        raise SmokeError(f"refusing production target host: {host!r}")
    if host in LOCAL_HOSTS:
        return cleaned
    if resolved_dev_url is not None:
        resolved = urllib.parse.urlparse(resolved_dev_url.strip().rstrip("/"))
        if (
            parsed.scheme == "https"
            and parsed.scheme == resolved.scheme
            and host == (resolved.hostname or "").lower()
            and parsed.port == resolved.port
        ):
            return cleaned
    raise SmokeError(
        f"base URL host {host!r} is not in local allowlist or resolved dev service"
    )


def dsn_to_pg_env(dsn: str) -> dict[str, str]:
    """Parse a Postgres URI into PG* env vars so secrets never appear in argv."""
    parsed = urllib.parse.urlparse(dsn.strip())
    if parsed.scheme not in ("postgres", "postgresql"):
        raise SmokeError("unsupported Postgres DSN scheme")
    if not parsed.hostname or not parsed.path.lstrip("/"):
        raise SmokeError("incomplete Postgres DSN (missing host or database)")
    env: dict[str, str] = {
        "PGHOST": parsed.hostname,
        "PGPORT": str(parsed.port or 5432),
        "PGDATABASE": parsed.path.lstrip("/"),
    }
    if parsed.username:
        env["PGUSER"] = urllib.parse.unquote(parsed.username)
    if parsed.password:
        env["PGPASSWORD"] = urllib.parse.unquote(parsed.password)
    qs = urllib.parse.parse_qs(parsed.query)
    for param, env_key in (
        ("sslmode", "PGSSLMODE"),
        ("sslrootcert", "PGSSLROOTCERT"),
        ("channel_binding", "PGCHANNELBINDING"),
        ("application_name", "PGAPPNAME"),
        ("options", "PGOPTIONS"),
    ):
        if vals := qs.get(param):
            env[env_key] = vals[0]
    return env


# ---------------------------------------------------------------------------
# Minimal Mapbox Vector Tile (v2.1) protobuf wire decoder (stdlib only)
# Mirrors packages/apigateway/internal/mvt/mvt.go.
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class MVTLayer:
    name: str
    features: list[dict[str, Any]] = field(default_factory=list)


def _read_varint(buf: bytes, pos: int) -> tuple[int, int]:
    result = 0
    shift = 0
    while True:
        if pos >= len(buf) or shift >= _MAX_VARINT_BITS:
            raise SmokeError("truncated or overflowing varint in MVT payload")
        b = buf[pos]
        pos += 1
        result |= (b & 0x7F) << shift
        if not (b & 0x80):
            return result, pos
        shift += 7


def _read_bytes(buf: bytes, pos: int, label: str) -> tuple[bytes, int]:
    length, pos = _read_varint(buf, pos)
    end = pos + length
    if end > len(buf):
        raise SmokeError(f"truncated {label} in MVT payload")
    return buf[pos:end], end


def _skip_field(buf: bytes, pos: int, wire_type: int) -> int:
    if wire_type == _WIRE_VARINT:
        _, pos = _read_varint(buf, pos)
        return pos
    if wire_type == _WIRE_64BIT:
        if pos + _BYTES_64BIT > len(buf):
            raise SmokeError("truncated 64-bit field in MVT payload")
        return pos + _BYTES_64BIT
    if wire_type == _WIRE_BYTES:
        _, pos = _read_bytes(buf, pos, "bytes field")
        return pos
    if wire_type == _WIRE_32BIT:
        if pos + _BYTES_32BIT > len(buf):
            raise SmokeError("truncated 32-bit field in MVT payload")
        return pos + _BYTES_32BIT
    raise SmokeError(f"unsupported protobuf wire type {wire_type} in MVT payload")


def _decode_mvt_value(raw: bytes) -> Any:
    pos = 0
    val: Any = None
    while pos < len(raw):
        tag, pos = _read_varint(raw, pos)
        fnum, wtype = tag >> 3, tag & 0x07
        if fnum == _MVT_VAL_STRING and wtype == _WIRE_BYTES:
            payload, pos = _read_bytes(raw, pos, "string value")
            val = payload.decode("utf-8", errors="replace")
        elif fnum == _MVT_VAL_FLOAT and wtype == _WIRE_32BIT:
            if pos + _BYTES_32BIT > len(raw):
                raise SmokeError("truncated float value in MVT payload")
            (val,) = struct.unpack("<f", raw[pos : pos + _BYTES_32BIT])
            pos += _BYTES_32BIT
        elif fnum == _MVT_VAL_DOUBLE and wtype == _WIRE_64BIT:
            if pos + _BYTES_64BIT > len(raw):
                raise SmokeError("truncated double value in MVT payload")
            (val,) = struct.unpack("<d", raw[pos : pos + _BYTES_64BIT])
            pos += _BYTES_64BIT
        elif fnum == _MVT_VAL_INT and wtype == _WIRE_VARINT:
            v, pos = _read_varint(raw, pos)
            val = v - (1 << 64) if v >= (1 << 63) else v
        elif fnum == _MVT_VAL_UINT and wtype == _WIRE_VARINT:
            val, pos = _read_varint(raw, pos)
        elif fnum == _MVT_VAL_SINT and wtype == _WIRE_VARINT:
            v, pos = _read_varint(raw, pos)
            val = (v >> 1) ^ -(v & 1)
        elif fnum == _MVT_VAL_BOOL and wtype == _WIRE_VARINT:
            v, pos = _read_varint(raw, pos)
            val = bool(v)
        else:
            pos = _skip_field(raw, pos, wtype)
    return val


def _decode_mvt_feature(
    raw: bytes, keys: list[str], values: list[Any]
) -> dict[str, Any]:
    tags: list[int] = []
    pos = 0
    while pos < len(raw):
        tag, pos = _read_varint(raw, pos)
        fnum, wtype = tag >> 3, tag & 0x07
        if fnum == _MVT_FEATURE_TAGS and wtype == _WIRE_BYTES:
            packed, pos = _read_bytes(raw, pos, "packed tags")
            ppos = 0
            while ppos < len(packed):
                t, ppos = _read_varint(packed, ppos)
                tags.append(t)
        elif fnum == _MVT_FEATURE_TAGS and wtype == _WIRE_VARINT:
            t, pos = _read_varint(raw, pos)
            tags.append(t)
        else:
            pos = _skip_field(raw, pos, wtype)
    if len(tags) % _PAIR_STEP != 0:
        raise SmokeError("odd tag count in MVT feature")
    props: dict[str, Any] = {}
    for i in range(0, len(tags), _PAIR_STEP):
        ki, vi = tags[i], tags[i + 1]
        if ki >= len(keys) or vi >= len(values):
            raise SmokeError("out-of-range key/value index in MVT feature")
        props[keys[ki]] = values[vi]
    return props


def _decode_mvt_layer(raw: bytes) -> MVTLayer:
    name = ""
    keys: list[str] = []
    values: list[Any] = []
    raw_features: list[bytes] = []
    pos = 0
    while pos < len(raw):
        tag, pos = _read_varint(raw, pos)
        fnum, wtype = tag >> 3, tag & 0x07
        if (
            fnum
            in (_MVT_LAYER_NAME, _MVT_LAYER_FEATURE, _MVT_LAYER_KEY, _MVT_LAYER_VALUE)
            and wtype == _WIRE_BYTES
        ):
            payload, pos = _read_bytes(raw, pos, "layer field")
            if fnum == _MVT_LAYER_NAME:
                name = payload.decode("utf-8", errors="replace")
            elif fnum == _MVT_LAYER_FEATURE:
                raw_features.append(payload)
            elif fnum == _MVT_LAYER_KEY:
                keys.append(payload.decode("utf-8", errors="replace"))
            else:
                values.append(_decode_mvt_value(payload))
        else:
            pos = _skip_field(raw, pos, wtype)
    return MVTLayer(
        name=name,
        features=[_decode_mvt_feature(f, keys, values) for f in raw_features],
    )


def decode_mvt(tile: bytes) -> list[MVTLayer]:
    """Decode an MVT v2.1 payload into layers and feature property maps."""
    if not tile:
        return []
    layers: list[MVTLayer] = []
    pos = 0
    while pos < len(tile):
        tag, pos = _read_varint(tile, pos)
        fnum, wtype = tag >> 3, tag & 0x07
        if fnum == _MVT_TILE_LAYER and wtype == _WIRE_BYTES:
            payload, pos = _read_bytes(tile, pos, "tile layer")
            layers.append(_decode_mvt_layer(payload))
        else:
            pos = _skip_field(tile, pos, wtype)
    return layers


# ---------------------------------------------------------------------------
# HTTP transport & assertion helpers
# ---------------------------------------------------------------------------


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None


@dataclass(frozen=True)
class HTTPResponse:
    status: int
    headers: dict[str, list[str]]
    body: bytes

    def header_values(self, name: str) -> list[str]:
        target = name.lower()
        return [
            v for k, vals in self.headers.items() if k.lower() == target for v in vals
        ]

    def header_first(self, name: str) -> str:
        vals = self.header_values(name)
        return vals[0] if vals else ""

    def header_has_token(self, name: str, token: str) -> bool:
        want = token.lower()
        return any(
            part.strip().lower() == want
            for val in self.header_values(name)
            for part in val.split(",")
        )

    def text(self) -> str:
        return self.body.decode("utf-8", errors="replace")


class RateLimitedHTTPClient:
    """Stdlib HTTP client enforcing a minimum interval between requests."""

    def __init__(
        self,
        base_url: str,
        *,
        min_interval_ms: int = DEFAULT_MIN_INTERVAL_MS,
        timeout_s: float = HTTP_TIMEOUT_S,
        clock: Any = time.monotonic,
        sleeper: Any = time.sleep,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.min_interval_s = max(0, min_interval_ms) / 1000.0
        self.timeout_s = timeout_s
        self._clock = clock
        self._sleeper = sleeper
        self._last_request_at: float | None = None
        self._opener = urllib.request.build_opener(_NoRedirect())
        self.request_count = 0

    def _throttle(self) -> None:
        if self.min_interval_s <= 0:
            return
        now = self._clock()
        if self._last_request_at is not None:
            remaining = self.min_interval_s - (now - self._last_request_at)
            if remaining > 0:
                self._sleeper(remaining)
        self._last_request_at = self._clock()

    def get(
        self,
        path: str,
        *,
        token: str | None = None,
        extra_headers: dict[str, str] | None = None,
    ) -> HTTPResponse:
        self._throttle()
        self.request_count += 1
        headers = dict(extra_headers or {})
        if token is not None:
            headers["Authorization"] = f"Bearer {token}"
        req = urllib.request.Request(  # noqa: S310 -- base_url validated against explicit dev/local allowlist
            f"{self.base_url}{path}", headers=headers, method="GET"
        )
        try:
            with self._opener.open(req, timeout=self.timeout_s) as resp:
                return HTTPResponse(
                    resp.status, _collect_headers(resp.headers), resp.read()
                )
        except urllib.error.HTTPError as err:
            return HTTPResponse(err.code, _collect_headers(err.headers), err.read())
        except (urllib.error.URLError, TimeoutError, OSError) as err:
            raise SmokeError(
                f"GET {path} transport failure ({type(err).__name__})"
            ) from None


def _collect_headers(msg: Any) -> dict[str, list[str]]:
    out: dict[str, list[str]] = {}
    if msg is not None:
        for k, v in msg.items():
            out.setdefault(k, []).append(v)
    return out


def check_cache_isolation(label: str, resp: HTTPResponse) -> list[str]:
    """Every authenticated 200 response must be no-store or private + Vary: Authorization."""
    cc = resp.header_first("Cache-Control")
    if "no-store" in cc.lower():
        return []
    failures: list[str] = []
    if "private" not in cc.lower():
        failures.append(f"{label}: Cache-Control={cc!r}, want no-store or private")
    if not resp.header_has_token("Vary", "Authorization"):
        failures.append(
            f"{label}: Vary={resp.header_values('Vary')!r}, want Authorization"
        )
    return failures


def normalize_error_json(
    label: str, resp: HTTPResponse
) -> tuple[dict[str, Any] | None, str | None]:
    try:
        parsed = json.loads(resp.text())
    except json.JSONDecodeError as err:
        return None, f"{label}: invalid JSON error body ({err})"
    if not isinstance(parsed, dict):
        return None, f"{label}: error payload is not a JSON object"
    for volatile in ("requestId", "traceId"):
        parsed.pop(volatile, None)
    if not isinstance(parsed.get("error"), str) or not parsed["error"]:
        return None, f"{label}: missing non-empty 'error' field"
    return parsed, None


@dataclass
class CheckResult:
    passed: int = 0
    failures: list[str] = field(default_factory=list)

    def ok(self) -> None:
        self.passed += 1

    def fail(self, msg: str) -> None:
        self.failures.append(msg)


def _get_ok_isolated(
    client: RateLimitedHTTPClient,
    res: CheckResult,
    label: str,
    path: str,
    token: str,
    *,
    extra_headers: dict[str, str] | None = None,
) -> HTTPResponse | None:
    resp = client.get(path, token=token, extra_headers=extra_headers)
    if resp.status != HTTPStatus.OK:
        res.fail(f"{label}: status={resp.status}, want 200")
        return None
    if cc_errs := check_cache_isolation(label, resp):
        res.failures.extend(cc_errs)
        return None
    return resp


def _check_auth_gates(
    client: RateLimitedHTTPClient,
    res: CheckResult,
    identities: SyntheticIdentities,
    act_id_a: int,
    tile_lines_path: str,
    deny_token: str,
) -> None:
    y = identities.year
    for path in (
        f"/v1/activities/{y}/metadata",
        f"/v1/activities/{y}/metrics?sport=cycling",
        f"/v1/activities/{y}/source?sport=cycling",
        "/v1/activities",
        "/v1/activities/summary",
        "/v1/activities/map/regions",
        "/v1/activities/map/dataset",
        "/v1/activities/map/tiles.json",
        tile_lines_path,
        f"/v1/activities/{act_id_a}",
    ):
        for label, tok, want in (
            ("unauth", None, HTTPStatus.UNAUTHORIZED),
            ("unallowlisted", deny_token, HTTPStatus.FORBIDDEN),
        ):
            r = client.get(path, token=tok)
            if r.status == want:
                res.ok()
            else:
                res.fail(f"{label} {path}: status={r.status}, want {int(want)}")


def _check_direct_objects(
    client: RateLimitedHTTPClient,
    res: CheckResult,
    identities: SyntheticIdentities,
    act_id_a: int,
    act_id_b: int,
    tokens: dict[str, str],
) -> None:
    for label, path, tok_key, want, forbid in (
        (
            "A own activity",
            f"/v1/activities/{act_id_a}",
            "a",
            identities.name_a,
            identities.name_b,
        ),
        (
            "B own activity (nonnumeric UID)",
            f"/v1/activities/{act_id_b}",
            "b",
            identities.name_b,
            identities.name_a,
        ),
    ):
        if (r := _get_ok_isolated(client, res, label, path, tokens[tok_key])) is None:
            continue
        body = r.text()
        if want not in body or forbid in body:
            res.fail(f"{label}: sentinel check failed")
        else:
            res.ok()

    r_base = client.get(f"/v1/activities/{NONEXISTENT_ACTIVITY_ID}", token=tokens["a"])
    base_json, base_err = normalize_error_json("baseline 404", r_base)
    if r_base.status != HTTPStatus.NOT_FOUND or base_err is not None:
        res.fail(f"baseline 404: status={r_base.status} err={base_err}")
        return

    for label, path, tok_key in (
        ("A->B direct 404", f"/v1/activities/{act_id_b}", "a"),
        ("B->A direct 404", f"/v1/activities/{act_id_a}", "b"),
        ("Empty->A direct 404", f"/v1/activities/{act_id_a}", "empty"),
    ):
        r = client.get(path, token=tokens[tok_key])
        got_json, got_err = normalize_error_json(label, r)
        if (
            r.status != HTTPStatus.NOT_FOUND
            or got_err is not None
            or got_json != base_json
            or "no-store" not in r.header_first("Cache-Control").lower()
        ):
            res.fail(
                f"{label}: status={r.status} cc={r.header_first('Cache-Control')!r} "
                f"err={got_err} body_match={got_json == base_json}"
            )
        else:
            res.ok()


def _check_json_routes(
    client: RateLimitedHTTPClient,
    res: CheckResult,
    identities: SyntheticIdentities,
    act_id_a: int,
    act_id_b: int,
    tokens: dict[str, str],
) -> None:
    y = identities.year
    da, db = str(identities.distance_a), str(identities.distance_b)
    sa, sb = str(act_id_a), str(act_id_b)
    for name, path, want_a, want_b in (
        ("metadata", f"/v1/activities/{y}/metadata", da, db),
        ("metrics cycling", f"/v1/activities/{y}/metrics?sport=cycling", da, db),
        (
            "metrics date-range",
            f"/v1/activities/{y}/metrics?sport=cycling&from=2024-05-01&to=2024-05-31",
            da,
            db,
        ),
        (
            "metrics multi-sport",
            f"/v1/activities/{y}/metrics?sports=cycling,running",
            da,
            db,
        ),
        ("source cycling", f"/v1/activities/{y}/source?sport=cycling", sa, sb),
        (
            "source date-range",
            f"/v1/activities/{y}/source?sport=cycling&from=2024-05-01&to=2024-05-31",
            sa,
            sb,
        ),
        (
            "source multi-sport",
            f"/v1/activities/{y}/source?sports=cycling,running",
            sa,
            sb,
        ),
        ("list activities", "/v1/activities", identities.name_a, identities.name_b),
        ("activity summary", "/v1/activities/summary", da, db),
        (
            "map dataset",
            "/v1/activities/map/dataset",
            identities.name_a,
            identities.name_b,
        ),
    ):
        r_a = _get_ok_isolated(client, res, f"{name} (A)", path, tokens["a"])
        r_b = _get_ok_isolated(client, res, f"{name} (B)", path, tokens["b"])
        r_e = _get_ok_isolated(client, res, f"{name} (Empty)", path, tokens["empty"])
        if r_a is None or r_b is None or r_e is None:
            continue
        ba, bb, be = r_a.text(), r_b.text(), r_e.text()
        errs: list[str] = []
        if want_a not in ba or want_b in ba:
            errs.append(f"{name} (A): expected {want_a!r} and not {want_b!r}")
        if want_b not in bb or want_a in bb:
            errs.append(f"{name} (B): expected {want_b!r} and not {want_a!r}")
        if want_a in be or want_b in be:
            errs.append(f"{name} (Empty): leaked tenant sentinel")
        if errs:
            res.failures.extend(errs)
        else:
            res.ok()


def _check_static_tilejson(
    client: RateLimitedHTTPClient, res: CheckResult, tokens: dict[str, str]
) -> None:
    for tag, tok_key in (("A", "a"), ("B", "b"), ("Empty", "empty")):
        r = client.get("/v1/activities/map/tiles.json", token=tokens[tok_key])
        if r.status == HTTPStatus.OK:
            res.ok()
        else:
            res.fail(f"tiles.json ({tag}): status={r.status}, want 200")


def _check_regions(
    client: RateLimitedHTTPClient, res: CheckResult, tokens: dict[str, str]
) -> None:
    for tag, tok_key, expected_total in (
        ("A", "a", 1),
        ("B", "b", 1),
        ("Empty", "empty", 0),
    ):
        r = _get_ok_isolated(
            client,
            res,
            f"map regions ({tag})",
            "/v1/activities/map/regions",
            tokens[tok_key],
        )
        if r is None:
            continue
        try:
            payload = json.loads(r.text())
        except json.JSONDecodeError as err:
            res.fail(f"map regions ({tag}): invalid JSON ({err})")
            continue
        regions = payload.get("regions") if isinstance(payload, dict) else payload
        if not isinstance(regions, list):
            res.fail(f"map regions ({tag}): unexpected payload shape")
            continue
        max_count = max(
            (
                int(item.get("activity_count", item.get("activityCount", 0)))
                for item in regions
            ),
            default=0,
        )
        if expected_total == 0:
            if regions:
                res.fail(f"map regions (Empty): got {len(regions)} regions, want 0")
            else:
                res.ok()
        elif max_count != expected_total:
            res.fail(
                f"map regions ({tag}): max region activity_count={max_count}, want {expected_total}"
            )
        else:
            res.ok()


def _decode_or_fail(res: CheckResult, label: str, body: bytes) -> list[MVTLayer] | None:
    try:
        return decode_mvt(body)
    except SmokeError as err:
        res.fail(f"{label}: invalid MVT payload ({err})")
        return None


def _check_lines_tile(
    client: RateLimitedHTTPClient,
    res: CheckResult,
    path: str,
    tokens: dict[str, str],
    identities: SyntheticIdentities,
    act_id_a: int,
    act_id_b: int,
) -> None:
    for tag, tok_key, want_id, forbid_id, want_name, forbid_name in (
        ("A", "a", act_id_a, act_id_b, identities.name_a, identities.name_b),
        ("B", "b", act_id_b, act_id_a, identities.name_b, identities.name_a),
    ):
        r = _get_ok_isolated(client, res, f"lines tile ({tag})", path, tokens[tok_key])
        if (
            r is None
            or (layers := _decode_or_fail(res, f"lines tile ({tag})", r.body)) is None
        ):
            continue
        features = [
            f for layer in layers if layer.name == "routes" for f in layer.features
        ]
        ids = {f.get("activity_id") for f in features}
        names = {f.get("name") for f in features}
        if (
            want_id not in ids
            or forbid_id in ids
            or want_name not in names
            or forbid_name in names
        ):
            res.fail(
                f"lines tile ({tag}): decoded ids={sorted(i for i in ids if isinstance(i, int))}, "
                f"want {want_id} and forbid {forbid_id}"
            )
        else:
            res.ok()

    r_e = _get_ok_isolated(client, res, "lines tile (Empty)", path, tokens["empty"])
    if (
        r_e is None
        or (layers_e := _decode_or_fail(res, "lines tile (Empty)", r_e.body)) is None
    ):
        return
    if total_e := sum(len(layer.features) for layer in layers_e):
        res.fail(f"lines tile (Empty): decoded {total_e} features, want 0")
    else:
        res.ok()


def _check_points_tile(
    client: RateLimitedHTTPClient, res: CheckResult, path: str, tokens: dict[str, str]
) -> None:
    for tag, tok_key, want_count in (
        ("A", "a", 1),
        ("B", "b", 1),
        ("Empty", "empty", 0),
    ):
        r = _get_ok_isolated(client, res, f"points tile ({tag})", path, tokens[tok_key])
        if (
            r is None
            or (layers := _decode_or_fail(res, f"points tile ({tag})", r.body)) is None
        ):
            continue
        features = [
            f
            for layer in layers
            if layer.name == "route_points"
            for f in layer.features
        ]
        total = sum(int(f.get("activity_count", 0)) for f in features)
        if total != want_count:
            res.fail(
                f"points tile ({tag}): decoded activity_count sum={total}, want {want_count}"
            )
        else:
            res.ok()


def _check_spoofing(
    client: RateLimitedHTTPClient,
    res: CheckResult,
    identities: SyntheticIdentities,
    act_id_b: int,
    token_a: str,
) -> None:
    spoof_path = (
        f"/v1/activities?user_id={urllib.parse.quote(identities.uid_b)}"
        f"&uid={urllib.parse.quote(identities.uid_b)}"
        f"&athlete_id={urllib.parse.quote(identities.subject_b)}"
    )
    r_spoof = _get_ok_isolated(
        client,
        res,
        "identity spoofing",
        spoof_path,
        token_a,
        extra_headers={
            "X-User-Id": identities.uid_b,
            "X-Authenticated-User": identities.uid_b,
        },
    )
    if r_spoof is not None:
        if (
            identities.name_a in r_spoof.text()
            and identities.name_b not in r_spoof.text()
        ):
            res.ok()
        else:
            res.fail("identity spoofing: isolation check failed")

    cursor_b = base64.urlsafe_b64encode(
        f"{identities.start_date_local}|{act_id_b}".encode()
    ).decode()
    r_cursor = _get_ok_isolated(
        client,
        res,
        "cross-tenant cursor",
        f"/v1/activities?cursor={urllib.parse.quote(cursor_b)}",
        token_a,
    )
    if r_cursor is not None:
        if identities.name_b not in r_cursor.text():
            res.ok()
        else:
            res.fail("cross-tenant cursor: leaked User B data")


def check_sessions(
    client: RateLimitedHTTPClient,
    read_config: Callable[[str, str], int],
    identities: SyntheticIdentities,
    tokens: dict[str, str],
) -> CheckResult:
    """A session must match its account, in the API and in the Firestore rules.

    ``read_config(uid, token)`` returns the status of reading that user's settings
    directly from Firestore. An allowed read is 404, because no fixture has any.
    """
    res = CheckResult()
    for label, key, uid, allowed, code in (
        ("Strava sign-in", "a", identities.uid_a, True, None),
        ("email link", "b", identities.uid_b, True, None),
        (
            "Strava sign-in after the move",
            "b_custom",
            identities.uid_b,
            False,
            "SIGN_IN_RETIRED",
        ),
        (
            "email login without an account",
            "stranger",
            identities.uid_stranger,
            False,
            None,
        ),
        (
            "account with another address",
            "mismatch",
            identities.uid_mismatch,
            False,
            None,
        ),
        ("account being deleted", "deleting", identities.uid_deleting, False, None),
    ):
        api = client.get("/v1/activities", token=tokens[key])
        want = HTTPStatus.OK if allowed else HTTPStatus.FORBIDDEN
        if api.status != want or (code and code not in api.text()):
            res.fail(f"{label}: API status={api.status}, want {int(want)} {code or ''}")
        else:
            res.ok()
        direct = read_config(uid, tokens[key])
        want = HTTPStatus.NOT_FOUND if allowed else HTTPStatus.FORBIDDEN
        if direct != want:
            res.fail(f"{label}: Firestore status={direct}, want {int(want)}")
        else:
            res.ok()

    for label, key, uid in (
        ("A reads B's settings", "a", identities.uid_b),
        ("B reads A's settings", "b", identities.uid_a),
    ):
        if (direct := read_config(uid, tokens[key])) != HTTPStatus.FORBIDDEN:
            res.fail(f"{label}: Firestore status={direct}, want 403")
        else:
            res.ok()
    return res


def run_bola_matrix(
    client: RateLimitedHTTPClient,
    identities: SyntheticIdentities,
    *,
    act_id_a: int,
    act_id_b: int,
    tokens: dict[str, str],
) -> CheckResult:
    """Run the full two-identity + empty + unallowlisted BOLA verification matrix."""
    res = CheckResult()
    x_lines, y_lines = lng_lat_to_tile(ROUTE_LNG, ROUTE_LAT, TILE_Z_LINES)
    x_pts, y_pts = lng_lat_to_tile(ROUTE_LNG, ROUTE_LAT, TILE_Z_POINTS)
    tile_lines_path = f"/v1/activities/map/tiles/{TILE_Z_LINES}/{x_lines}/{y_lines}"
    tile_pts_path = f"/v1/activities/map/tiles/{TILE_Z_POINTS}/{x_pts}/{y_pts}"

    _check_auth_gates(
        client, res, identities, act_id_a, tile_lines_path, tokens["deny"]
    )
    _check_direct_objects(client, res, identities, act_id_a, act_id_b, tokens)
    _check_json_routes(client, res, identities, act_id_a, act_id_b, tokens)
    _check_static_tilejson(client, res, tokens)
    _check_regions(client, res, tokens)
    _check_lines_tile(
        client, res, tile_lines_path, tokens, identities, act_id_a, act_id_b
    )
    _check_points_tile(client, res, tile_pts_path, tokens)
    _check_spoofing(client, res, identities, act_id_b, tokens["a"])
    return res


# ---------------------------------------------------------------------------
# Live GCP / Firebase / Postgres fixture orchestration (dev only)
# ---------------------------------------------------------------------------


def _gcloud(*args: str) -> str:
    exe = shutil.which("gcloud")
    if exe is None:
        raise SmokeError("gcloud is not installed")
    try:
        return subprocess.check_output(  # noqa: S603 -- fixed internal gcloud invocations
            [exe, *args], text=True, stderr=subprocess.PIPE, timeout=30
        ).strip()
    except (OSError, subprocess.SubprocessError) as err:
        raise SmokeError(f"gcloud {args[0]} failed; verify dev auth/project") from err


def _gcp_json_request(
    method: str,
    url: str,
    *,
    access_token: str | None = None,
    project: str | None = None,
    body: dict[str, Any] | None = None,
    ignore_404: bool = False,
    ignore_400_substrings: tuple[str, ...] = (),
) -> dict[str, Any]:
    headers: dict[str, str] = {"Content-Type": "application/json"}
    if access_token is not None:
        headers["Authorization"] = f"Bearer {access_token}"
    if project is not None:
        headers["x-goog-user-project"] = project
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, headers=headers, method=method)  # noqa: S310 -- hardcoded Google API endpoints
    opener = urllib.request.build_opener(_NoRedirect())
    try:
        with opener.open(req, timeout=HTTP_TIMEOUT_S) as resp:
            raw = resp.read()
            return json.loads(raw) if raw else {}
    except urllib.error.HTTPError as err:
        err_text = err.read().decode("utf-8", errors="replace")
        if ignore_404 and err.code == HTTPStatus.NOT_FOUND:
            return {}
        if err.code == HTTPStatus.BAD_REQUEST and any(
            needle in err_text for needle in ignore_400_substrings
        ):
            return {}
        raise SmokeError(f"{method} Google API failed with HTTP {err.code}") from None
    except (urllib.error.URLError, TimeoutError, OSError) as err:
        raise SmokeError(
            f"{method} Google API transport failure ({type(err).__name__})"
        ) from None


def _firestore_value(v: Any) -> dict[str, Any]:
    if v is None:
        return {"nullValue": None}
    if isinstance(v, bool):
        return {"booleanValue": v}
    if isinstance(v, int):
        return {"integerValue": str(v)}
    if isinstance(v, str):
        return {"stringValue": v}
    if isinstance(v, datetime):
        return {"timestampValue": v.isoformat()}
    if isinstance(v, list):
        return {"arrayValue": {"values": [_firestore_value(x) for x in v]}}
    raise SmokeError(f"unsupported Firestore field type: {type(v).__name__}")


def _firestore_create(
    project: str, db: str, doc_path: str, fields: dict[str, Any], token: str
) -> dict[str, Any]:
    url = f"https://firestore.googleapis.com/v1/projects/{project}/databases/{db}/documents/{doc_path}?currentDocument.exists=false"
    payload = {"fields": {k: _firestore_value(v) for k, v in fields.items()}}
    return _gcp_json_request(
        "PATCH", url, access_token=token, project=project, body=payload
    )


def _firestore_delete(
    project: str, db: str, doc_path: str, token: str, version: str
) -> None:
    precondition = urllib.parse.urlencode({"currentDocument.updateTime": version})
    url = f"https://firestore.googleapis.com/v1/projects/{project}/databases/{db}/documents/{doc_path}?{precondition}"
    _gcp_json_request(
        "DELETE", url, access_token=token, project=project, ignore_404=True
    )


def _mint_firebase_id_token(
    project: str,
    uid: str,
    *,
    sa_email: str,
    api_key: str,
    access_token: str,
    created: list[str],
    existing: bool = False,
) -> str:
    """Sign in as Strava sign-in does. Refuses a login that this run didn't expect."""
    now = int(time.time())
    jwt_payload = json.dumps(
        {
            "iss": sa_email,
            "sub": sa_email,
            "aud": "https://identitytoolkit.googleapis.com/google.identity.identitytoolkit.v1.IdentityToolkit",
            "iat": now,
            "exp": now + 300,
            "uid": uid,
        }
    )
    signed = _gcp_json_request(
        "POST",
        f"https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/{sa_email}:signJwt",
        access_token=access_token,
        project=project,
        body={"payload": jwt_payload},
    )
    custom_token = signed.get("signedJwt")
    if not isinstance(custom_token, str) or not custom_token:
        raise SmokeError("IAM signJwt returned empty token")
    exchanged = _gcp_json_request(
        "POST",
        f"https://identitytoolkit.googleapis.com/v1/accounts:signInWithCustomToken?key={urllib.parse.quote(api_key)}",
        body={"token": custom_token, "returnSecureToken": True},
    )
    if exchanged.get("isNewUser") is not (not existing):
        raise SmokeError("Firebase did not confirm creation of a new fixture user")
    if not existing:
        created.append(uid)
    id_token = exchanged.get("idToken")
    if not isinstance(id_token, str) or not id_token:
        raise SmokeError("Firebase signInWithCustomToken returned empty idToken")
    return id_token


def _email_link_id_token(
    project: str,
    uid: str,
    *,
    api_key: str,
    access_token: str,
    created: list[str],
) -> str:
    """Create an email login and sign in with a link that is never sent."""
    email = fixture_email(uid)
    api = "https://identitytoolkit.googleapis.com/v1"
    # Fails if the login exists, so cleanup can't touch anyone else's.
    made = _gcp_json_request(
        "POST",
        f"{api}/projects/{project}/accounts",
        access_token=access_token,
        project=project,
        body={"localId": uid, "email": email},
    )
    if made.get("localId") != uid:
        raise SmokeError("Firebase did not confirm creation of a new fixture user")
    created.append(uid)
    link = _gcp_json_request(
        "POST",
        f"{api}/projects/{project}/accounts:sendOobCode",
        access_token=access_token,
        project=project,
        body={
            "requestType": "EMAIL_SIGNIN",
            "email": email,
            "continueUrl": f"https://{project}.web.app/auth/email",
            "canHandleCodeInApp": True,
            "returnOobLink": True,
        },
    ).get("oobLink", "")
    code = urllib.parse.parse_qs(urllib.parse.urlparse(link).query).get("oobCode")
    if not code:
        raise SmokeError("Firebase returned no sign-in link")
    session = _gcp_json_request(
        "POST",
        f"{api}/accounts:signInWithEmailLink?key={urllib.parse.quote(api_key)}",
        body={"email": email, "oobCode": code[0]},
    )
    id_token = session.get("idToken")
    if session.get("localId") != uid or not isinstance(id_token, str) or not id_token:
        raise SmokeError("the sign-in link opened a different login")
    return id_token


def _read_config_status(rt: _DevRuntime, uid: str, id_token: str) -> int:
    """Read one user's settings as the browser does, under the Firestore rules."""
    client = RateLimitedHTTPClient(
        f"https://firestore.googleapis.com/v1/projects/{rt.project}"
        f"/databases/{rt.firestore_db}/documents"
    )
    return client.get(
        f"/users/{urllib.parse.quote(uid)}/config/v1", token=id_token
    ).status


def _delete_firebase_user(project: str, uid: str, access_token: str) -> None:
    _gcp_json_request(
        "POST",
        f"https://identitytoolkit.googleapis.com/v1/projects/{project}/accounts:delete",
        access_token=access_token,
        project=project,
        body={"localId": uid},
        ignore_404=True,
        ignore_400_substrings=("USER_NOT_FOUND",),
    )


def _run_psql(pg_env: dict[str, str], sql: str, variables: dict[str, str]) -> str:
    exe = shutil.which("psql")
    if exe is None:
        raise SmokeError("psql is not installed")
    cmd = [exe, "-X", "-q", "-t", "-A", "-v", "ON_ERROR_STOP=1"]
    for key, val in variables.items():
        cmd.extend(["-v", f"{key}={val}"])
    cmd.extend(["-f", "-"])
    proc = subprocess.run(  # noqa: S603 -- fixed psql invocation with SQL via stdin, creds via env
        cmd,
        input=sql,
        text=True,
        capture_output=True,
        env={**os.environ, **pg_env},
        timeout=30,
        check=False,
    )
    if proc.returncode != 0:
        raise SmokeError(f"psql failed with exit code {proc.returncode}")
    return proc.stdout.strip()


def _seed_postgres(
    pg_env: dict[str, str], ident: SyntheticIdentities
) -> tuple[int, int]:
    wkt_a = f"MULTILINESTRING(({ROUTE_LNG} {ROUTE_LAT}, {ROUTE_LNG + 0.002} {ROUTE_LAT + 0.002}))"
    wkt_b = f"MULTILINESTRING(({ROUTE_LNG} {ROUTE_LAT}, {ROUTE_LNG + 0.003} {ROUTE_LAT + 0.001}))"
    out = _run_psql(
        pg_env,
        _SEED_POSTGRES_SQL,
        {
            "uid_a": ident.uid_a,
            "uid_b": ident.uid_b,
            "subject_b": ident.subject_b,
            "name_a": ident.name_a,
            "name_b": ident.name_b,
            "ext_id_a": f"smoke-a-{ident.run_id}",
            "ext_id_b": f"smoke-b-{ident.run_id}",
            "year": str(ident.year),
            "distance_a": str(ident.distance_a),
            "distance_b": str(ident.distance_b),
            "wkt_a": wkt_a,
            "wkt_b": wkt_b,
        },
    )
    parts = [line for line in out.splitlines() if "," in line]
    if not parts:
        raise SmokeError("failed to parse seeded Postgres activity IDs")
    a_str, b_str = parts[-1].split(",", 1)
    return int(a_str), int(b_str)


def _cleanup_postgres(pg_env: dict[str, str], ident: SyntheticIdentities) -> int:
    out = _run_psql(
        pg_env,
        _CLEANUP_POSTGRES_SQL,
        {
            "uid_a": ident.uid_a,
            "uid_b": ident.uid_b,
            "uid_empty": ident.uid_empty,
            "name_a": ident.name_a,
            "name_b": ident.name_b,
        },
    )
    lines = [line.strip() for line in out.splitlines() if line.strip().isdigit()]
    return int(lines[-1]) if lines else -1


@dataclass(frozen=True)
class _DevRuntime:
    project: str
    firestore_db: str
    base_url: str
    access_token: str
    api_key: str
    sa_email: str
    pg_env: dict[str, str]


def _resolve_dev_runtime(args: argparse.Namespace) -> _DevRuntime:
    project = validate_project(f"desirelines-{args.env}")
    active_project = _gcloud("config", "get-value", "project")
    if active_project != project:
        raise SmokeError(
            f"active gcloud project is {active_project!r}, expected {project!r} "
            f"(run: gcloud config set project {project})"
        )
    resolved_url: str | None = None
    if args.base_url and is_local_url(args.base_url):
        base_url = validate_base_url(args.base_url)
    else:
        resolved_url = _gcloud(
            "run",
            "services",
            "describe",
            args.service,
            f"--project={project}",
            f"--region={args.region}",
            "--format=value(status.url)",
        )
        base_url = validate_base_url(
            args.base_url or f"{resolved_url.rstrip('/')}/api",
            resolved_dev_url=resolved_url,
        )
    access_token = _gcloud("auth", "print-access-token", "--quiet")
    key_name = _gcloud(
        "services",
        "api-keys",
        "list",
        f"--project={project}",
        "--filter=displayName~'Browser key'",
        "--format=value(name)",
        "--limit=1",
    )
    if not key_name:
        raise SmokeError("could not locate Firebase Browser API key in dev project")
    api_key = _gcloud(
        "services",
        "api-keys",
        "get-key-string",
        key_name,
        f"--project={project}",
        "--format=value(keyString)",
    )
    admin_dsn = _gcloud(
        "secrets",
        "versions",
        "access",
        "latest",
        f"--secret={DEFAULT_ADMIN_SECRET}",
        f"--project={project}",
    )
    return _DevRuntime(
        project=project,
        firestore_db=args.firestore_db,
        base_url=base_url,
        access_token=access_token,
        api_key=api_key,
        sa_email=f"api-gateway@{project}.iam.gserviceaccount.com",
        pg_env=dsn_to_pg_env(admin_dsn),
    )


@dataclass
class _CreatedFixtures:
    """Cleanup only what this run created, even if setup stops partway through."""

    documents: dict[str, str] = field(default_factory=dict)
    logins: list[str] = field(default_factory=list)
    postgres_started: bool = False


def _seed_firestore(
    rt: _DevRuntime, ident: SyntheticIdentities, created: _CreatedFixtures
) -> None:
    def create(path: str, fields: dict[str, Any]) -> dict[str, Any]:
        written = _firestore_create(
            rt.project, rt.firestore_db, path, fields, rt.access_token
        )
        version = written.get("updateTime")
        if not isinstance(version, str) or not version:
            raise SmokeError(f"Missing fixture version for {path}")
        created.documents[path] = version
        return written

    strava = {"state": "active", "bridge_retired_at": None}
    moved = {
        "state": "active",
        "sign_in_email": fixture_email(ident.uid_b),
        "bridge_retired_at": datetime.now(UTC),
    }
    deleting = {"state": "deleting", "sign_in_email": fixture_email(ident.uid_deleting)}
    for uid, account in (
        (ident.uid_a, strava),
        (ident.uid_b, moved),
        (ident.uid_empty, strava),
        (ident.uid_mismatch, moved),
        (ident.uid_deleting, deleting),
    ):
        create(f"users/{uid}", account)
        create(f"allowlist/{uid}", {"added_by": "bola-smoke", "run_id": ident.run_id})
    conn_record = {
        "schema_version": 1,
        "uid": ident.uid_b,
        "provider": "strava",
        "subject": ident.subject_b,
        "scopes": [],
        "status": "active",
        "provenance": "dev_fixture",
        "bootstrap_id": f"bola-smoke-{ident.run_id}",
    }
    for doc_path in (
        f"provider_accounts/strava:{ident.subject_b}",
        f"users/{ident.uid_b}/connections/strava",
    ):
        written = create(doc_path, conn_record)
        fields = written.get("fields", {})
        if (
            fields.get("provenance", {}).get("stringValue") != "dev_fixture"
            or fields.get("uid", {}).get("stringValue") != ident.uid_b
        ):
            raise SmokeError(
                f"dev_fixture connection verification failed for {doc_path}"
            )


def _cleanup_all(
    rt: _DevRuntime, ident: SyntheticIdentities, created: _CreatedFixtures
) -> list[str]:
    errors: list[str] = []
    for doc, version in reversed(created.documents.items()):
        try:
            _firestore_delete(
                rt.project, rt.firestore_db, doc, rt.access_token, version
            )
        except SmokeError as err:
            errors.append(f"Firestore delete {doc} failed: {err}")

    if created.postgres_started:
        try:
            remaining = _cleanup_postgres(rt.pg_env, ident)
            if remaining != 0:
                errors.append(f"Postgres cleanup found {remaining} remaining rows")
        except SmokeError as err:
            errors.append(f"Postgres cleanup failed: {err}")

    for uid in created.logins:
        try:
            _delete_firebase_user(rt.project, uid, rt.access_token)
        except SmokeError as err:
            errors.append(f"Firebase Auth delete {uid} failed: {err}")
    return errors


def run_live_dev(args: argparse.Namespace) -> int:
    rt = _resolve_dev_runtime(args)
    ident = build_identities()
    print(
        f"BOLA smoke run_id={ident.run_id} project={rt.project} min_interval_ms={args.min_interval_ms}"
    )

    client = RateLimitedHTTPClient(rt.base_url, min_interval_ms=args.min_interval_ms)
    created = _CreatedFixtures()
    try:
        _seed_firestore(rt, ident, created)
        created.postgres_started = True
        act_a, act_b = _seed_postgres(rt.pg_env, ident)
        tokens = {
            key: _mint_firebase_id_token(
                rt.project,
                uid,
                sa_email=rt.sa_email,
                api_key=rt.api_key,
                access_token=rt.access_token,
                created=created.logins,
            )
            for key, uid in (
                ("a", ident.uid_a),
                ("empty", ident.uid_empty),
                ("deny", ident.uid_deny),
            )
        }
        for key, uid in zip(
            ("b", "stranger", "mismatch", "deleting"), ident.email_uids, strict=True
        ):
            tokens[key] = _email_link_id_token(
                rt.project,
                uid,
                api_key=rt.api_key,
                access_token=rt.access_token,
                created=created.logins,
            )
        tokens["b_custom"] = _mint_firebase_id_token(
            rt.project,
            ident.uid_b,
            sa_email=rt.sa_email,
            api_key=rt.api_key,
            access_token=rt.access_token,
            created=created.logins,
            existing=True,
        )
        result = run_bola_matrix(
            client, ident, act_id_a=act_a, act_id_b=act_b, tokens=tokens
        )
        sessions = check_sessions(
            client,
            lambda uid, token: _read_config_status(rt, uid, token),
            ident,
            tokens,
        )
        result.passed += sessions.passed
        result.failures += sessions.failures
    finally:
        cleanup_errors = _cleanup_all(rt, ident, created)
        if cleanup_errors:
            for msg in cleanup_errors:
                print(f"CLEANUP ERROR: {msg}", file=sys.stderr)
        else:
            print("Cleanup completed for the confirmed fixtures.")

    print(
        f"BOLA smoke complete: {result.passed} passed, {len(result.failures)} failed "
        f"({client.request_count} HTTP requests)."
    )
    for failure in result.failures:
        print(f"FAIL: {failure}", file=sys.stderr)
    return 1 if (result.failures or cleanup_errors) else 0


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Repeatable dev-only live two-identity BOLA smoke runner."
    )
    parser.add_argument(
        "--env",
        default="dev",
        help="Target environment (only 'dev' is permitted; prod is refused).",
    )
    parser.add_argument(
        "--base-url",
        default=None,
        help="Optional local loopback URL (defaults to gcloud-resolved dev Cloud Run URL + /api).",
    )
    parser.add_argument("--region", default=DEFAULT_REGION)
    parser.add_argument("--service", default=DEFAULT_SERVICE)
    parser.add_argument("--firestore-db", default=DEFAULT_FIRESTORE_DB)
    parser.add_argument(
        "--min-interval-ms",
        type=int,
        default=DEFAULT_MIN_INTERVAL_MS,
        help="Minimum milliseconds between HTTP requests (rate-limit cap).",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    try:
        return run_live_dev(parse_args(argv))
    except SmokeError as err:
        print(f"ERROR: {err}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
