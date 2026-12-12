#!/usr/bin/env python3
"""Diff Strava's upstream SportType enum against our local sport registry.

Strava periodically adds new `sport_type` enum values to their API (e.g.,
``HighIntensityIntervalTraining`` was added some time after the original
``HIIT``). When that happens, we want to know *before* a user's webhook
arrives and gets bucketed into "other" so we can map the new value into the
right category in ``schemas/sports/sport_types.json``.

This script:
  1. Downloads Strava's SportType schema from a configurable URL (default:
     https://developers.strava.com/swagger/sport_type.json).
  2. Extracts the ``SportType`` enum values.
  3. Compares them against ``types`` and ``excludedTypes`` in each category's
     ``mappings["strava.sport_type"]`` in the version-2.0 registry.
  4. Prints any sports that are in Strava but not in our registry.

Exit codes:
  * ``0`` — registry is in sync (no missing sports); OR drift was detected
    and the script was invoked without ``--strict``; OR Strava could not be
    reached and ``--allow-fetch-failure`` was passed.
  * ``1`` — drift detected and ``--strict`` was passed. Use this in CI to
    fail the build.
  * ``2`` — operational failure (Strava unreachable, a response without the
    SportType enum, or an unreadable local registry). Pass
    ``--allow-fetch-failure`` to downgrade a transient outage (network error,
    HTTP 408, 429 or 5xx) to exit 0 in a scheduled CI job. Every other failure
    still exits 2, because it means this check has stopped working: the file
    moved, its shape changed, or the registry is malformed.

Usage:
    python3 scripts/ops/check-strava-sports.py            # warn-only mode
    python3 scripts/ops/check-strava-sports.py --strict   # CI-friendly mode
    python3 scripts/ops/check-strava-sports.py --strict --allow-fetch-failure  # scheduled CI: tolerate outages
    python3 scripts/ops/check-strava-sports.py --swagger-url <url>

Stdlib only — no dependencies. Runs under any Python 3.11+ on PATH so the
recipe and any CI job that wires it up don't need ``uv``.
"""

import argparse
from http import HTTPStatus
from http.client import HTTPException
import json
from pathlib import Path
import sys
from typing import Any
import urllib.error
import urllib.request

DEFAULT_SWAGGER_URL = "https://developers.strava.com/swagger/sport_type.json"
DEFAULT_REGISTRY_PATH = (
    Path(__file__).resolve().parents[2] / "schemas" / "sports" / "sport_types.json"
)
DEFAULT_TIMEOUT_SECONDS = 15


def fetch_swagger(url: str, timeout: int) -> dict[str, Any]:
    """Download and parse the Strava schema document."""
    req = urllib.request.Request(  # noqa: S310 -- offline tooling; URL defaults to Strava's well-known docs endpoint
        url, headers={"User-Agent": "desirelines-sport-sync/1.0"}
    )
    # nosemgrep: python.lang.security.audit.dynamic-urllib-use-detected -
    # URL is configurable but defaults to Strava's well-known docs endpoint;
    # only consumed by this offline tooling.
    with urllib.request.urlopen(req, timeout=timeout) as resp:  # noqa: S310 -- offline tooling; see fetch_swagger URL note
        if resp.status != HTTPStatus.OK:
            raise RuntimeError(f"swagger fetch returned HTTP {resp.status}")
        data = json.loads(resp.read().decode("utf-8"))
    if not isinstance(data, dict):
        raise TypeError("swagger document is not a JSON object")
    return data


def is_transient(exc: Exception) -> bool:
    """Whether a fetch failure looks like an outage rather than a moved file.

    ``HTTPError`` is an ``OSError``, so its status has to be checked first:
    otherwise a permanent 404 would pass for an outage.
    """
    if isinstance(exc, urllib.error.HTTPError):
        return exc.code >= HTTPStatus.INTERNAL_SERVER_ERROR or exc.code in {
            HTTPStatus.REQUEST_TIMEOUT,
            HTTPStatus.TOO_MANY_REQUESTS,
        }
    return isinstance(exc, (OSError, HTTPException))


