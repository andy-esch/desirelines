"""Executable drift checks for the deauthorization store, queue, and cache inventory.

Walks Flyway SQL migrations, Terraform BigQuery/Pub/Sub definitions,
``firestore.rules``, Python/Go Firestore collection references, Firebase Auth
profile writes, and cache TTL defaults against ``schemas/activities/deauthorization_store_inventory.json``.
Adding an unlisted store, queue, or cache TTL fails normal CI.
"""

from collections.abc import Iterable
import json
from pathlib import Path
import re
from typing import Any
from unittest.mock import Mock, patch

from google.auth.credentials import AnonymousCredentials  # pants: no-infer-dep
from google.cloud.firestore_v1 import Client
from google.cloud.firestore_v1.document import DocumentReference
import pytest

from stravapipe.adapters.firestore import account_deletion, activity_connection

_VALID_STATUSES = {"covered", "exempt", "runtime_gap", "staged_gap"}


def _repo_root() -> Path:
    for parent in Path(__file__).resolve().parents:
        if (
            parent / "schemas/activities/deauthorization_store_inventory.json"
        ).exists():
            return parent
    raise FileNotFoundError("Could not locate repository root")


def _load_inventory() -> dict[str, Any]:
    path = _repo_root() / "schemas/activities/deauthorization_store_inventory.json"
    result: dict[str, Any] = json.loads(path.read_text(encoding="utf-8"))
    return result


def _hcl_block(text: str, open_brace_idx: int) -> str:
    depth = 0
    for idx in range(open_brace_idx, len(text)):
        if text[idx] == "{":
            depth += 1
        elif text[idx] == "}":
            depth -= 1
            if depth == 0:
                return text[open_brace_idx + 1 : idx]
    return text[open_brace_idx + 1 :]


def extract_postgres_tables(sql_texts: Iterable[str]) -> tuple[set[str], set[str]]:
    """Return (active_tables, cascade_from_activities) from Flyway SQL."""
    tables: set[str] = set()
    cascading: set[str] = set()
    create_re = re.compile(
        r"CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:\w+\.)?(\w+)\s*\((.*?)\);",
        re.IGNORECASE | re.DOTALL,
    )
    drop_re = re.compile(
        r"DROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?(?:\w+\.)?(\w+)", re.IGNORECASE
    )
    fk_cascade_re = re.compile(
        r"REFERENCES\s+(?:\w+\.)?activities\s*\(\s*id\s*\).*?ON\s+DELETE\s+CASCADE",
        re.IGNORECASE | re.DOTALL,
    )
    for raw in sql_texts:
        sql = re.sub(r"--[^\n]*", "", raw)
        for m in create_re.finditer(sql):
            name, body = m.group(1), m.group(2)
            tables.add(name)
            if fk_cascade_re.search(body):
                cascading.add(name)
        for m in drop_re.finditer(sql):
            tables.discard(m.group(1))
            cascading.discard(m.group(1))
    return tables, cascading


def extract_pg_deleted_tables(repo_source: str, sql_texts: Iterable[str]) -> set[str]:
    """Follow direct deletes and the SQL functions called by delete_by_user."""
    m = re.search(r"def delete_by_user\(.*?\n(?=\n    def |\Z)", repo_source, re.DOTALL)
    if m is None:
        return set()
    purge = m.group(0)
    bodies = [purge]
    for sql in sql_texts:
        for name, body in re.findall(
            r"CREATE FUNCTION desirelines\.(\w+)\(.*?AS \$\$(.*?)\$\$;",
            sql,
            re.DOTALL,
        ):
            if f"desirelines.{name}(" in purge:
                bodies.append(body)
    return set(
        re.findall(r"DELETE\s+FROM\s+(?:\w+\.)?(\w+)", "\n".join(bodies), re.IGNORECASE)
    )


