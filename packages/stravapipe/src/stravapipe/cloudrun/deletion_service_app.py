"""Purge an owner's data after a Strava deauthorization or an account deletion.

See docs/guides/deauthorization-cleanup.md for scope, retries and rollout.
"""

from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from functools import partial

from fastapi import FastAPI, HTTPException, Request
from fastapi.responses import JSONResponse

# The BigQuery client supplies google-auth transitively.
import google.auth  # pants: no-infer-dep
from google.auth.transport.requests import AuthorizedSession  # pants: no-infer-dep
from google.cloud.firestore_v1 import Client as FirestoreClient
from opentelemetry.metrics import Histogram
from opentelemetry.trace import Tracer, get_current_span
from sqlalchemy.orm import Session, sessionmaker

from stravapipe.adapters.firestore.account_deletion import (
    finish_account_deletion,
    purge_account_documents,
    verify_account_deletion,
)
from stravapipe.adapters.firestore.activity_connection import (
    PROVIDER,
    ConnectionConflictError,
    delete_user_documents,
    finalize_connection_cleanup,
    hold_connection_for_cleanup,
    lookup_key,
    validate_generation,
    validate_uid,
    verify_deletion_owner,
)
from stravapipe.adapters.gcp import BigQueryClientWrapper
from stravapipe.adapters.gcp.firebase_auth import delete_login
from stravapipe.adapters.gcp.guarded_analytics import (
    DATASET,
    GUARDED_TABLE_NAMES,
    PROJECTS,
)
from stravapipe.adapters.postgres import SqlAlchemyUnitOfWork
from stravapipe.adapters.postgres._unit_of_work import create_session_factory
from stravapipe.application.deletion import LIVE_ACTIVITIES_TABLE, BQUserDeletionService
from stravapipe.cloudrun._lifespan import shutdown_app_resources
from stravapipe.cloudrun._request_context import (
    PubSubRequestContext,
    bootstrap_pubsub_request,
)
from stravapipe.config import load_deletion_service_config
from stravapipe.config.deletion import DeletionServiceConfig
from stravapipe.domain.ownership import ActivityOwner, ActivityOwnershipError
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
    FASTAPI_TELEMETRY,
    instrument_sqlalchemy_engine,
    record_span,
    setup_tracing,
)

logger = setup_logging(__name__)


@dataclass
class DeletionResult:
    """Track store outcomes for one deauthorization delivery."""

    user_id: str
    pg_deleted: int = 0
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
    conflicts: tuple[type[Exception], ...] = (ActivityOwnershipError,),
) -> None:
    """Trace and time a store's cleanup, recording failures for retry."""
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
    except conflicts:
        # An ownership conflict must stop the remaining stores, unlike a retryable failure.
        raise
    except Exception:
        result.errors.append(store_name)
        logger.exception("%s deletion failed for user %s", store_name, result.user_id)


@dataclass
class _DeletionDeps:
    """Store clients and telemetry for cleanup."""

    session_factory: sessionmaker[Session]
    bq_service: BQUserDeletionService
    firestore_client: FirestoreClient
    tracer: Tracer | None
    deletion_hist: Histogram | None
    delete_account_login: Callable[[str], bool]
    delete_login: Callable[[str], bool] | None = None


def _delete_all_stores(
    result: DeletionResult,
    deps: _DeletionDeps,
    owner: ActivityOwner,
    correlation_id: str,
    event_time: int,
) -> None:
    """Delete the whole account, collecting failures for retry.

    Firestore goes last: its transaction removes the registry pair that authorizes
    this cleanup, or replaces it with a retry receipt if an earlier step failed.
    """

    def _do_postgres() -> None:
        with SqlAlchemyUnitOfWork(deps.session_factory) as uow:
            result.pg_deleted = uow.activities.delete_by_user(
                owner.uid, connection=owner
            )
            uow.commit()
        logger.info(
            "Deleted %d activities from PostgreSQL for user %s",
            result.pg_deleted,
            owner.uid,
        )

    def _do_bigquery() -> None:
        result.bq_live_deleted = deps.bq_service.run(
            owner.subject, correlation_id, event_time
        )

    def _do_login(delete: Callable[[str], bool]) -> None:
        outcome = "deleted" if delete(owner.uid) else "was already gone"
        logger.info("Firebase Auth login %s", outcome)

    def _do_firestore_docs() -> None:
        result.firestore_user_docs_deleted = delete_user_documents(
            deps.firestore_client,
            owner.uid,
            owner.subject,
            generation=owner.generation,
            retry_pending=result.has_errors,
        )

    _try_delete_step(result, deps.tracer, deps.deletion_hist, "postgres", _do_postgres)
    _try_delete_step(result, deps.tracer, deps.deletion_hist, "bigquery", _do_bigquery)
    if deps.delete_login is not None:
        _try_delete_step(
            result,
            deps.tracer,
            deps.deletion_hist,
            "firebase_auth",
            partial(_do_login, deps.delete_login),
        )
    _try_delete_step(
        result,
        deps.tracer,
        deps.deletion_hist,
        "firestore_docs",
        _do_firestore_docs,
    )


