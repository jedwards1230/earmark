# MCP Server

Streamable-HTTP MCP server for earmark. Serves 11 tools on `:8081/mcp` — 9
read-only plus 2 that write (the correction-review human gate, CONTRACT §2.17)
— plus an htmx dashboard. **Home (`/`) is the Library page**; the **Pipeline ops
page** (`/pipeline`) carries the auto-refreshing status fragment — counts,
pipeline state, a **read-only phase badge**, and token-gated **pause + run-budget**
controls — with the Failed jobs view folded in (the old standalone `/failed` page
is gone, but `/failed/data` is kept). A compact read-only phase + paused badge
shows in the topbar on every page, linking to `/pipeline`. See CONTRACT §2.12.1
for the full page-route inventory.

> The dashboard READS `runner_control.phase` but **never writes it** — the
> `earmark batch` coordinator owns phase transitions (CONTRACT §1.4). Only
> `paused`/`run_limit` are dashboard-writable. Controls fail closed (render
> disabled) when `CONTROL_API_TOKEN` is unset.

The Library list supports a **sort** control (`recent` — the default
transcribed-first order — / `title` / `progress` / `findings`) and a **⚑
has-findings** filter; both are applied all-in-Go over the full filtered set so
they span the whole library, not just one page.

The dashboard's `/findings` page and per-book `/book` section render individual
finding rows (read-only eval worklist, CONTRACT §2.15) — confidence, issue type,
`original → correction`, sorted highest-first. Each finding's **Where** cell deep
-links to the transcript at the suspected point (`/track?id=…&t=<startSec>`,
falling back to a plain label when the finding has no job id); the Book page also
offers a token-gated scoped clear (`/actions/findings-clear?dir=…`).

The Book page leads with a **pipeline panel** of three honest elements: a
**Transcribe** progress bar (done/total tracks), an **Embed** progress bar (of the
done tracks, how many are embedded — `run_metrics.embed_chunk_count` set; em-dash
when no tracks are done), and a **Judge** status — `⚑ N findings` or `no findings
yet`. Judge is deliberately a status/count, **not** a progress bar: the schema
records no "evaluated" marker, so a judged-clean book is indistinguishable from a
never-judged one and a percentage would be a lie. The library list carries a
matching `⚑ N` **Findings** column (one whole-library aggregate, no N+1) linking
each book to its `#book-findings` section.

## Files

- `server.go` — server setup and tool registration
- `routes.go` — the JSON API route table (`apiRoutes`) with each route's auth kind
  (none / `CONTROL_API_TOKEN` / `RUNNER_API_TOKEN`); the single source of truth
  `TestOpenAPISync` checks `docs/openapi.yaml` against
- `api.go` — control API handlers and `requireToken` (bearer auth bound to one
  expected token, fail-closed)
- `identity.go` — who made an MCP write: a person's verified token or an agent
  name the gateway vouches for (CONTRACT §2.2.3)
- `asrapi.go` — the ASR runner API (`/api/v1/asr/*`, CONTRACT §2.12.3): the
  runner's claim / heartbeat / done / fail / release protocol over HTTP (plus
  gpu-arbiter's resume, a compatibility no-op), under `RUNNER_API_TOKEN`; answers `503` on a database
  without the runner capability (the demo) and `422` when Postgres rejects a
  write's own data (SQLSTATE class 22/23 — permanent, never a retried `500`)