def extract_bigquery_tables(
    tf_texts: Iterable[str], bq_deletion_source: str
) -> tuple[set[str], set[str]]:
    """Return (all_tables, purged_tables) from Terraform and BQUserDeletionService.

    Fails loudly if a ``google_bigquery_table`` resource uses an unresolvable
    ``table_id`` expression instead of silently skipping it.
    """
    tf_all = "\n".join(tf_texts)
    tables: set[str] = set()
    res_re = re.compile(r'resource\s+"google_bigquery_table"\s+"(\w+)"\s*\{')
    for m in res_re.finditer(tf_all):
        body = _hcl_block(tf_all, m.end() - 1)
        tid = re.search(r'table_id\s*=\s*"([^"]+)"', body)
        if tid:
            tables.add(tid.group(1))
            continue
        for_each_local = re.search(r"for_each\s*=.*local\.(\w+)", body)
        if for_each_local:
            local_decl = re.search(rf"{for_each_local.group(1)}\s*=\s*\{{", tf_all)
            if local_decl:
                local_body = _hcl_block(tf_all, local_decl.end() - 1)
                found = re.findall(r"^\s*(\w+)\s*=\s*\{", local_body, re.M)
                if found:
                    tables.update(found)
                    continue
        raise AssertionError(
            f"Unresolvable google_bigquery_table.{m.group(1)} table_id expression"
        )

    # Literal names, so that a hardcoded table still reaches the inventory check.
    purged: set[str] = set(re.findall(r'_table\("([^"]+)"\)', bq_deletion_source))
    live_const = re.search(r'LIVE_ACTIVITIES_TABLE\s*=\s*"([^"]+)"', bq_deletion_source)
    if live_const and "_table(LIVE_ACTIVITIES_TABLE)" in bq_deletion_source:
        purged.add(live_const.group(1))
    tables.update(purged)
    return tables, purged


def extract_firestore_rules_paths(rules_text: str) -> set[str]:
    """Walk nested match blocks in firestore.rules and normalize userId -> uid."""
    no_comments = re.sub(r"//[^\n]*", "", rules_text)
    paths: set[str] = set()
    stack: list[tuple[str, int]] = []
    depth = 0
    token_re = re.compile(r"match\s+/(\S+)\s*\{|(\{)|(\})")

    for m in token_re.finditer(no_comments):
        if m.group(1) is not None:
            seg = m.group(1).strip("/")
            depth += 1
            if not seg.startswith("databases/"):
                stack.append((seg, depth))
                full = "/".join(part for part, _ in stack).replace("{userId}", "{uid}")
                if full != "users/{uid}":
                    paths.add(full)
        elif m.group(2) is not None:
            depth += 1
        else:
            depth -= 1
            while stack and depth < stack[-1][1]:
                stack.pop()
    return paths


def extract_firestore_collections(
    py_sources: Iterable[str], go_sources: Iterable[str]
) -> set[str]:
    """Scan Python ``.collection(...)`` calls and Go ``*Collection`` constants."""
    collections: set[str] = set()

    for src in py_sources:
        consts = dict(re.findall(r'^([A-Z][A-Z0-9_]+)\s*=\s*"([^"]+)"', src, re.M))
        for arg in re.findall(r"\.collection\(\s*([^)]+?)\s*\)", src):
            lit = re.fullmatch(r'"([^"]+)"|\'([^\']+)\'', arg)
            if lit:
                collections.add(lit.group(1) or lit.group(2))
            elif arg in consts:
                collections.add(consts[arg])

    for src in go_sources:
        collections.update(re.findall(r'\w+Collection\s*=\s*"([^"]+)"', src))

    return collections


