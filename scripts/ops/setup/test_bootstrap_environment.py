"""Execute the bootstrap scripts with fixture-only CLIs; never contact GCP."""

import os
from pathlib import Path
import subprocess

import pytest

SCRIPT = Path(__file__).with_name("bootstrap-environment.sh")

EXPECTED_ROLES = {
    "roles/storage.admin",
    "roles/serviceusage.serviceUsageAdmin",
    "roles/iam.serviceAccountAdmin",
    "roles/iam.serviceAccountUser",
    "roles/iam.workloadIdentityPoolAdmin",
    "roles/resourcemanager.projectIamAdmin",
    "roles/run.admin",
    "roles/bigquery.admin",
    "roles/pubsub.admin",
    "roles/secretmanager.admin",
    "roles/datastore.admin",
    "roles/firebase.editor",
    "roles/cloudscheduler.admin",
    "roles/monitoring.admin",
    "roles/logging.configWriter",
}

RETIRED_ROLES = {
    "roles/editor",
    "roles/cloudfunctions.admin",
    "roles/artifactregistry.admin",
    "roles/secretmanager.secretAccessor",
}

# Like gcloud on a deployed project, which has a conditional binding, this refuses
# add/remove project IAM calls without --condition=None --quiet.
GCLOUD = """#!/bin/sh
case "$*" in
  "projects add-iam-policy-binding "*--condition=None*"--quiet"*)
    echo "add $*" >> "$TEST_IAM_LOG"
    ;;
  "projects add-iam-policy-binding "*)
    exit 1
    ;;
  "projects remove-iam-policy-binding "*--condition=None*"--quiet"*)
    echo "remove $*" >> "$TEST_IAM_LOG"
    ;;
  "projects remove-iam-policy-binding "*)
    exit 1
    ;;
  "projects get-iam-policy "*)
    echo "get $*" >> "$TEST_IAM_LOG"
    printf '%s\\n' "$TEST_EXISTING_ROLES"
    ;;
  "iam service-accounts add-iam-policy-binding "*--project=*--quiet*)
    ;;
  "iam service-accounts add-iam-policy-binding "*)
    exit 1
    ;;
  "iam service-accounts describe "*--project=*)
    ;;
  "iam service-accounts describe "*)
    exit 1
    ;;
  "iam roles describe "*--project=*) [ -n "$TEST_ROLE_EXISTS" ] ;;
  "iam roles create "*--quiet*|"iam roles update "*--quiet*)
    echo "role $*" >> "$TEST_IAM_LOG"
    ;;
  "iam roles "*) exit 1 ;;
  "config get-value project") echo "$TEST_PROJECT" ;;
  "config get-value account") echo operator@example.test ;;
  "auth application-default print-access-token") exit "$TEST_ADC_EXIT" ;;
esac
"""
TERRAFORM = """#!/bin/sh
echo "$GOOGLE_IMPERSONATE_SERVICE_ACCOUNT $*" >> "$TEST_CALLS"
"""


def _extract_role(line: str) -> str:
    for token in line.split():
        if token.startswith("--role="):
            return token.removeprefix("--role=")
    raise AssertionError(f"no --role= flag in: {line}")


def bootstrap(
    tmp_path: Path,
    environment: str,
    *,
    adc_exit: int = 0,
    existing_roles: tuple[str, ...] = (),
    role_exists: bool = False,
) -> tuple[subprocess.CompletedProcess[str], list[str], list[str]]:
    """Run bootstrap-environment.sh, returning result, Terraform calls, and IAM log."""
    (tmp_path / "terraform").mkdir()
    binaries = tmp_path / "bin"
    binaries.mkdir()
    for name, content in {"gcloud": GCLOUD, "terraform": TERRAFORM}.items():
        command = binaries / name
        command.write_text(content)
        command.chmod(0o755)
    calls = tmp_path / "calls.log"
    calls.touch()
    iam_log = tmp_path / "iam.log"
    iam_log.touch()
    result = subprocess.run(
        ["/bin/bash", str(SCRIPT), environment],
        cwd=tmp_path,
        env=os.environ
        | {
            "PATH": f"{binaries}:{os.defpath}",
            "TEST_PROJECT": f"desirelines-{environment}",
            "TEST_ADC_EXIT": str(adc_exit),
            "TEST_CALLS": str(calls),
            "TEST_IAM_LOG": str(iam_log),
            "TEST_ROLE_EXISTS": "1" if role_exists else "",
            "TEST_EXISTING_ROLES": "\n".join(existing_roles),
        },
        capture_output=True,
        text=True,
        check=False,
        timeout=30,
    )
    return result, calls.read_text().splitlines(), iam_log.read_text().splitlines()


