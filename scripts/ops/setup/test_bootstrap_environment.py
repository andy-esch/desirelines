"""Execute the bootstrap script with fixture-only CLIs; never contact GCP."""

import os
from pathlib import Path
import subprocess

import pytest

SCRIPT = Path(__file__).with_name("bootstrap-environment.sh")

# Like gcloud on a deployed project, which has a conditional binding, this refuses a
# role without --condition.
GCLOUD = """#!/bin/sh
case "$*" in
  "projects add-iam-policy-binding "*--condition=None) ;;
  "projects add-iam-policy-binding "*) exit 1 ;;
  "config get-value project") echo "$TEST_PROJECT" ;;
  "config get-value account") echo operator@example.test ;;
  "auth application-default print-access-token") exit "$TEST_ADC_EXIT" ;;
esac
"""
TERRAFORM = """#!/bin/sh
echo "$GOOGLE_IMPERSONATE_SERVICE_ACCOUNT $*" >> "$TEST_CALLS"
"""


def bootstrap(
    tmp_path: Path, environment: str, *, adc_exit: int = 0
) -> tuple[subprocess.CompletedProcess[str], list[str]]:
    """Run the script, returning its result and each Terraform call's identity and
    arguments.
    """
    (tmp_path / "terraform").mkdir()
    binaries = tmp_path / "bin"
    binaries.mkdir()
    for name, content in {"gcloud": GCLOUD, "terraform": TERRAFORM}.items():
        command = binaries / name
        command.write_text(content)
        command.chmod(0o755)
    calls = tmp_path / "calls.log"
    calls.touch()
    result = subprocess.run(
        ["/bin/bash", str(SCRIPT), environment],
        cwd=tmp_path,
        env=os.environ
        | {
            "PATH": f"{binaries}:{os.defpath}",
            "TEST_PROJECT": f"desirelines-{environment}",
            "TEST_ADC_EXIT": str(adc_exit),
            "TEST_CALLS": str(calls),
        },
        capture_output=True,
        text=True,
        check=False,
        timeout=30,
    )
    return result, calls.read_text().splitlines()


@pytest.mark.parametrize(
    ("environment", "approval"), [("dev", " -auto-approve"), ("prod", "")]
)
def test_terraform_runs_as_the_service_account_and_prod_reviews_the_plan(
    tmp_path: Path, environment: str, approval: str
) -> None:
    result, calls = bootstrap(tmp_path, environment)
    assert result.returncode == 0, result.stdout + result.stderr
    assert "Terraform service account ready" in result.stdout
    project = f"desirelines-{environment}"
    account = f"terraform-desirelines@{project}.iam.gserviceaccount.com"
    assert calls == [
        f"{account} init",
        f"{account} apply -var=gcp_project_id={project}{approval}",
    ]


def test_missing_credentials_stop_before_terraform(tmp_path: Path) -> None:
    result, calls = bootstrap(tmp_path, "dev", adc_exit=1)
    assert result.returncode != 0
    assert "gcloud auth application-default login" in result.stdout
    assert calls == []
