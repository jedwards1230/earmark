# Database Schema Reference

> **See CONTRACT.md §§1.1, 1.2, 1.4, 1.5, 1.6, 1.8, 1.9, 1.11, 1.12, 1.13, 2.15, 2.17, 2.20 and 3 for authoritative definitions.**
> This document summarises the current schema; CONTRACT.md wins on any discrepancy.

## Migrations

The schema is owned by [goose](https://github.com/pressly/goose) migrations
embedded from `internal/db/migrations/` and applied by every earmark process on
startup (`db.New`), serialized by an advisory lock (CONTRACT §1.8). The applied
version is in `goose_db_version`.

| Version | File | Adds |
|---|---|---|
| 1 | `00001_baseline.sql` | everything below as of v0.40.2 (the former inline `initialize()` DDL). On a database the old code built it is only *recorded*, never executed. |
| 2 | `00002_recipes.sql` | `recipes`; `recipe_id` on `transcripts`, `transcript_findings`, `transcript_chunks`; legacy backfill |
| 3 | `00003_stale_work.sql` | `current_recipes`; the `stale_work` view |
| 4 | `00004_unanchorable.sql` | `unanchorable` patch state; `unanchorable_reason`, `reanchored_at` on `transcript_findings` |
| 5 | `00005_requeue_archive.sql` | `superseded` patch state + `superseded_at`; `transcript_findings.transcript_id` nullable, FK to `transcripts(id) ON DELETE SET NULL`, CHECK `transcript_id IS NOT NULL OR patch_state = 'superseded'`; existing orphans archived as `superseded` first; `stale_work` skips superseded findings |
| 6 | `00006_asr_provenance_identity.sql` | runner-reported provenance on `transcripts` (`embedded_asin`, `asr_model_sha256`, `asr_runner_version`, `asr_params`) + partial index `transcripts_asr_unstamped_idx`; `book_metadata.asin_source` / `identity_status` |
| 7 | `00007_fn_calls.sql` | `fn_calls` (pure-function call log + cache); partial unique `fn_calls_cache_key_idx`, `fn_calls_recipe_id_idx` |
| 8 | `00008_finding_events.sql` | `finding_events` (append-only finding version history); transition triggers on `transcript_findings`; append-only guard; backfill of decided findings; `decide` arm of `stale_work` |
| 9 | `00009_chunk_scan.sql` | `chunk_scan` (per-chunk System One quality scan); unique `(transcript_id, chunk_index, chunk_text_sha256, recipe_id)`, `chunk_scan_recipe_id_idx`; `scan` arm of `stale_work` |
| 10 | `00010_step_runs.sql` | `step_runs` (live progress of ad-hoc decide/scan/eval runs); partial `step_runs_running_idx`, `step_runs_started_at_idx` |
| 11 | `00011_recipe_builds.sql` | `recipe_builds` (every build that registered a recipe), `recipe_builds_code_version_idx`, backfilled from `recipes`; comment on `recipes.code_version` (first build) |
| 12 | `00012_model_settings.sql` | `model_settings` (runtime per-step model overrides) and the append-only `model_setting_events` history + `model_setting_events_step_idx`; nothing backfilled |
| 13 | `00013_audit_lineage.sql` | `judge_passes` (per transcript × judge recipe; `legacy` rows backfilled) and `transcript_archive` (a requeue's replaced transcript); on `transcript_findings`: `judge_pass_id`, `fn_call_id`, `origin_transcript_id` (filled on insert, frozen), generated `correction_key`, `duplicate_of`, the `duplicate` patch state; `finding_events.anchor_offset` + the `transcript_findings_record_reanchor` trigger; transitions read `earmark.reason`; `stale_work` propose arm skips duplicates |
| 14 | `00014_finding_labels_scorecard.sql` | `finding_labels` (append-only quality labels; generated `correction_key` via `finding_correction_key()` and `target`); views `finding_label_current`, `recipe_scorecard`, `decide_scorecard`; Down refuses while labels exist unless `earmark.allow_data_loss = 'on'` |
| 15 | `00015_decide_duplicates.sql` | `finding_events.outcome` gains `duplicate` (CHECK: a duplicate decision names its representative); `finding_events.related_finding_id` (plain UUID, no FK) + partial index `finding_events_related_idx`. Locks `finding_events` only; the representative CHECK is `NOT VALID` so Up after an opted-in Down succeeds; Down takes the lock before its refusal check. Merges after 14 (jedwards1230/earmark#193) |
| 17 | `00017_asr_pilot.sql` | `pilot_transcripts` (second-ASR pilot output, written by the since-removed `runner/pilot.py`) and `finding_asr_votes`; see 23 |
| 22 | `00022_runner_reports.sql` | `runner_reports` (the latest ASR runner self-report per runner identity, written by the HTTP heartbeat) + `runner_reports_reported_at_idx`. New table only; Down drops it unguarded (the next heartbeat re-sends every row). No version 20 (goose allows gaps); merge order jedwards1230/earmark#242 → #243 (00021) → #244 (00022) → #245 (00023) |
| 23 | `00023_pilot_texts.sql` | `pilot_texts` (the pilot rows' id, track, model, revision, scope, raw text and created_at, copied verbatim); `finding_asr_votes.model_revision` (and `model_id`) set from each vote's pilot row, its foreign key moved to `pilot_texts`; `pilot_transcripts` dropped. Down recreates it empty and refuses while either table has rows unless `earmark.allow_data_loss = 'on'`. Follows 21 and 22 (jedwards1230/earmark#243, #244) |
| 25 | `00025_book_lexicons.sql` | `book_lexicons` (append-only per-book term lists for ASR biasing, with the sanitiser's `dropped_terms` / `dropped_variants`, CONTRACT §2.21) + `book_lexicons_book_dir_idx`, `book_lexicons_asin_idx`; widens the step CHECKs of `recipes`, `current_recipes`, `model_settings`, `model_setting_events` to admit `lexicon` (the four small tables locked ACCESS EXCLUSIVE up front, writers' order, then `pipeline_events`), and the `pipeline_events` stage CHECK to admit `lexicon` (failed generations) + partial `pipeline_events_lexicon_idx`. Down refuses while any lexicon data exists unless `earmark.allow_data_loss = 'on'` |
| 26 | `00026_lexicon_coverage.sql` | `transcripts.lexicon_id` (→ `book_lexicons`, ON DELETE SET NULL; NULL = transcribed without a lexicon); `transcript_archive.lexicon_id`. Catalogue-only, locks held for milliseconds. Down refuses while a lexicon id is set unless `earmark.allow_data_loss = 'on'` (CONTRACT §2.21 "Coverage") |
| 27 | `00027_transcripts_lexicon_coverage_idx.sql` | `transcripts_lexicon_coverage_idx (file_path COLLATE "C", lexicon_id)` for the coverage read, built under SHARE (reads continue) |
| 28 | `00028_runner_reports_applies_lexicons.sql` | `runner_reports.applies_lexicons` (BOOLEAN, nullable: the runner's self-reported "applies lexicons" capability, the gate of the coverage `redo` state, CONTRACT §2.21). Catalogue-only ADD COLUMN; Down drops it unguarded (the next heartbeat re-sends every row) |
| 30 | `00030_text_search_fold.sql` | `search_fold(TEXT)` (IMMUTABLE, under the ICU root collation: apostrophes deleted, lowercased, other non-alphanumeric runs → one space, trimmed) and the trigram expression index `transcript_chunks_text_fold_trgm_idx` on `search_fold(text)` for text search's folded substring match. Built under SHARE, no table rewrite (CONTRACT §1.8 has the cost); Down drops both |
| 31 | `00031_bench.sql` | `bench_queries` and `bench_runs`, the quality bench's database query sets and run history (§19). New tables only, no lock on any other; Down refuses while either has a row unless `earmark.allow_data_loss = 'on'` |

Versions not listed here (16, 18–21, 24, 29) are in CONTRACT §1.8's table.

New schema = a new numbered file. Never edit a shipped migration. Run the
Postgres proofs locally with:

```bash
docker run -d --name earmark-it -e POSTGRES_PASSWORD=pw -p 55432:5432 pgvector/pgvector:pg16
EARMARK_TEST_DATABASE_URL='postgres://postgres:pw@localhost:55432/postgres?sslmode=disable' \
  go test -race -run Integration ./internal/db/
```

## Extensions Required

```sql
CREATE EXTENSION IF NOT EXISTS vector;   -- pgvector
CREATE EXTENSION IF NOT EXISTS pg_trgm;  -- trigram full-text search
```

## Tables

### 1. `transcription_jobs` — Job Queue (CONTRACT §1.1)

Producer: Go monitor. Consumer: Python ASR runner on the GPU/ASR host.

```sql
CREATE TABLE transcription_jobs (
    id           UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    file_path    TEXT        NOT NULL,   -- relative to BOOKS_DIR, e.g. "Author/Book/01.m4b"
    checksum     TEXT        NOT NULL,   -- SHA-256 hex (dedup key)
    status       TEXT        NOT NULL DEFAULT 'pending'
                             CHECK (status IN ('pending', 'claimed', 'done', 'failed')),
    claimed_by   TEXT,                   -- runner identity string
    claimed_at   TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    error        TEXT,                   -- last error when status='failed'
    attempts     INTEGER     NOT NULL DEFAULT 0,

    CONSTRAINT transcription_jobs_checksum_unique   UNIQUE (checksum),
    CONSTRAINT transcription_jobs_file_path_unique  UNIQUE (file_path)   -- one job per file
);

CREATE INDEX transcription_jobs_status_idx    ON transcription_jobs (status, created_at);
CREATE INDEX transcription_jobs_file_path_idx ON transcription_jobs (file_path);

-- Auto-update updated_at on any row change
CREATE OR REPLACE FUNCTION transcription_jobs_set_updated_at()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN NEW.updated_at = now(); RETURN NEW; END;
$$;
CREATE TRIGGER transcription_jobs_updated_at
    BEFORE UPDATE ON transcription_jobs
    FOR EACH ROW EXECUTE FUNCTION transcription_jobs_set_updated_at();
```

Status lifecycle: `pending` → `claimed` → `done` | `failed`.
Stale `claimed` rows (silent > `STALE_JOB_TIMEOUT`) are reset to `pending` by the Go worker.

### 2. `transcripts` — Completed Transcripts (CONTRACT §1.2)

Written by the Python runner (atomically with the job status update).

```sql
CREATE TABLE transcripts (
    id               UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    job_id           UUID        NOT NULL REFERENCES transcription_jobs(id) ON DELETE CASCADE,
    file_path        TEXT        NOT NULL,
    checksum         TEXT        NOT NULL,
    language         TEXT        NOT NULL,   -- ISO 639-1, e.g. "en"
    duration_seconds FLOAT8      NOT NULL,   -- length of THIS track (see time bases below)
    speaker_count    INTEGER,               -- NULL when diarization disabled
    segments         JSONB       NOT NULL,  -- []Segment (see CONTRACT §1.2.1)
    raw_text         TEXT        NOT NULL,  -- full transcript, concatenated
    model_name       TEXT        NOT NULL,  -- ASR model id, e.g. "nvidia/parakeet-tdt-0.6b-v3"
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    recipe_id        TEXT REFERENCES recipes (recipe_id), -- asr recipe (§8); NULL = unstamped
    -- runner-reported (00006); NULL from a runner that predates it
    embedded_asin      TEXT,   -- ASIN tag read from the audio by ffprobe (validated)
    asr_model_sha256   TEXT,   -- sha256 of the .nemo file loaded
    asr_runner_version TEXT,   -- runner version tag
    asr_params         JSONB,  -- runner output-shaping settings
    lexicon_id         BIGINT REFERENCES book_lexicons (id) ON DELETE SET NULL,
                               -- 00026: the lexicon the ASR was biased with; NULL = none (CONTRACT §2.21 "Coverage");
                               -- the complete's lexiconId, kept when it is one of the book's lexicons

    CONSTRAINT transcripts_job_id_unique UNIQUE (job_id)
);

CREATE INDEX transcripts_file_path_idx     ON transcripts (file_path);
CREATE INDEX transcripts_raw_text_trgm_idx ON transcripts USING gin (raw_text gin_trgm_ops);
CREATE INDEX transcripts_asr_unstamped_idx ON transcripts (created_at)
    WHERE recipe_id IS NULL AND asr_runner_version IS NOT NULL;
CREATE INDEX transcripts_lexicon_coverage_idx ON transcripts (file_path COLLATE "C", lexicon_id);  -- 00027
```

The Go worker builds the asr recipe from the four runner-reported columns and
stamps `recipe_id` (CONTRACT §1.9); `embedded_asin` is the third ASIN source
for `book_metadata` (CONTRACT §1.6).

#### ⚠️ Time bases: one transcript per TRACK, not per book

There is exactly **one row per audio file** (`transcripts_job_id_unique`, and one
job per file). A multi-track book therefore has several `transcripts` rows, and
every time value in them — `segments[].start/end`, `duration_seconds`, and the
derived `transcript_chunks.start_sec/end_sec` — is **relative to the start of
that track**, restarting at ~0 for each new file.

Provider chapter lists (`book_metadata.chapters`, CONTRACT §1.6) use the opposite
base: they are **book-absolute** across all tracks concatenated in play order.
Anything mapping a chunk to a chapter must first add the track's book offset —
the summed `duration_seconds` of the preceding tracks of the same `book_dir`,
ordered by `file_path` (see `metaprovider.ChapterForTrackSec`). Mixing the two
bases silently maps every track to the book's opening chapters. A NULL/zero
preceding `duration_seconds` makes the offset unknowable, and callers must then
report no chapter rather than a guess.

#### Segment JSON Shape (`segments` column)

```jsonc
[
  {
    "id":      0,
    "start":   12.34,           // float64 seconds
    "end":     15.78,
    "text":    "Hello, world.", // may have leading space — preserve as-is
    "speaker": "SPEAKER_00",   // null when diarization disabled
    "words": [
      {
        "word":    "Hello,",
        "start":   12.34,
        "end":     12.71,
        "score":   0.983,       // null when alignment unavailable
        "speaker": "SPEAKER_00"
      }
    ]
  }
]
```

`recipe_id` (migration 2, nullable FK → `recipes`) is the `asr` recipe that
produced the transcript. Pre-existing rows carry a legacy recipe per
`model_name`; the runner does not stamp new rows yet (NULL) — CONTRACT §1.9.

### 3. `transcript_chunks` — pgvector Embeddings (CONTRACT §3)

Written by the Go worker after embedding each transcript.

```sql
CREATE TABLE transcript_chunks (
    id            UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    transcript_id UUID        NOT NULL REFERENCES transcripts(id) ON DELETE CASCADE,
    file_path     TEXT        NOT NULL,
    chunk_index   INTEGER     NOT NULL,
    start_sec     FLOAT8      NOT NULL,   -- earliest segment start in this chunk; TRACK-relative
    end_sec       FLOAT8      NOT NULL,   -- latest segment end in this chunk; TRACK-relative
    text          TEXT        NOT NULL,   -- CORRECTED surface (source_text + replayed overlay)
    source_text   TEXT,                   -- PRISTINE regenerated text; NULL on legacy rows
    speaker       TEXT,                   -- dominant speaker, or NULL
    embedding     VECTOR(768) NOT NULL,   -- nomic-embed-text; MUST match EMBEDDINGS_MODEL
    embedding_stale BOOLEAN   NOT NULL DEFAULT false,  -- needs re-embed (correction accepted/reverted)
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    recipe_id     TEXT        REFERENCES recipes (recipe_id),  -- embed recipe; restamped on re-embed (migration 2)

    CONSTRAINT transcript_chunks_transcript_chunk_unique UNIQUE (transcript_id, chunk_index)
);

CREATE INDEX transcript_chunks_embedding_idx
    ON transcript_chunks USING hnsw (embedding vector_cosine_ops);
CREATE INDEX transcript_chunks_file_path_idx ON transcript_chunks (file_path);
CREATE INDEX transcript_chunks_text_trgm_idx
    ON transcript_chunks USING gin (text gin_trgm_ops);
-- migration 30: text search's punctuation-folded substring match
CREATE INDEX transcript_chunks_text_fold_trgm_idx
    ON transcript_chunks USING gin (search_fold(text) gin_trgm_ops);
```

**This table is a derived projection, not storage.** The worker regenerates
every row from `transcripts.segments`/`raw_text` on each embed and upserts over
the existing rows, so anything written directly into `text` is destroyed by the
next re-embed. Human corrections therefore live in `transcript_findings` and are
**replayed** onto the regenerated text: `source_text` is the pristine
regeneration (the judge is always shown this), `text` is that text with the
accepted-correction overlay applied (what is embedded and searched), and
`embedding_stale` marks a chunk whose overlay changed — the embed worker's
rebuild pass selects on it and clears it (guarded by the overlay-read watermark)
once the rebuilt chunk is inserted. The upsert refreshes every derived column
(text, `source_text`, embedding, `file_path`, `start_sec`, `end_sec`, `speaker`)
but keeps the row `id`, and the same transaction deletes the rows at
`chunk_index >=` the new chunk count, retiring (never deleting) the findings
addressed to them — findings resolve their chunk by `(transcript_id,
chunk_index)`, by `chunk_id` only when they have no index. See CONTRACT §2.17.

**Timestamps are TRACK-relative**: `start_sec`/`end_sec` are copied from the
parent transcript's segment boundaries, so they are offsets into the chunk's own
audio file — chunk 0 of track 7 starts at ~0, not at track 7's position in the
book. They are **not** comparable with `book_metadata.chapters` times, which are
book-absolute; see the time-bases note under `transcripts` above.

**Vector dimension**: 768 (nomic-embed-text). Any model change requires a full
re-embed and a column type migration.

**Task-instruction prefixes**: `nomic-embed-text` requires task prefixes (see
CONTRACT §2.3). Stored passages in this column are embedded with the
`search_document: ` prefix; search queries use `search_query: `. The prefixes do
not change the column shape (still `VECTOR(768)`), but they DO change the vector
values — changing prefix behavior requires a full re-embed
(`earmark requeue --reembed "" --yes`) for stored and query vectors to stay
compatible.

**Chunk size**: 512 tokens, 64-token overlap (Go tokenizer). Controlled by
`CHUNK_SIZE` env var.

### 4. `run_metrics` — Per-run Observability (CONTRACT §1.5)

One nullable-columns row per job, written by three independent UPSERTers (Go
monitor → `audio_bytes`; Python runner → audio probe + transcription
timing/counts; Go embed worker → embedding timing/model/token counts). All
writes are best-effort and never block the pipeline. See CONTRACT §1.5 for the
full column list and per-writer ownership.

```sql
CREATE TABLE run_metrics (
    job_id UUID PRIMARY KEY REFERENCES transcription_jobs(id) ON DELETE CASCADE,
    -- audio probe (monitor: audio_bytes; runner: the rest)
    audio_bytes BIGINT, audio_channels INT, audio_sample_rate INT, audio_codec TEXT, audio_format TEXT,
    -- transcription (runner)
    transcribe_started_at TIMESTAMPTZ, transcribe_finished_at TIMESTAMPTZ, asr_model TEXT, compute_type TEXT,
    runner_host TEXT, chunked BOOLEAN, n_windows INT, char_count INT, word_count INT, segment_count INT,
    -- ASR backend descriptor (runner, CONTRACT §2.13 / §1.5)
    asr_family TEXT, asr_runtime TEXT,
    caps_applied JSONB, caps_requested JSONB, caps_skipped_reason JSONB,
    mean_word_confidence FLOAT8,
    -- embedding (Go embed worker)
    embed_started_at TIMESTAMPTZ, embed_finished_at TIMESTAMPTZ, embed_model TEXT, embed_chunk_count INT,
    embed_prompt_tokens INT, embed_total_tokens INT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

`embed_total_tokens` is the authoritative local tokenizer count;
`embed_prompt_tokens` is the provider-reported value (NULL when Ollama omits it).

### 5. `runner_control` — Pipeline Gate (CONTRACT §1.3)

Singleton row that gates the Python ASR runner's claim loop. Written by the Go
service (dashboard + control API); read by the runner at the top of each poll
cycle. Missing row = not paused / unlimited (safe degraded default).

```sql
CREATE TABLE IF NOT EXISTS runner_control (
    id         INTEGER     NOT NULL PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    paused     BOOLEAN     NOT NULL DEFAULT false,
    run_limit  INTEGER         CHECK (run_limit IS NULL OR run_limit >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by TEXT
);
-- Seeded once by the Go service on init:
INSERT INTO runner_control (id, paused) VALUES (1, false) ON CONFLICT (id) DO NOTHING;
```

- `paused=true` — runner declines all new claims.
- `run_limit=N` — bounded run: claim at most N more jobs, then stop. `NULL` = unlimited.

### 6. `book_metadata` — Per-book Enrichment (CONTRACT §1.6)

One row per book directory. Written best-effort by the Go monitor at enqueue.
Read by the Python runner to drive NeMo word-boosting (`bias_terms`), and by the
Go **MCP layer** for `chapters` + `series` (see below). A missing row never
blocks the pipeline.

```sql
CREATE TABLE IF NOT EXISTS book_metadata (
    book_dir   TEXT        NOT NULL PRIMARY KEY,
    title      TEXT,
    author     TEXT,
    narrator   TEXT,
    series     TEXT,
    asin       TEXT,
    chapters   JSONB,
    bias_terms TEXT[],
    source     TEXT,
    description TEXT,   -- ABS publisher blurb (verbatim, may contain HTML)
    genres      TEXT[], -- ABS genre list
    isbn        TEXT,   -- ABS isbn
    asin_source     TEXT,  -- dir | filename | embedded_tag (00006)
    identity_status TEXT,  -- exact | conflict; NULL = local-only / not resolved (00006)
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

`asin_source` / `identity_status` record the ASIN step (CONTRACT §1.6): `exact`
when the ABS record was matched by ASIN, `conflict` when the embedded tag named
a record that is not this book (title two-way coverage, author check; the
record is then not used). They are written as a pair whenever a lookup
resolves identity, and kept when it resolves nothing; a conflict also clears
the catalogue columns (`asin`, `description`, `chapters`, `genres`, `isbn`,
`narrator`, `series`).

`bias_terms` is re-derived from metadata on every write (never COALESCE-guarded).
`description`, `genres` and `isbn` (added to existing tables by the pre-goose inline schema, now part of the baseline) are
ABS-only enrichment: a non-empty value from a re-lookup overwrites the stored
one, an empty/NULL value keeps it.

`chapters` is a JSONB array of `{"Index","Title","StartSec","EndSec"}` objects (plus an optional `"RawTitle"`)
whose times are **book-absolute** — measured from the start of the whole book,
all tracks concatenated in play order (that is what Audiobookshelf's
`media.chapters` reports). Mapping a `transcript_chunks` row into this list
requires adding the chunk's track offset first; see the time-bases note under
`transcripts` (§2).

Chapter titles are cleaned of filename debris (`metaprovider.CleanChapterTitles`,
CONTRACT §1.6): ABS file-derived titles such as `"12 - Project Hail Mary: Chapter
11"` or `"<Book> [<ASIN>] - 01 - Chapter 1 (1)"` become `"Chapter 11"` /
`"Chapter 1"`. Cleaning happens at ingest and on read, so rows stored before
it existed still read clean; a row whose entries already carry `"RawTitle"` was
cleaned at ingest and is read back as stored (a list is cleaned at most once). When a title was changed at ingest the entry
carries an optional `"RawTitle"` key holding the provider original; it is absent
on entries whose title was already clean and on rows written before cleaning
(their stored `Title` *is* the original). A re-lookup
(`earmark backfill-metadata --yes`) rewrites a stored row with clean titles.

`series` is a comma-joined list of `Name #Sequence` entries — a book can belong
to several series, e.g. `"Dune #2, The Dune Sequence #13"`. The `#Sequence` part
is optional, and the sequence is **not** necessarily an integer (novellas are
commonly `#1.5`; non-numeric positions are legal). The **Go MCP layer reads this
column** — `metaprovider.ParseSeries` turns it into `[{name, sequence}]` with a
**string**-typed sequence, surfaced on `list_books` entries and on every search /
`get_chunk_context` result row (CONTRACT §2.2.1). It is read together with
`chapters` in one `SELECT chapters, series FROM book_metadata WHERE book_dir = $1`
per book directory (cached per result set), and via a `LEFT JOIN` on `book_dir`
for the `list_books` inventory and its `series` filter.

### 7. `transcript_findings` — Read-only Eval Layer (CONTRACT §2.15)

Advisory suspected-error findings recorded by the read-only LLM judge
(`internal/eval`, `earmark eval`). The eval layer is **strictly read-then-insert**:
it READS `transcripts`/`transcript_chunks` and INSERTs here; it NEVER updates,
deletes, or alters the transcript tables. The one foreign key points the other
way and never cascades into them: `transcript_id → transcripts(id) ON DELETE SET
NULL` (migration 5), so a requeue that deletes a transcript keeps its findings,
archived as `superseded` with `transcript_id` NULL (CONTRACT §1.4). The
dashboard's clear archives the same way but keeps `transcript_id` (the
transcript still exists); nothing deletes a finding.
`suggested_correction` is informational only — never applied.

```sql
CREATE TABLE IF NOT EXISTS transcript_findings (
    id                   UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    transcript_id        UUID        REFERENCES transcripts (id) ON DELETE SET NULL,  -- NULL only when superseded (CHECK)
    file_path            TEXT        NOT NULL,
    chunk_id             UUID,
    chunk_index          INTEGER,
    start_sec            FLOAT8      NOT NULL,
    end_sec              FLOAT8      NOT NULL,
    original_text        TEXT        NOT NULL,
    issue_type           TEXT        NOT NULL,
    suggested_correction TEXT,
    confidence           FLOAT8      NOT NULL,
    model                TEXT        NOT NULL,
    transcription_run_id UUID,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- indexes: file_path, transcript_id, transcription_run_id, issue_type
```

`confidence` is the judge's self-score (0–1, the triage/scoring signal).
`transcription_run_id` is the `transcription_jobs.id` of the run that produced
the transcript, so findings are attributable per ASR backend/run.

Additive columns from the reviewable-patch migration are omitted above for
brevity: `patch_state` (the `proposed → accepted → applied → reverted` /
`rejected` / `stale` / `unanchorable` machine, the machine-managed
`duplicate`, plus the terminal `superseded` that a requeue or a clear archives
every state into), `superseded_at` (when a requeue or clear archived it;
migration 5), the anchor trio (`anchor_offset`,
`anchor_occurrence`, `chunk_text_sha256`), `decided_at`/`decided_by`,
`applied_at`/`applied_before_text`/`applied_after_text` (**span**-level, not
whole-chunk; the after text is the correction as it landed, with the span's
capitals carried onto an all-lowercase correction), and `stale_reason`. This table is the authoritative home of a
human-accepted correction — `transcript_chunks` only ever carries a replayed
copy. CONTRACT §2.17 is the reference. Also omitted: `origin` (`judge` |
`human`), `resolved_model` (the model that answered), and `recipe_id`
(migration 2; the judge's `propose` recipe, NULL for `origin='human'`).

Migration 4 adds the re-anchor pass's columns (`earmark reanchor`, CONTRACT
§2.17 "Re-anchoring"):

```sql
unanchorable_reason TEXT,         -- 'anchor_not_found' | 'anchor_ambiguous'; set iff patch_state = 'unanchorable'
reanchored_at       TIMESTAMPTZ,  -- last time earmark reanchor wrote this row's anchor or state; NULL = never
-- CHECK patch_state IN (proposed, accepted, rejected, applied, stale, reverted, unanchorable)
--   (migration 5 appends 'superseded')
-- CHECK (patch_state = 'unanchorable') = (unanchorable_reason IS NOT NULL)
```

Migration 13 adds the lineage columns (CONTRACT §2.15 "Lineage",
[`docs/design/audit-lineage.md`](design/audit-lineage.md)):

```sql
judge_pass_id        BIGINT REFERENCES judge_passes (id) ON DELETE SET NULL, -- the pass that proposed it
fn_call_id           BIGINT REFERENCES fn_calls (id),                        -- the judge call (fn judge_chunk; CONTRACT §2.15 "Judge calls")
origin_transcript_id UUID,      -- the transcript it was proposed against; set on INSERT, frozen once set
correction_key       TEXT GENERATED ALWAYS AS (
    CASE WHEN chunk_text_sha256 IS NULL THEN NULL
         ELSE md5(chunk_text_sha256 || E'\x1f' || norm(original_text) || E'\x1f'
                  || norm(COALESCE(suggested_correction, ''))) END) STORED,
    -- norm(x) = lower(btrim(regexp_replace(x, '<ASCII + Unicode space>+', ' ', 'g')) COLLATE "und-x-icu")
duplicate_of         UUID REFERENCES transcript_findings (id) ON DELETE SET NULL,
-- CHECK patch_state IN (..., superseded, duplicate)
-- CHECK (duplicate_of IS NULL OR patch_state IN ('duplicate', 'superseded'))
-- indexes: judge_pass_id, origin_transcript_id, correction_key,
--          duplicate_of WHERE duplicate_of IS NOT NULL
-- trigger transcript_findings_keep_origin (BEFORE INSERT OR UPDATE OF origin_transcript_id)
```

`origin_transcript_id` is what a finding keeps after a requeue nulls
`transcript_id`; it joins to `transcript_archive.transcript_id`. Findings a
requeue archived before migration 13 have it NULL (their transcript id was
never kept). `correction_key` is recipe-independent: two recipes proposing the
same fix to the same chunk text share it. Case is folded with the ICU root
collation (under `LC_CTYPE=C`, plain `lower()` is ASCII-only),
whitespace runs (incl. tabs, newlines, NBSP) collapse to one space, accents
are kept (`é` ≠ `e`). Read the column; never recompute the key. A `duplicate` finding agrees with
`duplicate_of` and is never replayed; a requeue or clear archives it with
`duplicate_of` kept, and returning it to `proposed` clears `duplicate_of` in
the same UPDATE. The decide step (CONTRACT §2.19 "Agreeing and conflicting
findings") groups proposed findings of one chunk with the same span and
`correction_key`, decides one representative and moves the rest to
`duplicate` (a `duplicate` decision event naming it). Duplicates follow their
representative on `earmark decide revert`: rejected with it (reason
`duplicate_of_reverted`) when the undo takes it out of the overlay, back to
`proposed` when the undo returns it there.

A re-anchor rewrites the existing anchor columns in place — `chunk_id`,
`chunk_index` (from the chunk row), `chunk_text_sha256`, `anchor_offset`,
`anchor_occurrence` — and never touches a finding outside
`proposed`/`unanchorable`. `start_sec`/`end_sec` keep the judged audio window
(the next re-anchor searches by it). An `unanchorable` row keeps its original
anchor. A requeue supersedes `unanchorable` findings like any other and clears
their `unanchorable_reason` (the CHECK above); the re-anchor pass never reads a
`superseded` row or one with a NULL `transcript_id`.

### 8. `recipes` — Provenance (CONTRACT §1.9)

Immutable, content-addressed records of how an output row was made. Written
insert-if-absent by the Go writers — for `asr`, the worker's
`StampASRRecipes` from the runner-reported provenance columns (migration 6); never
updated or deleted.

```sql
CREATE TABLE recipes (
    recipe_id      TEXT        NOT NULL PRIMARY KEY,  -- hex sha256 of the canonical JSON (CONTRACT §1.9; ID format 2 excludes code_version)
    step           TEXT        NOT NULL,              -- asr | propose | decide | propagate | scan | format | embed | lexicon
    step_version   INTEGER     NOT NULL,              -- 0 = legacy
    code_version   TEXT        NOT NULL,              -- the build that FIRST registered it: "<tag>+<commit>" or 'legacy-unknown'
    model_alias    TEXT,                              -- what was asked for
    model_resolved TEXT,                              -- what answered
    model_revision TEXT,
    prompt_version TEXT,
    prompt_sha256  TEXT,
    params         JSONB       NOT NULL DEFAULT '{}',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- index: (step, created_at)
```

Referenced by the nullable `recipe_id` on `transcripts` (asr),
`transcript_findings` (propose) and `transcript_chunks` (embed), each indexed.

The id hashes only what shapes the output — never the build — so a release
that changes nothing about a step registers the same recipe again (ID format
2). Recipes registered before that keep their format-1 ids (which hashed
`code_version`); they are never rewritten and are treated as *equivalent* to
the format-2 recipe of the same configuration by `stale_work`, the decide work
list and the scan candidates (CONTRACT §1.9 "Recipe ID format", "Equivalent
recipes").

#### `recipe_builds` — which builds ran a recipe (migration 11)

```sql
CREATE TABLE recipe_builds (
    recipe_id    TEXT        NOT NULL REFERENCES recipes (recipe_id),
    code_version TEXT        NOT NULL,                -- an earmark build (runner tag for asr)
    first_seen   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (recipe_id, code_version)
);
-- index recipe_builds_code_version_idx: (code_version)
```

One row per (recipe, build), inserted by `db.RegisterRecipe` in the same
statement as the recipe (`ON CONFLICT DO NOTHING`, never updated). Migration 11
backfilled one row per existing recipe from `recipes.code_version` /
`created_at`. Output row → `recipe_id` says what made it; `recipe_builds` says
which binaries ran that recipe.

### 9. `current_recipes` and the `stale_work` view (CONTRACT §1.9)

```sql
CREATE TABLE current_recipes (
    step       TEXT        NOT NULL PRIMARY KEY,
    recipe_id  TEXT        NOT NULL REFERENCES recipes (recipe_id),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- stale_work(step, source_table, row_id, recipe_id, current_recipe_id)
```

The ingest process upserts the current `embed` and `propose` recipes at
startup. Right after the first deploy every legacy row is stale (≈39,644 chunks and
≈32,337 findings on production): none was made by the current configuration. `stale_work` lists every output row whose recipe differs from its
step's current recipe in anything but `code_version` (unstamped rows count as
stale; steps without a current recipe, human corrections and superseded findings never appear).
Since migration 8 a `decide` arm lists findings whose latest unrevoked
`finding_events` decision came from a recipe other than the current `decide`
recipe.
Since migration 9 a `scan` arm lists every chunk with no scan of its *current* text by a
recipe equivalent to the current `scan` recipe (`earmark monitor` sets one when
`AI_ROLES.scan` is bound).

### 10. `fn_calls` — Pure-function call log and cache (CONTRACT §1.9)

One row per call an `internal/fn` function makes to a decision model.

```sql
CREATE TABLE fn_calls (
    id             BIGSERIAL     PRIMARY KEY,
    fn             TEXT          NOT NULL,
    prompt_version TEXT          NOT NULL,
    prompt_sha256  TEXT          NOT NULL,
    model_alias    TEXT          NOT NULL,              -- pinned model asked for
    model_resolved TEXT,                                -- what answered
    model_revision TEXT,
    recipe_id      TEXT          REFERENCES recipes (recipe_id),
    input_sha256   TEXT          NOT NULL,              -- hex sha256 of the canonical input JSON
    input          JSONB         NOT NULL,
    output         JSONB,                               -- NULL on error
    error_class    TEXT,                                -- NULL on success
    latency_ms     INTEGER,
    input_tokens   INTEGER,
    output_tokens  INTEGER,
    cost_usd       NUMERIC(14,8),
    cache_hit      BOOLEAN       NOT NULL DEFAULT false,
    cached_from    BIGINT        REFERENCES fn_calls (id),
    created_at     TIMESTAMPTZ   NOT NULL DEFAULT now()
);
-- unique index fn_calls_cache_key_idx: (fn, prompt_sha256, model_alias, input_sha256)
--   WHERE error_class IS NULL AND NOT cache_hit   -- the cache + pay-once guard
-- index fn_calls_recipe_id_idx: (recipe_id, created_at)
```

Inserts are `ON CONFLICT DO NOTHING` on the cache index; rows are never
updated, with one exception (below). A cached row is served only when `model_resolved` is the expected
model (case and route prefix ignored). Cache hits are logged as their own rows (`cache_hit`, `cached_from`).

A cache-hit row copies both bodies from its `cached_from` row. `earmark
prune-fn-calls` (dry-run unless `--yes`; CONTRACT §1.9 "Pruning cache-hit
bodies") overwrites `input` and `output` of successful cache-hit rows older than
`--older-than` (default 24h) with `{"pruned": "cache_hit; body on cached_from
row"}`, only while the `cached_from` row is a successful non-hit row that still
holds the same `input` and `output` (JSONB equality). It never touches a non-hit row (that would poison the cache slot), never
changes another column and never deletes: four foreign keys point here
(`cached_from`, `finding_events.fn_call_id`, `transcript_findings.fn_call_id`,
`chunk_scan.fn_call_id`). A pruned row's bodies are on its `cached_from` row.
VACUUM makes the space reusable; shrinking the file is a manual `VACUUM (FULL,
ANALYZE) fn_calls` in a maintenance window (ACCESS EXCLUSIVE, see CONTRACT).

### 11. `finding_events` — Finding version history (CONTRACT §2.17)

Append-only log of every finding's history: `transition` rows (written by
triggers on `transcript_findings` for every `patch_state` change and every
insert not in `proposed`), `decision` rows (a decide recipe's apply / hold /
reject / duplicate verdict) and `revoke` rows (withdraw one decision).

```sql
CREATE TABLE finding_events (
    id                BIGSERIAL   PRIMARY KEY,
    finding_id        UUID        NOT NULL REFERENCES transcript_findings (id) ON DELETE CASCADE,
    transcript_id     UUID,                   -- not a FK: survives a requeue
    kind              TEXT        NOT NULL,   -- transition | decision | revoke
    from_state        TEXT,
    to_state          TEXT,
    outcome           TEXT,                   -- apply | hold | reject | duplicate (migration 15)
    reason            TEXT,
    actor             TEXT        NOT NULL,   -- decided_by, earmark.actor setting, or 'system'
    recipe_id         TEXT        REFERENCES recipes (recipe_id),
    p                 FLOAT8,                 -- [0,1]
    evidence          TEXT,                   -- asin_verbatim | exact_repeat | none
    fn_call_id        BIGINT      REFERENCES fn_calls (id),
    chunk_text_sha256 TEXT,
    issue_type        TEXT,
    revokes_event_id  BIGINT      REFERENCES finding_events (id),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    anchor_offset     INTEGER,                -- migration 13: the OLD offset on a reanchor_moved row
    related_finding_id UUID,                  -- migration 15: a duplicate's representative / an overlap_dup's winner (no FK)
    detail            JSONB                   -- migration 19: a decision's audit record (the audio-vote rung's votes, rung "asr_vote"; the spelling pass's group, rung "spelling"; the lexicon pass's match, rung "lexicon"); object or NULL
);
-- indexes: (finding_id, id DESC), (recipe_id, created_at), (transcript_id, created_at),
--          finding_events_related_idx: (related_finding_id) WHERE related_finding_id IS NOT NULL
-- unique finding_events_revokes_idx: (revokes_event_id) WHERE kind = 'revoke'
-- triggers: transcript_findings_record_transition (AFTER UPDATE OF patch_state),
--           transcript_findings_record_insert (AFTER INSERT, non-proposed),
--           transcript_findings_record_reanchor (AFTER UPDATE OF chunk_text_sha256, anchor_offset),
--           finding_events_append_only (BEFORE UPDATE OR DELETE: raises unless cascade)
```

A transition's `reason` is the transaction's `earmark.reason` setting
(`db.SetEventContext`): `requeue` for a requeue's supersede, `cleared` for the
dashboard clear, `duplicate` for the decide step's grouping,
`duplicate_of_reverted` / `duplicate_released` when an undo rejects a
duplicate with its representative or returns it to proposed, NULL when unset. The re-anchor trigger appends a `transition`
with `from_state = to_state` (the state before the UPDATE), reason
`reanchor_moved` (`reanchor_placed` when it had no `anchor_offset` yet), and
the OLD `chunk_text_sha256` / `anchor_offset` whenever a
finding's hash or offset changes; the row holds the new ones. An UPDATE that
also changes `patch_state` appends both, the reanchor event first.

A decision's `reason` is free text (no CHECK): rung 0's reasons, the
should_apply reasons, the audio-vote rung's, and — since decide step_version
4 — the spelling pass's `spelling_conflict`, `spelling_off_established`
(holds) and `spelling_established` (apply). Their `detail` is
`{"rung":"spelling","rule":"one_spelling@v1","group":[…],"spellings_total":n,
"targets":[…],"original":…,"target":…,"contradictory":bool,"strong":…,
"strong_source":"applied|pilots|","counts":{spelling:{"applied":n,
"pilots":{model:n},"production":n}},"action":…,"prior_reason":…}` (CONTRACT
§2.19 "One spelling per book"). Since decide step_version 5 the book-lexicon
pass adds `lexicon_supported` (apply; evidence stays `none`) with `detail`
`{"rung":"lexicon","rule":"lexicon_words@v2","lexicon_id":n,"added":[…],
"removed":[…],"terms":[…],"prior_reason":…,"spelling":{…}}` (`spelling` only
when the spelling pass had held it; CONTRACT §2.19 "Book lexicon evidence").
No migration: both columns already exist.

### 11a. `judge_passes` — Judge passes (CONTRACT §2.15 "Lineage")

One row per (transcript × judge recipe) pass: the per-recipe "judged" record.
`run_metrics.eval_*` stays the compatibility "latest judge" summary.

```sql
CREATE TABLE judge_passes (
    id                  BIGSERIAL     PRIMARY KEY,
    transcript_id       UUID          NOT NULL,          -- not a FK: survives a requeue
    job_id              UUID          NOT NULL,
    file_path           TEXT          NOT NULL,
    recipe_id           TEXT          REFERENCES recipes (recipe_id),   -- NULL = unattributable
    step_run_id         BIGINT,                          -- step_runs.id; plain (nothing references step_runs)
    status              TEXT          NOT NULL DEFAULT 'running',  -- running | complete | partial | failed | legacy
    chunks_total        INTEGER,      -- >= 0, like the three below
    chunks_judged       INTEGER,
    chunks_failed       INTEGER,
    chunks_cached       INTEGER,
    findings_kept       INTEGER,
    dropped             JSONB,        -- {reason: n}; object or NULL
    input_tokens        BIGINT,
    output_tokens       BIGINT,
    cost_usd            NUMERIC(14,8),
    latency_ms_p50      INTEGER,
    latency_ms_p95      INTEGER,
    book_context_sha256 TEXT,
    started_at          TIMESTAMPTZ   NOT NULL DEFAULT now(),
    finished_at         TIMESTAMPTZ,  -- NULL iff status = 'running'
    error               TEXT
);
-- index judge_passes_transcript_recipe_idx: (transcript_id, recipe_id)
-- index judge_passes_complete_idx:          (transcript_id, recipe_id) WHERE status = 'complete'
-- index judge_passes_recipe_idx:            (recipe_id, started_at)
```

Written by every path that judges a whole transcript — `earmark eval
--rejudge --write`, `--backfill-* --write` and the in-pipeline worker: opened
`running` before the first model call, closed `complete`/`partial`/`failed`
together with the pass's findings and the `run_metrics` eval slice in one
transaction (`db.CommitJudgePass`; CONTRACT §2.15 "Lineage", "Re-judge").
`findings_kept` counts the rows the pass inserted; `dropped` adds
`already_recorded` (same finding already stored by an equivalent recipe) to
the judge's filter reasons.

Migration 13 backfilled one per (transcript, `recipe_id`) of `origin='judge'`
findings with a live transcript (`findings_kept` = their count, started/finished
= first/last finding), and one for the latest judge run of each transcript
latched by `run_metrics.eval_finished_at` when that run left no finding
(`chunks_total` = `eval_chunks`): its recipe resolved from `eval_model`
against the propose recipes' `model_alias`/`model_resolved` when exactly one
matches (added unless the transcript already has a pass for that recipe), else
NULL (added only when the transcript has no judge finding at all). Counters, tokens, cost, latency and drop counts were never recorded and
are NULL on legacy rows.

### 11b. `transcript_archive` — Replaced transcripts (CONTRACT §1.4)

Written by every requeue (`requeueTx`), in its transaction, before the
transcript is deleted: one row per replaced transcript.

```sql
CREATE TABLE transcript_archive (
    id                 BIGSERIAL   PRIMARY KEY,
    transcript_id      UUID        NOT NULL,   -- the replaced transcripts.id
    job_id             UUID        NOT NULL,
    file_path          TEXT        NOT NULL,
    checksum           TEXT        NOT NULL,
    language           TEXT        NOT NULL,
    duration_seconds   FLOAT8      NOT NULL,
    speaker_count      INTEGER,
    segments           JSONB       NOT NULL,
    raw_text           TEXT        NOT NULL,
    model_name         TEXT        NOT NULL,
    recipe_id          TEXT        REFERENCES recipes (recipe_id),
    embedded_asin      TEXT,
    asr_model_sha256   TEXT,
    asr_runner_version TEXT,
    asr_params         JSONB,
    lexicon_id         BIGINT,                 -- 00026; no FK (history)
    run_metrics        JSONB,                  -- to_jsonb of the job's run_metrics row; NULL if none
    created_at         TIMESTAMPTZ NOT NULL,   -- the transcript's
    archived_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    archived_reason    TEXT        NOT NULL,   -- 'requeue'
    archived_by        TEXT                    -- the requeue's actor (db.WithActor), else 'system'
);
-- index transcript_archive_transcript_idx: (transcript_id)
-- index transcript_archive_file_path_idx:  (file_path, archived_at)
```

Insert-only; no foreign key to the live tables, so it outlives the job too.

### 12. `chunk_scan` — Chunk quality scan (CONTRACT §1.9 "Chunk scan")

One row per (chunk position, chunk text hash, scan recipe), written by
`earmark scan --yes`.

```sql
CREATE TABLE chunk_scan (
    id                 BIGSERIAL   PRIMARY KEY,
    transcript_id      UUID        NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE,
    chunk_index        INTEGER     NOT NULL,              -- >= 0
    chunk_text_sha256  TEXT        NOT NULL,              -- sha256 of COALESCE(source_text, text) as scanned
    recipe_id          TEXT        NOT NULL REFERENCES recipes (recipe_id),
    fn_call_id         BIGINT      REFERENCES fn_calls (id),
    p_needs_fix        FLOAT8      NOT NULL,              -- [0,1]
    quality            FLOAT8      NOT NULL,              -- [1,5] = System One score + 1
    quality_confidence FLOAT8,                            -- [0,1], NULL when not reported
    p_boilerplate      FLOAT8      NOT NULL,
    p_garbled          FLOAT8      NOT NULL,
    p_dialogue         FLOAT8      NOT NULL,
    issue_type         TEXT        NOT NULL,              -- six issue types or 'none'
    issue_probs        JSONB       NOT NULL,              -- {label: p}
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (transcript_id, chunk_index, chunk_text_sha256, recipe_id)
);
-- index chunk_scan_recipe_id_idx: (recipe_id)
```

Insert-only (`ON CONFLICT DO NOTHING`, after re-hashing the chunk in the same
statement); rows go only with their transcript. A row whose hash no longer
matches the chunk describes replaced text and is ignored by the quality index
and by `stale_work`.

### 13. `step_runs` — Live progress of ad-hoc steps (CONTRACT §1.10)

One row per `earmark decide` / `decide revert` / `scan` / `eval` run, written
by `internal/runs` while the run runs (insert at start, a throttled heartbeat,
a closing status). Read by the "Running now" panel, `GET /api/v1/runs` and the
`earmark_step_run_*` metrics.

```sql
CREATE TABLE step_runs (
    id           BIGSERIAL   PRIMARY KEY,
    step         TEXT        NOT NULL,              -- decide | decide_revert | scan | eval_sample | eval_book | eval_backfill | eval_rejudge | asr_vote
    mode         TEXT        NOT NULL,              -- dry_run | write
    recipe_id    TEXT,                              -- no FK (a rung-0 replay never registers its recipe)
    model        TEXT,
    args         TEXT,
    host         TEXT,                              -- the pod / host name
    started_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at  TIMESTAMPTZ,                       -- NULL iff status = 'running'
    status       TEXT        NOT NULL DEFAULT 'running', -- running | done | failed | cancelled
    total        BIGINT,                            -- NULL = unknown
    done         BIGINT,
    counters     JSONB       NOT NULL DEFAULT '{}', -- {outcome: n}
    cost_usd     FLOAT8,
    error        TEXT,
    last_message TEXT                               -- the current phase
);
-- index step_runs_running_idx:    (started_at DESC) WHERE status = 'running'
-- index step_runs_started_at_idx: (started_at DESC, id DESC)
```

A running row whose heartbeat is older than 2 minutes is **stale** (its process
died); that is computed at read time and nothing reaps rows. No foreign keys:
the table references nothing and nothing references it.

### 14. `model_settings` / `model_setting_events` — Runtime step models (CONTRACT §2.20)

At most one row per AI step (`propose`, `decide`, `scan`, `embed`, `lexicon` since migration 25) overriding
the env default (`AI_ENDPOINTS` + `AI_ROLES` + `MODELS_FILE`) until unset;
written only by `earmark models set|unset`, read by every process that runs
the step. Precedence: a per-run `--endpoint`/`--model` > this row > env. An
empty table is the env behaviour.

```sql
CREATE TABLE model_settings (
    step           TEXT        PRIMARY KEY,               -- propose | decide | scan | embed
    endpoint_id    TEXT        NOT NULL,                  -- an AI_ENDPOINTS id (never a URL or key); ≤ 256
    model          TEXT        NOT NULL,                  -- model id to request; ≤ 256
    expected_model TEXT,                                  -- pin; NULL = the requested model ('' refused)
    revision       TEXT,                                  -- pin; NULL = unpinned ('' refused)
    params         JSONB       NOT NULL DEFAULT '{}',     -- pin params, e.g. {"usd_per_mtok_in": 0.042}
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_by     TEXT        NOT NULL                   -- "cli:<user>"; ≤ 256
);

CREATE TABLE model_setting_events (                       -- append-only: UPDATE/DELETE refused by trigger
    id         BIGSERIAL   PRIMARY KEY,
    step       TEXT        NOT NULL,                      -- propose | decide | scan | embed
    action     TEXT        NOT NULL,                      -- set | unset
    old_value  JSONB,                                     -- object; NULL = env default was in effect
    new_value  JSONB,                                     -- object; NULL = unset
    actor      TEXT        NOT NULL,                      -- ≤ 256
    note       TEXT,                                      -- ≤ 512
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
-- index model_setting_events_step_idx: (step, id DESC)
```

Each change writes the row and its event in one transaction; setting the
stored value again writes nothing. A row whose
endpoint is no longer in `AI_ENDPOINTS` is an error for its step (never a
fallback): see CONTRACT §2.20. No foreign keys.

### 15. `finding_labels` and the scorecard views (CONTRACT §2.15 "Labels and scorecards")

Append-only quality labels on proposed fixes, written only by `earmark labels
import`, and the read-only views `earmark models report` prints.

```sql
CREATE TABLE finding_labels (                             -- append-only: UPDATE/DELETE/TRUNCATE refused
    id                BIGSERIAL   PRIMARY KEY,
    label_set         TEXT        NOT NULL,               -- e.g. bakeoff-2026-10-qw2; [A-Za-z0-9._:/-], ≤ 128
    labeler           TEXT        NOT NULL,               -- kind:name — human:justin, opus:bakeoff-2026-10
    label             TEXT        NOT NULL,               -- good | junk | partial | unsure
    reason            TEXT,                               -- ≤ 2000
    chunk_id          UUID,                               -- plain column (chunks are disposable)
    chunk_text_sha256 TEXT,                               -- the chunk revision the label is about
    original          TEXT        NOT NULL,
    correction        TEXT        NOT NULL,
    issue_type        TEXT,                               -- as the source stated it
    finding_id        UUID,                               -- plain column; the finding it was resolved through
    resolved_by       TEXT        NOT NULL,               -- finding | hash | chunk
    source_ref        TEXT,                               -- the item's id in its file (J003, Q120)
    labelled_at       TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    correction_key    TEXT GENERATED ALWAYS AS
                      (finding_correction_key(chunk_text_sha256, original, correction)) STORED,
    target            TEXT GENERATED ALWAYS AS            -- correction_key, else 'finding:<finding_id>'
                      (COALESCE(finding_correction_key(…), 'finding:' || finding_id::text)) STORED,
    CHECK (chunk_text_sha256 IS NOT NULL OR finding_id IS NOT NULL)
);
-- indexes: finding_labels_set_target_idx (label_set, labeler, target, id DESC);
--   finding_labels_correction_key_idx (correction_key);
--   finding_labels_finding_idx (finding_id) WHERE finding_id IS NOT NULL
```

`finding_correction_key(sha, original, correction)` is the
`transcript_findings.correction_key` expression (migration 13) as an
IMMUTABLE function, so a label keys exactly like every finding of the same fix
on the same chunk text. Re-import idempotency is the importer's: an item is
skipped when the latest row of its (set, labeler, target) has the same label
and reason. Views:

- `finding_label_current` — the label in force per finding: labels on its
  current key, on a key it had before a re-anchor, or resolved through it
  (`finding_id`); `human:` first, then latest `labelled_at`, then latest row.
- `recipe_scorecard` — one row per propose recipe (plus a NULL-recipe row):
  coverage, findings per 1k chunks, issue/state mix, drops, parse failures,
  decide outcomes per decide recipe, revert rate, agreement over comparable
  fixes, label counts (overall and `misheard_proper_noun`; readers compute precision), cost and
  latency. `legacy = true` when the recipe has no recorded judge pass and no
  logged judge call (the per-chunk columns are then NULL); `mixed = true` when
  it has both kinds of pass (they cover the recorded ones).
- `decide_scorecard` — one row per decide recipe: outcome × evidence,
  reasons, labels per outcome and p calibration per distinct fix, calibration
  against human decisions, human agreement, flip rate against the previous
  decide recipe, calls/cost/latency from `fn_calls`.

Read them with `SET LOCAL jit = off` (CONTRACT §2.15): JIT compilation
otherwise costs over a second per read.

### 16. `runner_reports` — ASR runner self-report (CONTRACT §1.12)

The latest self-report of each ASR runner in HTTP mode, carried on its liveness
heartbeat (`POST /api/v1/asr/heartbeat`) and upserted by the server after the
liveness stamp, best-effort. Read by `GET /api/v1/status` (`runnerReports[]`,
a summary without the log lines) and `GET /api/v1/runner/report` (in full).

```sql
CREATE TABLE runner_reports (
    runner      TEXT        PRIMARY KEY
                            CHECK (char_length(runner) BETWEEN 1 AND 200), -- RUNNER_IDENTITY
    version     TEXT,                                   -- the tag the runner runs; ≤ 200
    host        TEXT,                                   -- ≤ 255
    pid         BIGINT,
    started_at  TIMESTAMPTZ,                            -- when the runner process started
    gpu         JSONB CHECK (gpu IS NULL OR jsonb_typeof(gpu) = 'object'),
                -- {"name","vramUsedMb","vramTotalMb","utilPercent"}, each nullable
    last_error  JSONB CHECK (last_error IS NULL OR jsonb_typeof(last_error) = 'object'),
                -- {"message","at","kind"}; kind job_failed | job_transient | claim_loop
    log_tail    JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(log_tail) = 'array'),
                -- [{"at","level","logger","message"}], oldest first, ≤ 50, WARNING and above
    reported_at TIMESTAMPTZ NOT NULL DEFAULT now(),     -- server clock at the last report
    applies_lexicons BOOLEAN                            -- 00028: appliesLexicons; NULL = not said (reads false)
);
-- index runner_reports_reported_at_idx: (reported_at DESC)
```

Each report replaces its runner's row; the same transaction keeps only the 20
most recently reported rows (trimmed by count, never by age, so the last report
of a dead runner survives). Every message is capped at 1000 characters and
redacted by the runner before it is sent (tokens, `Bearer`, URL passwords,
`password=`-style pairs). No foreign keys. `applies_lexicons` gates the lexicon
coverage `redo` state: a runner reporting `true` within the last 7 days
(CONTRACT §2.21 "Coverage").

### 17. `pilot_texts` / `finding_asr_votes` — Retired second-ASR pilot (CONTRACT §1.11)

What the decide step still reads from the finished second-ASR pilot. Nothing
writes either table. The full `pilot_transcripts` table (segments, timings,
VRAM) was dropped by migration 23; take a `pg_dump` of it before applying
(CONTRACT §1.11).

```sql
CREATE TABLE pilot_texts (
    id                       BIGINT      PRIMARY KEY,   -- = the former pilot_transcripts id
    file_path                TEXT        NOT NULL,
    production_transcript_id UUID        NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE,
    model_id                 TEXT        NOT NULL,
    model_revision           TEXT        NOT NULL,
    scope                    TEXT        NOT NULL DEFAULT 'full',  -- full | findings
    raw_text                 TEXT        NOT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (file_path, model_id, model_revision, scope)
);
-- index: pilot_texts_production_idx (production_transcript_id)

-- finding_asr_votes: one second-ASR vote per (finding, pilot row)
--   finding_id → transcript_findings (ON DELETE CASCADE)
--   pilot_transcript_id → pilot_texts (ON DELETE CASCADE)
--   model_id, model_revision (the pilot row's), chunk_text_sha256, span_start_sec/span_end_sec,
--   vote (heard_replacement | heard_original | neither | unmappable | style_only),
--   heard_text, detail JSONB (detail.rule = the vote procedure), created_at, updated_at
--   UNIQUE (finding_id, pilot_transcript_id)
```

The spelling pass reads the newest `full` row per (track, model) of a book
(`db.StreamPilotText`); the audio-vote rung reads the votes
(`db.AudioVoteWork`, `db.CurrentASRVotes`). A requeue deletes a track's
pilot texts and, through them, their votes (`earmark requeue` warns first).

### 18. `book_lexicons` — Per-book term lists (CONTRACT §2.21)

The proper nouns and invented words a listener hears in one book, generated by
the lexicon step (`POST /api/v1/books/lexicon`, `earmark lexicon generate
--yes`) for biasing the ASR. Append-only (a row trigger refuses UPDATE and
DELETE); a book's current lexicon is its newest row. Written together with its
`lexicon` recipe in one transaction (`db.InsertBookLexicon`); read one row at a
time (`db.CurrentBookLexicon`, by `book_dir` or `asin`).

```sql
CREATE TABLE book_lexicons (
    id             BIGSERIAL   PRIMARY KEY,
    book_dir       TEXT        NOT NULL,                        -- non-empty
    asin           TEXT,                                        -- '' refused
    recipe_id      TEXT        NOT NULL REFERENCES recipes (recipe_id),
    provider       TEXT        NOT NULL,                        -- ^[a-z][a-z0-9_-]{0,31}$ (litellm)
    model_alias    TEXT        NOT NULL,
    model_resolved TEXT,
    web_search     BOOLEAN     NOT NULL,
    terms          JSONB       NOT NULL,                        -- array; jsonb_array_length(terms) = term_count
    term_count     INTEGER     NOT NULL,                        -- 1..500
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by     TEXT        NOT NULL,                        -- api | cli:<login>
    dropped_terms    INTEGER   NOT NULL DEFAULT 0,              -- terms the sanitiser dropped (>= 0)    
    dropped_variants INTEGER   NOT NULL DEFAULT 0               -- aliases / sounds_like dropped alone (>= 0)
);
-- indexes: book_lexicons_book_dir_idx (book_dir, id DESC),
--          book_lexicons_asin_idx (asin, id DESC) WHERE asin IS NOT NULL
```

Each `terms` element: `{"term", "kind" (character|place|organization|thing|term|other),
"aliases": [], "sounds_like": [], "confidence" (0..1), "source" (knowledge|web)}`.
Since lexicon `step_version` 2 every term, alias and sounds_like entry is
sanitised (1–48 runes of letters, marks, digits, space, `'` `’` `-` `.`, at
least one letter); a failing entry is dropped and counted in `dropped_*`.

A failed generation that would have been stored is a `pipeline_events` row
(stage `lexicon`, event `error`, the book in `detail.book_dir`; migration 25
admits the stage and adds the partial `pipeline_events_lexicon_idx`).

Coverage (`db.LexiconCoverage`, migrations 26 and 27) joins this table's newest row
per book with `transcripts.lexicon_id` and those failure events to classify
each book `failed` / `no_lexicon` / `redo` / `ok` — aggregates only, every
side through an index.

### 19. `bench_queries` / `bench_runs` — Quality bench (CONTRACT §1.13)

The quality bench's query sets that cannot be public (they quote in-copyright
books) and the bench's scored runs ([QUALITY_BENCH.md](QUALITY_BENCH.md)).
Written only by `go run ./bench/quality load-queries` / `record-run` (dry runs
unless `--yes`); no earmark process touches them.

```sql
CREATE TABLE bench_queries (
    query_set  TEXT NOT NULL,   -- ^[a-z][a-z0-9_-]{0,31}$
    id         TEXT NOT NULL,   -- 1..128
    book       TEXT NOT NULL,   -- 1..128, a report label
    book_dir   TEXT NOT NULL,   -- non-empty; the answer's book directory
    type       TEXT NOT NULL,   -- name | quote | paraphrase
    query      TEXT NOT NULL,   -- 1..1000
    text_query TEXT,            -- 1..1000; NULL = semantic only
    anchor     TEXT NOT NULL,   -- 1..500; verbatim transcript fragment
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (query_set, id)
);

CREATE TABLE bench_runs (
    id           BIGSERIAL   PRIMARY KEY,
    query_set    TEXT        NOT NULL,
    started_at   TIMESTAMPTZ NOT NULL,
    finished_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    code_version TEXT        NOT NULL,              -- 1..128
    verdict      TEXT        NOT NULL,              -- pass | regression | no_baseline
    baseline     BOOLEAN     NOT NULL DEFAULT false,
    metrics      JSONB       NOT NULL,              -- object, aggregates only
    regressions  JSONB       NOT NULL DEFAULT '[]', -- array
    note         TEXT                               -- 1..1000
);
-- indexes: bench_runs_query_set_idx (query_set, id DESC),
--          bench_runs_baseline_idx (query_set, id DESC) WHERE baseline
```

A set's reference is its newest `baseline` run.

## Relationships

```
transcription_jobs (1) ←── transcripts (1) ←── transcript_chunks (N)
                   (1) ←── run_metrics (0..1)
book_metadata      (key: book_dir — filepath.Dir of any file_path in the book)
runner_control     (singleton, id=1)
recipes (1) ←── transcripts / transcript_findings / transcript_chunks (N, via nullable recipe_id)
recipes (1) ←── recipe_builds (N, one per build that registered it)
transcript_findings (1) ←── finding_events (N, ON DELETE CASCADE)
transcript_findings (1) ←── transcript_findings (N duplicates, via duplicate_of ON DELETE SET NULL)
judge_passes (1) ←── transcript_findings (N, via judge_pass_id ON DELETE SET NULL)
transcript_archive.transcript_id ←·· transcript_findings.origin_transcript_id / judge_passes.transcript_id (plain columns)
        (1) ←── current_recipes (one per step)
        (1) ←── fn_calls (N, via nullable recipe_id)
fn_calls (1) ←── fn_calls (N cache-hit rows, via cached_from)
transcripts (1) ←── chunk_scan (N, ON DELETE CASCADE; addressed by chunk_index + text hash)
transcripts (1) ←── pilot_texts (N, ON DELETE CASCADE) (1) ←── finding_asr_votes (N, ON DELETE CASCADE)
transcript_findings (1) ←── finding_asr_votes (N, ON DELETE CASCADE)
recipes (1) ←── chunk_scan (N);  fn_calls (1) ←── chunk_scan (N, nullable fn_call_id)
recipes (1) ←── book_lexicons (N, recipe_id NOT NULL); book_metadata ··· book_lexicons (by book_dir / asin, no FK)
bench_queries, bench_runs (standalone: keyed by query_set, no FK)
```

Cascade deletes propagate: deleting a job removes its transcript, all chunks,
and its run_metrics row.

## Common Queries

### Claim a pending job (Python runner)

```sql
UPDATE transcription_jobs
SET    status     = 'claimed',
       claimed_by = $1,
       claimed_at = now(),
       attempts   = attempts + 1
WHERE  id = (
    SELECT id FROM transcription_jobs
    WHERE  status = 'pending' AND attempts < 3
    ORDER  BY created_at ASC
    FOR UPDATE SKIP LOCKED LIMIT 1
)
RETURNING id, file_path, checksum;
```

### Stale-claim recovery (Go service)

```sql
-- Reset below-max-attempts back to pending
UPDATE transcription_jobs
SET    status = 'pending', claimed_by = NULL, claimed_at = NULL
WHERE  status = 'claimed'
  AND  updated_at < now() - ($1 * interval '1 second')
  AND  attempts < 3;

-- Mark max-attempts as failed
UPDATE transcription_jobs
SET    status = 'failed', error = 'max attempts reached'
WHERE  status = 'claimed'
  AND  updated_at < now() - ($1 * interval '1 second')
  AND  attempts >= 3;
```

### Vector similarity search

```sql
SELECT c.id, c.text, c.file_path, c.chunk_index,
       c.start_sec, c.end_sec, c.speaker,
       1 - (c.embedding <=> $1) AS similarity
FROM transcript_chunks c
WHERE 1 - (c.embedding <=> $1) >= $2
ORDER BY c.embedding <=> $1
LIMIT $3;
```

### Full-text search (trigram)

`textSearchSQL` (`db.TextSearch`; `textSearchInBookSQL` adds
`file_path LIKE $3 ESCAPE '\'` to both arms). Two arms, as separate scans so
each index recheck tests only its own condition; ranking is the raw-text
trigram similarity, and the stored text is what is returned.

```sql
WITH hits AS (
    SELECT id FROM transcript_chunks WHERE text % $1          -- transcript_chunks_text_trgm_idx
    UNION
    SELECT id FROM transcript_chunks
     WHERE search_fold($1) <> ''
       AND search_fold(text) LIKE '%' || search_fold($1) || '%'  -- transcript_chunks_text_fold_trgm_idx
)
SELECT c.id, c.text, c.file_path, c.chunk_index, c.start_sec, c.end_sec, c.speaker,
       similarity(c.text, $1) AS similarity,
       (SELECT COUNT(*) FROM transcript_chunks WHERE transcript_id = c.transcript_id) AS total_chunks
FROM transcript_chunks c
JOIN hits h ON h.id = c.id
ORDER BY similarity(c.text, $1) DESC, c.chunk_index ASC
LIMIT $2;
```

`search_fold` (migration 30) deletes apostrophes, lowercases, turns every run of
other non-alphanumerics into one space and trims, so case and punctuation on
either side do not stop a substring match (`blood as I was saying` matches
`blood, as I was saying.`; `OBrien` matches `O’Brien`). It folds under
`COLLATE "und-x-icu"`, so case and letters are Unicode's even on a cluster
initdb'd `LC_CTYPE=C` (where plain `lower()` and `[:alnum:]` are ASCII only).
`%`, `_` and `\` are punctuation to it: in a query they separate words, never
act as wildcards. `db.SearchFoldRunes` is the Go copy the snippet centring uses;
`TestIntegrationSearchFoldMatchesGo` pins the two together. pg_trgm's `%` already
lowercases and splits words on non-alphanumerics, so that arm is not folded.

---

> **Tombstone**: The old schema (authors / books / chapters / vectors / transcriptions,
> VECTOR(1536), OpenAI text-embedding-ada-002) is gone. Do not reference those
> table names in new code.
