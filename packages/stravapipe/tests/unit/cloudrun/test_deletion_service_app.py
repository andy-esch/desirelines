"""Unit tests for deletion_service_app FastAPI endpoints."""

import base64
import json
from pathlib import Path
from unittest.mock import MagicMock, call, patch

from fastapi.testclient import TestClient
import pytest

from stravapipe.adapters.firestore.activity_connection import ConnectionConflictError
from stravapipe.domain.ownership import ActivityOwner, ActivityOwnershipError

from .conftest import make_cloudevent_headers, make_pubsub_body


def _contract_fixture(name: str = "deletion_ownership.json") -> dict:
    path = Path(__file__).parents[5] / "schemas/test-fixtures" / name
    if not path.exists():
        path = Path("test-fixtures") / name
    return json.loads(path.read_text())


def _ownership(uid: str = "app-user", subject: str = "98765") -> dict[str, str]:
    return {
        "deletion_owner_uid": uid,
        "deletion_owner_subject": subject,
        "deletion_owner_version": "1",
        "deletion_owner_provider": "strava",
    }


def _finished_scopes(caplog: pytest.LogCaptureFixture) -> list[str]:
    fields = [getattr(record, "json_fields", {}) for record in caplog.records]
    return [f["cleanup_scope"] for f in fields if "cleanup_scope" in f]


def _make_deauth_payload(owner_id: int = 98765) -> dict:
    """Create a deauth event payload matching what the dispatcher publishes."""
    return {
        "aspect_type": "update",
        "event_time": 1704067200,
        "object_id": owner_id,
        "object_type": "athlete",
        "owner_id": owner_id,
        "subscription_id": 123456,
        "updates": {"authorized": "false"},
    }


@pytest.fixture
def mock_deletion_config():
    with patch(
        "stravapipe.cloudrun.deletion_service_app.load_deletion_service_config"
    ) as mock:
        mock.return_value = MagicMock(
            enable_connection_scoped_cleanup=False, enable_legacy_login_deletion=False
        )
        yield mock


@pytest.fixture
def mock_services():
    """Set up mock services for the deletion service app."""
    return {
        "session_factory": MagicMock(),
        "bq_deletion_service": MagicMock(),
        "firestore_client": MagicMock(),
        "delete_login": MagicMock(return_value=True),
        "delete_account_login": MagicMock(return_value=True),
    }


@pytest.fixture
def client(mock_deletion_config, mock_services):
    with (
        patch(
            "stravapipe.cloudrun.deletion_service_app.create_session_factory"
        ) as mock_factory,
        patch("stravapipe.cloudrun.deletion_service_app.BigQueryClientWrapper"),
        patch("stravapipe.cloudrun.deletion_service_app.FirestoreClient"),
        patch(
            "stravapipe.cloudrun.deletion_service_app.verify_deletion_owner",
            return_value=True,
        ) as verify_owner,
        patch(
            "stravapipe.cloudrun.deletion_service_app.delete_user_documents",
            return_value=4,
        ) as purge,
        patch(
            "stravapipe.cloudrun.deletion_service_app.BQUserDeletionService"
        ) as mock_bq_svc,
    ):
        mock_factory.return_value = (MagicMock(), mock_services["session_factory"])
        mock_bq_svc.return_value = mock_services["bq_deletion_service"]
        mock_services.update(verify_owner=verify_owner, purge=purge)

        from stravapipe.cloudrun.deletion_service_app import app

        with TestClient(app) as c:
            # `app` is a module-level singleton shared across this test
            # module (and test_trace_propagation.py). Snapshot the state
            # the lifespan just populated, then restore it on teardown so
            # the per-test overrides below — and any state a test mutates
            # itself (see TestReadyEndpoint) — don't leak into other tests.
            saved_state = {key: app.state[key] for key in app.state}

            # Override app state with our mocks
            app.state.session_factory = mock_services["session_factory"]
            app.state.bq_deletion_service = mock_services["bq_deletion_service"]
            app.state.firestore_client = mock_services["firestore_client"]
            app.state.delete_login = mock_services["delete_login"]
            app.state.delete_account_login = mock_services["delete_account_login"]
            # Override the MagicMock timeout that lifespan picked up from the
            # mocked config — asyncio.wait_for needs a real number.
            app.state.readiness_timeout = 5.0
            try:
                yield c
            finally:
                for key in list(app.state):
                    del app.state[key]
                for key, value in saved_state.items():
                    app.state[key] = value