def extract_firestore_documents(
    go_token_types: str, web_sources: Iterable[str]
) -> set[str]:
    """Return ``users/{uid}`` private and web document paths.

    The registry's connection document isn't included.
    """
    private = re.findall(r'\w+Document\s*=\s*"([^"]+)"', go_token_types)
    documents = {f"users/{{uid}}/private/{name}" for name in private}
    for source in web_sources:
        versions = re.findall(r'\bversion: string = "([^"]+)"', source)
        for path in re.findall(r"`users/\$\{[^}]*\}/([^`]+)`", source):
            if "${" not in path:
                documents.add(f"users/{{uid}}/{path}")
                continue
            assert path == "config/${this.version}", f"Unresolvable web path {path!r}"
            assert versions, "Can't find the web config's default version"
            documents.update(f"users/{{uid}}/config/{v}" for v in versions)
    return documents


def deleted_documents(cleanup: str) -> set[str]:
    """Record the paths a cleanup function deletes, without a Firestore server.

    Registry records are left out here. The emulator tests cover their deletion.
    """
    client = Client(project="demo", credentials=AnonymousCredentials())
    transaction = Mock()
    held = Mock(status=activity_connection.DISCONNECTED)
    config = Mock()
    config.to_dict.return_value = None
    with (
        patch.object(activity_connection, "transactional", lambda function: function),
        patch.object(client, "transaction", return_value=transaction),
        patch.object(DocumentReference, "get", return_value=config),
        patch.object(
            activity_connection, "_disconnect_cleanup_targets", return_value=([], held)
        ),
        patch.object(activity_connection, "_deletion_targets", return_value=([], None)),
        patch.object(
            activity_connection,
            "claimed_invitations",
            return_value=[client.document("invitations/{claimed}")],
        ),
    ):
        if cleanup == "scoped":
            activity_connection.finalize_connection_cleanup(
                client, "{uid}", "111", generation="2026-12-01T00:00:00Z"
            )
        else:
            activity_connection.delete_user_documents(client, "{uid}", "111")
    return {call.args[0].path for call in transaction.delete.call_args_list}


def extract_firebase_auth_fields(go_sources: Iterable[str]) -> set[str]:
    """Return profile fields set on a Firebase Auth user by the Go services."""
    fields: set[str] = set()
    for src in go_sources:
        if re.search(r"\.UserTo(?:Create|Update|Import)\b", src):
            fields.update(re.findall(r"\.(DisplayName|PhotoURL)\(", src))
    return fields


def extract_pubsub_queues(tf_texts: Iterable[str]) -> dict[str, dict[str, int | None]]:
    """Extract every Pub/Sub topic and subscription resource from Terraform."""
    tf_all = "\n".join(tf_texts)
    local_durations = {
        f"local.{name}": int(secs)
        for name, secs in re.findall(r'(\w+)\s*=\s*"(\d+)s"', tf_all)
    }

    queues: dict[str, dict[str, int | None]] = {}
    res_re = re.compile(
        r'resource\s+"(google_pubsub_(?:topic|subscription))"\s+"(\w+)"\s*\{'
    )
    for m in res_re.finditer(tf_all):
        body = _hcl_block(tf_all, m.end() - 1)
        ret_lit = re.search(r'message_retention_duration\s*=\s*"(\d+)s"', body)
        ret_loc = re.search(r"message_retention_duration\s*=\s*(local\.\w+)", body)
        retention = (
            int(ret_lit.group(1))
            if ret_lit
            else local_durations.get(ret_loc.group(1))
            if ret_loc
            else None
        )
        attempts = re.search(r"max_delivery_attempts\s*=\s*(\d+)", body)
        queues[f"{m.group(1)}.{m.group(2)}"] = {
            "retention_seconds": retention,
            "max_delivery_attempts": int(attempts.group(1)) if attempts else None,
        }
    return queues


