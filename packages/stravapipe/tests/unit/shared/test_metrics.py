"""Unit tests for the shared metrics module: views, resource, exporter, setup."""

import io
import logging
from unittest.mock import ANY, MagicMock, patch

# The OTLP exporter supplies grpcio, and the google-cloud libraries supply
# google-auth.
from google.auth.transport.grpc import AuthMetadataPlugin  # pants: no-infer-dep
import grpc  # pants: no-infer-dep
from opentelemetry.exporter.otlp.proto.grpc.metric_exporter import OTLPMetricExporter
from opentelemetry.metrics import Histogram

# Loaded so patch() can resolve the detector's dotted path; build_gcp_resource
# imports it lazily.
import opentelemetry.resourcedetector.gcp_resource_detector  # noqa: F401
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import (
    ConsoleMetricExporter,
    HistogramDataPoint,
    InMemoryMetricReader,
)
from opentelemetry.sdk.resources import Resource
import pytest

from stravapipe.shared import metrics
from stravapipe.shared.metrics import (
    _CLOUD_PLATFORM_SCOPE,
    _EXTENDED_DURATION_BUCKETS,
    _merge_service_name,
    _metric_exporter,
    _metric_views,
    build_gcp_resource,
    record_duration,
    setup_metrics,
    shutdown_metrics,
)

_DETECTOR = (
    "opentelemetry.resourcedetector.gcp_resource_detector.GoogleCloudResourceDetector"
)
_OTLP_ENV = ("OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")
_PROJECT_ENV = ("GCP_PROJECT_ID", "GOOGLE_CLOUD_PROJECT")


def _record_and_get_bounds(
    name: str, value: float, meter_name: str = "desirelines.io"
) -> list[float] | None:
    """Record one value into a histogram and return its exported bucket bounds."""
    reader = InMemoryMetricReader()
    provider = MeterProvider(metric_readers=[reader], views=_metric_views())
    provider.get_meter(meter_name).create_histogram(name).record(value)

    data = reader.get_metrics_data()
    if data is None:
        return None
    for rm in data.resource_metrics:
        for sm in rm.scope_metrics:
            for metric in sm.metrics:
                if metric.name != name:
                    continue
                point = metric.data.data_points[0]
                if isinstance(point, HistogramDataPoint):
                    return list(point.explicit_bounds)
    return None


def test_duration_histogram_gets_extended_buckets() -> None:
    # A `*.duration` histogram must resolve past the 10s default ceiling —
    # otherwise a >10s value (e.g. cold-start webhook freshness) clips and the
    # P95 is unmeasurable (the bug that hid SLO 3's data).
    bounds = _record_and_get_bounds("desirelines.io/webhook/end_to_end.duration", 15000)
    assert bounds is not None, "histogram was not exported"
    assert bounds[-1] == 60000
    assert [float(b) for b in bounds] == [float(b) for b in _EXTENDED_DURATION_BUCKETS]


def test_non_duration_histogram_keeps_default_buckets() -> None:
    # The extended-bucket view is scoped to `*.duration`; other histograms keep
    # the OTel default boundaries (which top out at 10s).
    bounds = _record_and_get_bounds("desirelines.io/test/widget.count", 15000)
    assert bounds is not None
    assert bounds[-1] != 60000


def test_another_meters_duration_histogram_keeps_default_buckets() -> None:
    # The millisecond boundaries are for our own histograms: a library's
    # `.duration` histogram may be in seconds.
    bounds = _record_and_get_bounds("library.operation.duration", 0.2, "some.library")
    assert bounds is not None
    assert bounds[-1] != 60000


def test_http_server_request_duration_gets_second_buckets() -> None:
    bounds = _record_and_get_bounds("http.server.request.duration", 0.2, "fastapi")
    assert bounds == [float(b) / 1000 for b in _EXTENDED_DURATION_BUCKETS]
    assert bounds[0] == 0.001
    assert bounds[-1] == 60


def test_connection_pool_metrics_are_dropped() -> None:
    # SQLAlchemyInstrumentor's db.client.connections.* metrics are dropped: Cloud
    # Monitoring rejects them every export (duplicate-series INVALID_ARGUMENT),
    # producing gRPC traceback noise and no usable data. The wildcard view must
    # suppress them so nothing reaches the reader.
    reader = InMemoryMetricReader()
    provider = MeterProvider(metric_readers=[reader], views=_metric_views())
    provider.get_meter("desirelines.io").create_up_down_counter(
        "db.client.connections.usage"
    ).add(1, {"state": "idle"})

    data = reader.get_metrics_data()
    exported = [
        metric.name
        for rm in (data.resource_metrics if data else [])
        for sm in rm.scope_metrics
        for metric in sm.metrics
    ]
    assert "db.client.connections.usage" not in exported


