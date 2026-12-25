"""Delete Firebase Auth logins in the emulator."""

import os
from uuid import uuid4

import pytest
import requests

from stravapipe.adapters.gcp.firebase_auth import delete_login

PROJECT = "demo-test-project"


@pytest.fixture
def api() -> str:
    host = os.environ.get("FIREBASE_AUTH_EMULATOR_HOST", "")
    if not host:
        if os.environ.get("CI") == "true":
            pytest.fail("FIREBASE_AUTH_EMULATOR_HOST required in CI")
        pytest.skip("Firebase Auth emulator required; never call the live API")
    assert host.startswith(("127.0.0.1:", "localhost:"))
    return f"http://{host}/identitytoolkit.googleapis.com/v1"


def test_deletes_only_the_named_login(api: str) -> None:
    uid, other = f"login-{uuid4().hex}", f"login-{uuid4().hex}"
    accounts = f"{api}/projects/{PROJECT}/accounts"
    with requests.Session() as session:
        session.headers["Authorization"] = "Bearer owner"  # Emulator admin token

        def remaining() -> set[str]:
            found = session.post(
                f"{accounts}:lookup", json={"localId": [uid, other]}, timeout=10
            )
            found.raise_for_status()
            return {user["localId"] for user in found.json().get("users", [])}

        for local_id in (uid, other):
            session.post(
                accounts, json={"localId": local_id}, timeout=10
            ).raise_for_status()
        assert remaining() == {uid, other}

        assert delete_login(session, PROJECT, uid, api=api)
        assert remaining() == {other}
        assert not delete_login(session, PROJECT, uid, api=api)
        assert remaining() == {other}
