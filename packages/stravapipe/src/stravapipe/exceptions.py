"""Custom exceptions for stravapipe package."""


class StravaPipeError(Exception):
    """Base exception for all stravapipe errors."""


class ConfigurationError(StravaPipeError):
    """Raised when there are application configuration issues."""


class StravaApiError(StravaPipeError):
    """Raised when Strava API calls fail."""

    def __init__(self, message: str, status_code: int | None = None):
        super().__init__(message)
        self.status_code = status_code


class StravaTokenError(StravaApiError):
    """Raised when strava token refresh fails."""


class CredentialStateError(StravaPipeError):
    """Credential ownership or conditional persistence could not be verified."""


class StravaRateLimitError(StravaApiError):
    """Raised when Strava rate limit is exceeded."""

    def __init__(self, message: str, retry_after: int | None = None):
        super().__init__(message, status_code=429)
        self.retry_after = retry_after


class BigQueryError(StravaPipeError):
    """Raised when BigQuery operations fail."""


class StreamingBufferDMLError(BigQueryError):
    """Raised when a DML operation targets rows still in the streaming buffer.

    BigQuery streaming inserts hold rows in a per-table buffer for up to
    ~90 minutes before they're flushed to long-term storage. While buffered,
    rows cannot be modified by UPDATE, DELETE, or MERGE statements that
    target them. The API rejects such DML with HTTP 400.

    This is an expected, transient condition — not a bug. The client raises it
    without logging at ERROR, so the caller decides how severe it is.
    """


class DataValidationError(StravaPipeError):
    """Raised when data validation fails."""
