"""Cover the mode changes without cloud access."""

from __future__ import annotations

import copy
from typing import Any

from ops import email_bot_check as bot
from ops.dlq_replay import ReplayError
import pytest

KEYS = [{"key": "projects/desirelines-dev/keys/abc", "type": "WEB"}]
AUDIT = {bot.MODE_FIELD: "AUDIT", "recaptchaKeys": KEYS}


class Fake(bot.Identity):
    """Store settings the way Google does: only the fields in the mask change."""

    def __init__(self, stored: dict[str, Any] | None = None, **broken: Any) -> None:
        self.stored = copy.deepcopy(stored)
        self.broken = broken
        self.patches: list[tuple[str, dict[str, Any] | None]] = []

    def request(
        self, method: str, query: str = "", body: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        if method == "PATCH":
            self.patches.append((query, body))
            assert body is not None
            self.stored = (self.stored or {}) | body["recaptchaConfig"] | self.broken
        return {"recaptchaConfig": self.stored} if self.stored else {}


def test_unset_project_reads_as_off() -> None:
    assert bot.describe(Fake().settings()) == "mode=OFF block-score=none key=none"


def test_audit_changes_only_the_mode() -> None:
    client = Fake({"useAccountDefender": True})
    after = bot.change(client, "AUDIT", None)
    assert bot.mode_of(after) == "AUDIT"
    assert client.patches == [
        (
            "?updateMask=recaptchaConfig.emailPasswordEnforcementState",
            {"recaptchaConfig": {bot.MODE_FIELD: "AUDIT"}},
        )
    ]


def test_enforce_blocks_low_scores_and_off_reverts_it() -> None:
    client = Fake(AUDIT)
    after = bot.change(client, "ENFORCE", 0.3)
    assert bot.describe(after) == "mode=ENFORCE block-score=0.3 key=ready"
    assert client.patches[0][0].endswith(",recaptchaConfig.managedRules")
    assert bot.mode_of(bot.change(client, "OFF", None)) == "OFF"


@pytest.mark.parametrize(
    ("stored", "score", "message"),
    [
        (AUDIT, None, "needs --block-score"),
        (None, 0.3, "Run in AUDIT first"),
        ({bot.MODE_FIELD: "OFF", "recaptchaKeys": KEYS}, 0.3, "Run in AUDIT first"),
        ({bot.MODE_FIELD: "AUDIT"}, 0.3, "hasn't created the key"),
    ],
    ids=["no-score", "unset", "off", "no-key"],
)
def test_enforce_is_refused_before_writing(
    stored: dict[str, Any] | None, score: float | None, message: str
) -> None:
    client = Fake(stored)
    with pytest.raises(bot.BotCheckError, match=message):
        bot.change(client, "ENFORCE", score)
    assert not client.patches


@pytest.mark.parametrize(
    "broken",
    [
        {bot.MODE_FIELD: "AUDIT"},
        {"useAccountDefender": True},
        {"managedRules": []},
    ],
    ids=["mode", "other-setting", "score"],
)
def test_unexpected_result_is_an_error(broken: dict[str, Any]) -> None:
    with pytest.raises(bot.BotCheckError):
        bot.change(Fake(AUDIT, **broken), "ENFORCE", 0.3)


@pytest.mark.parametrize("value", ["1", "0.35", "-0.1", "low"])
def test_unusable_score_is_rejected(value: str) -> None:
    with pytest.raises(SystemExit):
        bot.main(["dev", "--set", "ENFORCE", "--block-score", value])


def test_showing_is_the_default(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    client = Fake(AUDIT)
    monkeypatch.setattr(bot, "require_project", lambda _: None)
    monkeypatch.setattr(bot, "Identity", lambda _: client)
    assert bot.main(["dev"]) == 0
    assert "desirelines-dev: mode=AUDIT" in capsys.readouterr().out
    assert not client.patches


def test_nothing_changes_without_confirmation_or_in_the_wrong_project(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    client = Fake(AUDIT)
    monkeypatch.setattr(bot, "Identity", lambda _: client)
    monkeypatch.setattr(bot, "require_project", lambda _: None)

    def cancel(*_: str) -> None:
        raise bot.BotCheckError("Cancelled")

    monkeypatch.setattr(bot, "confirm", cancel)
    assert bot.main(["dev", "--set", "OFF"]) == 1

    def mismatch(_: str) -> None:
        raise ReplayError("Project mismatch")

    monkeypatch.setattr(bot, "require_project", mismatch)
    assert bot.main(["dev", "--set", "OFF"]) == 1
    assert "Project mismatch" in capsys.readouterr().err
    assert not client.patches
