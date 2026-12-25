"""Delete Firebase Auth logins."""

from http import HTTPStatus

import requests

IDENTITY_API = "https://identitytoolkit.googleapis.com/v1"


def delete_login(
    session: requests.Session, project_id: str, uid: str, *, api: str = IDENTITY_API
) -> bool:
    """Delete the login for ``uid``. Return False if it was already gone."""
    response = session.post(
        f"{api}/projects/{project_id}/accounts:delete",
        json={"localId": uid},
        allow_redirects=False,
        timeout=15,
    )
    if response.status_code == HTTPStatus.OK:
        return True
    if (
        response.status_code == HTTPStatus.BAD_REQUEST
        and response.json().get("error", {}).get("message") == "USER_NOT_FOUND"
    ):
        return False
    raise RuntimeError(f"Firebase Auth deletion returned HTTP {response.status_code}")
