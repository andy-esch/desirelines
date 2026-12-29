"""Show or change the bot check on emailed sign-in links (Firebase reCAPTCHA).

Usage: just email-bot-check dev
       just email-bot-check dev --set AUDIT
       just email-bot-check dev --set ENFORCE --block-score 0.3
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import sys
from typing import Any
import urllib.error
import urllib.request

from ops.dlq_replay import NoRedirect, ReplayError, gcloud, require_project

MODES = ("OFF", "AUDIT", "ENFORCE")
MODE_FIELD = "emailPasswordEnforcementState"
MAX_BLOCK_SCORE = 0.9  # At 1.0 every request is blocked.


class BotCheckError(Exception):
    """A change was refused or failed."""


class Identity:
    """Read and update one project's reCAPTCHA settings."""

    def __init__(self, project: str) -> None:
        self.project = project
        self.opener = urllib.request.build_opener(NoRedirect())

    def request(
        self, method: str, query: str = "", body: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        token = gcloud("auth", "print-access-token", "--quiet")
        request = urllib.request.Request(
            f"https://identitytoolkit.googleapis.com/admin/v2/projects/{self.project}/config{query}",
            data=json.dumps(body).encode() if body is not None else None,
            headers={
                "Authorization": f"Bearer {token}",
                "Content-Type": "application/json",
                # This API refuses a personal login without a project to bill.
                "X-Goog-User-Project": self.project,
            },
            method=method,
        )
        try:
            with self.opener.open(request, timeout=30) as response:
                result = json.load(response)
        except urllib.error.HTTPError as error:
            raise BotCheckError(f"{method} failed (HTTP {error.code})") from None
        except (OSError, ValueError) as error:
            raise BotCheckError(
                f"{method} failed or returned invalid JSON. Show the mode again to check"
            ) from error
        if not isinstance(result, dict):
            raise BotCheckError("Unexpected response")
        return result

    def settings(self) -> dict[str, Any]:
        settings = self.request("GET").get("recaptchaConfig") or {}
        if not isinstance(settings, dict):
            raise BotCheckError("Unexpected reCAPTCHA settings")
        return settings


def mode_of(settings: dict[str, Any]) -> str:
    mode = settings.get(MODE_FIELD, "OFF")
    return "OFF" if mode == "RECAPTCHA_PROVIDER_ENFORCEMENT_STATE_UNSPECIFIED" else mode


def describe(settings: dict[str, Any]) -> str:
    rules = settings.get("managedRules") or []
    scores = ", ".join(str(rule.get("endScore", 0)) for rule in rules) or "none"
    key = "ready" if settings.get("recaptchaKeys") else "none"
    return f"mode={mode_of(settings)} block-score={scores} key={key}"


def change(client: Identity, mode: str, block_score: float | None) -> dict[str, Any]:
    """Set the mode, and the blocked scores when enforcing. Return what is now stored."""
    before = client.settings()
    update: dict[str, Any] = {MODE_FIELD: mode}
    mask = f"recaptchaConfig.{MODE_FIELD}"
    if mode == "ENFORCE":
        if block_score is None:
            # Without a rule, Google accepts any token, including a bot's.
            raise BotCheckError("ENFORCE needs --block-score")
        if mode_of(before) != "AUDIT":
            raise BotCheckError("Run in AUDIT first and check the scores")
        if not before.get("recaptchaKeys"):
            raise BotCheckError("Google hasn't created the key yet. Wait and try again")
        update["managedRules"] = [{"endScore": block_score, "action": "BLOCK"}]
        mask += ",recaptchaConfig.managedRules"
    client.request("PATCH", f"?updateMask={mask}", {"recaptchaConfig": update})

    after = client.settings()
    if mode_of(after) != mode or any(
        after.get(field) != before.get(field)
        for field in {*before, *after} - {*update, "recaptchaKeys"}
    ):
        raise BotCheckError(f"Unexpected settings after the change: {describe(after)}")
    if mode == "ENFORCE" and [
        round(rule.get("endScore", 0), 1) for rule in after.get("managedRules") or []
    ] != [block_score]:
        raise BotCheckError(f"The block score wasn't stored: {describe(after)}")
    return after


def confirm(project: str, mode: str) -> None:
    print(f"Set the email bot check to {mode} in {project}? Type the project ID: ")
    try:
        with Path("/dev/tty").open(encoding="utf-8") as tty:
            reply = tty.readline().strip()
    except OSError as error:
        raise BotCheckError("A change needs confirmation in a terminal") from error
    if reply != project:
        raise BotCheckError("Cancelled")


def score(value: str) -> float:
    number = round(float(value), 1)
    if number != float(value) or not 0 <= number <= MAX_BLOCK_SCORE:
        raise argparse.ArgumentTypeError(
            f"use one decimal place, from 0.0 to {MAX_BLOCK_SCORE}"
        )
    return number


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Show or set the email bot check")
    parser.add_argument("environment", choices=("dev", "prod"))
    parser.add_argument("--set", dest="mode", choices=MODES)
    parser.add_argument(
        "--block-score",
        type=score,
        help="with ENFORCE: block requests scored this low or lower (0 is a likely bot)",
    )
    args = parser.parse_args(argv)
    if args.block_score is not None and args.mode != "ENFORCE":
        parser.error("--block-score only applies to --set ENFORCE")
    project = f"desirelines-{args.environment}"
    try:
        require_project(project)
        client = Identity(project)
        settings = client.settings()
        print(f"{project}: {describe(settings)}")
        if args.mode:
            confirm(project, args.mode)
            settings = change(client, args.mode, args.block_score)
            print(f"{project}: {describe(settings)}")
    except (BotCheckError, ReplayError) as error:
        print(f"Error: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
