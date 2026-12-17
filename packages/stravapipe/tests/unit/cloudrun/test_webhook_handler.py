"""Unit tests for the shared webhook CloudEvent handler.

Tests the handle_webhook_cloudevent function in isolation using a minimal
FastAPI app, verifying CloudEvent parsing, webhook validation, aspect-type
routing, and error handling.
"""

from unittest.mock import AsyncMock, MagicMock

from fastapi import FastAPI, Request
from fastapi.testclient import TestClient
import pytest

from stravapipe.cloudrun.webhook_handler import handle_webhook_cloudevent
from stravapipe.shared.constants import ResponseStatus
from stravapipe.shared.responses import WebhookResponse

from .conftest import (
    make_cloudevent_headers,
    make_in_memory_tracer,
    make_pubsub_body,
    make_webhook_payload,
)

logger = MagicMock()


@pytest.fixture
def app_with_callbacks():
    """Create a FastAPI app wired to handle_webhook_cloudevent with configurable callbacks."""

    def _make_app(
        on_create=None,
        on_update=None,
        on_delete=None,
    ):
        test_app = FastAPI()

        @test_app.post("/")
        async def handle(request: Request):
            return await handle_webhook_cloudevent(
                request,
                logger,
                on_create=on_create,
                on_update=on_update,
                on_delete=on_delete,
            )

        return TestClient(test_app)

    return _make_app


class TestCloudEventParsing:
    """Tests for CloudEvent parsing and validation."""

    def test_missing_cloudevent_headers_returns_400(self, app_with_callbacks):
        client = app_with_callbacks()
        response = client.post(
            "/",
            json=make_pubsub_body(make_webhook_payload()),
        )
        assert response.status_code == 400

    def test_invalid_json_body_returns_400(self, app_with_callbacks):
        client = app_with_callbacks()
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            content="not valid json",
        )
        assert response.status_code == 400

    def test_invalid_pubsub_envelope_returns_422(self, app_with_callbacks):
        client = app_with_callbacks()
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json={"not": "a pubsub message"},
        )
        assert response.status_code == 422


class TestWebhookValidation:
    """Tests for webhook payload validation."""

    def test_invalid_webhook_payload_returns_422(self, app_with_callbacks):
        client = app_with_callbacks()
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body({"aspect_type": "create"}),
        )
        assert response.status_code == 422
        assert "Invalid webhook" in response.json()["detail"]

    def test_non_activity_object_type_returns_422(self, app_with_callbacks):
        client = app_with_callbacks()
        webhook = make_webhook_payload()
        webhook["object_type"] = "athlete"
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(webhook),
        )
        assert response.status_code == 422
        assert "Unsupported object_type" in response.json()["detail"]


class TestAspectRouting:
    """Tests for routing to aspect-specific callbacks."""

    def test_create_event_routes_to_on_create(self, app_with_callbacks):
        on_create = AsyncMock(
            return_value=WebhookResponse(status=ResponseStatus.CREATED)
        )
        client = app_with_callbacks(on_create=on_create)
        attributes = {"activity_owner_version": "1"}

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(
                make_webhook_payload(aspect_type="create"), attributes
            ),
        )

        assert response.status_code == 200
        assert response.json() == {"status": "created"}
        on_create.assert_called_once()
        event, event_data, correlation_id, message_attributes = on_create.call_args.args
        assert event.object_id == 12345678
        assert event_data["aspect_type"] == "create"
        assert isinstance(correlation_id, str)
        assert message_attributes == attributes

    def test_update_event_routes_to_on_update(self, app_with_callbacks):
        on_update = AsyncMock(
            return_value=WebhookResponse(status=ResponseStatus.UPDATED)
        )
        client = app_with_callbacks(on_update=on_update)

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(make_webhook_payload(aspect_type="update")),
        )

        assert response.status_code == 200
        assert response.json() == {"status": "updated"}
        on_update.assert_called_once()

    def test_delete_event_routes_to_on_delete(self, app_with_callbacks):
        on_delete = AsyncMock(
            return_value=WebhookResponse(status=ResponseStatus.DELETED)
        )
        client = app_with_callbacks(on_delete=on_delete)

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(make_webhook_payload(aspect_type="delete")),
        )

        assert response.status_code == 200
        assert response.json() == {"status": "deleted"}
        on_delete.assert_called_once()

    def test_unhandled_aspect_type_returns_skipped(self, app_with_callbacks):
        """Aspect type with no registered callback returns skipped."""
        client = app_with_callbacks()  # No callbacks registered

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(make_webhook_payload(aspect_type="create")),
        )

        assert response.status_code == 200
        data = response.json()
        assert data["status"] == "skipped"
        assert data["reason"] == "not_implemented"
        assert "not implemented" in data["details"]

    def test_only_registered_callbacks_are_invoked(self, app_with_callbacks):
        """Update event doesn't invoke create callback."""
        on_create = AsyncMock(
            return_value=WebhookResponse(status=ResponseStatus.CREATED)
        )
        client = app_with_callbacks(on_create=on_create)

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(make_webhook_payload(aspect_type="update")),
        )

        assert response.status_code == 200
        assert response.json()["status"] == "skipped"
        on_create.assert_not_called()


