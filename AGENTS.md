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

```bash
# Run (requires DATABASE_URL)
./earmark monitor   # file watcher + worker
./earmark mcp       # MCP server (stdio by default)
MCP_TRANSPORT=http ./earmark mcp  # HTTP transport on :8081
./earmark serve     # HTTP search API
./earmark list      # list embedded books
./earmark search "query"

# Redo work without DEBUG_DB_RESET (dry-run unless --yes):
./earmark requeue "Project Hail Mary"          # preview matches
./earmark requeue "Project Hail Mary" --yes    # re-transcribe (transcript→transcript_archive, findings→superseded, drops transcript+chunks, job→pending)
./earmark requeue --failed --yes               # retry all failed jobs (same archive semantics)
./earmark requeue --reembed "" --yes           # re-embed only (drop chunks, keep findings; e.g. after model/chunk change)
./earmark prune-chunks [--yes]                 # delete orphan chunk tails left by a re-chunk (CONTRACT §2.17); run before eval --backfill-*
./earmark chunk-count < segs.jsonl            # {"id","segments"} lines → {"id","chunks"}: the worker's chunk count, no DB (runner/resegment.py --chunk-counts)
./earmark prune-fn-calls [--yes]               # drop the duplicate bodies of cache-hit fn_calls rows (CONTRACT §1.9 "Pruning cache-hit bodies"); --older-than 24h, --batch 5000, --vacuum-every 20000, --no-vacuum

# After any re-chunk, re-anchor findings to the new chunks (dry-run unless --yes;
# CONTRACT §2.17 "Re-anchoring"):
./earmark reanchor                             # counts by model era: already/unique/moved/ambiguous/none
./earmark reanchor --book "Children of Dune" --yes

# Chunk quality scan through System One (dry-run unless --yes; calls are cached
# in fn_calls either way; needs AI_ROLES.scan; CONTRACT §1.9 "Chunk scan"):
./earmark scan --sample 50 --seed q4            # preview 50 chunks (paid once, cached)
./earmark scan --sample 50 --seed q4 --yes      # same chunks, written to chunk_scan from cache
./earmark eval --sample 200 --seed q4 --dump /tmp/judge.jsonl  # measure a judge prompt (dry run; same seed → same chunks; paid)
./earmark eval --rejudge --write --expect-recipe <id>   # re-judge every transcript without a complete pass under the current judge recipe (resumable; CONTRACT §2.15 "Re-judge")
./earmark eval --rejudge --limit 5               # preview: still PAID calls, cached in fn_calls; writes no passes/findings
./earmark decide --sample 200 --seed q4         # dry-run the decide step (decides nothing; calls cached)
./earmark decide --sample 300 --calibrate       # agreement with human decisions + phonetic sweep
./earmark decide --sample 2000 --seed q4 --rung0-only --dump /tmp/r0.jsonl  # rung-0 replay: no model call, no decision write (goose migrate still runs; no-op on a current schema)
./earmark decide --yes --limit 2000 --max-accepts 500   # decide + write (runbook: CONTRACT §2.19)
./earmark decide revert --recipe <id>           # preview the undo; add --yes (or --finding / --since); duplicates follow their representative
# Runtime model per AI step — stored in the DB, no Helm/Ansible change (CONTRACT §2.20).
# Precedence: per-run --endpoint/--model > model_settings row > env (AI_ENDPOINTS/AI_ROLES/MODELS_FILE).
./earmark models                                # effective endpoint/model/pins/source per step (+ invalid rows)
./earmark models set propose --model ollama/qwen3.8:27b-q8_0 --note "bake-off arm B"
./earmark models set propose --model openrouter/openai/gpt-6-luna --param reasoning_effort=low --param chat_template_kwargs=omit --param temperature=0  # per-model judge request knobs (CONTRACT §2.15)
./earmark models set decide --endpoint litellm-s1 --model clef:27b   # litellm-s1: systemone at the LiteLLM root (unified /v1/systemone); the /typesafe pass-through only serves jev-*
./earmark models unset decide                   # back to the env default
./earmark models history decide
# Track record per recipe — model quality over time (CONTRACT §2.15 "Labels and scorecards"):
./earmark models report [--since 2026-10-01] [--step propose|decide] [--json]
# The audit trail, read-only (CONTRACT §2.12.2): newest first, 20 rows, same registry as GET /api/v1/audit/{source}
./earmark audit step_runs -f status=running
./earmark audit fn_calls -f error_class=timeout -n 50 -c id,fn,model_alias,latency_ms,created_at
./earmark audit finding_events -f transcript_id=<uuid> --asc --json
./earmark labels import --set bakeoff-2026-10-qw2 --labeler opus:bakeoff-2026-10 --match-current-chunk --dry-run verdict-judges-qw2.md
./earmark labels import --set bakeoff-2026-10-qw1 --labeler opus:bakeoff-2026-10 --format bakeoff-key --labels jlabels.py --dry-run judge_items_key.json
./earmark decide --sample 200 --seed q4 --endpoint litellm-s1 --model clef:27b  # this run only
# Decide policy per model (CONTRACT §2.19 "Decide policy"): preset by model id (jev-*, clef*),
# keys overridable on the decide row (--param) or per run (--policy); shown by `earmark models`.
./earmark models set decide --endpoint litellm-s1 --model clef:27b --param reject_floor=0.05
./earmark decide --sample 200 --seed q4 --policy apply_p=0.9 --dump /tmp/d.jsonl   # this run only
# decide / scan / eval each record their run in step_runs while it runs (CONTRACT §1.10):
# watch the "Running now" panel (Pipeline + Models pages) or GET /api/v1/runs.

# The second-ASR pilot is retired (CONTRACT §1.11, migration 23): its votes (finding_asr_votes) and
# texts (pilot_texts) are read-only inputs to decide; `earmark asr-pilot` and runner/pilot.py are gone.
# Audio-vote rung (CONTRACT §2.19 "Audio-vote rung"): decide HELD findings from the pilot votes, no model call.
# Configured by MODELS_FILE audio_vote (rule + ≥2 models), or --audio-rule with --audio-model <id>@<rev> (both or neither).
./earmark decide --audio-vote [--book X]                                    # dry run: writes nothing, not even the recipe row
./earmark decide --audio-vote --yes --limit 2000 --max-accepts 500          # writes applies + rejects only (never holds), as jev:<audio recipe>
./earmark decide revert --recipe <audio recipe id>                         # undoes only the rung's decisions

# Book lexicon (CONTRACT §2.21): per-book names/invented words for ASR biasing, from AI_ROLES.lexicon
# (or `earmark models set lexicon ...`). generate is a dry run unless --yes (stores in book_lexicons).
./earmark lexicon generate --book "/books/E.R. Eddison/The Worm Ouroboros"   # --book with a "/" = dir, else ASIN
./earmark lexicon generate --book B0029Z9OBM --web-search --yes
# draft: NO database, no registry — book + endpoint from flags, key from the named env var; prints JSON (benchmarks):
LITELLM_API_KEY=sk-… ./earmark lexicon draft --title "The Worm Ouroboros" --author "E. R. Eddison" \
  --description-file worm.html --chapters-file chapters.txt \
  --endpoint-url http://litellm:4000/v1 --model <litellm model> --api-key-env LITELLM_API_KEY [--web-search]
# status: read-only coverage — books needing a lexicon or a redo with theirs (failed / no_lexicon / redo), worst first;
# redo only while a runner reports appliesLexicons (ASR_BIASING_ENABLED) within 7 days, else not_applied (not listed):
./earmark lexicon status [--book "/books/…"] [--json]

# Batched two-phase pipeline coordinator (GPU time-sharing; CONTRACT §1.4):
./earmark batch                                # batches of 10 until queue drains
./earmark batch --batch-size 25 --max-batches 3
GPU_ARBITER_URL=http://gpu-host:48750/status ./earmark batch  # yield to games
# Single instance: a second `earmark batch` exits 0 untouched (advisory lock);
# --already-running-exit-code N to make it fail. Chart: batch.enabled CronJob.
# If a gpu-arbiter binary resolves (PATH, or --arbiter-wait-cmd/$ARBITER_WAIT_CMD),
# the yield delegates to its `wait`/`status -q` subcommands instead of the
# built-in HTTP poll loop — optional, never a hard dependency (CONTRACT §1.4).

# Quality bench (docs/QUALITY_BENCH.md, bench/quality/README.md): final text + search of THIS
# checkout vs a baseline; exit 1 on a regression. Run it before merging changes to chunking,
# correction replay/recasing, search SQL or embeddings; rewrite the baseline in the same PR when
# a change is meant to move the numbers (--write-baseline). Source DB read-only; scratch pgvector DB.
python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench [--sets pd,ic] [--skip-export]
python -m pytest bench/quality/test_quality.py
```