def extract_cache_ttls(
    tf_vars_text: str, apigateway_cfg: str, dispatcher_cfg: str
) -> dict[str, tuple[str, str | None]]:
    """Discover every ``*_cache_ttl`` Terraform default and its Go constant default."""
    tf_ttls = dict(
        re.findall(
            r'(\w+_cache_ttl)\s*=\s*optional\(string,\s*"([^"]+)"\)', tf_vars_text
        )
    )

    def _go_const(src: str, name: str) -> str:
        m = re.search(rf"{name}\s*=\s*([^\n/]+)", src)
        assert m is not None, f"Missing Go constant {name}"
        return m.group(1).strip()

    go_defaults = {
        "api_allowlist_cache_ttl": _go_const(
            apigateway_cfg, "DefaultAllowlistCacheTTL"
        ),
        "dispatcher_allowlist_cache_ttl": _go_const(
            dispatcher_cfg, "DefaultAllowlistCacheTTL"
        ),
        "dispatcher_token_cache_ttl": _go_const(dispatcher_cfg, "DefaultTokenCacheTTL"),
    }
    return {k: (ttl, go_defaults.get(k)) for k, ttl in tf_ttls.items()}


def assert_matches_inventory(
    discovered: set[str], inventory_entries: dict[str, Any], *, surface: str
) -> None:
    listed = set(inventory_entries)
    unlisted = sorted(discovered - listed)
    stale = sorted(listed - discovered)
    if unlisted or stale:
        parts = []
        if unlisted:
            parts.append(f"unlisted {surface}: {unlisted}")
        if stale:
            parts.append(f"stale {surface}: {stale}")
        raise AssertionError("; ".join(parts))