def _delete_connection(
    result: DeletionResult,
    deps: _DeletionDeps,
    owner: ActivityOwner,
    purge_guarded_analytics: Callable[[ActivityOwner], str],
) -> bool:
    """Keep the exact registry claim held until the downstream purges commit."""
    generation = owner.generation
    if generation is None:
        raise ConnectionConflictError("connection cleanup requires a V2 delivery")
    # Do not stop ingestion for an owner if the writer fence has not been enabled.
    with SqlAlchemyUnitOfWork(deps.session_factory) as uow:
        uow.activities.require_connection_write_enforcement()
    if not hold_connection_for_cleanup(
        deps.firestore_client, owner.uid, owner.subject, generation=generation
    ):
        return False

    get_current_span().set_attribute("desirelines.user_id", owner.uid)

    def purge_postgres() -> None:
        # This UoW uses the deletion login. It closes the binding via the
        # scoped SQL function rather than acquiring the ingestion write guard.
        with SqlAlchemyUnitOfWork(deps.session_factory) as uow:
            deleted = uow.activities.purge_connection(owner)
            uow.commit()
        result.pg_deleted = deleted

    def purge_analytics() -> None:
        job_id = purge_guarded_analytics(owner)
        logger.info("Guarded analytics cleanup committed", extra={"job_id": job_id})

    def finalize_hold() -> None:
        if finalize_connection_cleanup(
            deps.firestore_client, owner.uid, owner.subject, generation=generation
        ):
            logger.info("Released the disconnect hold")

    for store, work in (
        ("postgres", purge_postgres),
        ("bigquery", purge_analytics),
        ("firestore_docs", finalize_hold),
    ):
        _try_delete_step(result, deps.tracer, deps.deletion_hist, store, work)
        if result.has_errors:
            break
    return True


def _delete_account(result: DeletionResult, deps: _DeletionDeps) -> bool:
    """Delete an account that has no provider, keeping its record until the end.

    The login goes after the data and before the record that authorizes a retry.
    BigQuery is skipped: its rows are keyed by athlete, and the provider's own
    cleanup removes them.
    """
    uid = result.user_id
    if not verify_account_deletion(deps.firestore_client, uid):
        return False
    get_current_span().set_attribute("desirelines.user_id", uid)

    def purge_postgres() -> None:
        with SqlAlchemyUnitOfWork(deps.session_factory) as uow:
            uow.activities.require_no_connection(uid)
            deleted = uow.activities.delete_by_user(uid)
            uow.commit()
        result.pg_deleted = deleted

    def purge_documents() -> None:
        result.firestore_user_docs_deleted = purge_account_documents(
            deps.firestore_client, uid
        )

    def purge_login() -> None:
        outcome = "deleted" if deps.delete_account_login(uid) else "was already gone"
        logger.info("Firebase Auth login %s", outcome)

    for store, work in (
        ("postgres", purge_postgres),
        ("firestore_docs", purge_documents),
        ("firebase_auth", purge_login),
        (
            "account_record",
            partial(finish_account_deletion, deps.firestore_client, uid),
        ),
    ):
        _try_delete_step(
            result,
            deps.tracer,
            deps.deletion_hist,
            store,
            work,
            conflicts=(ActivityOwnershipError, ConnectionConflictError),
        )
        if result.has_errors:
            break
    return True


def _requested_account(req: PubSubRequestContext) -> str:
    attrs = req.message_attributes
    uid = attrs.get("account_deletion_uid", "")
    if attrs.get("account_deletion_version") != "1" or req.event_data != {}:
        raise HTTPException(422, "Unsupported account deletion request")
    try:
        validate_uid(uid)
    except ValueError as error:
        raise HTTPException(422, "Missing or invalid account deletion UID") from error
    return uid


def _captured_owner(req: PubSubRequestContext) -> ActivityOwner:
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
        version == "2" and generation is None
    ):
        raise HTTPException(422, "Invalid deauthorization generation")
    try:
        validate_uid(uid)
        lookup_key(subject)
        if generation is not None:
            validate_generation(generation)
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
    return ActivityOwner(uid, subject, generation)


