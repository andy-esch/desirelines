"""FastAPI application for the user deletion Cloud Run service.

See docs/guides/deauthorization-cleanup.md for cleanup scope and timing.

Triggered by deauth events on the deauth_events Pub/Sub topic. When a user
disconnects the app from Strava, this service deletes their data from all
stores:

- PostgreSQL: activities + routes (CASCADE)
- BigQuery: delete from activities, activities_staging and activities_live.
  The deletion record is the log line, not a retained copy of the data.
- Firestore: OAuth tokens, user profile, config, admission and registry records

All deletions are idempotent. On partial failure, returns 500 to trigger
Pub/Sub retry via dead-letter redelivery.

Does NOT use handle_webhook_cloudevent() since that function hardcodes
object_type == ACTIVITY routing. This service handles athlete deauth events
with a simpler flow: validate the captured owner → delete from all stores.
"""

from collections.abc import AsyncIterator, Callable
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from datetime import datetime
import re

from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import JSONResponse
from google.cloud.firestore_v1 import Client as FirestoreClient
from opentelemetry.metrics import Histogram
from opentelemetry.trace import Tracer, get_current_span
from sqlalchemy.orm import Session, sessionmaker

from stravapipe.adapters.firestore.activity_connection import (
    PROVIDER,
    ConnectionConflictError,
    delete_user_documents,
    lookup_key,
    validate_uid,
    verify_deletion_owner,
)
from stravapipe.adapters.gcp import BigQueryClientWrapper
from stravapipe.adapters.postgres import SqlAlchemyUnitOfWork
from stravapipe.adapters.postgres._unit_of_work import create_session_factory
from stravapipe.application.deletion import BQUserDeletionService
from stravapipe.cloudrun._lifespan import shutdown_app_resources
from stravapipe.cloudrun._request_context import (
    PubSubRequestContext,
    bootstrap_pubsub_request,
)
from stravapipe.config import load_deletion_service_config
from stravapipe.shared.constants import ResponseStatus
from stravapipe.shared.logging import setup_logging
from stravapipe.shared.metrics import record_duration, setup_metrics
from stravapipe.shared.readiness import (
    build_ready_response,
    check_bigquery,
    check_firestore,
    register_health_route,
    run_checks,
)
from stravapipe.shared.responses import UserDeletionResponse
from stravapipe.shared.tracing import (
    instrument_fastapi_app,
    instrument_sqlalchemy_engine,
    record_span,
    setup_tracing,
)

logger = setup_logging(__name__)
_GENERATION = re.compile(
    r"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{0,8}[1-9])?Z", re.ASCII
)


@dataclass
class DeletionResult:
    """Tracks results across all stores for a single user deletion."""

    user_id: str
    pg_deleted: int = 0
    bq_activities_deleted: int = 0
    bq_staging_deleted: int = 0
    bq_live_deleted: int = 0
    firestore_user_docs_deleted: int = 0
    errors: list[str] = field(default_factory=list)

    @property
    def has_errors(self) -> bool:
        return len(self.errors) > 0


def _try_delete_step(
    result: DeletionResult,
    tracer: Tracer | None,
    deletion_hist: Histogram | None,
    store_name: str,
    work: Callable[[], None],
) -> None:
    """Run one per-store deletion step with the shared span/duration/error frame.

    Each store deletion follows the same shape: open a span tagged with
    `deletion.<store>`, time it on the deletion histogram, run the store-
    specific work, and on failure record the error onto the shared
    DeletionResult so downstream stores still get a chance to run. Pulled out
    of handle_deauth_event so the orchestrator stays under ruff's branch /
    statement caps and per-store logic is unit-testable in isolation.
    """
    try:
        with (
            record_span(
                tracer,
                f"deletion.{store_name}",
                {"desirelines.user_id": result.user_id},
            ),
            record_duration(deletion_hist, {"store": store_name}),
        ):
            work()
    except Exception as e:
        result.errors.append(f"{store_name}: {e}")
        logger.exception("%s deletion failed for user %s", store_name, result.user_id)


@dataclass
class _DeletionDeps:
    """Bundles the per-store clients + telemetry handles needed by
    _delete_all_stores. Exists only to keep the orchestrator's signature
    short — there's no behavior here."""

    session_factory: sessionmaker[Session]
    bq_service: BQUserDeletionService
    firestore_client: FirestoreClient
    tracer: Tracer | None
    deletion_hist: Histogram | None