The status dashboard also exposes requeue as buttons: a per-row **requeue** on
each done/failed job and a **retry all failed** button. They POST to
`/actions/requeue?id=…` / `/actions/retry-failed` (htmx-guarded via the
`HX-Request` header) and re-render the status fragment. Every re-transcribe path
(CLI, buttons, book requeue) runs the same transaction: the old transcript
(raw text, segments, provenance, its `run_metrics` row) is copied into
`transcript_archive`, its findings — human decisions included — move to
`superseded` (kept, never replayed; `origin_transcript_id` still names the
transcript), then the transcript is deleted; `transcript_findings.transcript_id`
is a foreign key `ON DELETE SET NULL` (CONTRACT §1.4). The findings pages'
**clear findings** buttons archive the same way (`superseded`, reason
`cleared`) and never delete (CONTRACT §2.15 "Clearing").

For scripts/agents there is a JSON **control API** under `/api/v1` (see
`docs/CONTRACT.md §2.12`): `GET /status`, `GET /runs` (the step runs — what
decide/scan/eval is doing now, §1.10), `GET|PUT /pipeline/pause`, and
`POST|DELETE /pipeline/run` (run N jobs then auto-pause — a one-call smoke test),
`GET|POST /books/lexicon` (a book's term list for ASR biasing, CONTRACT §2.21; the POST is a paid,
synchronous model call under the control token), and
`GET /audit/{source}` (the audit trail as stored: `finding_events`, `judge_passes`, `fn_calls`,
`step_runs`, `pipeline_events`; `?after=<id>&limit=<n>&<filter>=<v>` oldest first, or `?order=desc&before=<id>` newest first (`next` = last row's id, fed back as `after` / `before`), a slim column allowlist per
source in `internal/db/audit.go` — no prompt/reply bodies, error text, command lines or library
paths; at most 3 reads at once, then `429` — see `docs/CONTRACT.md §2.12.2`).
Mutations require `Authorization: Bearer $CONTROL_API_TOKEN` and fail closed
(`503`) when the token is unset.
The ASR runner's job protocol (claim / heartbeats / complete / fail / release,
plus a compatibility no-op for gpu-arbiter's resume) is served under `/api/v1/asr/*` with its **own**
token, `RUNNER_API_TOKEN` (every route, fail-closed; `internal/mcp/asrapi.go` →
`internal/db/runnerapi.go`, the runner's SQL moved server-side; CONTRACT
§2.12.3). The two tokens are not interchangeable.
With `RUNNER_FOLLOW_SERVER_VERSION=true` (chart `mcp.runnerFollowServerVersion`),
`earmark mcp` requests its own release tag as the runner's desired version
(`internal/runnerfollow`; `runner_control.desired_runner_version_source`,
migration 00021): an operator's `POST /api/v1/runner/update` wins until cleared,
dev builds never write (CONTRACT §1.4 "Following the server version").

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
by cli:justin", Decide ✗ FAILING on an invalid row whose endpoint is gone). On the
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
`.claude/mcp.json`, pinned to `--browser firefox`):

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