class TestHealthEndpoint:
    def test_health_returns_healthy(self, client):
        response = client.get("/health")
        assert response.status_code == 200
        assert response.json() == {"status": "healthy"}


class TestReadyEndpoint:
    """Tests for /ready endpoint — probes BigQuery + Firestore."""

    def test_ready_returns_200_when_all_reachable(self, client):
        """Both probes succeed → 200 with both components healthy."""
        from stravapipe.cloudrun.deletion_service_app import app

        mock_bq = MagicMock()
        mock_bq.get_table.return_value = MagicMock()
        mock_fs = MagicMock()
        mock_fs.collection.return_value.limit.return_value.get.return_value = []

        app.state.bq_client = mock_bq
        app.state.bq_dataset = "test_dataset"
        app.state.firestore_client = mock_fs

        response = client.get("/ready")

        assert response.status_code == 200
        body = response.json()
        assert body["status"] == "healthy"
        assert body["components"] == {
            "bigquery": "healthy",
            "firestore": "healthy",
        }
        mock_bq.get_table.assert_called_once_with("test_dataset.activities_live")

    def test_ready_returns_503_when_bigquery_fails(self, client):
        """BigQuery probe error → 503 even if Firestore is fine."""
        from stravapipe.cloudrun.deletion_service_app import app

        mock_bq = MagicMock()
        mock_bq.get_table.side_effect = RuntimeError("bq down")
        mock_fs = MagicMock()
        mock_fs.collection.return_value.limit.return_value.get.return_value = []

        app.state.bq_client = mock_bq
        app.state.bq_dataset = "test_dataset"
        app.state.firestore_client = mock_fs

        response = client.get("/ready")

        assert response.status_code == 503
        body = response.json()
        assert body["status"] == "unhealthy"
        assert body["components"]["bigquery"] == "unhealthy"
        assert body["components"]["firestore"] == "healthy"
        assert "bq down" in body["errors"]["bigquery"]

    def test_ready_returns_503_when_firestore_fails(self, client):
        """Firestore probe error → 503 even if BigQuery is fine."""
        from stravapipe.cloudrun.deletion_service_app import app

        mock_bq = MagicMock()
        mock_bq.get_table.return_value = MagicMock()
        mock_fs = MagicMock()
        mock_fs.collection.return_value.limit.return_value.get.side_effect = (
            RuntimeError("firestore unavailable")
        )

        app.state.bq_client = mock_bq
        app.state.bq_dataset = "test_dataset"
        app.state.firestore_client = mock_fs

        response = client.get("/ready")

        assert response.status_code == 503
        body = response.json()
        assert body["status"] == "unhealthy"
        assert body["components"]["firestore"] == "unhealthy"
        assert "firestore unavailable" in body["errors"]["firestore"]

    def test_ready_returns_503_on_timeout(self, client):
        """A probe that exceeds the timeout returns 503 with timeout marker."""
        import time

        from stravapipe.cloudrun.deletion_service_app import app

        def _block(_table):
            time.sleep(0.5)

        mock_bq = MagicMock()
        mock_bq.get_table.side_effect = _block
        mock_fs = MagicMock()
        mock_fs.collection.return_value.limit.return_value.get.return_value = []

        app.state.bq_client = mock_bq
        app.state.bq_dataset = "test_dataset"
        app.state.firestore_client = mock_fs
        app.state.readiness_timeout = 0.01

        # Patch retry backoff to 0 so the test doesn't pay the production
        # 1s pause for each persistent failure.
        with patch("stravapipe.shared.readiness.DEFAULT_READINESS_RETRY_BACKOFF", 0):
            response = client.get("/ready")

        assert response.status_code == 503
        body = response.json()
        assert body["status"] == "unhealthy"
        assert "timeout" in body["errors"]["bigquery"]


