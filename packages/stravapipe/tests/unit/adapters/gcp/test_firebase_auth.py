from unittest.mock import Mock

import pytest

from stravapipe.adapters.gcp.firebase_auth import delete_login


def test_targets_the_project_and_uid() -> None:
    session = Mock()
    session.post.return_value.status_code = 200

    assert delete_login(session, "project", "app-user")

    session.post.assert_called_once_with(
        "https://identitytoolkit.googleapis.com/v1/projects/project/accounts:delete",
        json={"localId": "app-user"},
        allow_redirects=False,
        timeout=15,
    )


@pytest.mark.parametrize(
    ("status", "message"),
    [(400, "INVALID_LOCAL_ID"), (403, "PERMISSION_DENIED"), (404, "USER_NOT_FOUND")],
)
def test_other_failures_are_retried(status: int, message: str) -> None:
    session = Mock()
    session.post.return_value.status_code = status
    session.post.return_value.json.return_value = {"error": {"message": message}}

    with pytest.raises(RuntimeError, match=f"HTTP {status}"):
        delete_login(session, "project", "app-user")
