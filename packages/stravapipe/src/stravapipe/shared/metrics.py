"""OpenTelemetry metrics setup for Cloud Run Python services.

Provides setup_metrics() for initializing a MeterProvider that exports over
OTLP to Google Cloud's telemetry endpoint, as the Go services do, and
record_duration() context manager for timing adapter calls.

Graceful degradation: if OTel setup fails, the meter returns no-op
instruments and services continue without metrics.
"""

from collections.abc import Generator
from contextlib import contextmanager
from functools import partial
import os
import time

from opentelemetry.metrics import (
    Histogram,
    Meter,
    get_meter,
    set_meter_provider,
)
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import (
    MetricExporter,
    PeriodicExportingMetricReader,
)
from opentelemetry.sdk.metrics.view import (
    DropAggregation,
    ExplicitBucketHistogramAggregation,
    View,
)
from opentelemetry.sdk.resources import Resource

from stravapipe.shared.logging import get_logger, log_best_effort

logger = get_logger(__name__)

# Export interval matching Cloud Monitoring's minimum resolution
_EXPORT_INTERVAL_MS = 60_000

# Google Cloud's OTLP ingestion endpoint, the one the Go services export to.
# Metrics land as prometheus.googleapis.com/<name>/<kind> on prometheus_target,
# with dots in metric names and label keys kept as written.
_GCP_TELEMETRY_ENDPOINT = "https://telemetry.googleapis.com:443"

# User Application Default Credentials (a local gcloud login) need this scope;
# a Cloud Run service account works with or without it.
_CLOUD_PLATFORM_SCOPE = "https://www.googleapis.com/auth/cloud-platform"

# The telemetry endpoint accepts at most 200 points per export request.
_MAX_EXPORT_BATCH_SIZE = 200

# Extended histogram buckets for `*.duration` metrics. The OTel default tops out
# at 10s, which clipped webhook/end_to_end.duration (CREATE freshness runs past
# 10s — Strava fetch + cold Cloud Run/Neon) and blocked SLO 3 calibration. The
# wildcard view below applies these to every desirelines `.duration` histogram
# so a new one can't silently clip. Mirrors the Go side's extendedDurationBuckets
# in packages/shared/otel/provider.go.
_EXTENDED_DURATION_BUCKETS = [
    1,
    5,
    10,
    25,
    50,
    75,
    100,
    250,
    500,
    750,
    1000,
    2500,
    5000,
    7500,
    10000,
    15000,
    30000,
    60000,
]

# The same boundaries in seconds, for http.server.request.duration, which
# FastAPI's built-in telemetry records in seconds as OpenTelemetry's HTTP
# conventions specify.
_HTTP_SERVER_DURATION_BUCKETS = [b / 1000 for b in _EXTENDED_DURATION_BUCKETS]

# Module-level reference for shutdown.
_meter_provider: MeterProvider | None = None


def _report_duration_metric_failure(phase: str, error: Exception) -> None:
    """Report broken duration instrumentation without risking the operation."""
    log_best_effort(
        partial(
            logger.warning,
            "Duration metric %s failed (%s); operation outcome preserved",
            phase,
            type(error).__name__,
            exc_info=(type(error), error, error.__traceback__),
        )
    )


def _metric_views() -> list[View]:
    """MeterProvider views. Extracted from setup_metrics for testability."""
    return [
        # Drop OTel SDK self-monitoring metrics (otel.sdk.processor.span.*),
        # which BatchSpanProcessor emits in opentelemetry-sdk >= 1.41. Nothing
        # reads them, and every series costs ingestion.
        View(meter_name="opentelemetry-sdk", aggregation=DropAggregation()),
        # Drop the SQLAlchemy connection-pool metrics (db.client.connections.*)
        # that SQLAlchemyInstrumentor (shared/tracing.py) emits. Nothing reads
        # them, and their idle and used series have collided on one identity
        # before, failing every export with "written more frequently than the
        # maximum sampling period". Wildcard so sibling pool metrics stay out
        # too. Remove this drop only with a chart or alert that needs them.
        View(instrument_name="db.client.connections.*", aggregation=DropAggregation()),
        # Resolve every desirelines `*.duration` histogram past the 10s default
        # ceiling (see _EXTENDED_DURATION_BUCKETS). Scoped to our meter because
        # the boundaries are milliseconds, while instrumentation libraries record
        # OpenTelemetry's standard durations in seconds: on those, these bounds
        # would put every request under 1s into the first bucket.
        View(
            meter_name="desirelines.io",
            instrument_name="*.duration",
            aggregation=ExplicitBucketHistogramAggregation(
                boundaries=_EXTENDED_DURATION_BUCKETS
            ),
        ),
        View(
            instrument_name="http.server.request.duration",
            aggregation=ExplicitBucketHistogramAggregation(
                boundaries=_HTTP_SERVER_DURATION_BUCKETS
            ),
        ),
    ]


