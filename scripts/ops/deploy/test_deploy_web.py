"""Execute the deployment script with fixture-only CLIs; never contact Firebase."""

from collections.abc import Callable
import fcntl
import os
from pathlib import Path
import pty
import shutil
import subprocess
import termios

import pytest

SCRIPT = Path(__file__).with_name("deploy-web.sh")
Deploy = Callable[..., subprocess.CompletedProcess[str]]


@pytest.fixture
def calls(tmp_path: Path) -> Path:
    """One line per stubbed command, in the order the script ran them."""
    log = tmp_path / "calls.log"
    log.touch()
    return log


@pytest.fixture
def web_dir(tmp_path: Path) -> Path:
    web = tmp_path / "repo/packages/web"
    web.mkdir(parents=True)
    (web / "package.json").write_text("{}")
    return web


@pytest.fixture
def deploy(tmp_path: Path, calls: Path, web_dir: Path) -> Deploy:
    """Run a copy of the script. ``answer`` is typed at its terminal; without
    one it has no terminal, as in CI.
    """
    script = tmp_path / "repo/scripts/ops/deploy" / SCRIPT.name
    script.parent.mkdir(parents=True)
    shutil.copyfile(SCRIPT, script)
    shutil.copyfile(
        SCRIPT.parent.parent / "_gcp_env.sh", script.parent.parent / "_gcp_env.sh"
    )
    binaries = tmp_path / "bin"
    binaries.mkdir()
    stubs = {
        "firebase": "",
        "npm": "mkdir -p build",
        "infisical": "echo VITE_MAPBOX_TOKEN=pk.test",
    }
    for name, action in stubs.items():
        command = binaries / name
        command.write_text(f'#!/bin/sh\necho "{name} $*" >> "$TEST_CALLS"\n{action}\n')
        command.chmod(0o755)
    environment = os.environ | {
        "PATH": f"{binaries}:{os.defpath}",
        "TEST_CALLS": str(calls),
    }

    def run(*args: str, answer: str | None = None) -> subprocess.CompletedProcess[str]:
        keyboard, terminal = pty.openpty()
        # Nobody reads the echoed answer, and macOS won't let the script exit until
        # it is read.
        settings = termios.tcgetattr(terminal)
        settings[3] &= ~termios.ECHO
        termios.tcsetattr(terminal, termios.TCSANOW, settings)

        def use_terminal() -> None:
            fcntl.ioctl(terminal, termios.TIOCSCTTY, 0)

        try:
            if answer is not None:
                os.write(keyboard, f"{answer}\n".encode())
            return subprocess.run(
                ["/bin/bash", str(script), *args],
                env=environment,
                capture_output=True,
                text=True,
                check=False,
                timeout=30,
                # A new session starts without a terminal.
                start_new_session=True,
                preexec_fn=use_terminal if answer is not None else None,
            )
        finally:
            os.close(keyboard)
            os.close(terminal)

    return run


def deploys(calls: Path) -> list[str]:
    return [
        line
        for line in calls.read_text().splitlines()
        if line.startswith("firebase deploy ")
    ]


@pytest.mark.parametrize("environment", ["local", "dev"])
@pytest.mark.parametrize(
    ("flags", "targets"),
    [([], "hosting,firestore:rules"), (["--hosting-only"], "hosting")],
)
def test_non_prod_deploys_without_a_prompt(
    deploy: Deploy, calls: Path, environment: str, flags: list[str], targets: str
) -> None:
    result = deploy(environment, *flags)
    assert result.returncode == 0, result.stdout + result.stderr
    assert deploys(calls) == [
        f"firebase deploy --only {targets} --project desirelines-{environment}"
    ]


@pytest.mark.parametrize(
    ("flags", "targets", "notice"),
    [
        ([], "hosting,firestore:rules", "AND the Firestore security rules"),
        (["--hosting-only"], "hosting", "web app only"),
    ],
)
def test_prod_says_what_ships_and_deploys_after_yes(
    deploy: Deploy,
    calls: Path,
    web_dir: Path,
    flags: list[str],
    targets: str,
    notice: str,
) -> None:
    result = deploy("prod", *flags, answer="yes")
    assert result.returncode == 0, result.stdout + result.stderr
    assert notice in result.stdout
    assert deploys(calls) == [
        f"firebase deploy --only {targets} --project desirelines-prod"
    ]
    assert not (web_dir / ".env.production.local").exists()


@pytest.mark.parametrize("answer", ["y", "no", "", None])
def test_prod_stops_before_doing_anything_without_yes(
    deploy: Deploy, calls: Path, answer: str | None
) -> None:
    result = deploy("prod", answer=answer)
    assert result.returncode != 0
    assert calls.read_text() == ""


def test_unknown_option_refuses_before_any_deploy(deploy: Deploy, calls: Path) -> None:
    result = deploy("local", "--unknown")
    assert result.returncode != 0
    assert "unknown option" in result.stdout
    assert calls.read_text() == ""
