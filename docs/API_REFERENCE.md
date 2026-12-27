# API Reference

earmark exposes two interfaces: an **MCP server** for AI assistants and a **JSON control API** for scripts/agents. There is no legacy `GET /search` HTTP endpoint — search is MCP-only.

---

## MCP Server

**Transport**: `streamable-http` (production) or `stdio` (local testing).
**Base URL**: `:8081/mcp` (in-cluster: `http://<release>.<namespace>:8081/mcp`) — point any MCP client or gateway at it.

The tools below are **read-only** (the correction-review tools that write are in CONTRACT §2.17). The search tools default to the whole library; pass `book` to scope to a single title.

### Chunks vs segments

Two granularities of the same text:
- **chunk** — embedding/search unit (~hundreds per book; tens of consecutive ASR segments grouped together). Used by search tools and `get_chunk_context`.
- **segment** — single ASR timestamp unit (thousands per book). Returned by `get_transcript` for a track with no corrections (or with `includeWordTimestamps=true`); a corrected track is returned as chunks.

### Tool: `list_books`

Library inventory. Per book: author, title, series membership, track progress (done/total), total duration, word count, embedded-chunk count. Ordered transcribed-first (fully done → partial → fully pending). Leads with a one-line whole-library summary.

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `author` | string | — | Substring filter |
| `series` | string | — | Case-insensitive substring on `book_metadata.series` — `Dune` matches both `Dune #2` and `The Dune Sequence #13`. Books with no series metadata are excluded |
| `format` | `flat`\|`tree`\|`series` | `flat` | `flat` omits each book's `dir:` line; `tree` groups by author and keeps `dir:`; `series` groups by series name, ordered by sequence, with a trailing **No series** group |
| `limit` | integer | 50 | — |
| `offset` | integer | 0 | — |

Each structured book carries `series[]` — `{ name, sequence? }` entries — omitted entirely when the book has no series metadata. `format` changes only the text grouping; `books[]` is the same flat page in all three. The whole-library summary line is scoped by `author` only, not by `series`.

### Series on results

`book_metadata.series` (CONTRACT §1.6) stores a comma-joined list of `Name #Sequence` entries because a book can belong to several series (`"Dune #2, The Dune Sequence #13"`). Every `list_books` entry and every search / `get_chunk_context` result row exposes it parsed:

```json
"series": [
  { "name": "Dune", "sequence": "2" },
  { "name": "The Dune Sequence", "sequence": "13" }
]
```

`sequence` is a **string**, not a number — novellas are commonly `#1.5` and non-numeric positions exist, so a numeric type would truncate or reject real values. `sequence` is absent when the membership declares no position, and the whole `series` key is **omitted** for books with no series metadata. This is an **additive** response-shape change: no existing field changed.

### Tool: `show_library`