- `lexicon.go` — the book lexicon API (`/api/v1/books/lexicon`, CONTRACT §2.21):
  `POST` generates a book's term list through `internal/lexicon` (one at a
  time, `429` otherwise) through the LiteLLM driver and stores it unless
  `dry_run`; `GET` reads the current one with its `asr_terms` (the cleaned,
  capped list the ASR reads) — the terms only without a token, the full row
  (`book_dir`, model, recipe, `dropped`) with the control token; an ASIN is
  resolved through `book_metadata` (`409` when ambiguous, as on the `POST`); `503` on a database without the lexicon capability (the
  demo). A stored-mode failure is recorded as a `lexicon` pipeline event, and
  `statusLexicons` is `GET /api/v1/status`'s `lexicons` coverage block, with
  the `runnerAppliesLexicons` redo gate and `notAppliedBooks` (the demo serves
  `demo_lexicon.go`'s fixture; `failed` shows the gate closed)
- `tools.go` — tool handlers (`ToolHandlers`, `DBInterface`)
- `types.go` — shared result formatters
- `passages.go` — `show_passages`: groups hits by book and places them on the
  book's own clock; `bookTitle` is the one title cleaner for the apps
- `reader.go` — `show_transcript`: chunks of one book to read on through, across
  its audio files
- `shelf.go` — `show_library`: pages of the library for the `library` app
- `apps.go` — the MCP Apps list, their `ui://earmark/<app>` resources and the
  `_meta` that links a tool to one (CONTRACT §2.2.2)
- `views/` — the built pages, embedded; the source is `views/` at the repo root
- `demo.go` — in-memory fixture for `--demo` mode; `demo_passages.go` is its
  public-domain search library, `demo_reading.go` the text to read on through
  and `demo_classics.go` the `classics` scenario's library
- `*_test.go` — test coverage

## Tools

There are **11 tools** — **9 read-only** and **2 write** (`decide_transcript_correction`,
`create_transcript_correction`; CONTRACT §2.17). The legacy `browse_audiobook_library`
tool has been removed — `list_books format=tree` covers that use case.

### `list_books`

Library inventory: per-book author, title, series membership, track progress
(done/total), duration, word count, and embedded-chunk count. Ordered
transcribed-first. Leads with a one-line library summary (`Library: T books — P
fully transcribed, Q with pending tracks.`).

| Param | Default | Notes |
|-------|---------|-------|
| `author` | — | substring filter |
| `series` | — | case-insensitive substring on `book_metadata.series` (`Dune` matches `Dune #2` **and** `The Dune Sequence #13`); excludes books with no series row |
| `format` | `flat` | `flat` (omits `dir:`), `tree` (groups by author, keeps `dir:`), or `series` (groups by series name, ordered by sequence, trailing **No series** group) |
| `limit` | 50 | |
| `offset` | 0 | |

Each structured book carries `series[]` — see [Series on results](#series-on-results).

### `show_library`

The library for a person, by series, opened in the `library` app. A tool of its
own because `list_books` is how a model resolves titles, often mid-task. The
first page is small, since the model reads it too; the app loads the rest.

| Param | Default | Notes |
|-------|---------|-------|
| `author`, `series` | — | the filters of `list_books` |
| `limit` | 100 | at most 500 |
| `offset` | 0 | |

### `semantic_search_audiobooks`

Vector-similarity search. Hits show a cosine `similarity: NN%`. Whole library by
default; `book` scopes to one title via ASIN-aware resolution.

| Param | Default | Notes |
|-------|---------|-------|
| `query` | required | |
| `book` | — | title/author substring or bracketed ASIN |
| `threshold` | 0.3 | cosine similarity floor (0–1) |
| `limit` | 10 | |
| `snippet` | 0 (full chunk) | max chars of the text output **and** `structuredContent.results[].content`; values below 80 raised to 80, above 4000 capped |

### `text_search_audiobooks`

Trigram/keyword search. Hits are labelled **"ranked by trigram match"** (no
similarity %). Case, punctuation and apostrophes are ignored when matching
(`blood as I was saying` finds `blood, as I was saying.`; migration 30's
`search_fold`). `snippet` centres the excerpt on the match.

| Param | Default | Notes |
|-------|---------|-------|
| `query` | required | |
| `book` | — | same resolution as semantic search |
| `limit` | 10 | |
| `snippet` | 0 (full chunk) | centres window on the match, in the text output **and** `structuredContent.results[].content` |

### `show_passages`

Search hits for a person, grouped by book, opened in the `passages` app. A tool
of its own because the search tools are called repeatedly while a model explores,
and an app on them would open every time. Word hits never carry a `similarity`:
the database reports a trigram rank (about 0.05 on an exact match) in that field.

| Param | Default | Notes |
|-------|---------|-------|
| `query` | required | |
| `by` | `meaning` | `meaning` (semantic, threshold 0.3) or `words` (trigram) |
| `book` | — | same resolution as semantic search |
| `limit` | 10 | at most 20 |

### `show_transcript`

A transcript for a person, opened in the `reader` app at a passage (`find` or
`chunkID`) or at a book's start (`book`). It pages by chunk, not by segment, so
what is read is the same corrected text the hit quoted, and `after` / `before`
carry on across the book's audio files (`db.EdgeChunkID`).

| Param | Notes |
|-------|-------|
| `find` | exact words; near misses of the trigram search are not opened |
| `chunkID` | a hit's ID; takes precedence over `book` |
| `book` | same resolution as semantic search |
| `after`, `before` | a chunk ID: two more chunks in that direction |

### `get_transcript`

Full transcript of a track, paginated (raw_text can be 600k+ chars).
Multi-track books return a track-chooser listing; pick a `trackID` to continue.

**Which text** (CONTRACT §2.2.1, §2.17). The structured payload's `corrected`
field always says:

- `corrected: true`, `unit: "chunk"` — the track has reviewed corrections, so it
  serves the **corrected** text search returns: `chunks[]` of
  `{chunkID, chunkIndex, start, end, text, corrected}`, paged by chunk, with
  **no word timestamps** (corrected word timing is a later task).
- `corrected: false`, `unit: "segment"` — no corrections: the ASR record as
  timestamped `segments[]`.

`includeWordTimestamps=true` always returns the ASR segments with `words[]`;
when the track has corrections, `note` says the text is UNCORRECTED.

| Param | Default | Notes |
|-------|---------|-------|
| `book` | — | one of `book` or `trackID` required |
| `trackID` | — | job UUID from the track-chooser |
| `offset` | 0 | offset in the response's `unit` (segments, or chunks when corrected) |
| `limit` | 50 | segments per page; chunks per page when corrected (default 10, max 25) |
| `includeWordTimestamps` | false | ASR segments with per-word times (uncorrected text) |

### `get_chunk_context`

Returns surrounding **chunks** around a search hit. `chunkID` is the UUID in a
search result's `ID` field.

| Param | Default | Notes |
|-------|---------|-------|
| `chunkID` | required | UUID from a search hit |
| `contextWindow` | 1 | chunks before/after (clamped 0–50); default → ~3 chunks |

### `list_transcript_corrections`

Read-only. The correction-review worklist (CONTRACT §2.17): each row is a
finding with the surrounding **pristine** chunk context, an anchor-resolution
status (does the correction still locate in the chunk's current text?), and
which actions are legal from its current state (`allowedActions`). Defaults to
the undecided (`proposed`) queue.

| Param | Default | Notes |
|-------|---------|-------|
| `state` | `proposed` | comma-separated patch states (`proposed`, `accepted`, `applied`, `rejected`, `reverted`, `stale`, `unanchorable`, `superseded`, `duplicate`), or `all`/`any` for every state. `superseded` = archived by a requeue (its transcript was replaced; `transcriptId` is empty) or a clear (`transcriptId` kept); `duplicate` = agrees with another finding, which carries the decision |
| `book` | — | resolved the same way the search tools resolve it; ignored when `path` is given |
| `path` | — | exact book directory or track file path; matches that path and anything beneath it |
| `id` | — | a single finding UUID — overrides the other filters in practice |
| `min_confidence` | 0 | drop findings below this judge self-score (0–1) |
| `limit` | 20 | capped at 200 |
| `offset` | 0 | paging |

### `decide_transcript_correction`

**Writes.** Accept, reject, revert, or reconsider one finding. Drives
`db.SetPatchState`, which validates the move against `patch.CanTransition`
before any SQL runs and guards the `UPDATE` on the expected current state
(compare-and-swap). Accept and revert flag the chunk `embedding_stale`
(re-embedded on the next rebuild pass); reject changes no text. Who decided is
taken from the request, not from an argument (CONTRACT §2.2.3).

| Param | Default | Notes |
|-------|---------|-------|
| `id` | required | the finding UUID (`id` field from `list_transcript_corrections`) |
| `action` | required | `accept` \| `reject` \| `revert` \| `reconsider` — legal actions depend on the current state (each row's `allowedActions`). An `unanchorable` finding has none: only `earmark reanchor` returns it to `proposed` |
| `expected_state` | — | optional compare-and-swap: the call fails if the finding has moved since you read it |

### `create_transcript_correction`

**Writes.** The direct-edit escape hatch — records a correction no model
proposed. Takes the identical verification path an accepted judge finding
takes (`patch.PlanDirectEdit`: non-empty correction, chunk-hash match,
unambiguous anchor, no overlap with the chunk's existing overlay) before it is
recorded as a new `transcript_findings` row at `patch_state='accepted'`,
`origin='human'`. Writes no transcript text — the chunk is flagged
`embedding_stale` so the next rebuild replays the correction and re-embeds it.
Attributed like a decision (CONTRACT §2.2.3).

| Param | Default | Notes |
|-------|---------|-------|
| `chunk_id` | required | chunk UUID — the `ID` field of a search result, or `chunkId` from `list_transcript_corrections` |
| `original_text` | required | the exact span to replace, copied VERBATIM from the chunk's original (uncorrected) text |
| `correction` | required | replacement text; must be non-empty — an empty correction would delete text silently |
| `occurrence` | — | 0-based index of which occurrence to correct, when the span repeats in the chunk |
| `offset` | — | rune-offset hint only; the stored anchor is always the position actually located, never the reported one |
| `issue_type` | `other` | the judge's closed vocabulary (`misheard_proper_noun`, `misheard_word`, `repeated_text`, `number_artifact`, `homophone`, `dropped_word`, `other`); unknown values coerce to `other` |
| `expected_chunk_sha256` | — | refuse the edit if the chunk changed since you read it (`chunkSha256`) |
| `dry_run` | `false` | verify the edit and return the preview WITHOUT recording it |

## Series on results

`book_metadata.series` (CONTRACT §1.6) stores a comma-joined list of
`Name #Sequence` entries — a book can be in several series, e.g.
`"Dune #2, The Dune Sequence #13"`. Every `list_books` book and every search /
`get_chunk_context` result row exposes it parsed by `metaprovider.ParseSeries`:

```json
"series": [
  { "name": "Dune", "sequence": "2" },
  { "name": "The Dune Sequence", "sequence": "13" }
]
```

`sequence` is a **string**, not a number: novellas are commonly `#1.5` and
non-numeric positions exist, so a numeric type would truncate or reject real
values. `sequence` is absent for a membership with no declared position, and the
whole `series` key is **omitted** for a book with no series metadata — an
**additive** response-shape change (no existing field changed). The per-book read
is folded into the existing `loadBookContext` query (`SELECT chapters, series …`),
cached per `book_dir`, so it adds no round-trips; `list_books` gets it from a
`LEFT JOIN book_metadata` outside the aggregate CTE.

## Transport

| Env var | Default | Values |
|---------|---------|--------|
| `MCP_TRANSPORT` | `stdio` | `stdio`, `http` |
| `MCP_HTTP_ADDR` | `:8081` | |

```bash
# stdio (default — Claude Desktop / local testing)
./earmark mcp

# HTTP (set MCP_TRANSPORT=http, e.g. in K8s)
MCP_TRANSPORT=http ./earmark mcp

# Demo mode — no database required
go run . mcp --demo
```

The HTTP transport is **stateless** (`StreamableHTTPOptions{Stateless: true}`):
no `Mcp-Session-Id`, POST only. That is what lets it serve protocol revision
`2026-07-28` and accept ContextForge's forwarded
`_meta["io.modelcontextprotocol/protocolVersion"]` at `2025-11-25`. A stateful
handler rejects both with `-32022` (CONTRACT §2.2). `http_protocol_test.go`
guards both flows.

## Testing

```bash
go test ./internal/mcp/...
```
