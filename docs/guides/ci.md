# CI/CD Guide

CI/CD workflows for Desirelines using GitHub Actions.

## Workflows

| Workflow | Trigger | Purpose |
|----------|---------|---------|
| `ci.yml` | PR, push to main | Tests, lint, validate |
| `deploy.yml` | Push to main | Build changed images, validate digests, sign provenance, trigger deploy repo |
| `links.yml` | Weekly (Mondays), manual | Check external links in Markdown docs; posts to Slack on failure, never blocks merges |
| `sport-types.yml` | Weekly (Mondays), manual | Check that every Strava sport type is in our registry; posts to Slack on failure, never blocks merges |

## Concurrency

Workflows use concurrency groups to prevent conflicts:

- **CI**: Cancels in-progress runs on same branch (fast feedback)
- **Deploy**: Queues builds (no cancel)

## Overview

CI runs on every pull request and push to main via GitHub Actions (`.github/workflows/ci.yml`). The workflow uses:

- **Pants** for Python (unified configuration, prevents config drift)
- **Native Go tooling** for Go (6x faster, better multi-module support)
- **Standard npm** for React/Web (mature tooling)
- **Terraform CLI** for infrastructure validation

**Branch Protection:** Tests must pass before merging to main. Deployment workflow does not re-run tests.

## Release image workflow

`deploy.yml` compares inputs since its last successful main push using
`scripts/ci/image-build-inputs.json`. Changes to the build workflow or shared
release policy rebuild all services. Failed or replaced queued runs keep their
changes in the next selection. Unrelated frontend/docs changes build none when
there are no outstanding service changes. No successful history builds all
services; a failed history lookup stops dispatch instead of assuming nothing changed.
The Python package README is an input, so README-only pushes are not excluded.

Selected images build from Git at the full commit SHA. Each pushed index digest
must match its full-SHA registry tag before `actions/attest` publishes signed
provenance to GitHub. Deployment dispatch requires successful builds, validation
and attestation for all selected services, or an explicitly empty build selection.
The full candidate SHA is sent even when no images change.