def _delete_all_stores(
    result: DeletionResult,
    deps: _DeletionDeps,
    subject: str,
    correlation_id: str,
    event_time: int,
    generation: str | None,
) -> None:
    """Run each idempotent deletion step and collect failures for retry."""
    user_id = result.user_id

    def _do_postgres() -> None:
        uow = SqlAlchemyUnitOfWork(deps.session_factory)
        with uow:
            result.pg_deleted = uow.activities.delete_by_user(user_id)
            uow.commit()
        logger.info(
            "Deleted %d activities from PostgreSQL for user %s",
            result.pg_deleted,
            user_id,
        )

    def _do_bigquery() -> None:
        bq_result = deps.bq_service.run(subject, correlation_id, event_time)
        result.bq_activities_deleted = bq_result.activities_deleted
        result.bq_staging_deleted = bq_result.staging_deleted
        result.bq_live_deleted = bq_result.live_deleted

    def _do_firestore_docs() -> None:
        result.firestore_user_docs_deleted = delete_user_documents(
            deps.firestore_client,
            user_id,
            subject,
            generation=generation,
            retry_pending=result.has_errors,
        )

    _try_delete_step(result, deps.tracer, deps.deletion_hist, "postgres", _do_postgres)
    _try_delete_step(result, deps.tracer, deps.deletion_hist, "bigquery", _do_bigquery)
    _try_delete_step(
        result,
        deps.tracer,
        deps.deletion_hist,
        "firestore_docs",
        _do_firestore_docs,
    )


def _captured_owner(req: PubSubRequestContext) -> tuple[str, str, str | None]:
    event = req.event_data
    if not isinstance(event, dict):
        raise HTTPException(422, "Expected a deauthorization event object")
    attrs = req.message_attributes
    uid = attrs.get("deletion_owner_uid", "")
    subject = attrs.get("deletion_owner_subject", "")
    version = attrs.get("deletion_owner_version")
    generation = attrs.get("deletion_owner_generation")
    if version not in {"1", "2"} or attrs.get("deletion_owner_provider") != PROVIDER:
        raise HTTPException(422, "Unsupported deauthorization ownership")
    if (version == "1" and generation is not None) or (
        version == "2"
        and (generation is None or _GENERATION.fullmatch(generation) is None)
    ):
        raise HTTPException(422, "Invalid deauthorization generation")
    try:
        validate_uid(uid)
        lookup_key(subject)
        if generation is not None:
            # Validate the date and preserve the original nanosecond string.
            datetime.fromisoformat(generation)
    except ValueError as error:
        raise HTTPException(
            422, "Missing or invalid deauthorization ownership"
        ) from error
    owner_id = event.get("owner_id")
    if (
        type(owner_id) is not int
        or str(owner_id) != subject
        or event.get("object_type") != "athlete"
        or event.get("aspect_type") not in ("update", "delete")
        or event.get("raw_activity") is not None
    ):
        raise HTTPException(
            422, "Deauthorization event does not match captured owner_id"
        )
    return uid, subject, generation


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    """Initialize shared resources on startup and ensure clean shutdown."""
    try:
        config = load_deletion_service_config()
        logger.info("Deletion service configuration validated successfully")

        # PostgreSQL
        app.state.db_engine, app.state.session_factory = create_session_factory(
            config.postgres_connection_string
        )
        logger.info("PostgreSQL session factory initialized")

        # BigQuery
        bq_client = BigQueryClientWrapper(project_id=config.project_id)
        app.state.bq_client = bq_client
        app.state.bq_dataset = config.bq_dataset
        app.state.bq_deletion_service = BQUserDeletionService(
            bq_client, dataset_id=config.bq_dataset
        )
        logger.info("BigQuery deletion service initialized")

        # Firestore
        firestore_client = FirestoreClient(
            project=config.project_id,
            database=config.firestore_database,
        )
        app.state.firestore_client = firestore_client
        logger.info("Firestore client initialized")

        app.state.readiness_timeout = config.readiness_timeout

        # OTel metrics
        meter = setup_metrics("desirelines-deletion-service")
        app.state.deletion_histogram = meter.create_histogram(
            "desirelines.io/deletion/operation.duration",
            unit="ms",
            description="User deletion operation duration",
        )
        app.state.deletion_counter = meter.create_counter(
            "desirelines.io/deletion/events",
            description="User deletion events processed",
        )

        # Initialize OTel tracing
        app.state.tracer = setup_tracing("desirelines-deletion-service")

        # FastAPI server span + http.server.* metrics; SQLAlchemy
        # statement spans on the pooled engine. After both OTel providers
        # and the engine exist.
        instrument_fastapi_app(app)
        instrument_sqlalchemy_engine(app.state.db_engine)

        yield
    except Exception:
        logger.exception("Application lifecycle error")
        raise
    finally:
        shutdown_app_resources(app)


app = FastAPI(
    title="Deletion Service",
    description="Deletes all user data on Strava deauthorization",
    lifespan=lifespan,
)


register_health_route(app)