def _configure_guarded_cleanup(
    config: DeletionServiceConfig, client: BigQueryClientWrapper
) -> Callable[[ActivityOwner], str] | None:
    if not config.enable_connection_scoped_cleanup:
        return None
    environment = next(
        (env for env, project in PROJECTS.items() if project == config.project_id), None
    )
    if environment is None or config.bq_dataset != DATASET:
        raise ValueError("connection cleanup requires a guarded analytics target")
    return partial(client.purge_guarded_connection, environment=environment)


def _delete_login_with_default_credentials(project_id: str, uid: str) -> bool:
    # Read credentials on use: local development has none and never gets here.
    credentials, _ = google.auth.default(
        scopes=["https://www.googleapis.com/auth/cloud-platform"]
    )
    session = AuthorizedSession(credentials)  # type: ignore[no-untyped-call]
    return delete_login(session, project_id, uid)


def _configure_login_deletion(
    config: DeletionServiceConfig,
) -> tuple[Callable[[str], bool], Callable[[str], bool] | None]:
    """Return login deletion for account requests, and for a legacy disconnect.

    The flag covers only the second. An account request always deletes the login.
    """
    delete = partial(_delete_login_with_default_credentials, config.project_id)
    return delete, delete if config.enable_legacy_login_deletion else None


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
        app.state.purge_guarded_analytics = _configure_guarded_cleanup(
            config, bq_client
        )
        logger.info("BigQuery deletion service initialized")

        app.state.delete_account_login, app.state.delete_login = (
            _configure_login_deletion(config)
        )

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

        # SQLAlchemy statement spans on the pooled engine, once the tracer
        # provider and the engine exist. FASTAPI_TELEMETRY on the app gives
        # each request its server span and http.server.request.duration.
        instrument_sqlalchemy_engine(app.state.db_engine)

        yield
    except Exception:
        logger.exception("Application lifecycle error")
        raise
    finally:
        shutdown_app_resources(app)


app = FastAPI(
    title="Deletion Service",
    description="Processes confirmed Strava deauthorization",
    lifespan=lifespan,
    telemetry=FASTAPI_TELEMETRY,
)


register_health_route(app)


@app.get("/ready")
async def ready(request: Request) -> JSONResponse:
    """Readiness probe: verifies BigQuery and Firestore. Hit hourly by Cloud Scheduler."""
    bq_client = request.app.state.bq_client
    # A purged table rather than the dataset: the service's BigQuery grants may
    # be table-scoped (see check_bigquery).
    dataset = request.app.state.bq_dataset
    if request.app.state.purge_guarded_analytics is None:
        bigquery_probes = {"bigquery": LIVE_ACTIVITIES_TABLE}
    else:
        bigquery_probes = {table: table for table in GUARDED_TABLE_NAMES}
    probes: dict[str, Callable[[], Awaitable[None]]] = {
        name: partial(check_bigquery, bq_client, f"{dataset}.{table}")
        for name, table in bigquery_probes.items()
    }
    probes["firestore"] = partial(check_firestore, request.app.state.firestore_client)
    checks = await run_checks(probes, timeout=request.app.state.readiness_timeout)
    return build_ready_response(checks)


def _deletion_deps(request: Request) -> _DeletionDeps:
    state = request.app.state
    return _DeletionDeps(
        session_factory=state.session_factory,
        bq_service=state.bq_deletion_service,
        firestore_client=state.firestore_client,
        tracer=state.tracer,
        deletion_hist=state.deletion_histogram,
        delete_account_login=state.delete_account_login,
        delete_login=state.delete_login,
    )


def _report_outcome(request: Request, result: DeletionResult, kind: str) -> None:
    """Count the attempt, and fail the delivery if any store needs a retry."""
    if request.app.state.deletion_counter:
        request.app.state.deletion_counter.add(
            1, {"result": "partial_failure" if result.has_errors else "success"}
        )
    if result.has_errors:
        logger.error("%s failed for user %s: %s", kind, result.user_id, result.errors)
        raise HTTPException(500, f"Partial deletion failure: {result.errors}")


