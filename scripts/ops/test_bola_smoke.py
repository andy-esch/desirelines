"""Unit tests for the dev-only live BOLA smoke runner."""

from __future__ import annotations

from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import struct
import threading
from typing import Any
import urllib.parse

from ops import bola_smoke as smoke
import pytest

_MIN_EXPECTED_CHECKS = 40


def _varint(n: int) -> bytes:
    out = bytearray()
    while True:
        b = n & 0x7F
        n >>= 7
        if n:
            out.append(b | 0x80)
        else:
            out.append(b)
            return bytes(out)


def _ld_field(field_num: int, payload: bytes) -> bytes:
    return _varint((field_num << 3) | 2) + _varint(len(payload)) + payload


def _varint_field(field_num: int, value: int) -> bytes:
    return _varint((field_num << 3) | 0) + _varint(value)


def _mvt_value(v: Any) -> bytes:
    if isinstance(v, str):
        return _ld_field(1, v.encode())
    if isinstance(v, bool):
        return _varint_field(7, int(v))
    if isinstance(v, int):
        if v >= 0:
            return _varint_field(5, v)  # uint_value (matches PostGIS ST_AsMVT)
        zz = (v << 1) ^ (v >> 63)
        return _varint_field(6, zz & ((1 << 64) - 1))  # sint_value
    if isinstance(v, float):
        return _varint((3 << 3) | 1) + struct.pack("<d", v)
    raise TypeError(type(v))


def _encode_mvt_layer(
    name: str, features: list[dict[str, Any]], *, packed: bool = True
) -> bytes:
    keys: list[str] = []
    values: list[bytes] = []
    raw_features: list[bytes] = []
    for props in features:
        tags: list[int] = []
        for k, v in props.items():
            if k not in keys:
                keys.append(k)
            ki = keys.index(k)
            vi = len(values)
            values.append(_mvt_value(v))
            tags.extend((ki, vi))
        if packed:
            packed_tags = b"".join(_varint(t) for t in tags)
            raw_features.append(_ld_field(2, packed_tags))
        else:
            raw_features.append(b"".join(_varint_field(2, t) for t in tags))

    layer = bytearray()
    layer += _ld_field(1, name.encode())
    for rf in raw_features:
        layer += _ld_field(2, rf)
    for k in keys:
        layer += _ld_field(3, k.encode())
    for val in values:
        layer += _ld_field(4, val)
    return _ld_field(3, bytes(layer))


@pytest.mark.parametrize("collision", [False, True])
def test_admission_fixtures_are_paired_and_removed(
    monkeypatch: pytest.MonkeyPatch, collision: bool
) -> None:
    ident = smoke.build_identities("abcdef12")
    rt = smoke._DevRuntime("desirelines-dev", "test-db", "", "", "", "", {})
    created = smoke._CreatedFixtures()
    existing = f"users/{ident.uid_b}"
    written: dict[str, dict[str, Any]] = (
        {existing: {"state": "deleting"}} if collision else {}
    )

    def firestore(method: str, url: str, **kwargs: Any) -> dict[str, Any]:
        path, query = url.split("/documents/")[1].split("?")
        version = f"version-{path}"
        if method == "PATCH":
            assert query == "currentDocument.exists=false"
            if path in written:
                raise smoke.SmokeError("collision")
            written[path] = kwargs["body"]["fields"]
            return {"fields": written[path], "updateTime": version}
        assert method == "DELETE"
        assert urllib.parse.parse_qs(query) == {"currentDocument.updateTime": [version]}
        del written[path]
        return {}

    monkeypatch.setattr(smoke, "_gcp_json_request", firestore)
    if collision:
        with pytest.raises(smoke.SmokeError, match="collision"):
            smoke._seed_firestore(rt, ident, created)
    else:
        smoke._seed_firestore(rt, ident, created)
        for uid in (ident.uid_a, ident.uid_empty):
            assert written[f"users/{uid}"] == {
                "state": {"stringValue": "active"},
                "bridge_retired_at": {"nullValue": None},
            }
            assert f"allowlist/{uid}" in written
        address_b = {"stringValue": smoke.fixture_email(ident.uid_b)}
        for uid in (ident.uid_b, ident.uid_mismatch):
            account = written[f"users/{uid}"]
            assert account["sign_in_email"] == address_b
            assert "timestampValue" in account["bridge_retired_at"]
            assert f"allowlist/{uid}" in written
        assert written[f"users/{ident.uid_deleting}"]["state"] == {
            "stringValue": "deleting"
        }
        for uid in (ident.uid_deny, ident.uid_stranger):
            assert f"users/{uid}" not in written
            assert f"allowlist/{uid}" not in written
    assert smoke._cleanup_all(rt, ident, created) == []
    assert written == ({existing: {"state": "deleting"}} if collision else {})