@app.get("/ready")
async def ready(request: Request) -> JSONResponse:
    """Readiness probe — verifies BigQuery and Firestore. Hit hourly by Cloud Scheduler."""
    bq_client = request.app.state.bq_client
    dataset_id = request.app.state.bq_dataset
    firestore_client = request.app.state.firestore_client
    checks = await run_checks(
        {
            "bigquery": lambda: check_bigquery(bq_client, dataset_id),
            "firestore": lambda: check_firestore(firestore_client),
        },
        timeout=request.app.state.readiness_timeout,
    )
    return build_ready_response(checks)


@app.post("/")
async def handle_deauth_event(request: Request) -> UserDeletionResponse:
    """Handle deauth event from Pub/Sub.

    Deletes user data from all stores. Proceeds through all stores even if
    one fails — all deletions are idempotent, so retries are safe.
    If any deletion fails, raises 500 to trigger Pub/Sub retry.
    """

    try:
        # bootstrap_pubsub_request sets a fallback correlation_id on the
        # contextvar as its first step, so logging in the except blocks below
        # carries one even if it raises before parsing completes.
        req = await bootstrap_pubsub_request(request)
        context = req.context
        event_data = req.event_data
        correlation_id = req.correlation_id

        tracer = request.app.state.tracer

        # IMPORTANT: The span must wrap ALL log statements below. The
        # google-cloud-logging library reads the active OTel span and
        # populates trace/spanId/traceSampled on each log entry. Logs
        # emitted outside this block will not be linked to the trace in
        # Cloud Trace and will be invisible when viewing "Show logs" on
        # a trace. If you add new log lines, keep them inside this span.
        with record_span(
            tracer,
            "deletion.process",
            attributes=req.span_attrs,
            parent_context=req.parent_context,
        ):
            logger.info(
                "Received deauth CloudEvent",
                extra={
                    "event_type": context.event_type,
                    "event_id": context.event_id,
                    "pubsub_message_id": context.pubsub_message_id,
                    "delivery_attempt": context.delivery_attempt,
                },
            )

            user_id, subject, generation = _captured_owner(req)
            if not verify_deletion_owner(
                request.app.state.firestore_client,
                user_id,
                subject,
                generation=generation,
            ):
                logger.info(
                    "No active generation or pending receipt for deauthorization"
                )
                return UserDeletionResponse(
                    status=ResponseStatus.SKIPPED,
                    correlation_id=correlation_id,
                    user_id=user_id,
                    pg_deleted=0,
                    bq_activities_deleted=0,
                    bq_staging_deleted=0,
                    bq_live_deleted=0,
                )
            event_time = event_data.get("event_time", 0)
            result = DeletionResult(user_id=user_id)

            # Set user_id on span now that we know it.
            get_current_span().set_attribute("desirelines.user_id", user_id)

            deps = _DeletionDeps(
                session_factory=request.app.state.session_factory,
                bq_service=request.app.state.bq_deletion_service,
                firestore_client=request.app.state.firestore_client,
                tracer=tracer,
                deletion_hist=request.app.state.deletion_histogram,
            )
            _delete_all_stores(
                result, deps, subject, correlation_id, event_time, generation
            )

            # Record metric
            if request.app.state.deletion_counter:
                request.app.state.deletion_counter.add(
                    1,
                    {
                        "result": "partial_failure" if result.has_errors else "success",
                    },
                )

            if result.has_errors:
                logger.error(
                    "User deletion partially failed for user %s: %s",
                    user_id,
                    result.errors,
                )
                raise HTTPException(  # noqa: TRY301 — FastAPI idiom; passthrough via `except HTTPException: raise` preserves 500 status
                    status_code=500,
                    detail=f"Partial deletion failure: {result.errors}",
                )

            logger.info(
                "User deletion complete for user %s",
                user_id,
                extra={
                    "pg_deleted": result.pg_deleted,
                    "bq_activities_deleted": result.bq_activities_deleted,
                    "bq_staging_deleted": result.bq_staging_deleted,
                    "bq_live_deleted": result.bq_live_deleted,
                    "firestore_docs_deleted": result.firestore_user_docs_deleted,
                },
            )

            return UserDeletionResponse(
                status=ResponseStatus.DELETED,
                correlation_id=correlation_id,
                user_id=user_id,
                pg_deleted=result.pg_deleted,
                bq_activities_deleted=result.bq_activities_deleted,
                bq_staging_deleted=result.bq_staging_deleted,
                bq_live_deleted=result.bq_live_deleted,
            )

    except HTTPException:
        raise
    except ConnectionConflictError as err:
        logger.warning("Deauthorization ownership conflicts with the registry")
        raise HTTPException(409, "Deauthorization ownership conflict") from err
    except Exception as err:
        logger.exception("Unexpected error")
        raise HTTPException(
            status_code=500, detail="An internal server error occurred."
        ) from err