class TestDeauthEndpoint:
    @pytest.mark.parametrize("aspect_type", ["update", "delete"])
    @pytest.mark.parametrize("uid", ["98765", "app-user"])
    def test_successful_deletion(self, client, mock_services, caplog, uid, aspect_type):
        """Full deletion across all stores returns 200."""
        # Mock BQ deletion
        mock_services["bq_deletion_service"].run.return_value = 2

        # Mock UoW context manager
        mock_uow = MagicMock()
        mock_uow.__enter__ = MagicMock(return_value=mock_uow)
        mock_uow.__exit__ = MagicMock(return_value=False)
        mock_uow.activities.delete_by_user.return_value = 3

        fixture = _contract_fixture()
        payload, attributes = fixture["event"], fixture["attributes"]
        payload["aspect_type"] = aspect_type
        attributes["deletion_owner_uid"] = uid

        with patch(
            "stravapipe.cloudrun.deletion_service_app.SqlAlchemyUnitOfWork",
            return_value=mock_uow,
        ):
            response = client.post(
                "/",
                headers=make_cloudevent_headers(),
                json=make_pubsub_body(payload, attributes=attributes),
            )

        assert response.status_code == 200
        data = response.json()
        assert data["status"] == "deleted"
        assert data["user_id"] == uid
        # Terraform's account_deleted metric counts this field.
        assert _finished_scopes(caplog) == ["legacy_account"]
        assert data["pg_deleted"] == 3
        assert data["bq_live_deleted"] == 2
        mock_uow.activities.delete_by_user.assert_called_once_with(
            uid, connection=ActivityOwner(uid, "98765")
        )
        mock_services["bq_deletion_service"].run.assert_called_once_with(
            "98765", data["correlation_id"], payload["event_time"]
        )
        mock_services["verify_owner"].assert_called_once_with(
            mock_services["firestore_client"], uid, "98765", generation=None
        )
        mock_services["purge"].assert_called_once_with(
            mock_services["firestore_client"],
            uid,
            "98765",
            generation=None,
            retry_pending=False,
        )
        mock_services["delete_login"].assert_called_once_with(uid)

    def test_conflicting_sql_binding_stops_legacy_cleanup(self, client, mock_services):
        uow = MagicMock()
        uow.__enter__.return_value = uow
        uow.activities.delete_by_user.side_effect = ActivityOwnershipError("conflict")
        with patch(
            "stravapipe.cloudrun.deletion_service_app.SqlAlchemyUnitOfWork",
            return_value=uow,
        ):
            response = client.post(
                "/",
                headers=make_cloudevent_headers(),
                json=make_pubsub_body(_make_deauth_payload(), attributes=_ownership()),
            )

        assert response.status_code == 409
        uow.commit.assert_not_called()
        mock_services["bq_deletion_service"].run.assert_not_called()
        mock_services["delete_login"].assert_not_called()
        mock_services["purge"].assert_not_called()

    def test_missing_owner_id_returns_422(self, client):
        """Event without owner_id returns 422."""
        payload = _make_deauth_payload()
        del payload["owner_id"]

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(payload, attributes=_ownership()),
        )

        assert response.status_code == 422
        assert "owner_id" in response.json()["detail"]

    @pytest.mark.parametrize(
        "attributes",
        [
            None,
            {"deletion_owner_uid": "app-user"},
            _ownership(uid="invalid/path"),
            _ownership(subject="098765"),
            _ownership(subject="98766"),
            {**_ownership(), "deletion_owner_version": "2"},
            {**_ownership(), "deletion_owner_generation": "2026-10-02T00:00:00Z"},
            {
                **_ownership(),
                "deletion_owner_version": "2",
                "deletion_owner_generation": "2026-02-30T00:00:00Z",
            },
            {
                **_ownership(),
                "deletion_owner_version": "2",
                "deletion_owner_generation": "2026-10-02T00:00:00.123456780Z",
            },
            {**_ownership(), "deletion_owner_provider": "other"},
        ],
    )
    def test_invalid_binding_skips_all_stores(self, client, mock_services, attributes):
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(_make_deauth_payload(), attributes=attributes),
        )
        assert response.status_code == 422
        mock_services["verify_owner"].assert_not_called()
        mock_services["session_factory"].assert_not_called()
        mock_services["bq_deletion_service"].run.assert_not_called()
        mock_services["purge"].assert_not_called()

    @pytest.mark.parametrize(
        ("version", "status", "whole_second"),
        [("1", 409, False), ("2", 409, False), ("2", 200, True)],
    )
    def test_ownership_check_precedes_all_writes(
        self, client, mock_services, caplog, version, status, whole_second
    ):
        from stravapipe.cloudrun.deletion_service_app import app

        app.state.deletion_counter = MagicMock()
        if status == 409:
            mock_services["verify_owner"].side_effect = ConnectionConflictError(
                "remapped"
            )
        else:
            mock_services["verify_owner"].return_value = False
        attributes = _ownership()
        if version == "2":
            attributes.update(_contract_fixture()["v2_overrides"])
        if whole_second:
            attributes["deletion_owner_generation"] = "2026-10-02T00:00:00Z"
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(_make_deauth_payload(), attributes=attributes),
        )
        assert response.status_code == status
        if status == 409:
            assert response.json()["detail"] == "Deauthorization ownership conflict"
            assert "Deauthorization ownership conflict (remapped)" in caplog.messages
            app.state.deletion_counter.add.assert_not_called()
        else:
            assert response.json()["status"] == "skipped"
            app.state.deletion_counter.add.assert_called_once_with(
                1, {"result": "skipped"}
            )
        mock_services["verify_owner"].assert_called_once_with(
            mock_services["firestore_client"],
            "app-user",
            "98765",
            generation=attributes.get("deletion_owner_generation"),
        )
        mock_services["session_factory"].assert_not_called()
        mock_services["bq_deletion_service"].run.assert_not_called()
        mock_services["purge"].assert_not_called()

    def test_non_object_payload_returns_422(self, client, mock_services):
        body = make_pubsub_body(_make_deauth_payload(), attributes=_ownership())
        body["message"]["data"] = base64.b64encode(b"[]").decode()
        response = client.post("/", headers=make_cloudevent_headers(), json=body)
        assert response.status_code == 422
        mock_services["verify_owner"].assert_not_called()

    def test_missing_cloudevent_headers_returns_400(self, client):
        response = client.post(
            "/",
            json=make_pubsub_body(_make_deauth_payload()),
        )
        assert response.status_code == 400

    @pytest.mark.parametrize(
        "failed_store", ["postgres", "bigquery", "firebase_auth", "firestore_docs"]
    )
    @pytest.mark.parametrize("version", ["1", "2"])
    def test_partial_failure_retries_the_captured_owner(
        self, client, mock_services, caplog, failed_store, version
    ):
        """Every retry uses the same pair, even when Firestore already completed."""
        mock_uow = MagicMock()
        mock_uow.__enter__ = MagicMock(return_value=mock_uow)
        mock_uow.__exit__ = MagicMock(return_value=False)
        mock_uow.activities.delete_by_user.return_value = 0
        bq = mock_services["bq_deletion_service"].run
        bq.return_value = 0
        failed = {
            "postgres": mock_uow.activities.delete_by_user,
            "bigquery": bq,
            "firebase_auth": mock_services["delete_login"],
            "firestore_docs": mock_services["purge"],
        }[failed_store]
        failed.side_effect = RuntimeError("store unavailable")
        attributes = _ownership()
        if version == "2":
            attributes.update(_contract_fixture()["v2_overrides"])
        generation = attributes.get("deletion_owner_generation")
        body = make_pubsub_body(_make_deauth_payload(), attributes=attributes)

        with patch(
            "stravapipe.cloudrun.deletion_service_app.SqlAlchemyUnitOfWork",
            return_value=mock_uow,
        ):
            response = client.post("/", headers=make_cloudevent_headers(), json=body)
            assert _finished_scopes(caplog) == []
            failed.side_effect = None
            retry = client.post("/", headers=make_cloudevent_headers(), json=body)

        assert response.status_code == 500
        assert failed_store in response.json()["detail"]
        assert retry.status_code == 200
        owner = ActivityOwner("app-user", "98765", generation)
        assert (
            mock_uow.activities.delete_by_user.call_args_list
            == [call("app-user", connection=owner)] * 2
        )
        assert [c.args[0] for c in bq.call_args_list] == ["98765"] * 2
        assert mock_services["delete_login"].call_args_list == [call("app-user")] * 2
        assert mock_services["purge"].call_args_list == [
            call(
                mock_services["firestore_client"],
                "app-user",
                "98765",
                generation=generation,
                retry_pending=failed_store != "firestore_docs",
            ),
            call(
                mock_services["firestore_client"],
                "app-user",
                "98765",
                generation=generation,
                retry_pending=False,
            ),
        ]