def test_merge_service_name_explicit_wins_over_detected() -> None:
    # The explicit service.name must override one the GCP detector already
    # carries (the metrics-side bug: a left-side merge let the detector win and
    # blanked per-service attribution). Mirrors the setup_tracing invariant.
    detected = Resource.create(
        {"service.name": "detected-by-gcp", "cloud.provider": "gcp"}
    )
    merged = _merge_service_name(detected, "desirelines-postgres-writer")

    assert merged.attributes["service.name"] == "desirelines-postgres-writer"
    # Non-conflicting detector attributes survive the merge.
    assert merged.attributes["cloud.provider"] == "gcp"


def test_record_duration_records_success_without_mutating_input() -> None:
    histogram = MagicMock(spec=Histogram)
    attributes = {"operation": "insert"}

    with (
        patch(
            "stravapipe.shared.metrics.time.monotonic",
            side_effect=[10.0, 10.25],
        ),
        record_duration(histogram, attributes),
    ):
        pass

    histogram.record.assert_called_once_with(
        250.0,
        {"operation": "insert", "result": "success"},
    )
    assert attributes == {"operation": "insert"}


def test_record_duration_records_error_and_preserves_body_exception() -> None:
    histogram = MagicMock(spec=Histogram)
    operation_error = ValueError("write failed")

    with (
        patch(
            "stravapipe.shared.metrics.time.monotonic",
            side_effect=[10.0, 10.5],
        ),
        pytest.raises(ValueError, match="write failed") as caught,
        record_duration(histogram, {"operation": "insert"}),
    ):
        raise operation_error

    assert caught.value is operation_error
    histogram.record.assert_called_once_with(
        500.0,
        {"operation": "insert", "result": "error"},
    )


def test_record_duration_success_is_preserved_when_histogram_fails(
    caplog: pytest.LogCaptureFixture,
) -> None:
    histogram = MagicMock(spec=Histogram)
    histogram.record.side_effect = RuntimeError("metrics unavailable")
    executions = 0

    with caplog.at_level(logging.WARNING), record_duration(histogram):
        executions += 1

    assert executions == 1
    assert "operation outcome preserved" in caplog.text


def test_record_duration_body_exception_wins_when_histogram_also_fails() -> None:
    histogram = MagicMock(spec=Histogram)
    histogram.record.side_effect = RuntimeError("metrics unavailable")
    operation_error = ValueError("write failed")

    with (
        pytest.raises(ValueError, match="write failed") as caught,
        record_duration(histogram),
    ):
        raise operation_error

    assert caught.value is operation_error


def test_record_duration_body_exception_wins_when_teardown_clock_fails() -> None:
    histogram = MagicMock(spec=Histogram)
    operation_error = ValueError("write failed")

    with (
        patch(
            "stravapipe.shared.metrics.time.monotonic",
            side_effect=[10.0, RuntimeError("clock unavailable")],
        ),
        pytest.raises(ValueError, match="write failed") as caught,
        record_duration(histogram),
    ):
        raise operation_error

    assert caught.value is operation_error
    histogram.record.assert_not_called()


def test_record_duration_logging_failure_does_not_resurface_metric_failure() -> None:
    histogram = MagicMock(spec=Histogram)
    histogram.record.side_effect = RuntimeError("metrics unavailable")

    with (
        patch(
            "stravapipe.shared.metrics.logger.warning",
            side_effect=RuntimeError("logging unavailable"),
        ),
        record_duration(histogram),
    ):
        pass


def test_record_duration_setup_failure_is_fail_open() -> None:
    histogram = MagicMock(spec=Histogram)
    executions = 0

    with (
        patch(
            "stravapipe.shared.metrics.time.monotonic",
            side_effect=RuntimeError("clock unavailable"),
        ),
        record_duration(histogram),
    ):
        executions += 1

    assert executions == 1
    histogram.record.assert_not_called()


@pytest.fixture
def clean_env(monkeypatch: pytest.MonkeyPatch) -> pytest.MonkeyPatch:
    """Start each exporter/resource test with no OTLP or project overrides."""
    for name in (*_OTLP_ENV, *_PROJECT_ENV, "OTEL_EXPORTER_OTLP_INSECURE"):
        monkeypatch.delenv(name, raising=False)
    return monkeypatch


def _cloud_run_detector() -> MagicMock:
    """A detector returning what the GCP detector finds on Cloud Run."""
    detector = MagicMock()
    detector.return_value.detect.return_value = Resource(
        {
            "cloud.platform": "gcp_cloud_run",
            "cloud.region": "us-central1",
            "faas.instance": "instance-1",
            "service.name": "detected-name",
        }
    )
    return detector


