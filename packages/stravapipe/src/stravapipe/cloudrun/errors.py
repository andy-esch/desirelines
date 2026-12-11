"""Error-classification helpers for Cloud Run handlers.

HTTP status codes distinguish invalid payloads from service failures.
Pub/Sub push retries either failure under the subscription's delivery policy.
See https://docs.cloud.google.com/pubsub/docs/push.
"""

from fastapi import HTTPException
from pydantic import BaseModel, ValidationError

from stravapipe.shared.logging import setup_logging

logger = setup_logging(__name__)


def validate_or_422[T: BaseModel](
    model_cls: type[T], payload: object, *, context: str
) -> T:
    """Run ``model_cls.model_validate(payload)``; map ValidationError → 422.

    Log only the validation context and error count. The response identifies
    the invalid part of the request.
    """
    try:
        return model_cls.model_validate(payload)
    except ValidationError as err:
        logger.warning(
            "Pydantic validation failed; returning 422",
            extra={
                "validation_context": context,
                "validation_errors": err.error_count(),
            },
        )
        raise HTTPException(status_code=422, detail=f"Invalid {context}") from err