class TestIdempotency:
    """Idempotency: redelivery of the same deauth event must not corrupt state."""

    def test_deletion_idempotent_on_redelivery(self, client, mock_services):
        """Second delivery returns 200 with zero counts — nothing left to delete.

        Store delete operations are idempotent: PG/BQ DELETEs of
        already-deleted rows return 0 rows affected; Firestore .delete() is
        a no-op on missing documents.
        """
        # First call: data exists; second call: nothing left.
        mock_services["bq_deletion_service"].run.side_effect = [2, 0]

        mock_uow = MagicMock()
        mock_uow.__enter__ = MagicMock(return_value=mock_uow)
        mock_uow.__exit__ = MagicMock(return_value=False)
        mock_uow.activities.delete_by_user.side_effect = [3, 0]

        with patch(
            "stravapipe.cloudrun.deletion_service_app.SqlAlchemyUnitOfWork",
            return_value=mock_uow,
        ):
            body = make_pubsub_body(_make_deauth_payload(), attributes=_ownership())
            headers = make_cloudevent_headers()

            r1 = client.post("/", headers=headers, json=body)
            r2 = client.post("/", headers=headers, json=body)

        assert r1.status_code == 200
        assert r1.json()["status"] == "deleted"
        assert r1.json()["pg_deleted"] == 3
        assert r1.json()["bq_live_deleted"] == 2

        assert r2.status_code == 200
        assert r2.json()["status"] == "deleted"
        assert r2.json()["pg_deleted"] == 0
        assert r2.json()["bq_live_deleted"] == 0