def _run_account_deletion(
    request: Request, req: PubSubRequestContext
) -> UserDeletionResponse:
    result = DeletionResult(user_id=_requested_account(req))
    found = _delete_account(result, _deletion_deps(request))
    if found:
        _report_outcome(request, result, "Account deletion")
        logger.info(
            "Account deletion complete for user %s",
            result.user_id,
            extra={
                "cleanup_scope": "account",
                "pg_deleted": result.pg_deleted,
                "firestore_docs_deleted": result.firestore_user_docs_deleted,
            },
        )
    else:
        logger.info("Account was already deleted")
    return UserDeletionResponse(
        status=ResponseStatus.DELETED if found else ResponseStatus.SKIPPED,
        correlation_id=req.correlation_id,
        user_id=result.user_id,
        pg_deleted=result.pg_deleted,
        bq_live_deleted=0,
    )


@app.post("/account-deletion")
async def handle_account_deletion(request: Request) -> UserDeletionResponse:
    """Delete an account that has no provider.

    The API gateway can publish to this route's topic, so nothing here may accept
    an ownership claim from the message. "/" does, and only the dispatcher and
    operators can publish there.
    """
    try:
        req = await bootstrap_pubsub_request(request)
        with record_span(
            request.app.state.tracer,
            "deletion.process",
            attributes=req.span_attrs,
            parent_context=req.parent_context,
        ):
            return _run_account_deletion(request, req)
    except HTTPException:
        raise
    except (ConnectionConflictError, ActivityOwnershipError) as err:
        logger.warning("Account deletion refused (%s)", err)
        raise HTTPException(409, "Account deletion refused") from err
    except Exception as err:
        logger.exception("Unexpected error")
        raise HTTPException(500, "An internal server error occurred.") from err


@app.post("/")
async def handle_deauth_event(request: Request) -> UserDeletionResponse:
    """Check the captured owner and retry incomplete cleanup via Pub/Sub."""

    try:
        # bootstrap_pubsub_request sets a fallback correlation_id on the
        # contextvar as its first step, so logging in the except blocks below
        # carries one even if it raises before parsing completes.
        req = await bootstrap_pubsub_request(request)
        context = req.context
        event_data = req.event_data
        correlation_id = req.correlation_id

        tracer = request.app.state.tracer

        # Cloud Logging uses the active span to link entries to the trace.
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

            owner = _captured_owner(req)
            user_id = owner.uid
            result = DeletionResult(user_id=user_id)
            deps = _deletion_deps(request)
            purge_guarded_analytics = request.app.state.purge_guarded_analytics
            if purge_guarded_analytics is not None:
                authorized = _delete_connection(
                    result,
                    deps,
                    owner,
                    purge_guarded_analytics,
                )
            else:
                authorized = verify_deletion_owner(
                    deps.firestore_client,
                    user_id,
                    owner.subject,
                    generation=owner.generation,
                )
                if authorized:
                    get_current_span().set_attribute("desirelines.user_id", user_id)
                    _delete_all_stores(
                        result,
                        deps,
                        owner,
                        correlation_id,
                        event_data.get("event_time", 0),
                    )
            if not authorized:
                # A redelivery after a finished cleanup lands here, but so would a
                # wrongly captured generation, which leaves data in place. Count it
                # so the two can be told apart from "nothing happened".
                if request.app.state.deletion_counter:
                    request.app.state.deletion_counter.add(1, {"result": "skipped"})
                logger.info(
                    "No matching ownership record for deauthorization of user %s",
                    user_id,
                )
                return UserDeletionResponse(
                    status=ResponseStatus.SKIPPED,
                    correlation_id=correlation_id,
                    user_id=user_id,
                    pg_deleted=0,
                    bq_live_deleted=0,
                )

            _report_outcome(request, result, "Deauthorization cleanup")

            cleanup_details = {
                "cleanup_scope": "connection",
                "pg_deleted": result.pg_deleted,
            }
            if purge_guarded_analytics is None:
                cleanup_details.update(
                    cleanup_scope="legacy_account",
                    bq_live_deleted=result.bq_live_deleted,
                    firestore_docs_deleted=result.firestore_user_docs_deleted,
                )
            logger.info(
                "Deauthorization cleanup complete for user %s",
                user_id,
                extra=cleanup_details,
            )

            return UserDeletionResponse(
                status=ResponseStatus.DELETED,
                correlation_id=correlation_id,
                user_id=user_id,
                pg_deleted=result.pg_deleted,
                bq_live_deleted=result.bq_live_deleted,
            )

    except HTTPException:
        raise
    except (ConnectionConflictError, ActivityOwnershipError) as err:
        logger.warning("Deauthorization ownership conflict (%s)", err)
        raise HTTPException(409, "Deauthorization ownership conflict") from err
    except Exception as err:
        logger.exception("Unexpected error")
        raise HTTPException(
            status_code=500, detail="An internal server error occurred."
        ) from err