See [signed release image provenance](./deployment.md#signed-release-image-provenance)
for the producer and enforced deployment-verification policy. PR tests exercise
local contracts; verify hosted issuance and the exact deployed subjects using
the [deployment verification checks](./deployment.md#verify-deployment).

## CI Workflow Jobs

### 1. Validation

Repo-wide checks for schemas, protos, docs, workflows, secrets and BUILD files. Checks that need Go or Pants run last.

```bash
# Run locally
just verify-schemas    # Check sport_types.json sync (~10 sec)
just secrets-check     # Scan this branch's commits for secrets (~2 sec)
just proto-lint        # Lint proto files with buf (~10 sec)
pants tailor --check :: # Check BUILD files (~1 min)
just proto-check-backend # Regenerate the Go and Python protobuf code and diff it
```

**What it checks:**

- `sport_types.json` is identical across `schemas/sports/` and `packages/apigateway/`
- Proto files pass buf lint rules
- Pants BUILD files are up to date
- The committed Go and Python protobuf code matches `schemas/proto` (see [Generated protobuf code](#generated-protobuf-code))
- GitHub workflows pass `actionlint` (including embedded shell checks)
- No commit on the branch contains a secret (see [Secret scanning](#secret-scanning))
- Internal Markdown links (relative paths and anchors) resolve. External links are checked weekly by `links.yml` instead, so an outside site's outage can't block a merge.

CI pins actionlint, with a Renovate custom manager for its `go install`
version. For this workflow check alone, run `just workflow-lint` locally.

Release tooling in `scripts/ci/` is also tested, linted and type-checked in the
Python job. Its tests use temporary Git repositories and GitHub/registry stubs, covering
build input fan-out, missed releases, missing history, full commit identity, digest mismatch and
release workflow ordering. Run `just ci-test`, `just ci-lint` (requires
`actionlint`) and `just ci-typecheck` locally. No images are built or pushed by these checks.

**Fix if failing:**

```bash
just sync-schemas      # Sync sport config + regenerate proto
just proto-fmt         # Format proto files
pants tailor ::        # Update BUILD files
just proto-gen-backend # Regenerate the Go and Python protobuf code
```

#### Secret scanning

`betterleaks` reads every commit on the branch, because a secret pushed to this
public repo stays exposed after it is deleted. The [pre-commit hook](#pre-commit-hooks)
checks staged changes the same way. When either one finds something:

- **A real secret, already pushed:** [rotate it](./secrets.md#rotating-secrets)
  first, then add the finding's fingerprint to `.betterleaksignore`.
- **A real secret, not pushed:** remove it from the commit.
- **Not a secret:** use an obviously fake value, or add the fingerprint to
  `.betterleaksignore` with the reason.

A fingerprint is the SHA-256 of the finding's exact value, so one entry covers
that value in every file and commit. The scan output is redacted and doesn't show
fingerprints: copy the value from the file and line it reports, run
`just secrets-fingerprint`, paste it at the prompt, and add the printed line to
`.betterleaksignore` under a comment saying why. Both scans only detect: they
never pass `--validate` or `--analyze`, which would send each finding to its
provider.

### 2. Python

Tests, lints, and type-checks Python code using Pants.

```bash
# Run locally
pants test packages/stravapipe::
pants lint packages/stravapipe::
pants check packages/stravapipe::
```

**Tools used:**

- `pytest` - Testing framework
- `ruff` - Linting and formatting
- `mypy` - Static type checking
- Coverage enforced at `85%` (`[coverage-py]` in `pants.toml`) and uploaded to Codecov

**Configuration:**

- Single source of truth: `packages/stravapipe/pyproject.toml`
- Pants reads this config automatically (no drift between local/CI)

**Cache:**

- GitHub Actions cache via `pantsbuild/actions/init-pants`
- Keyed by `packages/stravapipe/uv.lock` and `pants.toml`
- 30-60% speedup on cached runs

### 3. Go Quality

Combined testing, linting, formatting and vulnerability checking for Go packages. Runs in parallel for each package via matrix strategy.

```bash
# Run locally
just go-test -race # Tests for all three modules
just go-lint      # golangci-lint + trace-propagation analyzer
just go-vulncheck # Reachable vulnerabilities, including the Go standard library
```

**Matrix strategy:** Runs `dispatcher`, `apigateway` and `shared` in parallel.

**Checks performed (per package):**

1. `go test -v -race -coverpkg=./... -coverprofile=coverage.out ./...`
2. `golangci-lint run` (with inline PR annotations)
3. The `lintpub` trace-propagation analyzer
4. `gofmt -l .` (format verification)
5. `govulncheck ./...` (reachable dependency and standard-library vulnerabilities)

CI pins `govulncheck` to an exact version in `.github/workflows/ci.yml`, and a
Renovate custom manager keeps that pin current. Install the same version locally
with `go install golang.org/x/vuln/cmd/govulncheck@<version>`.
For a local scan that matches CI, set `GOTOOLCHAIN` to `go` followed by the exact
`GO_VERSION` in `.github/workflows/ci.yml`. A newer local toolchain can hide
standard-library vulnerabilities in the version CI and the Docker builders use.

Renovate groups the Docker, CI, `go.work` and all three `go.mod` Go patch pins
into one `go version` PR. Custom managers extract CI's environment variable and
the workspace directive; `rangeStrategy: "bump"` opts the module directives into
updates. Docker's version filter accepts the Alpine compatibility suffix while
restricting updates to Go 1.26; a plain semver range excludes those tags as
prereleases. `x/net` updates are enabled even when indirect, and `gomodTidyAll`
tidies modules that depend on the updated local module. Routine updates retain
the Monday window and three-day release delay in `renovate.json`; govulncheck
can require a manual security update before that window.

**Configuration:** `.golangci.yml` in repository root.

**Why native Go (not Pants):**

- ~6x faster than Pants Go backend
- Better multi-module workspace support (`go.work`)
- Pants Go support is experimental

**Coverage:** Uploaded to Codecov per package and gated against per-module absolute floors in `.github/workflows/ci.yml` (`dispatcher`: 75%, `apigateway`: 60%, `shared`: 70%, excluding generated `*.pb.go` and `cmd/lintpub/main.go`).

### 4. Web/React

Tests, lints, type-checks, checks for dead code, and builds the React frontend.

```bash
# Run locally (from packages/web/)
npm run test:coverage
npm run lint
npm run format:check
npm run typecheck
npm run knip
npm run build
just proto-check-web   # from the repo root; needs the pinned protoc
```

**Tools:**

- Vitest - Testing framework
- oxlint - Linting, including type-aware rules (`packages/web/.oxlintrc.json`)
- Prettier - Formatting
- TypeScript - Type checking
- knip - Unused files, exports, types and dependencies (`packages/web/knip.json`)
- protoc + ts-proto - Regenerates `packages/web/src/types/generated/` and fails on any difference (see below)

**Coverage:** Uploaded to Codecov and gated against absolute thresholds in `packages/web/vite.config.ts` (77% statements, 63% branches, 80% functions, 85% lines).

**Renovate's npm:** `constraints.npm` in `renovate.json` makes Renovate update
`packages/web/package-lock.json` with npm 11, the major CI's Node and Node 24 ship. npm 12
refuses to fetch the tarball of a package with `bundleDependencies` (here
`@tailwindcss/oxide-wasm32-wasi`, under Tailwind) during a lockfile-only update, so with
npm 12 Renovate's npm updates fail with `EALLOWREMOTE`: the PR gets a stale lockfile, or the
branch isn't created at all ([npm/cli#9800](https://github.com/npm/cli/issues/9800)). A
`packageRule` holds the constraint below 12, so Renovate doesn't offer the npm 12 bump again.
Raise the constraint and remove that rule together once an npm 12 release fixes the bug, or
when the project moves to npm 12.

Renovate also bumps the `overrides` in `packages/web/package.json` (for example
`@grpc/grpc-js`, which `@firebase/firestore` would otherwise hold at `~1.9.0`) instead of
updating only the lockfile. For an in-range update Renovate runs
`npm install --package-lock-only <name>@<version>`, and npm rejects that for an overridden
package with `EOVERRIDE` ("conflicts with direct dependency"), leaving the lockfile stale so the
PR fails `npm ci`. The `overrides` rule in `renovate.json` makes Renovate raise the override's
range instead, which a plain `npm install` resolves.

#### Generated protobuf code

The job regenerates the protobuf TypeScript with `just proto-check-web` and fails if the result
differs from what's committed, or adds a file. A proto change must ship with its regenerated
code, and the committed code must be exactly what the pinned generators produce.

Both generators are pinned so regenerating an unchanged proto changes nothing:

- **protoc:** `protoc_version` in `justfiles/web.just`. CI installs that version, and
  `just proto-gen-web` refuses to run with any other.
- **ts-proto:** an exact version in `packages/web/package.json` (no `^`), installed by `npm ci`.

**Fix if failing:** install protoc at the pinned version from the
[protobuf releases](https://github.com/protocolbuffers/protobuf/releases), run `npm ci` in
`packages/web`, then run `just proto-gen-web` from the repo root and commit
`packages/web/src/types/generated/`.

**Bumping a generator:** Renovate opens ts-proto and protoc updates together in a
"protobuf generators" PR, apart from the other npm updates. Renovate treats a new protoc release
(35.1 to 36.2, say) as a minor update, since protoc's version is the minor.patch of the protobuf
runtimes, so it joins that PR without Dependency Dashboard approval. The generated files don't
record the generator versions (`annotateFilesWithVersion=false` in `justfiles/web.just`), so a
bump that doesn't change the generated code passes this check as it is. Most do. If the check
fails, the new versions write different code. On the PR's branch, install the new protoc, run
`npm ci` and `just proto-gen-web`, and commit the regenerated files with the bump. Review that
diff: it's the generator's new output for every message, not a change to the protos.

**Go and Python:** the Validation job runs `just proto-check-backend`, which regenerates the
`.pb.go`, `_pb2.py` and `_pb2.pyi` files with Pants (`just proto-gen-backend`) and fails on any
difference from what's committed, or on a new file. It also fails when Pants no longer produces
a committed file, since `proto-gen-backend` copies its output by name and a renamed proto would
otherwise leave the old file in place unnoticed. This code ships as committed: the dispatcher
image builds from `webhook.pb.go` and the writer imports `webhook_pb2`.

Pants pins its own protoc and plugins, set by `pants_version` in `pants.toml`. A Pants upgrade
that changes them fails this check; regenerate with `just proto-gen-backend` in the same PR.
**Fix if failing:** run `just proto-gen-backend` and commit the generated directories.

### 5. Terraform

Validates Terraform configuration for modules and the artifacts environment (the only environment remaining in this repo).

```bash
# Run locally
just tf-validate-all
just tf-test
```

**Checks performed:**

- `terraform fmt -check` - Format validation
- `terraform init -backend=false` - Configuration loading
- `terraform validate` - Syntax and consistency
- `just tf-test` - Mocked module contracts and [cloud-free table lifecycle plans](../../scripts/ci/activity_table_lifecycle.py)
- TFLint - Google Cloud ruleset linting

**Validated:** `environments/artifacts` and all modules. Dev/prod environments are in the private `desirelines-deploy` repo.

## Coverage Floors

Native CI enforces absolute unit-test coverage floors on every PR so coverage cannot silently regress even if Codecov is unavailable (`fail_ci_if_error: false` on uploads). Codecov remains enabled for per-flag relative regression checks (`target: auto` with a 1–2% threshold in `codecov.yml`).

Baselines measured on `main` (`2026-12-05`):

| Suite / Package | Baseline (Unit CI) | Enforced Floor | Exclusions & Scope | Config Location |
|---|---|---|---|---|
| Python (`stravapipe`) | 92.0% statements | 85% | `stravapipe` source only (`filter = ["stravapipe"]`); omits `*_pb2.py` via `pyproject.toml` | `pants.toml` (`[coverage-py]`) |
| Go (`dispatcher`) | 82.7% statements | 75% | Excludes `*.pb.go` / `types/generated/` | `.github/workflows/ci.yml` (`go-quality`) |
| Go (`apigateway`) | 65.5% statements | 60% | Excludes `*.pb.go` / `types/generated/` (unit-only; Postgres/Firestore adapters run in integration jobs) | `.github/workflows/ci.yml` (`go-quality`) |
| Go (`shared`) | 75.0% statements | 70% | Excludes `*.pb.go` and `cmd/lintpub/main.go` | `.github/workflows/ci.yml` (`go-quality`) |
| Web (`packages/web`) | 82.44% stmts / 68.96% branch / 86.36% funcs / 90.04% lines | 77% / 63% / 80% / 85% | Excludes tests, setup files, and `src/types/generated/**` (`vitest.integration.config.ts` is separate) | `packages/web/vite.config.ts` (`test.coverage.thresholds`) |

Floors are set ~5–7 percentage points below measured baselines to absorb minor refactoring churn while still catching meaningful coverage drops. Ratchet them upward as test coverage grows.

## Running CI Locally

### Full CI Suite

```bash
# Mimics entire CI workflow
just test           # All tests (Python, Go, Web)
just lint           # All linting
just py-typecheck   # Python type checking
just tf-validate-all # Terraform validation
```

### Individual Checks

```bash
# Python only
pants test packages/stravapipe::
pants lint packages/stravapipe::
pants check packages/stravapipe::

# Go only
just go-test
just go-lint

# Web only
cd packages/web
npm run test:coverage
npm run lint
npm run typecheck
npm run knip

# Terraform only
just tf-validate-all
```

## CI Performance

### Typical Run Times

- **Validation:** ~2-3 min
- **Python:** 2-3 min (first run), 1-2 min (cached)
- **Go Quality:** ~2 min per package (parallel: ~2 min total)
- **Web/React:** 2-3 min
- **Terraform:** ~30 sec
- **Total:** ~5-7 min (parallel execution)

### Caching Strategy

**Python (Pants):**

- GitHub Actions cache automatically managed
- Caches: Pants binary, dependencies, build artifacts
- Cache key: `packages/stravapipe/uv.lock`, `pants.toml`
- Expected speedup: 30-60% on cache hits

**Go:**

- Standard `actions/setup-go` caching
- Cache key: `go.work.sum`
- Caches: Go modules, build cache

**Web/React:**

- npm cache via `actions/setup-node`
- Cache key: `packages/web/package-lock.json`

## Troubleshooting

### Python: Ruff Import Ordering Errors

**Error:** `I001 [*] Import block is un-sorted or un-formatted`

**Fix:** Add missing imports to `known-first-party` in `packages/stravapipe/pyproject.toml`:

```toml
[tool.ruff.lint.isort]
known-first-party = ["stravapipe", "tests"]
```

**Why:** Pants runs ruff from different context than `uv run ruff`.

### Go: BUILD File Errors

**Error:** `The target requires that there is a 'go_package' target defined`

**Fix:** Ensure `go_package()` is defined before `go_binary()`:

```python
# packages/dispatcher/cmd/dispatcher/BUILD
go_package()
go_binary(name="bin")
```

### BUILD Files Out of Sync

**Error:** `pants tailor --check ::` fails

**Fix:** Update BUILD files:

```bash
pants tailor ::
```

### Terraform: Module README Is Out of Date

CI does not check the generated module docs, so regenerate them yourself whenever you change a module's variables, outputs or resources:

```bash
just tf-docs
```

This updates the auto-generated sections (between `<!-- BEGIN_TF_DOCS -->` / `<!-- END_TF_DOCS -->` markers) in each module's README. Commit the updated READMEs.

**Why:** When you add, remove, or change variables, outputs, or resources in a module, the README's generated documentation becomes stale. `just tf-docs` needs `terraform-docs` installed locally.

### CI Passes Locally But Fails in GitHub Actions

**Common causes:**

1. **Cache differences** - Try clearing local Pants cache: `rm -rf ~/.cache/pants`
2. **Environment variables** - Check `.github/workflows/ci.yml` env vars
3. **Python version** - Check CI workflow and local version match (see `.python-version`)
4. **Go version** - Check CI workflow and local version match (see `go.mod`)

### YAML Syntax Errors

**Error:** Pants commands with `::` fail

**Fix:** Quote commands containing `::`:

```yaml
run: "pants test ::"  # Correct
run: pants test ::    # Fails - YAML interprets :: as syntax
```

## Config Drift Prevention

**Problem:** When CI and local dev use different tool configurations, tests can pass locally but fail in CI.

**Solution:** Single source of truth for each tool:

- **Python:** `packages/stravapipe/pyproject.toml` (read by both Pants and uv)
- **Go:** `.golangci.yml` (read by both Pants and golangci-lint)
- **Web:** `packages/web/package.json` configs
- **Terraform:** Standard `.tf` files

**Pants benefits:**

- Reads existing tool configs (no duplication)
- Same commands work locally and in CI
- Centralized dependency management

## Dependency Updates

Renovate opens update PRs before 6am on Mondays (New York time), three days or more after a
release. Outside that window it doesn't update or rebase its branches. Security fixes skip both
waits. Settings and the reason for each group are in `renovate.json`.

**Run it now:** the [Dependency Dashboard](https://github.com/andy-esch/desirelines/issues/152)
lists every pending update. Tick an update to open its PR, or tick the last box on the page to
make Renovate check again.

**Rebase a PR:** tick "rebase/retry" at the bottom of the PR, or its entry on the dashboard.
Renovate rebuilds the branch from `main`, which **discards any commits you added**. To keep them,
use GitHub's **Update branch** instead.

**Fix a PR:** push a new commit to its branch. After that, or after **Update branch**, Renovate
leaves the branch alone, so finish and merge it yourself.

- **Go:** Renovate doesn't run `go work sync`, so "Verify Go workspace is tidy" can fail. Run
  `just go-tidy-fix` and commit the result. The check matters: CI tests the modules together, but
  each image builds from its own `go.mod`, so without the sync it can ship versions CI didn't test.
- **npm:** see [Renovate's npm](#4-webreact).
- **Protobuf generators:** see [Generated protobuf code](#generated-protobuf-code).

**GitHub Actions** are pinned to commit SHAs, because a tag can be moved to different code. The
comment after each SHA is its version, and Renovate updates both. A new action can be added by
tag, and Renovate then opens a PR to pin it.

## Development Workflow

### Making Changes

1. **Write code** - Make your changes
2. **Run tests locally** - `just test` or specific test commands
3. **Fix issues** - Address any failures
4. **Run formatters** - `just format` (Python + Go)
5. **Commit** - Commit your changes
6. **Push** - Push to GitHub
7. **CI runs** - GitHub Actions runs all checks
8. **Merge** - Once CI passes and approved, merge PR

### Pre-Commit Hooks

Pre-commit hooks run automatically on staged files:

```bash
# Install hooks (one-time)
pre-commit install

# Hooks run automatically on commit, or manually:
pre-commit run --all-files
```

**Configured hooks:**

- Python: `ruff` (lint + format)
- JavaScript: `prettier`, `oxlint`
- Terraform: `terraform_fmt`, `terraform_validate`
- Secrets: `betterleaks`
- General: trailing whitespace, YAML/JSON validation

See `.pre-commit-config.yaml` for full configuration.

### Fast Feedback Loop

For rapid iteration:

```bash
# Only test what you're working on
pants test packages/stravapipe/tests/unit/config/test_common.py

# Only lint specific files
pants lint packages/stravapipe/src/stravapipe/config/postgres_writer.py
```

## Branch Protection Rules

The `main` branch requires:

- ✅ All CI jobs pass (Python, Go, Web, Terraform, BUILD files)
- ✅ At least one approving review
- ✅ Up-to-date with main

**Philosophy:** Tests enforce quality before merge. Deployment workflow focuses only on deployment.

## Deployment Workflow

The `deploy.yml` workflow handles build and deploy triggering:

| Trigger | Behavior |
|---------|----------|
| Push to main | Select images → build/push → validate/attest → trigger `desirelines-deploy` |

**Steps:**

1. Compare catalog inputs since the last successful release; select changed services
2. Build selected Docker images with `docker/build-push-action` from the full Git SHA and push to Artifact Registry with layer caching
3. Validate each pushed OCI index digest against its full-SHA tag, then publish GitHub-signed provenance
4. Send `repository_dispatch` with the full candidate SHA via GitHub App token after successful selected builds or an explicitly empty selection
5. Deploy repo verifies selected indexes and signed build sources against the candidate's versioned inputs before Flyway and Terraform; it preserves reviewed production digests, then verifies services, deploys the frontend and tracks state

Terraform operations, drift detection, and deployment state tracking all live in the private `desirelines-deploy` repo.

## Related Documentation

- [Deployment Guide](./deployment.md) - Manual deployment procedures
- [Testing Guide](../testing-guide.md) - Detailed testing documentation
- [Terraform README](../../terraform/README.md) - Terraform operations