class TestLifespanCleanup:
    """Tests for application lifespan cleanup events."""

    def test_engine_disposal_on_shutdown(self, mock_deletion_config, mock_services):
        """SQLAlchemy engine is disposed when the app shuts down."""
        from stravapipe.cloudrun.deletion_service_app import app

        mock_deletion_config.return_value.project_id = "test-project"
        mock_deletion_config.return_value.bq_dataset = "test_dataset"
        mock_deletion_config.return_value.firestore_database = "(default)"

        mock_engine = MagicMock()
        mock_factory = MagicMock()

        with (
            patch(
                "stravapipe.cloudrun.deletion_service_app.create_session_factory",
                return_value=(mock_engine, mock_factory),
            ),
            patch("stravapipe.cloudrun.deletion_service_app.BigQueryClientWrapper"),
            patch("stravapipe.cloudrun.deletion_service_app.FirestoreClient"),
            patch("stravapipe.cloudrun.deletion_service_app.BQUserDeletionService"),
        ):
            # TestClient context manager triggers startup and shutdown events
            with TestClient(app):
                # Startup events have run
                assert app.state.db_engine == mock_engine
                mock_engine.dispose.assert_not_called()

            # Shutdown events have run
            mock_engine.dispose.assert_called_once()


class TestTryDeleteStep:
    """Cover the per-store error-tolerance contract that _try_delete_step
    exists to provide: a failing store records its error on DeletionResult
    and the orchestrator continues to the next store. A regression that
    drops the try/except (or re-raises) would silently flip
    partial-success-then-500 to immediate-500 — important to pin down."""

    def test_records_failure_on_result_and_does_not_raise(self):
        from stravapipe.cloudrun.deletion_service_app import (
            DeletionResult,
            _try_delete_step,
        )

        result = DeletionResult(user_id="user-123")

        def boom() -> None:
            raise RuntimeError("connection refused")

        _try_delete_step(
            result,
            tracer=None,
            deletion_hist=None,
            store_name="postgres",
            work=boom,
        )

        assert result.errors == ["postgres"]
        assert result.has_errors is True

    def test_success_path_leaves_errors_empty(self):
        from stravapipe.cloudrun.deletion_service_app import (
            DeletionResult,
            _try_delete_step,
        )

        result = DeletionResult(user_id="user-123")
        called = []

        def work() -> None:
            called.append(True)

        _try_delete_step(
            result,
            tracer=None,
            deletion_hist=None,
            store_name="postgres",
            work=work,
        )

        assert called == [True]
        assert result.errors == []