class TestDeauthorizationStoreInventoryDrift:
    """Fail CI when any store, Firestore collection/rule, queue, or cache TTL drifts."""

    def test_inventory_dispositions_are_valid(self) -> None:
        inventory = _load_inventory()
        for section in (
            "postgres_tables",
            "bigquery_tables",
            "firestore_collections",
            "firestore_rules_paths",
            "firebase_auth_fields",
            "pubsub_queues",
        ):
            assert inventory[section], f"{section} must not be empty"
            for name, meta in inventory[section].items():
                assert meta["status"] in _VALID_STATUSES, f"{section}.{name}"
                assert isinstance(meta["reason"], str), f"{section}.{name}"
                assert meta["reason"].strip(), f"{section}.{name}"

    def test_postgres_migrations_match_inventory(self) -> None:
        root = _repo_root()
        inventory = _load_inventory()
        sql_texts = [
            p.read_text(encoding="utf-8")
            for p in sorted((root / "schemas/database/migrations").glob("V*.sql"))
        ]
        tables, cascading = extract_postgres_tables(sql_texts)
        assert_matches_inventory(
            tables, inventory["postgres_tables"], surface="postgres_tables"
        )

        repo_src = (
            root / "packages/stravapipe/src/stravapipe/adapters/postgres/_repository.py"
        ).read_text(encoding="utf-8")
        deleted = extract_pg_deleted_tables(repo_src, sql_texts)
        for name, meta in inventory["postgres_tables"].items():
            if meta["status"] == "covered":
                assert name in deleted or name in cascading, (
                    f"postgres table {name!r} marked covered but not deleted/cascaded"
                )

    def test_bigquery_tables_match_inventory(self) -> None:
        root = _repo_root()
        inventory = _load_inventory()
        tf_texts = [
            p.read_text(encoding="utf-8")
            for p in sorted((root / "terraform/modules/desirelines").glob("*.tf"))
        ]
        bq_src = (
            root
            / "packages/stravapipe/src/stravapipe/application/deletion/bq_user_deletion_service.py"
        ).read_text(encoding="utf-8")
        tables, purged = extract_bigquery_tables(tf_texts, bq_src)
        assert_matches_inventory(
            tables, inventory["bigquery_tables"], surface="bigquery_tables"
        )
        for name, meta in inventory["bigquery_tables"].items():
            if meta["status"] == "covered":
                assert name in purged, (
                    f"BigQuery table {name!r} marked covered but not purged"
                )

    def test_firestore_rules_and_collections_match_inventory(self) -> None:
        root = _repo_root()
        inventory = _load_inventory()
        rules_paths = extract_firestore_rules_paths(
            (root / "firestore.rules").read_text(encoding="utf-8")
        )
        assert_matches_inventory(
            rules_paths,
            inventory["firestore_rules_paths"],
            surface="firestore_rules_paths",
        )

        py_sources = [
            p.read_text(encoding="utf-8")
            for p in sorted((root / "packages/stravapipe/src/stravapipe").rglob("*.py"))
        ]
        go_sources = [
            (root / "packages/shared/stravatoken/types.go").read_text(encoding="utf-8"),
            (root / "packages/shared/activityconnection/types.go").read_text(
                encoding="utf-8"
            ),
            (root / "packages/apigateway/internal/invitation/invitation.go").read_text(
                encoding="utf-8"
            ),
        ]
        collections = extract_firestore_collections(py_sources, go_sources)
        assert_matches_inventory(
            collections,
            inventory["firestore_collections"],
            surface="firestore_collections",
        )

    def test_cleanup_deletes_every_document_the_apps_write(self) -> None:
        packages = _repo_root() / "packages"
        written = extract_firestore_documents(
            (packages / "shared/stravatoken/types.go").read_text(encoding="utf-8"),
            [
                path.read_text(encoding="utf-8")
                for path in sorted((packages / "web/src/services").rglob("*.ts"))
                if ".test." not in path.name
            ],
        )
        preferences = {"users/{uid}/config/v1"}
        assert preferences < written
        assert deleted_documents("legacy") == written | {
            "allowlist/{uid}",
            "users/{uid}",
            "invitations/{claimed}",
        }
        # Disconnecting keeps app admission and preferences.
        assert deleted_documents("scoped") == written - preferences
        # Account deletion must either purge a collection or refuse the account.
        assert {path.split("/")[2] for path in written} <= {
            *account_deletion.USER_COLLECTIONS,
            *account_deletion.PROVIDER_COLLECTIONS,
        }

    def test_firebase_auth_profile_writes_have_a_deletion_step(self) -> None:
        packages = _repo_root() / "packages"
        sources = {
            path.relative_to(packages).as_posix(): path.read_text(encoding="utf-8")
            for service in ("apigateway", "dispatcher", "shared")
            for path in (packages / service).rglob("*.go")
            if not path.name.endswith("_test.go")
        }
        # A sandbox without the Go sources would otherwise pass vacuously.
        assert "apigateway/internal/auth/handler.go" in sources
        fields = _load_inventory()["firebase_auth_fields"]
        assert set(fields) == {"DisplayName", "PhotoURL"}
        for field in extract_firebase_auth_fields(sources.values()):
            assert fields[field]["status"] == "covered", (
                f"Firebase Auth {field} is written but has no deletion step"
            )

    def test_pubsub_queues_match_inventory(self) -> None:
        root = _repo_root()
        inventory = _load_inventory()
        tf_texts = [
            p.read_text(encoding="utf-8")
            for p in sorted((root / "terraform/modules/desirelines").glob("*.tf"))
        ]
        queues = extract_pubsub_queues(tf_texts)
        assert_matches_inventory(
            set(queues), inventory["pubsub_queues"], surface="pubsub_queues"
        )
        for name, actual in queues.items():
            expected = inventory["pubsub_queues"][name]
            assert actual["retention_seconds"] == expected["retention_seconds"], name
            if "max_delivery_attempts" in expected:
                assert (
                    actual["max_delivery_attempts"] == expected["max_delivery_attempts"]
                ), name

    def test_cache_ttl_defaults_match_inventory(self) -> None:
        root = _repo_root()
        inventory = _load_inventory()
        discovered = extract_cache_ttls(
            (root / "terraform/modules/desirelines/variables.tf").read_text(
                encoding="utf-8"
            ),
            (root / "packages/apigateway/config/config.go").read_text(encoding="utf-8"),
            (root / "packages/dispatcher/config/config.go").read_text(encoding="utf-8"),
        )
        assert_matches_inventory(set(discovered), inventory["caches"], surface="caches")
        for key, (tf_ttl, go_expr) in discovered.items():
            assert inventory["caches"][key]["default_ttl"] == tf_ttl, key
            assert inventory["caches"][key]["go_default_expr"] == go_expr, key