def _otel_enabled(flag: str) -> bool:
    """True when an ``ENABLE_OTEL_*`` env flag is set to "true" (case-insensitive)."""
    return os.environ.get(flag, "").lower() == "true"


def _merge_service_name(base: Resource, service_name: str) -> Resource:
    """Merge an explicit ``service.name`` onto ``base`` so it wins on conflict.

    OTel's ``Resource.merge()`` lets the ``other`` (right-hand) resource win, so
    the explicit attribute must be the argument — otherwise a ``service.name``
    from the GCP detector or env vars (``OTEL_SERVICE_NAME`` / ``K_SERVICE``)
    clobbers ours, blanking per-service attribution in Cloud Monitoring / Cloud
    Trace.
    """
    return base.merge(Resource.create({"service.name": service_name}))


def _project_attributes() -> dict[str, str]:
    """``gcp.project_id`` and ``cloud.account.id`` from the project env vars.

    Mirrors the Go provider (``setup`` in packages/shared/otel/provider.go),
    which names the project on the resource from ``GCP_PROJECT_ID``, falling
    back to ``GOOGLE_CLOUD_PROJECT``, instead of leaving it to the credentials.
    """
    project_id = os.environ.get("GCP_PROJECT_ID") or os.environ.get(
        "GOOGLE_CLOUD_PROJECT"
    )
    if not project_id:
        return {}
    return {"gcp.project_id": project_id, "cloud.account.id": project_id}


def build_gcp_resource(service_name: str) -> Resource:
    """Build the OTel ``Resource`` for a GCP Cloud Run service.

    Detects GCP environment attributes, then merges the project attributes
    (see ``_project_attributes``) and an explicit ``service.name``, which win
    on conflict (see ``_merge_service_name``). Shared by ``setup_metrics`` here
    and ``setup_tracing`` in tracing.py so both providers report the same
    resource.

    On Cloud Run the detector supplies ``faas.instance`` and ``cloud.region``,
    which the telemetry endpoint maps to ``prometheus_target``'s required
    ``instance`` and ``location`` labels; ``service.name`` becomes ``job``.

    The GCP detector import is deferred to keep the dependency optional; an
    ImportError propagates to the caller's setup ``try/except`` → no-op provider.
    """
    from opentelemetry.resourcedetector.gcp_resource_detector import (  # noqa: PLC0415
        GoogleCloudResourceDetector,
    )

    detected = (
        GoogleCloudResourceDetector()
        .detect()
        .merge(Resource.create(_project_attributes()))
    )
    return _merge_service_name(detected, service_name)