def test_scoped_mode_refuses_v1_before_opening_a_store(client, mock_services):
    from stravapipe.cloudrun.deletion_service_app import app

    purge = MagicMock()
    with patch.object(app.state, "purge_guarded_analytics", purge):
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(_make_deauth_payload(), attributes=_ownership()),
        )

    assert response.status_code == 409
    mock_services["session_factory"].assert_not_called()
    mock_services["verify_owner"].assert_not_called()
    mock_services["purge"].assert_not_called()
    purge.assert_not_called()


def test_scoped_mode_checks_writer_enforcement_before_taking_hold(
    client, mock_services
):
    from stravapipe.cloudrun.deletion_service_app import app

    uow = MagicMock()
    uow.__enter__.return_value = uow
    uow.activities.require_connection_write_enforcement.side_effect = RuntimeError(
        "writer enforcement disabled"
    )
    attributes = _ownership() | _contract_fixture()["v2_overrides"]
    with (
        patch.object(app.state, "purge_guarded_analytics", MagicMock()),
        patch(
            "stravapipe.cloudrun.deletion_service_app.SqlAlchemyUnitOfWork",
            return_value=uow,
        ),
        patch(
            "stravapipe.cloudrun.deletion_service_app.hold_connection_for_cleanup"
        ) as hold,
    ):
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(_make_deauth_payload(), attributes=attributes),
        )

    assert response.status_code == 500
    hold.assert_not_called()
    mock_services["purge"].assert_not_called()


def test_scoped_mode_routes_only_to_connection_cleanup(client, mock_services):
    from stravapipe.cloudrun.deletion_service_app import app

    purge = MagicMock()
    attributes = _ownership() | _contract_fixture()["v2_overrides"]
    with (
        patch.object(app.state, "purge_guarded_analytics", purge),
        patch(
            "stravapipe.cloudrun.deletion_service_app._delete_connection",
            return_value=True,
        ) as cleanup,
    ):
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(_make_deauth_payload(), attributes=attributes),
        )

    assert response.status_code == 200
    assert response.json()["status"] == "deleted"
    cleanup.assert_called_once()
    assert cleanup.call_args.args[2:] == (
        ActivityOwner("app-user", "98765", attributes["deletion_owner_generation"]),
        purge,
    )
    mock_services["verify_owner"].assert_not_called()
    mock_services["bq_deletion_service"].run.assert_not_called()
    mock_services["delete_login"].assert_not_called()
    mock_services["purge"].assert_not_called()


@pytest.fixture
def scoped_mode(mock_deletion_config):
    config = mock_deletion_config.return_value
    config.enable_connection_scoped_cleanup = True
    config.project_id = "desirelines-dev"
    config.bq_dataset = "desirelines"
    return config