class TestDriftCheckCatchesUnlistedDestinations:
    """Negative self-tests proving each scanner rejects an unlisted destination."""

    def test_unlisted_postgres_table(self) -> None:
        tables, _ = extract_postgres_tables(
            ["CREATE TABLE desirelines.activity_streams (activity_id BIGINT);"]
        )
        with pytest.raises(AssertionError, match="activity_streams"):
            assert_matches_inventory(
                tables, _load_inventory()["postgres_tables"], surface="postgres_tables"
            )

    def test_unlisted_bigquery_table(self) -> None:
        tf = 'resource "google_bigquery_table" "exports" { table_id = "activity_exports" }'
        tables, _ = extract_bigquery_tables([tf], "")
        with pytest.raises(AssertionError, match="activity_exports"):
            assert_matches_inventory(
                tables, _load_inventory()["bigquery_tables"], surface="bigquery_tables"
            )

    def test_new_firestore_documents(self) -> None:
        documents = extract_firestore_documents(
            'TokensDocument = "strava_tokens"\nStatsDocument = "strava_stats"',
            [
                'version: string = "v2"\n`users/${uid()}/config/${this.version}`',
                "`users/${userId}/private/zones`",
            ],
        )
        assert documents == {
            "users/{uid}/private/strava_tokens",
            "users/{uid}/private/strava_stats",
            "users/{uid}/config/v2",
            "users/{uid}/private/zones",
        }

    def test_unlisted_firestore_collection_and_rule(self) -> None:
        collections = extract_firestore_collections(
            ['client.collection("activity_exports").document(uid)'], []
        )
        with pytest.raises(AssertionError, match="activity_exports"):
            assert_matches_inventory(
                collections,
                _load_inventory()["firestore_collections"],
                surface="firestore_collections",
            )
        rules = (
            "match /databases/{database}/documents { "
            "match /users/{userId} { match /bookmarks/{id} { allow read: if true; } } }"
        )
        paths = extract_firestore_rules_paths(rules)
        with pytest.raises(AssertionError, match=r"users/\{uid\}/bookmarks/\{id\}"):
            assert_matches_inventory(
                paths,
                _load_inventory()["firestore_rules_paths"],
                surface="firestore_rules_paths",
            )

    def test_firebase_auth_profile_write(self) -> None:
        source = (
            "update := &firebaseauth.UserToUpdate{}\n"
            "update.DisplayName(name)\nupdate.PhotoURL(url)"
        )
        assert extract_firebase_auth_fields([source]) == {"DisplayName", "PhotoURL"}
        assert extract_firebase_auth_fields(["sport.DisplayName()"]) == set()

    def test_unlisted_pubsub_topic(self) -> None:
        tf = 'resource "google_pubsub_topic" "exports" { message_retention_duration = "604800s" }'
        queues = extract_pubsub_queues([tf])
        with pytest.raises(AssertionError, match=r"google_pubsub_topic\.exports"):
            assert_matches_inventory(
                set(queues), _load_inventory()["pubsub_queues"], surface="pubsub_queues"
            )

    def test_unlisted_cache_ttl(self) -> None:
        discovered = extract_cache_ttls(
            'api_allowlist_cache_ttl = optional(string, "30s")\n'
            'new_feature_cache_ttl = optional(string, "10m")',
            "DefaultAllowlistCacheTTL = 30 * time.Second",
            "DefaultAllowlistCacheTTL = 5 * time.Minute\nDefaultTokenCacheTTL = 5 * time.Minute",
        )
        with pytest.raises(AssertionError, match="new_feature_cache_ttl"):
            assert_matches_inventory(
                set(discovered), _load_inventory()["caches"], surface="caches"
            )