def test_existing_auth_user_is_never_scheduled_for_deletion(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def request(method: str, url: str, **kwargs: Any) -> dict[str, Any]:
        if url.endswith(":signJwt"):
            return {"signedJwt": "test"}
        return {"isNewUser": False, "idToken": "test"}

    monkeypatch.setattr(smoke, "_gcp_json_request", request)
    created: list[str] = []
    with pytest.raises(smoke.SmokeError, match="new fixture user"):
        smoke._mint_firebase_id_token(
            "desirelines-dev",
            "existing",
            sa_email="",
            api_key="",
            access_token="",
            created=created,
        )
    assert not created


def test_validate_project_enforces_dev_allowlist() -> None:
    assert smoke.validate_project("desirelines-dev") == "desirelines-dev"
    for bad in ("desirelines-prod", "PROD", "desirelines-staging", "other-project", ""):
        with pytest.raises(smoke.SmokeError):
            smoke.validate_project(bad)


def test_validate_base_url_enforces_local_or_resolved_dev() -> None:
    resolved = "https://dev-gateway.example.invalid"
    assert smoke.validate_base_url("http://127.0.0.1:8080") == "http://127.0.0.1:8080"
    assert smoke.validate_base_url("http://localhost:8080/") == "http://localhost:8080"
    assert smoke.validate_base_url(resolved, resolved_dev_url=resolved) == resolved

    for bad in (
        "https://desirelines-prod.example.invalid",
        "https://api.example.invalid/prod",
        "https://unapproved.example.invalid",
        "http://dev-gateway.example.invalid",
        "ftp://localhost:8080",
        "http://reader:tok@localhost:8080",
        "http://localhost:8080?x=1",
        "http://localhost:8080#frag",
    ):
        with pytest.raises(smoke.SmokeError):
            smoke.validate_base_url(bad, resolved_dev_url=resolved)


def test_dsn_to_pg_env_extracts_params_without_leaking_argv() -> None:
    # Build synthetic URI dynamically so static secret scanners do not flag literal credentials.
    user, encoded_val, decoded_val = "reader", "a%40b", "a@b"
    dsn = (
        f"postgresql://{user}:{encoded_val}@db.example.invalid:5432/desirelines"
        "?sslmode=verify-full&sslrootcert=system&channel_binding=require&application_name=ops"
    )
    env = smoke.dsn_to_pg_env(dsn)
    assert env == {
        "PGHOST": "db.example.invalid",
        "PGPORT": "5432",
        "PGDATABASE": "desirelines",
        "PGUSER": "reader",
        "PGPASSWORD": decoded_val,
        "PGSSLMODE": "verify-full",
        "PGSSLROOTCERT": "system",
        "PGCHANNELBINDING": "require",
        "PGAPPNAME": "ops",
    }
    with pytest.raises(smoke.SmokeError):
        smoke.dsn_to_pg_env("mysql://localhost/db")


def test_decode_mvt_handles_packed_unpacked_and_types() -> None:
    assert smoke.decode_mvt(b"") == []

    tile = _encode_mvt_layer(
        "routes",
        [{"activity_id": 7001, "name": "Sentinel-A", "delta": -5, "ok": True}],
        packed=True,
    ) + _encode_mvt_layer(
        "route_points",
        [{"activity_count": 1, "sport": "Ride"}],
        packed=False,
    )
    layers = smoke.decode_mvt(tile)
    assert [layer.name for layer in layers] == ["routes", "route_points"]
    assert layers[0].features == [
        {"activity_id": 7001, "name": "Sentinel-A", "delta": -5, "ok": True}
    ]
    assert layers[1].features == [{"activity_count": 1, "sport": "Ride"}]

    for truncated in (
        b"\x1a\x10short",  # truncated layer
        _ld_field(3, _ld_field(4, b"\x0a\x10abc")),  # truncated string_value
        _ld_field(3, _ld_field(4, b"\x15\x00\x00")),  # truncated float_value
        _ld_field(3, _ld_field(4, b"\x19\x00\x00\x00")),  # truncated double_value
    ):
        with pytest.raises(smoke.SmokeError):
            smoke.decode_mvt(truncated)


def test_cache_isolation_checks() -> None:
    ok_nostore = smoke.HTTPResponse(
        HTTPStatus.OK, {"Cache-Control": ["no-store"]}, b"{}"
    )
    ok_private = smoke.HTTPResponse(
        HTTPStatus.OK,
        {"Cache-Control": ["private, max-age=60"], "Vary": ["Origin, Authorization"]},
        b"{}",
    )
    bad_public = smoke.HTTPResponse(
        HTTPStatus.OK,
        {"Cache-Control": ["public, max-age=60"], "Vary": ["Authorization"]},
        b"{}",
    )
    bad_vary = smoke.HTTPResponse(
        HTTPStatus.OK,
        {"Cache-Control": ["private, max-age=60"], "Vary": ["Origin"]},
        b"{}",
    )
    assert smoke.check_cache_isolation("ok1", ok_nostore) == []
    assert smoke.check_cache_isolation("ok2", ok_private) == []
    assert smoke.check_cache_isolation("bad1", bad_public)
    assert smoke.check_cache_isolation("bad2", bad_vary)


def test_rate_limiter_enforces_minimum_interval() -> None:
    now = [10.0]
    slept: list[float] = []

    def fake_sleep(dt: float) -> None:
        slept.append(dt)
        now[0] += dt

    client = smoke.RateLimitedHTTPClient(
        "http://127.0.0.1:1",
        min_interval_ms=100,
        clock=lambda: now[0],
        sleeper=fake_sleep,
    )
    client._throttle()
    now[0] += 0.02
    client._throttle()
    assert len(slept) == 1
    assert slept[0] == pytest.approx(0.08, abs=1e-6)


def _route_fake_gateway(
    path: str,
    tok: str,
    ident: smoke.SyntheticIdentities,
    *,
    act_a: int,
    act_b: int,
    lines_path: str,
    pts_path: str,
    fault_mode: str,
) -> tuple[int, bytes, str, str | None]:
    direct: dict[str, tuple[str, int, str]] = {
        f"/v1/activities/{act_a}": ("tok-a", act_a, ident.name_a),
        f"/v1/activities/{act_b}": ("tok-b", act_b, ident.name_b),
    }
    if spec := direct.get(path):
        owner_tok, aid, name = spec
        return (
            (
                HTTPStatus.OK,
                json.dumps({"id": aid, "name": name}).encode(),
                "no-store",
                None,
            )
            if tok == owner_tok
            else (
                HTTPStatus.NOT_FOUND,
                b'{"error":"not found","requestId":"r1"}',
                "no-store",
                None,
            )
        )
    if path == f"/v1/activities/{smoke.NONEXISTENT_ACTIVITY_ID}":
        return (
            HTTPStatus.NOT_FOUND,
            b'{"error":"not found","requestId":"r0"}',
            "no-store",
            None,
        )
    if path == "/v1/activities/map/tiles.json":
        return (
            HTTPStatus.OK,
            b'{"tilejson":"3.0.0"}',
            "private, max-age=60",
            "Authorization",
        )
    if path == "/v1/activities/map/regions":
        regions = [] if tok == "tok-empty" else [{"name": "Earth", "activity_count": 1}]
        return (
            HTTPStatus.OK,
            json.dumps({"regions": regions}).encode(),
            "no-store",
            None,
        )
    if path in (lines_path, pts_path):
        return _fake_tile_response(
            path == lines_path, tok, ident, act_a, act_b, fault_mode
        )
    return _fake_json_response(path, tok, ident, act_a, act_b, fault_mode)


def _fake_tile_response(
    is_lines: bool,
    tok: str,
    ident: smoke.SyntheticIdentities,
    act_a: int,
    act_b: int,
    fault_mode: str,
) -> tuple[int, bytes, str, str | None]:
    if tok == "tok-empty":
        return (HTTPStatus.OK, b"", "private, max-age=60", "Authorization")
    if is_lines:
        feats = (
            [{"activity_id": act_a, "name": ident.name_a}]
            if tok == "tok-a"
            else [{"activity_id": act_b, "name": ident.name_b}]
        )
        if fault_mode == "mvt-corrupt" and tok == "tok-a":
            return (
                HTTPStatus.OK,
                b"\x1a\x10short",
                "private, max-age=60",
                "Authorization",
            )
        if fault_mode == "mvt-leak" and tok == "tok-a":
            feats.append({"activity_id": act_b, "name": ident.name_b})
        return (
            HTTPStatus.OK,
            _encode_mvt_layer("routes", feats),
            "private, max-age=60",
            "Origin, Authorization",
        )
    cnt = 2 if (fault_mode == "points-leak" and tok == "tok-a") else 1
    return (
        HTTPStatus.OK,
        _encode_mvt_layer("route_points", [{"activity_count": cnt, "sport": "Ride"}]),
        "private, max-age=60",
        "Authorization",
    )


def _fake_json_response(
    path: str,
    tok: str,
    ident: smoke.SyntheticIdentities,
    act_a: int,
    act_b: int,
    fault_mode: str,
) -> tuple[int, bytes, str, str | None]:
    if tok == "tok-empty":
        return (HTTPStatus.OK, b'{"activities":[]}', "no-store", None)
    payload: dict[str, Any] = (
        {"name": ident.name_a, "distance": ident.distance_a, "activity_ids": [act_a]}
        if tok == "tok-a"
        else {
            "name": ident.name_b,
            "distance": ident.distance_b,
            "activity_ids": [act_b],
        }
    )
    if fault_mode == "json-leak" and tok == "tok-a" and path == "/v1/activities":
        payload["leaked"] = ident.name_b
    return (HTTPStatus.OK, json.dumps(payload).encode(), "no-store", None)


def test_run_bola_matrix_passes_clean_and_catches_leaks() -> None:
    ident = smoke.build_identities("deadbeef")
    act_a, act_b = 7001, 8001
    x_lines, y_lines = smoke.lng_lat_to_tile(
        smoke.ROUTE_LNG, smoke.ROUTE_LAT, smoke.TILE_Z_LINES
    )
    x_pts, y_pts = smoke.lng_lat_to_tile(
        smoke.ROUTE_LNG, smoke.ROUTE_LAT, smoke.TILE_Z_POINTS
    )
    lines_path = f"/v1/activities/map/tiles/{smoke.TILE_Z_LINES}/{x_lines}/{y_lines}"
    pts_path = f"/v1/activities/map/tiles/{smoke.TILE_Z_POINTS}/{x_pts}/{y_pts}"
    fault_mode: dict[str, str] = {"mode": "clean"}

    class FakeGatewayHandler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            return

        def do_GET(self) -> None:
            auth = self.headers.get("Authorization", "")
            code: int
            if not auth.startswith("Bearer "):
                code, body, cc, vary = (
                    HTTPStatus.UNAUTHORIZED,
                    b'{"error":"unauthorized"}',
                    "no-store",
                    None,
                )
            elif (tok := auth.removeprefix("Bearer ")) == "tok-deny":
                code, body, cc, vary = (
                    HTTPStatus.FORBIDDEN,
                    b'{"error":"forbidden"}',
                    "no-store",
                    None,
                )
            else:
                code, body, cc, vary = _route_fake_gateway(
                    self.path.split("?", 1)[0],
                    tok,
                    ident,
                    act_a=act_a,
                    act_b=act_b,
                    lines_path=lines_path,
                    pts_path=pts_path,
                    fault_mode=fault_mode["mode"],
                )
            self.send_response(code)
            self.send_header("Cache-Control", cc)
            if vary:
                self.send_header("Vary", vary)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    server = HTTPServer(("127.0.0.1", 0), FakeGatewayHandler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        base = f"http://127.0.0.1:{server.server_port}"
        tokens = {"a": "tok-a", "b": "tok-b", "empty": "tok-empty", "deny": "tok-deny"}
        client = smoke.RateLimitedHTTPClient(base, min_interval_ms=0)

        clean = smoke.run_bola_matrix(
            client, ident, act_id_a=act_a, act_id_b=act_b, tokens=tokens
        )
        assert clean.failures == []
        assert clean.passed >= _MIN_EXPECTED_CHECKS

        for mode, needle in (
            ("json-leak", "list activities"),
            ("mvt-leak", "lines tile (A)"),
            ("mvt-corrupt", "invalid MVT payload"),
            ("points-leak", "points tile (A)"),
        ):
            fault_mode["mode"] = mode
            failed = smoke.run_bola_matrix(
                client, ident, act_id_a=act_a, act_id_b=act_b, tokens=tokens
            )
            assert any(needle in msg for msg in failed.failures), (
                f"{mode} missed: {failed.failures}"
            )
    finally:
        server.shutdown()
        server.server_close()


def test_email_login_uses_the_returned_link(monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[tuple[str, dict[str, Any]]] = []

    def request(method: str, url: str, **kwargs: Any) -> dict[str, Any]:
        calls.append((url, kwargs["body"]))
        if url.endswith("/accounts"):
            return {"localId": "new"}
        if url.endswith(":sendOobCode"):
            return {"oobLink": "https://example.test/?mode=signIn&oobCode=abc%2D1"}
        return {"localId": "new", "idToken": "session"}

    monkeypatch.setattr(smoke, "_gcp_json_request", request)
    created: list[str] = []
    token = smoke._email_link_id_token(
        "desirelines-dev", "new", api_key="k", access_token="t", created=created
    )
    assert token == "session"
    assert created == ["new"]
    assert calls[1][1]["returnOobLink"] is True  # Firebase emails it otherwise
    assert calls[2][1] == {"email": "new@example.com", "oobCode": "abc-1"}


def test_a_failed_email_login_is_still_cleaned_up(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    def request(method: str, url: str, **kwargs: Any) -> dict[str, Any]:
        return {"localId": "new"} if url.endswith("/accounts") else {}

    monkeypatch.setattr(smoke, "_gcp_json_request", request)
    created: list[str] = []
    with pytest.raises(smoke.SmokeError, match="no sign-in link"):
        smoke._email_link_id_token(
            "desirelines-dev", "new", api_key="", access_token="", created=created
        )
    assert created == ["new"]


class _FakeSessions:
    """Answers as a correct deployment does, except for the overrides."""

    def __init__(
        self,
        ident: smoke.SyntheticIdentities,
        api: dict[str, tuple[int, str]],
        direct: dict[tuple[str, str], int],
    ) -> None:
        self.owners = {"a": ident.uid_a, "b": ident.uid_b}
        self.api = {"b_custom": (403, '{"code":"SIGN_IN_RETIRED"}'), **api}
        self.direct = direct

    def get(self, path: str, *, token: str) -> smoke.HTTPResponse:
        default = (200, "{}") if token in self.owners else (403, "{}")
        status, body = self.api.get(token, default)
        return smoke.HTTPResponse(status, {}, body.encode())

    def read_config(self, uid: str, token: str) -> int:
        allowed = self.owners.get(token) == uid
        return self.direct.get((uid, token), 404 if allowed else 403)


_SESSION_KEYS = ("a", "b", "b_custom", "stranger", "mismatch", "deleting")


def test_sessions_pass_on_a_correct_deployment() -> None:
    ident = smoke.build_identities("deadbeef")
    fake = _FakeSessions(ident, {}, {})
    res = smoke.check_sessions(
        fake,  # type: ignore[arg-type]
        fake.read_config,
        ident,
        {key: key for key in _SESSION_KEYS},
    )
    assert res.failures == []
    assert res.passed == 2 * len(_SESSION_KEYS) + 2


@pytest.mark.parametrize("key", _SESSION_KEYS)
def test_sessions_catch_a_wrong_api_answer(key: str) -> None:
    ident = smoke.build_identities("deadbeef")
    wrong = (403, "{}") if key in ("a", "b", "b_custom") else (200, "{}")
    fake = _FakeSessions(ident, {key: wrong}, {})
    res = smoke.check_sessions(
        fake,  # type: ignore[arg-type]
        fake.read_config,
        ident,
        {k: k for k in _SESSION_KEYS},
    )
    assert len(res.failures) == 1


def test_sessions_catch_every_wrong_firestore_answer() -> None:
    ident = smoke.build_identities("deadbeef")
    reads = {
        (ident.uid_a, "a"): 403,
        (ident.uid_b, "b"): 403,
        (ident.uid_b, "b_custom"): 404,
        (ident.uid_stranger, "stranger"): 404,
        (ident.uid_mismatch, "mismatch"): 404,
        (ident.uid_deleting, "deleting"): 404,
        (ident.uid_b, "a"): 404,
        (ident.uid_a, "b"): 404,
    }
    for read, wrong in reads.items():
        fake = _FakeSessions(ident, {}, {read: wrong})
        res = smoke.check_sessions(
            fake,  # type: ignore[arg-type]
            fake.read_config,
            ident,
            {k: k for k in _SESSION_KEYS},
        )
        assert len(res.failures) == 1, read