On Claude Code on the web, `.claude/hooks/session-start.sh` installs the firefox
browser binary so `browser_navigate` works without manual setup; locally, run
`npx playwright install firefox` once.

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

Debug-only (both must be set):
- `DEBUG_DB_RESET=true`
- `DEBUG_DB_RESET_CONFIRM=yes-delete-everything`

## Key Packages

| Package | Responsibility |
|---------|----------------|
| `internal/db` | pgxpool-based DB handle; schema init; job queue; search; chunks |
| `internal/worker` | Polls completed transcripts, chunks via segments, embeds, stores |
| `internal/monitor` | Walks BOOKS_DIR, inserts pending jobs (dedup by SHA-256) |
| `internal/mcp` | MCP server (8 tools: 6 read-only, 2 correction-review writes), status dashboard, control API, `/servers` Models page (role board). See [`internal/mcp/README.md`](internal/mcp/README.md) and [`docs/API_REFERENCE.md`](docs/API_REFERENCE.md) for full details. |
| `internal/runnerfollow` | `RUNNER_FOLLOW_SERVER_VERSION` (CONTRACT §1.4 "Following the server version"): the mcp server's startup + 60 s tick that writes its release tag (`vX.Y.Z`; dev builds never) into `runner_control.desired_runner_version` with source `follow`. Pure `Decide` (empty request → follow; operator/NULL source wins; own target replaced only by a strictly newer release; ticks never re-request it after `failed` — an operator's clear re-arms following and is the retry; nothing written while the runner reports a fresh `updating`, bound `db.RunnerUpdateInFlightBound` 15 min) + a compare-and-set write (`db.FollowRunnerVersion`), so replicas, concurrent operator writes and an attempt starting mid-tick are safe. The runner's update-state stamps are target-scoped (`version`). Enable only after every mcp replica runs a release that has it (staged rollout). |
| `internal/chunker` | Token-based text splitter |
| `internal/openai` | OpenAI-compatible embeddings client; resolves its endpoint through the AI registry's `embeddings` role (CONTRACT §2.14) |
| `internal/asr` | ASR backend capability vocabulary (CONTRACT §2.13): closed capability enum + `ParseCapabilities` (drops unknown keys), recommended `family`/`runtime` ids + `KnownFamily`/`KnownRuntime` label helpers. Pure leaf package (no DB/HTTP deps). |
| `internal/eval` | Read-only LLM-as-judge (CONTRACT §2.15, `earmark eval`): READS transcript chunks, INSERTs `transcript_findings` as **proposed patches**. NEVER edits transcripts — applying is `internal/patch`'s job. Replies are pinned to a JSON schema via `response_format` (verified supported by Ollama's OpenAI-compatible endpoint). System prompt `judge@v2` (propose `step_version` 2): sound-alike mishearings only, ≤520 cl100k tokens (`TestSystemPromptTokenBudget`). **Pre-filters** (`prefilter.go`) drop findings decide's rung 0 would reject on shape alone — `unsupported_issue_type`, `anchor_missing`, `not_word_bounded`, `not_substitution`, `window_too_long`, `bad_insertion`, `not_a_removal`; substitutions are measured per changed hunk with a copy of rung0@v2's tokenizer and word alignment, and the parse-time `cosmetic_only` is a copy of rung 0's own test, so no filter is stricter than rung 0 (`TestPrefilterNeverStricter`) — after the parse-time `empty_span`/`empty_correction`/`cosmetic_only` and before the confidence floor and cap; every drop is reported per reason (`RunStats.Dropped`, `--dump`, `earmark_judge_dropped_findings_total{reason}`). Self-contained on purpose: it never imports `internal/decide` (it does use `internal/phonetic`). Unusable replies **fail closed** — `ErrThinkingOnlyResponse`, `ErrEmptyResponse`, `ErrTruncatedResponse` (`finish_reason` `length`), `ErrRefusalResponse` (`content_filter`), and `ErrInvalidReply` (content that is not findings JSON, `invalid_reply`) — so the chunk is skipped and the transcript is never latched as judged with zero findings. **Judge calls** (`calls.go`, CONTRACT §2.15 "Judge calls"): a per-call deadline (`CallPolicy`, default 180s), retries of 429/5xx (Retry-After)/timeouts/transport errors with jittered backoff (never a reply-level failure), and with `SetCallLog` every attempt logged in `fn_calls` as fn `judge_chunk` (written via `db.InsertFnCall` directly, not `internal/fn`) and an answered chunk served from there. **Judge passes** (`pass.go`): `OpenPass` / `PassClose` + `db.CommitJudgePass` record one `judge_passes` row per transcript judged by `--rejudge`, `--backfill-*` and the worker; `JudgeChunks` judges concurrently under a shared `Limiter`. `AI_ENDPOINTS` options (`temperature`, `max_tokens` default 8192, `top_p`, unknown keys) are sent; temperature is omitted on hosted routes (`anthropic/`, `openrouter/`, `openai/`) unless configured (CONTRACT §2.15 "Request parameters"). Thinking knobs (`thinking.go`, CONTRACT §2.15 "Thinking controls"): per field, the propose model setting's `reasoning_effort` / `chat_template_kwargs` params > `EVAL_*` env > route default (local: suppress thinking; hosted: send neither); recipe params only where they differ from the route default. A propose `temperature` param outranks the endpoint option and the route default. Chat endpoint resolved via `AI_ROLES["eval"]` (registry, CONTRACT §2.14) falling back to `EVAL_CHAT_*` env vars. |
| `internal/patch` | Decision-gated **replayable correction overlay** for eval findings (CONTRACT §2.17): a reviewer or a registered decide recipe decides, and every state change is logged in `finding_events` (version history; `db.SetPatchStateBulk`, `db.FindingHistory`, `db.TranscriptPatchSetAt`). `transcript_chunks` is a disposable projection — the worker rebuilds it from the immutable transcript source on every embed — so corrections are never written into chunk text; they live in `transcript_findings` and are **replayed** onto the regenerated text: `ApplyCorrections` (pure, strict) / `Replay` (lenient, quarantines unusable patches as `stale` with a reason). Resolves all spans against the pristine text and splices in **descending** offset order, which is what makes a rebuild byte-identical. The splice carries the span's capitalisation onto an all-lowercase correction (`Recase`, CONTRACT §2.17 "Capitalisation"; title case for an added word only on a `misheard_proper_noun`, via `Patch.IssueType`); `suggested_correction` is never rewritten. Also owns the `proposed→accepted→applied→reverted` state machine (plus `unanchorable`, the non-terminal parking state `earmark reanchor` uses, `duplicate` — agrees with `duplicate_of`, never replayed — and the terminal `superseded` archive, and `patch.Reanchor`, the word-bounded span re-locator behind it), rune-indexed anchor resolution (`Locate` refuses rather than guessing when a span is ambiguous), and chunk-hash verification so a correction never edits a revision the judge did not review. Separate from `internal/eval` **on purpose**: it is what keeps §2.15's read-only guarantee mechanically true. |
| `internal/decide` | The decide step (CONTRACT §2.19). **Rung 0** (`rung0.go`): pure deterministic checks run before any model call — chunk hash + unique, word-bounded anchor (`chunk_changed`/`anchor_missing`/`not_word_bounded`), cosmetic-only edits (incl. same-reading re-spellings like `1937`), a per-hunk check for substitutions (`rung0@v2`: token edit-distance hunks, each must sound alike; insert/delete-only hunks fail, letter swaps fail `letter_swap`, a word that is exactly the other plus `s`/sibilant-`es`/`ed` fails `inflection_only` unless `misheard_proper_noun` or capitalised, and >8 changed words in total fail `too_many_changes`), exact-repeat removal for `repeated_text`, 1–2-word insertion for `dropped_word`, `unsupported_issue_type` for `other` — then the grouping of agreeing findings (`group.go`: same span + stored `correction_key` → one representative decided, the other proposed members recorded `duplicate` of it, never rejected; representative = accepted/applied › existing representative › passes rung 0 › current propose recipe › newest) and per-chunk `Dedupe` (overlaps with any resolvable accepted/applied correction are refused, even ones `patch.Replay` would quarantine for overlapping each other; overlapping different fixes are only marked `Verdict.Conflicts` — every one is asked and `RankConflicts` keeps the highest decide-model `p`; a member rejected on its own p is not ranked; a loser is rejected `overlap_dup` only when the winner's accept is written in the same transaction, else held `overlap_pending`; grouping keeps case and skips cosmetic edits). A pass only makes a finding eligible. **`should_apply`** (`context.go`, `evidence.go`, `shouldapply.go`): `BuildContext` (sentence = ASR segment, ±25 words, BEFORE/AFTER 20 words; ±25-word fallback when segments don't reproduce the chunk), `RecordSentences`/`Relevant` over the ASIN catalogue record (HTML stripped; ≤4 sentences/600 chars), `TextEvidence` (`asin_verbatim`/`exact_repeat`/`none`), the `should_apply` call through `internal/fn` (`jev-1.13.0` by default; the decide step's effective model — another pinned System One model such as Clef via a runtime model setting is another recipe, CONTRACT §2.20) (prompt `should_apply@v2`: question + state layout hashed together; bump the version on any edit to either; the state deliberately never states the text evidence, keeping the apply rule's two keys independent), and `Decide` (apply only at p ≥ apply_p with evidence the policy allows; `dropped_word`/`number_artifact` capped at hold). **Decide policy** (`policy.go`, CONTRACT §2.19 "Decide policy"): apply_p / reject_p / apply_evidence / reject_requires_lowercase / reject_floor / lexicon_apply_p, per decide model — `ResolvePolicy` layers per key: `--policy` > the decide step's pin params (model_settings row = db, MODELS_FILE = env) > the built-in preset (`jev-*` = the default, apply p ≥ 0.85 with either evidence; `clef*` = asin_verbatim, or book_lexicon at lexicon_apply_p 0.20; rejects only lowercase replacements or p < 0.10) > the default; validated merged (fail closed), and part of the recipe params (the fn_calls cache is not keyed on params, so a policy change re-decides from cache). `Evaluator.Evaluate` never errors — any outage, decode surprise or fallback model is a retryable `hold`, never `apply`. Decides; persists nothing. **Dry run** (`run.go`, `report.go`, `calibrate.go`; `earmark decide`, CONTRACT §2.19): `DryRun` samples via `db.DecideSample`, loads chunks/segments/records in bounded batches, runs rung 0 per chunk with the unsampled proposed findings as dedupe competitors, evaluates through a bounded pool, and builds the `Report` (outcome × issue × evidence, reasons, p histogram, latency, cost, backlog projection) and, with `--calibrate`, agreement with `mcp:` human decisions plus an offline `phonetic_min_sim` sweep. Writes only `recipes` + `fn_calls`. **Concurrency and cold start** (`coldstart.go`, CONTRACT §2.19): `--concurrency` defaults to 4 (a local model serves one call at a time; past 4 calls only queue); `AskerFromConfig` wraps the System One client so every call made before the first one returns gets `ColdStartTimeout` (2 min, a model load outlasts the 15 s default) — a longer timeout only, never a warm-up call, so `fn_calls`, cache keys, recipe and outcomes are untouched. **Full run** (`apply.go`; `earmark decide --yes`): `Apply` pages `db.DecideWork` (proposed + accepts by a non-equivalent recipe to re-check; skips the final verdicts of this recipe and any recipe equivalent to it (differing only in build, CONTRACT §1.9), retries `jev_unavailable` holds; `--shard` by `hashtext(transcript_id)`), computes with no lock held, then writes per `--batch` transcripts via `db.ApplyDecisions` / `db.ApplyRecheckDecisions` (SKIP LOCKED, chunk-hash recheck, a whole batch transaction retried up to 3× on deadlock/serialization failure); `--limit`, `--max-accepts`. Undo is `db.RevertDecisions` (`earmark decide revert`: recipe/finding/since, idempotent, revokes decisions, re-flags chunks; duplicates follow their representative: rejected with it when it leaves the overlay, back to proposed when it returns there). `CurrentRecipe` feeds `current_recipes`; `db.DecisionCounts` feeds `earmark_decisions`. **One spelling per book** (`spelling.go`, CONTRACT §2.19 "One spelling per book"; step_version 4, recipe params `spelling_rule` `one_spelling@v1` + `spelling_min_pilot` 3): a pass after `evaluateAll` and before `resolveConflicts` in DryRun and Apply, one book model per book dir per run (`db.SpellingFindings`, `db.StreamPilotText`, `db.StreamProductionText`, all bounded, sub-directories excluded; a book over a cap, `db.ErrSpellingCapExceeded`, is skipped, logged and counted in `Report.SpellingSkippedBooks`; a store that is not a `SpellingStore` skips the pass); the contradiction leaves out findings the run itself rejects; only applies and `AudioApplyHoldReasons` holds are re-labelled — hold `spelling_off_established` (targets a spelling other than the book's strong one: the applied findings' single target, else the only spelling ≥2 pilot models each contain ≥3 times with no competitor in any pilot), hold `spelling_conflict` (contradictory group, no strong), apply `spelling_established` (a `no_evidence` hold whose exact pair, original core → strong spelling, was applied — a shared Metaphone key is not enough; pilots never promote) — keeping p, `prior_reason` and the group in `finding_events.detail` (rung `spelling`). The spelling_* reasons are not audio-liftable, which is how the audio-vote rung (not wired to the pass) skips them. `EstablishedSpellings` is provided for a future context consumer, not fed to the model. **Book lexicon evidence** (`lexicon.go`, CONTRACT §2.19 "Book lexicon evidence"; step_version 5, recipe params `lexicon_rule` `lexicon_words@v2` + `lexicon_apply_p`): a pass after the spelling pass and before `resolveConflicts` in DryRun and Apply, only when `apply_evidence` includes the policy-only kind `book_lexicon`; each book's current lexicon (`LexiconStore`, `db.CurrentBookLexicon`) read once per run; a rung-0-pass mishearing (`misheard_proper_noun`/`misheard_word`/`homophone`) held with a reason in `LexiconLiftReasons` (uncertain, no_evidence, evidence_excluded, capitalised_replacement, spelling_*) that `lexmatch` supports, at p ≥ `lexicon_apply_p`, becomes apply `lexicon_supported` (evidence stays `none` — the column's CHECK; the match in `finding_events.detail`, rung `lexicon`); rejects are only counted (`Report.Lexicon`). **Audio-vote rung** (`audiovote.go`, `audioreport.go`; `earmark decide --audio-vote`, CONTRACT §2.19 "Audio-vote rung"): a second, separately registered decide recipe (`asr-vote`, never `current_recipes.decide`) over HELD findings with a counted vote (`db.AudioVoteWork`, `db.CurrentASRVotes`: configured rule + `(model_id, revision)` + the finding's chunk hash, latest per model). Re-runs rung 0 via `prepareWith` (no segments/records); `AudioVoteRung.Evaluate` (pure): rung-0 fail → reject; all `heard_original` → reject `asr_heard_original`, unless original and replacement sound alike (`SoundAlikeCore`: normalised, shared end words stripped, per-word Double Metaphone keys of ≥ `SoundAlikeMinKey` consonant sounds, or the space-free cores; → hold `asr_soundalike`) or the issue type is in `AudioRejectHeldIssueTypes` (`misheard_proper_noun` → hold `asr_reject_type_held`); recipe `asr_vote_decide@v2` / step_version 2; all `heard_replacement` → apply `asr_agree` only when not a capped type, the hold carries a p with reason uncertain/no_evidence/evidence_excluded, and every overlapping fix is held `overlap_pending` naming it (`db.LatestDecisions`); else hold (`asr_split`, `asr_vote_missing`, `asr_no_agreement`, `asr_agree_vetoed`, `asr_agree_conflict`, `issue_type_capped`, `asr_soundalike`, `asr_reject_type_held`). Holds are never written; applies/rejects go through `writeItems` → `db.ApplyDecisions` with the votes in `finding_events.detail` (migration 19). Dry run writes nothing. |
| `internal/spelling` | Pure "one spelling per book" model for decide's spelling pass (CONTRACT §2.19 "One spelling per book"): `Core` (a finding's 1–2-token differing words, possessive dropped, sound-alike gated), `Counts.Add` (unigram/bigram counts of wanted spellings, text not kept), `Build` (union-find over a `Keyer`'s keys — default `MetaphoneKeyer`, unbounded Double Metaphone primary of the letters — into groups with spellings, targets, contradiction flag, per-spelling applied/pilot/production counts and the strong spelling: `applied` single target, else `pilots`), `Book.Lookup`, `Book.EstablishedSpellings`. No name list, no DB. |
| `internal/lexmatch` | Pure rule behind decide's book-lexicon evidence (CONTRACT §2.19 "Book lexicon evidence", `lexicon_words@v2`): `DecodeEntries` (reads only `term`/`aliases` of stored `book_lexicons.terms` — `internal/lexicon` imports `internal/decide`, so decide cannot import it), `NewVocab` (words ≥ 3 runes, function words dropped), `Vocab.Check` → `Result` (verdicts `supported`, `no_hunk` — differing words not 1–2 each side —, `added_not_lexicon`, `removed_lexicon`, `removed_function_word`, `removed_derived` — a removed word is an added one plus a derivational suffix —, `added_common_only`, `kept_unknown_word` — a kept replacement word is neither lexicon nor English, accents folded by `Fold`). Two embedded SCOWL 2020.12.07 lists (notice in `NOTICE` + `SCOWL-Copyright.txt`): `commonwords.txt` (`IsCommon`, 11,112 words, sizes 10+20) and `englishwords.txt` (`IsEnglish`, 68,783 more, sizes 35–60 + contractions, parsed on first use); changing either, the suffixes, the function words or the tokens bumps `RuleID`. No DB. |
| `internal/phonetic` | Pure phonetic matching for `internal/decide`: a Double Metaphone port of Apache Commons Codec (Apache-2.0 — see `NOTICE`; tested against commons-codec's golden vectors) with unbounded code length for phrases, `NumberReadings` (each numeral's spoken readings: cardinal "two hundred forty", paired "two forty"/"nineteen eighty four", digit-by-digit; decimals as "three point five"; at most `MaxReadings` = 27 per string, later numerals pinned to cardinal; inputs over `MaxPhraseRunes` = 80 score 0), and `SoundAlike` (best similarity over readings × primary/alternate codes, 1 − Levenshtein/max len; `DefaultSoundAlikeThreshold` 0.67). |
| `internal/labels` | Label-file parsing for `earmark labels import` (CONTRACT §2.15 "Labels and scorecards"): the canonical JSONL schema (strict), the bake-off formats (`bakeoff`: `.json` dumps and `verdict*.md` ```json appendices; `bakeoff-key`: `judge_items_key.json` + `jlabels.py`). Reads files only — resolving items against chunks/findings and the append-only insert are `db.ImportLabels`; the scorecard views (`finding_label_current`, `recipe_scorecard`, `decide_scorecard`) are read by `db.RecipeScorecard` / `db.DecideScorecard` with JIT off. |
| `internal/batch` | `earmark batch` coordinator core (CONTRACT §1.4): drives `runner_control.phase` + `run_limit` to run the pipeline in transcribe→analyze batches so the ASR model and eval judge time-share one GPU. Reads gpu-arbiter `/status` (read-only) to yield to games — either via a built-in HTTP poll loop, or, when a gpu-arbiter binary resolves (PATH auto-detect or `--arbiter-wait-cmd`/`ARBITER_WAIT_CMD`), delegated to the gpu-arbiter CLI's `wait`/`status -q` subcommands (optional; never a hard dependency). Dependency-injected (`PhaseStore`, `Arbiter`, optional `Waiter`, optional `Locker`/`Lock` — `db.TryBatchLock`, a session `pg_try_advisory_lock` on a pinned pooled connection; held → `ErrAlreadyRunning` before any `runner_control` access; a heartbeat `Check`s ownership every poll interval and a loss cancels the run (`ErrLockLost`); the exit restore is skipped only when `Successor` confirms another session holds the lock; released after the restore; `--phase-timeout` bounds each Phase A → `ErrPhaseTimeout`) so phase transitions are unit-testable; always restores idle on exit; DB-driven/resumable. |
| `internal/asrpilot` | What decide's audio-vote rung still needs from the retired second-ASR pilot (CONTRACT §1.11), pure: the vote vocabulary (`VoteRule` `asr_vote@v2`, `Vote*` = `finding_asr_votes.vote`) and `Normalize`, the comparison form the votes were cast in (lowercase, dashes split words, numerals spelt out, titles folded, punctuation dropped). No DB. The vote procedure, the report and `cmd/asrpilot` were removed with migration 23. |
| `internal/runs` | Step-run recorder (CONTRACT §1.10): `Start` → `Phase`/`Tick`/`Count`/`Progress` → `Finish`, writing one `step_runs` row per `decide`/`decide revert`/`scan`/`eval` run. Progress only touches memory; one writer goroutine writes at most every 2 s and at least every 30 s (heartbeat), each write a short statement on the pool — never inside a decide write transaction. **Recording never fails the step**: errors are logged and swallowed, a failed insert is retried, every method is a no-op on a nil `*Run`. Stale (heartbeat > 2 min) is computed at read time by `db.StepRun.Stale`; nothing reaps rows. `StartIfStore` lets a command's testable core record only when its store is the real `*db.DB`. |
| `internal/telemetry` | OpenTelemetry SDK wiring (CONTRACT §2.16): one MeterProvider read by the Prometheus exporter (served on the existing `/metrics`) and, when `OTEL_EXPORTER_OTLP_ENDPOINT` is set, an OTLP push; OTLP traces. Standard `OTEL_*` env only — no collector address in code. Owns `earmark_build_info`, `earmark_recipe_info`, `earmark_stale_items`, `earmark_quality_index`, `earmark_decisions`, and the step-run series `earmark_step_run_active{step,mode}`, `earmark_step_run_progress_ratio{step}`, `earmark_step_run_items_total{step,outcome}` (read from `step_runs` by the ingest pod every 15 s). |
| `internal/fn` | Pure-function wrapper (CONTRACT §1.9 `fn_calls`): canonical-JSON input hash, cache lookup/serve, recipe registration, one `fn_calls` row per call, a `systemone <model>` gen_ai span with no content, and `earmark_model_calls_total` (incl. `outcome="cached"`). Refuses unpinned models (`jev-latest`/`*-preview`). A reply from another model is stored with `error_class='model_fallback'` and never served. |
| `internal/systemone` | TypeSafe System One client (CONTRACT §2.14): `POST {base}/v1/systemone`, `GET {base}/v1/models`; strict decode (`*DecodeError`), typed 422/429/5xx/timeout errors, cost from `x-litellm-response-cost` else the input-token estimate. Live smoke test `TestLiveSmoke` is skipped unless `EARMARK_SYSTEMONE_LIVE=1`. `Client.With(opts…)` copies a client with its own options (shared transport). Never logs bodies or the key. |
| `internal/scan` | Chunk quality scan (CONTRACT §1.9 "Chunk scan", `earmark scan`): the `scan_chunk` pure function (six System One questions per chunk, `scan_chunk@v1`), the state layout (pristine text + neighbouring segments marked context-only), strict answer mapping (any missing/mistyped answer → `invalid_reply`, never cached, no row), and the `earmark_quality_index` arithmetic. Writes only `chunk_scan` (via `db.InsertChunkScan`) and `fn_calls` (via `internal/fn`). |
| `internal/lexicon` | Book lexicon (CONTRACT §2.21): the LiteLLM driver (`*LiteLLM`, `Generate(ctx, Request) (Lexicon, error)`, called directly — no provider interface until a second driver exists) — a strict-JSON-schema chat call through `AI_ROLES.lexicon` (runtime setting step `lexicon`, CONTRACT §2.20) on the judge's chat client (`eval.NewStructuredChatClient` with `OwnedOptions` web_search/web_search_context_size, which only this client skips; bearer `eval.EndpointAPIKey` — apiKeyEnv else options.apiKey; retries by `eval.CallPolicy.RetryDelay`; the judge's `EVAL_*` env knobs are not read). Prompt `lexicon@v1`, recipe step `lexicon` `step_version` 2. `Request` (title/credits/series/catalogue description via `decide.StripHTML`/chapter titles minus `GenericChapterTitle` ones/hints, normalised and capped), `DecodeTerms` (structure fails closed — an off-schema reply, unknown kind/source, bad confidence or too many aliases is `ErrInvalidReply`; text is sanitised per entry by `CleanEntry` — 1–48 runes of letters/marks/digits/space/`'’-.`, ≥ 1 letter — a failing term is dropped with its variants, a failing alias/sounds_like alone, counted in `Dropped`; nothing left is `ErrEmptyLexicon`), `ASRTerms` (the runner-facing list: at most `MaxASRTerms` = 150 strings, terms and aliases counted alike — rank order, term then its aliases, case-insensitive repeats skipped uncounted, stop at the first string past the cap; never sounds_like; served as `asr_terms`, and on the ASR claim as `job.lexicon.asrTerms`), `ErrorClass` + `FailureEvent` (a stored-mode failure → a `pipeline_events` stage `lexicon` row, counted by `db.LexiconCoverage` with `transcripts.lexicon_id` — the runner's complete `lexiconId`, kept when it is one of the book's lexicons (any version) — and gated on `runner_reports.applies_lexicons`, migrations 26–28), web search opt-in (`web_search_options`; run flag > setting param > endpoint option). `GenerateForBook` loads the book through the `BookStore` seam (an ASIN via `ResolveASIN`: ambiguous → `ErrAmbiguousASIN`) and stores via `db.InsertBookLexicon` unless dry run, on a context detached from the caller's cancellation. No DB access of its own. |
| `internal/genai` | Telemetry helpers shared by the judge and `internal/fn`: the `earmark_model_calls` counter, bounded error classes, endpoint description, `SameModel`. |
| `internal/config` | Env-var configuration loader (incl. `ASR_SERVERS` registry + per-server backend descriptor; and the `AI_ENDPOINTS`/`AI_ROLES` AI endpoint registry, CONTRACT §2.14, with legacy `EMBEDDINGS_*` synthesis + role resolution). Runtime step model settings (`stepsettings.go`, CONTRACT §2.20): `WithStepSettings` (strict) / `WithValidStepSettings` (display) return a **clone** with each setting applied — the role rebound to the named endpoint, or to a synthesized `<id>@<step>` copy when it asks a shared endpoint for another model, and the step's `MODELS_FILE` pin replaced wholesale when the model changes — so every consumer and recipe sees the effective model unchanged; never mutates the base config. `StepSource`, `OverrideSetting`, `DescribeStep`. `MODELS_FILE` also carries the optional top-level `audio_vote` block (`AudioVoteConfig`: rule + ≥2 `{model_id, revision}`, strict, validated; `ParseAudioModelFlag` for `--audio-model`). |
| `bench/quality` | Quality bench (dev tool, not in the image; docs/QUALITY_BENCH.md): `package main` in this module calling `worker.PristineChunks`/`ReplayCorrections`, `db.ReadCorrectionOverlay` and the four `db` search methods, driven by `run.py`; public-domain queries + baseline in git, in-copyright ones in `bench_queries` (migration 31, CONTRACT §1.13) |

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