def _metric_exporter() -> MetricExporter:
    """Build the OTLP metric exporter, mirroring ``newMetricReader`` in
    packages/shared/otel/provider.go.

    When ``OTEL_EXPORTER_OTLP_ENDPOINT`` or ``OTEL_EXPORTER_OTLP_METRICS_ENDPOINT``
    is set, the exporter takes its settings from the environment: point one at
    a local Collector to inspect metrics. Otherwise it sends to Google Cloud's
    telemetry endpoint with Application Default Credentials.

    Imports are deferred like the rest of the optional OTel setup, so a missing
    package sends ``setup_metrics`` down its no-op path.
    """
    from opentelemetry.exporter.otlp.proto.grpc.metric_exporter import (  # noqa: PLC0415
        OTLPMetricExporter,
    )

    if os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT") or os.environ.get(
        "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
    ):
        return OTLPMetricExporter(max_export_batch_size=_MAX_EXPORT_BATCH_SIZE)

    # The OTLP exporter supplies grpcio, and the google-cloud libraries supply
    # google-auth.
    import google.auth  # noqa: PLC0415  # pants: no-infer-dep
    import google.auth.transport.grpc  # noqa: PLC0415  # pants: no-infer-dep
    import google.auth.transport.requests  # noqa: PLC0415  # pants: no-infer-dep
    import grpc  # noqa: PLC0415  # pants: no-infer-dep

    credentials, _ = google.auth.default(scopes=[_CLOUD_PLATFORM_SCOPE])
    # Refreshes the access token before it expires, on each export call.
    auth_plugin = google.auth.transport.grpc.AuthMetadataPlugin(  # type: ignore[no-untyped-call]
        credentials=credentials, request=google.auth.transport.requests.Request()
    )
    channel_credentials = grpc.composite_channel_credentials(
        grpc.ssl_channel_credentials(), grpc.metadata_call_credentials(auth_plugin)
    )
    return OTLPMetricExporter(
        endpoint=_GCP_TELEMETRY_ENDPOINT,
        insecure=False,
        credentials=channel_credentials,
        max_export_batch_size=_MAX_EXPORT_BATCH_SIZE,
    )


def setup_metrics(service_name: str) -> Meter:
    """Initialize OTel metrics, exporting over OTLP (see ``_metric_exporter``).

    Returns a Meter for creating instruments. If ENABLE_OTEL_METRICS is not
    set to "true", or if initialization fails, returns a no-op meter.
    """
    global _meter_provider  # noqa: PLW0603 — module-level singleton referenced by shutdown_metrics

    if not _otel_enabled("ENABLE_OTEL_METRICS"):
        logger.info("OTel metrics disabled (ENABLE_OTEL_METRICS != true)")
        return get_meter("desirelines.io")

    try:
        resource = build_gcp_resource(service_name)
        reader = PeriodicExportingMetricReader(
            _metric_exporter(), export_interval_millis=_EXPORT_INTERVAL_MS
        )

        provider = MeterProvider(
            resource=resource,
            metric_readers=[reader],
            views=_metric_views(),
        )
        set_meter_provider(provider)
        _meter_provider = provider

        logger.info(
            "OTel metrics initialized",
            extra={
                "service": service_name,
                "export_interval_ms": _EXPORT_INTERVAL_MS,
            },
        )
        return provider.get_meter("desirelines.io")

    except Exception:
        logger.warning(
            "OTel metrics setup failed, continuing with no-op meter",
            exc_info=True,
        )
        return get_meter("desirelines.io")


def shutdown_metrics() -> None:
    """Flush pending metrics and shut down the meter provider."""
    global _meter_provider  # noqa: PLW0603 — clearing the singleton set in setup_metrics
    if _meter_provider is not None:
        _meter_provider.shutdown()
        _meter_provider = None


@contextmanager
def record_duration(
    histogram: Histogram | None,
    attributes: dict[str, str] | None = None,
) -> Generator[None]:
    """Context manager that records elapsed time (ms) on a histogram.

    If histogram is None, acts as a no-op (the body still executes).

    Usage::

        with record_duration(pg_hist, {"operation": "insert"}):
            repository.upsert(...)

    On exception, adds result=error; on success, result=success. Timing and
    histogram recording are fail-open: instrumentation cannot alter the body's
    return or exception.
    """
    if histogram is None:
        yield
        return

    try:
        attrs = dict(attributes) if attributes else {}
        start = time.monotonic()
    except Exception as error:
        _report_duration_metric_failure("setup", error)
        yield
        return

    try:
        yield
    except BaseException:
        attrs["result"] = "error"
        try:
            elapsed_ms = (time.monotonic() - start) * 1000
            histogram.record(elapsed_ms, attrs)
        except Exception as error:
            _report_duration_metric_failure("error recording", error)
        raise

    attrs["result"] = "success"
    try:
        elapsed_ms = (time.monotonic() - start) * 1000
        histogram.record(elapsed_ms, attrs)
    except Exception as error:
        _report_duration_metric_failure("success recording", error)