class TestErrorHandling:
    """Tests for error wrapping behavior."""

    def test_callback_exception_returns_500(self, app_with_callbacks):
        on_create = AsyncMock(side_effect=RuntimeError("Something broke"))
        client = app_with_callbacks(on_create=on_create)

        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(make_webhook_payload(aspect_type="create")),
        )

        assert response.status_code == 500
        assert "internal server error" in response.json()["detail"]

    def test_correlation_id_is_unique_per_request(self, app_with_callbacks):
        correlation_ids = []

        async def capture_cid(event, event_data, cid, attributes):
            correlation_ids.append(cid)
            return WebhookResponse(status=ResponseStatus.CREATED)

        client = app_with_callbacks(on_create=capture_cid)

        for _ in range(3):
            client.post(
                "/",
                headers=make_cloudevent_headers(),
                json=make_pubsub_body(make_webhook_payload(aspect_type="create")),
            )

        assert len(set(correlation_ids)) == 3


class TestCorrelationIdFromAttributes:
    """Tests for extracting correlation_id from PubSub message attributes."""

    def test_uses_correlation_id_from_attributes(self, app_with_callbacks):
        """Correlation ID from dispatcher's PubSub attributes is preferred."""
        captured_cid = []

        async def capture_cid(event, event_data, cid, attributes):
            captured_cid.append(cid)
            return WebhookResponse(status=ResponseStatus.CREATED)

        client = app_with_callbacks(on_create=capture_cid)
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(
                make_webhook_payload(aspect_type="create"),
                attributes={"correlation_id": "dispatcher-cid-123"},
            ),
        )

        assert response.status_code == 200
        assert captured_cid[0] == "dispatcher-cid-123"

    def test_generates_correlation_id_when_not_in_attributes(self, app_with_callbacks):
        """Falls back to generated UUID when attributes lack correlation_id."""
        captured_cid = []

        async def capture_cid(event, event_data, cid, attributes):
            captured_cid.append(cid)
            return WebhookResponse(status=ResponseStatus.CREATED)

        client = app_with_callbacks(on_create=capture_cid)
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(make_webhook_payload(aspect_type="create")),
        )

        assert response.status_code == 200
        # Should be a valid UUID string (36 chars with hyphens)
        assert len(captured_cid[0]) == 36

    def test_generates_correlation_id_when_attributes_empty(self, app_with_callbacks):
        """Falls back to generated UUID when attributes have empty correlation_id."""
        captured_cid = []

        async def capture_cid(event, event_data, cid, attributes):
            captured_cid.append(cid)
            return WebhookResponse(status=ResponseStatus.CREATED)

        client = app_with_callbacks(on_create=capture_cid)
        response = client.post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(
                make_webhook_payload(aspect_type="create"),
                attributes={"correlation_id": ""},
            ),
        )

        assert response.status_code == 200
        # Empty string is falsy, should fall back to UUID
        assert len(captured_cid[0]) == 36


class TestSpanAttributes:
    """The request span's attribute names, which Trace Explorer filters use."""

    def test_span_carries_activity_and_delivery_ids(self):
        tracer, exporter = make_in_memory_tracer()
        test_app = FastAPI()

        @test_app.post("/")
        async def handle(request: Request):
            return await handle_webhook_cloudevent(
                request,
                logger,
                on_create=AsyncMock(
                    return_value=WebhookResponse(status=ResponseStatus.CREATED)
                ),
                tracer=tracer,
            )

        response = TestClient(test_app).post(
            "/",
            headers=make_cloudevent_headers(),
            json=make_pubsub_body(
                make_webhook_payload(aspect_type="create", object_id=12345678),
                attributes={"correlation_id": "cid-1"},
                delivery_attempt=2,
            ),
        )
        assert response.status_code == 200

        (span,) = exporter.get_finished_spans()
        attrs = dict(span.attributes or {})
        assert attrs["desirelines.external_id"] == 12345678
        assert attrs["desirelines.source"] == "strava"
        assert attrs["desirelines.aspect_type"] == "create"
        assert attrs["desirelines.correlation_id"] == "cid-1"
        assert attrs["messaging.gcp_pubsub.message.delivery_attempt"] == 2
        assert "messaging.message.id" in attrs
