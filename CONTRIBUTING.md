# Contributing to earmark

earmark is a Go service that indexes audiobook transcriptions produced by an external ASR runner (Python) and exposes them for semantic search via an MCP server. It runs as a Linux container in Kubernetes.

## Prerequisites

- **Go 1.26+** — version is pinned in `go.mod`; use `go version` to verify.
- **Python 3.12+** — required for the `runner/` ASR component and its test suite.
- **Node 24+** — only to change the MCP Apps pages in `views/`; `go build` uses the committed HTML.
- **golangci-lint** — install via the [official instructions](https://golangci-lint.run/welcome/install/); the version is resolved from `.golangci.yml` or the CI action.
- **gosec** and **govulncheck** — for security scanning (see CI).

## Build, test & lint

```bash
# Build
go build ./...

# Test (Go — with race detector and coverage)
go test -v -race -coverprofile=coverage.out ./...
go tool cover -func=coverage.out | tail -1

# Test (Python runner — stdlib only, no GPU stack or database driver needed)
pip install pytest
python -m pytest runner/test_runner.py -v

# MCP Apps pages (only after a change under views/; commit the rebuilt HTML)
(cd views && npm ci && npm run build && npm test)

# Lint
golangci-lint run ./...

# Security scan
gosec ./...
govulncheck ./...
```

### Postgres integration

The [CI integration job](.github/workflows/ci.yml) runs `go test -v -race
-count=1 -run Integration ./...` with Postgres 16 and pgvector. The tests skip
without `EARMARK_TEST_DATABASE_URL`. Use a disposable loopback database, not
the live audiobook service, an existing cluster, or a real runner:

```bash
(
  set -e
  pg="$(docker run --rm -d -e POSTGRES_PASSWORD=pw -p 127.0.0.1::5432 pgvector/pgvector:pg16)"
  trap 'docker stop "$pg" >/dev/null' EXIT
  port="$(docker port "$pg" 5432/tcp)"
  for attempt in {1..30}; do
    docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres -q && break
    sleep 1
  done
  docker exec "$pg" pg_isready -h 127.0.0.1 -U postgres
  EARMARK_TEST_DATABASE_URL="postgres://postgres:pw@$port/postgres?sslmode=disable" \
    go test -v -race -count=1 -run '^TestIntegrationASRCompleteDoneByAnother$' ./internal/mcp/
)
```

The [focused regression](internal/mcp/asrapi_integration_test.go) uses an in-process
HTTP handler with seeded jobs. A different runner completing a finished job gets
`409 Conflict` without changing the original runner's metrics; the finishing
runner can replay and gets `200` with `alreadyDone`. Use `-run Integration ./...`
in place of the last selector and package to run the full Postgres job locally.
The temporary container stops when the check exits.

## Documentation

Keep documentation current as part of the change, not as a follow-up — update the README and any affected docs in the same PR. `docs/CONTRACT.md` is authoritative: changes to environment variable names, database column names, or the MCP URL path must update it first. How each `internal/` package works is in [`docs/PACKAGES.md`](docs/PACKAGES.md): update the entry of a package you change.

## Before you open a PR

- Make sure all CI checks pass locally first — run the formatter, linter, and tests.
- For UI or template changes, use the [database-free demo scenarios](AGENTS.md#visual-verification).
  Put inspected, sanitized evidence in the PR description before review, or
  state the limitation, repro steps, and checks run.

## Branching & commits

- Branch off `main`; never commit directly to `main`.
- Use [Conventional Commits](https://www.conventionalcommits.org/) prefixes (`feat:`, `fix:`, `docs:`, `chore:`, `refactor:`, `test:`, …).
- Sign your commits where possible (`git commit -S`).
- Keep each PR focused; delete dead code rather than commenting it out.

## Pull requests

- Open the PR against `main`.
- Every PR runs CI and an automated code review. Resolve **all** review threads before the PR is merged.
- A PR can be merged once CI is green and all review threads are resolved.

## Releases

Releases are triggered automatically on every push to `main`. The release workflow reads the `semver:*` label from the merged PR: `semver:major`/`minor`/`patch` set the bump and `semver:none` skips the release (an explicit label always wins, even on a dev-only diff). With no label, the PR's changed files decide: if every file is dev-only (CI, editor/agent config, tests, the non-embedded docs, `Makefile`/`compose.yaml`; listed in `.github/.releaseignore`, gitignore syntax) no release is cut, otherwise it is a **patch** bump. A direct push or an unreadable file list falls back to patch with a warning. Releases produce an immutable `vX.Y.Z` git tag, a Docker image pushed to GHCR, and a Helm chart pushed to the OCI registry. Release notes are AI-generated from the diff when `ANTHROPIC_API_KEY` is configured in the repo secrets, and fall back to GitHub's native generated notes otherwise.