Shows the user their library by series, in the **library** app on hosts that support [MCP Apps](CONTRACT.md#222-mcp-apps) and as a text list elsewhere. To look up a title, use `list_books`, which shows nothing.

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `author` | string | — | Case-insensitive substring filter, as in `list_books` |
| `series` | string | — | Case-insensitive substring filter, as in `list_books` |
| `limit` | integer | 100 | Books per page, at most 500; the app reads the whole library itself, page by page |
| `offset` | integer | 0 | Pagination offset |

Structured output: `total`, `offset` and `books[]`, each with `title` (no catalogue id), `author`, `ref` (pass it as another tool's `book`), `series[]`, `seconds` (what is transcribed so far), `files`, `done` and `failed`.

### Tool: `semantic_search_audiobooks`

Vector-similarity (meaning) search. Hits show a real cosine `similarity: NN%`. Each structured hit carries the book's `series[]` (see [Series on results](#series-on-results)).

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `query` | string | **required** | Natural-language query |
| `book` | string | — | Scope to one title (ASIN-aware resolution; see below) |
| `threshold` | float | 0.3 | Cosine similarity floor (0.0–1.0) |
| `limit` | integer | 10 | Max hits |
| `snippet` | integer | — | Max chars of quoted text **and** of `structuredContent.results[].content`; floored to 80, capped at 4000. Omit for full chunk text |

Unscoped: HNSW index. Scoped (`book` set): exact distance scan within the book's chunks (recall-perfect, no filtered-ANN loss).

### Tool: `text_search_audiobooks`

Trigram literal/keyword search. Hits are labelled **"ranked by trigram match"** — no similarity percentage (a similarity % would mislead on a literal match). Each structured hit carries the book's `series[]` (see [Series on results](#series-on-results)).

Matching ignores case, punctuation and apostrophes on both sides: a chunk matches when it is trigram-similar to the query or contains it once both are folded (`blood as I was saying` finds `blood, as I was saying.`, `OBrien` finds `O’Brien`, `time turner` finds `Time-Turner`). Letters and digits are Unicode's on any cluster locale (`ZOË` finds `zoë`). A query of punctuation only matches nothing; `%`, `_` and `\` are punctuation like any other, so they separate words (`bl__d` finds `bl-d`) and are never wildcards. The hit text is returned as stored. CONTRACT §2.2.1.

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `query` | string | **required** | Keyword or phrase |
| `book` | string | — | Scope to one title |
| `limit` | integer | 10 | Max hits |
| `snippet` | integer | — | Returns an excerpt centred on the match (found the same folded way), in the text output **and** in `structuredContent.results[].content` |

### Tool: `show_passages`

Shows the user passages grouped by book, in the **passages** app on hosts that support [MCP Apps](CONTRACT.md#222-mcp-apps) and as a short text list elsewhere. For one final query, not for exploring: use the two search tools for that.

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `query` | string | **required** | What to look for |
| `by` | `meaning`\|`words` | `meaning` | Semantic search, or an exact phrase or name |
| `book` | string | — | Scope to one title |
| `limit` | integer | 10 | Max passages, at most 20 |

Structured output: `books[]` (best hit first), each with `title`, `author` and `passages[]` in story order: `chunkID`, `text`, `place` ("Letter 2 at 20:15"), `position` (0–1 through the book, omitted while its length isn't known), `similarity` (`by=meaning` only) and `preview` (`by=words`: an excerpt around the match).

### Tool: `show_transcript`

Opens a transcript for the user to read on from, in the **reader** app on hosts that support [MCP Apps](CONTRACT.md#222-mcp-apps) and as text elsewhere. To read text without showing it, use `get_transcript` or `get_chunk_context`.

Say where to open it with one of these:

| Parameter | Type | Notes |
|-----------|------|-------|
| `find` | string | Exact words from the text; case, punctuation and apostrophes don't count. They are highlighted |
| `chunkID` | string | A search hit or passage; add `find` to highlight words in it |
| `book` | string | Alone: the book's start. With `find`: look only in this book |
| `after`, `before` | string | A chunk ID: the next two chunks in that direction, across audio files. The app pages with these |

Structured output: `chunks[]` (`chunkID`, `text`, `place`, `section`), `openAt`, and `before` / `after`, each with `more` and a `note` when the text ends there.

### Tool: `get_transcript`

Full transcript for a track, paginated (`raw_text` can be 600 k+ chars). Multi-track book → returns a track chooser first.

When the track has reviewed corrections it serves the **corrected** text — the same text search returns, with each correction carrying the capitals of the words it replaced when it was written in lowercase (CONTRACT §2.17 "Capitalisation") — as **chunks** (`corrected: true`, `unit: "chunk"`, each chunk with its start/end time, no word timestamps). Otherwise it serves the raw ASR **segments** (`corrected: false`, `unit: "segment"`). `includeWordTimestamps=true` always returns the ASR segments with per-word times, and says in `note` when corrections exist. See CONTRACT §2.2.1.

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `book` | string | one required | Book title or ASIN |
| `trackID` | string | one required | Track UUID (from chooser or search hit) |
| `offset` | integer | 0 | Offset in the response's `unit` |
| `limit` | integer | 50 | Segments per page; chunks per page when corrected (default 10, max 25) |
| `includeWordTimestamps` | boolean | false | ASR segments with per-word times (uncorrected) |

### Tool: `get_chunk_context`

Surrounding chunks around a chunk. `chunkID` is the **UUID** in a search hit's `ID` field. Rows carry the same per-book metadata as a search hit, including `series[]` (see [Series on results](#series-on-results)).

| Parameter | Type | Default | Notes |
|-----------|------|---------|-------|
| `chunkID` | string | **required** | UUID from a search hit |
| `contextWindow` | integer | 1 | Chunks on each side; clamped to 0–50 |

### `book` parameter resolution (search tools, `show_passages`, `show_transcript` + `get_transcript`)

- A **bracketed catalogue id** (`[B0…]` or `[<digits>]`) is matched against each book's ASIN exactly.
- Otherwise: substring match against title + author with any bracketed ASIN stripped — so `book="1984"` finds the Orwell title without matching books whose ASIN contains `1984`.

Zero or multiple matches return a helpful error listing the candidates.

### Chapter label suppression

Chapter mapping is filled in by a future ABS-integration PR. Until then the formatter suppresses the `Chapter N:` label entirely when there is no real chapter data (index 0 and empty title) — no misleading `Chapter 0:` prefix is emitted.

---

## Control API (`/api/v1`)

JSON endpoints on the same `:8081` port as the MCP server. Read endpoints are always open; mutating endpoints require `Authorization: Bearer <CONTROL_API_TOKEN>` (fails closed with `503` when the token is unset). The ASR runner API under `/api/v1/asr/*` is a separate surface with its own token — see below.

| Method | Path | Auth | Body | Response |
|--------|------|------|------|----------|
| `GET` | `/api/v1/status` | none | — | `200` queue/runner snapshot (incl. `runs`, the same body as `/api/v1/runs`, and `runnerReports[]`: one summary per self-reporting ASR runner — `runner, version, host, pid, startedAt, reportedAt, ageSeconds, gpu, lastError, logTailCount, appliesLexicons`; `null` when unreadable; and `lexicons`: `{enabled, runnerAppliesLexicons, books, withLexicon, noLexicon, redoBooks, redoTranscripts, notAppliedBooks, failedBooks}` — book lexicon coverage, always present, `enabled:false` when the lexicon step is off, counts `null` when unreadable; a book missing its lexicon on some transcripts is a redo only while a runner that applies lexicons reported in the last 7 days (`runnerAppliesLexicons`), else `notAppliedBooks`; CONTRACT §2.21 "Coverage") |
| `GET` | `/api/v1/runs[?recent=N]` | none | — | `200 {"active":[…],"recent":[…],"staleAfterSeconds":120}` — ad-hoc decide/scan/eval runs: progress (`done`/`total`/`progress`), `etaSeconds`, `counters`, `costUsd`, the current phase (`message`), and `status` `running`·`stale`·`done`·`failed`·`cancelled` (CONTRACT §1.10). A decide run's `counters` hold two duplicate counts in different units, so never add them: `duplicate` = findings of the run's own list classified duplicate (an outcome, part of `done`); `duplicates` = rows `--yes` wrote as duplicates, group members outside the page included (not part of `done`) |
| `GET` | `/api/v1/audit/{source}[?after=ID \| order=desc[&before=ID]][&limit=N][&<filter>=V]` | none | — | `200 {"source":"…","rows":[…],"next":ID\|null}` — the audit trail as stored; `source` ∈ `finding_events`·`judge_passes`·`fn_calls`·`step_runs`·`pipeline_events`; rows by `id` ascending after `after` (default 0), or with `order=desc` newest first below `before` (default: from the newest row; `before` and `after` do not mix); `limit` 1–500 (default 100); `next` = last row's `id` — the lowest of a descending page, to pass back as `before` — and `null` when empty; an allowlist of slim columns per source (no prompt/reply bodies, error text, command lines or library paths) and 3–4 equality filters each (e.g. `step_runs?status=running`, `fn_calls?recipe_id=…`); `404` unknown source, `400` malformed query string, bad/unknown/repeated/empty parameter or value, `order=desc` with `after`, or `before` without `order=desc`, `429` (`Retry-After: 1`) three audit reads already running, `503` query timeout (CONTRACT §2.12.2) |
| `GET` | `/api/v1/pipeline/pause` | none | — | `200 {"paused":bool,"runLimit":int\|null}` |
| `GET` | `/api/v1/runner/report[?runner=<id>]` | none | — | `200` the latest full self-report of an ASR runner (default: the most recently reported one) — the status summary fields plus `logTail[]` (`{at, level, logger, message}`, its last ≤ 50 WARNING+ log lines, redacted and capped by the runner); `404` none; `400` bad/unknown parameter; `503` no report store (demo). CONTRACT §1.12 |
| `PUT` | `/api/v1/pipeline/pause` | bearer | `{"paused":bool}` | `200` current state (`paused:false` also clears any run bound) |
| `POST` | `/api/v1/pipeline/run` | bearer | `{"limit":N}` (N≥1) | `202 {"paused":false,"runLimit":N}` |
| `DELETE` | `/api/v1/pipeline/run` | bearer | — | `200` clears the bounded run (`run_limit→NULL`) |
| `POST` | `/api/v1/runner/update` | bearer | `{"version":"<tag or 40-char SHA>"}` (empty clears) | `202` runner-update state — requests the runner self-update; wins over `RUNNER_FOLLOW_SERVER_VERSION` until cleared (CONTRACT §1.4, §2.12) |
| `GET` | `/api/v1/books/lexicon?book_dir=…\|asin=…` | none (control bearer optional) | — | `200` the book's current lexicon (newest stored; an ASIN resolves through `book_metadata` to its one directory). Open: `id, asin, term_count, terms[]` (`{term, kind, aliases, sounds_like, confidence, source}`), `asr_terms[]` (the cleaned list the ASR runner reads: at most 150 strings, terms and aliases counted alike, in rank order, deduplicated, never `sounds_like`), `created_at`. With the control token, the full row: also `stored, book_dir, recipe_id, provider, model_alias, model_resolved, web_search, prompt_version, prompt_sha256, dropped {terms, variants}, created_by`. `404` none / unknown ASIN; `409` ambiguous ASIN (the directories named only with the token); `401` a wrong token; `400` neither/both/unknown parameter; `503` no lexicon store (demo). CONTRACT §2.21 |
| `POST` | `/api/v1/books/lexicon` | bearer | `{"book_dir":…}` or `{"asin":…}`, optional `"dry_run":true`, `"web_search":bool`, `"hints":[…]` | Generates the book's term list through the lexicon step's model (`AI_ROLES.lexicon` / `earmark models set lexicon`) — a **paid, synchronous** call, one at a time — and stores it: `201` stored, `200` dry run (nothing stored); `404` unknown book, `409` ambiguous ASIN, `429` one already running, `502` provider failed / unusable or garbled reply (nothing stored; unless `dry_run` it is recorded as a `lexicon` pipeline event, counted in `/api/v1/status` `lexicons.failedBooks`), `503` token unset / no lexicon endpoint / invalid setting, `504` timeout. CONTRACT §2.21 |
| `GET` | `/api/v1/openapi.yaml` | none | — | `200` the OpenAPI 3.1 contract for this API (`application/yaml`), embedded in the binary |

**Single-job smoke test**:

```bash
curl -fsS -X POST https://<host>/api/v1/pipeline/run \
  -H "Authorization: Bearer $CONTROL_API_TOKEN" \
  -H 'Content-Type: application/json' -d '{"limit":1}'
```

### Pipeline pause/run semantics

| Operation | `paused` | `run_limit` |
|-----------|----------|-------------|
| pause | `true` | unchanged |
| resume (`PUT paused:false`) | `false` | `NULL` (clears any bound) |
| run N | `false` | `N` |
| clear run (`DELETE`) | unchanged | `NULL` |

The runner claims a new job only when `NOT paused AND (run_limit IS NULL OR run_limit > 0)`. Each successful claim decrements `run_limit` by 1 (in the same transaction). When `run_limit` reaches 0 the runner stops claiming without setting `paused`.

### ASR runner API (`/api/v1/asr/*`)

The ASR runner's job protocol, served over HTTP so the runner host needs no route to Postgres (CONTRACT §2.12.3). The runner talks only to this API; the `arbiter/resume` route is a compatibility no-op for the deployed gpu-arbiter gate. Every route — reads included — requires `Authorization: Bearer <RUNNER_API_TOKEN>`, a **separate** secret from `CONTROL_API_TOKEN` (each token is a `401` on the other's routes; the server refuses to start when both are set to the same value), and fails closed with `503` when it is unset. Bodies are one JSON value with unknown fields **ignored** (trailing content → `400`), capped at 64 KiB (64 MiB for complete) → `413`, and must arrive within 10 s (2 min for complete) → `408`; `{id}` must be a UUID and `runner` (1–200 chars) is required on every job call → `400`. A write Postgres rejects for the request's own data (SQLSTATE class 22/23, e.g. a NUL byte in `rawText`) → `422`, nothing written. Clients key on status codes: `400`/`413`/`422` are permanent, every other non-2xx (`3xx` included; outside a route's documented outcomes) is transient. Responses are additive-only within `apiVersion` 1 — clients ignore unknown fields.

| Method | Path | Body | Result |
|--------|------|------|--------|
| `GET` | `/api/v1/asr/info` | — | `200 {"apiVersion":1,"serverVersion","schemaVersion","features":[…]}` |
| `GET` | `/api/v1/asr/control` | — | `200` `runner_control` + `pendingWork`, `gpuParked`, `heartbeatAgeSeconds`, `runnerVersion` |
| `POST` | `/api/v1/asr/heartbeat` | `{"version"}` + optional self-report (`runner, host, pid, startedAt, gpu, lastError, logTail, appliesLexicons`) | `204` liveness (+ version) stamp; the self-report is stored best-effort and never fails the heartbeat (CONTRACT §1.12) |
| `PUT` | `/api/v1/asr/gpu-parked` | `{"parked":bool}` | `204` |
| `PUT` | `/api/v1/asr/update-state` | `{"state":"updating"\|"success"\|"failed","error","version"?}` | `204`; other states `400`. With `version` the write applies only while it is still the desired version (else a no-op, still `204`) |
| `POST` | `/api/v1/asr/claim` | `{"runner"}` | `200 {"job":{…,"biasTerms","lexicon":{"id","asrTerms"}\|null}\|null,"reason":"claimed"\|"paused"\|"run_limit"\|"empty","resumed":bool}` — the gated claim; a job still claimed by this runner (a lost response) comes back `resumed:true` without spending `run_limit` again. `lexicon` is the book's current lexicon (CONTRACT §2.21), best-effort |
| `GET` | `/api/v1/asr/jobs/{id}` | — | `200 {"id","status"}`; `404` |
| `POST` | `/api/v1/asr/jobs/{id}/heartbeat` | `{"runner"}` | `204`; `409` claim lost |
| `POST` | `/api/v1/asr/jobs/{id}/complete` | transcript + `metrics` + optional `lexiconId` | `200 {"status":"done","alreadyDone","metricsWritten"}` (`alreadyDone` only for the runner that finished it; U+0000 dropped from text and JSON strings; `lexiconId` — the claim's lexicon, sent only when the runner boosted with it — is stored in `transcripts.lexicon_id` when it is one of the book's lexicons (any version), else NULL and logged, never rejected); `409` claim lost; `422` data rejected |
| `POST` | `/api/v1/asr/jobs/{id}/release` | `{"runner"}` | `200 {"released":bool}` (attempt refunded) |
| `POST` | `/api/v1/asr/jobs/{id}/release-transient` | `{"runner","error"}` | `200 {"status":"pending"\|"failed"\|null}` |
| `POST` | `/api/v1/asr/jobs/{id}/fail` | `{"runner","error"}` | `200 {"failed":bool}` |
| `POST` | `/api/v1/asr/arbiter/resume` | `{}` | `200 {"rowMissing":false,"yieldCleared":false,"legacyReleased":false}` — always; compatibility no-op, touches no state |

```bash
curl -fsS https://<host>/api/v1/asr/info -H "Authorization: Bearer $RUNNER_API_TOKEN"
```

---

## Dashboard

The MCP HTTP transport also serves an unauthenticated htmx dashboard (expose it on a trusted network only). **Home (`/`) is the Library page.** The **Pipeline ops page** (`/pipeline`) hosts the auto-refreshing `/status/data` fragment (every 3 s) — counts, pipeline state, a **read-only phase badge**, and token-gated **pause + run-budget** controls — with the **Failed jobs view folded in** (the standalone `/failed` page is removed; `/failed/data` is kept). A compact read-only phase + paused badge also appears in the topbar on every page, linking to `/pipeline`. See CONTRACT §2.12.1 for the full page-route inventory.

The dashboard **reads** `runner_control.phase` but never writes it — the `earmark batch` coordinator owns phase transitions (CONTRACT §1.4). Only `paused`/`run_limit` are dashboard-writable, via the htmx actions guarded by the `HX-Request` header; the pause + run-budget actions (`/actions/pause`, `/actions/resume`, `/actions/run?n=N`, `/actions/run-clear`) additionally fail closed (render disabled) when `CONTROL_API_TOKEN` is unset. Requeue buttons (`/actions/requeue?id=…`, `/actions/retry-failed`) stay htmx-only.

The **Library** list (`/library`, `/library/data`) supports a **sort** control — `recent` (default, transcribed-first), `title`, `progress`, `findings` — and a **⚑ has-findings** filter (`?findings=1`), both applied all-in-Go over the full filtered set so they span the whole library, not just one page.

The **`/findings`** page (read-only eval layer, CONTRACT §2.15) and the per-book **`/book`** detail section both render the **individual finding rows** — confidence, issue type, `original → suggested correction`, and where — sorted by confidence DESC, in addition to the per-book roll-up. Each finding's **Where** cell deep-links to the transcript at the suspected point (`/track?id=…&t=<startSec>`; the reader preloads through that segment, highlights it, and scrolls to it), falling back to a plain label when the finding has no job id. The Book page also exposes the scoped clear (`POST /actions/findings-clear?dir=…`, token-gated) which re-renders the Book fragment, and a `⚑ N` per-track flag column linking into the book's findings section. All read-only/advisory — no transcript is ever modified.

The **`/book`** page leads with a **pipeline panel** of three honest elements derived from the book's tracks (and its findings): a **Transcribe** progress bar (done/total tracks), an **Embed** progress bar (of the done tracks, how many are embedded — `run_metrics.embed_chunk_count` set; em-dash when no track is done), and a **Judge** status (`⚑ N findings` or `no findings yet`). Judge is a status/count, **not** a progress bar — the schema records no "evaluated" marker, so a judged-clean book can't be distinguished from a never-judged one and a percentage would be misleading. The **`/library`** list carries a matching `⚑ N` **Findings** column, computed from a single whole-library findings-count aggregate (no per-row N+1), with each populated cell linking to that book's `#book-findings` section.

**Demo mode** (no database required):

```bash
go run . mcp --demo     # http://localhost:8081/
DEMO_SCENARIO=stale go run . mcp --demo
```

`DEMO_SCENARIO` values: `active` (default), `empty`, `stale`, `failed`.

---

## Error Responses

All API endpoints return JSON on error:

```json
{"error": "message", "details": "optional additional context"}
```

| Code | Meaning |
|------|---------|
| 400 | Bad request / missing parameter |
| 401 | Missing or wrong bearer token (`WWW-Authenticate: Bearer`) |
| 408 | ASR runner API: body not received within its read deadline (10 s; 2 min for complete) — transient, retry |
| 409 | ASR runner API: the job is no longer claimed by this runner / book lexicon (POST and GET): the ASIN matches several books |
| 429 | Audit: three reads already running / book lexicon: a generation is already running (`Retry-After`) |
| 502 | Book lexicon: the provider failed or its reply was unusable (nothing stored) |
| 504 | Book lexicon: the provider call timed out |
| 413 | ASR runner API: body over its cap (64 KiB; 64 MiB for complete) |
| 422 | ASR runner API: Postgres rejected the request's data (SQLSTATE class 22/23) — permanent, do not retry |
| 503 | `CONTROL_API_TOKEN` not set (mutating endpoints) / `RUNNER_API_TOKEN` not set (every `/api/v1/asr/*` route) |
| 500 | Internal / database error |
