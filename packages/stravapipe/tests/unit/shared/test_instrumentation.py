"""Tests for the FastAPI / SQLAlchemy OTel instrumentation.

FastAPI's built-in telemetry, configured by ``FASTAPI_TELEMETRY``, gives
each request its HTTP server span and ``http.server.request.duration``;
``instrument_sqlalchemy_engine`` adds a span per SQL statement and is
gated on ``ENABLE_OTEL_TRACING``, failing closed like ``setup_tracing``.

The FastAPI tests build their app the way the services do, with
``FastAPI(telemetry=...)`` and the lifespan running, and pass explicit
providers because OTel's global ones can be set only once per process.
"""

from unittest.mock import patch

from fastapi import FastAPI
from fastapi.testclient import TestClient
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import HistogramDataPoint, InMemoryMetricReader
from opentelemetry.sdk.trace import ReadableSpan, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import (
    InMemorySpanExporter,
)
from opentelemetry.trace import SpanKind
import pytest
from sqlalchemy import create_engine, text

from stravapipe.cloudrun import deletion_service_app, postgres_writer_app
from stravapipe.shared.metrics import _metric_views
from stravapipe.shared.tracing import (
    FASTAPI_TELEMETRY,
    _is_probe,
    instrument_sqlalchemy_engine,
    record_span,
)


def _in_memory_provider() -> tuple[TracerProvider, InMemorySpanExporter]:
    """A TracerProvider wired to an in-memory exporter for span assertions."""
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    return provider, exporter


@pytest.mark.parametrize(
    ("path", "expected"),
    [
        ("/health", True),
        ("/ready", True),
        ("/", False),
        ("/healthz", False),
        ("/v1/health", False),
    ],
)
def test_is_probe_matches_only_the_probe_paths(path: str, expected: bool) -> None:
    assert _is_probe({"type": "http", "path": path}) is expected


def test_is_probe_ignores_non_http_scopes() -> None:
    assert not _is_probe({"type": "websocket", "path": "/health"})


@pytest.mark.parametrize(
    "app", [postgres_writer_app.app, deletion_service_app.app], ids=lambda a: a.title
)
def test_each_service_app_uses_the_telemetry_config(app: FastAPI) -> None:
    # FastAPI keeps the merged config in the private _telemetry; a FastAPI
    # upgrade that renames it fails here rather than passing silently.
    assert FASTAPI_TELEMETRY.items() <= app._telemetry.items()


def test_probes_get_no_span_or_histogram_point() -> None:
    reader = InMemoryMetricReader()
    meter_provider = MeterProvider(metric_readers=[reader], views=_metric_views())
    tracer_provider, exporter = _in_memory_provider()
    app = FastAPI(
        telemetry={
            **FASTAPI_TELEMETRY,
            "meter_provider": meter_provider,
            "tracer_provider": tracer_provider,
        }
    )

    @app.get("/")
    def _root() -> dict[str, bool]:
        return {"ok": True}

    @app.get("/health")
    def _health() -> dict[str, bool]:
        return {"ok": True}

    @app.get("/ready")
    def _ready() -> dict[str, bool]:
        return {"ok": True}

    with TestClient(app) as client:
        for path in ("/", "/health", "/ready", "/?next=/health"):
            assert client.get(path).status_code == 200

    data = reader.get_metrics_data()
    assert data is not None
    points = [
        point
        for rm in data.resource_metrics
        for sm in rm.scope_metrics
        for metric in sm.metrics
        if metric.name == "http.server.request.duration"
        for point in metric.data.data_points
        if isinstance(point, HistogramDataPoint)
    ]
    assert sum(point.count for point in points) == 2
    assert {(point.attributes or {}).get("http.route") for point in points} == {"/"}
    # The services' view gives the histogram second boundaries (see metrics.py).
    assert all(point.explicit_bounds[0] == 0.001 for point in points)

    server_spans = [
        s for s in exporter.get_finished_spans() if s.kind is SpanKind.SERVER
    ]
    assert len(server_spans) == 2, [s.name for s in server_spans]


def _ancestors(span: ReadableSpan, spans: list[ReadableSpan]) -> list[int]:
    by_id = {s.context.span_id: s for s in spans}
    chain: list[int] = []
    parent = span.parent
    while parent is not None and parent.span_id in by_id:
        chain.append(parent.span_id)
        parent = by_id[parent.span_id].parent
    return chain


def test_server_span_encloses_an_unparented_child_span() -> None:
    """A `record_span` opened with no explicit parent nests under the
    request's server span (through FastAPI's endpoint span).

    This pins the instrumentation *mechanism*. It is deliberately NOT the
    production webhook path: `handle_webhook_cloudevent` re-parents
    `webhook.process` on the dispatcher's message-attribute `traceparent`,
    so in the real services the processing span continues the
    dispatcher's end-to-end trace and the server span sits in a separate
    trace (a documented limitation, see observability.md).
    """
    provider, exporter = _in_memory_provider()
    tracer = provider.get_tracer("test")
    app = FastAPI(telemetry={**FASTAPI_TELEMETRY, "tracer_provider": provider})

    @app.get("/")
    def _handler() -> dict[str, bool]:
        with record_span(tracer, "handler.work"):
            pass
        return {"ok": True}

    with TestClient(app) as client:
        assert client.get("/").status_code == 200

    spans = list(exporter.get_finished_spans())
    server_spans = [s for s in spans if s.kind is SpanKind.SERVER]
    assert len(server_spans) == 1, [s.name for s in spans]
    work = next(s for s in spans if s.name == "handler.work")
    assert server_spans[0].context.span_id in _ancestors(work, spans), (
        "handler.work did not nest under the FastAPI server span"
    )
    assert work.context.trace_id == server_spans[0].context.trace_id


class TestInstrumentSQLAlchemyEngine:
    """Gating, fail-closed, and per-statement span emission."""

    def test_noop_when_tracing_disabled(self, monkeypatch):
        monkeypatch.delenv("ENABLE_OTEL_TRACING", raising=False)
        engine = create_engine("sqlite://")
        with patch(
            "opentelemetry.instrumentation.sqlalchemy.SQLAlchemyInstrumentor"
        ) as mock_instrumentor:
            instrument_sqlalchemy_engine(engine)
        mock_instrumentor.assert_not_called()

    def test_fails_closed_when_instrumentation_raises(self, monkeypatch):
        monkeypatch.setenv("ENABLE_OTEL_TRACING", "true")
        engine = create_engine("sqlite://")
        with patch(
            "opentelemetry.instrumentation.sqlalchemy.SQLAlchemyInstrumentor",
            side_effect=RuntimeError("instrumentation boom"),
        ):
            instrument_sqlalchemy_engine(engine)  # must not raise

    def test_emits_span_per_statement(self, monkeypatch):
        """An instrumented engine emits a span for each executed statement."""
        monkeypatch.setenv("ENABLE_OTEL_TRACING", "true")
        provider, exporter = _in_memory_provider()
        engine = create_engine("sqlite://")

        from opentelemetry.instrumentation.sqlalchemy import SQLAlchemyInstrumentor

        SQLAlchemyInstrumentor().instrument(engine=engine, tracer_provider=provider)
        try:
            with engine.connect() as conn:
                conn.execute(text("SELECT 1"))
        finally:
            # SQLAlchemyInstrumentor is a process singleton — uninstrument
            # so a later test's instrument() call is not skipped as "already
            # instrumented".
            SQLAlchemyInstrumentor().uninstrument()

        span_names = [s.name for s in exporter.get_finished_spans()]
        assert any("SELECT" in name for name in span_names), span_names