@pytest.mark.parametrize("missing_table", [None, "activities_guarded_connections"])
def test_scoped_mode_checks_all_purge_tables(scoped_mode, client, missing_table):
    from stravapipe.cloudrun.deletion_service_app import app

    table_names = {
        "activities_guarded",
        "activities_guarded_connections",
        "activities_guarded_order",
    }

    def get_table(table_id):
        if table_id == f"desirelines.{missing_table}":
            raise RuntimeError(f"{table_id} is unavailable")

    probe = app.state.bq_client.get_table
    probe.side_effect = get_table

    with patch("stravapipe.shared.readiness.DEFAULT_READINESS_RETRY_BACKOFF", 0):
        response = client.get("/ready")

    assert {call.args[0] for call in probe.call_args_list} == {
        f"desirelines.{name}" for name in table_names
    }
    assert response.status_code == (503 if missing_table else 200)
    assert response.json()["components"] == {
        "firestore": "healthy",
        **{
            name: "unhealthy" if name == missing_table else "healthy"
            for name in table_names
        },
    }


@pytest.mark.parametrize("setting", ["project_id", "bq_dataset"])
def test_scoped_mode_rejects_unreviewed_analytics_target(scoped_mode, setting):
    from stravapipe.cloudrun.deletion_service_app import _configure_guarded_cleanup

    setattr(scoped_mode, setting, "wrong_target")
    with pytest.raises(ValueError, match="guarded analytics target"):
        _configure_guarded_cleanup(scoped_mode, MagicMock())


@pytest.mark.parametrize("enabled", [False, True])
def test_only_legacy_login_deletion_needs_its_flag(enabled: bool) -> None:
    from stravapipe.cloudrun import deletion_service_app as service

    config = MagicMock(enable_legacy_login_deletion=enabled, project_id="project")
    with (
        patch.object(service.google.auth, "default", return_value=(None, "adc")) as adc,
        patch.object(service, "AuthorizedSession") as session,
        patch.object(service, "delete_login") as delete,
    ):
        account, legacy = service._configure_login_deletion(config)
        adc.assert_not_called()  # Local development starts without credentials.
        assert legacy == (account if enabled else None)
        account("app-user")
    delete.assert_called_once_with(session.return_value, "project", "app-user")


ACCOUNT_REQUEST = _contract_fixture("account_deletion.json")["attributes"]


