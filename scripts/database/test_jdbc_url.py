"""Translate libpq connection URLs for Flyway's pgjdbc driver; never contact a database."""

import os
from pathlib import Path
import shutil
import subprocess

import pytest

_HERE = Path(__file__).parent
_SYSTEM_CAS = "sslfactory=org.postgresql.ssl.DefaultJavaSSLFactory"


def _translate(url: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [
            "/bin/bash",
            "-c",
            'set -euo pipefail; source "$1"; jdbc_url_from_libpq "$2"',
            "_",
            str(_HERE / "jdbc-url.sh"),
            url,
        ],
        capture_output=True,
        text=True,
        check=False,
    )


@pytest.mark.parametrize(
    ("url", "expected"),
    [
        (
            "postgresql://h/db?sslmode=verify-full&sslrootcert=system"
            "&channel_binding=require&application_name=flyway",
            f"jdbc:postgresql://h/db?sslmode=verify-full&{_SYSTEM_CAS}"
            "&channelBinding=require&ApplicationName=flyway",
        ),
        (
            "postgresql://h/db?sslmode=require&channel_binding=require&application_name=flyway",
            "jdbc:postgresql://h/db?sslmode=require&channelBinding=require&ApplicationName=flyway",
        ),
        (
            "postgresql://h/db?sslmode=verify-full&sslrootcert=/certs/ca.pem",
            "jdbc:postgresql://h/db?sslmode=verify-full&sslrootcert=/certs/ca.pem",
        ),
        ("postgresql://h:5432/db", "jdbc:postgresql://h:5432/db"),
        ("postgresql://h/db?", "jdbc:postgresql://h/db"),
        (
            "postgresql://h/db?application_name=my%20app&&sslmode=verify-full",
            "jdbc:postgresql://h/db?ApplicationName=my%20app&sslmode=verify-full",
        ),
    ],
)
def test_translates_libpq_parameters(url: str, expected: str) -> None:
    result = _translate(url)

    assert result.returncode == 0, result.stderr
    assert result.stdout == f"{expected}\n"


@pytest.mark.parametrize(
    ("url", "reason"),
    [
        (
            "postgresql://h/db?connect_timeout=s3cret-canary",
            "no pgjdbc translation: connect_timeout",
        ),
        ("postgresql://h/db?sslmode", "has no value: sslmode"),
        ("postgres://h/db?sslmode=verify-full", "must start with postgresql://"),
    ],
)
def test_refuses_untranslatable_urls_without_echoing_values(
    url: str, reason: str
) -> None:
    result = _translate(url)

    assert result.returncode == 1
    assert result.stdout == ""
    assert reason in result.stderr
    assert "s3cret-canary" not in result.stderr


def _migrate(
    tmp_path: Path, connection_string: str
) -> tuple[subprocess.CompletedProcess[str], Path]:
    """Run migrate.sh --dry-run with stub gcloud and docker that record Flyway's env file."""
    scripts = tmp_path / "repo/scripts/database"
    scripts.mkdir(parents=True)
    (tmp_path / "repo/schemas/database").mkdir(parents=True)
    for name in ("migrate.sh", "jdbc-url.sh"):
        shutil.copyfile(_HERE / name, scripts / name)
    binaries = tmp_path / "bin"
    binaries.mkdir()
    stubs = {
        "gcloud": '#!/bin/sh\ncase "$*" in *secrets*) printf "%s\\n" "$TEST_CONN" ;; esac\n',
        "docker": (
            "#!/bin/sh\n"
            '[ "$1" = run ] || exit 0\n'
            'while [ "$#" -gt 0 ]; do\n'
            '  [ "$1" = --env-file ] && cp "$2" "$TEST_FLYWAY_ENV"\n'
            "  shift\n"
            "done\n"
        ),
    }
    for name, content in stubs.items():
        stub = binaries / name
        stub.write_text(content)
        stub.chmod(0o755)
    flyway_env = tmp_path / "flyway.env"
    result = subprocess.run(
        ["/bin/bash", str(scripts / "migrate.sh"), "dev", "--dry-run"],
        env=os.environ
        | {
            "PATH": f"{binaries}:{os.defpath}",
            "TEST_CONN": connection_string,
            "TEST_FLYWAY_ENV": str(flyway_env),
        },
        capture_output=True,
        text=True,
        check=False,
    )
    return result, flyway_env


def test_migrate_passes_flyway_the_translated_url(tmp_path: Path) -> None:
    result, flyway_env = _migrate(
        tmp_path,
        "postgresql://flyway:pw@h/db?sslmode=verify-full&sslrootcert=system"
        "&channel_binding=require&application_name=flyway",
    )

    assert result.returncode == 0, result.stdout + result.stderr
    assert flyway_env.read_text().splitlines() == [
        f"FLYWAY_URL=jdbc:postgresql://h/db?sslmode=verify-full&{_SYSTEM_CAS}"
        "&channelBinding=require&ApplicationName=flyway",
        "FLYWAY_USER=flyway",
        "FLYWAY_PASSWORD=pw",
    ]


def test_migrate_stops_before_flyway_on_an_untranslatable_url(tmp_path: Path) -> None:
    result, flyway_env = _migrate(
        tmp_path, "postgresql://flyway:pw@h/db?connect_timeout=5"
    )

    assert result.returncode == 1
    assert "connect_timeout" in result.stderr
    assert not flyway_env.exists()