@pytest.mark.parametrize(
    ("environment", "approval"), [("dev", " -auto-approve"), ("prod", "")]
)
def test_terraform_runs_as_the_service_account_and_prod_reviews_the_plan(
    tmp_path: Path, environment: str, approval: str
) -> None:
    result, calls, iam_log = bootstrap(tmp_path, environment)
    assert result.returncode == 0, result.stdout + result.stderr
    assert "Terraform service account ready" in result.stdout
    project = f"desirelines-{environment}"
    account = f"terraform-desirelines@{project}.iam.gserviceaccount.com"
    assert calls == [
        f"{account} init",
        f"{account} apply -var=gcp_project_id={project}{approval}",
    ]
    added = [_extract_role(line) for line in iam_log if line.startswith("add ")]
    removed = [_extract_role(line) for line in iam_log if line.startswith("remove ")]
    get_lines = [line for line in iam_log if line.startswith("get ")]
    assert len(get_lines) == 1
    assert (
        f'--filter=bindings.members="serviceAccount:{account}" AND -bindings.condition:*'
        in get_lines[0]
    )
    assert all(
        f"--member=serviceAccount:{account}" in line
        for line in iam_log
        if line.startswith(("add ", "remove "))
    )
    assert set(added) == EXPECTED_ROLES
    assert len(added) == len(EXPECTED_ROLES)
    assert not (set(added) & RETIRED_ROLES)
    assert removed == []


def test_prunes_retired_roles_only_after_granting_scoped_roles(
    tmp_path: Path,
) -> None:
    existing = (
        "roles/editor",
        "roles/editor.custom",
        "roles/cloudfunctions.admin",
        "roles/artifactregistry.admin",
        "roles/secretmanager.secretAccessor",
        "roles/storage.admin",
    )
    result, _, iam_log = bootstrap(tmp_path, "dev", existing_roles=existing)
    assert result.returncode == 0, result.stdout + result.stderr

    add_indices = [i for i, line in enumerate(iam_log) if line.startswith("add ")]
    remove_indices = [i for i, line in enumerate(iam_log) if line.startswith("remove ")]
    assert max(add_indices) < min(remove_indices)

    removed = {_extract_role(iam_log[i]) for i in remove_indices}
    assert removed == RETIRED_ROLES


def test_missing_credentials_stop_before_terraform(tmp_path: Path) -> None:
    result, calls, _ = bootstrap(tmp_path, "dev", adc_exit=1)
    assert result.returncode != 0
    assert "gcloud auth application-default login" in result.stdout
    assert calls == []


@pytest.mark.parametrize(("exists", "verb"), [(False, "create"), (True, "update")])
def test_creates_or_updates_the_custom_roles(
    tmp_path: Path, exists: bool, verb: str
) -> None:
    result, _, iam_log = bootstrap(tmp_path, "dev", role_exists=exists)
    assert result.returncode == 0, result.stdout + result.stderr
    roles = [line for line in iam_log if line.startswith("role ")]
    # Nothing that reads or changes users, client secrets or the password hash key.
    expected = {
        "identityPlatformConfigEditor": "firebaseauth.configs.get,firebaseauth.configs.update",
        "signInLinkSender": "firebaseauth.users.sendEmail",
    }
    assert len(roles) == len(expected)
    for line, (role, permissions) in zip(roles, expected.items(), strict=True):
        assert line.startswith(f"role iam roles {verb} {role} ")
        assert "--project=desirelines-dev" in line
        granted = [t for t in line.split() if t.startswith("--permissions=")]
        assert granted == [f"--permissions={permissions}"]
