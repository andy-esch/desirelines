"""Span attribute names follow the rule in docs/architecture/observability.md.

A span attribute that stravapipe sets with a literal key must start with
``desirelines.`` or name an OpenTelemetry semantic-convention attribute, so one
Trace explorer filter finds a value in every service. The Go services get the
same check from the spanattr analyzer in packages/shared/otel/spanattr.

The test reads the source files it finds next to the installed package. Under
Pants those are the files in the test's sandbox, which the BUILD file fills by
depending on the Cloud Run entrypoints.
"""

import ast
from collections.abc import Iterator
from pathlib import Path

import stravapipe

# Keep in step with docs/architecture/observability.md ("Span attributes") and
# allowedPrefixes in packages/shared/otel/spanattr/spanattr.go.
ALLOWED_PREFIXES = (
    "desirelines.",
    "client.",
    "db.",
    "enduser.",
    "error.",
    "exception.",
    "http.",
    "messaging.",
    "network.",
    "rpc.",
    "server.",
    "url.",
)

SOURCE_ROOT = Path(stravapipe.__file__).parent

# Calls whose dict argument becomes span attributes: name -> (position, keyword).
# Event attributes (``add_event``) stay bare, so they aren't listed.
_ATTRIBUTE_DICT_ARGS = {
    "set_attributes": (0, "attributes"),
    "record_span": (2, "attributes"),
    "db_attributes": (3, "extra"),
    "start_as_current_span": (3, "attributes"),
    "start_span": (3, "attributes"),
}

# Fewer keys than this means the walk stopped recognizing the call sites,
# for instance after a helper was renamed, and the check would pass vacuously.
_MIN_EXPECTED_KEYS = 10


def _called_name(func: ast.expr) -> str | None:
    if isinstance(func, ast.Name):
        return func.id
    if isinstance(func, ast.Attribute):
        return func.attr
    return None


def _argument(call: ast.Call, position: int, keyword: str) -> ast.expr | None:
    for kw in call.keywords:
        if kw.arg == keyword:
            return kw.value
    return call.args[position] if len(call.args) > position else None


def _literal_keys(node: ast.expr | None) -> Iterator[tuple[str, int]]:
    if isinstance(node, ast.Dict):
        for key in node.keys:
            if isinstance(key, ast.Constant) and isinstance(key.value, str):
                yield key.value, key.lineno


def span_attribute_keys(tree: ast.AST) -> Iterator[tuple[str, int]]:
    """Yield (key, line) for every literal span attribute key in ``tree``."""
    for node in ast.walk(tree):
        if not isinstance(node, ast.Call):
            continue
        name = _called_name(node.func)
        if name == "set_attribute":
            first = node.args[0] if node.args else None
            if isinstance(first, ast.Constant) and isinstance(first.value, str):
                yield first.value, first.lineno
        elif name in _ATTRIBUTE_DICT_ARGS:
            position, keyword = _ATTRIBUTE_DICT_ARGS[name]
            yield from _literal_keys(_argument(node, position, keyword))


def _allowed(key: str) -> bool:
    return key.startswith(ALLOWED_PREFIXES)


def test_stravapipe_span_attributes_follow_the_naming_rule():
    found = 0
    violations = []
    for path in sorted(SOURCE_ROOT.rglob("*.py")):
        tree = ast.parse(path.read_text(), filename=str(path))
        for key, line in span_attribute_keys(tree):
            found += 1
            if not _allowed(key):
                violations.append(f"{path.relative_to(SOURCE_ROOT)}:{line}: {key!r}")

    assert not violations, (
        "Span attribute keys need the desirelines. prefix or an OpenTelemetry "
        "semantic-convention name (see docs/architecture/observability.md):\n"
        + "\n".join(violations)
    )
    assert found >= _MIN_EXPECTED_KEYS, (
        f"found only {found} span attribute keys; the walk may have stopped "
        "recognizing a call site"
    )


def test_walk_finds_bare_keys_in_every_call_shape():
    source = """
span.set_attribute("owner_id", 1)
span.set_attributes({"cache.hit": True})
with record_span(tracer, "op", {"desirelines.external_id": 1, "limit": 5}):
    pass
with record_span(tracer, "op", attributes={"year": 2026}):
    pass
db_attributes("postgresql", "desirelines", "INSERT", {"source": "strava"})
tracer.start_as_current_span("op", attributes={"request_id": "r"})
span.add_event("strava.retry", {"attempt": 1})
span.set_attribute(dynamic_key, 1)
"""
    keys = {key for key, _ in span_attribute_keys(ast.parse(source))}
    assert {k for k in keys if not _allowed(k)} == {
        "owner_id",
        "cache.hit",
        "limit",
        "year",
        "source",
        "request_id",
    }
    assert "desirelines.external_id" in keys
    assert "attempt" not in keys