def extract_strava_sport_types(swagger: dict[str, Any]) -> set[str]:
    """Find the SportType enum in a Strava schema document.

    Strava publishes it in its own file, as a top-level ``SportType``. The
    Swagger 2.0 (``definitions``) and OpenAPI 3.x (``components.schemas``)
    locations are also accepted, so ``--swagger-url`` can point at a full spec.
    """
    components = swagger.get("components") or {}
    for schemas in (swagger, swagger.get("definitions"), components.get("schemas")):
        sport = (schemas or {}).get("SportType") or {}
        enum = sport.get("enum")
        if enum:
            return {str(v) for v in enum}

    raise RuntimeError(
        "SportType enum not found in swagger. Strava may have restructured "
        "their docs — inspect the JSON manually and update this script."
    )


def load_registry_types(registry_path: Path) -> set[str]:
    """Union of every sport_type declared in our local registry.

    Includes ``excludedTypes`` so that e.g. ``EBikeRide`` (which lives under
    cycling's excluded list but is the primary type for the ebike category)
    is treated as "known", not flagged as missing. Strips the internal
    sentinel value used to satisfy the ``types min=1`` validator on
    the "other" catch-all category — that sentinel is never a real Strava
    sport_type.
    """
    with registry_path.open() as f:
        data = json.load(f)

    if data["version"] != "2.0":
        raise ValueError("expected internal sport registry version 2.0")
    seen: set[str] = set()
    categories = data["sportCategories"]
    if not isinstance(categories, dict) or not categories:
        raise ValueError("sportCategories must be a nonempty object")
    for category in categories.values():
        mapping = category["mappings"]["strava.sport_type"]
        for key in ("types", "excludedTypes"):
            values = mapping[key] if key == "types" else mapping.get(key, [])
            if (
                not isinstance(values, list)
                or not all(isinstance(value, str) and value for value in values)
                or (key == "types" and not values)
            ):
                raise ValueError(f"invalid strava.sport_type {key}")
            seen.update(values)
    seen.discard("__unmapped_sport_type__")
    return seen


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--swagger-url",
        default=DEFAULT_SWAGGER_URL,
        help="Strava SportType schema URL (default: %(default)s)",
    )
    parser.add_argument(
        "--registry",
        type=Path,
        default=DEFAULT_REGISTRY_PATH,
        help="Path to schemas/sports/sport_types.json (default: %(default)s)",
    )
    parser.add_argument(
        "--strict",
        action="store_true",
        help="Exit non-zero when drift is detected (use in CI).",
    )
    parser.add_argument(
        "--allow-fetch-failure",
        action="store_true",
        help=(
            "Treat a transient outage (network error, HTTP 408, 429 or 5xx) "
            "as a warning and exit 0, for scheduled CI jobs. Any other "
            "failure, such as a 404 or a response without the enum, still "
            "exits 2."
        ),
    )
    parser.add_argument(
        "--timeout",
        type=int,
        default=DEFAULT_TIMEOUT_SECONDS,
        help="HTTP timeout in seconds (default: %(default)s).",
    )
    args = parser.parse_args(argv)

    try:
        swagger = fetch_swagger(args.swagger_url, args.timeout)
    except (OSError, HTTPException, RuntimeError, TypeError, ValueError) as exc:
        print(f"ERROR: failed to fetch Strava swagger: {exc}", file=sys.stderr)
        return 0 if args.allow_fetch_failure and is_transient(exc) else 2

    try:
        upstream = extract_strava_sport_types(swagger)
    except RuntimeError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 2

    try:
        local = load_registry_types(args.registry)
    except (OSError, ValueError, KeyError, TypeError) as exc:
        print(f"ERROR: failed to read registry {args.registry}: {exc}", file=sys.stderr)
        return 2

    missing = sorted(upstream - local)
    extra = sorted(local - upstream)

    print(f"Strava SportType enum values: {len(upstream)}")
    print(f"Registry sport_types: {len(local)}")
    print(f"Missing from registry: {len(missing)}")
    if missing:
        print("  Add the following to schemas/sports/sport_types.json:")
        for sport in missing:
            print(f"    - {sport}")
    if extra:
        print(
            f"Registered locally but no longer in Strava enum: {len(extra)}\n"
            "  (Usually safe — Strava rarely removes values; double-check before pruning.)"
        )
        for sport in extra:
            print(f"    - {sport}")

    if missing and args.strict:
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
