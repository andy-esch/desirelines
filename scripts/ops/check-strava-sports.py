#!/usr/bin/env python3
"""Compare Strava's published sport types with our registry.

Strava adds ``sport_type`` values over time. Any that are missing from
``schemas/sports/sport_types.json`` should be mapped before an activity arrives
and falls into "other".

Exit codes:
  * ``0``: nothing is missing. Also returned for missing types without
    ``--strict``, and for an outage with ``--allow-fetch-failure``.
  * ``1``: types are missing and ``--strict`` was passed.
  * ``2``: the check could not run. ``--allow-fetch-failure`` excuses outages
    only (network errors, HTTP 408, 429 and 5xx). Anything else, such as a 404
    or a response without the list, means the check is broken and needs fixing.

Stdlib only, so it runs under any Python 3.11+ without ``uv``.
"""

import argparse
from http import HTTPStatus
from http.client import HTTPException
import json
from pathlib import Path
import sys
import urllib.error
import urllib.request

STRAVA_TYPES_URL = "https://developers.strava.com/swagger/sport_type.json"
DEFAULT_REGISTRY_PATH = (
    Path(__file__).resolve().parents[2] / "schemas" / "sports" / "sport_types.json"
)
TIMEOUT_SECONDS = 15


def fetch_strava_types() -> set[str]:
    """Download Strava's list of sport types."""
    request = urllib.request.Request(
        STRAVA_TYPES_URL, headers={"User-Agent": "desirelines-sport-sync/1.0"}
    )
    with urllib.request.urlopen(request, timeout=TIMEOUT_SECONDS) as response:  # noqa: S310 -- fixed https URL
        enum = json.load(response)["SportType"]["enum"]
    if not enum:
        raise ValueError("SportType enum is empty")
    return {str(value) for value in enum}


def is_outage(exc: Exception) -> bool:
    """Whether a fetch failure is temporary rather than a sign the file moved.

    ``HTTPError`` is an ``OSError``, so its status has to be checked first:
    otherwise a permanent 404 would pass for an outage.
    """
    if isinstance(exc, urllib.error.HTTPError):
        return exc.code >= HTTPStatus.INTERNAL_SERVER_ERROR or exc.code in {
            HTTPStatus.REQUEST_TIMEOUT,
            HTTPStatus.TOO_MANY_REQUESTS,
        }
    return isinstance(exc, (OSError, HTTPException))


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
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument(
        "--registry",
        type=Path,
        default=DEFAULT_REGISTRY_PATH,
        help="Path to schemas/sports/sport_types.json (default: %(default)s)",
    )
    parser.add_argument(
        "--strict", action="store_true", help="Exit 1 when types are missing."
    )
    parser.add_argument(
        "--allow-fetch-failure",
        action="store_true",
        help="Exit 0 when Strava is temporarily unreachable.",
    )
    args = parser.parse_args(argv)

    try:
        upstream = fetch_strava_types()
    except (OSError, HTTPException, KeyError, TypeError, ValueError) as exc:
        print(
            f"ERROR: failed to read {STRAVA_TYPES_URL}: {type(exc).__name__}: {exc}",
            file=sys.stderr,
        )
        return 0 if args.allow_fetch_failure and is_outage(exc) else 2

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