@pytest.mark.parametrize(
    ("env", "expected"),
    [
        ({"GCP_PROJECT_ID": "proj-a", "GOOGLE_CLOUD_PROJECT": "proj-b"}, "proj-a"),
        ({"GOOGLE_CLOUD_PROJECT": "proj-b"}, "proj-b"),
    ],
)
def test_resource_names_the_project_and_keeps_cloud_run_identity(
    clean_env: pytest.MonkeyPatch, env: dict[str, str], expected: str
) -> None:
    for name, value in env.items():
        clean_env.setenv(name, value)
    with patch(_DETECTOR, _cloud_run_detector()):
        attributes = build_gcp_resource("desirelines-postgres-writer").attributes

    assert attributes["gcp.project_id"] == expected
    assert attributes["cloud.account.id"] == expected
    assert attributes["service.name"] == "desirelines-postgres-writer"
    # prometheus_target's required instance and location labels come from these.
    assert attributes["faas.instance"] == "instance-1"
    assert attributes["cloud.region"] == "us-central1"


def test_resource_omits_project_attributes_without_project_env(
    clean_env: pytest.MonkeyPatch,
) -> None:
    with patch(_DETECTOR, _cloud_run_detector()):
        attributes = build_gcp_resource("svc").attributes
    assert "gcp.project_id" not in attributes
    assert attributes["service.name"] == "svc"


@pytest.mark.parametrize("variable", _OTLP_ENV)
def test_exporter_follows_the_otlp_env_override_without_google_credentials(
    clean_env: pytest.MonkeyPatch, variable: str
) -> None:
    clean_env.setenv(variable, "http://localhost:4317")
    with patch("google.auth.default", side_effect=AssertionError("no ADC")) as adc:
        exporter = _metric_exporter()
    try:
        assert isinstance(exporter, OTLPMetricExporter)
        assert exporter._endpoint == "localhost:4317"
        assert exporter._insecure is True
        assert exporter._max_export_batch_size == 200
        adc.assert_not_called()
    finally:
        exporter.shutdown()


def test_exporter_defaults_to_google_telemetry_with_adc(
    clean_env: pytest.MonkeyPatch,
) -> None:
    # An env var must not downgrade the Google path to plaintext.
    clean_env.setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
    credentials = MagicMock()
    with (
        patch("google.auth.default", return_value=(credentials, "proj")) as adc,
        patch(
            "grpc.metadata_call_credentials", wraps=grpc.metadata_call_credentials
        ) as call_creds,
    ):
        exporter = _metric_exporter()
    try:
        adc.assert_called_once_with(scopes=[_CLOUD_PLATFORM_SCOPE])
        # Each export call asks the ADC credentials for its auth headers.
        plugin = call_creds.call_args.args[0]
        assert isinstance(plugin, AuthMetadataPlugin)
        plugin(MagicMock(method_name="Export", service_url="https://x"), MagicMock())
        credentials.before_request.assert_called_once_with(
            ANY, "Export", "https://x", ANY
        )
        assert isinstance(exporter, OTLPMetricExporter)
        assert exporter._endpoint == "telemetry.googleapis.com:443"
        assert exporter._insecure is False
        assert isinstance(exporter._credentials, grpc.ChannelCredentials)
        assert exporter._max_export_batch_size == 200
    finally:
        exporter.shutdown()


class TestSetupMetrics:
    """setup_metrics wires the exporter in, and fails open to a no-op meter."""

    def teardown_method(self) -> None:
        shutdown_metrics()

    def test_disabled_returns_noop_meter_without_building_an_exporter(
        self, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        monkeypatch.delenv("ENABLE_OTEL_METRICS", raising=False)
        with patch.object(metrics, "_metric_exporter") as build:
            assert setup_metrics("svc") is not None
        build.assert_not_called()
        assert metrics._meter_provider is None

    def test_enabled_exports_through_the_built_exporter(
        self, monkeypatch: pytest.MonkeyPatch
    ) -> None:
        monkeypatch.setenv("ENABLE_OTEL_METRICS", "true")
        exporter = ConsoleMetricExporter(out=io.StringIO())
        with (
            patch(_DETECTOR, _cloud_run_detector()),
            patch.object(metrics, "_metric_exporter", return_value=exporter),
            # OTel accepts one global provider per process; keep it unset so
            # later tests in the same run see the default.
            patch.object(metrics, "set_meter_provider") as set_global,
        ):
            meter = setup_metrics("desirelines-postgres-writer")
        set_global.assert_called_once_with(metrics._meter_provider)
        meter.create_counter("desirelines.io/postgres_writer/events").add(1)
        assert metrics._meter_provider is not None
        metrics._meter_provider.force_flush()
        assert "desirelines.io/postgres_writer/events" in exporter.out.getvalue()

    def test_exporter_failure_falls_back_to_noop_meter(
        self, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
    ) -> None:
        monkeypatch.setenv("ENABLE_OTEL_METRICS", "true")
        with (
            patch(_DETECTOR, _cloud_run_detector()),
            patch.object(
                metrics, "_metric_exporter", side_effect=RuntimeError("no ADC")
            ),
            caplog.at_level(logging.WARNING),
        ):
            meter = setup_metrics("svc")
        meter.create_counter("x").add(1)
        assert metrics._meter_provider is None
        assert "OTel metrics setup failed" in caplog.text
