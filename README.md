# earmark

Search and knowledge layer over an audiobook library.

earmark makes a shelf of audiobooks *searchable by meaning*. It indexes the transcripts an
external ASR runner produces, embeds them, and exposes the library to AI assistants over
[MCP](https://modelcontextprotocol.io) — so you can ask "which book talks about tidally
locked planets?" and get the passage back with its timestamp.

It runs alongside a media server such as Audiobookshelf rather than replacing one: earmark
never plays audio, and it does no transcription itself.

## How it works

```
GPU host — Python ASR runner (NVIDIA NeMo Parakeet-TDT, CUDA)
    │  reads audio over NFS, writes transcription_jobs + transcripts
    ▼
PostgreSQL (pgvector + pg_trgm)
    │  polled by the Go service
    ▼
earmark ingest  (`earmark monitor`)
    ├── monitor  walks BOOKS_DIR, enqueues new audio files (dedup by SHA-256)
    └── worker   completed transcripts → chunks → embeddings → transcript_chunks
earmark mcp     (`earmark mcp`)
    └── MCP server on :8081/mcp  +  htmx status dashboard at :8081/
```

The Go service and the ASR runner share nothing but the database — the schema and the
env-var names are specified in [`docs/CONTRACT.md`](docs/CONTRACT.md), which is
authoritative for both sides. Every finding and chunk records the **recipe** that made it
(model asked for and model that answered, revision, prompt version and hash, parameters),
and the `stale_work` view lists rows a newer recipe would produce differently
(CONTRACT §1.9). A recipe's id hashes only what shapes the output, never the build, so
a release that changes nothing registers the same recipes; every build that ran a recipe
is recorded in `recipe_builds`. The runner itself lives in [`runner/`](runner/README.md) and
is deployed separately, on a GPU host.

## Quickstart

Requires Go (the version is pinned in `go.mod`) and a PostgreSQL with the `vector` and
`pg_trgm` extensions available. earmark creates those extensions and its own tables on
first connect: every process applies the embedded [goose](https://github.com/pressly/goose)
migrations (`internal/db/migrations/`) at startup, so there is no separate migration step
to run (see [`docs/CONTRACT.md`](docs/CONTRACT.md) §1.8).

```bash
git clone https://github.com/jedwards1230/earmark.git
cd earmark
make build          # → ./earmark
```

Start a local database and point earmark at it:

```bash
cp .env.example .env
# Set DATABASE_URL. compose.yaml passes .env straight through to the Postgres
# container, so also add POSTGRES_USER / POSTGRES_PASSWORD / POSTGRES_DB —
# .env.example does not include them.
docker compose up -d db

./earmark list                       # should connect and report an empty library
./earmark search "a spice-mining desert"
```

To index a library you also need the ASR runner producing transcripts into the same
database; see [`runner/README.md`](runner/README.md).

### Try the dashboard without a database

```bash
make dashboard      # or: go run . mcp --demo   →  http://localhost:8081/
```

This renders the full status dashboard against synthetic data — no Postgres, no
`DATABASE_URL`. Set `DEMO_SCENARIO` to render a different state — `active` is the default;
`empty`, `stale`, `failed`, `winddown`, `idle`, `batch-analyze`, and `multibackend` are also available.

## Commands

| Command | What it does |
|---------|-------------|
| `earmark monitor` | Ingest service — watches `BOOKS_DIR`, enqueues jobs, embeds finished transcripts |
| `earmark mcp` | MCP server (stdio by default; `MCP_TRANSPORT=http` for HTTP on `:8081`) |
| `earmark serve` | Standalone HTTP search API — `GET /search` on `:8080` |
| `earmark list` | List content from the database |
| `earmark search <query>` | Semantic search from the CLI (`--text` for keyword, `--limit`, `--precision`) |
| `earmark requeue [book]` | Re-transcribe, retry failed, or re-embed (`--reembed`, `--failed`; dry-run unless `--yes`). Re-transcribing copies the old transcript into `transcript_archive`, archives its findings as `superseded` (never deleted) and judges the new one fresh; `--reembed` keeps findings |
| `earmark reanchor` | Re-anchor proposed findings to the current chunks after a re-chunk; unplaceable ones become `unanchorable` (`--book`, `--limit`, `--batch`; dry-run unless `--yes`). See CONTRACT §2.17 |
| `earmark scan` | Score chunk transcription quality with System One — six questions per chunk (needs fix, 1..5 quality, boilerplate, garbled, dialogue, issue type) through the cached `scan_chunk` function; `--sample N --seed S`, `--book`, `--limit`, `--concurrency` (8), `--context` (2 segments/side), `--json`; dry-run unless `--yes` (calls are cached in `fn_calls` either way). Needs `AI_ROLES.scan`. Feeds `earmark_quality_index`. See CONTRACT §1.9 "Chunk scan". `--endpoint`/`--model` pick another System One model for this run only (CONTRACT §2.20) |
| `earmark decide` | Decide proposed, anchored judge findings: rung 0 (`rung0@v2`: deterministic checks, each changed hunk of a substitution must sound alike, at most 8 changed words in total), text evidence and the `should_apply` System One call (`jev-1.13.0` by default; another pinned model via `earmark models set decide`) (prompt `should_apply@v2`, cached in `fn_calls`). Dry run by default on a deterministic sample (`--sample N --seed S`, `--calibrate [--human mcp,cli]`): outcome × issue type × evidence, reasons, p histogram, errors, latency, cost, backlog projection — decides nothing. `--rung0-only` replays the sample through rung 0 alone (no model call, no decision or `fn_calls` write, no `AI_ROLES.decide` needed; like any command it still runs goose migrations at connect, a no-op on a current schema); `--dump FILE` writes one JSON line per sampled finding (text, rung-0 verdict, decision) for comparing two builds. `--yes` decides the scope and writes decisions to `finding_events` (apply → accepted, reject → rejected, hold stays proposed; re-checks an older recipe's accepts). Findings of the same fix on a chunk (same span and `correction_key`, e.g. from two propose recipes) are grouped: one representative is decided — an accepted/applied one first, else an existing representative, else one rung 0 can vet, else the current propose recipe's, else the newest — and the rest become `duplicate` of it, never rejected; overlapping different fixes are all asked and ranked by the decide model's `p`, the loser rejected `overlap_dup` naming its winner only when the winner's accept is written in the same run, otherwise held `overlap_pending` (decide `step_version` 3; CONTRACT §2.19 "Agreeing and conflicting findings"). Computing with no lock held then writing in short transactions: `--limit`, `--shard i/N`, `--batch` (20), `--max-accepts`. `earmark decide revert --recipe/--finding/--since [--yes]` undoes it (dry-run unless `--yes`); duplicates follow their representative: rejected when the undo takes it out of the overlay, back to proposed when it returns there. Also `--book`, `--issue-type`, `--concurrency` (4: a local model answers one call at a time, so more only queue), `--json`. Until the first System One call of a run has returned, calls get a 2-minute timeout instead of 15 s, so a cold model load is waited out rather than recorded as `jev_unavailable` (no extra call is made; CONTRACT §2.19 "Cold start"). Needs `AI_ROLES.decide` (except `--rung0-only`). See CONTRACT §2.19. `--endpoint`/`--model` pick another System One model for this run only (CONTRACT §2.20). Each decide model decides under its own policy (apply/reject thresholds, allowed evidence, a lowercase-only reject rule): a built-in preset per model (`jev-*`, `clef*`), overridable per key on the decide model setting (`earmark models set decide --param apply_p=0.9`) or for one run (`--policy key=value`); the report's `policy:` line names it (CONTRACT §2.19 "Decide policy") |
| `earmark eval [book]` | Read-only LLM judge — flags suspected transcript errors (dry-run unless `--write`). `--backfill-unevaluated` judges every transcript not yet judged (the judging pass when `EVAL_IN_PIPELINE=false`); `--backfill-eval-errors` re-judges transcripts whose judging failed; `--limit N` caps the transcripts judged successfully (skipped/failed ones don't count); `--max-attempts N` caps judge calls (default 3×`--limit`); exits non-zero when it judged but latched nothing. Run `prune-chunks --yes` before a backfill. Findings decide would reject on their shape (cosmetic-only edits including number re-spellings that read the same, span not in the chunk, insert-only "substitutions", …) are dropped before recording and counted per reason. To compare prompts on the same chunks: `--sample N --seed s --dump out.jsonl` (dry run; one JSON line per chunk with tokens, cost, kept and dropped findings, prompt version and book context source/sha). The judge prompt defaults to `judge@v2` (path only); `judge@v3` adds the book's catalogue record when its ASIN is resolved and is **opt-in** until a labelled A/B shows it is better — `--judge-prompt v3` for one run, or the propose pin param for every judge (`earmark models set propose --model <m> --param judge_prompt=v3`); the flag outranks the pin (CONTRACT §2.15 "Book context"). `--endpoint <id>` / `--model <id>` run the judge on another model for this run only (CONTRACT §2.20). `--rejudge` judges every transcript that has no complete judge pass under the current judge recipe — `--concurrency` (16) calls in flight, `--expect-recipe <id>` to refuse a changed recipe, `--book`, `--shard i/N` (concurrent runs need disjoint shards), `--limit` (transcripts dispatched); resumable (answered chunks are served from `fn_calls`), and still **paid** without `--write` (CONTRACT §2.15 "Re-judge"). Every mode: `--call-timeout` (180s) per call, `--retries` (4) for 429/5xx/timeouts; every judge call is logged in `fn_calls` (`judge_chunk`), and a reply that is not valid JSON fails its chunk (`invalid_reply`) |
| `earmark models` | Show or change the model each AI step runs on at runtime — no deploy (CONTRACT §2.20). `earmark models [--json]` prints per step (`propose`, `decide`, `scan`, `embed`, `lexicon`) the effective endpoint, model, pins and source (`db` row, `env` default, `unset`) plus any invalid rows, and the decide step's effective decide policy and its source; `models set <step> [--endpoint <id>] [--model <id>] [--expected-model …] [--revision …] [--param k=v] [--note …]` stores a `model_settings` row (an `AI_ENDPOINTS` id + model, never a URL/key); `models unset <step>` returns to the env default; `models history [step]`. Every change is logged in `model_setting_events`. A different model is a different recipe. Precedence: per-run `--endpoint`/`--model` on `eval`/`decide`/`scan`/`lexicon generate` > row > env |
| `earmark models report` | Track record per recipe — how each propose and decide model performed, over time (CONTRACT §2.15 "Labels and scorecards"): coverage, findings per 1k chunks, issue/state mix, drops, decide outcomes, revert rate, cross-model agreement, labelled precision (overall and proper nouns), p calibration vs labels and human decisions, flip rate vs the previous decide recipe, cost and latency. Numbers a legacy recipe never recorded print `n/a (legacy)`. `--since <date>`, `--step propose\|decide`, `--json` |
| `earmark labels import` | Append quality labels (good/junk/partial/unsure) on proposed fixes to the append-only `finding_labels` table, from the canonical JSONL schema or the bake-off files (`--format jsonl\|bakeoff\|bakeoff-key`). Each label is pinned to a chunk revision — via a finding, a given hash, or the revision the findings proposing the fix recorded; matching the current chunk by span is opt-in (`--match-current-chunk`). Anything else (a re-chunked chunk, conflicting items, …) is reported unresolved, never guessed. Re-import is a no-op; a changed label is a new row. `--dry-run` resolves read-only, `--parse-only` needs no database. `--set`, `--labeler kind:name` required |
| `earmark audit <source>` | Read the append-only audit trail from the database, newest first, read-only (CONTRACT §2.12.2): `finding_events`, `judge_passes`, `fn_calls`, `step_runs`, `pipeline_events` — the same registry, columns and filters as `GET /api/v1/audit/{source}`, so no prompt or reply bodies, error text, command lines or library paths. `-n/--limit` (default 20, max 500), `-f/--filter name=value` (repeatable), `--before ID` / `--after ID` / `--asc` for paging (a full page prints the next cursor), `-c/--columns` for a narrower table, `--json` for the API's page shape |
| `earmark prune-chunks` | Delete orphan chunk rows a re-chunk into fewer chunks left behind (CONTRACT §2.17; dry-run unless `--yes`) |
| `earmark prune-fn-calls` | Overwrite the duplicate `input`/`output` of cache-hit `fn_calls` rows with a small marker — the bodies stay on their `cached_from` row; never a source row, never a delete (CONTRACT §1.9 "Pruning cache-hit bodies"; dry-run unless `--yes`). `--older-than` (24h), `--batch` ids per transaction (5000), `VACUUM (ANALYZE)` every `--vacuum-every` rows (20000) and at the end, `--no-vacuum` |
| `earmark batch` | Two-phase pipeline coordinator that time-shares a GPU with other tenants |
| `earmark backfill-metadata` | Re-derive book metadata for existing jobs without re-transcribing |
| `earmark lexicon` | Book lexicon — per-book proper nouns and invented words, with spellings, for biasing the ASR (CONTRACT §2.21). `generate --book <dir\|asin>` asks the lexicon step's model (`AI_ROLES.lexicon` or `earmark models set lexicon`) using the book's catalogue record; dry run unless `--yes` (stores in `book_lexicons`); `--web-search`, `--max-terms`, `--endpoint`/`--model` for this run. `draft` needs no database: the book and the endpoint come from flags (the ASR bench's entry point). Both print the lexicon and `asr_terms`, the capped list (at most 150 strings) the ASR runner reads. Every call is paid |
| `earmark version` | Version, commit, build time |

Run `earmark <command> --help` for the full flag list.

`decide` (incl. `revert`), `scan` and `eval` record each run in the `step_runs` table
while it runs — wherever it was started (`kubectl exec`, the backfill CronJob). The
Pipeline and Models pages show them in a **Running now** panel (step, mode, model, recipe,
a done/total bar, counts, elapsed, ETA, the current phase — e.g. "page 25: asking
jev-1.13.0"); a run whose heartbeat stopped for over 2 minutes (a killed exec) shows as
**stale**. Below it, the last 10 runs with their outcome, counts, cost and duration.
Agents read the same via `GET /api/v1/runs`. Recording never fails the step. See
CONTRACT §1.10.

The Models page ends with a **Track record**: per model alias, the judge passes it ran
(all, complete, partial/failed, legacy) and what it decided (apply, hold, reject,
duplicate — each finding once, at its latest decision that has not been undone, requeue-archived findings left out — and
how many decisions were undone), read from `judge_passes` and `finding_events` and
refreshed every minute. It says what each model did; precision against labels is
`earmark models report`. See CONTRACT §2.14 "Models page".

## Using it from an MCP client

Point your client at the server over stdio:

```json
{
  "mcpServers": {
    "earmark": {
      "command": "/usr/local/bin/earmark",
      "args": ["mcp"],
      "env": { "DATABASE_URL": "postgres://earmark:…@localhost:5432/earmark" }
    }
  }
}
```

Or run it over HTTP (`MCP_TRANSPORT=http earmark mcp`) and connect to
`http://<host>:8081/mcp`.

It exposes eleven tools — nine read-only, and two that write, which together form the human
gate on proposed transcript corrections:

| Tool | Purpose |
|------|---------|
| `list_books` | Library inventory: author, title, series, track progress, duration, word count |
| `show_library` | Show the library to the user, by series, in an MCP App |
| `semantic_search_audiobooks` | Vector-similarity search; hits carry a cosine similarity score |
| `text_search_audiobooks` | Trigram literal/keyword search |
| `show_passages` | Show search hits to the user, grouped by book, in an [MCP App](docs/CONTRACT.md#222-mcp-apps) |
| `show_transcript` | Open a transcript at a passage for the user to read on from, in an MCP App |
| `get_transcript` | Read a track's full transcript (paginated): the corrected text when it has reviewed corrections (chunks, no word timestamps), else timestamped ASR segments |
| `get_chunk_context` | Expand the chunks surrounding a search hit |
| `list_transcript_corrections` | Worklist of proposed/decided transcript corrections |
| `decide_transcript_correction` | **Writes.** Accept, reject, revert, or reconsider a correction |
| `create_transcript_correction` | **Writes.** Record a correction no model proposed |

Corrections never edit the ASR transcript, which is immutable. They are stored as a
replayable overlay and reapplied onto regenerated chunk text, so every decision is
reversible. Full parameter documentation is in
[`docs/API_REFERENCE.md`](docs/API_REFERENCE.md) and
[`internal/mcp/README.md`](internal/mcp/README.md).

## HTTP endpoints

`earmark mcp` with `MCP_TRANSPORT=http` serves everything on `MCP_HTTP_ADDR` (`:8081`):

| Path | What it is |
|------|-----------|
| `/mcp` | MCP streamable-HTTP endpoint |
| `/` | htmx status dashboard — pipeline, library, per-book/track, models, findings |
| `/api/v1/status` | JSON pipeline status (read-only, unauthenticated) |
| `/api/v1/runs` | JSON step runs — what `decide`/`scan`/`eval` is running now (progress, phase, stale) and the recent outcomes (read-only, unauthenticated) |
| `/api/v1/audit/{source}` | JSON audit trail as stored — `finding_events`, `judge_passes`, `fn_calls`, `step_runs`, `pipeline_events`; `after`/`limit` paging (oldest first) or `order=desc`/`before` (newest first) and equality filters per source; no prompt/reply bodies, error text, command lines or library paths (read-only, unauthenticated, 3 concurrent reads then `429`) |
| `/api/v1/books/lexicon` | A book's current lexicon (`GET ?book_dir=…` or `?asin=…`: the terms and `asr_terms` without a token, the full row with the control token; an ambiguous ASIN is `409`); `POST` generates one (control token; a paid, synchronous model call, one at a time) |
| `/api/v1/pipeline/pause`, `/api/v1/pipeline/run` | Pause/resume and run-N-then-pause. `PUT`/`POST`/`DELETE` require `Authorization: Bearer $CONTROL_API_TOKEN` and fail closed with `503` when it is unset |
| `/api/v1/openapi.yaml` | OpenAPI 3.1 contract for the JSON control API, embedded in the binary (read-only, unauthenticated) |
| `/healthz`, `/health` | Liveness |
| `/metrics` | Prometheus metrics — the pipeline gauges/counters plus the OpenTelemetry instruments (`earmark_build_info`, `earmark_recipe_info`, `earmark_stale_items`, `earmark_model_calls_total`, `earmark_step_run_active`, `earmark_step_run_progress_ratio`, `earmark_step_run_items_total`, …), CONTRACT §2.16 |

`earmark monitor` serves its own `/healthz` and `/metrics` on `INGEST_HTTP_ADDR` (`:8082`).

## Configuration

Configuration is entirely environment-driven; an optional `.env` file is loaded at startup.
[`.env.example`](.env.example) documents every variable, and
[`docs/CONTRACT.md`](docs/CONTRACT.md) §2.4 is the authoritative list of names and defaults.

The ones you are most likely to set:

| Variable | Default | Notes |
|----------|---------|-------|
| `DATABASE_URL` | — | **Required.** PostgreSQL DSN |
| `BOOKS_DIR` | `/books` | Library root the monitor walks; mounted read-only in production |
| `SCAN_INTERVAL` | `1h` | How often to re-walk `BOOKS_DIR`. fsnotify misses writes made by another NFS client, so this walk is what actually finds new books. `0` disables it |
| `CHUNK_SIZE` | `512` | Target tokens per chunk |
| `AI_ENDPOINTS` | — | JSON array of OpenAI-compatible endpoints: `{id, type: embeddings\|chat\|systemone, backend, baseURL, model, apiKeyEnv?}`. `apiKeyEnv` names the env var holding a bearer token for an authenticated gateway such as LiteLLM (the token itself never goes in this JSON). When set, `AI_ROLES` is required and the `EMBEDDINGS_*` vars are ignored. A malformed value is fatal |
| `AI_ROLES` | — | JSON mapping roles to endpoint ids: `{"embeddings": "…", "eval": "…", "decide": "…", "scan": "…", "lexicon": "…"}`. `embeddings` is required whenever `AI_ENDPOINTS` is set; `decide`/`scan` are optional and must name a `systemone` (TypeSafe System One) endpoint pinned to a model version; `lexicon` is optional and must name a `chat` endpoint (the book lexicon step, CONTRACT §2.21) |
| `MODELS_FILE` | — | Path to the model registry YAML: per pipeline step, the model expected to answer, its revision pin and prompt version. Stamped into the provenance recipe of every finding and chunk (CONTRACT §1.9, §2.18). A malformed file is fatal |
| `EMBEDDINGS_BASE_URL` | `http://ollama:11434/v1` | **Deprecated** — synthesized into a `_legacy` endpoint when `AI_ENDPOINTS` is unset |
| `EMBEDDINGS_MODEL` | `nomic-embed-text` | **Deprecated.** 768-dimension vectors |
| `MCP_HTTP_ADDR` | `:8081` | Bind address for the HTTP transport and dashboard |
| `INGEST_HTTP_ADDR` | `:8082` | Bind address for the ingest pod's health/metrics listener |
| `METADATA_PROVIDER` | `path` | `path`, `abs` (Audiobookshelf — needs `ABS_URL` + `ABS_TOKEN`), or `chain:abs,path` |
| `LIBRARY_COLLECTIONS` | — | JSON describing each library root's directory layout, so author/title labels come from config rather than a hardcoded path shape |
| `ASR_SERVERS` | — | JSON describing the transcription hosts, for the Models page. Read-only — it does not route work |
| `EVAL_IN_PIPELINE` | `false` | Run the eval judge inline before embedding. Leave `false` to keep embedding independent of the judge and run `earmark eval --backfill-unevaluated --write` as its own pass |
| `EVAL_REASONING_EFFORT` / `EVAL_CHAT_TEMPLATE_KWARGS` | `auto` | Deployment-wide thinking fields sent to the judge: on for local models, omitted when the model id contains `anthropic/`, `openrouter/` or `openai/` (a LiteLLM alias that hides the provider needs `omit`); `omit` or an explicit value overrides. Per model, the propose model setting's `reasoning_effort` / `chat_template_kwargs` params outrank them (`earmark models set propose --param reasoning_effort=low`, CONTRACT §2.15) |
| `CONTROL_API_TOKEN` | — | Bearer token for the mutating control API; unset means those endpoints fail closed |
| `MCP_JWT_ISSUER`, `MCP_JWT_AUDIENCES`, `MCP_JWT_JWKS_URL` | — | Check the signed-in person's token (`X-JWT-Assertion`) on an MCP write and record who it was. All three or none (CONTRACT §2.2.3) |
| `MCP_GATEWAY_TOKEN` | — | Token an MCP gateway presents to vouch for an agent's name (`X-Agw-Agent`) on a write |
| `LOG_FORMAT` | `pretty` | `pretty` or `json`. JSON records logged inside an OpenTelemetry span carry `trace_id`/`span_id` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | — | OTLP collector for traces (judge `gen_ai.*` spans) and pushed metrics. Unset → no OTLP at all. OTLP/HTTP (`http/protobuf`) only — use the collector's HTTP port (Alloy `:4318`). Standard `OTEL_*` vars only: `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_METRICS_EXPORTER`, `OTEL_TRACES_EXPORTER`, `OTEL_SDK_DISABLED` (CONTRACT §2.16). In the Helm chart, set them per workload via `mcp.extraEnv`, `ingest.extraEnv` and `evalBackfill.extraEnv` |

## Deployment

Releases publish a container image to `ghcr.io/jedwards1230/earmark` and a Helm chart to
`oci://ghcr.io/jedwards1230/charts/earmark`. The chart source is in
[`deploy/helm/earmark/`](deploy/helm/earmark).

```bash
helm install earmark oci://ghcr.io/jedwards1230/charts/earmark
```

It renders two Deployments — **ingest** (monitor + worker) and **mcp** (server) — and a
Service, plus a CloudNativePG PostgreSQL cluster `<release>-pg` (`cnpg.enabled`, on by
default). The Ingress (`ingress.enabled`) and Prometheus `PodMonitor` (`podMonitor.enabled`)
are opt-in, and so is a `<release>-eval-backfill` CronJob (`evalBackfill.enabled`) that runs
`earmark eval --backfill-unevaluated --write --limit N` on a schedule — the judging pass for
decoupled mode (`config.evalInPipeline: false`) — and a `<release>-batch` CronJob
(`batch.enabled`, off by default) that runs the `earmark batch` GPU time-sharing coordinator on
a schedule (`concurrencyPolicy: Forbid` plus an advisory lock, so a second run exits 0
untouched). Both reuse the Deployments' image, env
(`AI_ENDPOINTS`/`AI_ROLES`, the gateway key), security contexts and node placement.

The chart creates no Secrets. The database DSN comes from an existing Secret
(`databaseSecret.name`, default `<release>-pg-credentials`; with `cnpg.enabled` it is also the
CNPG bootstrap Secret, so it must be `kubernetes.io/basic-auth` with `username`/`password` plus
the `DATABASE_URL` key), and each optional token (`secrets.*.existingSecret`) turns its feature
on only when set. Create those Secrets however you like, or ship an ExternalSecret or other
secrets-manager resource with the release through `extraObjects`. The books directory is
expected as an existing read-only PVC named by `booksPvcName` (default `<release>-books`).
[`values.yaml`](deploy/helm/earmark/values.yaml) documents every key inline.

The ASR runner is **not** deployed by this chart — it runs natively on a GPU host.

## Documentation

- [`docs/CONTRACT.md`](docs/CONTRACT.md) — authoritative schema, env vars, and deployment interface
- [`docs/ARCHITECTURE_OVERVIEW.md`](docs/ARCHITECTURE_OVERVIEW.md) — components and data flow
- [`docs/API_REFERENCE.md`](docs/API_REFERENCE.md) — MCP tools and the JSON control API
- [`docs/DATABASE_SCHEMA.md`](docs/DATABASE_SCHEMA.md) — tables and indexes
- [`docs/STARTUP_PROCESS.md`](docs/STARTUP_PROCESS.md) — what each process does at boot
- [`docs/MAKEFILE_GUIDE.md`](docs/MAKEFILE_GUIDE.md) — the make targets
- [`docs/design/`](docs/design) — design notes for the ASR backend interface and the eval layer
- [`runner/README.md`](runner/README.md) — the Python ASR runner

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for prerequisites, build/test/lint commands,
branching conventions, and the PR and release flow.

## License

[MIT](LICENSE)