class TestAccountDeletion:
    """Deleting an account that has no provider connection."""

    @pytest.fixture
    def stores(self, client, mock_services):
        app = "stravapipe.cloudrun.deletion_service_app"
        calls = MagicMock()
        calls.verify.return_value = True
        calls.documents.return_value = 5
        calls.login.return_value = True
        mock_services["delete_account_login"].side_effect = calls.login
        with (
            patch(f"{app}.verify_account_deletion", calls.verify),
            patch(f"{app}.purge_account_documents", calls.documents),
            patch(f"{app}.finish_account_deletion", calls.finish),
            patch(f"{app}.SqlAlchemyUnitOfWork") as uow,
        ):
            repository = uow.return_value.__enter__.return_value.activities
            repository.delete_by_user.side_effect = calls.postgres
            repository.require_no_connection.side_effect = calls.unbound
            calls.postgres.return_value = 0
            yield calls

    def _post(self, client, attributes, payload=None, path="/account-deletion"):
        return client.post(
            path,
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(payload or {}, attributes=attributes),
        )

    def test_deletes_the_login_after_the_data_and_the_record_last(
        self, client, mock_services, stores, caplog
    ):
        caplog.set_level("INFO")
        response = self._post(client, ACCOUNT_REQUEST)

        assert response.status_code == 200
        assert response.json()["status"] == "deleted"
        firestore = mock_services["firestore_client"]
        assert stores.mock_calls == [
            call.verify(firestore, "app-user"),
            call.unbound("app-user"),
            call.postgres("app-user"),
            call.documents(firestore, "app-user"),
            call.login("app-user"),
            call.finish(firestore, "app-user"),
        ]
        mock_services["bq_deletion_service"].run.assert_not_called()
        # "legacy_account" alerts the operator to confirm a Strava disconnect.
        assert _finished_scopes(caplog) == ["account"]
        mock_services["delete_login"].assert_not_called()

    @pytest.mark.parametrize(
        ("failing", "later"),
        [
            ("postgres", ["documents", "login", "finish"]),
            ("documents", ["login", "finish"]),
            ("login", ["finish"]),
            ("finish", []),
        ],
    )
    def test_failure_stops_and_asks_for_a_retry(
        self, client, stores, caplog, failing, later
    ):
        getattr(stores, failing).side_effect = OSError("down")
        assert self._post(client, ACCOUNT_REQUEST).status_code == 500
        for store in later:
            getattr(stores, store).assert_not_called()
        assert _finished_scopes(caplog) == []

    def test_finished_account_is_acknowledged(self, client, stores):
        stores.verify.return_value = False
        response = self._post(client, ACCOUNT_REQUEST)
        assert (response.status_code, response.json()["status"]) == (200, "skipped")
        stores.postgres.assert_not_called()

    def test_account_that_never_asked_is_refused(self, client, stores):
        stores.verify.side_effect = ConnectionConflictError("not requested")
        assert self._post(client, ACCOUNT_REQUEST).status_code == 409
        stores.postgres.assert_not_called()

    @pytest.mark.parametrize("store", ["documents", "finish"])
    def test_conflict_during_cleanup_is_not_a_store_failure(
        self, client, stores, store
    ):
        getattr(stores, store).side_effect = ConnectionConflictError("reconnected")
        assert self._post(client, ACCOUNT_REQUEST).status_code == 409

    def test_leftover_sql_binding_stops_before_any_delete(self, client, stores):
        stores.unbound.side_effect = ActivityOwnershipError("still bound")
        assert self._post(client, ACCOUNT_REQUEST).status_code == 409
        for store in ("postgres", "documents", "login", "finish"):
            getattr(stores, store).assert_not_called()

    @pytest.mark.parametrize("failing", [False, True])
    def test_counts_each_attempt(self, client, stores, failing):
        from stravapipe.cloudrun.deletion_service_app import app

        app.state.deletion_counter = MagicMock()
        if failing:
            stores.postgres.side_effect = OSError("down")
        self._post(client, ACCOUNT_REQUEST)
        app.state.deletion_counter.add.assert_called_once_with(
            1, {"result": "partial_failure" if failing else "success"}
        )

    @pytest.mark.parametrize("path", ["/", "/account-deletion"])
    def test_each_route_refuses_the_other_topics_messages(
        self, client, mock_services, stores, path
    ):
        # The gateway can publish to the account topic only. A Strava ownership claim
        # must be worthless there, because "/" acts on it without a stored request.
        if path == "/":
            response = self._post(client, ACCOUNT_REQUEST, path=path)
        else:
            response = self._post(client, _ownership(), _make_deauth_payload())
        assert response.status_code == 422
        assert stores.mock_calls == []
        mock_services["purge"].assert_not_called()
        mock_services["bq_deletion_service"].run.assert_not_called()

    @pytest.mark.parametrize("payload", [_make_deauth_payload(), ["x"]])
    def test_body_must_be_empty(self, client, stores, payload):
        response = self._post(client, ACCOUNT_REQUEST, payload)
        assert response.status_code == 422
        assert stores.mock_calls == []

    @pytest.mark.parametrize(
        "change",
        [
            {"account_deletion_version": "2"},
            {"account_deletion_uid": ""},
            {"account_deletion_uid": "users/other"},
        ],
        ids=["version", "missing", "path"],
    )
    def test_unclear_request_touches_nothing(self, client, stores, change):
        response = self._post(client, ACCOUNT_REQUEST | change)
        assert response.status_code == 422
        assert stores.mock_calls == []
