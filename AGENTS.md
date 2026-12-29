# earmark

See [CONTRIBUTING](CONTRIBUTING.md) for checks and PR preparation.

This file provides guidance to coding agents working in the earmark repository.

## Project Overview

**earmark** is a Go service that indexes audiobook transcriptions produced by an
external ASR runner (Python, running on the GPU/ASR host) and exposes them for semantic
search via an MCP server. It runs as a Linux container in Kubernetes.

### Architecture

```
GPU/ASR host (Python ASR runner)
    │ claims jobs + posts transcripts over the earmark HTTP API (/api/v1/asr/*)
    ▼
PostgreSQL (CNPG cluster earmark-pg, pgvector + pg_trgm)
    │ polled by Go worker
    ▼
Go monitor + worker (K8s Deployment)
    ├── monitor: walks BOOKS_DIR, inserts pending jobs for new audio files
    ├── worker:  polls for completed transcripts → chunks → Ollama embeds → transcript_chunks
    └── mcp:     streamable-HTTP MCP server on :8081/mcp
```

Key facts:
- **No local transcription** — the Go service only enqueues jobs and processes results.
- **Embeddings**: Ollama (`nomic-embed-text`, 768-dim) via OpenAI-compatible API.
- **MCP transport**: `stdio` (default); set `MCP_TRANSPORT=http` for HTTP (e.g. in K8s).
- **Schema or migration changes** → [Database schema guide](docs/DATABASE_SCHEMA.md).
- **Runner or claim/complete changes** → [Runner guide](runner/README.md),
  [HTTP/MCP API reference](docs/API_REFERENCE.md), and the
  [Postgres regression](CONTRIBUTING.md#postgres-integration).

## Contract

[The contract](docs/CONTRACT.md) is **authoritative**. Do not change env var names, column
names, or the MCP URL path without updating it first.

## Commands

`requeue`, `reanchor`, `prune-*`, `scan`, `decide` and `lexicon generate` are a dry run
unless `--yes`, and `eval` unless `--write`. `models set`/`unset`, `batch` and
`labels import` (without `--dry-run`) act at once. A dry run of `eval`, `scan`, `decide`
or `lexicon generate` still makes **paid** model calls. Flags are in the
[README command table](README.md#commands) and `--help`; "§" below is the
[contract](docs/CONTRACT.md) section with the full rules.

```bash
# Run (requires DATABASE_URL)
./earmark monitor   # file watcher + worker
./earmark mcp       # MCP server (stdio by default)
MCP_TRANSPORT=http ./earmark mcp  # HTTP transport on :8081
./earmark serve     # HTTP search API
./earmark list      # list embedded books
./earmark search "query"

# Redo work without DEBUG_DB_RESET (§1.4 "Operator requeue")
./earmark requeue "Project Hail Mary"          # preview matches
./earmark requeue "Project Hail Mary" --yes    # re-transcribe; archives the old transcript and findings
./earmark requeue --failed --yes               # retry all failed jobs
./earmark requeue --reembed "" --yes           # re-embed only (e.g. after a model/chunk change)
./earmark prune-chunks [--yes]                 # delete orphan chunk tails (§2.17); run before eval --backfill-*
./earmark chunk-count < segs.jsonl             # the worker's chunk count, no DB (runner/resegment.py)
./earmark prune-fn-calls [--yes]               # drop cache-hit bodies (§1.9 "Pruning cache-hit bodies")
./earmark reanchor [--book "Children of Dune"] [--yes]  # after any re-chunk (§2.17 "Re-anchoring")

# Chunk scan (§1.9 "Chunk scan") and judge (§2.15 "Measuring a prompt change", "Re-judge")
./earmark scan --sample 50 --seed q4 [--yes]
./earmark eval --sample 200 --seed q4 --dump /tmp/judge.jsonl
./earmark eval --rejudge --limit 5
./earmark eval --rejudge --write --expect-recipe <id>

# Decide (§2.19; runbook: §2.19 "Runbook")
./earmark decide --sample 200 --seed q4         # dry run; add --endpoint/--model/--policy for this run only
./earmark decide --sample 300 --calibrate       # agreement with human decisions + phonetic sweep
./earmark decide --sample 2000 --seed q4 --rung0-only --dump /tmp/r0.jsonl  # no model call (goose migrate still runs)
./earmark decide --yes --limit 2000 --max-accepts 500
./earmark decide --audio-vote [--book X] [--yes]  # held findings from the pilot votes (§2.19 "Audio-vote rung")
./earmark decide revert --recipe <id> [--yes]   # undo (or --finding / --since)

# Runtime model per AI step, stored in the DB (§2.20)
./earmark models                                # effective endpoint/model/pins/source per step
./earmark models set propose --model ollama/qwen3.8:27b-q8_0 --note "bake-off arm B"
./earmark models set decide --endpoint litellm-s1 --model clef:27b --param reject_floor=0.05  # /typesafe endpoints serve only jev-* (§2.14)
./earmark models unset decide                   # back to the env default
./earmark models history decide
./earmark models report [--since 2026-10-01] [--step propose|decide] [--json]  # §2.15 "Labels and scorecards"

# Audit trail, read-only (§2.12.2), and labels (§2.15 "Labels and scorecards")
./earmark audit step_runs -f status=running
./earmark audit fn_calls -f error_class=timeout -n 50 -c id,fn,model_alias,latency_ms,created_at
./earmark labels import --set <set> --labeler <who> --dry-run <file>

# Book lexicon (§2.21); --book with a "/" is a directory, else an ASIN
./earmark lexicon generate --book B0029Z9OBM [--web-search] [--yes]
./earmark lexicon draft --title "The Worm Ouroboros" --author "E. R. Eddison" \
  --endpoint-url http://litellm:4000/v1 --model <litellm model> --api-key-env LITELLM_API_KEY  # no DB
./earmark lexicon status [--book "/books/…"] [--json]

# Batched transcribe → analyze coordinator (GPU time-sharing; §1.4)
./earmark batch                                # batches of 10 until queue drains
./earmark batch --batch-size 25 --max-batches 3
GPU_ARBITER_URL=http://gpu-host:48750/status ./earmark batch  # yield to games
```

HTTP surfaces, all served by `earmark mcp` (routes: [API reference](docs/API_REFERENCE.md)):

- **Control API** `/api/v1` (§2.12): mutations need `Authorization: Bearer
  $CONTROL_API_TOKEN` and fail closed (`503`) when the token is unset. `POST
  /pipeline/run` with a limit of 1 is a one-call smoke test.
- **Runner API** `/api/v1/asr/*` (§2.12.3): every route needs its **own** token,
  `RUNNER_API_TOKEN`. The two tokens are not interchangeable.
- **Dashboard** requeue and clear buttons run the same archive transaction as the CLI:
  findings move to `superseded` and are never deleted (§1.4, §2.15 "Clearing").

## Visual Verification

The `mcp` HTTP transport serves a status dashboard at `/` (htmx, auto-refreshing
the `/status/data` fragment every 3s). For UI/template/CSS changes, verify it
visually before opening a PR (skip for backend-only changes) — **no database
required**:

```bash
go build -o earmark .
# Mock mode: `--demo` backs the dashboard with an in-memory fixture
# (internal/mcp/demo.go) so the page renders fully POPULATED with no Postgres,
# no DATABASE_URL, and no ASR runner. This is the canonical fixture for visual
# checks — extend internal/mcp/demo.go when you add a dashboard feature.
# The port comes from MCP_HTTP_ADDR (default :8081); pin it for verification:
MCP_HTTP_ADDR=:9876 ./earmark mcp --demo      # http://localhost:9876/
# or, on the default port:  make dashboard      # http://localhost:8081/
```

Set `DEMO_SCENARIO` to render a specific state so every UI path is testable:
`active` (default), `empty` (fresh install), `stale` (crashed runner — old
heartbeat), `failed` (failures incl. a long multi-line error), `multibackend`
(three ASR families — Parakeet/Whisper/Canary — across three servers),
`winddown` (transcribe drained but the eval judge still owns the GPU — the
"Winding down — GPU still working (eval)" state line + `active on GPU` marker),
`batch-analyze` (`earmark batch` Phase B: phase=analyze, run_limit=0, tracks held
pending for the next batch while eval runs on the GPU — the "ANALYZING" state
line and the "held for the batch analyze phase" run budget),
`idle` (fully done, GPU util 0 but ~29 GB VRAM still occupied — the
"Idle — safe to walk away · models resident" answer to "why is VRAM held while
idle"), or `snapshot-error` (the Models page's aggregate queries fail — "counts
unavailable" with a 200), `gateway-allowlist` (the judge's model is off
earmark's LiteLLM key allowlist — Judge DEGRADED, "every call 403s") or
`gateway-keyinfo` (LiteLLM `/key/info` not readable by earmark's key), or
`recipe-changed` (the judge model was switched after its newest answer — "no
calls since the model changed", not DEGRADED), or `model-settings` (runtime
model settings, CONTRACT §2.20: Judge on a db-set model with "source db · set
by cli:justin", Decide ✗ FAILING on an invalid row whose endpoint is gone),
`search-flaky` (the first MCP search after the start fails, later ones work: an
app's error and retry), or `classics` (a library of public-domain titles, for
the MCP Apps and screenshots of them). On the
Models page (`/servers`) the scenarios cover every role state: `active`
HEALTHY (Decide with 1,169 decided by jev-1.13.0 and 20 by clef:27b, Scan), `failed` Judge and Decide
FAILING, `stale` DEGRADED (Decide answered by a fallback), `idle` Judge/Embeddings HEALTHY · idle
(ASR DEGRADED: asr-runner stopped), `winddown` Judge/Embeddings/Decide/Scan and the LiteLLM
gateway DOWN, `empty` the "○ Not configured" strip (fixtures in
`internal/mcp/demo_models.go`). The page's **Track record** region (`/servers/track-record`, polled
every 60 s, fixtures in `internal/mcp/demo_trackrecord.go`): every scenario a per-alias table,
`empty` "no judge passes or decisions recorded yet", `snapshot-error` "track record unavailable". The **Running now** panel (`/runs/data`, top of
both pages; fixtures in `internal/mcp/demo_runs.go`): `active`/`batch-analyze` a
live `decide --yes` at 12,400 / 29,000 plus a stale scan, `stale` only the stale
scan, `failed` a live eval backfill with no total and a failed recent run,
`empty` nothing at all, every other scenario the recent runs only. To see the connection-lost banner, open the
page then stop the server — htmx flags the data stale instead of freezing
silently.

```bash
# Smoke-test the rendered HTML without a browser (server must be running):
curl -sf http://localhost:9876/             # full dashboard page
curl -sf http://localhost:9876/status/data  # htmx auto-refresh fragment
curl -sf http://localhost:9876/servers      # Models page (role board)
curl -sf http://localhost:9876/servers/data # Models fragment
curl -sf http://localhost:9876/servers/track-record # Track record fragment (judge passes + decisions per model alias)
curl -sf http://localhost:9876/runs/data    # Running now + Recent runs fragment
curl -sf http://localhost:9876/api/v1/runs  # the same runs as JSON
```

Then verify with the **Playwright MCP** server (declared in both `.mcp.json` and
`.claude/mcp.json`, pinned to 0.0.88 with `--browser chromium --headless
--isolated --sandbox`: no window, a fresh profile per session, Chromium's own
sandbox on, except in Claude Code on the web, see below):

- `browser_navigate` to `http://localhost:9876/` and the feature pages
  (`/servers`, plus `?scenario=...` via `DEMO_SCENARIO` restarts), then
  `browser_snapshot` / `browser_take_screenshot` for **light and dark** mode.
- Toggle dark mode with `browser_emulate_media` (`colorScheme: 'dark'` /
  `'light'`). The page follows `prefers-color-scheme` only — there is no
  `data-theme` attribute or theme control.
- Drive the htmx refresh by waiting, or fetch the fragment directly at
  `http://localhost:9876/status/data`.
- Save screenshots under `.playwright-mcp/` (gitignored) so they are not
  committed.

**MCP Apps** ([`views/`](views/README.md)): the demo server also answers the
tools that open an app from a small public-domain library
(`internal/mcp/demo_passages.go`), with `empty` and `search-flaky` for the other
states and `classics` for a whole library of such books. `show_transcript`
(`{"find": "loses his identity"}`) has text to read on through in Moby-Dick, and
in Frankenstein across two audio files (`internal/mcp/demo_reading.go`). Open it
in an MCP Apps host, e.g. `basic-host` from the ext-apps repository, pointed at
`http://localhost:9876/mcp`. After any change under `views/`, run
`npm run build` there and commit the rebuilt page.

Locally, run `npx @playwright/mcp@0.0.88 install-browser chromium` once. Claude
Code on the web sessions run as root, where Chromium's sandbox can't start, so
there (and only there) the entry uses the preinstalled Google Chrome with
`--no-sandbox`.

## Environment Variables

See `.env.example` and `docs/CONTRACT.md §2.4` for the canonical list.

Required: `DATABASE_URL`

Optional (with defaults): `BOOKS_DIR`, `EMBEDDINGS_BASE_URL`, `EMBEDDINGS_MODEL`,
`MCP_HTTP_ADDR`, `MCP_TOOL_TIMEOUT`, `STALE_JOB_TIMEOUT`, `SCAN_INTERVAL`, `CHUNK_SIZE`,
`EMBED_BATCH_SIZE`, `DEBUG`.

Optional (no default): `ASR_SERVERS` — JSON array declaring the transcription
servers for the **Models** dashboard page (`/servers`). Read-only/observability
only; does not route work. See `docs/CONTRACT.md §2.4`.

Optional (no default): `AI_ENDPOINTS` + `AI_ROLES` — the AI endpoint registry
(`docs/CONTRACT.md §2.14`). When unset, the deprecated `EMBEDDINGS_BASE_URL`/
`EMBEDDINGS_MODEL` vars are synthesized into a `_legacy` embeddings endpoint.
A malformed `AI_ENDPOINTS` is **fatal** (fail-closed); the embeddings client
resolves its endpoint through the registry's `embeddings` role.

Optional (no default): `MCP_JWT_ISSUER` + `MCP_JWT_AUDIENCES` + `MCP_JWT_JWKS_URL`
and `MCP_GATEWAY_TOKEN` — who an MCP write is attributed to (`docs/CONTRACT.md
§2.2.3`). Never take that name from a tool argument.

Debug-only (both must be set):
- `DEBUG_DB_RESET=true`
- `DEBUG_DB_RESET_CONFIRM=yes-delete-everything`

## Key Packages

How each package works, its versions and its limits: [Package notes](docs/PACKAGES.md).
Read a package's entry there before changing it, and update it in the same PR.

| Package | Responsibility |
|---------|----------------|
| [`internal/asr`](docs/PACKAGES.md#internalasr) | ASR capability vocabulary; leaf package |
| [`internal/asrpilot`](docs/PACKAGES.md#internalasrpilot) | Vote vocabulary and text normalisation left from the retired ASR pilot |
| [`internal/batch`](docs/PACKAGES.md#internalbatch) | `earmark batch` coordinator: ASR and judge time-share one GPU |
| [`internal/chunker`](docs/PACKAGES.md#internalchunker) | Text splitter |
| [`internal/config`](docs/PACKAGES.md#internalconfig) | Env config, AI endpoint registry, runtime step model settings |
| [`internal/db`](docs/PACKAGES.md#internaldb) | Postgres handle, goose migrations, job queue, search, chunks |
| [`internal/decide`](docs/PACKAGES.md#internaldecide) | Decide step: which proposed corrections to apply, hold or reject |
| [`internal/eval`](docs/PACKAGES.md#internaleval) | Read-only LLM judge: proposes corrections as findings |
| [`internal/fn`](docs/PACKAGES.md#internalfn) | Cached, logged pure-function wrapper for decision-model calls |
| [`internal/genai`](docs/PACKAGES.md#internalgenai) | Model-call telemetry helpers |
| [`internal/ingesthttp`](internal/ingesthttp) | `/healthz` and `/metrics` for the ingest pod |
| [`internal/labels`](docs/PACKAGES.md#internallabels) | Label-file parsing for `earmark labels import` |
| [`internal/lexicon`](docs/PACKAGES.md#internallexicon) | Generates per-book term lists for ASR biasing |
| [`internal/lexmatch`](docs/PACKAGES.md#internallexmatch) | Rule: does a book's lexicon support a correction |
| [`internal/library`](internal/library) | Author/title labels from file paths (`LIBRARY_COLLECTIONS`) |
| [`internal/log`](internal/log) | Module loggers |
| [`internal/mcp`](internal/mcp/README.md) | MCP server, dashboard, control API, runner API |
| [`internal/meta`](internal/meta) | Audiobook metadata parsers and types |
| [`internal/metaprovider`](internal/metaprovider) | Book metadata from paths or Audiobookshelf; ASR bias terms |
| [`internal/metrics`](internal/metrics) | Prometheus gauges and counters (names are fixed by CONTRACT §2.16) |
| [`internal/monitor`](docs/PACKAGES.md#internalmonitor) | Walks `BOOKS_DIR`, enqueues new audio files |
| [`internal/openai`](docs/PACKAGES.md#internalopenai) | Embeddings client |
| [`internal/patch`](docs/PACKAGES.md#internalpatch) | Replayable correction overlay and finding state machine |
| [`internal/phonetic`](docs/PACKAGES.md#internalphonetic) | Sound-alike matching (Double Metaphone) |
| [`internal/predict`](internal/predict) | Pipeline ETA from history; pure |
| [`internal/queue`](internal/queue) | In-memory queue between monitor and worker |
| [`internal/recipe`](internal/recipe) | Provenance recipe ids (see Development Notes) |
| [`internal/runnerfollow`](docs/PACKAGES.md#internalrunnerfollow) | Makes the ASR runner follow the server's release |
| [`internal/runs`](docs/PACKAGES.md#internalruns) | Records step-run progress |
| [`internal/scan`](docs/PACKAGES.md#internalscan) | Chunk quality scan |
| [`internal/server`](internal/server) | HTTP search API behind `earmark serve` |
| [`internal/spelling`](docs/PACKAGES.md#internalspelling) | "One spelling per book" model for decide |
| [`internal/systemone`](docs/PACKAGES.md#internalsystemone) | TypeSafe System One client |
| [`internal/telemetry`](docs/PACKAGES.md#internaltelemetry) | OpenTelemetry wiring |
| [`internal/tokenizer`](internal/tokenizer) | Token counting |
| [`internal/transcribe`](internal/transcribe) | Checksums audio files and enqueues jobs |
| [`internal/utils`](internal/utils) | File-path parsing helper for `internal/meta` |
| [`internal/version`](internal/version) | Build info and update check |
| [`internal/worker`](docs/PACKAGES.md#internalworker) | Chunks, embeds and stores completed transcripts |

Rules to know before editing:

- **Transcript text is never edited.** `internal/eval` only records findings, and
  corrections are replayed onto regenerated chunks by `internal/patch`, never written
  into chunk text. Keep the apply path out of `internal/eval`.
- **Findings are archived as `superseded`, never deleted**; every state change is logged
  in `finding_events`.
- **Fail closed.** An unusable judge reply fails its chunk, never counts as "no
  findings". An unusable decide answer is a retryable `hold`, never `apply`.
- **`internal/eval` never imports `internal/decide`.** Its pre-filters are a copy of
  rung 0 and must not be stricter (`TestPrefilterNeverStricter`): change both together.
- **The `should_apply` state never mentions the text evidence**, so the apply rule's two
  keys stay independent.
- **Bump the version when output can change**: a prompt version for prompt or state
  edits, a `step_version` for logic, `Rung0Version` and `AudioVoteRungVersion` for those
  rungs, `RuleID` in `internal/spelling` and `internal/lexmatch` (word lists included).
- **Reason strings are stored data**: add new ones, never rename.
- **Never log model bodies, prompts or keys** (`internal/fn`, `internal/systemone`), and
  only pinned decision models are accepted.
- **Recording a step run never fails the step** (`internal/runs`).
- **`RUNNER_FOLLOW_SERVER_VERSION`** goes on only after every mcp replica runs a release
  that has it; an operator's version request always wins (CONTRACT §1.4).

## Development Notes

- **Recipe ids never hash the build** (CONTRACT §1.9 "Recipe ID format"):
  `internal/recipe` `Canonical` (ID format 2) covers step, step_version, the
  model fields, prompt version/hash and params — not `CodeVersion`. When a
  step's logic changes its output, bump its `step_version` (or the prompt
  version, or a versioned param like `rung0_version`); a release alone must
  not mint new recipes. The build is recorded in `recipes.code_version` (first
  seen) and `recipe_builds` (every build), written by `db.RegisterRecipe`.
  Work selectors that ask "already done by this recipe?" compare by
  equivalence (`equivalentRecipesCTE`), never by exact id, because pre-format-2
  ids hashed `code_version`.

- `internal/db/db.go` uses `*pgxpool.Pool` (goroutine-safe). Never use `*pgx.Conn` directly.
- Chunk timestamps (`start_sec`, `end_sec`) come from the ASR runner's segment boundaries (NeMo Parakeet-TDT).
- The stale-job timeout uses integer-seconds SQL (`$1 * interval '1 second'`) to
  avoid PostgreSQL misinterpreting Go duration strings.
- MCP stdio transport: all diagnostics go to `os.Stderr`, never `os.Stdout`.
- `DEBUG_DB_RESET` requires a second env var confirmation to prevent accidental drops.

## TODO (deferred from review)

- M-8: Full testcontainers DB integration suite (needs Docker in CI).
- M-9: Replace vacuous compile-only tests with behaviour tests.
