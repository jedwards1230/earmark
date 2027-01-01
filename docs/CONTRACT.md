# earmark Interface Contract

> **Status: AUTHORITATIVE — treat every value here as law.**
> Downstream agents implementing the Go service, the Python runner, and the
> Kubernetes manifests MUST NOT deviate from these definitions without updating
> this file first and getting explicit sign-off.

---

## 1. DATA CONTRACT

### 1.1 Transcription Job Queue — `transcription_jobs` table

Producer: **Go** (enqueues new files, reads completed results).
Consumer/runner: **Python ASR runner on the GPU/ASR host** (claims jobs, writes results).

```sql
CREATE TABLE transcription_jobs (
    id           UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    file_path    TEXT        NOT NULL,           -- relative to the books NFS root, e.g. "audio-libation/Author/Book/01.m4b"
    checksum     TEXT        NOT NULL,           -- SHA-256 hex of the audio file (dedup key)
    status       TEXT        NOT NULL DEFAULT 'pending'
                             CHECK (status IN ('pending', 'claimed', 'done', 'failed')),
    claimed_by   TEXT,                           -- runner identity string, e.g. "asr-runner-pid-1234"
    claimed_at   TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at TIMESTAMPTZ,                     -- stamped by a trigger on the transition INTO status='done'; NULL otherwise (incl. old rows pre-dating this column)
    error        TEXT,                           -- last error message when status='failed'
    attempts     INTEGER     NOT NULL DEFAULT 0,

    CONSTRAINT transcription_jobs_checksum_unique  UNIQUE (checksum),
    CONSTRAINT transcription_jobs_file_path_unique UNIQUE (file_path)  -- one job per file
);

CREATE INDEX transcription_jobs_status_idx ON transcription_jobs (status, created_at);
CREATE INDEX transcription_jobs_file_path_idx ON transcription_jobs (file_path);

-- Auto-update updated_at on any row change
CREATE OR REPLACE FUNCTION transcription_jobs_set_updated_at()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$;

CREATE TRIGGER transcription_jobs_updated_at
    BEFORE UPDATE ON transcription_jobs
    FOR EACH ROW EXECUTE FUNCTION transcription_jobs_set_updated_at();

-- completed_at: stamp the exact completion time when a row transitions INTO
-- 'done'. The runner owns the mark-done UPDATE (the Go side never marks jobs
-- done), so a BEFORE UPDATE trigger is the Go-only way to record it. It clears
-- completed_at when a row leaves 'done' (operator requeue), so the column always
-- reflects the current run. Old 'done' rows keep NULL (no backfill — there is no
-- historical completion time to recover); DoneLastHour uses
-- COALESCE(completed_at, updated_at) so it stays correct on those old rows.
CREATE OR REPLACE FUNCTION transcription_jobs_set_completed_at()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status = 'done' AND (OLD.status IS DISTINCT FROM 'done') THEN
        NEW.completed_at = now();
    ELSIF NEW.status <> 'done' AND OLD.status = 'done' THEN
        NEW.completed_at = NULL;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER transcription_jobs_completed_at
    BEFORE UPDATE ON transcription_jobs
    FOR EACH ROW EXECUTE FUNCTION transcription_jobs_set_completed_at();
```

### 1.2 Transcript Storage — `transcripts` table

Results written by the Python runner are stored in a dedicated `transcripts`
table with a `JSONB` column for the full structured output. This allows the Go
side to query the structured data with Postgres JSON operators without a
separate document store.

```sql
CREATE TABLE transcripts (
    id                  UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    job_id              UUID        NOT NULL REFERENCES transcription_jobs(id) ON DELETE CASCADE,
    file_path           TEXT        NOT NULL,   -- denormalized from job for query convenience
    checksum            TEXT        NOT NULL,   -- denormalized from job
    language            TEXT        NOT NULL,   -- ISO 639-1, e.g. "en"
    duration_seconds    FLOAT8      NOT NULL,
    speaker_count       INTEGER,                -- NULL when diarization disabled
    segments            JSONB       NOT NULL,   -- array of Segment objects (schema below)
    raw_text            TEXT        NOT NULL,   -- full transcript concatenated, for FTS
    model_name          TEXT        NOT NULL,   -- ASR model used, e.g. "nvidia/parakeet-tdt-0.6b-v3"
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    recipe_id           TEXT        REFERENCES recipes (recipe_id),  -- asr recipe (§1.9); NULL = unstamped
    -- Runner-reported provenance + identity (migration 00006); all NULL from a
    -- runner that predates it.
    embedded_asin       TEXT,       -- ASIN tag embedded in the audio (ffprobe), validated; §1.6
    asr_model_sha256    TEXT,       -- sha256 of the .nemo file the runner loaded → recipe model_revision
    asr_runner_version  TEXT,       -- runner version tag → recipe code_version (first seen) + recipe_builds
    asr_params          JSONB,      -- runner output-shaping settings → recipe params
    lexicon_id          BIGINT REFERENCES book_lexicons (id) ON DELETE SET NULL,
                                    -- migration 26: the book lexicon the ASR was biased with (§2.21);
                                    -- NULL = transcribed without a lexicon

    CONSTRAINT transcripts_job_id_unique UNIQUE (job_id)
);

CREATE INDEX transcripts_file_path_idx ON transcripts (file_path);
-- Full-text search on raw_text using pg_trgm (enable via: CREATE EXTENSION IF NOT EXISTS pg_trgm)
CREATE INDEX transcripts_raw_text_trgm_idx ON transcripts USING gin (raw_text gin_trgm_ops);
CREATE INDEX transcripts_asr_unstamped_idx ON transcripts (created_at)
    WHERE recipe_id IS NULL AND asr_runner_version IS NOT NULL;
CREATE INDEX transcripts_lexicon_coverage_idx ON transcripts (file_path COLLATE "C", lexicon_id);  -- migration 27
```

**`lexicon_id` (migration 26, §2.21 "Coverage").** The `book_lexicons.id` of
the lexicon the ASR was actually biased with; NULL means "transcribed without
a lexicon". The claim hands the runner the book's current lexicon (`lexicon:
{id, asrTerms}`, §2.12.3); a runner that word-boosted with those terms sends
`lexiconId` on complete, any other runner sends `null` or omits it (an older
runner), and the server stores it here. The server keeps the id when it is
**a lexicon of the job's book directory** (a `book_lexicons` row whose
`book_dir` is the job's directory), any version: a lexicon regenerated while
the job ran leaves the transcript recording the one it was actually made
with, which coverage then counts as stale against the current one. Anything
else — another book's lexicon, an unknown id — is stored as NULL and logged
(`complete: lexiconId is not a lexicon of this book`), never rejected:
refusing the complete would throw away a finished transcript over a
provenance field. A book whose transcripts do not all carry its current
lexicon's id is a `redo` while a runner applies lexicons, else
`not_applied` (`GET /api/v1/status` `lexicons`, `earmark lexicon status`).

**Runner-reported provenance (SHOULD, migration 00006).** A runner writes four
more columns on its `INSERT`:

| Column | Value |
|---|---|
| `embedded_asin` | The ASIN tag in the audio's ffprobe format (then stream) tags — key `ASIN`, `AUDIBLE_ASIN`, or a freeform `----:<mean>:ASIN`, case-insensitive — upper-cased, kept only if it has a catalogue-id shape (`B0` + 8 alphanumerics, 9 digits + `X`, or 6+ digits). NULL otherwise. The third ASIN source (§1.6). |
| `asr_model_sha256` | Lowercase hex sha256 of the `.nemo` file the model was loaded from (located in the local Hugging Face cache with `try_to_load_from_cache(<repo>, <name>.nemo)`, as NeMo's `from_pretrained` does; hashed once per process, streamed). NULL when it is not cached there (e.g. an NGC-hosted model). |
| `asr_runner_version` | The runner's version tag (`RUNNER_VERSION`). Its presence is what marks a row as provenance-bearing. NULL when the runner cannot tell its version (`unknown`), so the row is not stamped: no recipe is invented. |
| `asr_params` | A JSON object of the settings that shape output: `backend`, `compute_type`, `chunk_threshold_seconds`, `chunk_window_seconds`, `chunk_overlap_seconds`, `segment_gap_seconds`, `segment_max_seconds`, `segment_max_words`, `diarize`, `biasing_enabled`, `language`, and `biasing_alpha` when biasing is on. Configuration only — per-job inputs (a book's bias terms) are not recipe. A Nemotron transcript (§2.22) carries a different object, `backend` `nemotron-guard`: the Nemotron request settings, the guard's version and thresholds, and the parakeet reference's own object under `reference`. |

The runner probes `information_schema` for these columns and falls back to the
original nine-column `INSERT` when they are absent, so a runner that updates
before earmark migrates keeps working. The Go worker turns them into the asr
recipe (§1.9).

#### 1.2.1 Segment JSON Schema (the `segments` JSONB column)

The Python runner writes and the Go side reads this exact shape. Every field
is required unless marked optional.

```jsonc
// transcripts.segments — top-level is a JSON array
[
  {
    "id": 0,                          // integer segment index
    "start": 12.34,                   // float, seconds from start of audio
    "end":   15.78,                   // float, seconds from start of audio
    "text":  "Hello, welcome back.",  // segment text (may have leading space — preserve as-is)
    "speaker": "SPEAKER_00",          // string | null — null when diarization unavailable
    "words": [                        // array of word-level timestamps
      {
        "word":        "Hello,",      // string — the word token (may include punctuation)
        "start":       12.34,         // float, seconds
        "end":         12.71,         // float, seconds
        "score":       0.983,         // float 0–1, confidence; null if unavailable
        "speaker":     "SPEAKER_00",  // string | null — speaker at word level
        "src":         "ref"          // optional; present only on a word the drop guard
                                      // filled from the reference transcript (§2.22)
      }
      // ... more words
    ]
  }
  // ... more segments
]
```

Rules:
- `speaker` at both segment and word level is `null` when diarization is
  disabled or the runner flag `ASR_DIARIZE=false` is set (the default).
- `words` array is always present (never `null`); it may be empty if the ASR
  model emits no word-level timestamps for a segment.
- `score` in word objects is `null` when the alignment model does not produce a
  confidence value.
- `src` (optional) marks a word that is not the transcript model's own. The only
  value is `"ref"`: the Nemotron drop guard (§2.22) filled the word from the
  parakeet reference transcript of the same audio, lowercase and spelt as
  parakeet wrote it. Absent means the word is `model_name`'s. Readers that do not
  know the key ignore it; a parakeet-only transcript never carries it.
- All timestamps are float64 seconds, not milliseconds.
- **Segment granularity is sentence-sized, derived from word timestamps.** NeMo
  Parakeet-TDT returns exactly one "segment" per `transcribe()` call (one per
  ~600 s transcription window — a 60 s clip still yields a single segment), so
  its segment-level boundaries are NOT used. The runner instead derives segments
  from the per-word timestamps: a new segment starts on an inter-word silence
  gap > `ASR_SEGMENT_GAP_SECONDS` (default 0.6 s ≈ a sentence boundary), a
  speaker change, or a hard cap of `ASR_SEGMENT_MAX_SECONDS` (30 s) /
  `ASR_SEGMENT_MAX_WORDS` (80) so no segment exceeds a few tens of seconds even
  in gap-less speech. Each segment always retains its `words[]`, so per-second
  precision is available regardless of segment size. Transcripts produced before
  this scheme (one ~600 s segment per window) can be upgraded in place by
  `runner/resegment.py` — a workstation tool, not part of the runner service: it
  connects to Postgres itself via `DATABASE_URL` (its own `psycopg2` dependency,
  `runner/requirements-resegment.txt`) and re-derives segments from the already-stored words
  with no re-transcription. It is a dry run in a read-only session unless
  `--apply`, which requires `--backup-dir` (each row's old `segments` and
  `raw_text` are saved there before the update). A row is rewritten when its
  content changes — the `(word, start, end, src)` of every word, segment by segment
  (`src` is the Nemotron guard's `"ref"` marker, carried through when present) —
  not when its segment count does, so a removed window-seam duplicate is written
  even when the segment count stays the same (jedwards1230/earmark#265). When a
  row's words change, its `raw_text` is rebuilt the way the runner builds it
  (segment texts joined by single spaces), but only when the stored `raw_text`
  is exactly that form of the old segments; any other form is kept and
  reported. It leaves a row alone, and reports it, when re-segmenting could
  lose something: a segment with `text` but no `words` (its text would be
  dropped) or whose `text` is not the join of its `words`, an empty result,
  or accepted/applied findings (re-checked in the `UPDATE` itself) — the re-embed
  changes the row's chunk text, so the overlay retires those corrections as
  `stale` (`chunk_changed`, terminal) and re-anchoring does not restore
  decided findings (§2.17); `--allow-decided` overrides that hold. It also holds
  a row when the re-embed would build fewer chunks and a `proposed` finding is
  addressed to the dropped tail: the prune moves it to `stale` (terminal) and
  `earmark reanchor` reads only proposed and unanchorable findings, so it would
  be lost. The new chunk count comes from the Go chunker: `--emit-segments FILE`
  writes each changed row's new segments, `earmark chunk-count` (stdin JSONL,
  no database, `CHUNK_SIZE` else 512) counts their chunks, and `--chunk-counts
  FILE` feeds those counts back; without them the hold uses a lower bound (the
  chunk holding the first changed segment survives), which holds more rows but
  never fewer. Both holds are re-checked in the `UPDATE` itself (`held_at_write`).
  If the `UPDATE` raises, the backup is deleted only when the row is confirmed
  not to hold the new segments; otherwise it is kept and its path printed.
  Afterwards each rewritten file needs
  `earmark requeue --reembed "<file path>" --yes` to rebuild its chunks and
  `earmark reanchor --book "<file path>" --yes` to re-anchor its proposed
  findings (decided ones are held above, tail ones never written).
  Before segmenting, the runner normalizes the word stream (sorts by start
  time; drops a word that repeats the previous one at an overlapping timestamp,
  or exactly — same text, start and end, which covers zero-length repeats), so
  a segment is always monotonic (`end >= start`) even though long-audio ASR
  emits overlapping inference windows whose stored `words[]` are not globally
  ordered.

### 1.3 Claim Semantics

The claim, heartbeat, mark-done, mark-failed and release semantics below are
served over HTTP by the ASR runner API (§2.12.3), which runs exactly this SQL
server-side — plus the claim recovery below. The runner talks only to that API
(`EARMARK_API_URL` + `EARMARK_RUNNER_TOKEN`, §2.4); it never holds a database
connection.

#### Atomic claim (the server's claim, on each claim cycle)

```sql
-- Claim up to one pending job atomically
UPDATE transcription_jobs
SET    status     = 'claimed',
       claimed_by = $1,          -- runner identity string
       claimed_at = now(),
       attempts   = attempts + 1
WHERE  id = (
    SELECT id
    FROM   transcription_jobs
    WHERE  status = 'pending'
       AND (attempts < 3)        -- hard retry cap
    ORDER  BY created_at ASC
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING id, file_path, checksum;
```

If no rows are returned, the runner sleeps and retries (poll interval:
`RUNNER_POLL_INTERVAL_SECONDS`, default `30`).

#### Claim recovery (runner API claim only)

`POST /api/v1/asr/claim` (§2.12.3) commits the claim, the attempt and the
`run_limit` decrement before it answers, so a lost or timed-out response would
leave a job `claimed` by the caller that the caller never heard of, waiting for
the stale sweep with its run budget spent. The server therefore makes the claim
**recover the caller's own orphan**, in the same transaction, after the pause
gate and before the `run_limit` gate: a runner works one job at a time and asks
for work only between jobs, so a job still `status = 'claimed' AND claimed_by =
<runner>` is a claim the runner lost (or one held by a process that restarted
under the same `RUNNER_IDENTITY`). The oldest such row is locked (`FOR UPDATE`,
waiting: a complete for it still in flight commits first, and the row then no
longer matches) and:

- `attempts < 3` → `attempts = attempts + 1, claimed_at = now(), updated_at =
  now()`, returned as the claimed job with `"resumed": true`. `run_limit` is
  **not** decremented (it was spent when the job was first claimed), and is not
  consulted: a spent budget does not hold back a job it already paid for. The
  runner resumes from its checkpoint, if it has one.
- `attempts >= 3` → `status = 'failed', error = 'max attempts reached (claim
  re-requested by its own runner)'`, and the claim continues as normal (the
  `run_limit` gate, then a pending job).

Paused declines before any of this: the orphan is left as it is. Another
runner's claims are never candidates. No schema change, and no client retry: a
lost claim response is recovered by the runner's next poll. `RUNNER_IDENTITY`
must therefore be unique per runner process (the default,
`earmark-runner-pid-<pid>`, is; a restart under the default gets a new identity
and leaves the old claim to the stale sweep).

#### Heartbeat

The runner MUST UPDATE `updated_at` on the claimed row every
`RUNNER_HEARTBEAT_SECONDS` (default `60`) while transcription is in progress:

```sql
UPDATE transcription_jobs
SET    updated_at = now()
WHERE  id = $1 AND status = 'claimed';
```

#### Stale-claim recovery (Go service, background goroutine)

The Go service reclaims jobs stuck in `claimed` state for longer than
`STALE_JOB_TIMEOUT` (default `30m`) by resetting them to `pending`:

```sql
UPDATE transcription_jobs
SET    status     = 'pending',
       claimed_by = NULL,
       claimed_at = NULL
WHERE  status     = 'claimed'
  AND  updated_at < now() - INTERVAL '30 minutes'
  AND  attempts   < 3;
```

Jobs where `attempts >= 3` are set to `failed` instead:

```sql
UPDATE transcription_jobs
SET    status = 'failed',
       error  = 'max attempts reached'
WHERE  status     = 'claimed'
  AND  updated_at < now() - INTERVAL '30 minutes'
  AND  attempts   >= 3;
```

#### Mark done (Python runner, after successful transcript write)

```sql
-- Write transcript first (within the same transaction)
INSERT INTO transcripts (job_id, file_path, checksum, language, duration_seconds,
                         speaker_count, segments, raw_text, model_name)
VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9);

-- Then mark the job done — only if this runner still holds the claim
UPDATE transcription_jobs
SET    status = 'done',
       error  = NULL
WHERE  id     = $1 AND status = 'claimed' AND claimed_by = $2;
```

The runner's INSERT adds `ON CONFLICT (job_id) DO NOTHING`, so a replayed write is
harmless. If the UPDATE matches no row, the transaction is rolled back; a job that is
already `done` (this write's earlier commit landed before its connection dropped) is
success. Otherwise (the stale sweep re-pended the job and another claim
took it over, or it was requeued) the whole transaction — the transcript INSERT
included — is rolled back and the runner leaves the row alone (its checkpoint
stays, for whoever holds the claim now). A reconnect-retried write can therefore
never overwrite a job another claim finished or reset.

Both writes MUST be in a single transaction (the server's `complete` handler runs them in one). A failed call is retried (see "Transient vs permanent failures" below); if the write still
cannot land, the job is released to `pending` (attempt kept), and if even that
fails it stays `claimed` until the stale sweep expires it back to `pending`.

#### Mark failed (Python runner, on unrecoverable error)

```sql
UPDATE transcription_jobs
SET    status = 'failed',
       error  = $2          -- truncated error message, max 2000 chars
WHERE  id     = $1 AND status = 'claimed' AND claimed_by = $3;
```

Only a **permanent** failure marks a job failed (see below).

#### Transient vs permanent failures (Python runner)

The runner classifies every job failure:

| Class | What | Handling |
|---|---|---|
| transient `db` | a failed runner API call: a transport failure (refused, reset, timed out) or any status but `400` / `413` / `422` (a `3xx`, `401`/`403`, `404`, `408`, `429` and `5xx` included — control-plane trouble or misconfiguration, never the job's fault); `400` / `413` / `422` mean the request itself is bad and are permanent | in `_mark_done`: retry up to `RUNNER_RETRY_DB_ATTEMPTS` (3) times; before re-writing, a job already `done` means the earlier commit landed |
| transient `oom` | `torch.cuda.OutOfMemoryError` (or `CUDA out of memory` in the text) | per window (or single pass): `gc.collect()` + `torch.cuda.empty_cache()`, retry up to `RUNNER_RETRY_OOM_ATTEMPTS` (2) times |
| transient `io` | network `OSError` (WinError 53/59/64/67/1231, `ETIMEDOUT`, `EHOSTUNREACH`, `ECONNRESET`, `EIO`, …), an ffmpeg/ffprobe I/O error, or any file/ffmpeg error **while the books share is unreachable** — "reachable" means `BOOKS_MOUNT` lists at least one entry within 10 s (the probe runs in a daemon thread, so a hung mount cannot stall the loop), so a dropped Linux mount (an empty mountpoint dir) counts as down | retry up to `RUNNER_RETRY_IO_ATTEMPTS` (3) times with backoff |
| transient `timeout` | an ffmpeg/ffprobe call outlived its timeout (`max(RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS, RUNNER_FFMPEG_TIMEOUT_FACTOR × audio seconds)`; ffprobe gets the floor) | as `io` |
| permanent | everything else — a missing file, permission error or undecodable audio on a **reachable** share, a path-traversal reject, empty model output, a constraint violation | `_mark_failed` (terminal), as before |

Backoff is exponential with jitter: `min(RUNNER_RETRY_MAX_SECONDS, BASE × FACTOR^(n-1)) × U(1 ± JITTER)`
(defaults 10 s × 3, ±20 %: ~10, ~30, ~90 s). When the retries in place run out, the job is
**released without refunding the attempt**, so the `attempts < 3` claim filter still bounds it,
and the error is recorded; the claim that used the last attempt fails the job instead of leaving
it `pending` at the cap (a row no claim and no stale sweep would pick up again):

```sql
UPDATE transcription_jobs
SET    status     = CASE WHEN attempts >= 3 THEN 'failed' ELSE 'pending' END,
       claimed_by = CASE WHEN attempts >= 3 THEN claimed_by END,
       claimed_at = CASE WHEN attempts >= 3 THEN claimed_at END,
       error      = CASE WHEN attempts >= 3
                         THEN 'max attempts reached; last transient error: ' || $2
                         ELSE $2 END,      -- a pending job may now carry the last error
       updated_at = now()
WHERE  id = $1 AND status = 'claimed' AND claimed_by = $3
RETURNING status;
```

The main loop then holds its next **claim** — the same backoff over the number of
consecutive transient releases, capped at `RUNNER_TRANSIENT_BACKOFF_MAX_SECONDS` (600 s) and
reset by the next completed job — and after an `io` release it does not claim at all until the
books share answers again, so an outage does not burn every queued job's attempts. Only the
claim is held: every poll cycle still connects, stamps the liveness heartbeat, runs the
self-update check and the GPU gate (so the runner still parks for a game and still reads as
alive). The job-row writes (`_mark_failed`, the releases) roll back first — a failed statement
leaves the connection in an aborted transaction — and fall back once to a fresh connection.

#### Resume checkpoints (Python runner, chunked path)

A chunked job (audio over `ASR_CHUNK_THRESHOLD_SECONDS`) writes a **local** checkpoint after
every finished window: the stitched words + segments so far and the next window's offset, as
`job-<job id>.json` in `RUNNER_CHECKPOINT_DIR` (default `C:\ProgramData\earmark-asr\checkpoints`
on Windows, `<RUNNER_TMP_DIR>/earmark-asr-checkpoints` elsewhere; `off` disables), written
atomically (temp file + fsync + `os.replace`). It is keyed by job id and invalidated by a
fingerprint of the DB `file_path`, the file's size and mtime, `ASR_BACKEND`, `ASR_MODEL`,
`ASR_COMPUTE_TYPE`, the window/overlap geometry, the runner version and the bias terms. A claim
that finds a valid checkpoint skips the finished windows; a mismatched or corrupt one is
deleted. The fingerprint also covers the runner's output-shaping parameters (`asr_params`,
§1.9). The checkpoint is deleted once `_mark_done` commits (or on a permanent failure) and
kept across a release, so a stop, a crash, a mid-job yield (§1.4) or an exhausted transient
retry costs at most the window in flight. Checkpoints older than 7 days are pruned at startup.
Nothing about it is in the database: the transcript is still written once, at the end, and the
Go worker chunks and embeds that finished transcript exactly as before. A checkpoint I/O failure
turns checkpointing off for that job; it never fails it.

The per-job heartbeat thread reconnects after a failed connection or stamp instead of going
quiet for the rest of the job (a silent heartbeat lets the stale sweep below re-pend a job that
is still running).

#### GPU/ASR host busy gate

The runner honors a `RUNNER_BUSY_FLAG_PATH` environment variable (default
`/tmp/earmark-asr-busy`). When this file exists, the runner skips claiming
new jobs (finishes any in-flight job first, then pauses). An external process
writes this file when the host should not accept new jobs and removes it when
the host is available again. The runner checks the flag at the top of each poll
cycle before issuing the claim UPDATE.

The busy flag is **host-local and ephemeral** (tmpfs): it is the right channel
for a transient, host-side GPU-contention gate (e.g. gaming), but it does NOT
survive a host reboot and is invisible to the in-cluster Go service. For a
durable, operator-controlled pause use the pause-control table below.

#### Pause + bounded-run control — `runner_control` table

A singleton row gates the runner's claims. The Go service (dashboard + control
API) writes it; the runner reads and decrements it. Because it lives in the
shared database it is durable across reboots and visible to both the off-host
runner and the in-cluster service (unlike the busy flag).

```sql
CREATE TABLE IF NOT EXISTS runner_control (
    id         INTEGER     NOT NULL PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    paused     BOOLEAN     NOT NULL DEFAULT false,
    run_limit  INTEGER         CHECK (run_limit IS NULL OR run_limit >= 0),
    phase      TEXT            CHECK (phase IS NULL OR phase IN ('idle','transcribe','analyze')),
    runner_heartbeat_at TIMESTAMPTZ,  -- liveness stamp; runner writes it every poll cycle
    runner_version         TEXT,         -- tag the runner reports it is RUNNING (stamped on heartbeat)
    desired_runner_version TEXT,         -- tag the dashboard asks it to run (self-update target)
    desired_runner_version_source TEXT   CHECK (desired_runner_version_source IS NULL OR
                                            desired_runner_version_source IN ('operator','follow')),
                                         -- who set it (00021): operator request | the server's own release
    runner_update_state    TEXT          CHECK (runner_update_state IS NULL OR runner_update_state IN
                                            ('idle','requested','updating','success','failed')),
    runner_update_error    TEXT,         -- failure detail for the last update attempt
    runner_update_at       TIMESTAMPTZ,  -- when the update state last changed
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by TEXT
);
-- seeded once by the Go service on init:
INSERT INTO runner_control (id, paused) VALUES (1, false) ON CONFLICT (id) DO NOTHING;
```

- **`paused`** — true means decline all new claims.
- **`run_limit`** — `NULL` means unlimited (normal operation); a non-negative
  integer is a **bounded run** with that many claims remaining (e.g. `1` for a
  single-job smoke test).
- **`runner_heartbeat_at`** — liveness stamp the runner writes to `now()` on
  **every** poll cycle, whether it is working, idle (empty queue), or
  paused/parked. Unlike `transcription_jobs.updated_at` (which only moves while a
  job is *claimed*), it stays fresh on a drained queue, so it distinguishes
  "alive but idle" from "down" (§1.7). The Go collector exposes it as
  `earmark_runner_alive_seconds` (§2.16). `NULL` until the first stamp; writes
  are best-effort and never block the claim path. The runner also
  carries its self-report (host, GPU, latest error, recent warnings) on this
  heartbeat; the server keeps it in `runner_reports` (§1.12).
- **`runner_version` / `desired_runner_version`** — the runner self-update
  channel (§2.12). `runner_version` is the earmark git tag the runner reports it
  is **running** (stamped alongside the heartbeat; resolved from a
  `/opt/asr-runner/VERSION` file written by a self-update, else the
  `RUNNER_VERSION` env the ansible role renders from `asr_runner_source_ref`).
  `desired_runner_version` is the tag the dashboard button asks it to run — or,
  under `RUNNER_FOLLOW_SERVER_VERSION`, the server's own release tag
  (`desired_runner_version_source`, see "Following the server version" below). Skew =
  `desired_runner_version` set and ≠ `runner_version`. The runner reads the
  desired version every poll cycle and, **between jobs** (no claimed job) and not
  in `analyze` phase, fetches `runner/runner.py` at that ref (a release tag, or a
  full commit SHA — the ref must match `[A-Za-z0-9._-]+`) from
  `raw.githubusercontent.com` (mirroring the ansible `get_url`), runs it with
  `--self-check` (parse/import, no model load), atomically swaps it in (keeping a
  `.backup`), writes the `VERSION` file, and re-execs. Updating while `paused` is
  allowed (idle is the safe time); the model reload on the re-exec'd startup goes
  through the normal park gate, so it yields to a game/eval.
- **`runner_update_state`** — the update state machine, written by the runner
  (the dashboard only sets `desired_runner_version` + `'requested'`):
  `requested` (operator asked) → `updating` (runner fetched/swapping) →
  `success` (the re-exec'd new version stamped its version) | `failed`
  (`runner_update_error` carries why; the running version is unchanged — the swap
  is atomic and self-check-gated, so a broken candidate never replaces a good
  one). No retry until the button is pressed again (which resets to `requested`)
  — or, for a target the server is following, until the server's release changes
  or an operator clears the request (see "Following the server version").
  `runner_update_at` timestamps the last transition. **The runner's stamps are
  target-scoped:** each carries the desired version it is attempting (or has
  reached) and applies only `WHERE desired_runner_version IS NOT DISTINCT FROM`
  it, so an attempt at a target that was replaced meanwhile (by the follower or
  an operator) never marks the new target `updating` / `success` / `failed` — the
  new target stays `requested` and is picked up on the next poll. A runner that
  predates this stamps unconditionally (no `version` field, §2.12.3). **Precondition:** the
  runner's install dir must be writable by the runner's user (the swap renames
  `runner.py.new` into it); a non-writable dir fails fast with an actionable
  `failed` error before any fetch, rather than a cryptic mid-swap `EACCES`.
- **`phase`** — the **batched two-phase pipeline** selector. `NULL` or `'idle'`
  is normal operation (both the ASR runner and the Go embed worker run freely —
  the default, fully backward-compatible); `'transcribe'` is the ASR-only phase
  (the embed worker idles so eval/embed don't contend for the GPU the ASR runner
  owns); `'analyze'` is the embed-only phase (the ASR runner is paused/off-GPU
  and the embed worker drains the just-transcribed transcripts). The two valid
  non-default values let a single GPU host a large ASR model **or** a large eval
  judge, never both at once. The column is gated by a CHECK to the closed set
  `{idle, transcribe, analyze}`; `NULL`/`idle` are equivalent and `idle` is
  stored as `NULL`. `paused`/`run_limit` and `phase` are **independent axes**:
  `paused` is a **global stop** (it gates the ASR runner AND the Go embed worker,
  regardless of phase), while `phase` is the batched selector used during normal
  (non-paused) operation. So a paused pipeline in `transcribe` phase claims
  nothing AND idles the worker — and a paused pipeline in any phase idles the
  worker. The `earmark batch` coordinator orchestrates via `run_limit` + `phase`
  and **never** sets `paused`, so batched transcribe/analyze are unaffected by
  the pause gate.

**Phase semantics (worker gate):** the Go embed worker checks the global
`paused` flag, then `phase`, at the top of each poll cycle. When `paused` is set
(the dashboard Pause button — a global stop) it SKIPS that cycle no matter the
phase, so the dashboard PAUSED banner is truthful (embeddings actually stop).
Otherwise, when `phase = 'transcribe'` it SKIPS that cycle (idles for the poll
interval, processes nothing) so the ASR runner has the GPU to itself; for
`'idle'`/`'analyze'`/`NULL` it processes completed transcripts as usual. A
pause-read error defaults to NOT paused (process) and a phase-read error
defaults to `'idle'` (process); both are logged — a DB hiccup must never wedge
the worker. A missing row is treated as not-paused / `'idle'`. With `paused`
false and `phase` left `NULL` the pipeline behaves exactly as before (both
stages run concurrently); the **`earmark batch` coordinator** (below) is what
flips `phase` to orchestrate transcribe- and analyze-batches, and it never sets
`paused`.

**The `earmark batch` coordinator.** A standalone, hardware-agnostic command
that runs the pipeline in batches so the ASR model and the eval-judge LLM
time-share one GPU. It only flips `phase` + `run_limit` and reads queue status —
it never touches CUDA. Per batch, repeated until no pending jobs remain,
`--max-batches` is reached, or it is interrupted:

1. **Yield to games.** If `GPU_ARBITER_URL` (§2.4) is set and gpu-arbiter
   reports the GPU is busy with a game — `state == "gaming"` (a game holds the
   GPU) OR `state == "evicting"` (a game just launched and the arbiter is
   tearing down GPU tenants) — wait (poll every `--arbiter-poll`, default 15s)
   until it is neither, before doing GPU work. The arbiter read is a **read-only
   `GET /status`** — the coordinator never `POST`s to it. An unset or unreachable
   arbiter is logged and the coordinator proceeds (degrades gracefully — arbiter
   absence never wedges it).

   **gpu-arbiter CLI delegation (optional, gpu-arbiter hardening plan #18).**
   When `GPU_ARBITER_URL` is set AND a [gpu-arbiter](https://github.com/jedwards1230/gpu-arbiter)
   binary (≥ v0.10.0, which ships `wait`/`status -q`) resolves — checked in
   order: `--arbiter-wait-cmd`, `$ARBITER_WAIT_CMD`, then `gpu-arbiter` on
   `PATH` — the coordinator shells out to the CLI (`gpu-arbiter status -q
   --url <base>` for the busy check, `gpu-arbiter wait --for available
   --timeout <arbiter-poll-seconds> --url <base>` for the actual wait) instead
   of its own hand-rolled HTTP GET + JSON decode. This is a **strict
   optimization, never a requirement**: `earmark batch` does not depend on the
   gpu-arbiter binary being installed, and the container image that ships the
   `earmark` binary does not bundle it. If no binary resolves (e.g. running
   inside the earmark container, or on any host without gpu-arbiter
   installed), the coordinator falls back to the built-in HTTP poll loop
   described above, unchanged. Both paths are read-only GETs against
   gpu-arbiter's `/status` endpoint and preserve the same observable contract
   — degrade-gracefully on an unreachable/unconfigured arbiter, never wedge,
   honor `ctx` cancellation (SIGINT/SIGTERM kills the delegated subprocess via
   `exec.CommandContext`). The chosen path (delegated CLI vs HTTP poll loop) is
   logged once at coordinator startup.
2. **Phase A — transcribe.** Set `phase='transcribe'` and `run_limit=N`
   (`--batch-size`, default 10). The runner claims up to N jobs then stops; the
   embed worker idles. Wait until nothing is `claimed` AND the run budget is
   exhausted (`run_limit==0`) or no `pending` jobs remain.
3. **Phase B — analyze.** Set `phase='analyze'`. The runner parks its model
   (freeing the GPU) and the embed worker drains the just-transcribed
   transcripts via the two-pass gated flow (see `EVAL_GATES_EMBED` below):
   - **Ungated** (`EVAL_GATES_EMBED=false`, default): embed worker runs the
     combined chunk→eval→embed path as before; Phase B completes when the embed
     backlog (`EmbedBacklog`) is 0.
   - **Gated** (`EVAL_GATES_EMBED=true`): the worker runs an eval pass first
     (select done, not-attempted, not-embedded → judge → write `eval_finished_at`
     on success, or the `eval_failed_*` record on failure — §1.5), then an
     embed pass (select done, eval'd-or-failed, not-embedded → embed). Phase B
     completes when **both** the eval backlog (`EvalBacklog`: done,
     not-attempted, not-embedded count) AND the embed backlog are 0. Both passes'
     selections are **bounded by `EMBED_BATCH_SIZE` (§2.4, default 32) with
     `ORDER BY t.created_at ASC LIMIT $1`** so the worker never loads an
     unbounded transcript backlog (and its `segments` JSONB) into memory at once;
     it drains across cycles, oldest-first, looping immediately on a full batch.

**Robustness contract:** the coordinator **always restores `phase='idle'` and
the pre-batch `run_limit`** on exit — normal completion, error, AND
`SIGINT`/`SIGTERM` — so it never gets stuck mid-phase and never leaves the
runner budget-gated. At startup it swaps `run_limit` to `0` and keeps the old
value, in one transaction under the same `runner_control` row lock
(`FOR UPDATE`) the runner's claim takes, so the runner cannot spend the
operator's budget while the coordinator waits (e.g. yielding to a game). The
captured value is put back on exit when the run started from `phase` idle and `run_limit` was `NULL` or `> 0`
(an operator's bounded run in progress). Otherwise — `run_limit=0` (a spent
budget), a non-idle starting phase (residue of an interrupted run), or an
unreadable control row — it restores `NULL` (unlimited, normal continuous
operation). The final log line states the restored value. `paused` is never
touched. (Earlier versions set `run_limit=0` on exit; with nothing re-running the
coordinator, that left the runner logging `Run limit reached (run_limit=0)`
indefinitely and new books never transcribed.)
It is **DB-driven and resumable**: it holds no critical state in memory and
derives everything (current phase, job counts, backlog) from the DB. On restart
it reconciles — if it finds `phase='analyze'`, it finishes Phase B before
starting a new Phase A; if it finds `phase='transcribe'` (a coordinator died
mid-Phase-A) it logs that and starts a fresh Phase A — the startup swap has
already parked the residual budget at `0`, Phase A sets a new one, and a job
the runner still holds `claimed` is waited out by Phase A's `claimed == 0`
check; the exit restores `NULL` as for any interrupted run. If a game starts mid-batch, gpu-arbiter stops the runner
and judge; the coordinator's per-batch yield-check handles re-entry and the
existing stale-job recovery (§1.3) reclaims interrupted jobs.

**Single instance.** Before it reads or writes `runner_control` the
coordinator takes a Postgres advisory lock — `pg_try_advisory_lock` on key
`0x4541524D42544348` ("EARM","BTCH"; distinct from the schema-migration key,
§1.8), session-scoped on one pooled connection pinned for the whole run. If
another coordinator holds it, this one logs `Another earmark batch coordinator
holds the batch lock` and exits **without touching anything**: swapping
`run_limit` or restoring idle would clobber the live batch. The exit code is `0`
by default (an overlapping scheduled run is a clean no-op) and
`--already-running-exit-code N` (0–255) makes it visible instead. The lock is
released only **after** the restore-idle cleanup, so a successor never starts
while the pipeline is still mid-phase. An unlock failure closes the connection
(bounded at 5 s), and a coordinator that dies loses its session, so the lock
never outlives its holder. Because a session lock also vanishes **silently**
when its connection drops, the coordinator re-checks ownership (`pg_locks` for
its own `pg_backend_pid()`) every `--poll-interval`; a failed check cancels the
run and it exits `1` (`batch lock lost mid-run`). Before restoring, the exit
cleanup asks — over a pooled connection, since the lock's own session is
usually what died — whether **another** session now holds the key (`pg_locks`,
`pid <>` the pinned session's backend pid recorded at acquire). Only that
definitive answer skips the restore (logged `NOT restoring idle`): a successor
owns `runner_control`, and resetting `phase`/`run_limit` would clobber its batch
(its own exit restores idle). Lock still ours, or lost but free: restore as
usual (logged). An inconclusive lookup (query error) is retried 3 times with a
short backoff, then the cleanup restores anyway with a warning — a successor
needs a fresh schedule or a manual run to appear, while a skipped restore
leaves the runner budget-gated. This is the one exception to "always restores
idle"; the window it leaves is the single round-trip between the lookup and the
restore writes. Only binaries containing this guard take the lock: an older
`earmark batch` running alongside is not excluded, so don't mix versions.

**Phase A stall bound.** `--phase-timeout` (default `3h`, `0` = unbounded) is a
**no-progress** bound, not a wall clock: the deadline restarts whenever the
queue snapshot moves (`pending`, `claimed`, `done`, `failed` or `run_limit`
changes), so a long batch that keeps transcribing is never cut off. A runner
that claims nothing — its host asleep, the service stopped — would otherwise
hold the run (and a scheduled Job) in Phase A until `activeDeadlineSeconds`;
after `--phase-timeout` without progress the coordinator restores idle and exits
`1` (`transcribe phase timed out`), never moving on to Phase B. Checked once per
`--poll-interval`. The lock heartbeat's checks run on a context detached from
the run's (their own 10 s deadline), so a `SIGTERM` can't cancel a check
mid-query, which would break the pinned session and drop the lock right before
the restore.
The CronJob (§2.7, `batch.enabled`) additionally pins `concurrencyPolicy:
Forbid`; the lock is what covers runs started any other way (a manual
`kubectl create job --from`, a laptop).

**Keep-awake on an idle-sleeping GPU host.** When the runner lives on a host
that sleeps when idle (e.g. a Windows GPU workstation, where `RUNNER_KEEP_AWAKE`
defaults on — §2.4), it holds the host awake through **both** phases:
**transcribe** (while claimable jobs are pending or a job is in flight) and
**analyze** (the runner is parked, but the eval judge on the same host still
needs it up). It releases once the coordinator returns to `phase='idle'` and no
claimable work remains (or the gate makes it unclaimable), so the host can
sleep again.

**Gate (the load-bearing rule):** the runner claims a job only when

```
NOT paused  AND  (run_limit IS NULL OR run_limit > 0)
```

and, in the **same transaction as the claim**, decrements `run_limit` by 1 when
it is non-NULL — so exactly `N` jobs are claimed even if a poll races the write.
The decrement is conditional on a row actually being claimed (an empty-queue poll
must NOT decrement). When `run_limit` reaches 0 the runner declines further
claims (it does **not** also set `paused`; the two axes are independent). The
decrement happens at **claim** time, so a job that is claimed and then fails still
consumes one of the `N`.

A missing row (the Go service not yet initialized) MUST be treated as
**not paused / unlimited** so the runner degrades safely. The gate governs new
claims only; an in-flight transcription always runs to completion.

The Go service exposes these write shapes (see §2.7 Control API):

| Operation | `paused` | `run_limit` |
|-----------|----------|-------------|
| pause     | `true`   | unchanged |
| resume    | `false`  | `NULL` (clears any bound) |
| run N     | `false`  | `N` |
| clear run | unchanged | `NULL` |

resume/run set `run_limit` **before** flipping `paused=false`, so the runner is
never momentarily unbounded.

#### Following the server version — `desired_runner_version_source` (migration 00021)

With `RUNNER_FOLLOW_SERVER_VERSION=true` (§2.4; chart `mcp.runnerFollowServerVersion`)
the server's own release becomes the runner's desired version, so merge → release →
chart/image bump → the runner updates itself, with no re-pin on the runner host. It
is **materialised in `runner_control`**: the runner's self-update above is unchanged
and reads the same `desired_runner_version` / `runner_update_state`.

- **Writer.** `earmark mcp` with the HTTP transport (the deployed pod that also serves
  the runner API; a stdio session never writes) runs one tick at startup and one every
  60 s (`internal/runnerfollow`): one primary-key read of `runner_control`, and a write
  only when the rules below call for one. Only a **release build** follows: the build
  version must be `X.Y.Z` or `vX.Y.Z` (the release workflow stamps the image tag,
  `X.Y.Z`); the tag requested is the git tag `vX.Y.Z`. `dev`, a `-dirty` build, a
  pre-release suffix — anything else — writes nothing (logged once at startup).
- **What it writes.** `desired_runner_version = 'vX.Y.Z'`,
  `desired_runner_version_source = 'follow'`, `runner_update_state = 'requested'`,
  `runner_update_error = NULL`, `runner_update_at = now()` — **never** `paused`,
  `run_limit`, `phase`, `updated_at` or `updated_by`. `updated_by` is the other writers'
  audit column (the batch coordinator, the pause controls), so it is not the
  ownership marker; the source column is.
- **Ownership — an operator request wins.** The operator writes
  (`POST /api/v1/runner/update`, `/actions/runner-update`) set
  `desired_runner_version_source = 'operator'`; a clear sets the version **and** the
  source to `NULL` (state `idle`, except mid-attempt — see "Never mid-attempt"). The
  follower writes only when
  1. no version is desired (`desired_runner_version` NULL/empty — never set, or
     cleared), or
  2. the desired version is the follower's own (`source = 'follow'`) **and** the
     server's tag is a **strictly newer** release than it.

  So an operator's request (a commit SHA to test a branch, an older tag to roll back)
  stands across any number of server releases until it is cleared; after a clear the
  next tick (≤ 60 s) requests the server tag again. A desired version with source
  `NULL` and a value — written by a server predating 00021 — counts as an operator's.
- **No automatic retry loop — a clear is the retry.** Ticks never request the same tag
  twice: once the follower's target ends `failed` (or `success`) no tick touches it
  until the server's release changes or an operator requests something. **Clearing
  re-arms following**: the clear empties the request, so the next tick (≤ 60 s)
  requests the server tag again — the same tag that just failed included (a clear
  while an attempt is in flight re-arms following only once that attempt is past the
  in-flight bound — see "Never mid-attempt"). That is
  deliberate: with following on, "clear" is the operator's "retry the server release",
  not a dismissal. To stop the runner from following, pin a version (or turn
  `RUNNER_FOLLOW_SERVER_VERSION` off) instead of clearing.
- **Never mid-attempt.** While `runner_update_state = 'updating'` and
  `runner_update_at` is younger than **15 minutes** (`db.RunnerUpdateInFlightBound`,
  measured on the database clock) the follower writes nothing — not even into an empty
  request: the runner is fetching / swapping / restarting into its target, and the
  attempt finishes against it. Past the bound the attempt is presumed crashed (a runner
  that dies mid-update never stamps `success` / `failed`), so a stale `updating` does
  not block following forever. Together with the target-scoped stamps above, a release
  landing mid-attempt is requested once the attempt ends, and a failure of the old
  target never marks the new one. **A clear does not lift the guard.** A clear cannot
  stop an attempt the runner already started (it has read its target and is fetching /
  swapping), so `ClearRunnerUpdate` empties the request and its source but, while the
  `updating` stamp is younger than the bound, keeps it — `runner_update_state` stays
  `updating` and `runner_update_at` keeps the attempt's own timestamp (otherwise
  `idle` and `now()`, as before). The follower therefore writes nothing into the
  emptied request mid-swap. The attempt's closing stamp is target-scoped and the
  request is now empty, so it does not land; following resumes (≤ 60 s) once the
  stamp ages past the bound, i.e. at most 15 minutes after the attempt started.
  Meanwhile the API reports `state: updating` with no desired version (the Models page
  shows no update line without a desired version). An operator **request** (not a
  clear) mid-attempt still overrides as before — it sets `requested` outright.
- **Forward only.** Replacing its own target only with a *newer* release keeps two
  replicas of different versions (a rolling update) from flapping the runner between
  them. Rolling the server back therefore does **not** roll the runner back; pin the
  older tag as an operator for that.
- **Concurrency.** The write is a compare-and-set: it applies only if
  `(desired_runner_version, desired_runner_version_source)` still holds what the tick
  read and no attempt is in flight (`INSERT … ON CONFLICT (id) DO UPDATE … WHERE … IS
  NOT DISTINCT FROM … AND NOT <in flight>`; a missing row is created). Any number of
  replicas, a concurrent operator write and an attempt starting between the read and
  the write are safe: at most one write lands, never over an operator's, never
  mid-attempt. A failed tick is logged and retried on the next interval.
- **Success marking is unchanged.** The runner stamps `updating` → `success` |
  `failed` exactly as above (target-scoped); the source column is carried through
  untouched.
- **Rollout — every writer first.** Turn `RUNNER_FOLLOW_SERVER_VERSION` on only once
  **every** `earmark mcp` replica (every server that serves `POST /api/v1/runner/update`
  or the dashboard) runs a release that has it, i.e. ≥ the one that added migration
  00021. A server predating 00021 writes `desired_runner_version` without touching
  `desired_runner_version_source`, so an operator request made through it over a
  follower-owned target keeps the `follow` marker and the follower can overwrite it
  (operator precedence lost). The follower narrows this where it can: a value under a
  `follow` marker that is not a `vX.Y.Z` release tag (a commit SHA) is one it could
  never have written, so it is treated as a legacy writer's (an operator's) and left
  alone. An older **release tag** pinned through a legacy server, though, is
  indistinguishable from the follower's own target and is replaced by the newer
  server release. Enable following in
  a separate change after the upgrade has rolled out. The chart's mcp Deployment is
  single-replica by default; its rolling update overlaps the old and new pod briefly,
  and the follower's first write happens only after the new pod's startup tick, so the
  only exposure is an operator write through the old pod in that overlap window.
- **Readers.** `GET /api/v1/asr/control` returns `desiredRunnerVersionSource`;
  `GET /api/v1/status` and `POST /api/v1/runner/update` return `runnerUpdate.desiredSource`
  (§2.12); the Models page notes "(following the server release)". The runner logs the
  source when it starts an update; its decision does not depend on it, so runners that
  predate 00021 follow too.

**What does not follow.** Self-update replaces `runner/runner.py` and nothing else.
Everything the runner host's deployment tooling installs stays at whatever that tooling
last applied: the Python venv and its packages (a `runner.py` that needs a new
dependency cannot self-update into it — its `--self-check` fails the import and the
update ends `failed`, the running file untouched), the gpu-arbiter gate helper, the
stop/reap helpers, and the service wrapper's configuration and environment.

#### Parking between windows

The runner parks when **paused OR phase='analyze' (any non-GPU phase)** — at
the gate between jobs and, for a chunked job, **between windows** (the checkpoint keeps the
finished windows; the job is released with its attempt refunded, as on a stop, and the next gate
parks). A park therefore costs at most one window. This applies to `paused` too: pausing
stops a long job at its next window boundary (≤ `ASR_CHUNK_WINDOW_SECONDS` of audio) instead
of after the whole file; it resumes from the checkpoint on unpause. Two cases still finish
before parking: a single-pass file (at or under `ASR_CHUNK_THRESHOLD_SECONDS`, one window
anyway), and a chunked job whose checkpoint is disabled or failed to save — parking without one
would discard the finished windows, so a flapping gate could cycle the job with no progress.
A park refunds the job's **attempt** but not `run_limit`: the claim
decremented it, so a bounded run (`earmark batch`) spends one more unit when the parked job is
claimed again — a bounded run counts claims, not books. A runner reads the control row
defensively: a missing row or a read error is the defaults (not paused, `phase` `idle`).

The gpu-arbiter gate helper beside the runner reads `gpuParked` and
`heartbeatAgeSeconds` from `GET /api/v1/asr/control` (§2.12.3). Its `resume`
transition is kept as a compatibility no-op (`POST /api/v1/asr/arbiter/resume`,
§2.12.3).

#### GPU phase control + self-parking — `runner_control.phase`

To let a single GPU host **time-share** between the ASR model and a (future)
eval-judge LLM, `runner_control` carries an optional `phase` column. It is
**additive** — the runner reads it defensively, so a deployment whose DB does not
yet have the column (or row) behaves exactly as before. The runner never creates
or writes `phase`; a future coordinator/Go service owns those writes.

```sql
-- additive columns (not created by the runner; a separate migration adds them):
ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS phase TEXT;
ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS runner_gpu_parked BOOLEAN;
```

`phase` is the **request** (coordinator → runner). `runner_gpu_parked` is the
**acknowledgement** (runner → coordinator): whether the model is, right now,
actually off the GPU. The runner owns this column and no one else writes it —
the mirror image of `phase`.

It exists because a request is not a result. A coordinator that sets
`phase='analyze'` has asked a tenant to step off the card, but "asked politely"
is not "the card is free" — the runner parks only **between jobs**, so an
in-flight transcription keeps the GPU until it finishes. Without an
acknowledgement the coordinator can only trust the request blindly (and hand the
GPU to something else on top of a tenant that never left) or wait out a timeout
and stop the service anyway — throwing away the in-flight job the cooperative
hand-off exists to protect.

Phase values **as the runner interprets them**:

| `phase` | Meaning to the runner | GPU model |
|---------|-----------------------|-----------|
| `NULL` (absent column/row too) | normal, continuous operation (today's behavior) | **on GPU** |
| `'idle'` | no special directive | **on GPU** |
| `'transcribe'` | ASR phase — the runner may use the GPU | **on GPU** |
| `'analyze'` | judge phase — the runner must step off the GPU | **parked to CPU** |
| any other value | unrecognised → fail safe (treat as "do not use the GPU") | **parked to CPU** |

**Self-parking rule.** Between jobs — and between the windows of a chunked job, which then
parks (see "Parking between windows" above) — the runner decides:

```
park the model OFF the GPU  iff  paused  OR  phase NOT IN (NULL, 'idle', 'transcribe')
```

When parking, the runner moves its model to host RAM (`asr_model.cpu()` +
`torch.cuda.empty_cache()`) — parking weights in RAM in seconds, **not** a
from-disk reload — so the freed VRAM is returned to the driver for the judge.
When it becomes active again (not paused **and** phase in NULL/`idle`/`transcribe`)
it restores the model (`asr_model.cuda()`). The transition fires **only on a state
change** (the runner tracks its parked/loaded state), so a steady-state poll does
no redundant `.cpu()`/`.cuda()`. While parked, the runner skips claiming entirely.
A restart while parked simply loads fresh on startup (no special recovery). A
missing `phase` column/row, or any read error, degrades to `'idle'` (model stays
on the GPU).

This is independent of `paused`/`run_limit`: `paused=true` always parks (and
declines claims); `phase` adds the `'analyze'` axis for GPU hand-off without
pausing the broader pipeline semantics.

**Acknowledgement — `runner_gpu_parked`.** After applying (or failing to apply)
the park/unpark, the runner stamps this column with the state it actually
reached:

| value | meaning to a coordinator |
|---|---|
| `true` | the model is off the GPU and its VRAM has been returned to the driver |
| `false` | the model is on the GPU — including when a park was requested but **raised** |
| `NULL` / column absent | this runner has not stamped yet, or predates the column — treat as **not parked** |

Two properties a consumer may rely on:

- **`true` is only ever published after a park that succeeded.** A `park()` that
  raised is stamped `false`, because the model may still be resident; a
  coordinator that read `true` there would free the card on paper while a tenant
  still held it. The reverse error (`false` while actually parked) costs only a
  redundant escalation, so the asymmetry is deliberate.
- **Absent is not parked.** A missing column, missing row, or un-stamped runner
  must read as "still on the GPU", so a deployment that has not migrated yet
  degrades to the pre-existing behaviour rather than to a false all-clear.

Stamping is best-effort and never disturbs the claim path: if the column does not
exist the write is swallowed, exactly as the `phase` read is.

A coordinator's hand-off is therefore: set `phase='analyze'` → poll
`runner_gpu_parked` until `true` → use the GPU; and on the way back, set `phase`
to `'idle'`/`'transcribe'` (or `NULL`). If the poll does not go `true` within the
coordinator's budget, the tenant is still working and the coordinator must decide
whether to keep waiting or stop the service outright — the acknowledgement makes
that a *decision* rather than a guess.

#### Operator requeue (out-of-band, `earmark requeue`)

In addition to the runner/service transitions above, an operator may move a job
**back** to `pending` to redo it. This is the only sanctioned way a `done` or
`failed` job returns to `pending`. It is always operator-initiated (never the
runner) and is transactional:

- **Re-transcribe** (requeue = archive, then re-judge). In **one transaction**,
  in this order:
  1. `UPDATE transcription_jobs SET status='pending', attempts=0, error=NULL,
     claimed_by=NULL, claimed_at=NULL … RETURNING id, file_path` — the selector
     (path substring, `--failed`, one id, one book dir). Every later step is
     keyed on the returned job ids, so all entry points behave identically.
  2. **Lock the transcripts**: `SELECT 1 FROM transcripts WHERE job_id =
     ANY($1) FOR UPDATE`. This conflicts with the `FOR KEY SHARE` lock the
     foreign-key check takes on every finding `INSERT` (a judge run, a human
     direct edit), so concurrent writers are serialized: an insert already in
     flight commits first and is archived by step 3; one that starts later
     blocks until the requeue commits and then fails with a foreign-key
     violation. Without it, a finding committed between steps 3 and 4 would
     survive as a live-looking row with no transcript.
  2a. **Archive the transcripts** (migration 13): `INSERT INTO
     transcript_archive … SELECT … FROM transcripts t LEFT JOIN run_metrics m
     ON m.job_id = t.job_id WHERE t.job_id = ANY($1)` — every transcripts
     column (metadata, `raw_text`, `segments`, the asr `recipe_id` and runner
     provenance), the transcript's `created_at`, and the job's whole
     `run_metrics` row as jsonb (`to_jsonb`, NULL when it has none);
     `archived_reason = 'requeue'`, `archived_by` = `earmark.actor`.
     The ASR pass being replaced is kept, not lost. Before it, once,
     `db.SetEventContext(actor, reason='requeue')` attributes the archive and
     step 3's transitions: the actor is the caller's (`db.WithActor` —
     `mcp:dashboard` for the buttons, `cli:requeue` for the CLI), else
     `system`, so `archived_by` is never NULL.
  3. **Archive the findings**: every `transcript_findings` row of those jobs'
     transcripts moves to `patch_state='superseded'` with `superseded_at=now()`
     (§2.17). This includes human decisions — `accepted`, `applied`, `rejected`,
     `reverted` and `origin='human'` corrections — which are archived, **never
     deleted**. The from-states are derived from `patch.CanTransition`.
  4. Delete the transcripts. `transcript_chunks` cascade; the findings keep
     their rows and get `transcript_id = NULL` through the foreign key's
     `ON DELETE SET NULL`. Step 3 must come first: afterwards the findings can no
     longer be found by transcript. Their `origin_transcript_id` (migration 13,
     never nulled) still names it, and joins to
     `transcript_archive.transcript_id`.
  5. Delete the jobs' `run_metrics` rows. Required because requeue *updates* the
     job row rather than deleting it, so `run_metrics → transcription_jobs ON
     DELETE CASCADE` never fires; left in place, the row would describe the
     now-deleted transcript and keep its `eval_finished_at` latch.

  The runner then re-processes the job like any pending job, and the **new
  transcript is judged fresh**: it has a new id, so it has no findings (the eval
  dedupe keys are per transcript, live findings only), nothing to replay, and a
  clear eval latch.
  Superseded findings stay readable for audit and the bench
  (`list_transcript_corrections state=superseded`). The CLI
  (`earmark requeue <substr>` / `--failed`), the dashboard buttons
  (`/actions/requeue`, `/actions/retry-failed`, `/actions/book-requeue`) all go
  through this one code path (`db.requeue`).
- **Re-embed only** (`--reembed`): delete the matching rows in
  `transcript_chunks` and leave `transcripts`/`transcription_jobs` — and the
  findings — untouched. The Go worker re-embeds on its next poll (it selects
  transcripts with no chunks). Use after an embedding model or `CHUNK_SIZE`
  change — no re-transcription. Findings are **not** superseded: the transcript
  they describe still exists. Their `chunk_id` no longer names a live chunk, but
  the overlay is keyed by transcript and `chunk_index` and guarded by the chunk
  hash, so accepted/applied corrections replay onto a rebuild that reproduces the
  same chunk text, and are retired as `stale` (`chunk_changed`) when it does not
  (e.g. after a `CHUNK_SIZE` change). Re-anchoring findings to re-chunked text is
  the re-anchor pass's job, not requeue's.

A re-embed regenerates every chunk: the same `chunk_index` can now hold
different text — under the same deterministic id (`ChunkUUID(transcript_id,
chunk_index)`) or a new one — and a `CHUNK_SIZE` change also moves the
boundaries. Either way the kept findings' anchors are orphaned (the hash, not
the id, is what proves an anchor current). Run `earmark reanchor` once the
worker has rebuilt the chunks (§2.17 "Re-anchoring"); until it runs, replaying
an old finding retires it as `stale`. A re-transcribe needs no re-anchor: its
findings are superseded and the new transcript is judged fresh.

**Rolling back migration 13 refuses to destroy the archive.** Its Down drops
`transcript_archive`, which after any requeue holds the only copy of the
replaced transcripts' `raw_text`, `segments` and `run_metrics`. Down raises
an exception while the table has rows, unless the session running it sets
`earmark.allow_data_loss = 'on'` (e.g. `PGOPTIONS='-c
earmark.allow_data_loss=on'`, or `ALTER DATABASE … SET` before and `RESET`
after). Back the table up first.

**Lock order.** A requeue locks the transcripts (step 2), then **every**
finding of those transcripts in id order — superseded ones included, because
`ClearEmbeddingStale` may hold any replayed id — (step 3 is `WITH lk AS
(SELECT id … ORDER BY id FOR UPDATE) UPDATE … FROM lk WHERE … AND
patch_state = ANY(from-states)`), then the chunks through the delete's
cascade. Every other
multi-finding writer (the dashboard clear, `SetPatchStateBulk`,
`ApplyDecisions`, `ClearEmbeddingStale`) also takes findings in id order and
before chunks, so a requeue racing them queues instead of failing with a
deadlock (40P01).

**The `transcript_findings.transcript_id` foreign key** (migration 5).
`REFERENCES transcripts(id) ON DELETE SET NULL`, so a finding can never point at a
transcript that does not exist. Before it existed, requeue left findings
orphaned (no FK); migration 5 archives any such orphans as `superseded` (with
`transcript_id = NULL`, `superseded_at` NULL — when their requeue happened was
never recorded) before adding the constraint, validated in the same
transaction (live 2026-10-06: 0 orphans of 32,337 findings, so validation is a
millisecond index anti-join). The FK deliberately does **not** cascade: a
transcript delete must never delete a human decision.

A NULL `transcript_id` therefore always means "archived by a requeue", and the
database enforces it: `CHECK (transcript_id IS NOT NULL OR patch_state =
'superseded')` (`transcript_findings_null_transcript_superseded`). A transcript
`DELETE` that would leave a live finding behind — any delete other than
requeue's, or a requeue that missed a row — fails instead of orphaning it.
Together with the row lock in step 2, an `INSERT` of a finding for a transcript
that a requeue is replacing either lands first and is archived, or fails with a
foreign-key violation once the requeue has committed. The migration sets
`lock_timeout = '5s'`: its `ALTER`s hold `ACCESS EXCLUSIVE` on
`transcript_findings` for the transaction, and behind a long reader they would
otherwise queue and stall every later reader; a timed-out migration fails the
process start, which retries it.

### 1.5 Per-run observability — `run_metrics` table

One row per job capturing telemetry across the whole run (probe → transcribe →
embed). It is **additive**: nothing in §1.1–§1.4 or §3 depends on it, and a
missing row never blocks the pipeline. Four independent writers each UPSERT
**only their own slice** of columns keyed on `job_id`, so they never clobber
each other (the Go monitor, the Python ASR runner, the Go embed worker, and the
Go eval layer):

```sql
CREATE TABLE IF NOT EXISTS run_metrics (
  job_id UUID PRIMARY KEY REFERENCES transcription_jobs(id) ON DELETE CASCADE,
  audio_bytes BIGINT, audio_channels INT, audio_sample_rate INT, audio_codec TEXT, audio_format TEXT,
  transcribe_started_at TIMESTAMPTZ, transcribe_finished_at TIMESTAMPTZ, asr_model TEXT, compute_type TEXT,
  runner_host TEXT, chunked BOOLEAN, n_windows INT, char_count INT, word_count INT, segment_count INT,
  embed_started_at TIMESTAMPTZ, embed_finished_at TIMESTAMPTZ, embed_model TEXT, embed_chunk_count INT,
  embed_prompt_tokens INT, embed_total_tokens INT,
  -- Eval slice (the LLM judge — a fourth column-selective writer). All nullable,
  -- best-effort. eval_finished_at IS NOT NULL is the per-job eval-completion marker.
  eval_started_at TIMESTAMPTZ, eval_finished_at TIMESTAMPTZ, eval_model TEXT,
  eval_chunks INT, eval_skipped INT, eval_findings INT,
  -- Eval failure record (latch-only-on-success): set by a judge run that could
  -- not evaluate every chunk; cleared by the next successful run.
  eval_failed_at TIMESTAMPTZ, eval_failed_chunks INT, eval_error TEXT,
  -- Model(s) the judge endpoint reported serving (vs eval_model = requested).
  eval_resolved_model TEXT,
  -- ASR backend descriptor (§2.13). All nullable, runner-owned, best-effort.
  asr_family TEXT, asr_runtime TEXT,
  caps_applied JSONB, caps_requested JSONB, caps_skipped_reason JSONB,
  mean_word_confidence FLOAT8,
  -- Nemotron drop guard outcome (§2.22, migration 29). Runner-owned, nullable.
  asr_guard JSONB CHECK (asr_guard IS NULL OR jsonb_typeof(asr_guard) = 'object'),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

**All columns are nullable** (except the PK and `created_at`/`updated_at`). Each
writer UPSERTs via `INSERT … ON CONFLICT (job_id) DO UPDATE SET <its cols>=EXCLUDED…, updated_at=now()`.

The six ASR backend-descriptor columns (`asr_family`, `asr_runtime`,
`caps_applied`, `caps_requested`, `caps_skipped_reason`, `mean_word_confidence`)
are **additive and nullable** — added via `ADD COLUMN IF NOT EXISTS` in the Go
service's schema-init, so an existing prod table gains them with no migration
ceremony. They are written **only** by the Python ASR runner, and only as a
**SHOULD** (see below): the existing single NeMo runner that writes none of them
stays fully contract-compliant — the columns simply stay NULL and the dashboard
renders them as "unknown", never an error. **This is the back-compat guarantee:
no breaking change.** Their shapes and the capability vocabulary are defined in
§2.13.

`asr_guard` (migration 29) is the Nemotron drop guard's per-job outcome
(§2.22 "Outcome record"): a JSON object, NULL for every job a runner without
`ASR_NEMOTRON_ENABLED` completes. It rides in the complete's `metrics` as
`asrGuard`, so it is best-effort like the rest of the slice (a bad value drops
the metrics, never the transcript) and a requeue archives it with the whole
`run_metrics` row (§1.4).

#### Column ownership (which writer writes which columns)

| Writer | When | Columns it writes |
|--------|------|-------------------|
| **Go monitor** | at enqueue (file size from `os.Stat`) | `audio_bytes` |
| **Python ASR runner** | after transcribing | `audio_channels`, `audio_sample_rate`, `audio_codec`, `audio_format`, `transcribe_started_at`, `transcribe_finished_at`, `asr_model`, `compute_type`, `runner_host`, `chunked`, `n_windows`, `char_count`, `word_count`, `segment_count`; **SHOULD also** `asr_family`, `asr_runtime`, `caps_applied`, `caps_requested`, `caps_skipped_reason`, `mean_word_confidence` (the §2.13 backend descriptor); `asr_guard` only with `ASR_NEMOTRON_ENABLED` (§2.22) |
| **Go embed worker** | after `transcript_chunks` insert | `embed_started_at`, `embed_finished_at`, `embed_model`, `embed_chunk_count`, `embed_prompt_tokens`, `embed_total_tokens` |
| **Go eval layer** | after the in-pipeline judge runs over a transcript's chunks (`EVAL_IN_PIPELINE`), or `earmark eval --backfill-*` judges one | success: `eval_started_at`, `eval_finished_at`, `eval_model`, `eval_resolved_model`, `eval_chunks`, `eval_skipped`, `eval_findings` (and clears the failure record); failure: `eval_failed_at`, `eval_failed_chunks`, `eval_error` only |

**Eval slice + completion marker.** `eval_finished_at IS NOT NULL` is the
**per-job eval-completion marker** — a job has been judged iff its `run_metrics`
row has a non-NULL `eval_finished_at`. Eval coverage is thus a real ratio
(`COUNT(eval_finished_at) / COUNT(done jobs)`) rather than a findings-row count
(a clean job has 0 findings but is still "evaluated"). `eval_model` is the judge
model id; `eval_chunks`/`eval_skipped`/`eval_findings` are the run's
`ChunksEvaluated`/`ChunksSkipped`/`FindingsFound` — except under a judge pass
(`--backfill-* --write`, `--rejudge --write`, the worker against the real
database), where `eval_findings` is the number of rows THIS run inserted: a
resumed or repeated run whose findings were already stored by the same recipe
writes `0`. The full count is on the pass: `judge_passes.findings_kept` plus
`dropped->'already_recorded'` (§2.15 "Lineage"). The eval slice is written
**only by the per-job paths** — the in-pipeline judge (`EVAL_IN_PIPELINE`) and
the `earmark eval --backfill-*` sweeps — where the chunk set maps cleanly to one
job (`job_id`).

**Latch only on success.** `eval_finished_at` is written **only when the judge
evaluated every chunk of the transcript AND its findings were stored**. A run
that skipped any chunk (endpoint error, a single request hitting the judge's
per-call deadline — `--call-timeout`, default 180 s —, a reply that is not
valid findings JSON, …) or failed to store its findings does **not** latch:
it records `eval_failed_at` (when), `eval_failed_chunks` (how many chunks it
could not judge — all of them when the findings write failed) and `eval_error`
(the first judge error / the persist error, ≤500 chars) and leaves the eval
success columns alone, so a failed re-judge of an already-latched job never
erases that job's earlier successful run. Its partial findings are still
inserted (advisory signal is not discarded); the re-judge paths skip findings
the same judge recipe already recorded for the transcript, so a retry never
doubles them (§2.15 "Re-judge"). A shutdown
mid-judge records nothing. The next successful run latches and clears the three
failure columns. Rationale: a latched job is never re-judged, so a failure
latched as done (the pre-fix behavior) was lost for good.

**No hot retry loop.** The pipeline never retries a failed judge run by itself:
the gated eval pass selects only jobs with **neither** `eval_finished_at` nor
`eval_failed_at`, so a failed job leaves its selection after one attempt. Retries
are operator-driven and bounded: `earmark eval --backfill-unevaluated` (selects
`eval_finished_at IS NULL`, which includes recorded failures) and `earmark eval
--backfill-eval-errors` (§2.15), both with `--limit`. If the outcome itself
cannot be written (latch or failure record — e.g. `run_metrics` unavailable),
the job is still unattempted and will be re-selected, so the gated loop backs
off for the poll interval instead of draining a "full" batch immediately. The **standalone** `earmark eval` / `/actions/eval*`
paths evaluate a whole book (many jobs) or a library-wide sample, so they do
**not** write the per-job `run_metrics` eval slice (the mapping to a single job
is ambiguous); they emit a `pipeline_events` `stage='eval'` row instead (§1.7).

**`eval_finished_at` as the embed gate (`EVAL_GATES_EMBED=true`).** When
`EVAL_GATES_EMBED` is enabled, `eval_finished_at IS NOT NULL` is **the latch
that allows a transcript to be embedded**: the embed pass selects only transcripts
whose `run_metrics.eval_finished_at IS NOT NULL` (eval'd) — **or whose judge
attempt failed (`eval_failed_at IS NOT NULL`)** — AND have no chunks (not yet
embedded). Under this gate the invariant is `embedded ⟹ judge attempted`: a
transcript is never searchable until the judge has run on it. The gate **fails
open** on a judge failure — exactly as it did before latch-only-on-success, when
the failure was latched as done — so a judge outage never blocks search; the
difference is that the failure now stays visible and re-judgeable. Column ownership is
preserved — the eval pass writes `eval_finished_at` (its column), the embed pass
writes the embed slice, the runner writes the transcribe slice; no clobber.

**Deterministic chunk UUIDs (gated mode).** When `EVAL_GATES_EMBED=true`, chunk
UUIDs are derived as **UUIDv5 over the namespace `earmark-chunk-v1` (a fixed
UUID) and the string `<transcript_id>/<chunk_index>`**. This is the correctness
invariant: the eval pass chunks the transcript to judge it, and the embed pass
re-chunks the same transcript to embed it. Because both passes use the same
deterministic function over the same inputs (segments + `CHUNK_SIZE`), they
produce identical chunk sets and identical UUIDs — findings written in the eval
pass (referencing those UUIDs) correctly point to the chunk rows the embed pass
inserts. Without determinism, the two passes would generate different random UUIDs
and findings would be orphaned (referencing chunk IDs that were never inserted).
UUIDv5 is idempotent under retry: re-running either pass regenerates the same
IDs. The `transcript_chunks` table's `UNIQUE(transcript_id, chunk_index)`
constraint catches any divergence at insert time (it would be an impossible
double-insert of the same chunk, not a silent mismatch).

**Backfill (`earmark eval --backfill-unevaluated`).** When transitioning an
existing deployment from ungated to gated (`EVAL_GATES_EMBED=true`), the
~embedded-but-never-judged corpus needs a one-time backfill. The command selects
done jobs whose `eval_finished_at IS NULL` **regardless of embed state** (so it
covers the ~790 already-embedded tracks, any job whose judge run failed, and
everything embedded while `EVAL_IN_PIPELINE=false`), judges them, and writes
`eval_finished_at` (on success — see "Latch only on success"). It walks the
selection in keyset pages of 32 (`ORDER BY created_at, id`), never loading the
whole backlog's `segments` at once. It is read-only over transcripts: it only INSERTs findings and
UPSERTs the eval `run_metrics` slice — it does NOT re-embed or touch
`transcript_chunks`. After the backfill, `embedded ⟹ eval'd` holds for the
existing corpus, matching the invariant the gate enforces going forward. The
command respects `--sample` / batch bounds to control cost. See `earmark eval
--backfill-unevaluated --write` (§2.15 and `earmark eval --help`).

The new runner-owned columns join the runner's existing single UPSERT slice — no
clobber risk, since they are columns no other writer touches. Populating them is
**SHOULD, not MUST**: a runner that omits them is still compliant (the columns
stay NULL). When the runner declines a *requested* capability it
SHOULD record `applied=false` for that key in `caps_applied` and a short
human-readable reason under the same key in `caps_skipped_reason` — that
honest-degradation record is the entire point of the backend descriptor (e.g.
NeMo Parakeet-TDT seeing a bias list but declining boosting because TDT word
timestamps break under it). `mean_word_confidence` is written only when the model
emits per-word scores; NULL otherwise.

Rules:
- Every write is **best-effort** — a `run_metrics` failure MUST NOT fail the
  underlying enqueue/transcribe/embed. Writers log and continue.
- The Go service creates the table in its schema-init transaction, so it exists
  before the runner ever writes; the runner's UPSERT is still defensive (treats a
  missing table/row as a no-op-equivalent best-effort write).
- **Token mapping (embed worker):** `embed_total_tokens` is the **authoritative**
  count — the Go service tokenizes the embedded chunk texts locally with the same
  tokenizer the chunker uses, because Ollama does not reliably populate `usage`
  for embeddings. It is written **only when every chunk tokenizes successfully**;
  if any chunk fails to tokenize the column is left **NULL = unknown** (a partial
  sum is never stored, since it would be indistinguishable from a complete count),
  and the worker logs a warning naming the failed-chunk count. Consumers must
  treat NULL as "unknown", not zero. `embed_prompt_tokens` stores the
  provider-reported `usage.prompt_tokens` only when non-zero, and is left NULL
  otherwise.
- `chunked` / `n_windows` describe the runner's chunked-vs-single-pass inference
  (driven by `ASR_CHUNK_THRESHOLD_SECONDS`, §2.4), not the Go embed chunking.

### 1.6 Per-book enrichment — `book_metadata` table

One row per **book directory** (`book_dir = filepath.Dir(file_path)` of any
track under the book). It is **additive** — nothing in §1.1–§1.5 or §3 depends
on it, and a missing row never blocks the pipeline. Writer: **Go monitor**, at
enqueue time via `MetadataProvider.Lookup`. Readers: the Python ASR runner reads
`bias_terms` to drive NeMo word-boosting; the **Go MCP read path** reads
`chapters` and `series` (see below); the **eval judge**, when opted in to
`judge@v3`, renders its Book record block from the row (§2.15 "Book context").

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
  -- ABS catalogue enrichment (additive, nullable; ADD COLUMN IF NOT EXISTS).
  description TEXT,
  genres      TEXT[],
  isbn        TEXT,
  -- ASIN identity (migration 00006, additive, nullable).
  asin_source     TEXT CHECK (asin_source IN ('dir', 'filename', 'embedded_tag')),
  identity_status TEXT CHECK (identity_status IN ('exact', 'conflict')),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

#### Identity: where the ASIN comes from

The ASIN is taken from, in order: the **directory** (`[B0…]` in the book
directory path), the **filename**, then the **ASIN tag embedded in the audio**,
which the ASR runner reads with ffprobe (the Go image has none) and reports in
`transcripts.embedded_asin` (§1.2). The embedded tag is the least trusted
source, so a record found through it is used only when it names the same book
as the path (`library.SameBook`):

- **Titles, two-way.** Titles are normalized (lower-cased, punctuation and
  bracketed ids stripped, stopwords and the authors' name tokens dropped) and
  compared in a few forms: whole, with series groups such as `(The Expanse,
  Book 1)` removed, the part after the last colon (a series prefix: `Red
  Rising: Golden Son`), and the part before the first colon only when what
  follows is a series marker (`Children of Dune: Dune Chronicles, Book 3`).
  Some pair of forms must cover **at least 80% of each title's tokens in both
  directions** — so a series sibling (`Dune` vs `Dune Messiah`), a subset
  (`Hail Mary` vs `Project Hail Mary`) or another product (`Fourth Wing (1 of
  2) [Dramatized Adaptation]`) does not match. A record with a plain subtitle
  the path lacks reads as a conflict: the safe direction.
- **Authors.** When both the record's and the path's author are known they must
  share a name token (`Frank Herbert` matches `Frank Herbert, Brian Herbert`).

On a mismatch the record is **not** used: the
book keeps its path metadata, no ASIN, and `identity_status = 'conflict'`
(logged). So an ASIN typo or a reused tag can never attach another book's
description and chapters.

| `identity_status` | Meaning |
|---|---|
| `exact` | The catalogue (ABS) record was matched by ASIN (`asin_source` says from where). |
| `conflict` | The embedded tag named a record that is not this book; it was not used. |
| NULL | Not resolved against a catalogue: local-only (no ASIN anywhere — e.g. Libro.fm books), path-only provider, or not looked up since 00006. |

`asin_source` and `identity_status` are written as a pair whenever a lookup
resolves identity. A **conflict also clears** the catalogue columns (`asin`,
`description`, `chapters`, `genres`, `isbn`, `narrator`, `series`), so data an
earlier match attached never survives under a conflict. A lookup that resolves
nothing (path-only, ABS unreachable) keeps the last outcome.

The embedded tag only exists once a **provenance-aware runner** (migration
00006) has transcribed the file: `transcripts.embedded_asin` is written only at
transcription time, so transcripts made before the runner update have no tag,
and nothing re-probes old files (`earmark backfill-metadata` finds no tag for
them; re-transcription would). For files that do have one it is applied (a) by
the Go worker right after it stamps the transcript (§1.9) — it re-runs the
book's metadata lookup, unless the path already carries an ASIN — and (b) by
`earmark backfill-metadata`. Only these write paths consult it; the hot read
paths (search, dashboard) build providers without it and read the stored
result.

#### Column ownership

| Writer | When | Columns it writes |
|--------|------|-------------------|
| **Go monitor** | at every enqueue (via `db.UpsertBookMetadata`) | `title`, `author`, `bias_terms`, `source` |
| **Go monitor — ABS path** | when METADATA_PROVIDER includes ABS | `narrator`, `series`, `asin`, `chapters`, `description`, `genres`, `isbn`, `asin_source`, `identity_status` |
| **Go worker** | after stamping a transcript with an `embedded_asin` | re-runs the monitor's lookup for that book (same columns) |

#### Column readers

| Reader | When | Columns it reads |
|--------|------|------------------|
| **Python ASR runner** | before each transcription | `bias_terms` (NeMo word-boosting) |
| **Go MCP layer** | per search-result book (`db.loadBookContext`, cached per `book_dir`) | `chapters`, `series` |
| **Go MCP layer** | `list_books` (LEFT JOIN on `book_dir`) | `series` |
| **Go eval judge** (only under the opt-in `judge@v3`, §2.15 "Book context") | once per judge run, before the first call (`db.GetBookRecords`, ≤256 dirs per query) | `asin`, `title`, `author`, `narrator`, `series`, `chapters`, `description`, `bias_terms` |

`chapters` and `series` are read in a **single** `SELECT chapters, series FROM
book_metadata WHERE book_dir = $1` per distinct book directory in a result set,
cached for the rest of that set — never per row.
These per-book reads run only **after the search's own result set has been
read to the end and closed**, never while it is open. An open result set holds a
pool connection and each follow-up read acquires another, so reading inside the
row loop made every search hold two connections at once — and a burst of more
concurrent searches than the pool has connections deadlocked it (2026-11-01:
~22 scoped searches against the default 16-connection pool drained it until a
restart). The metadata-provider lookup for each row is likewise done after the
result set is closed. A failed per-book read is nonfatal (the row just carries
no chapter label/series/checksum), **except** when the search's context has
ended: then the search fails with that context error instead of returning rows
silently stripped of their enrichment.

**`series` format:** a comma-joined list of `Name #Sequence` entries, because a
book can belong to several series — e.g. `"Dune #2, The Dune Sequence #13"`. The
`#Sequence` part is optional (a membership with no declared position), and the
sequence is **not** necessarily an integer: novellas are commonly `#1.5`, and
non-numeric positions are legal. `metaprovider.ParseSeries` splits this into
`[]SeriesRef{{Name, Sequence}}` with **Sequence typed as a string** so no real
value is truncated or rejected. A series name containing a comma is
indistinguishable from the separator — an accepted limitation, since ABS joins
memberships with `", "`.

`bias_terms` is derived by `metaprovider.DeriveBiasTerms(meta)` inside
`db.UpsertBookMetadata` at every call — both at enqueue time (monitor) and
during a metadata backfill (`earmark backfill-metadata --yes`). It is
always written (never COALESCE-guarded), so a richer metadata source
(e.g. ABS providing series/narrator) triggers a re-derive of bias terms on
the next enqueue or backfill call.

**Key choice — `book_dir` as primary key:** the monitor groups files by
`book_dir = filepath.Dir(file_path)` (one row per book directory, not per
track). This is the same granularity the rest of the pipeline uses for
per-book queries, and it lets the runner derive the key from a job's
`file_path` with a single `filepath.Dir` call.

Rules:
- Every write is **best-effort** — a `book_metadata` failure MUST NOT fail
  enqueue. The monitor logs and continues.
- The UPSERT is column-selective for ABS enrichment columns (narrator, series,
  asin, chapters, description, genres, isbn, asin_source, identity_status) so a PathProvider call can never
  clobber ABS-sourced data: a NULL/empty value keeps the stored one, while a
  non-empty value from a re-lookup (the monitor at enqueue, or `earmark
  backfill-metadata --yes`) **overwrites** it — that is how the enrichment is
  refreshed. `description` is the ABS publisher blurb stored verbatim (it may
  contain HTML); `genres` is the ABS genre list (blank entries dropped; an empty
  list is NULL); `isbn` is the ABS `isbn` field. No reader consumes these three
  yet — they are stored for later enrichment work.
- **Enrichment never clears a field — except on an identity conflict** (see
  above). Because every ABS enrichment column (narrator, series, asin,
  chapters, description, genres, isbn) is otherwise `COALESCE`-guarded, a
  lookup can only add or overwrite values, never remove one: if ABS later drops a genre list or blanks a description, the stored value
  stays. Clearing one takes a manual `UPDATE book_metadata SET <col> = NULL`
  (then a re-lookup repopulates whatever ABS still has).
  `bias_terms` is always overwritten (not COALESCE-guarded) so an improved
  metadata source is reflected on the next write.
- `chapters` is nullable and left `NULL` when no ABS provider is configured.
- **`chapters` times are BOOK-ABSOLUTE.** Each entry is
  `{Index, Title, StartSec, EndSec}` (plus an optional `RawTitle`, see below) with `StartSec`/`EndSec` measured from the
  start of the **whole book** (all tracks concatenated in play order) — that is
  what Audiobookshelf's `media.chapters` reports. This is a *different time base*
  from `transcript_chunks.start_sec`, which is track-relative (§3); readers must
  add the track's book offset before mapping a chunk into this list (§2.2.1).
- **`chapters` titles are cleaned of filename debris** by
  `metaprovider.CleanChapterTitles`. ABS derives chapter titles from track file
  names when a book has no embedded chapter metadata, so they arrive as
  `"<N> - <Book>: <chapter>"` (e.g. `"12 - Project Hail Mary: Chapter 11"`) or as
  a raw filename `"<Book> [<ASIN>] - <NN> - <chapter>[ (<k>)]"`. The cleaner strips
  the `<N> - ` track number only when **every** chapter carries one equal to its
  1-based position, strips the `<Book>: ` segment (and an immediate repeat of it)
  only when every chapter shares it, and strips the filename form only on a
  bracketed catalogue id followed by ` - <digits> - `; real titles such as
  `"1984: Part One"`, `"0000"` or a list of genuine `"Part I: …"` titles are left
  alone, and a strip that would leave an empty title is skipped. Cleaning runs
  **at ingest** (`mapABSChapters`, so a lookup stores clean titles) **and on
  read** (`db.decodeChapters`, so rows stored before cleaning existed surface
  clean titles without a rewrite). A list is cleaned **at most once**: cleaning
  is not idempotent in general (`["1 - Book: 1 - Intro", "2 - Book: 2 - Body"]`
  cleans to `["1 - Intro", "2 - Body"]`, which would strip again), so the read
  path returns a stored list unchanged when any entry already carries `RawTitle`
  (it was cleaned at ingest). The book segment is the text before the first
  `": "`, so a book whose own title contains `": "` keeps a residue (never a
  damaged title). Whenever a title changes the
  provider original is kept in an optional **`RawTitle`** key on that entry
  (absent when the title was already clean) — nothing is discarded. A stored row
  is rewritten with clean titles + `RawTitle` on its next re-lookup
  (`earmark backfill-metadata --yes`).
- The Go service creates the table in its schema-init transaction.

### 1.7 Append-only pipeline audit log — `pipeline_events` table

An **append-only** record of every Go-observable pipeline stage boundary —
the immutable timeline (what happened, when, by whom, how long) that complements
`run_metrics` (the current-state projection). It is **additive** and
**best-effort**: a failed event insert logs and continues; it NEVER fails the
pipeline stage that produced it. Writer: the **Go monitor**, **Go embed worker**,
and **Go DB layer** (requeue/recovery). The Python runner's claim/transcribe/done
events are **deferred** (see below).

```sql
CREATE TABLE IF NOT EXISTS pipeline_events (
    id             BIGINT      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job_id         UUID        REFERENCES transcription_jobs(id) ON DELETE CASCADE,
    file_path      TEXT,                          -- denormalized so a timeline survives a job's requeue churn
    stage          TEXT        NOT NULL CHECK (stage IN
                     ('discover','enqueue','claim','transcribe','chunk','embed','eval',
                      'done','fail','requeue','heartbeat','runner_availability',
                      'lexicon')),                -- 'lexicon' since migration 25
    event          TEXT        NOT NULL CHECK (event IN
                     ('start','finish','error','skip','retry','state')),
    runner_host    TEXT,                          -- who: a runner id / 'go-worker' / 'go-monitor'
    model          TEXT,                          -- asr/embed/eval model id for this stage
    model_version  TEXT,                          -- family+runtime or chart/image version
    duration_ms    BIGINT,                        -- set on 'finish'/'error'
    item_count     INT,                           -- chunks/windows/findings, stage-dependent
    token_count    BIGINT,                        -- prompt+total where applicable
    attempt        INT,                           -- transcription_jobs.attempts at the time
    reason         TEXT,                          -- failure/skip reason (free text)
    detail         JSONB,                         -- stage-specific extras (eval stats, availability, …)
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS pipeline_events_job_id_idx  ON pipeline_events (job_id, created_at);
CREATE INDEX IF NOT EXISTS pipeline_events_stage_idx   ON pipeline_events (stage, event, created_at);
CREATE INDEX IF NOT EXISTS pipeline_events_created_idx ON pipeline_events (created_at);
```

Rules:
- **`job_id` nullable** so `runner_availability` and `heartbeat` events (not tied
  to a job) can be recorded; **`file_path` denormalized** so the timeline is
  reconstructable even after a requeue mutates/clears the job.
- **Append-only by convention** — no UPDATE/DELETE in Go except the retention
  prune below and the `ON DELETE CASCADE` (a job's history dies with the job,
  matching `run_metrics`; the denormalized `file_path` keeps the timeline legible
  within the retention window even as a job is requeued).
- **Best-effort** — same contract as `run_metrics`: a failed insert logs and
  continues; it never fails the pipeline stage.
- **Retention prune** — a periodic best-effort
  `DELETE FROM pipeline_events WHERE created_at < now() - interval '180 days' AND
  stage IN ('heartbeat','runner_availability')` (run from the monitor: once at
  startup, then every 24h). Only the high-frequency heartbeat/availability rows
  are pruned; per-job stage events are low-volume and kept indefinitely.

The retention prune is one of two recurring monitor tickers. The other is the
**periodic library scan** (`SCAN_INTERVAL`, default `1h`, §2.4), which re-walks
`BOOKS_DIR` to discover files fsnotify cannot see — writes made by another NFS
client never raise an inotify event in the monitor pod. Unlike the retention
prune, the scan ticker does **not** run once immediately: `Start` has already
performed the startup walk, so it waits for the first tick.

#### Stages: Go-emitted vs deferred (runner-side)

| Stage / event | Source | Status |
|---|---|---|
| `enqueue` / `finish` | Go monitor, at job creation | **Go-emitted** |
| `embed` / `start`,`finish` | Go embed worker | **Go-emitted** (duration_ms, model, item_count=chunks) |
| `eval` / `start`,`finish`,`error` | Go embed worker (in-pipeline judge) + standalone eval | **Go-emitted** (duration_ms, model, item_count=findings, detail={evaluated,skipped}) |
| `requeue` / `retry` | Go: operator requeue + stale-claim recovery (reset-to-pending) | **Go-emitted** |
| `fail` / `error` | Go: stale-claim recovery hitting the attempt cap | **Go-emitted** |
| `runner_availability` / `state` | Go batch coordinator (gpu-arbiter poll, on transition) | **Go-emitted** (Phase 3, §1.4) |
| `lexicon` / `error` | Go: a failed book lexicon generation that would have been stored (`POST /api/v1/books/lexicon`, `earmark lexicon generate --yes`; not a dry run, not a cancelled one) | **Go-emitted** (migration 25, §2.21 "Failures"): no `job_id`/`file_path`; `runner_host` the actor (`api`, `cli:<login>`), `model` the requested model, `duration_ms`, `reason` the error class (`invalid_reply`, `empty`, `truncated`, `refused`, `empty_reply`, `http_<code>`, `malformed_response`, `body_read`, `timeout`, `unreachable`, `error`), `detail` `{book_dir, asin?, error_class}`; indexed by `pipeline_events_lexicon_idx ((detail ->> 'book_dir'), id DESC) WHERE stage = 'lexicon'` |
| `heartbeat` | derived from the runner's existing claimed-job heartbeat | **derived** — see the heartbeat caveat below |
| `claim`, `transcribe`, `done` | Python runner | **DEFERRED** — requires runner.py changes + on-hardware validation (NeMo/CUDA). The runner owns the claim/transcribe/mark-done UPDATEs; emitting these from runner.py is a follow-up PR. `done` cannot be observed Go-side (the completion time is captured by the `completed_at` trigger, §1.1, but no Go code sees the transition). |

> **Two heartbeats — claim-activity vs idle liveness.** The per-job heartbeat
> stamps `transcription_jobs.updated_at` only while a job is **claimed** (every
> `RUNNER_HEARTBEAT_SECONDS`, default 60); it goes quiet on a drained or paused
> queue, so `earmark_runner_last_heartbeat_seconds` (§2.16) reflects "time since
> last claim-activity" and **cannot** distinguish "idle, queue empty" from
> "down." The runner therefore ALSO stamps `runner_control.runner_heartbeat_at`
> on **every** poll cycle (working, idle, or paused), surfaced as
> `earmark_runner_alive_seconds` (§2.16) — this IS true idle liveness: a small
> value with an empty queue is idle-done, a large/growing value is the runner
> down. The liveness stamp is written before the claim gate, so a runner that is
> alive but gated (`paused`, `run_limit=0`, `phase='analyze'`) keeps it fresh
> while its claim-activity age grows for as long as the gate holds — even with
> `pending > 0`. Alerts on runner liveness MUST use
> `earmark_runner_alive_seconds`; the claim-activity gauge only answers "has
> anything been transcribed lately", and pairing it with queue-non-empty +
> not-paused still misfires under `run_limit=0` or the analyze phase.

### 1.8 Schema migrations (goose)

The schema is owned by [goose](https://github.com/pressly/goose) running the
numbered migrations embedded from `internal/db/migrations/`. Every earmark
process (`db.New` → `initialize()`) migrates to the latest version on startup;
there is no other schema code. The version is recorded in `goose_db_version`.

| Version | File | What |
|---|---|---|
| 1 | `00001_baseline.sql` | The schema as of v0.40.2 — the DDL the pre-goose `initialize()` ran inline on every boot, copied verbatim. |
| 2 | `00002_recipes.sql` | `recipes` + nullable `recipe_id` on `transcripts`, `transcript_findings`, `transcript_chunks`; legacy backfill (§1.9). |
| 3 | `00003_stale_work.sql` | `current_recipes` + the `stale_work` view (§1.9). |
| 4 | `00004_unanchorable.sql` | The `unanchorable` patch state, `unanchorable_reason` and `reanchored_at` on `transcript_findings` (§2.17 "Re-anchoring"). |
| 5 | `00005_requeue_archive.sql` | Requeue archives findings (§1.4 "Operator requeue"): `patch_state` gains `superseded`, `superseded_at` column, `transcript_findings.transcript_id` becomes nullable with a foreign key to `transcripts(id) ON DELETE SET NULL` and a CHECK that only superseded findings may have no transcript; existing orphans are archived as `superseded` first; `stale_work` skips superseded findings. Not purely additive — see §1.4. |
| 6 | `00006_asr_provenance_identity.sql` | Runner-reported provenance + `embedded_asin` on `transcripts`; `asin_source` / `identity_status` on `book_metadata` (§1.2, §1.6, §1.9). |
| 7 | `00007_fn_calls.sql` | `fn_calls` — the pure-function call log and cache, with the partial unique cache index `fn_calls_cache_key_idx` and `fn_calls_recipe_id_idx` (§1.9 "Pure-function calls"). New table only. |
| 8 | `00008_finding_events.sql` | `finding_events` — the append-only finding version history (§2.17 "Version history"): transition triggers on `transcript_findings` (every `patch_state` change, and every insert not in `proposed`), an append-only guard, a backfill of one transition per already-decided finding, and the `decide` arm of `stale_work` (§1.9). No ALTER on `transcript_findings`; `CREATE TRIGGER` blocks its writers until the migration commits (`lock_timeout` 5s). |
| 9 | `00009_chunk_scan.sql` | `chunk_scan` — per-chunk System One quality scan results, unique per (transcript, chunk index, chunk text sha256, recipe), `ON DELETE CASCADE` with the transcript; the `scan` arm of `stale_work` (§1.9 "Chunk scan"). New table plus a view replacement; no ALTER. Its `stale_work` restates every earlier arm, 8's `decide` arm included. |
| 10 | `00010_step_runs.sql` | `step_runs` — one row per ad-hoc step run (decide, decide revert, scan, eval) with its live progress and outcome (§1.10), a partial index on the open runs and a `started_at` index for the recent list. New table only; no ALTER, no lock on an existing table. |
| 11 | `00011_recipe_builds.sql` | `recipe_builds` — every (recipe, earmark build) pair, PK `(recipe_id, code_version)` plus `recipe_builds_code_version_idx`, backfilled with each existing recipe's registering build; a column comment marking `recipes.code_version` as the *first* build (§1.9 "Recipe ID format" / "Builds"). New table plus a `COMMENT` (SHARE UPDATE EXCLUSIVE, which writers' INSERTs do not wait on); no id is rewritten. |
| 13 | `00013_audit_lineage.sql` | Audit lineage (§1.4, §2.15 "Lineage", §2.17): `judge_passes` (legacy rows backfilled) and `transcript_archive`; on `transcript_findings` `judge_pass_id`, `fn_call_id`, `origin_transcript_id` (trigger-filled, frozen), generated `correction_key`, `duplicate_of`, the `duplicate` state; `finding_events.anchor_offset` + the reanchor trigger; transitions read `earmark.reason`; `stale_work`'s propose arm skips duplicates. Locks `recipes` (SHARE ROW EXCLUSIVE) then `transcript_findings` (ACCESS EXCLUSIVE) first — a running judge's order — and rewrites `transcript_findings` (`lock_timeout` 5s). |
| 12 | `00012_model_settings.sql` | `model_settings` (one row per AI step overriding its env model, §2.20) and the append-only `model_setting_events` history (an append-only trigger refuses UPDATE/DELETE). Two new tables; no ALTER, no lock on an existing table, nothing backfilled — an empty `model_settings` is exactly the env behaviour. |
| 14 | `00014_finding_labels_scorecard.sql` | Model quality over time (§2.15 "Labels and scorecards"): the append-only `finding_labels` table (UPDATE/DELETE refused by a row trigger, TRUNCATE by a statement trigger; generated `correction_key` and `target`), the `finding_correction_key()` function (13's `correction_key` expression verbatim), and the read-only views `finding_label_current`, `recipe_scorecard` and `decide_scorecard`. One new table, three views, two functions; no ALTER, no backfill, no lock beyond the ACCESS SHARE a view takes (`lock_timeout` 5s). Down refuses while `finding_labels` has rows unless the session sets `earmark.allow_data_loss = 'on'`. |
| 15 | `00015_decide_duplicates.sql` | The decide step records agreement and conflict (§2.17 "Version history", §2.19 "Agreeing and conflicting findings"): `finding_events.outcome` gains `duplicate` (a duplicate decision must name its representative), and `finding_events.related_finding_id` — a plain column, no foreign key on the append-only log — names a duplicate's representative or an `overlap_dup` loser's winner, with a partial index. Locks only `finding_events` (ACCESS EXCLUSIVE, `lock_timeout` 5s); no rewrite. The representative CHECK is added `NOT VALID`, so Up after an opted-in Down (which keeps the append-only log's `duplicate` decisions and drops their pointer) succeeds. Down refuses while any event names a related finding unless `earmark.allow_data_loss = 'on'`, and restores the old outcome CHECK `NOT VALID` (recorded `duplicate` decisions are kept). Its Down takes the lock before the refusal check. 14 (jedwards1230/earmark#193) must be merged first (versions are applied strictly in order). |
| 17 | `00017_asr_pilot.sql` | The second-ASR pilot (§1.11): `pilot_transcripts` (one row per track × model × revision × scope, written by `runner/pilot.py`; `production_transcript_id` → `transcripts(id) ON DELETE CASCADE`) and `finding_asr_votes` (one asr_vote per finding × pilot transcript — `heard_replacement`, `heard_original`, `neither`, `unmappable` or `style_only` — written by `earmark asr-pilot vote --yes`; cascades from both the finding and the pilot transcript). Two new tables, no ALTER, no backfill; the two foreign keys take SHARE ROW EXCLUSIVE on `transcript_findings` then `transcripts`, locked up front (`lock_timeout` 5s) in the order that cannot deadlock against a requeue (which row-locks transcripts, writes findings, then deletes transcripts). Down refuses while `pilot_transcripts` has rows unless `earmark.allow_data_loss = 'on'`. `pilot_transcripts` is replaced by `pilot_texts` in 23. |
| 18 | `00018_runner_arbiter_yield.sql` | (Version 16 is unused: it was planned for this migration, which merged after 17.) gpu-arbiter's own yield request (retired; the columns are dropped by 00024): `runner_control.arbiter_yield BOOLEAN NOT NULL DEFAULT false` and `arbiter_yield_at TIMESTAMPTZ`, both `ADD COLUMN IF NOT EXISTS` (Down `DROP COLUMN IF EXISTS`). A constant default rewrites nothing; ACCESS EXCLUSIVE on the one-row `runner_control` only, `lock_timeout` 5s. |
| 19 | `00019_finding_events_detail.sql` | The audio-vote rung's audit record (§2.17 "Version history", §2.19 "Audio-vote rung"): `finding_events.detail JSONB`, nullable, with `CHECK (detail IS NULL OR jsonb_typeof(detail) = 'object')` added `NOT VALID` (every existing row is NULL, so a validating scan under the lock would prove nothing). No default, no rewrite, no backfill; neither statement is `IF NOT EXISTS`-guarded (goose applies the version once, in one transaction); ACCESS EXCLUSIVE on `finding_events` for a moment, `lock_timeout` 5s; the append-only triggers are row triggers and do not fire for DDL. Ends 17's "nothing reads it in decide": the rung reads `finding_asr_votes`. Down refuses while any row carries a detail unless `earmark.allow_data_loss = 'on'`. |
| 21 | `00021_runner_desired_version_source.sql` | (There is no version 20; goose allows gaps, as with 16. Versions are applied in order, so merge order is jedwards1230/earmark#242 → #243 (this, 21) → #244 (22) → #245 (23).) Who set the runner's desired version (§1.4 "Following the server version"): `runner_control.desired_runner_version_source TEXT`, nullable, `CHECK (… IS NULL OR … IN ('operator','follow'))`, `ADD COLUMN IF NOT EXISTS` (Down `DROP COLUMN IF EXISTS`). No default, no rewrite, no backfill — `NULL` reads as an operator's (or no) request. ACCESS EXCLUSIVE on the one-row `runner_control` only, `lock_timeout` 5s. |
| 22 | `00022_runner_reports.sql` | The runner self-report (§1.12): `runner_reports` — the latest report per runner identity (`runner` PK, `version`, `host`, `pid`, `started_at`, `gpu`/`last_error` JSONB objects, `log_tail` JSONB array, `reported_at`) plus `runner_reports_reported_at_idx`. New table only: no ALTER, no lock on an existing table, nothing backfilled (`lock_timeout` 5s by convention). Down drops it without a guard — every row is re-sent by the next heartbeat. Versions apply strictly in order and there is no version 20 (goose allows gaps), so the merge order is jedwards1230/earmark#242 → #243 (21) → #244 (this, 22) → #245 (23). |
| 23 | `00023_pilot_texts.sql` | (Follows 21 and 22, jedwards1230/earmark#243 and #244.) Retires the second-ASR pilot's bulk (§1.11): `pilot_texts` (`id` = the `pilot_transcripts` id, `file_path`, `production_transcript_id` → `transcripts(id) ON DELETE CASCADE`, `model_id`, `model_revision`, `scope` with 17's CHECK, `raw_text`, `created_at`; 17's unique key and production index) filled from `pilot_transcripts` verbatim, so the spelling pass reads the same rows; `finding_asr_votes.model_revision TEXT NOT NULL` (and `model_id`) set from each vote's pilot row; the votes' foreign key moves from `pilot_transcripts` to `pilot_texts` (same ids, `ON DELETE CASCADE`); `DROP TABLE pilot_transcripts` (547 MB, 415 MB of it segments; the files are returned at once). Locks `transcripts`, `pilot_transcripts`, `finding_asr_votes` ACCESS EXCLUSIVE up front, in that order (dropping a table with a foreign key locks the referenced table's RI triggers; a requeue locks `transcripts` first), `lock_timeout` 5s; readers of `transcripts` wait for the ~100 MB copy (about 2 s on a local disk). Down recreates `pilot_transcripts` empty with 17's schema and foreign key, and refuses while `pilot_texts` or `finding_asr_votes` has rows unless `earmark.allow_data_loss = 'on'` (then the votes are deleted); the data comes back only from a `pg_dump` taken before applying. |
| 24 | `00024_drop_runner_arbiter_yield.sql` | Drops `runner_control.arbiter_yield` and `arbiter_yield_at` (added by 00018; nothing sets or reads them any more). `DROP COLUMN IF EXISTS`, `lock_timeout` 5s; Down re-adds them as 00018 did. |
| 25 | `00025_book_lexicons.sql` | (Follows 24, jedwards1230/earmark#250.) The book lexicon (§2.21): `book_lexicons` — append-only (a row trigger refuses UPDATE/DELETE), one row per stored generation: `book_dir`, `asin`, `recipe_id` → `recipes` (NOT NULL), `provider`, `model_alias`, `model_resolved`, `web_search`, `terms` JSONB with `term_count` 1–500 and `CHECK (jsonb_typeof(terms) = 'array' AND jsonb_array_length(terms) = term_count)`, `created_at`, `created_by`, `dropped_terms` / `dropped_variants` (INTEGER NOT NULL DEFAULT 0, ≥ 0: what the sanitiser dropped); indexes `(book_dir, id DESC)` and `(asin, id DESC) WHERE asin IS NOT NULL` (a book's current lexicon is its newest row). Widens the step CHECKs of `recipes`, `current_recipes`, `model_settings` and `model_setting_events` to admit `lexicon`, and the `pipeline_events` stage CHECK (`pipeline_events_stage_check`, re-added under its name) to admit `lexicon` (failed generations, §2.21 "Failures"), plus the partial `pipeline_events_lexicon_idx ((detail ->> 'book_dir'), id DESC) WHERE stage = 'lexicon'`. Locks those four tables ACCESS EXCLUSIVE up front, in their writers' order (`recipes` before `current_recipes`, `model_settings` before `model_setting_events`), then `pipeline_events`, `lock_timeout` 5s; the four are small, the stage CHECK scans the event log once. Down refuses while a lexicon, a `lexicon` recipe, setting, settings event or pipeline event exists unless `earmark.allow_data_loss = 'on'` (then it deletes them, with `model_setting_events`' append-only trigger disabled for that DELETE only) and narrows the CHECKs back. |
| 26 | `00026_lexicon_coverage.sql` | Lexicon coverage (§2.21 "Coverage"): `transcripts.lexicon_id` BIGINT → `book_lexicons (id)` ON DELETE SET NULL (NULL = transcribed without a lexicon; `book_lexicons` refuses DELETE, so no `lexicon_id`-first index is needed for the FK); `transcript_archive.lexicon_id` (no FK; a requeue archives it). Locks `book_lexicons` SHARE ROW EXCLUSIVE first (so waiting for it never blocks `transcripts`), then `transcripts`, `transcript_archive` ACCESS EXCLUSIVE (a requeue's order), `lock_timeout` 5s; held for milliseconds: both ADD COLUMNs are catalogue-only, and an inline REFERENCES on a column added without a default is created valid with no validation scan (measured on a 200,000-row, 156 MB `transcripts`: no seq scan, ~1 ms; a separately added FOREIGN KEY scans, ~40 ms). No index here. Down refuses while a transcript or archived transcript names a lexicon, unless `earmark.allow_data_loss = 'on'`, then drops both columns. |
| 27 | `00027_transcripts_lexicon_coverage_idx.sql` | The coverage read's index: `transcripts_lexicon_coverage_idx (file_path COLLATE "C", lexicon_id)` — index-only for the library aggregate (`COLLATE "C"` sets the key column's collation, it is not an expression key, so the bare `file_path` is read from the index: Index Only Scan, 0 heap fetches, measured on 200,000 rows), and a byte-order range (`file_path >= '<dir>/' AND < '<dir>0'`) for one book, whatever the database collation. Its own migration so the build holds only SHARE on `transcripts` (reads continue; the runner's `complete` INSERT and requeues wait, ~0.1 s per 200,000 rows measured), not 26's ACCESS EXCLUSIVE. `lock_timeout` 5s. Down drops it. |
| 28 | `00028_runner_reports_applies_lexicons.sql` | The lexicon gate (§1.12, §2.21 "Coverage"): `runner_reports.applies_lexicons BOOLEAN`, nullable, no default (NULL = an older runner that did not say; read as false). Catalogue-only ADD COLUMN under ACCESS EXCLUSIVE on a ≤ 20-row table written only by the best-effort heartbeat upsert, `lock_timeout` 5s. Down drops it without a guard (every row is re-sent by the next heartbeat, 22's reasoning). |
| 29 | `00029_run_metrics_asr_guard.sql` | The Nemotron drop guard's outcome (§1.5, §2.22): `run_metrics.asr_guard JSONB`, nullable, no default, `CHECK (asr_guard IS NULL OR jsonb_typeof(asr_guard) = 'object')` added `NOT VALID` (every existing row is NULL; no validating scan under the lock). Catalogue-only, ACCESS EXCLUSIVE on `run_metrics` for a moment, `lock_timeout` 5s. Down refuses while any row has one unless `earmark.allow_data_loss = 'on'`. |
| 30 | `00030_text_search_fold.sql` | Punctuation-insensitive text search (§2.2.1 `text_search_audiobooks`): the `search_fold(TEXT)` function — apostrophes (`'` `’` `‘` `ʼ`) deleted, lowercased, every run of other non-alphanumerics one space, trimmed; folded under `COLLATE "und-x-icu"` (the ICU root collation, as `correction_key` in migration 13) so `lower()` and `[:alnum:]` are Unicode's on a `LC_CTYPE=C` cluster too, matching the Go copy `db.SearchFoldRunes`; `LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE` with a SQL-standard body, so its calls are bound at creation — and the trigram expression index `transcript_chunks_text_fold_trgm_idx` on `search_fold(text)`. An expression index, not a stored generated column: adding a stored column rewrites `transcript_chunks` under ACCESS EXCLUSIVE and rebuilds every index on it, HNSW included (13–24 s plus 10 s for its GIN index on a 43,912-row, 443 MB copy on a local disk; at production's ~3× slower NFS that is at or past `migrateDeadline`). This index takes SHARE only (search keeps reading; the embed worker's chunk writes and requeues wait), measured ~14 s on that copy, so roughly 30–45 s at production size. `lock_timeout` 5s. No column, no rewrite, no backfill. Down drops the index and the function; `DEBUG_DB_RESET` drops the function. |

**Rules.** Schema changes are new numbered files; a migration that has shipped
is never edited. **Migrations are merged and deployed strictly in version
order.** goose runs without `AllowOutofOrder`, and that stays off: a process
that finds a migration file numbered *below* the database's version refuses to
start ("detected missing (out-of-order) migration"). So a branch carrying a
higher number (e.g. 00006) must not merge or deploy before the branches
carrying the lower ones (00004, 00005); otherwise renumber it at merge time to
the next free version. Migrations stay additive unless a change says otherwise, and
every table a migration adds is also dropped by `DEBUG_DB_RESET` (`resetSQL`,
pinned by `TestIntegrationResetRebuildsFreshSchema`).

**`DEBUG_DB_RESET` scope (wider than before goose).** The double-confirmation
guard is unchanged (`DEBUG_DB_RESET=true` **and**
`DEBUG_DB_RESET_CONFIRM=yes-delete-everything`). What it drops is not: the
pre-goose reset dropped only `transcript_chunks`, `transcripts` and
`transcription_jobs`, leaving the rest. A goose database must be dropped
whole — otherwise the recorded version would make the re-migration create
nothing — so the reset now drops **every** earmark object and
`goose_db_version`, then migrates from version 1. That includes
`transcript_findings` (**human corrections too**, `origin='human'`),
`book_metadata`, `run_metrics`, `pipeline_events`, `recipes` /
`current_recipes`, `fn_calls`, `finding_labels`, and `runner_control` — the runner comes back **unpaused**
with no `run_limit`.

**Deadlines.** A migration must not outlive the pod's patience:

- `lock_timeout` = **30 s** on goose's connection (`migrateLockTimeout`). A DDL
  statement queued behind a long reader (e.g. the old pod mid-search) fails
  with SQLSTATE `55P03` instead of waiting — and, while waiting, holding up
  every later reader of that table. The migration's transaction rolls back
  cleanly and the next start retries. The advisory-lock wait is exempt
  (`lock_timeout = 0` on the lock connection): queueing behind the other pod's
  migration is the design.
- The whole run, advisory-lock wait included, is bounded at **90 s**
  (`migrateDeadline`, a context deadline in `initialize`) — just under the
  ingest pod's liveness budget, so a migration that cannot finish fails startup
  with an error in the log instead of being SIGKILLed mid-transaction.
- The ingest pod's `/healthz` listener starts only after `db.New`, so a
  migration counts against its liveness budget (`initialDelaySeconds` 10 +
  3 × 30 s ≈ 100 s); the mcp pod's startup probe allows 300 s. Every migration
  so far finishes in a few seconds at production size (00002: 0.9–2.8 s
  measured). A migration that cannot — a large backfill — must be written to
  stay inside that budget (batched, or outside startup), or the probes raised
  for that release; serving `/healthz` before migrating is not done because the
  listener is built around the metrics registry, which needs the database.

**The baseline (version 1) adopts the existing database without touching it.**
It is a Go migration with three outcomes, decided inside goose's transaction
and under the schema lock:

| Database | Detected by | Action |
|---|---|---|
| empty | no `transcription_jobs` | execute the baseline |
| built by the old inline code | `transcription_jobs` exists and every baseline object is present | record version 1, execute **nothing** |
| built by an *older* inline earmark | `transcription_jobs` exists, some baseline object missing | execute the baseline. It is the v0.40.2 inline code verbatim — idempotent (`IF NOT EXISTS` / guarded `DO` blocks) and including its one DML step, the duplicate-`file_path` DELETE that runs before `transcription_jobs_file_path_unique` is added (keeping the most-advanced job, never a `done` one) — so it does what booting v0.40.2 would have done (`TestIntegrationBaselineCatchUpDedupsFilePaths`) |

"Every baseline object" is an inventory parsed from the baseline file itself
(tables, `ADD COLUMN` columns, indexes, named constraints, functions,
triggers). The integration suite proves a database built by the frozen pre-goose
DDL (`internal/db/testdata/legacy_initialize.sql`) and one built by the baseline
are catalog-identical, and that migrating the former runs no DDL except goose's
version table (recorded by an event trigger).

**Serialization (binding for new processes).** `earmark-ingest` and
`earmark-mcp` migrate concurrently on every rollout, and concurrent DDL
deadlocks (observed 2026-08-14 during `CREATE FUNCTION`, "while updating tuple
in relation `pg_proc`", and 2026-08-19 during `DROP TRIGGER`). Migration is
therefore serialized by an advisory lock:

- **Same key everywhere:** `0x4541524D5343484D` ("EARM","SCHM") — the key the
  pre-goose `initialize()` used with `pg_advisory_xact_lock`. Session and
  transaction advisory locks share one lock space, so an old pod and a new pod
  rolling together still serialize.
- **It waits:** `pg_advisory_lock`, never a try-lock. The loser blocks, then
  finds nothing pending.
- **It covers everything goose does,** including creating `goose_db_version`.
  goose's own `WithSessionLocker` does not (its `Up` runs `HasPending`, which
  creates the version table, before the locker) — so earmark takes the lock
  itself and gives goose no locker.
- **It cannot leak.** Goose commits each migration separately, so the lock
  must be session-scoped to span the run — and a session lock left on a pooled
  connection would block every later migration forever. It is therefore taken
  on a dedicated `database/sql` handle (`application_name=earmark-migrate`,
  `MaxIdleConns(0)`, closed before `migrate()` returns), never the service's
  `pgxpool`, and released explicitly on a detached context; even a failed
  unlock is released when the session ends.

`internal/db/schema_lock_test.go` pins these at the source level; the Postgres
integration tests (CI job "Integration (Postgres)", `EARMARK_TEST_DATABASE_URL`)
prove that concurrent migrators serialize, that `migrate` waits on a held lock
and creates nothing before it, and that no lock or session survives it.

**If you add a process that touches this database, it must migrate through
`db.New` (and so take the same lock) or reintroduce the deadlock.**

### 1.9 Provenance recipes — `recipes`, `current_recipes`, `stale_work`

A **recipe** is an immutable, content-addressed record of exactly how an output
row was made. Output rows carry the `recipe_id` of the step that produced them,
so three questions are queries: what made this text, what is out of date, and
(later) is the new model better.

```sql
CREATE TABLE recipes (
    recipe_id      TEXT        NOT NULL PRIMARY KEY,  -- lowercase hex sha256 of the canonical JSON below
    step           TEXT        NOT NULL,              -- asr | propose | decide | propagate | scan | format | embed | lexicon
    step_version   INTEGER     NOT NULL,              -- bumped when earmark's logic for the step changes output; 0 = legacy
    code_version   TEXT        NOT NULL,              -- the build that FIRST registered it: earmark "<tag>+<commit>" (runner tag for asr); 'legacy-unknown'. Not part of recipe_id (format 2)
    model_alias    TEXT,                              -- what was asked for (the model id / LiteLLM alias sent)
    model_resolved TEXT,                              -- what answered (the response "model" field)
    model_revision TEXT,                              -- HF commit / .nemo sha256 / Ollama digest / provider snapshot
    prompt_version TEXT,                              -- e.g. "judge@v1"
    prompt_sha256  TEXT,                              -- hash of the exact prompt template bytes
    params         JSONB       NOT NULL DEFAULT '{}', -- temperature, thresholds, chunk size, dimensions, prefixes…
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE recipe_builds (                          -- migration 11
    recipe_id    TEXT        NOT NULL REFERENCES recipes (recipe_id),
    code_version TEXT        NOT NULL,                -- a build that registered the recipe
    first_seen   TIMESTAMPTZ NOT NULL DEFAULT now(),  -- when that build first registered it
    PRIMARY KEY (recipe_id, code_version)
);
CREATE INDEX recipe_builds_code_version_idx ON recipe_builds (code_version);
```

| Row | Column | Recipe of | Written by |
|---|---|---|---|
| `transcripts` | `recipe_id` | `asr` | the Go worker (`db.StampASRRecipes`), from the runner-reported provenance columns (§1.2); rows from a runner that reports none stay NULL |
| `transcript_findings` | `recipe_id` | `propose` (the judge) | `InsertFindings`; NULL for `origin='human'` rows |
| `transcript_chunks` | `recipe_id` | `embed` (chunking + embedding) | `InsertChunks`, on insert and re-embed |

All three are nullable FKs to `recipes`. NULL means "unstamped".
`book_lexicons.recipe_id` (§2.21, recipe step `lexicon`) is a NOT NULL FK: a
lexicon is stored together with the recipe it was made under, in one
transaction (`db.InsertBookLexicon`).

**Canonical form / ID (format 2).** `recipe_id` = lowercase hex SHA-256 of
these exact bytes — keys in this order, no whitespace, empty strings as `null`,
`params` canonicalized (object keys sorted, no whitespace, no HTML escaping,
`{}` when empty):

```json
{"step":"propose","step_version":1,"model_alias":"earmark-judge","model_resolved":"anthropic/claude-haiku-4-5-20251001","model_revision":null,"prompt_version":"judge@v1","prompt_sha256":"00ff","params":{"a<b":"x&y","min_confidence":0.6,"temperature":0}}
```

→ `3b3d62674f5630afa8aa7209bfa32e5052389cc762ff8e3ba1f5655d2493e4ac`
(`internal/recipe` `TestCanonicalVector`; `recipe.IDFormat` = 2). Any writer
outside Go MUST reproduce these bytes, and registers its recipe with
`INSERT … ON CONFLICT (recipe_id) DO NOTHING` before referencing it. Recipes are
never updated or deleted.

#### Recipe ID format

The id hashes **only what shapes a step's output**: `step`, `step_version`,
`model_alias`, `model_resolved`, `model_revision`, `prompt_version`,
`prompt_sha256` and `params` (which carry the rest — `rung0_version`,
`evidence_rule`, thresholds, `chunk_size`, `context_segments`, `fn`, …). It
hashes **nothing build-varying**: not `code_version`, and no builder puts a
build stamp in `params` (audited: asr, propose, decide, scan, embed; `fn_calls`
recipes add only `fn`). So:

- A release that changes nothing about a step registers the **same** recipe as
  the build before it — `current_recipes` does not move, nothing is re-done,
  and only `recipe_builds` gains a row.
- A change in earmark's logic for a step **must** bump its `step_version` (or
  the prompt version, or a versioned param such as `rung0_version`) — that,
  not the build, is what mints a new recipe. `TestIDSensitivity` pins that
  each of these changes the id and `TestIDExcludesBuild` that the build does
  not.
- **asr:** the runner's version tag is a build stamp too, so it is no longer
  identifying: two runner releases with the same model, `.nemo` sha256 and
  `asr_params` share a recipe. Per-row truth stays on the transcript
  (`transcripts.asr_runner_version`, §1.2); a runner change that alters output
  must say so in `asr_params`.

| Format | Hashed | Registered by |
|---|---|---|
| 1 | format 2 plus `"code_version"` right after `"step_version"` | every build before format 2, and the 00002 legacy backfill (`code_version` `legacy-unknown`, computed in SQL). Vector: the bytes above with `"code_version":"v0.41.0+abc1234"` → `51274b9640f28301dccaf6fc52f6f9c60c83984ee21f62c00840c1e4007dcff1` (`TestCanonicalVectorV1`, `Recipe.IDV1`) |
| 2 | the bytes above | every build since |

Format-1 ids are **never rewritten** — findings, `finding_events`, chunks,
`chunk_scan`, `fn_calls` and `current_recipes` reference them — and nothing
registers a new one. A format-1 recipe and the format-2 recipe of the same
configuration are therefore two rows that differ only in id and
`code_version`: **equivalent** (below).

#### Builds — which binary ran a recipe

The build moved out of the identity and into provenance; nothing about it was
dropped:

- `recipes.code_version` is the build that **first** registered the recipe
  (unchanged column, so no reader breaks; documented by a column comment).
- `recipe_builds` holds one row per `(recipe, build)`, written by
  `db.RegisterRecipe` in the **same statement** as the recipes insert (a CTE;
  both `ON CONFLICT DO NOTHING`, never updated), so every step that registers a
  recipe — the worker's embed and asr stamping, the judge's findings, decide,
  scan, every `fn_calls` row — records its build at no extra round trip.
  Migration 11 backfilled it from `recipes`, so it is complete.
- Chosen over a `code_version` column on `step_runs`: step_runs only exists
  for the ad-hoc decide/scan/eval runs, so it would miss the long-running
  worker (embed, asr stamping) and the judge's ingest-path findings.

Provenance of any output row is then two hops: the row's `recipe_id` says
**what** produced it (step, step_version, models, prompt, params — immutable),
and `recipe_builds` says **which binaries** ran that recipe (with
`first_seen`). For a run-level answer, `step_runs.recipe_id` + `started_at`
place a decide/scan/eval run against those builds; `fn_calls.created_at` and
`finding_events.created_at` do the same per call and per decision. What is not
recorded is the exact build of an individual row produced while two builds ran
the same recipe at once (a rolling deploy) — by construction those builds
produce the same output.

#### Equivalent recipes

Two recipes are **equivalent** when they agree on every hashed field — i.e.
differ at most in `code_version`. Since format 2 an equivalence class is a
single format-2 id plus any format-1 ids of the same configuration. Everything
that asks "was this already done by the current recipe?" compares by
equivalence, not by id:

- `stale_work` — always has (it never compared `code_version`).
- `earmark decide --yes`'s work list (`db.DecideWork`): an accept or verdict by
  an equivalent recipe is the run's own, not "another recipe's" (§2.19
  "Re-check under a new decide recipe").
- `earmark scan`'s candidates (`db.ScanCandidates`): a chunk scanned by an
  equivalent recipe is not rescanned.
- The Models page Scan row's output count.

The equivalent set is computed per query (`equivalentRecipesCTE`, a scan of
the small `recipes` table). `earmark decide revert --recipe` still names one
exact id.

#### Upgrading to format 2 (one-time)

The first build on format 2 registers a new id for every step it registers
(the old ids hashed `code_version`); `current_recipes` moves to them once and
then stays put across releases. On production that is decide `426a4e4dd67b…`
/ `398b8afede7d…`, propose `c80e2c60ca4f…`, embed `b4093c5cb990…` and scan
`0079b8b4661d…` → one new id each. What that changes:

- **`stale_work` / Models page stale counts / `earmark_stale_items`: no
  change.** The view compares content, so the outputs of those recipes are
  not stale under their format-2 twins. (The large stale counts seen today —
  ≈39,644 embed, ≈32,635 propose — are not build churn: they are legacy
  `step_version` 0 chunks and judge findings from before `judge@v2`, genuinely
  made by another configuration.)
- **decide / scan: no redo**, by equivalence (above).
- **Embeddings: no re-embed.** The worker never re-embeds on recipe change: it
  rebuilds only chunks flagged `embedding_stale` (a correction applied or
  reverted, §2.17) and new transcripts. A stale-by-recipe chunk is reported,
  never re-embedded automatically — so no release has ever triggered a
  library re-embed, before or after this change.
- **Per-recipe series and groupings** that key on the exact id start a new
  series once: `earmark_recipe_info`, `earmark_quality_index{recipe}`,
  `decide revert --recipe`, and the decide report's `recipe` line.

Nothing is rewritten, so the upgrade is safe to roll back: an older build
re-registers its own format-1 ids.

**What answered.** The judge records the model the chat response reports
serving the request, not just the one it asked for. A LiteLLM fallback answer
therefore has a different recipe, which `InsertFindings` registers on the fly
in the same transaction. Embeddings responses are not read for a model yet: the
embed recipe's `model_resolved` is the registry's expected model, else the
alias.

**ASR stamping.** The runner reports what it ran (§1.2: `model_name`,
`asr_model_sha256`, `asr_runner_version`, `asr_params`); each worker cycle
(`StampASRRecipes`, up to `EMBED_BATCH_SIZE` rows, via the partial index
`transcripts_asr_unstamped_idx`) builds the asr recipe — `step_version` 1,
`code_version` = runner version (first seen; not identifying since format 2), `model_alias` = `model_resolved` = the loaded
model, `model_revision` = the `.nemo` sha256, `params` = `asr_params` — registers
it and sets `recipe_id` where it is still NULL, in one transaction. Rows without
`asr_runner_version` are never stamped (nothing is invented). A runner model
that differs from the registry's `asr` pin (§2.18) is logged; the recipe still
records what actually ran. `asr` still has no **current** recipe: the Go side
cannot know the runner's configuration before it reports, so asr rows are not
yet reported stale.

**Current steps.** `scan` (when `AI_ROLES.scan` is bound): the `scan_chunk`
function's recipe (§1.9 "Chunk scan") with the expected model answering.
`propose`: `step_version` 2 (1 before the pre-filters, §2.15 "Noise filters"), prompt `judge@v2` (the
default) + sha256 of (system prompt, user template, response JSON schema), params `temperature`
(**only when it is sent** — omitted for hosted routes unless configured, §2.15
"Request parameters"), `min_confidence`, `max_findings_per_chunk`, and
`reasoning_effort` / `chat_template_kwargs` **only when they differ from the
route default** (§2.15 "Thinking controls"). `max_tokens`
is deliberately not a param: a reply that hits it is an error, never findings. `embed`: `step_version` 1, params
`chunk_size`, `dimensions`, `document_prefix`. Both take `expected_model` /
`revision` from the model registry (§2.18). The `judge@v2` recipe is
byte-identical to the one before `judge@v3` existed (same prompts, hash and
params), so its id is unchanged. **`judge@v3` is opt-in** until a labelled
v2-vs-v3 A/B shows it is better (§2.15 "Book context"): selected for one run by
`earmark eval --judge-prompt v3`, or for every judge of the deployment by the
propose step's `judge_prompt` param (`earmark models set propose … --param
judge_prompt=v3`, or MODELS_FILE `steps.propose.params.judge_prompt: v3`, §2.18
/ §2.20; the flag outranks it). Its recipe differs: prompt `judge@v3` + sha256
of (system prompt, user template, Book record layout, response JSON schema) —
per-book content is not in the prompt hash; it is `book_context_sha256`, per
transcript — and the extra param `book_context` (`record@v1`, the block's
rendering rules). With the pin param set, the startup current recipe is the v3
one. The default lives in one place, `eval.DefaultJudgePrompt`.

**Legacy rows.** Migration 2 gives every pre-existing row one recipe per
`(step, model)` with `step_version` 0 and `code_version` `legacy-unknown`,
told apart only by model name — no prompt, revision or runner hash was ever
recorded, so none is invented: `asr` per `transcripts.model_name`; `propose`
per `(model, resolved_model)` of judge findings; `embed` per
`run_metrics.embed_model` of the chunk's job — a chunk whose job recorded no
embed model (that slice is best-effort and written after the chunks commit)
is attributed to the library's embed model when exactly one is recorded, and
to an "unknown" legacy recipe otherwise. Writers to the three stamped tables
are blocked (`LOCK TABLE … IN SHARE ROW EXCLUSIVE MODE`) for the migration so
the recipe set cannot change between the statements that compute it. Where
every row of a table maps
to one legacy recipe, the column is stamped through a constant default that
Postgres keeps as the column's missing value and the default is then dropped —
no rewrite, no `UPDATE` (at production size: 0.9 s, versus 91 s re-inserting
every chunk into the HNSW index).

**Current recipes and `stale_work`.** `current_recipes(step PK, recipe_id,
updated_at)` holds the recipe each step would use now; the ingest process
(`earmark monitor`) upserts the `embed`, (when an eval endpoint is
configured) `propose`, (when `AI_ROLES.scan` is bound) `scan`, and (when
`AI_ROLES.decide` is bound) `decide` rows for each step's **effective**
model — the env registry plus the runtime model settings (§2.20) — at
startup and again whenever that set of recipe ids changes (checked every
worker cycle, so `earmark models set|unset` moves "current" within one
poll interval). One writer, so an ad-hoc `earmark eval` with other settings
(or a per-run `--model`) stamps its own findings without redefining
"current". A step whose `model_settings` row is invalid keeps its previous
current recipe.

**A runtime model setting is a recipe input like env.** The effective
endpoint model and pin of a step (§2.20) are exactly what the env registry
would supply: they become the recipe's `model_alias`, `model_resolved` and
`model_revision`, so a `model_settings` row (or a per-run override) that
changes a step's model registers a **different** recipe — its outputs are
never confused with the env model's, `stale_work` lists the other model's
outputs as stale, and the work selectors (`decide --yes`, `scan`) redo them
under the new recipe, by equivalence as always. Unsetting the row gives back
the env recipe id; a row equal to the env endpoint and model with no pins is
the env recipe. Pinned by `cmd/monitor` `TestCurrentRecipesFollowModelSettings`
and `TestIntegrationModelSettingRecipes`.
The `stale_work` view lists `(step, source_table, row_id, recipe_id,
current_recipe_id)` for every output row whose recipe is not equivalent to its
step's current recipe. Equivalence compares `step_version`, the three model
fields, prompt version and hash, and `params` — **not** `code_version`, so a
release that changes nothing does not mark the library stale; a logic change
bumps `step_version`. Unstamped rows are stale whenever their step has a
current recipe; a step with no current recipe (asr, today) reports nothing;
human corrections and `superseded` findings (archived by a requeue, §1.4 —
not work to redo; filtered since migration 5) are never listed. Since
migration 8 the view also has a **`decide`** arm (`source_table` =
`transcript_findings`, `recipe_id` = the decider): a finding whose latest
**unrevoked** `decision` event in `finding_events` (§2.17 "Version history")
was made by a recipe not equivalent to the current `decide` recipe. Findings
no recipe ever decided are not listed (they are undecided, not stale), nor
are superseded ones.
Since
migration 9 the view also has a **`scan`** arm (`source_table` =
`transcript_chunks`, `recipe_id` = the chunk's latest scan's recipe, NULL when
never scanned): a chunk is listed when **no** `chunk_scan` row of its
**current** text (`chunk_text_sha256` = sha256 of `COALESCE(source_text,
text)`) was made by a recipe equivalent to the current `scan` recipe — never
scanned, scanned before a rebuild changed its text, or scanned only under
another recipe. With a current scan recipe and an unscanned library that is
every chunk (≈40k on production): true, not noise.
`earmark_stale_items{step}` (§2.16) counts it per step.

**Expect a large `stale_work` right after the first deploy.** Every legacy row
has `step_version` 0 and no prompt hash, so none is equivalent to a current
recipe: on production that is all ≈39,644 chunks and ≈32,337 judge findings
(asr reports nothing — no current asr recipe yet). That is true, not noise:
none of those rows was made by the current configuration. Chunks converge as
the worker re-embeds; findings only by re-judging.

The Models page (§2.14) shows `current_recipes` and per-step `stale_work`
counts (the stale counts cached 5 min — the view scans every chunk and
finding, ≈1.6 s on production), and `GET /api/v1/status` `roles[].stale` (§2.12) carries
the same count per role.

**Pin `expected_model` behind an alias.** The current propose recipe expects
the endpoint to report `MODELS_FILE` `steps.propose.expected_model`, or the
requested model id when unpinned. LiteLLM usually reports the provider's id,
not the alias — unpinned, every new finding is then stamped with a non-current
recipe and listed as stale. The judge logs a warning on the first response
from a model other than the expected one (that is only knowable once the
endpoint answers), and an info line at startup when no pin is set.


#### Pure-function calls — `fn_calls`

Every call a pure function (`internal/fn`) makes to a decision model — today
TypeSafe System One (`jev-*`) — is one row. The log doubles as the cache. The
judge logs its calls here too, as fn `judge_chunk`, writing `db.InsertFnCall`
/ `db.LookupFnCache` directly rather than through `internal/fn` (whose
pinned-model rule would refuse a hosted judge model): §2.15 "Judge calls".

```sql
CREATE TABLE fn_calls (
    id             BIGSERIAL     PRIMARY KEY,
    fn             TEXT          NOT NULL,              -- the function, e.g. "should_apply"
    prompt_version TEXT          NOT NULL,
    prompt_sha256  TEXT          NOT NULL,
    model_alias    TEXT          NOT NULL,              -- the pinned model id asked for, e.g. "jev-1.13.0"
    model_resolved TEXT,                                -- the reply's "model"; NULL when no reply
    model_revision TEXT,
    recipe_id      TEXT          REFERENCES recipes (recipe_id),
    input_sha256   TEXT          NOT NULL CHECK (input_sha256 ~ '^[0-9a-f]{64}$'), -- sha256 of the canonical input JSON
    input          JSONB         NOT NULL,
    output         JSONB,                               -- NULL on error
    error_class    TEXT,                                -- NULL on success
    latency_ms     INTEGER,
    input_tokens   INTEGER,
    output_tokens  INTEGER,
    cost_usd       NUMERIC(14,8),
    cache_hit      BOOLEAN       NOT NULL DEFAULT false,
    cached_from    BIGINT        REFERENCES fn_calls (id), -- the row a cache hit was served from
    created_at     TIMESTAMPTZ   NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX fn_calls_cache_key_idx ON fn_calls (fn, prompt_sha256, model_alias, input_sha256)
    WHERE error_class IS NULL AND NOT cache_hit;
CREATE INDEX fn_calls_recipe_id_idx ON fn_calls (recipe_id, created_at);
```

- **Cache.** The partial unique index admits one successful, non-cached row
  per `(fn, prompt_sha256, model_alias, input_sha256)`; that row is the cache
  entry. Writers insert with `ON CONFLICT … DO NOTHING` (`db.InsertFnCall`), so
  an input is never paid for twice and log rows are never updated — with one
  documented exception: `earmark prune-fn-calls` overwrites the `input` and
  `output` of old cache-hit rows (below, "Pruning cache-hit bodies"); no other
  column and no non-hit row is ever updated.
- **Serving** (`db.LookupFnCache`) returns that row only when its
  `model_resolved` is the expected model (the registry's `expected_model`,
  else the alias), compared without case or a route prefix
  (`typesafe/jev-1.13.0` = `jev-1.13.0`): a reply from any other model is
  stored but never served. A fallback reply is logged with `error_class =
  'model_fallback'` and its output kept, which also keeps it out of the cache
  slot; the caller still receives it, flagged as a fallback.
- **A served call is still logged**, as its own row with `cache_hit = true`
  and `cached_from` set, so the table counts every call. The row copies both
  bodies from the served row; once pruned (below) it holds a marker instead,
  and its bodies are read from its `cached_from` row.
- **Errors** are logged with `error_class` and no output; they are never
  served. `error_class` is a bounded label: the HTTP status (`422`, `429`,
  `503`…), `timeout`, `canceled`, `invalid_reply` (a 200 that does not answer
  the request, §2.14 "System One"), `model_fallback`, or `_OTHER`.
- **Input hash.** `input_sha256` is the lowercase hex sha256 of the input's
  canonical JSON (`fn.CanonicalInput`): every object's keys sorted (struct
  fields included), no whitespace, no HTML escaping, numbers as written —
  `{"b":"x<y","a":1}` → `{"a":1,"b":"x<y"}` →
  `7e897661c014a2799b01d100cf3db3088dbc1c2c0ba3c83a63dd58fd41634fcc`.
- **Recipe.** A call's recipe is the function's step and `step_version`, the
  pinned alias as `model_alias`, the reply's model as `model_resolved`, the
  prompt version and hash, and the function's params plus `"fn": <name>` (so
  two functions of a step never share a recipe). A cache hit carries the
  served row's recipe. A reply naming the expected model with only a route
  prefix or other case (`typesafe/jev-1.13.0` for `jev-1.13.0`, the
  `genai.SameModel` comparison serving uses) is recorded as the expected
  model, so one model has one recipe — the current one; `fn_calls.model_resolved`
  keeps the reply's spelling.
- **Pinned models only.** A function refuses an alias that can move under the
  same name — `*-latest`, `*-preview`, `:latest`, or an id with no dotted
  version (`jev-latest` is refused, `jev-1.13.0` accepted); a `systemone`
  endpoint is refused at startup for the same reason (§2.14).
- `recipe_id` is the call's recipe, registered (insert-if-absent) before the
  row is written. No prompt or completion text is stored outside `input` /
  `output`.

**Pruning cache-hit bodies — `earmark prune-fn-calls`.** A cache-hit row's
bodies are a byte-for-byte copy of its `cached_from` row's, and nothing reads
them: `db.LookupFnCache` serves only non-hit rows, the aggregates
(`recipe_scorecard`, `decide_scorecard`, `db.FnRoleActivity`, `earmark models
report`) count rows and metadata, and the audit trail (§2.12.2) never serves
`input`/`output`. On the live database (2026-12-01) 62,980 of 158,669 rows were
such hits, holding ~51–54 MB of the table's 321 MB. The command overwrites both
bodies of a row with the marker `{"pruned": "cache_hit; body on cached_from
row"}` (`db.FnCallPrunedMarker`) when, and only when:

```sql
c.cache_hit AND c.cached_from IS NOT NULL AND c.error_class IS NULL
AND c.created_at < <now() - --older-than> AND c.input <> <marker>
AND EXISTS (SELECT 1 FROM fn_calls s WHERE s.id = c.cached_from
            AND NOT s.cache_hit AND s.error_class IS NULL AND s.output IS NOT NULL
            AND s.input <> <marker>
            AND s.input = c.input AND s.output = c.output)
```

The last line makes the marker's claim checked rather than assumed: the
writers copy both bodies, but nothing in the schema enforces it, so a hit
whose bodies differ from its source's keeps them.

- **Never a source row, never a delete.** A non-hit row's `output` is the cache
  entry: NULLing or replacing it would make the lookup miss, and the next paid
  answer for the key would then be dropped by `ON CONFLICT DO NOTHING` — the
  slot poisoned for good. Rows are never deleted: `fn_calls.cached_from`,
  `finding_events.fn_call_id`, `transcript_findings.fn_call_id` and
  `chunk_scan.fn_call_id` all reference `fn_calls` (`ON DELETE NO ACTION`), and
  the scorecards count rows. Every metadata column — id, key, model, recipe,
  tokens, cost, latency, `cache_hit`, `cached_from`, `created_at` — is kept, so
  every count, cost and the audit trail read the same before and after.
- **A row that references a pruned hit** (a decide event's `fn_call_id` is
  the hit row when the decision was served from cache) finds the call's
  bodies on that row's `cached_from` row.
- **Dry run by default**: one aggregate — rows and `sum(pg_column_size)` of
  `input`/`output` per `fn`, the id range, the cutoff — and nothing written.
  `--yes` applies: `max(id)` and the cutoff (database clock) are pinned at the
  start, then the walk goes over the primary key in windows of `--batch` ids
  (default 5000), one short transaction each (`SET LOCAL lock_timeout = '5s'`,
  `statement_timeout = '30s'`), and runs `VACUUM (ANALYZE) fn_calls` outside a
  transaction every `--vacuum-every` updated rows (default 20000) and at the end
  (`--no-vacuum` skips it). The VACUUM gets a session `lock_timeout` of 5 s
  (reset before its connection returns to the pool), and a failed VACUUM is
  reported without stopping the prune. `--older-than` defaults to `24h`. Ctrl-C stops
  between windows; a committed window stays committed, and a re-run skips
  pruned rows (the marker), so it is idempotent. The report gives rows updated
  and body bytes before/after (as stored, an estimate) and the table's size.
- **Space.** The UPDATE plus VACUUM makes the old bodies' space (heap and TOAST)
  reusable by new rows; the file does not shrink. `pg_repack` / `pg_squeeze` are
  not available on the CNPG image. Shrinking is an optional **manual
  maintenance-window step, not part of the CLI**: `VACUUM (FULL, ANALYZE)
  fn_calls` rewrites the table under an ACCESS EXCLUSIVE lock (est. 10–60 s at
  ~320 MB). While it runs it blocks every cache lookup and `fn_calls` write
  (decide, scan and the judge stall), audit reads of `fn_calls`, and the
  foreign-key checks of inserts into `finding_events`, `transcript_findings`
  and `chunk_scan`. Run it only when no step run is live
  (`earmark audit step_runs -f status=running` empty) and nothing is judging,
  and with a `lock_timeout` so it gives up rather than queue behind a reader.

#### Chunk scan — `chunk_scan`

`earmark scan` (`internal/scan`, function `scan_chunk`, prompt
`scan_chunk@v1`, step `scan`, `step_version` 1) puts each chunk's pristine
text to System One in **one** call of six questions, through `internal/fn`
(so every call is a `fn_calls` row and a repeat is served from it):

| Question | Type | Stored as |
|---|---|---|
| `needs_fix` | noul | `p_needs_fix` |
| `quality` | score, 5 levels (0 = unusable … 4 = clean) | `quality` = score + 1 (1..5); its `confidence` → `quality_confidence` |
| `boilerplate` | noul — credits, copyright, announcements, ads | `p_boilerplate` |
| `garbled` | noul — word salad, loops | `p_garbled` |
| `dialogue` | noul — mostly dialogue vs narration | `p_dialogue` |
| `issue_type` | choice over `misheard_proper_noun`, `misheard_word`, `repeated_text`, `number_artifact`, `homophone`, `dropped_word`, `none` | `issue_type` (the choice) + `issue_probs` (its probabilities) |

- **State.** The pristine text (`COALESCE(source_text, text)`) under a
  `TEXT TO JUDGE` header, with up to `--context` (default 2, max 5)
  neighbouring transcript segments on each side under headers marked
  *context only — do not judge* (segments ending at or before the chunk's
  start, starting at or after its end; §1.2.1). Every question restates that
  the text is lowercase ASR output with no punctuation and that only the
  judged section counts. The function input — the cache key — is
  `{"text", "context_before", "context_after"}`; the questions and the state
  layout are the prompt hash; the context width is a recipe param
  (`context_segments`), so a different width is a different recipe.
- **Strict mapping.** A reply missing any of the six answers, answering with
  another type, a score outside 0..4, a choice or probability label outside
  the set, or a choice with no probabilities is an error: logged in
  `fn_calls` with `error_class = 'invalid_reply'` (never cached) and no
  `chunk_scan` row. `quality_confidence` is the one optional field (NULL when
  the reply has none).
- **Fallback replies** (another model answered, §1.9 `fn_calls`) are logged
  but not written: they belong to another recipe.

```sql
CREATE TABLE chunk_scan (
    id                 BIGSERIAL   PRIMARY KEY,
    transcript_id      UUID        NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE,
    chunk_index        INTEGER     NOT NULL CHECK (chunk_index >= 0),
    chunk_text_sha256  TEXT        NOT NULL CHECK (chunk_text_sha256 ~ '^[0-9a-f]{64}$'), -- the text the model saw
    recipe_id          TEXT        NOT NULL REFERENCES recipes (recipe_id),
    fn_call_id         BIGINT      REFERENCES fn_calls (id),  -- NULL only if a concurrent identical call won the cache row
    p_needs_fix        FLOAT8      NOT NULL,                  -- [0,1]
    quality            FLOAT8      NOT NULL,                  -- [1,5]
    quality_confidence FLOAT8,                                -- [0,1]
    p_boilerplate      FLOAT8      NOT NULL,
    p_garbled          FLOAT8      NOT NULL,
    p_dialogue         FLOAT8      NOT NULL,
    issue_type         TEXT        NOT NULL,                  -- one of the seven labels above
    issue_probs        JSONB       NOT NULL,                  -- {label: p}
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (transcript_id, chunk_index, chunk_text_sha256, recipe_id)
);
CREATE INDEX chunk_scan_recipe_id_idx ON chunk_scan (recipe_id);
```

- **Reads only; writes `chunk_scan` (and `fn_calls`).** The scan never
  touches `transcript_chunks`, `transcripts` or findings.
- **Dry-run unless `--yes`.** Without it the model calls are still made (and
  paid for once) and cached in `fn_calls`, but nothing is written to
  `chunk_scan`; a following `--yes` over the same chunks is served from the
  cache.
- **Write.** Model calls run outside any transaction (`--concurrency`,
  default 8). Each result is one statement (`db.InsertChunkScan`): it re-hashes
  the chunk's pristine text in the same snapshot and inserts only when it
  still matches `chunk_text_sha256` (else *changed*: nothing written, the
  next run picks the new text up), `ON CONFLICT` on the unique key `DO
  NOTHING` (*exists*). Rows are never updated; they go only with their
  transcript (a requeue).
- **Selection.** Chunks whose current text has no scan by the run's recipe
  or one equivalent to it (§1.9 "Equivalent recipes"):
  `--sample N` picks N in an order fixed by `--seed` (same seed, same
  library → same chunks); otherwise every candidate in `(transcript_id,
  chunk_index)` keyset pages, capped by `--limit`; `--book` filters by path
  substring.
- **Recipe.** Registered once at startup (`recipes`, insert-if-absent); the
  current `scan` recipe is set only by `earmark monitor` (single writer). A
  reply naming the model with a route prefix (`typesafe/jev-1.13.0`) answers
  under the run's own recipe (§1.9 `fn_calls` "Recipe"); no `MODELS_FILE`
  pin is needed for that. The run reports answers stamped with any other
  recipe (a cache hit from a call made under other settings) as *other
  recipe*.
- **GPU gate.** None: System One is hosted, so `earmark scan` ignores
  `runner_control.phase`.
- **Quality index.** `earmark_quality_index{scope,recipe}` (§2.16) is, per
  recipe, the mean `quality` over chunks whose **current** text it scanned,
  excluding `p_boilerplate > 0.5`, normalized to 0..1 as `(mean − 1) / 4`
  and weighted by chunk. `scope` is `library` (all), `asin_matched` (the
  chunk's book has a `book_metadata` row with a non-empty `asin`; §1.6 clears
  it on a conflict) or `unmatched`. A scope with no chunks has no series.

### 1.10 Step runs — `step_runs`

The ad-hoc batch steps — `earmark decide` (dry run, `--rung0-only`, `--yes`,
`revert`), `earmark scan` and `earmark eval` (`--sample`, a book,
`--backfill-*`) — run from `kubectl exec` or the hourly CronJob, not inside
the long-running pods. Each run records **one row** in `step_runs` while it
runs (`internal/runs`), so the dashboard ("Running now", §2.12.1, §2.14), `GET
/api/v1/runs` (§2.12) and the `earmark_step_run_*` metrics (§2.16) can show
what is running, what it is waiting on and how far it has got.

```sql
CREATE TABLE step_runs (
    id           BIGSERIAL   PRIMARY KEY,
    step         TEXT        NOT NULL CHECK (step ~ '^[a-z][a-z0-9_]{0,31}$'),
    mode         TEXT        NOT NULL CHECK (mode IN ('dry_run', 'write')),
    recipe_id    TEXT,                     -- no FK: a rung-0 replay never registers its recipe
    model        TEXT,
    args         TEXT,                     -- a short summary of the flags
    host         TEXT,                     -- os.Hostname(): the pod name in Kubernetes
    started_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at  TIMESTAMPTZ,              -- NULL iff status = 'running'
    status       TEXT        NOT NULL DEFAULT 'running'
                 CHECK (status IN ('running', 'done', 'failed', 'cancelled')),
    total        BIGINT CHECK (total >= 0), -- NULL = unknown
    done         BIGINT CHECK (done >= 0),
    counters     JSONB       NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(counters) = 'object'),
    cost_usd     FLOAT8 CHECK (cost_usd >= 0),
    error        TEXT,                     -- the error a failed/cancelled run ended with
    last_message TEXT                      -- the current phase
);
CREATE INDEX step_runs_running_idx    ON step_runs (started_at DESC) WHERE status = 'running';
CREATE INDEX step_runs_started_at_idx ON step_runs (started_at DESC, id DESC);
```

| Step | Mode | Total | Counters | Phases |
|---|---|---|---|---|
| `decide` | `write` with `--yes`, else `dry_run` | `--yes`: the work list's size (`db.DecideWorkCount`, the very query `DecideWork` pages, 10 s budget) capped by `--limit`; NULL when the count fails. Dry run: the sample size | one per decided finding: `apply`, `hold`, `reject`, `duplicate`, `reanchor` (`rung0_pass` with `--rung0-only`), plus `cached`, `errors` (a `jev_unavailable` hold's model error), `conflict_asks` (calls made only to rank a conflict with a finding outside the run), and with `--yes` `skipped`, `capped`, `duplicates` (rows written as duplicates, group members outside the page included — **not** the `duplicate` outcome, see below) | `sampling findings`, `counting work`, `loading page N`, `page N: loading chunks + rung-0`, `page N: asking jev-1.13.0`, `page N: writing batch i/n` |
| `decide_revert` | `write` with `--yes` | — (one transaction) | `moved`, `skipped`, `revoked`, `reflagged` | `previewing the undo` / `revoking decisions`, then `done` |
| `scan` | `write` with `--yes` | `--sample N`; NULL otherwise | `scanned`, `cached`, `fallback`, `errors`, `written` | `selecting chunks`, `asking <model>`, `writing chunk_scan` |
| `eval_sample` / `eval_book` | `write` with `--write` | `--sample N` / NULL | `evaluated`, `errors`, `findings` | `asking <model>` |
| `eval_backfill` | `write` with `--write` | NULL (`--limit` counts latched transcripts, not visited ones) | one per visited transcript: `latched`, `failed`, `not_embedded`, `skipped`; plus `chunks`, `chunk_errors`, `findings` | `judging <file> · asking <model>` |
| `eval_rejudge` | `write` with `--write` | NULL | one per judge call (chunk): `judged`, `cached`, `failed`, each tick adding the call's reported cost; per transcript `transcripts_complete` / `transcripts_partial` / `transcripts_failed` / `transcripts_skipped`, plus `findings` (rows inserted) | `asking <model>` |

`done` counts finished items; `cost_usd` sums the calls' reported cost
(cached calls are free). Older rows also carry the steps `asr_vote`
(`earmark asr-pilot vote`) and `asr_pilot` (`runner/pilot.py`), both retired
with migration 23 (§1.11); their counters are documented in this section as
of v0.51.0.

**`duplicate` and `duplicates` are two different counters of a decide run**
(`internal/decide/run.go` `tickOutcome`, `apply.go` `Apply`):

- `duplicate` is an *outcome* like `apply` or `hold`: one tick, counted in
  `done`, for each finding of the run's **own** work list (the sample, or the
  `--yes` work pages) that grouping classified as a duplicate of another
  finding's identical fix (§2.19 "Agreeing and conflicting findings"). Dry runs
  have it too. `done` is the sum of the outcome counters: `apply` + `hold` +
  `reject` + `duplicate` + `reanchor` (with `--rung0-only`: `rung0_pass` +
  `reject` + `duplicate` + `reanchor`).
- `duplicates` (`--yes` only) counts the rows the write phase actually moved
  `proposed → duplicate`. It is not an outcome and not part of `done`. A group is
  written whole, so it also holds the group members that are *not* in the work
  list of the page being decided — proposed findings of the same chunk on a later
  page, outside `--book`/`--issue-type`/`--shard`, or past `--limit`. Those are
  written as duplicates but never ticked (once written they leave the work list),
  which is why `duplicates` is normally larger (run 365: `duplicate` 207,
  `duplicates` 381). It can also be smaller: a duplicate ticked in the compute
  phase whose write was skipped (row locked, chunk changed, representative not
  written) is in `duplicate` but not in `duplicates`.

They count different things in different units; never add them. The
Prometheus series `earmark_step_run_items_total{outcome="duplicate"}` and
`{outcome="duplicates"}` carry them under the same names (§2.16).

- **Lifecycle.** Inserted at start (synchronously, so the run is visible at
  once), heartbeated, closed with `done`, `failed` (any error) or `cancelled`
  (SIGINT/SIGTERM — recorded even though the run's own context is gone). A
  heartbeat or close only touches a row still `running`
  (`UPDATE … WHERE status = 'running'`), so a late write never reopens a
  closed run.
- **Throttled, off the hot path.** Progress calls update memory only; one
  writer goroutine per run writes **at most once every 2 s and at least once
  every 30 s** (a heartbeat even with nothing new, so a run waiting on a slow
  model call is not mistaken for a dead one). Each write is one short
  statement on the pool with a 5 s timeout — **never inside a decide write
  transaction** — and holds no lock the step's own writes need.
- **Recording never fails the step.** Every store error is logged (the
  first, then every 20th) and swallowed; a failed insert is retried on later
  heartbeats; a row closed by someone else stops the writes. Proved by
  `TestIntegrationRecordingFailureNeverFailsTheStep` and
  `TestIntegrationRevertRecordsStepRun` (step_runs dropped mid-test).
- **Stale is computed at read time.** A process that dies (a killed `kubectl
  exec`, an OOM, an evicted pod) leaves its row `running` with a heartbeat
  that stops advancing. Readers call a running row **stale** when
  `now() − heartbeat_at > 2 min` (`db.StepRunStaleAfter`), comparing the
  database clock with itself; its elapsed time ends at the last heartbeat.
  Nothing reaps rows. The active list holds open rows whose heartbeat is
  under 24 h old (`db.StepRunAbandonAfter`); older ones are listed with the
  recent runs, still stale.
- **Reads** are two index-backed `LIMIT` queries (`db.StepRuns`): the open
  runs newest first (partial index), and the newest other runs.
- `DEBUG_DB_RESET` drops the table with the rest (§1.8).
### 1.11 Second-ASR pilot (retired) — `pilot_texts`, `finding_asr_votes`

The second-ASR pilot ran two more ASR models over tracks that already had a
production transcript — IBM Granite Speech 4.1 2B (`ibm-granite/granite-speech-4.1-2b`)
and NVIDIA Canary-Qwen 2.5B (`nvidia/canary-qwen-2.5b`) — and recorded, for
each held finding, which reading each model heard. It is **finished**. Its
writer (`runner/pilot.py`) and its tooling (`earmark asr-pilot vote` /
`report`) were removed with migration 23, which replaced the 547 MB
`pilot_transcripts` table with `pilot_texts`: only what the decide step still
reads. Nothing writes either table any more. Pilot output never touched
production: no `transcripts` row, no job, no chunk, no embedding.

Two decide readers remain:

- the **spelling pass** (§2.19 "One spelling per book") reads `pilot_texts`
  through `db.StreamPilotText`: the newest `full`-scope row per (track,
  model), by `created_at` then `id`, in `id` order;
- the **audio-vote rung** (§2.19 "Audio-vote rung") reads
  `finding_asr_votes` through `db.AudioVoteWork` / `db.CurrentASRVotes`. It
  counts a vote only under its configured rule (`detail.rule`), by a
  configured `(model_id, model_revision)` — the vote row's own columns — and
  against the finding's current `chunk_text_sha256`.

```sql
CREATE TABLE pilot_texts (                       -- migration 23; one row per former pilot_transcripts row
    id                       BIGINT      PRIMARY KEY,  -- = the pilot_transcripts id (no sequence: nothing inserts)
    file_path                TEXT        NOT NULL,     -- = transcription_jobs.file_path
    production_transcript_id UUID        NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE,
    model_id                 TEXT        NOT NULL,     -- HF model id
    model_revision           TEXT        NOT NULL,     -- HF commit sha
    scope                    TEXT        NOT NULL DEFAULT 'full' CHECK (scope IN ('full', 'findings')),
    raw_text                 TEXT        NOT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (file_path, model_id, model_revision, scope)
);
CREATE TABLE finding_asr_votes (
    id                  BIGSERIAL   PRIMARY KEY,
    finding_id          UUID        NOT NULL REFERENCES transcript_findings (id) ON DELETE CASCADE,
    pilot_transcript_id BIGINT      NOT NULL REFERENCES pilot_texts (id) ON DELETE CASCADE,  -- the pilot row voted against
    model_id            TEXT        NOT NULL,        -- = that pilot row's model_id
    chunk_text_sha256   TEXT,                        -- the chunk revision voted against
    span_start_sec DOUBLE PRECISION, span_end_sec DOUBLE PRECISION,  -- the span's production word times
    vote                TEXT        NOT NULL CHECK (vote IN ('heard_replacement', 'heard_original', 'neither', 'unmappable', 'style_only')),
    heard_text          TEXT,                        -- as the pilot wrote it (case + punctuation kept)
    detail              JSONB       NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(detail) = 'object'),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    model_revision      TEXT        NOT NULL,        -- migration 23: = that pilot row's model_revision
    UNIQUE (finding_id, pilot_transcript_id)
);
```

- **`pilot_texts`** keeps the `pilot_transcripts` ids, text, scope and
  timestamps verbatim, so the spelling pass reads exactly what it read
  before. Scope `full` is the whole track; `findings` rows (only the windows
  around held findings) are kept because votes point at them, and the
  spelling pass skips them. Segments, backend, window, timing and VRAM
  columns were dropped: take a `pg_dump -Fc -t pilot_transcripts` before
  applying migration 23, and restore it after a Down with
  `pg_restore --data-only -t pilot_transcripts`.
- **`finding_asr_votes.pilot_transcript_id`** is kept as named (it is in the
  audio-vote rung's `finding_events.detail` snapshots, §2.19) and now
  references `pilot_texts (id)` — the same ids. `model_id` and
  `model_revision` are the pilot row's, copied by migration 23, so the rung
  reads them without a join.
- **Vote vocabulary** (`internal/asrpilot`): `heard_replacement` /
  `heard_original` — the model heard that reading at the finding's span;
  `neither`; `unmappable` — the span could not be placed in time
  (`detail.reason`); `style_only` — a case, punctuation or spelling-variant
  correction, what was heard in `detail.style_vote`, never counted as
  agreement on the word. `detail.rule` names the vote procedure
  (`asr_vote@v2`, earlier `asr_vote@v1`); its full specification is this
  section as of v0.51.0.
- **Lifetime: a requeue deletes the pilot data.** A requeue (§1.4) supersedes
  the findings and deletes the production transcript; `ON DELETE CASCADE`
  then deletes that track's `pilot_texts` rows **and, through them, their
  votes**. They are not archived and can no longer be recomputed.
  **`earmark requeue` prints a warning with the number of pilot texts and
  votes it will delete** (`db.PilotRowsForJobs`), in the preview and before
  `--yes` applies, so they can be backed up first. The dashboard's requeue
  buttons do not warn. A finding's votes are deleted with the finding.
- **Rolling back migration 23** recreates `pilot_transcripts` empty (17's
  schema) and refuses while `pilot_texts` or `finding_asr_votes` has rows,
  unless the session sets `earmark.allow_data_loss = 'on'`; it then deletes
  the votes too (17's foreign key cannot hold without their pilot rows).
  Restore the table with `pg_restore --data-only -t pilot_transcripts` from
  the dump above.

### 1.12 Runner self-report — `runner_reports` (migration 22)

Checking the GPU host needs no remote shell. The runner
(§2.12.3) carries a self-report on its liveness heartbeat
(`POST /api/v1/asr/heartbeat`, every poll cycle): who and where it is, the GPU
it sees, its latest failure, and its most recent WARNING-and-above log lines.
The server keeps the **latest copy per runner identity** and serves it
read-only: a summary per runner in `GET /api/v1/status` (`runnerReports[]`)
and the full report, log tail included, at `GET /api/v1/runner/report`
(§2.12).

```sql
CREATE TABLE runner_reports (
    runner      TEXT        PRIMARY KEY
                            CHECK (char_length(runner) BETWEEN 1 AND 200), -- RUNNER_IDENTITY
    version     TEXT,        -- the heartbeat's version: the tag the runner runs
    host        TEXT,        -- the runner host's hostname
    pid         BIGINT,      -- the runner's process id
    started_at  TIMESTAMPTZ, -- when the runner process started
    gpu         JSONB CHECK (gpu IS NULL OR jsonb_typeof(gpu) = 'object'),
    last_error  JSONB CHECK (last_error IS NULL OR jsonb_typeof(last_error) = 'object'),
    log_tail    JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(log_tail) = 'array'),
    reported_at TIMESTAMPTZ NOT NULL DEFAULT now(), -- the server's clock at the last report
    applies_lexicons BOOLEAN                        -- migration 28: NULL = the runner did not say
);
CREATE INDEX runner_reports_reported_at_idx ON runner_reports (reported_at DESC);
```

- **`gpu`** — `{"name", "vramUsedMb", "vramTotalMb", "utilPercent"}`, each
  nullable (whatever the probe could read), or NULL when the runner could not
  read the GPU at all. VRAM is device-wide (other processes included).
- **`last_error`** — `{"message", "at", "kind"}`: the runner's latest failure
  since it started, or NULL. `kind` is `job_failed` (a permanent failure marked
  a job failed), `job_transient` (a job was released transiently after its
  retries were spent) or `claim_loop` (a poll cycle's control read or claim
  failed — an API outage, a rejected token, an unreachable database). `at` is
  the runner's clock, RFC 3339.
- **`log_tail`** — `[{"at", "level", "logger", "message"}, …]`, oldest first:
  the runner's last ≤ 50 log records at WARNING and above.
- **`applies_lexicons`** (migration 28) — the heartbeat's `appliesLexicons`:
  `true` when the runner transcribes with a book's lexicon terms (the Python
  runner: `ASR_BIASING_ENABLED` on — NeMo word-boosting — or
  `ASR_NEMOTRON_ENABLED` on — Nemotron's prompt, §2.22), `false` when it does not, NULL when an
  older runner did not say (read as `false`). It is the gate of the lexicon
  coverage `redo` state (§2.21 "Coverage"). Served as `appliesLexicons` on
  `runnerReports[]` and `GET /api/v1/runner/report`.

**Best-effort; liveness decides.** The heartbeat's liveness `UPDATE
runner_control` (§2.12.3) runs first, unchanged, and alone decides the
response. The report is decoded leniently — a report the server cannot use (a
field of the wrong type, a `runner` outside 1–200 characters) is skipped with
a warning — and upserted under its own 5 s deadline after the liveness stamp;
a failed upsert is logged and the heartbeat still answers `204`. A heartbeat
without `runner` (an older runner) writes no report.

**Retention.** One row per runner identity, replaced on every report
(`reported_at = now()`). The same transaction keeps only the **20 most
recently reported** rows: a runner without a fixed `RUNNER_IDENTITY` takes a
new one (`earmark-runner-pid-<pid>`) on every start, and the last report of a
runner that died is what an operator most wants to read, so rows are trimmed by
count, never by age. Nothing else writes the table; the readers are the two
endpoints above.

**Bounds.** The runner caps every message at 1000 characters, the log tail at
50 records and the whole report at 32 KiB serialized (dropping the oldest log
records first); the heartbeat body limit stays 64 KiB. The server re-caps what
it stores whatever the client sent — strings truncated (`runner`, `version`,
`logger` and the GPU `name` 200 characters, `host` 255, `kind`/`level` 32,
each `at` 64, each `message` 1000), the log tail to its last 50 records, NUL
characters removed — and stores its own re-serialization, never the client's
bytes. `startedAt` that is not RFC 3339 is stored as NULL.

**Redaction (the runner's obligation).** Every string is redacted before it
enters the runner's log buffer and again before the report leaves the
process: the literal `EARMARK_RUNNER_TOKEN` value, `Bearer`/`Basic`/`Digest <x>`,
URL userinfo passwords (`scheme://user:pass@` → `scheme://user:***@`), and
`key=value`/`key: value` pairs whose key ends in `password`, `passwd`, `pwd`,
`pass`, `secret`, `token`, `key` (so `api_key`, `AWS_SECRET_ACCESS_KEY`, `?key=`),
`auth`, `sig`, `signature`, `cookie`, `credential(s)` or `session`
(case-insensitive) → `key=***`. Deliberately broad: an over-masked log line is
cheap, a leaked credential is not. A
quoted value runs to its closing quote past backslash-escaped characters
(`"ab\"cd"` is one value); one with no closing quote is masked to the end of
the text. A huge message is cut to 4× the message cap before the patterns
run, so the cut cannot expose part of a secret: the token is replaced in the
whole text first, and URL userinfo whose `@` fell past the cut is masked to
the end. Lone surrogates (a non-UTF-8 file name) become `?`, so a report
always encodes. The server does not redact. Log lines still carry operational detail (book paths,
host names), so the read endpoints are open like the other `/api/v1` reads —
no token (§2.12), so expose them on a trusted network only — and the content is capped as above.

**GPU probe.** Cheap and best-effort: the name and VRAM from `torch.cuda`
(`get_device_name`, `mem_get_info`) only when torch is already loaded, the
utilization (and anything torch could not give) from `pynvml` when importable,
else `nvidia-smi --query-gpu=utilization.gpu,memory.used,memory.total,name
--format=csv,noheader,nounits` with a 5 s timeout; at most once per 60 s, the
result cached in between. Any failure is `gpu: null`; it never breaks the
heartbeat.

---

## 2. DEPLOYMENT INTERFACE CONTRACT

### 2.1 Identity

| Property | Value |
|----------|-------|
| Go binary image | `ghcr.io/jedwards1230/earmark` |
| Helm chart OCI ref | `oci://ghcr.io/jedwards1230/charts/earmark` |
| Workload names | derived from the release (`<release>-mcp`, `<release>-ingest`, Service `<release>`) |
| CNPG cluster name | `<release>-pg` (rw service `<release>-pg-rw`) |

The namespace and Ingress hostname are the installer's choice (`ingress.host`).

### 2.2 MCP Transport

| Property | Value |
|----------|-------|
| Transport | `streamable-http` |
| Session mode | stateless (`StreamableHTTPOptions.Stateless`): no `Mcp-Session-Id`, POST only (GET/DELETE answer `405`) |
| Container port | `8081` |
| URL path | `/mcp` |
| In-cluster URL | `http://<release>.<namespace>:8081/mcp` |

Point any MCP client or gateway at the in-cluster URL with the
`streamable-http` transport.

The HTTP handler **must stay stateless**. go-sdk serves protocol revision
`2026-07-28` over streamable HTTP only on a stateless handler. A stateful one
also rejects, with `-32022`, any call whose `_meta` carries
`io.modelcontextprotocol/protocolVersion`, even at a legacy version, and
ContextForge forwards that key from its clients. Nothing in this server needs a
session: there are no server-to-client requests, no progress or logging
notifications, and the tools and resources (§2.2.2) are fixed at startup. The stdio
transport is unaffected.

#### 2.2.1 MCP Tools

The MCP server exposes **11 tools**: **9 are read-only** (no side-effects) and
**2 write** — `decide_transcript_correction` and `create_transcript_correction`,
the human gate on the correction overlay (§2.17). `list_transcript_corrections`,
the third correction tool, is itself read-only — it is a worklist query, not a
decision. The two search tools default to the **whole library** and take an
optional `book` to scope to a single title. (The legacy `browse_audiobook_library`
tool was removed — `list_books` strictly dominates it; its tree view is folded in
via `list_books format=tree`.)

**What the write tools may write.** Both are narrow by construction: they write
only `transcript_findings` (the decisions layer — a `patch_state` transition, or
a new human-authored row) and `transcript_chunks.embedding_stale` (the flag that
triggers the rebuild pass's re-embed). Neither ever writes
`transcripts.segments`/`transcripts.raw_text` — the immutable ASR record — and
neither ever writes chunk *text*: the projection is regenerated and the overlay
replayed onto it on every embed, so text written anywhere else would just be
overwritten by the next rebuild (§2.17). Both carry non-read-only tool
annotations (`ReadOnlyHint: false`, `DestructiveHint: false`,
`IdempotentHint: false`), so an MCP host can prompt a user for confirmation
before calling either — deciding the same finding twice is refused by the state
guard rather than being silently idempotent, and `create_transcript_correction`
genuinely creates a new row on each call, so neither tool could honestly claim
otherwise.

**Who may write, and who wrote.** Any client that can reach `/mcp` can call the
two write tools: the transport is meant for a trusted network, no write deletes
anything or touches transcript provenance, and every decision can be reversed.
Each write is attributed to its caller (§2.2.3), and a caller whose identity
fails its check is refused.

**Chunks vs segments** — two granularities of the same text, surfaced by
different tools: a **chunk** is the embedding/search unit (~hundreds per book; a
chunk is *tens of consecutive segments* grouped to a token budget), while a
**segment** is a sentence-sized unit derived from the per-word timestamps
(silence-gap split with a duration cap, §1.2.1 — typically a few seconds, many
per chunk) that always carries its own `words[]`. The search tools +
`get_chunk_context` operate on **chunks**; `get_transcript` paginates
**segments** (and, with `includeWordTimestamps=true`, their per-word times) — or,
for a track with reviewed corrections, **chunks** of the corrected text.

| Tool | Purpose | Key params |
|------|---------|-----------|
| `list_books` | Library **inventory**: per book → author, title, track progress (done/total), total duration, word count, embedded-chunk count. Em dash / 0 for books with no `run_metrics` yet. Ordered **transcribed-first** (fully-done books, then partial, then fully-pending). Leads with a one-line whole-library summary (`Library: T books — P fully transcribed, Q with pending tracks.` — TRUE totals across the library, not just the page). `format=flat` (default) **omits each book's `dir:` line** to keep the payload small; `format=tree` groups rows under their authors **and** keeps the `dir:` line; `format=series` groups rows under their **series name**, ordered by sequence within each group, with a trailing **"No series"** group so no book disappears (a book in several series is listed under each — by design). | `author?` (substring filter), `series?` (case-insensitive substring on `book_metadata.series`, §1.6 — so `Dune` matches both `Dune #2` and `The Dune Sequence #13`; books with no series row are excluded), `format?` (`flat` default \| `tree` \| `series`), `limit?` (default 50), `offset?` |
| `show_library` | The same books shown to a **person**, for the library app (§2.2.2), with cleaned titles, lengths and progress. Read-only. Its own tool, because models call `list_books` to resolve titles in the middle of other work. Stops itself after 25 s like `show_passages`. | `author?`, `series?` (the filters of `list_books`), `limit?` (100, at most 500), `offset?` (0) |
| `semantic_search_audiobooks` | Vector-similarity (meaning) search; hits show a real cosine `similarity: NN%`. Whole library by default; `book` scopes it. `snippet?` caps each hit's quoted text (leading **preview** — no sub-chunk match position). | `query` (required), `book?`, `threshold?` (0.3), `limit?` (10), `snippet?` (max chars; floored to 80) |
| `text_search_audiobooks` | Trigram literal/keyword search; hits are labelled **"ranked by trigram match"** (NOT a similarity %, which would mislead on a literal hit). A chunk matches when it is trigram-similar to the query (pg_trgm `%`) **or** contains it as a substring once both are folded by `search_fold` (migration 30): case, punctuation and apostrophes are ignored, so `blood as I was saying` finds `blood, as I was saying.` and `OBrien` finds `O’Brien`; letters and digits are Unicode's whatever the cluster locale (`ZOË` finds `zoë`); a query that folds to nothing (punctuation only) matches nothing, and `%`, `_` and `\` are punctuation like any other (word separators, never wildcards: `bl__d` finds `bl-d`). Ranked by `similarity(text, query)`; the returned text is the stored chunk text, never the folded form. Whole library by default; `book` scopes it. `snippet?` returns an excerpt **centred on the match**, located the same folded way. | `query` (required), `book?`, `limit?` (10), `snippet?` (max chars; floored to 80) |
| `show_passages` | The same search shown to a **person**: hits grouped by book, for the passages app (§2.2.2). `by=meaning` runs the semantic search (threshold 0.3), `by=words` the trigram one. Read-only. Its own tool, not an app on the search tools, because those are called many times while a model looks around and would open the app each time. Stops itself after 25 s with an error that suggests naming one book, so an app gets an answer before its host gives up on the call. | `query` (required), `by?` (`meaning` default, `words`), `book?`, `limit?` (10, at most 20) |
| `show_transcript` | A transcript for a **person** to read, opened at a passage or at a book's start, for the reader app (§2.2.2). It returns **chunks** (the text search returns, corrections included): the one it opens at with one on either side, then two per page through `after` / `before`. Paging carries on into the book's next or previous audio file. No call reads a whole track, and it stops itself after 25 s like `show_passages`. Read-only. Its own tool, because `get_transcript` and `get_chunk_context` are how a model reads, many calls at a time. | one of: `find?` (exact words, folded as `text_search_audiobooks` folds them; the best hit that contains them is opened), `chunkID?` (a search hit), `book?` (alone: open at its start; with `find`: search only in it), `after?` / `before?` (a chunk ID) |
| `get_transcript` | Read a track's full transcript (paginated — `raw_text` can be 600k+ chars). When the track has reviewed corrections it serves the **corrected** text — the chunk projection search returns — as **chunks** with their time ranges and no word timestamps (`corrected: true`); otherwise the ASR record as timestamped **segments** (`corrected: false`). Multi-track book → returns a track chooser to pick a `trackID`. Per-word timestamps are **hidden by default**; `includeWordTimestamps=true` returns the ASR segments with each segment's `words[]` (word/start/end, plus score/speaker when present) for "exactly when was X said" queries — always the uncorrected text, flagged in `note` when corrections exist. | `book?` or `trackID?` (one required), `offset?` (0), `limit?` (50 segments; 10 chunks, max 25, in corrected mode), `includeWordTimestamps?` (false) |
| `get_chunk_context` | Surrounding **chunks** around a chunk. `chunkID` is the **UUID** in a search hit's `ID` field. | `chunkID` (required, the search-hit UUID), `contextWindow?` (**default 1** → ~3 chunks; clamped to 0–50 to bound the response size) |
| `list_transcript_corrections` | Read-only review **worklist** (§2.17): each row is a finding with pristine chunk context, an anchor-resolution status, and its legal next actions (`allowedActions`). Defaults to the undecided (`proposed`) queue. | `state?` (comma-separated patch states, or `all`/`any`; default `proposed`), `book?`, `path?`, `id?` (a single finding), `min_confidence?` (0), `limit?` (20, capped 200), `offset?` (0) |
| `decide_transcript_correction` | **Writes.** Accept / reject / revert / reconsider one finding — drives `db.SetPatchState`, validated against `patch.CanTransition` and compare-and-swapped on the expected current state. Accept/revert flag the chunk `embedding_stale`; reject changes no text. An `unanchorable` finding offers no action (only `earmark reanchor` moves it, §2.17). | `id` (required), `action` (required: `accept`\|`reject`\|`revert`\|`reconsider`), `expected_state?` (optional CAS guard) |
| `create_transcript_correction` | **Writes.** The direct-edit escape hatch: records a correction no model proposed, after passing the same gates an accepted judge patch passes (anchor resolution, chunk-hash verification, overlap refusal). Writes no transcript text; flags the chunk `embedding_stale`. | `chunk_id` (required), `original_text` (required, verbatim span), `correction` (required, non-empty), `occurrence?`, `offset?` (hint only — the stored anchor is always the resolved position), `issue_type?` (default `other`), `expected_chunk_sha256?`, `dry_run?` (default `false`) |

**Structured output**: every tool advertises an `outputSchema` and returns
`structuredContent` (machine-readable) **in addition to** the existing
human-readable text, which is kept as the spec-required back-compat fallback
(`content[0]`). The structured payloads are: the two search tools +
`get_chunk_context` → `{ kind, query?, count, results[] }` (`kind` is
`semantic` \| `trigram` \| `context`; `results` are the chunk rows, with each
row's `content` honouring the `snippet` window when one is set);
`list_books` → `{ format, books[], totals, total, offset, nextOffset? }`;
`get_transcript` → `{ kind: "transcript", filePath, language, modelName,
durationSeconds, corrected, unit, segments[] | chunks[], offset, limit,
totalSegments, totalChunks?, correctedChunks?, note?, nextOffset? }` for a
page, or `{ kind: "trackChooser", book, tracks[] }` when a book has multiple
tracks. `corrected` is always present and says which text the page is:
`false` → `unit: "segment"`, `segments[]` from the immutable ASR record;
`true` → `unit: "chunk"`, `chunks[]` of the corrected projection (§2.17), each
`{ chunkID, chunkIndex, start, end, text, corrected }` (`corrected` marks a
chunk that differs from the ASR text), with **no word timestamps**.
`offset`/`limit`/`nextOffset` count `unit`s. A track is served corrected when at
least one of its chunks' projected `text` differs from its pristine
`source_text` — i.e. exactly when search would return different text from the
ASR record; an accepted correction not yet rebuilt into the projection does not
count yet. `totalChunks`/`correctedChunks` are set whenever corrections exist,
including when `includeWordTimestamps=true` forces the ASR segments (then
`note` says the text is UNCORRECTED and how to get the corrected text). If the
corrected text cannot be read the call fails (`isError`) rather than serving
the ASR text as though there were no corrections. Each segment is `{ start, end,
text }`; with `includeWordTimestamps=true` it also carries `words[]` — each `{
word, start, end, score?, speaker? }` (`score`/`speaker` present only when the
ASR backend supplied them). The `words` field is **omitted entirely** by
default. (**Additive response-shape change**: `corrected`/`unit` are new on every
transcript page; a track with no corrections returns the same `segments[]` page
as before, and a track *with* corrections now returns `chunks[]` instead.)
`show_passages` → `{ query, by, book?, count, books[] }`, each book `{ title,
author?, passages[] }` (best hit first; titles without their catalogue id), each
passage `{ chunkID, text, preview?, place, position?, similarity? }` in story
order. `place` is ready to show: the chapter and the time in the book, or the
time in the audio file when an earlier file of the book has no known length.
`position` (0–1 through the book) is omitted until every file's length is known.
`similarity` is set for `by=meaning` only: a word hit's rank is a trigram score.
`preview` is an excerpt around the matched words (`by=words`).
`show_transcript` → `{ title?, author?, find?, openAt?, chunks[], before, after,
note? }`: consecutive chunks of one book, each `{ chunkID, text, place, section?
}`. `place` is worded as in `show_passages` and `section` is the chapter in it.
`openAt` is the chunk it opened at, omitted at a book's start and when paging.
`before` and `after` are `{ more, note? }`: whether the text goes on, or a note
saying why not (the book ends, or the neighbouring audio file has no text yet).
Words that occur nowhere give an empty `chunks[]` and a `note`, not an error.
`show_library` → `{ author?, series?, total, offset, books[] }`, each book `{
dir, title, author?, ref, series?, seconds?, files, done, failed? }`. `title` has
no catalogue id; `ref` is what to pass as another tool's `book` argument, the
bracketed catalogue id when the directory carries one. `seconds` covers the audio
files transcribed so far and is omitted while no length is known.
Bad user input (missing/unmatched `book`, bad `chunkID`, etc.) returns a
tool-execution error (`isError`), never a protocol error.

**Series in structured output** (**additive response-shape change** — no existing
field changed type or meaning, and nothing was removed): both the `list_books`
`books[]` entries and the search / `get_chunk_context` `results[]` rows carry a
new optional `series` array parsed from `book_metadata.series` (§1.6). Each entry
is `{ name, sequence? }`; `sequence` is a **string**, not a number, because
novellas are commonly `#1.5` and non-numeric positions exist — a numeric type
would truncate or reject real values. A book can be in several series, so the
array can hold more than one entry (`"Dune #2, The Dune Sequence #13"` →
`[{"name":"Dune","sequence":"2"},{"name":"The Dune Sequence","sequence":"13"}]`).
The field is **omitted entirely** (`omitempty`) for a book with no series
metadata — the common case for path-sourced books — so a consumer that ignores it
sees a byte-identical payload. `list_books format=series` regroups only the text
rendering; the structured `books[]` stays the same flat page in all three formats.
The whole-library summary line is scoped by `author` only, **not** by `series` —
it answers "how big is the library", while `total` reports the filtered count.

**Snippet windows** (`snippet` on both search tools): omitted → the full ~400-word
chunk (backward-compatible). When set, the hit's quoted text is truncated to
~`snippet` chars with a `…(truncated, use get_chunk_context for full text)`
marker. The cap applies to **`structuredContent.results[].content` as well as
the human-readable text rendering** — a structured consumer never receives the
full chunk when a window is set (the structured row carries the bare excerpt,
whose leading/trailing `…` already signal truncation; the prose marker is
text-rendering only, since `chunkID` already names the follow-up call). Text
search centres the window on the literal query match; semantic search returns a
**leading preview** (there is no sub-chunk match position) and
`get_chunk_context` returns the full surrounding text. A positive value below 80
is raised to 80 so the excerpt stays readable, and a value above 4000 is capped
to 4000 (well past a full chunk, so the cap only guards against absurd inputs).

**`book` resolution** (both search tools + `get_transcript`): the `book` string
is resolved to a single canonical `file_path` directory prefix via
`GetBookSummaries`. Matching is **ASIN-aware** to avoid catalogue-id collisions:

- A **bracketed catalogue id** in the query (`[B0…]` or `[<digits>]`, e.g.
  `[1984832069]`) is matched against each book's embedded ASIN **exactly**.
- Otherwise the query is substring-matched against the human **title + author**
  label **with the bracketed ASIN stripped** — NOT the raw path/ASIN. So
  `book="1984"` resolves to a *1984* title (and Orwell) but never to a book whose
  ASIN merely contains `1984` (e.g. Kahneman's *Noise* at ASIN `1984832069`).

Zero or multiple matches return a helpful error listing the candidates.

**Result formatting (search + context):** chapter mapping **is** populated when
the book has a provider chapter list (`book_metadata.chapters`, §1.6 — in
practice an ABS-enriched book). The formatter still **suppresses the chapter
label entirely** when there is no real chapter data (chapter index 0 AND empty
title) — no misleading `Chapter 0:` prefix is emitted. A populated chapter
(non-zero index or a non-empty title) renders as `Chapter N: <title>`, where
`<title>` is the debris-cleaned chapter title (§1.6).

**Chapter time bases (search + context):** a chunk's `startSec`/`endSec` are
**track-relative** — offsets into the chunk's own audio file, because there is
one ASR transcript per track — while a provider chapter list is **book-absolute**
across all of a book's tracks concatenated in play order. Mapping a chunk to a
chapter therefore adds the chunk's **track offset within the book** (the summed
durations of the preceding tracks, from `transcripts.duration_seconds` ordered by
`file_path`) before the lookup. Single-track books have a zero offset and are
unaffected. When the offset cannot be established — a preceding track has no
transcript row yet, or a NULL/zero `duration_seconds` — the chapter fields are
left **unset** and the label is suppressed: a missing chapter label is honest,
a plausible-but-wrong chapter title is not.

**Per-result metadata fields** in the structured payload of both search tools and
`get_chunk_context`: `wordCount` is the whitespace-delimited word count of the
**full** chunk text (not of a `snippet`-truncated excerpt); `totalChapters` is the
size of the book's provider chapter list (`0` means "no chapter data for this
book"); `fileChecksum` is the SHA-256 of the chunk's track from `transcripts`.
The former `chunkStart`/`chunkEnd` fields (character offsets into `raw_text`)
**have been removed** — no such column exists and no writer ever populated them,
so they always serialized as `0`; use the populated `startSec`/`endSec` time
offsets instead. This is a response-shape change to the structured payload; the
human-readable text output is unchanged apart from the now-rendered
`| Words: N` citation segment and the now-populated chapter label.

**Scoped semantic search query strategy (`book` set):** scoped semantic search
does **NOT** add a `WHERE file_path LIKE` predicate to the HNSW query — pgvector
HNSW returns the global top-K then filters, so a selective single-book filter
under-returns (filtered-ANN recall loss). Instead it runs an **exact (non-HNSW)
distance scan within the book**: the `file_path` btree
(`transcript_chunks_file_path_idx`, usable under C-collation for the `LIKE
prefix || '%'` prefix) narrows to that book's few-hundred chunks first, then an
exact `ORDER BY embedding <=> $vec LIMIT $k` orders them — fast AND recall-perfect.
Unscoped semantic search keeps using the HNSW index.

#### 2.2.2 MCP Apps

An MCP App is an HTML page a host shows next to a tool's result. Each app is one
resource, `ui://earmark/<app>` with MIME type `text/html;profile=mcp-app`, and
the tool that opens it names it in `_meta.ui.resourceUri`. Hosts without the
extension ignore both; the tool's text and structured content stand alone.

| App | Opened by | Calls |
|-----|-----------|-------|
| `ui://earmark/passages` | `show_passages` | `show_passages` (try again), `get_chunk_context` (read around a passage) |
| `ui://earmark/reader` | `show_transcript` | `show_transcript` (try again, earlier and later text) |
| `ui://earmark/library` | `show_library` | `show_library` (try again, and on opening the whole library as it is now, page by page) |

The pages are built from `views/` and embedded in the binary. They load nothing
from the network, and they work without forms, storage or pop-ups, which hosts
may block. `MCP_VIEWS_DIR` (§2.4) serves them from disk during development.

#### 2.2.3 Who made an MCP write

`decide_transcript_correction` and `create_transcript_correction` record who
called them in `transcript_findings.decided_by` and in `finding_events.actor`,
which the audit endpoint serves (§2.12.2). The name comes from the HTTP request.
**No tool argument can set it**: the model fills in the arguments, so neither
tool has one, and a `decided_by` sent by an older client is ignored.

| Caller | Recorded as | Believed because |
|---|---|---|
| A person | `mcp:person:<sub>[:<name>]` | `X-JWT-Assertion` holds their token, and its ES256 signature, issuer, audience and expiry check out |
| An agent | `mcp:agent:<name>` | `X-Agw-Agent` holds the name, beside `Authorization: Bearer <MCP_GATEWAY_TOKEN>` |
| Anyone else | `mcp:unidentified` | no identity on the request, or of a kind this server isn't configured to check |

- `<sub>` is the stable id, URL-escaped so it never contains `:`. `<name>` is
  for reading only: the verified email, else the username, as it was that day.
- An identity that is **present but fails its check refuses the write**
  (`isError`, nothing recorded). So do two identities on one request. The cause
  goes to the log, never the token.
- Only the two write tools look at the identity (a `dry_run` included). Search
  and reading never do, so they work when the sign-in service is down. Its keys
  are fetched on the first signed-in write, cached, and fetched again only for an
  unknown key id.
- With nothing configured, the headers are ignored and writes work as before.
- The MCP gateway must set each header itself and strip the caller's copy. It must
  send `MCP_GATEWAY_TOKEN` only where it names an agent.
- Rows written before this section existed hold `mcp:<text>`, where the text was
  whatever the caller claimed. Read nothing into it, even if it looks like one of
  the forms above. `finding_events.created_at` dates a row.
- All three forms keep the `mcp:` prefix, so readers that count `mcp:` as a
  reviewer's decision (§2.15, §2.19 `--calibrate`) count agents too, as before.

### 2.3 Embeddings

| Property | Value |
|----------|-------|
| Default base URL | `http://ollama:11434/v1` |
| Embedding model | `nomic-embed-text` |
| Vector dimension | **768** |

The pgvector column storing embeddings MUST be declared as `VECTOR(768)`.
The `nomic-embed-text` model produces 768-dimensional vectors and is already
available in the cluster's Ollama instance. Any change to the model requires
a full re-embedding of all chunks and a column type migration.

#### Task-instruction prefixes (nomic-embed-text)

`nomic-embed-text` is trained with **task-instruction prefixes** and runs in an
undefined regime without them. The two sides of the pipeline MUST use different
prefixes so stored vectors and query vectors land in the same learned space:

| Side | Prefix | Where applied |
|------|--------|---------------|
| Document (stored/indexed passages → `transcript_chunks.embedding`) | `search_document: ` | `Embeddings.EmbedDocuments` (worker embed path) |
| Query (search query string) | `search_query: ` | `Embeddings.EmbedQuery` (`Search` / `SearchInBook`) |

Prefixing is **model-gated**: it applies only when the resolved embeddings model
name contains `nomic` (case-insensitive). A model not trained with these prefixes
(e.g. `bge-m3`) receives the text verbatim, since the wrong prefix would degrade
retrieval. The document/query divergence is enforced in `internal/openai`
(`EmbedDocuments` vs `EmbedQuery`) — these two methods MUST NOT collapse to one
prefix.

**Operational note**: changing whether/which prefixes are applied makes existing
stored vectors incompatible with new query vectors. After deploying a prefix
change, run a full re-embed (`earmark requeue --reembed "" --yes`); until then
semantic search is *more* wrong (query prefixed, stored not), so the re-embed
must accompany the rollout. Dimension is unchanged (768) — no schema migration.

### 2.4 Environment Variables (canonical names)

All env var names are fixed. No synonyms, no alternatives.

#### Go service (in-cluster Deployment)

| Variable | Required | Default / Notes |
|----------|----------|-----------------|
| `DATABASE_URL` | yes | PostgreSQL DSN: `postgres://earmark:<pass>@earmark-pg-rw.earmark:5432/earmark` |
| `PGHOST` | no | Convenience alias; `DATABASE_URL` takes precedence |
| `PGPORT` | no | Convenience alias |
| `PGUSER` | no | Convenience alias |
| `PGPASSWORD` | no | Convenience alias |
| `PGDATABASE` | no | Convenience alias |
| `EMBEDDINGS_BASE_URL` | no | **Deprecated** — `http://ollama:11434/v1`. Superseded by `AI_ENDPOINTS` (§2.14); still honored (synthesized into a `_legacy` embeddings endpoint) when `AI_ENDPOINTS` is unset. |
| `EMBEDDINGS_MODEL` | no | **Deprecated** — `nomic-embed-text`. See `EMBEDDINGS_BASE_URL` above and §2.14. |
| `AI_ENDPOINTS` | no | JSON array of AI endpoint descriptors (the AI endpoint registry, §2.14). When set, `AI_ROLES` is required and the `EMBEDDINGS_*` vars are ignored. **Malformed value is fatal** (fail-closed). Empty → the `EMBEDDINGS_*` legacy path applies. |
| `AI_ROLES` | no | JSON object binding role names (`embeddings`, `eval`, `decide`, `scan`) to endpoint IDs (§2.14). Required when `AI_ENDPOINTS` is set. |
| `MODELS_FILE` | no | Path to the model registry YAML (§2.18): per step, the expected answering model, revision pin and prompt version stamped into provenance recipes (§1.9). Unset → no pins. Unreadable / malformed / unknown step or field / an `alias` contradicting `AI_ENDPOINTS` is **fatal** (fail-closed). |
| `BOOKS_DIR` | no | `/books` (the read-only books volume inside the container, §2.6) |
| `MCP_HTTP_ADDR` | no | `:8081` |
| `INGEST_HTTP_ADDR` | no | `:8082`. The `earmark monitor` (ingest) process serves a minimal HTTP listener here for `/healthz` (liveness) and `/metrics` (Prometheus, §2.16). The mcp pod uses `MCP_HTTP_ADDR` for its surface; this is the ingest pod's only HTTP port. Chosen to avoid colliding with `:8081`. |
| `LOG_FORMAT` | no | `pretty` (default — human-readable, ANSI-colored `PrettyHandler`). Set `json` for a `slog` JSON handler writing one JSON object per line to stdout (parseable in Loki); a record logged inside an OpenTelemetry span also carries `trace_id`/`span_id` (§2.16). Both carry the `module` attribute and honor `LOG_DEBUG`/`LOG_VERBOSE`. Used by both Go pods. `earmark mcp` in stdio mode writes all log lines to stderr. |
| `OTEL_SDK_DISABLED` | no | `true` turns the OpenTelemetry SDK off entirely (§2.16). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | no | OTLP collector endpoint (also the per-signal `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` / `_METRICS_ENDPOINT`). **Unset → no OTLP export at all.** No default in code; the cluster's collector belongs in deploy values. |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | no | `http/protobuf` only (the default; per-signal variants honored). Any other value (e.g. `grpc`) turns that signal's OTLP export off with a warning. Point the endpoint at the collector's OTLP/HTTP port (Alloy: `:4318`). |
| `OTEL_METRICS_EXPORTER` / `OTEL_TRACES_EXPORTER` | no | Exporter selection: metrics `prometheus,otlp` (default), traces `otlp` (default); `none` disables. OTLP still needs an endpoint. |
| `OTEL_SERVICE_NAME` / `OTEL_RESOURCE_ATTRIBUTES` | no | Resource attributes; `service.name` defaults to `earmark`. Other standard `OTEL_*` exporter variables (headers, insecure, timeout, export interval) are read by the exporters. |
| `STALE_JOB_TIMEOUT` | no | `30m` (Go duration string) |
| `MCP_TOOL_TIMEOUT` | no | `60s` (Go duration string). Deadline on **every MCP tool call** (`tools/call`, both transports): the handler's context is cancelled when it passes, so a call waiting on the database pool or the embeddings endpoint (the query embed honors it) fails with `context deadline exceeded` and releases what it holds, instead of waiting forever. Other MCP methods (`initialize`, `tools/list`, …) are not bounded by it. A call that fails because this deadline expired is logged at Warn with its tool name (not one that succeeded as it passed, nor one that ran out of a shorter deadline its caller set). Must be **positive** — zero, negative or unparseable is fatal at startup (an unbounded tool call is what kept the pool drained on 2026-11-01). |
| `MCP_VIEWS_DIR` | no | Development only: a directory whose `<app>.html` files are served as the MCP Apps pages (§2.2.2), read on every request, instead of the ones built into the binary. A file that can't be read falls back to the built-in page with a warning. Default: unset. |
| `SCAN_INTERVAL` | no | `1h` (Go duration string). How often the monitor **re-walks `BOOKS_DIR`** looking for new audio files, in addition to the walk it does at startup. Required for correctness on NFS: fsnotify/inotify only reports writes that pass through the monitor pod's own kernel, so a book written directly on the file server — or by any other NFS client — raises **no** watch event and would otherwise stay undiscovered until the pod restarted. The recurring walk is the backstop; fsnotify remains the low-latency path for local writes. The walk is metadata-only for known paths (already-queued `file_path`s are skipped without re-hashing, §1.1), so it is cheap over a multi-TB library. Per-entry errors (e.g. a transient NFS `EIO` on one subdirectory) are logged, counted, and skipped — one bad directory must never abort, and thereby silently disable, every subsequent scan. **`0` (or a negative value) disables periodic scanning**, leaving only the startup walk and fsnotify. |
| `CHUNK_SIZE` | no | `512` (target tokens per chunk; overlap is 64 tokens) |
| `EMBED_BATCH_SIZE` | no | `32`. Max transcripts the embed worker selects **per poll cycle** for BOTH gated-flow (`EVAL_GATES_EMBED`) passes — the eval pass and the embed pass each `… ORDER BY t.created_at ASC LIMIT $1`. Bounds the worker's per-cycle memory: an unbounded selection loads every matching transcript's `segments` JSONB into one slice, which OOM-kills the pod on a large backlog (e.g. a full re-embed after re-segmentation). The worker drains a backlog across cycles — a transcript that gets eval'd/embedded drops out of the next cycle's selection — and **loops immediately (no `pollInterval` sleep) whenever a pass returns a full batch**, so a multi-thousand-item backlog drains in back-to-back cycles rather than one batch per poll interval. Must be a **positive integer** — a non-positive or non-numeric value is fatal at startup (the OOM guard must never silently round-trip to unbounded). The ungated single-pass selection (`GetCompletedTranscripts`) is bounded by the same value but **keyset-paged** (`ORDER BY created_at, id`, `(created_at, id) > cursor`, `LIMIT`): each cycle walks every page, embedding one page before loading the next, so memory is bounded by one page while transcripts that keep failing to embed can never starve the ones behind them; the worker then sleeps `pollInterval` unless something was embedded (no hot retry of a failing transcript). |
| `LIBRARY_COLLECTIONS` | no | JSON array describing each library root's shape, for the dashboard's author/title labels (see below). Empty → generic fallback. |
| `CONTROL_API_TOKEN` | no | Bearer token required on the mutating control-API endpoints (§2.7). Empty → those endpoints fail closed (`503`); read endpoints are always open. |
| `RUNNER_API_TOKEN` | no | Bearer token required on **every** ASR runner API route (`/api/v1/asr/*`, §2.12.3) — the runner's job protocol (and the gpu-arbiter gate's compatibility `resume`) over HTTP. A separate secret from `CONTROL_API_TOKEN`; neither opens the other's routes, and `earmark mcp` **refuses to start** when both are set to the same value (the error names the two variables, never the value). Empty → every runner route fails closed (`503`) and the runner cannot run. Read by `earmark mcp` (chart: `secrets.runnerApiToken`). |
| `MCP_JWT_ISSUER` / `MCP_JWT_AUDIENCES` / `MCP_JWT_JWKS_URL` | no | How `earmark mcp` checks a signed-in person's token on an MCP write (§2.2.3): the exact `iss`, a comma-separated list of accepted `aud` values (one match is enough), and the `https` URL of the signing keys (`http` only for a loopback host). All three or none; a partial set is **fatal** at startup. None → people are recorded as `mcp:unidentified`. Chart: `mcp.jwt`. |
| `MCP_GATEWAY_TOKEN` | no | The token the MCP gateway presents to vouch for an agent's name (§2.2.3). Must differ from `CONTROL_API_TOKEN` and `RUNNER_API_TOKEN` (refuses to start otherwise). Empty → agents are recorded as `mcp:unidentified`. Chart: `secrets.mcpGatewayToken`. |
| `RUNNER_FOLLOW_SERVER_VERSION` | no | `false`. When `true`, `earmark mcp` (HTTP transport only) makes **its own release tag** the runner's desired version: at startup and every 60 s it writes `desired_runner_version = v<X.Y.Z>`, `desired_runner_version_source = 'follow'`, `runner_update_state = 'requested'` into `runner_control`, so a release deployed to the cluster updates the runner with no runner-host re-pin (§1.4 "Following the server version"). Only a release build follows: a version that is not `X.Y.Z` / `vX.Y.Z` (a `dev` or dirty build) writes nothing. An operator request (`POST /api/v1/runner/update`, the dashboard) always wins until it is cleared. **Enable only once every `earmark mcp` replica runs a release ≥ the one that added it** (§1.4 "Following the server version", "Rollout"). Accepts `strconv.ParseBool` values; anything else is **fatal** at startup. Chart: `mcp.runnerFollowServerVersion`. |
| `EVAL_MAX_FINDINGS_PER_CHUNK` | no | `12`. Cap on findings kept per chunk by the eval judge (highest-confidence retained; the judge over-flags). `<= 0` disables the cap. See §2.15. |
| `EVAL_REASONING_EFFORT` | no | `auto`. The judge request's `reasoning_effort`, for every judge model. `auto`: `"none"` for local models, omitted when the model id contains `anthropic/`, `openrouter/` or `openai/` (aliases that hide the provider need `omit`); `omit`: never sent; any other value is sent verbatim. A propose model setting's `reasoning_effort` param outranks it. See §2.15. |
| `EVAL_CHAT_TEMPLATE_KWARGS` | no | `auto`. The judge request's `chat_template_kwargs`, for every judge model. `auto`: `{"enable_thinking": false}` for local models, omitted when the model id contains `anthropic/`, `openrouter/` or `openai/` (aliases that hide the provider need `omit`); `omit`: never sent; a JSON object is sent verbatim. Anything else is a configuration error (the eval client fails to resolve). A propose model setting's `chat_template_kwargs` param outranks it. See §2.15. |
| `EVAL_MIN_CONFIDENCE` | no | `0.6`. Confidence floor — findings below it are dropped before the cap. `<= 0` disables the floor. See §2.15. |
| `EVAL_IN_PIPELINE` | no | `false`. When true, the embed worker runs the eval judge on each transcript's chunks **before embedding** (the repositioned, in-pipeline eval) — each chunk can then hold the embed for up to the judge's per-call deadline (180 s, §2.15 "Judge calls"). When false (**decoupled mode**) the worker builds no judge and makes **no judge call** on the embed path, so embedding never waits on the judge; judging runs as its own pass, `earmark eval --backfill-unevaluated --write` (§2.15), which picks up every done transcript without an `eval_finished_at` latch, embedded or not. (Decoupled mode implies `EVAL_GATES_EMBED=false` — the gate is fatal without `EVAL_IN_PIPELINE=true`.) Requires an eval chat endpoint (`AI_ROLES.eval` / `EVAL_CHAT_*`); if none resolves, inline eval is logged-skipped, not fatal. See also `EVAL_GATES_EMBED`. |
| `EVAL_GATES_EMBED` | no | `false`. When true, the pipeline becomes strictly linear — a transcript is NOT embedded (not searchable) until it has been judged. Implements the **two-pass gated flow**: an **eval pass** selects done, not-yet-attempted, not-embedded transcripts and judges them (writing `eval_finished_at` on a complete run, the `eval_failed_*` record otherwise); an **embed pass** then selects done, eval'd-or-failed, not-embedded transcripts and embeds them. The `eval_finished_at` latch / `eval_failed_at` record (CONTRACT §1.5) is the hand-off between the two passes. **Invariant**: under this gate, `embedded ⟹ judge attempted` (a judge failure fails open; it is retried by `earmark eval --backfill-*`, never in a hot loop). **Fail-closed** (two conditions, both fatal at startup): (1) if no eval judge endpoint resolves (`AI_ROLES["eval"]` / `EVAL_CHAT_*`); and (2) if `EVAL_IN_PIPELINE` is not also `true`. The gate makes eval a strict prerequisite for embedding, and the eval judge is only built when `EVAL_IN_PIPELINE=true`; so `EVAL_GATES_EMBED=true` **requires** `EVAL_IN_PIPELINE=true` (and a resolvable judge) — otherwise the worker would run gated with a nil judge, stalling the corpus (or risking a nil-judge deref). Both failures fail at startup, never silently stalling the corpus (mirror of the §2.14 malformed-registry fail-closed). Default `false` → behavior is identical to the pre-gate deployment (no behavior change for unconfigured deployments). **Chunk UUIDs**: under this gate, chunk UUIDs are derived deterministically as UUIDv5 over `(transcript_id, chunk_index)`, so the eval pass (which chunks to judge) and the embed pass (which chunks to insert) produce identical IDs without coordination — findings written in the eval pass reference the same chunk rows the embed pass inserts. |
| `GPU_ARBITER_URL` | no | gpu-arbiter `/status` URL (e.g. `http://gpu-host:48750/status`) read by the `earmark batch` coordinator (§1.4) to yield the GPU to games. **Read-only** — the coordinator only `GET`s it, never `POST`s. Unset or unreachable → the coordinator logs it and proceeds (degrades gracefully). The `batch --gpu-arbiter-url` flag overrides it. |
| `ARBITER_WAIT_CMD` | no | Explicit path to a gpu-arbiter binary the `earmark batch` coordinator should delegate waits to (§1.4). Lower precedence than the `batch --arbiter-wait-cmd` flag, higher than `gpu-arbiter` auto-detected on `PATH`. Unset → the coordinator auto-detects on `PATH`, falling back to its built-in HTTP poll loop if nothing resolves. Purely an optimization — never required. |
| `ASR_SERVERS` | no | JSON array declaring the transcription servers (ASR runners) for this deployment, so the Models dashboard page can show a configured-but-idle server (e.g. a fallback). Empty → the page lists only observed runners. Cosmetic/read-only: a malformed value logs a warning and is ignored, and the list does **not** influence job routing (the runner claims work itself). See below. |
| `METADATA_PROVIDER` | no | `path` (default). Accepts `path`, `abs`, or `chain:<p1>,<p2>` (e.g. `chain:abs,path`). `path` derives title/author from the filesystem path only; `abs` queries Audiobookshelf; `chain` tries providers left-to-right and returns the first non-empty result. |
| `ABS_URL` | no | Base URL of the Audiobookshelf server (e.g. `https://audiobooks.example.com`). Required when `METADATA_PROVIDER=abs` or `abs` appears in a chain spec; ignored otherwise. |
| `ABS_TOKEN` | no | Audiobookshelf API token. Required when `ABS_URL` is set. |
| `ABS_LIBRARY_ID` | no | Audiobookshelf library ID to search for book metadata. Required when `ABS_URL` is set — there is no default, since the value is deployment-specific. When unset, the ABS provider is skipped with a warning and metadata falls back to the path provider. |

`LIBRARY_COLLECTIONS` is a JSON array of `{"root","layout"}` objects. `root` is a
path prefix (absolute, or relative to `BOOKS_DIR`); `layout` is a slash-delimited
list of segment roles (`author`/`title`/`series`/`_`) for the directories below
the root. If `title` is not one of the directory roles, the title is parsed from
the filename. The longest-matching root wins; unmatched paths fall back to a
generic author/title split. Labels are cosmetic — a malformed value logs a
warning and falls back, never failing startup. Example:

```json
[{"root":"audio-libation","layout":"author/title"},
 {"root":"audio-libro","layout":"author"}]
```

`ASR_SERVERS` is a JSON array of
`{"name","host","model","role","match","gpuArbiterUrl"}` objects; only `name` is
required. `match` is a case-insensitive substring tested against both
`transcription_jobs.claimed_by` and `run_metrics.runner_host` to attribute
observed activity to the server (defaults to `name`). `role` is free-form
(conventionally `primary`/`fallback`) and informational. `gpuArbiterUrl` is an
optional [gpu-arbiter](https://github.com/jedwards1230/gpu-arbiter) `/status`
endpoint the dashboard polls (2s timeout, 5s TTL cache) for **live readiness**:

| gpu-arbiter `/status` | Servers-page state | API `state` |
|---|---|---|
| reachable, `state=available`, runner unit up | `READY` (green) | `ready` |
| reachable, `state=gaming`/`evicting` (or runner unit down) | `BUSY` — "connected but not usable" (amber) | `busy` |
| unreachable | `OFFLINE` (grey) | `offline` |

A fresh DB claim still wins (`TRANSCRIBING`); without a `gpuArbiterUrl` the state
falls back to history inference (`idle`/`not_seen`). The Models dashboard page
(ASR runners section) and the `servers` array in `GET /api/v1/status` merge the configured list with
observed activity; an observed runner with no matching entry is still shown,
marked *unconfigured* — **if** it holds a live claim or finished a transcription
within the last 30 days (`runnerHistoryWindow`). A retired host that only
appears in old `run_metrics` history is hidden; configured servers always show.
Host recency is `run_metrics.transcribe_finished_at` (also the "last active"
value and the source of a host's latest model/mode), never `updated_at`, which
the eval and embed stages bump on old rows. Example:

```json
[{"name":"gpu-1","host":"gpu-1","model":"nvidia/parakeet-tdt-0.6b-v3","role":"primary","gpuArbiterUrl":"http://gpu-1:48750/status"},
 {"name":"gpu-2","host":"gpu-2","model":"nvidia/parakeet-tdt-0.6b-v3","role":"fallback"}]
```

> **Not routing.** This is observability only. earmark does not move work between
> servers — the runner claims its own jobs. The readiness probe is the intended
> *signal* for a future fallback automation (read `gpuState`/`gpuReachable` from
> `/api/v1/status`), but actually routing job types to specific servers and
> primary/fallback selection still require runner-side changes and a contract
> amendment.

#### Python ASR runner (any backend — GPU/ASR host native service)

The runner is no longer assumed to be NeMo Parakeet-TDT specifically; earmark
supports multiple, swappable backends (different model families, runtimes, and
hosts) reporting into the same `transcription_jobs` / `transcripts` /
`run_metrics` contract. The variables below are backend-agnostic; the defaults
preserve the original NeMo-Parakeet behavior, so the existing runner keeps
working unchanged. The three `ASR_FAMILY` / `ASR_RUNTIME` / `ASR_CAPABILITIES`
vars are new and **optional** — see §2.13 for the vocabulary.

| Variable | Required | Default / Notes |
|----------|----------|-----------------|
| `EARMARK_API_URL` | yes | Base URL of the earmark MCP pod's HTTP surface, e.g. `https://earmark.example.com` (a trailing `/` is tolerated). Every claim / heartbeat / done / fail / release / control read goes through the ASR runner API (§2.12.3); the runner has no database connection. With `EARMARK_RUNNER_TOKEN` it is required: if either is unset the runner exits at startup (and `--self-check` fails) naming both variables. Must be **`https://`** — the bearer token rides on every request, so `http://` is a startup and `--self-check` error unless `EARMARK_API_ALLOW_HTTP=1`. Also an error: credentials (`user:pass@`), a query (`?`) or a fragment (`#`) — the runner appends the route to the base, so either would swallow it and every call would 404 forever. The errors never echo the value. |
| `EARMARK_RUNNER_TOKEN` | yes | The bearer token for the runner API — the server's `RUNNER_API_TOKEN` (in the chart, the Secret named by `secrets.runnerApiToken.existingSecret`). Required with `EARMARK_API_URL` (see above). Printable ASCII without spaces only (`!`–`~`): anything else — whitespace inside it, a control character, non-ASCII — cannot be sent as a header and is a startup and `--self-check` error that never echoes the value (surrounding whitespace is trimmed). |
| `EARMARK_API_ALLOW_HTTP` | no | `1` lets `EARMARK_API_URL` be `http://` — the token then crosses the network in cleartext (the runner logs a warning at startup). For a trusted local test setup only; any other value, or unset, refuses `http://`. |
| `RUNNER_IDENTITY` | no | `asr-runner` (included in `claimed_by`) |
| `RUNNER_POLL_INTERVAL_SECONDS` | no | `30` |
| `RUNNER_HEARTBEAT_SECONDS` | no | `60` |
| `RUNNER_BUSY_FLAG_PATH` | no | `/tmp/earmark-asr-busy` (a native Windows runner sets an explicit path) |
| `RUNNER_TMP_DIR` | no | Unset → the platform temp dir (`tempfile.gettempdir()`: `/tmp` on Linux unless `TMPDIR`/`TEMP`/`TMP` is set; the service account's `%TEMP%` on Windows). Directory for the runner's short-lived temp files: 16 kHz mono WAVs, chunk windows, and the context-biasing phrases file, each created with `mkstemp` and deleted after the job. Owner-only (`0600`) on POSIX; on Windows a file inherits the directory ACL, so point this at a directory only the service account can read. When set it also becomes Python's `tempfile.tempdir`, so NeMo's own temp files land there too. If set, it must already exist and be writable; on Windows it must also be short enough that temp paths stay under `MAX_PATH` (260). Otherwise startup and `--self-check` fail. |
| `ASR_MODEL` | no | `nvidia/parakeet-tdt-0.6b-v3` (model id; written to `transcripts.model_name` + `run_metrics.asr_model`) |
| `ASR_FAMILY` | no | Model-family id, e.g. `nemo-parakeet`, `whisper` (§2.13). Free-form-but-conventional. Written to `run_metrics.asr_family`. Unset → NULL ("unknown"). |
| `ASR_RUNTIME` | no | Runtime id, e.g. `nemo-cuda`, `whisper.cpp-sycl` (§2.13). Free-form-but-conventional. Written to `run_metrics.asr_runtime`. Unset → NULL ("unknown"). |
| `ASR_CAPABILITIES` | no | JSON map of the runner's **advertised** capabilities (its static truth), keys from the §2.13 closed enum → bool, e.g. `{"word_timestamps":true,"context_biasing":false}`. Defaults per known family. Used for the deferred routing match and as `caps_applied` defaults. Unknown keys are ignored with a warning. |
| `ASR_DIARIZE` | no | `false` (default). Set `true` to run speaker diarization (e.g. NeMo Sortformer) for multi-voice/full-cast titles. **Global** (per-job diarization is a deferred Phase-3 concern). |
| `ASR_COMPUTE_TYPE` | no | `bfloat16` (native on RTX 5090 / Blackwell) |
| `ASR_CHUNK_THRESHOLD_SECONDS` | no | `3600` — single-pass below this duration; chunked/buffered inference above |
| `BOOKS_MOUNT` | no | `/mnt/media/books` — this host's mount of the books share (an NFS path on Linux; a UNC path such as `\\nas\books` on a native Windows runner). DB `file_path`s are re-rooted onto it. |
| `BOOKS_DB_ROOT` | no | `/books` — the producer-side root that absolute DB `file_path`s are rooted at (the Go service's container `BOOKS_DIR`). Always parsed as a POSIX path, whatever OS the runner is on. |
| `BOOKS_PATH_ENCODING` | no | `none` (default) or `sfm`; any other value fails startup. `sfm` encodes NTFS-illegal characters in each re-rooted path component (never the `BOOKS_MOUNT` prefix) to the Services-for-Mac private-use code points: U+0001–U+001F → U+F001–U+F01F, `"` → U+F020, `*` → U+F021, `:` → U+F022, `<` → U+F023, `>` → U+F024, `?` → U+F025, `\` → U+F026, `\|` → U+F027. This is Samba's `macos_string_replace_map` (`source3/lib/string_replace.c`), which `vfs_fruit` installs as `catia:mappings` under `fruit:encoding = native`. As in Samba, there is no trailing-space or trailing-period rule. Use it when a Windows runner reads a share configured that way, so names containing `:` etc. resolve. |
| `RUNNER_KEEP_AWAKE` | no | `auto` (default: on for Windows, off elsewhere), `true` or `false` (also `1`/`0`, `yes`/`no`, `on`/`off`; case-insensitive); any other value fails startup and `--self-check`. When on, the runner keeps an idle-sleeping host awake via `SetThreadExecutionState(ES_CONTINUOUS \| ES_SYSTEM_REQUIRED)` from its main-loop thread (never display-required or away mode), changing it only on a state transition. It holds while a job is in flight, while a claimable job (`pending`, `attempts < 3`) exists and the gate would let it be claimed (not `paused`, `run_limit` NULL or > 0, `phase` ≠ `analyze`), or while the batch `phase` is `transcribe` or `analyze` (§1.4); otherwise, or when an evaluation fails (e.g. the DB is unreachable), it releases and the host's normal idle timer resumes. Forcing `true` on a non-Windows host logs once and does nothing. Off → no extra queries. |
| `RUNNER_RETRY_BASE_SECONDS` / `RUNNER_RETRY_FACTOR` / `RUNNER_RETRY_MAX_SECONDS` / `RUNNER_RETRY_JITTER` | no | `10` / `3` / `300` / `0.2` — transient-retry backoff, `min(MAX, BASE × FACTOR^(n-1)) × U(1 ± JITTER)` (§1.3 "Transient vs permanent failures") |
| `RUNNER_RETRY_IO_ATTEMPTS` / `RUNNER_RETRY_OOM_ATTEMPTS` / `RUNNER_RETRY_DB_ATTEMPTS` | no | `3` / `2` / `3` — retries in place per operation for SMB/ffmpeg I/O + timeouts, CUDA OOM (per window), and DB errors in `_mark_done` |
| `RUNNER_TRANSIENT_BACKOFF_MAX_SECONDS` | no | `600` — cap on the main loop's wait before the next claim after consecutive transient releases |
| `RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS` / `RUNNER_FFMPEG_TIMEOUT_FACTOR` | no | `120` / `0.5` — each ffmpeg call times out after `max(FLOOR, FACTOR × seconds of audio it decodes)`; ffprobe after `FLOOR` |
| `RUNNER_CHECKPOINT_DIR` | no | `C:\ProgramData\earmark-asr\checkpoints` on Windows, `<RUNNER_TMP_DIR>/earmark-asr-checkpoints` elsewhere; `off` disables. Per-job resume checkpoints (§1.3 "Resume checkpoints"); created at startup, older than 7 days pruned |
| `ASR_NEMOTRON_ENABLED` | no | `false` (default; also `1`/`0`, `yes`/`no`, `on`/`off`, case-insensitive; anything else fails startup and `--self-check`). `true` adds the Nemotron 3.5 Transcribe pass with the drop guard after parakeet on every job whose claim carries a lexicon (§2.22). Off: no Nemotron code runs and the runner's requests are byte-identical to a runner without it. Refused at startup together with `ASR_DIARIZE=true`. |
| `ASR_NEMOTRON_URL` | no | `http://127.0.0.1:8080` — base URL of `nemo-speech serve` (NeMo-Speech.cpp). `http`/`https` only, no credentials, query or fragment (startup error otherwise). The runner sends no auth to it and ignores environment proxies; keep it on loopback. |
| `ASR_NEMOTRON_SERVER_CMD` | no | Unset (default): the server at `ASR_NEMOTRON_URL` is managed outside the runner and must already answer. Set: a JSON array of strings, the argv of `nemo-speech serve` (e.g. `["C:\\…\\nemo-speech.exe","serve","--asr-model","C:\\…\\NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4.gguf","--host","127.0.0.1","--port","8080"]`); the runner starts it for each Nemotron pass and stops it after (§2.22 "GPU sequencing"). Anything but a non-empty array of non-empty strings fails startup. Its output goes to `<RUNNER_TMP_DIR>/nemo-speech-serve.log`, replaced on every start. |
| `ASR_NEMOTRON_SERVER_START_TIMEOUT_SECONDS` | no | `300` — how long a managed server may take to answer `GET /v1/models` before the pass gives up (the bench measured 19–33 s on a GPU workstation). |
| `ASR_NEMOTRON_MODEL` | no | `NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4` — written to `transcripts.model_name` and `run_metrics.asr_model` for a Nemotron transcript (the server's own `/v1/models` id is a configurable alias, `salm` by default, so it is not used). |
| `ASR_NEMOTRON_MODEL_FILE` | no | Unset. Path of the decoder GGUF the server loads; when set its sha256 (streamed, once per process, at startup) is the Nemotron transcript's `asr_model_sha256`, else NULL. |
| `ASR_NEMOTRON_WINDOW_SECONDS` | no | `300` — longest Nemotron request, in seconds of audio; windows are cut in the reference's silences (§2.22). Gate 0 passed at 300 and 120. |
| `ASR_NEMOTRON_CONCURRENCY` | no | `4` — windows sent at once (the bench's `--batch 4`). |
| `ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS` | no | `0` = `30 + 0.1 × seconds of audio in the request` (about ten times the measured latency, plus slack). The per-request deadline: a request with no reply by then is abandoned and sent again. |
| `ASR_NEMOTRON_REQUEST_ATTEMPTS` | no | `3` — tries per window before the pass gives up (the guard's retry clips use 2). |

**Breaking changes: none** for the existing runner — every new var is optional
and the defaults preserve current behavior, with one intended exception:
`RUNNER_KEEP_AWAKE=auto` turns keep-awake on for Windows runners (set `false` to
opt out); Linux runners are unchanged.

#### Runner result obligation — report provenance and the embedded ASIN (SHOULD)

On the transcript `INSERT` the runner **SHOULD** write `embedded_asin`,
`asr_model_sha256`, `asr_runner_version` and `asr_params` (§1.2) when the
schema has them. No new env var: the sha256 is computed once per process at
model load from the `.nemo` in the local Hugging Face cache, and `asr_params`
is derived from the variables above. The runner does not compute recipe IDs;
the Go worker does (§1.9).

#### Runner result obligation — report applied capabilities (SHOULD)

In the same best-effort `run_metrics` UPSERT it already performs on "mark done",
the runner **SHOULD** populate the §2.13 backend descriptor for the run:
`asr_family`, `asr_runtime`, `caps_applied` (what it actually did), and — when it
*declined* a requested capability — `caps_skipped_reason` (key → short reason),
plus `mean_word_confidence` when the model emits per-word scores. This is
**SHOULD, not MUST**: a runner that omits them is still contract-compliant (the
columns stay NULL → "unknown"). This is the explicit backward-compat carve-out;
the obligation is additive and introduces no breaking change.

### 2.5 CNPG Cluster

`cnpg.enabled` (default `true`) renders a CloudNativePG `Cluster`. Whatever
runs the database, earmark requires:

| Property | Value |
|----------|-------|
| PostgreSQL | 16 with `pgvector` and `pg_trgm` available |
| Chart image | `ghcr.io/cloudnative-pg/postgresql:16-standard-bookworm` (`cnpg.imageName`; bundles pgvector) |
| Cluster name | `<release>-pg` (read-write endpoint `<release>-pg-rw`, port 5432) |
| Database name | `earmark` |
| Database owner | `earmark` |
| PostInitApplicationSQL extensions | `CREATE EXTENSION IF NOT EXISTS vector;` `CREATE EXTENSION IF NOT EXISTS pg_trgm;` |

The initdb bootstrap Secret is the `databaseSecret` (§2.7), so with
`cnpg.enabled` it must be `kubernetes.io/basic-auth` with `username`
(`earmark`) and `password`, plus the DSN key. Storage (`cnpg.storage.size`,
`cnpg.storage.storageClass`; empty = the cluster's default StorageClass), the
PodDisruptionBudget (`cnpg.enablePDB`), the operator PodMonitor
(`cnpg.monitoring.enablePodMonitor`) and backups (`cnpg.backup.*`: WAL
archiving + scheduled base backups to any S3-compatible store through the
Barman Cloud plugin, ObjectStore `<release>-backup-store`, credentials from
`cnpg.backup.existingSecret`, default `<release>-s3-backup`; schedule
`0 0 3 * * *`, a six-field cron, daily 03:00; off by default) are chart values —
see `values.yaml`.

### 2.6 Audiobook Library Volume

| Property | Value |
|----------|-------|
| PVC name | `booksPvcName` (default `<release>-books`) — an existing PVC in the release namespace |
| Access | mounted read-only (`readOnly: true` in the volumeMount) |
| Container mount path | `/books` (`BOOKS_DIR`) |

The chart does not create the PVC. Any volume the pods can mount works
(`ReadOnlyMany` or `ReadWriteMany`); earmark never writes to it.

### 2.7 Helm Chart Structure

Chart lives at `deploy/helm/earmark/` in the `earmark` repo.
Published as `oci://ghcr.io/jedwards1230/charts/earmark`. `values.yaml`
documents every key inline.

Rendered workloads: Deployments `<release>-ingest` (`earmark monitor`) and
`<release>-mcp` (`earmark mcp`), and — only when `evalBackfill.enabled` (default
`false`) — CronJob `<release>-eval-backfill`, which runs
`earmark eval --backfill-unevaluated --write [--limit N]` (§2.15 decoupled mode).
The CronJob shares the Deployments' image, `earmark.commonEnv` env block (so it
judges with the same `AI_ENDPOINTS`/`AI_ROLES` and gateway key), pod/container
security contexts, `nodeSelector` and `tolerations`; it mounts no books volume and
exposes no ports. When `config.models` is set it mounts the model registry like
the Deployments do (`commonEnv` then sets `MODELS_FILE`, and the judge stamps
propose recipes from it — §2.18). It gets the **whole** `commonEnv`, including env it never
reads (`BOOKS_DIR`, `SCAN_INTERVAL`, `LIBRARY_COLLECTIONS`, `ASR_SERVERS`,
`METADATA_PROVIDER`, `ABS_URL`/`ABS_LIBRARY_ID`) and the `ABS_TOKEN` secret ref
(eval never calls Audiobookshelf). That is an accepted cost: one env block for
every earmark pod is what keeps the judge config from drifting, and splitting
`commonEnv` would reintroduce a second list to keep in step.
`evalBackfill.extraEnv` appends judge-only env (e.g. `EVAL_REASONING_EFFORT=omit`)
and is **additions only** — a name `commonEnv` already sets fails the render.
`evalBackfill.extraArgs` appends extra `earmark eval` flags. Enabling the CronJob
while `config.evalInPipeline: true` renders (a one-off backlog catch-up is
legitimate) but `NOTES` warns that both paths will judge. Defaults: schedule
`17 * * * *`, `--limit 25` (`0` omits the flag = no cap), `concurrencyPolicy: Forbid`, `backoffLimit: 0`,
`activeDeadlineSeconds: 3000`, `startingDeadlineSeconds: 600`,
`ttlSecondsAfterFinished: 86400`, history limits 3/3.

Only when `batch.enabled` (default `false`): CronJob `<release>-batch` runs the
`earmark batch` coordinator (§1.4) — `earmark batch --batch-size N
[--max-batches M] [--phase-timeout D]` (`batch.batchSize`, default 10;
`batch.maxBatches`, default `0` = flag omitted = until the queue drains;
`batch.phaseTimeout`, a Go duration, default `null` = flag omitted = the CLI's
`3h`) plus `batch.extraArgs`. It shares
`commonEnv`, the security contexts, `nodeSelector`/`tolerations` and (when
`config.models` is set) the model-registry mount — `MODELS_FILE` must resolve or
config loading fails — and mounts no books volume. `batch.gpuArbiterUrl` sets
`GPU_ARBITER_URL` and must be the full `…/status` URL (the schema enforces it: a
bare base reads as unreachable and silently drops the game-yield); empty =
no game-yield, and `NOTES` warns. `batch.extraEnv` is additions only (also
refuses `GPU_ARBITER_URL`). `concurrencyPolicy` is fixed at `Forbid`, not a
value. Defaults: schedule `0 3 * * *`, `timeZone: null` (omitted — the
controller's zone), `suspend: false` (always rendered, so a flip shows in
every diff), `backoffLimit: 0` (the coordinator is
resumable; the next run reconciles), `activeDeadlineSeconds: 21600` (on expiry
the pod gets `SIGTERM` and restores idle), `terminationGracePeriodSeconds: 90`
(schema minimum 75: the worst-case cleanup is 55 s — restore 30 s including the
successor lookup, heartbeat join 10 s, unlock 10 s, closing an unconfirmed
session 5 s — plus headroom), `startingDeadlineSeconds: 600` (schema minimum 10, also for
`evalBackfill`: the CronJob controller checks every 10 s, so less can skip
runs), `ttlSecondsAfterFinished: 86400`, history limits 3/3; `resources` accepts
`cpu`, `memory` and `ephemeral-storage`.

`mcp.extraEnv` and `ingest.extraEnv` are the same hook for the two Deployments
(rendered after `commonEnv` and the pod's own env; additions only, one shared
guard for all three lists) — the place for per-workload `OTEL_*` (§2.16).

**Secrets.** The chart creates no Secrets. The DSN comes from an existing
Secret (`databaseSecret.name`, default `<release>-pg-credentials`, key
`databaseSecret.key`, default `DATABASE_URL`). Each optional token —
`secrets.controlApiToken`, `secrets.runnerApiToken`, `secrets.mcpGatewayToken`,
`secrets.absToken`, `secrets.aiApiKey` — is read from `existingSecret` (+ `key`; `aiApiKey` also
`envName`, default `LITELLM_API_KEY`); an empty `existingSecret` leaves that
feature off. `config.absURL` requires `secrets.absToken.existingSecret`.
`extraObjects` (a list of manifests, maps or strings rendered with `tpl`) ships
extra resources with the release — e.g. an ExternalSecret or any
secrets-manager resource that materializes those Secrets.

**Opt-in resources.** The Ingress (`ingress.enabled`) and the Prometheus
`PodMonitor` (`podMonitor.enabled`, both pods' `/metrics`, §2.16) are off by
default. `envFrom` adds EnvFromSources to every container; `mcp.resources`
falls back to `resources` when empty; `evalBackfill.priorityClassName` and
`batch.priorityClassName` default to unset.

### 2.8 Ingress

Off by default. `ingress.enabled: true` requires `ingress.host`;
`ingress.className` (empty = the cluster default class) and
`ingress.annotations` (e.g. a cert-manager issuer) pass through, and a `tls`
block renders only when `ingress.tlsSecretName` is set.

### 2.9 Node Placement

The Go Deployment must run on AMD64 nodes only (no ARM64 cross-compile
requirement imposed, but the image pipeline targets amd64):

```yaml
nodeSelector:
  kubernetes.io/arch: amd64
```

No `role` selector is needed — the service is stateless and any available AMD64 node
is acceptable.

### 2.10 Required Labels

```yaml
labels:
  app.kubernetes.io/name: earmark
  app.kubernetes.io/instance: <release>
  app.kubernetes.io/component: mcp-server        # mcp Deployment; ingest Deployment: ingest
  app.kubernetes.io/part-of: earmark-stack
  app.kubernetes.io/managed-by: Helm
```

### 2.11 Security Context

The image runs as `65532:65532` and needs no `fsGroup`. Chart defaults:

```yaml
podSecurityContext: {}           # set e.g. {fsGroup: <gid>} if the books volume needs it
securityContext:                 # restricted Pod Security Standard profile
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  seccompProfile:
    type: RuntimeDefault
  capabilities:
    drop:
      - ALL
```

### 2.12 Control API

The MCP HTTP transport (`:8081`) serves a JSON control API under `/api/v1` for
driving the pipeline from scripts/agents — distinct from the htmx dashboard
actions (`/actions/*`, guarded by the `HX-Request` header). It writes the
`runner_control` row described in §1.4.

| Method | Path | Auth | Body | Result |
|--------|------|------|------|--------|
| `GET` | `/api/v1/status` | none | — | `200` queue/runner snapshot (JSON), incl. a `servers[]` array (name, host, role, configured, state, model, modelSize, computeMode, jobsDone; plus gpuProbed/gpuReachable/gpuState/vramUsedMb/vramTotalMb when a `gpuArbiterUrl` is configured), an `endpoints[]` array (id, type, backend, baseURL, model, options, role, state, probed, gateway, gatewayInferred — the AI endpoint registry with **liveness-only** probes, §2.14), a **`roles[]`** array (the Models page role board — see below), an `eta` object (the empirical ETA, §4: `{remainingChunks, workSeconds, calendarSeconds, calendarKnown, evalIncluded, hasWork, label}`; `null` when no estimate could be computed), a **`pipeline`** object (see below), a **`runs`** object (the `GET /api/v1/runs` body; `null` when its read failed), and a **`runnerReports[]`** array (§1.12: one summary per runner that self-reported, newest first — `runner, version, host, pid, startedAt, reportedAt, ageSeconds, gpu, lastError, logTailCount`; `[]` when none; `null` when its read failed or this server keeps no reports). `runnerReports` is additive: every other key is unchanged; and a **`lexicons`** object (§2.21 "Coverage": `{enabled, books, withLexicon, noLexicon, redoBooks, redoTranscripts, failedBooks}` — always present, `enabled:false` when the lexicon step is off; the counts `null` when this server keeps no lexicons or the read failed), additive likewise |
| `GET` | `/api/v1/runs[?recent=N]` | none | — | `200 {"active":[…],"recent":[…],"staleAfterSeconds":120}` — the ad-hoc step runs (§1.10): `active` = open runs with a heartbeat under 24 h old, newest first; `recent` = the newest N (1–100, default 10) other runs. Each: `id, step, mode, status` (`running`·`stale`·`done`·`failed`·`cancelled`), `stale, recipeId, model, args, host, startedAt, heartbeatAt, finishedAt, total, done, progress` (0..1, null without a total), `elapsedSeconds, etaSeconds` (live runs with a total only), `counters, costUsd, message` (the current phase), `error`. `400` on a bad `recent`. |
| `GET` | `/api/v1/audit/{source}[?after=ID \| order=desc[&before=ID]][&limit=N][&<filter>=V]` | none | — | `200 {"source":"…","rows":[…],"next":ID\|null}` — the audit trail served as stored: `source` is one of `finding_events`, `judge_passes`, `fn_calls`, `step_runs`, `pipeline_events`; by default `rows` are ordered by `id` ascending, strictly after `after` (default 0), at most `limit` (1–500, default 100), and `next` is the last row's `id` (feed it back as `after`); with `order=desc` they are **newest first**, strictly below `before` (default: from the newest row), and `next` is the last — lowest — row's `id` (feed it back as `before`); `next` is `null` exactly when `rows` is empty. `404` unknown source; `400` malformed query string, unknown/repeated/empty parameter, bad `after`/`before`/`limit`/`order`, `order=desc` together with `after`, `before` without `order=desc`, bad filter value; `429` (`Retry-After: 1`) three audit reads already running; `503` the query hit its 5 s statement timeout. Columns and filters per source: §2.12.2 |
| `GET` | `/api/v1/pipeline/pause` | none | — | `200 {"paused":bool,"runLimit":int\|null}` |
| `GET` | `/api/v1/runner/report[?runner=<id>]` | none | — | `200` the latest full self-report (§1.12) of `runner` — by default the most recently reported runner: `runner, version, host, pid, startedAt, reportedAt, ageSeconds, gpu, lastError, logTailCount` and `logTail[]` (`{at, level, logger, message}`, oldest first). `404` no report (for that runner); `400` an empty or over-200-character `runner`, a repeated `runner`, or any other parameter; `503` this server keeps no reports (the demo). Open like the other reads: the runner redacts and caps what it sends (§1.12) |
| `PUT` | `/api/v1/pipeline/pause` | bearer | `{"paused":bool}` | `200` current state (`paused:false` resumes + clears bound) |
| `POST` | `/api/v1/pipeline/run` | bearer | `{"limit":N}` (N≥1) | `202 {"paused":false,"runLimit":N}` — run N then auto-pause |
| `DELETE` | `/api/v1/pipeline/run` | bearer | — | `200` clears the bounded run (`run_limit→NULL`) |
| `POST` | `/api/v1/runner/update` | bearer | `{"version":"<tag or 40-char SHA>"}` (empty/omitted clears) | `202 {runningVersion,desiredVersion,desiredSource,state,updateAvailable,…}` — request the runner self-update to that ref (sets `desired_runner_version` + `'requested'`, source `operator`); the runner performs the swap (§1.4). An operator request wins over `RUNNER_FOLLOW_SERVER_VERSION` until cleared; clearing resumes following (§1.4 "Following the server version") |
| `GET` | `/api/v1/books/lexicon?book_dir=…\|asin=…` | none (control bearer optional) | — | `200` the book's current lexicon (§2.21): the newest `book_lexicons` row of the book directory; an ASIN is resolved through `book_metadata` to its one directory first, as the `POST` resolves it. Without an `Authorization` header: `id, asin, term_count, terms[], asr_terms[], created_at` — no `book_dir` (a server path), provider, model, prompt, recipe, actor or drop counts. With the control token: the full row, the `POST`'s shape (`id, stored, book_dir, asin, recipe_id, provider, model_alias, model_resolved, web_search, prompt_version, prompt_sha256, term_count, terms[], dropped {terms, variants}, asr_terms[], created_at, created_by`). `asr_terms` is the cleaned, capped list the ASR runner reads (§2.21 "ASR terms"). `404` none stored, or no book has the ASIN; `409` the ASIN names several book directories (open: `asin … matches more than one book: give a book_dir`, no directories named; with the token: the `POST`'s body, which names them); `401` any other bearer token (never downgraded to the open shape); `400` neither or both parameters, an empty or repeated one, or any other parameter; `503` this server keeps no lexicons (the demo). One indexed row |
| `POST` | `/api/v1/books/lexicon` | bearer | `{"book_dir":…}` or `{"asin":…}`, optional `"dry_run":true`, `"web_search":bool`, `"hints":[…]` | Generates the book's lexicon synchronously through the lexicon step's model (§2.21) and, unless `dry_run`, appends it with its recipe: `201` the stored lexicon (the `GET`'s full, control-token shape), `200` a dry run's (`id`/`created_at`/`created_by` null, `stored:false`). `400` bad body (unknown fields rejected; exactly one of `book_dir`/`asin`); `404` no `book_metadata` row; `409` the ASIN names several book directories; `429` (`Retry-After`) one generation already running; `502` the provider failed or its reply was unusable — a garbled answer (`malformed_response`) included (nothing stored, provider bodies never echoed; unless `dry_run`, the failure is recorded as a `lexicon` pipeline event, §2.21 "Failures", and counted in `/api/v1/status` `lexicons.failedBooks`); `503` token unset, no lexicon endpoint, an invalid lexicon model setting, or no lexicon store; `504` the call timed out |
| `GET` | `/api/v1/openapi.yaml` | none | — | `200` this API's OpenAPI 3.1 contract (`application/yaml`), served verbatim from bytes embedded in the binary so a deployed instance is self-describing |
| `*` | `/api/v1/asr/*` | runner bearer | JSON | The ASR runner API — the runner's claim / heartbeat / done / fail / release protocol plus the gpu-arbiter gate's compatibility `resume`, 13 operations under `RUNNER_API_TOKEN`: §2.12.3 |

**`pipeline` object** — a derived 3-stage lifecycle view (Transcribe → Eval → Embed) computed at read-time from already-fetched signals:

```jsonc
{
  "activity":        "transcribing" | "evaluating" | "embedding" | "winding-down" | "idle" | "paused",
  "phase":           "idle" | "transcribe" | "analyze",   // raw coordinator phase (§1.4)
  "transcribeDone":  317,   // done tracks
  "transcribeTotal": 362,   // all tracks
  "evalCoverage":    0.88,  // fraction of done jobs judged (0..1); -1 when evalInPipeline=false
  "evalInPipeline":  true,  // whether EVAL_IN_PIPELINE is enabled
  "embedBacklog":    3,     // completed transcripts not yet embedded
  "gpuCommitted":    true,  // pipeline currently owns the GPU (transcribing or evaluating)
  "gpuProbed":       true,  // gpu-arbiter probe is configured and reachable
  "fullyDone":       false, // all stages complete (pending==0 && claimed==0 && embedBacklog==0 && eval covered)

  // Per-track stage bucket counts for the segmented pipeline bar.
  // Denominator (bar total): notStarted + transcribing + transcribedOnly + evaldOnly + embeddedReady.
  // failed is off the bar fill — kept here for agent convenience.
  "notStarted":      42,    // pending (not yet claimed by any runner)
  "transcribing":    1,     // claimed (in-flight, the "transcribing" pulse segment)
  "transcribedOnly": 20,    // done, no eval completion, no embedded chunks
  "evaldOnly":       4,     // done, eval finished, no embedded chunks
  "embeddedReady":   250,   // done, has embedded chunks — the terminal / goal state
  "failed":          2      // status='failed' (off the bar; separate failed-callout)
}
```

`activity` precedence: `paused` → `transcribing` → `evaluating` → `embedding` → `winding-down` → `idle`.
`evalCoverage == -1` means eval is not in-pipeline (not applicable). `winding-down` is the key state the original dashboard missed: transcribe queue drained but GPU still busy (eval / embed catch-up).
No new DB queries — the bucket counts are populated from a single FILTER-aggregate query over `transcription_jobs`.

**`roles[]` array** — one entry per pipeline role, always six, in order `asr`,
`judge`, `embeddings`, `decide`, `scan`, `format`. Built by the same code as the Models
page role cards (§2.14), so the two cannot disagree. `endpoints[].state` is
liveness only (`GET /models`); `roles[].state` folds in call outcomes, so a
gateway that lists the model but fails every chat call is `endpoints[].state =
ready` and `roles[judge].state = failing`.

```jsonc
{
  "role": "judge", "step": "propose",
  "state": "degraded",          // healthy | idle | degraded | failing | down | not_configured | unknown
  "reason": "answered by qwen3.8, expected anthropic/claude-haiku-4-5-20251001 — …",
  "configured": true,
  "endpoint": "litellm-judge",  // AI_ENDPOINTS id; "EVAL_CHAT_*" for an env judge; omitted for asr
  "gateway": "litellm", "gatewayInferred": false,
  "requested": "earmark-judge", // the model id earmark sends
  "expected": "anthropic/claude-haiku-4-5-20251001", // MODELS_FILE pin; omitted when unpinned
  "answered": "qwen3.8",        // what actually answered most recently
  "answeredMatch": "mismatch",  // match | mismatch | unreported | none | unchecked | predates_recipe
  "modelAllowed": true,         // on the LiteLLM key allowlist, reconciled with /v1/models (see §2.14); null = unknown
  "lastOkAt": "2026-10-06T00:12:00Z",   // null = never / unknown
  "lastFailedAt": null,
  "lastError": null,            // judge: eval_error, truncated to 300 chars; decide/scan: the last failed call's error_class
  "failingNow": 0,              // judge only (null otherwise / when counts unavailable); transcripts whose LATEST attempt failed
  "stale": 32337,               // stale_work rows for the step; null = not tracked / unavailable / still counting
  "countsAsOf": "2026-10-06T00:13:30Z", // the 30 s aggregate snapshot; null = never loaded
  "countsError": false,         // the latest aggregate refresh failed (last good still served); decide/scan: also true when that role's own fn_calls aggregate failed or timed out (state unknown)
  "staleAsOf": "2026-10-06T00:10:02Z",  // the separate 5 min stale-count snapshot; null = not loaded yet
  "modelSource": "db",          // §2.20: db | env | unset | unknown (settings unreadable); omitted for asr, format
  "settingUpdatedBy": "cli:justin",            // the model_settings row's updated_by; omitted without a row
  "settingUpdatedAt": "2026-10-10T09:00:00Z",  // its updated_at; omitted without a row
  "settingError": "model_settings row for step decide is invalid …", // set only for an invalid row or decide policy (state failing)
  "decidePolicy": "apply p ≥ 0.85 with asin_verbatim · reject p ≤ 0.20 if the replacement is lowercase or p < 0.10", // decide only, §2.19 "Decide policy"
  "decidePolicySource": "preset clef"  // default | preset <name> | "<layer> (<keys>) over …"
}
```

`requested`, `endpoint`, `expected` and the endpoint table (`endpoints[]`)
describe each step's **effective** model (§2.20). A model setting that asks a
registered endpoint for another model appears in `endpoints[]` as an extra
entry `<endpoint id>@<step>` (same URL and key, the other model) so its probe
checks the model actually requested; `roles[].endpoint` names the registered
id. A role whose row is invalid is `failing` with `settingError`, and its
`requested`/`endpoint` are the row's — never the env model's.

`answeredMatch: predates_recipe` means the newest answer was recorded before
the step's current recipe (`current_recipes.updated_at`) — the model or prompt
changed since and nothing has been called under the new recipe — so it is not
compared with the expected model and is never a `mismatch` (§2.14).

The DB-derived fields come from two caches served stale-while-revalidate (a
request never waits on a refresh once a value exists): `answered`, the judge's
and decide/scan's `lastOkAt`/`lastFailedAt`/`lastError`, the judge's
`failingNow` and the ASR `lastOkAt` from the 30 s aggregate snapshot
(`countsAsOf`); `stale` from the 5 min stale-count
snapshot (`staleAsOf`). Embeddings' `lastOkAt` comes from the live queue stats.
A failed refresh keeps the last good snapshot (`countsError: true`); with none,
those fields are `null` and the judge's `state` is `unknown` — the response
itself never fails on it, and a slow or failed stale count never affects the
other fields.

The decide and scan evidence is a separate cache, an aggregate over the
`fn_calls` log (`db.FnRoleActivity`) refreshed every 60 s under its own 30 s
budget — it scans the whole call log (~0.8 s at 150k rows and growing), which
the snapshot's 3 s budget shared with its four other queries could not
reliably cover — and it is best-effort: a refresh that fails after a good one
keeps serving the last good value; when it alone fails with none — an error,
its 30 s budget, or a first load still running after 3 s (a request never waits
longer; the load finishes in the background) — the snapshot still
loads, the other roles are untouched (`countsError: false`), and only
`roles[decide]` and `roles[scan]` read `state: unknown` with `countsError:
true` and the reason `call outcomes unavailable — fn_calls aggregate failed or
timed out (see server logs)`; their `lastOkAt`/`lastFailedAt`/`lastError` are
`null` (unknown, not "never"). `countsError` on a role is therefore true when
the snapshot refresh failed **or that role's own evidence query did**.

**`gateways[]` array** — one entry per distinct LiteLLM gateway (and virtual
key) the AI registry routes through (§2.14 "LiteLLM gateway"); empty when none.
Never carries key material:

```jsonc
{
  "baseHost": "llm-gateway:4000", "endpoints": ["litellm-embed", "litellm-judge"],
  "ready": true, "health": "healthy", "db": "connected", "version": "1.102.1",
  "keyAlias": "earmark", "keyStatus": "active", "keyBlocked": false, "keyExpires": "",
  "spend": 12.25, "maxBudget": null, "budgetResetAt": "",
  "rpmLimit": null, "tpmLimit": null,
  "allowedModels": ["anthropic/claude-haiku-4-5-20251001", "nomic-embed-text"], // [] = all models
  "keyInfoError": ""            // e.g. "key info not readable by earmark's key (HTTP 403)"; key fields then null/absent
}
```

**Auth**: mutating endpoints require `Authorization: Bearer <CONTROL_API_TOKEN>`
(constant-time compared). When `CONTROL_API_TOKEN` is unset they **fail closed**
with `503` — the pipeline can never be paused/driven by an unauthenticated
caller. Read endpoints are always open, so expose the server on a trusted network only.
The ASR runner API (`/api/v1/asr/*`, §2.12.3) is a separate surface with its
own token, `RUNNER_API_TOKEN`, on every route (reads included). The two tokens
are not interchangeable: each route is bound to exactly one expected token, so
a runner token is a `401` on the control mutations and a control token a `401`
on the runner routes.

**Machine-readable contract**: `docs/openapi.yaml` (OpenAPI 3.1) specifies the
ten control `/api/v1` operations above plus the thirteen ASR runner
operations of §2.12.3 (security scheme `runnerBearer`), and is embedded in the binary, served at
`GET /api/v1/openapi.yaml`. It covers **only** this JSON API — the htmx
dashboard routes below return HTML fragments and are deliberately out of scope.
The spec cannot drift: `apiRoutes` (internal/mcp/routes.go) is the single source
of truth for route registration, and `TestOpenAPISync` fails the build on any
route documented-but-unregistered or registered-but-undocumented.

Single-job smoke test (one call):

```bash
curl -fsS -X POST https://<host>/api/v1/pipeline/run \
  -H "Authorization: Bearer $CONTROL_API_TOKEN" \
  -H 'Content-Type: application/json' -d '{"limit":1}'
```

**Runner versions: try a branch, watch, roll back.** The runner self-updates to
whatever `desired_runner_version` names (§1.4; on by default on the runner host,
`RUNNER_SELF_UPDATE_ENABLED`). With `RUNNER_FOLLOW_SERVER_VERSION=true` the server keeps
that at its own release tag; an operator request overrides it until cleared.

Try a pull request's runner on the GPU host — pin the PR head's **full 40-character
commit SHA** (a branch name has a `/`, which the runner's ref check refuses; the commit
must be pushed to the repository the runner fetches from, `RUNNER_SOURCE_REPO`):

```bash
curl -fsS -X POST https://<host>/api/v1/runner/update \
  -H "Authorization: Bearer $CONTROL_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"version":"<40-char sha>"}'
```

Watch it (open, no token) — `runnerUpdate` in the status:

```bash
curl -fsS https://<host>/api/v1/status | jq .runnerUpdate
# {"runningVersion":"v0.51.0","desiredVersion":"<sha>","desiredSource":"operator",
#  "state":"requested","updateAvailable":true,"updatedAt":"…"}
```

or, with the runner token, `GET /api/v1/asr/control` (`desiredRunnerVersion`,
`desiredRunnerVersionSource`, `runnerUpdateState`, `runnerVersion`,
`heartbeatAgeSeconds`). Expect `state` to go `requested` → `updating` → `success` and
`runningVersion` to become the SHA within a poll interval or two (30 s by default) —
but only **between jobs** and never in the `analyze` phase, so a job in flight or a
batch analyze holds it. `failed` carries the reason in `error` (fetch error,
`--self-check` failure — e.g. a missing dependency, a non-writable install dir); the
running file is then unchanged. A `heartbeatAgeSeconds` that keeps growing after
`updating` means the restarted runner is not coming back — check the host's service.
The Models page shows the same line ("runner version: running … · requested …").

Roll back:

- **Back to following the server** — clear the request (`-d '{"version":""}'`, or
  the dashboard's clear). With `RUNNER_FOLLOW_SERVER_VERSION` on, the server requests
  its own release tag again within a minute and the runner updates to it; with it
  off, the runner simply stays on what it runs now.
- **Pin an older release** — `-d '{"version":"v0.50.0"}'`. It stays pinned across
  server releases until cleared.

The host's deployment tooling can still install `runner.py` at its own pinned ref.
No follower tick re-requests a target that already ended `success` or `failed`, so
after such a re-pin the runner stays on it until the next server release, or until an
operator clears (→ the server tag is requested again: the clear is the retry) or pins. What self-update does **not**
carry — the venv, the gate helper, the stop/reap helpers, the service wrapper's
config — is listed under "What does not follow" in §1.4.

**Dashboard mutating actions** (`/actions/*`) are the htmx-driven counterpart to
the JSON API above: each is guarded by the `HX-Request` header (so a cross-origin
form can't drive it) and re-renders an htmx fragment rather than returning JSON.
The pipeline-control, findings, and eval actions additionally **fail closed**
(banner, no-op) when `CONTROL_API_TOKEN` is unset, matching the JSON API's
posture — and their buttons render as a disabled affordance rather than a button
that would 503 on click. (`requeue`/`retry-failed`/`book-requeue` stay htmx-only,
unchanged.):

| Method | Path | Auth | Effect |
|--------|------|------|--------|
| `POST` | `/actions/requeue?id=…` | htmx | re-transcribe one job; re-render status fragment |
| `POST` | `/actions/retry-failed` | htmx | re-transcribe all failed jobs |
| `POST` | `/actions/book-requeue?dir=…` | htmx | re-transcribe one book |
| `POST` | `/actions/pause` / `/actions/resume` | htmx + token | toggle the runner pause flag (Pipeline page) |
| `POST` | `/actions/run` (form/query `n≥1`) | htmx + token | arm a bounded run of N claims then auto-pause — sets `run_limit=N` then unpauses (limit before unpause, mirroring `POST /api/v1/pipeline/run`) |
| `POST` | `/actions/runner-update` (form body `version`, else query `?version=`) | htmx + token | request the runner self-update to `version` (or clear when empty); writes `desired_runner_version` + `'requested'` and re-renders the `/servers` (Models) fragment (the runner version line) |
| `POST` | `/actions/run-clear` | htmx + token | clear the bounded run (`run_limit→NULL`) without touching the pause flag |
| `POST` | `/actions/eval?dir=…` | htmx + token | run the LLM judge over one book (async, §2.15) |
| `POST` | `/actions/eval-sample?n=N` | htmx + token | run the LLM judge over an N-chunk sample (async, §2.15) |
| `POST` | `/actions/findings-clear[?dir=…]` | htmx + token | **archive** recorded findings as `superseded` (§2.15 "Clearing"; never deleted), then re-render the `/findings` fragment. Optional `dir` scopes the clear to one book; absent clears all. Writes `transcript_findings` (and, through its trigger, `finding_events`) plus the `embedding_stale` flag of chunks whose accepted/applied correction it withdrew — transcripts and chunk text are never modified, and re-running eval proposes the findings again. |

#### 2.12.1 Dashboard page routes (HTML)

The htmx dashboard's page shells and their data fragments. All are GET and
unauthenticated (expose on a trusted network only); only reachable under the HTTP transport.

| Path | Purpose |
|------|---------|
| `GET /` | **Home — the Pipeline ops page** (same as `/pipeline`). The `/` route is a catch-all, so an unmatched path 404s. |
| `GET /pipeline` | **Pipeline ops page** — the "Running now" runs region on top (`/runs/data`), then the auto-refreshing status fragment (counts, pipeline state, read-only phase badge, pause + run-budget controls) with the **Failed jobs view folded in** as a further region. |
| `GET /library` | **Library page** (book list with search, status chips, sort + ⚑ has-findings filter). |
| `GET /library/data` | Library fragment. Query: `status`, `q`, `sort` (`recent`\|`title`\|`progress`\|`findings`), `findings` (`1` → only books with recorded findings), `offset`. Sort + has-findings filter are applied **all-in-Go** over the full filtered set. |
| `GET /status/data` | Status fragment (htmx-refreshed every 3 s): counts, pipeline state, read-only phase badge, and the token-gated pause + run-budget controls. |
| `GET /failed/data` | Failed-jobs fragment. **No standalone `/failed` page** — it renders inside `/pipeline`. |
| `GET /runs/data` | **Running now + Recent runs** fragment (§1.10), the first region of both `/pipeline` and `/servers`, polled every 3 s (5 s htmx timeout; the read has a 2 s server-side deadline). Each active run is a card (`id="run-<id>"`): step, mode, status, the current phase, a done/total bar (or "N done · total unknown"), model, recipe short id, counts, elapsed and ETA (live runs with a total), spend, host and args. A stale run (heartbeat > 2 min) shows amber, "⚠ stale", with its last heartbeat and no ETA. "Recent runs" lists the newest 10 others: outcome, counts, cost, duration, start. A failed or slow read renders `200` "run status unavailable" — never the page's connection-lost banner. |
| `GET /servers` · `/servers/data` | **Models page** + fragment (§2.14): the "Running now" runs region (`/runs/data`) on top, then the role board, recipes & stale work, LiteLLM gateway, AI endpoints, judge output, ASR runners. The fragment polls every 5 s; the runner-update form lives in the static shell (outside the polled region) so a poll never wipes typed input. Below the form, the **Track record** region (`/servers/track-record`, below). DB aggregates are cached 30 s, the decide/scan `fn_calls` aggregate 60 s, queue stats 15 s and stale counts 5 min, all served stale-while-revalidate; LiteLLM gateway status 60 s. Only a runner-observation read failure returns 5xx; a failed snapshot still renders `200` with "counts unavailable" for exactly the sections it backs. |
| `GET /servers/track-record` | **Track record** fragment of the Models page (§2.14), a region of the static shell below the runner-update form, polled every 60 s (6 s htmx timeout; the read runs under a 5 s request deadline, which is the bound on the whole read, and each of its two statements under a 4 s `statement_timeout`). One row per model alias: judge passes (Passes, Complete, Partial / failed, Legacy) and decisions (Apply, Hold, Reject, Duplicate, Undone), plus Last active. A failed or slow read renders `200` "track record unavailable" — never the connection-lost banner, and the rest of the page is unaffected. A transport failure the handler cannot answer (a proxy `502`, a reset, the 6 s htmx timeout) reveals the same "unavailable" line in the region's initial placeholder instead of leaving "loading track record…" up; a table already rendered stays until the next successful poll. Stateless: no snapshot cache. |
| `GET /findings` · `/findings/data` | Findings page + fragment (§2.15). |
| `GET /book` · `/book/data` | Per-book detail page + fragment. |
| `GET /track?id=…[&t=<startSec>]` | Per-track detail page. The optional **`t`** (seconds) is the finding "Where" deep-jump: the reader preloads pages `[0 .. the page containing the segment spanning t]`, marks that segment active, and scrolls to it. |
| `GET /track/data` · `/track/segments` | Track fragment + reader "load more" page. |

> **The dashboard READS `runner_control.phase` but never WRITES it.** The phase
> badge on every page (topbar) and on the status fragment is read-only; the
> `earmark batch` coordinator owns all phase transitions (§1.4). Only `paused`
> and `run_limit` are dashboard-writable (pause/resume + run-budget actions). A
> phase read error degrades to `idle` and is logged; it never blocks a page.

#### 2.12.2 Audit trail — `GET /api/v1/audit/{source}`

Monitoring is the read side of the write path: the steps already append to
`finding_events`, `judge_passes`, `fn_calls`, `step_runs` and `pipeline_events`
(§1.7, §1.9, §1.10, §2.15, §2.17), and one generic endpoint serves those rows as
stored. There is no per-table handler, no union across sources and no write.

```
GET /api/v1/audit/{source}?after=<id>&limit=<n>&<filter>=<value>          oldest first (default)
GET /api/v1/audit/{source}?order=desc&before=<id>&limit=<n>&<filter>=<value>   newest first
→ 200 {"source":"step_runs","rows":[{…},{…}],"next":367}
```

- **`source`** — `finding_events` · `judge_passes` · `fn_calls` · `step_runs` ·
  `pipeline_events`. Anything else is `404 {"error":"unknown audit source …"}`
  (the body lists the valid ones).
- **`order`** — `asc` (the default) or `desc`; anything else is `400`. `desc`
  reads newest first, so the latest rows of a large table need no knowledge of
  its highest id.
- **`after`** — exclusive cursor on the table's `id` for an ascending read;
  default `0`. Plain decimal digits only (`0`, `364`; not `+5`, `007`, `-0`,
  `1e3`), at most `9223372036854775807`. Not allowed with `order=desc`.
- **`before`** — the same cursor for a descending read: rows with `id` strictly
  below it, written exactly like `after`. Default: no bound — the read starts at
  the newest row. `before=0` is valid and matches nothing (`rows: []`,
  `next: null`). Only allowed with `order=desc`.
- **`limit`** — rows per page; default `100`, valid `1..500`, written as plain
  decimal digits. Out of range is `400` (never clamped), the same convention as
  `recent` on `/api/v1/runs`.
- **filters** — equality only, at most one value each, per the table below. A
  parameter that is not `order`, `after`, `before`, `limit` or a filter of this
  source is `400` (the body lists the valid ones), as is a repeated parameter,
  an empty value, a value that is not valid UTF-8 or contains a NUL byte, or a
  non-UUID value for a UUID filter. The two directions do not mix: `order=desc`
  with `after`, and `before` without `order=desc` (including with `order=asc`),
  are `400`. Filters AND together. A query string that does not parse (a
  `;` separator, a bad `%` escape) is `400 {"error":"malformed query string"}`
  — it is never read as if the broken pair were absent.
- **`rows`** — in the requested order: ascending by `id`, strictly after
  `after` (the default), or descending, strictly below `before`; the objects
  carry exactly the columns below under their column names. `[]` (never `null`)
  when nothing matches.
- **`next`** — the last returned row's `id`, which is the highest of an
  ascending page and the **lowest** of a descending one; `null` exactly when
  `rows` is empty. Page by passing `next` back as `after` (ascending) or as
  `before` (descending). Ascending: a page shorter than `limit` means there is
  nothing newer *right now*, and tailing is polling again with the same
  `after`. Descending: paging down ends at the oldest row — a page whose last
  row is id `1` has `next: 1`, and `before=1` is then `rows: []`,
  `next: null`. A newest-first read does not move when rows are appended:
  ids below `before` are fixed.
- **Cost** — both directions are a range scan of the table's primary key
  stopped by `LIMIT` (`Index Scan Backward` for `desc`), with the filters
  applied on top, so a page is a handful of buffer reads whatever the table
  holds. A filter that matches little of a big table (`fn_calls?error_class=…`)
  may walk far before it finds `limit` rows; the 5 s statement timeout (`503`)
  bounds it.
- **Errors** — every error body is `{"error":"…"}`; no message echoes a value
  the caller sent.
  - `400` — as above.
  - `404` — unknown source.
  - `429 {"error":"too many concurrent audit reads; retry shortly"}` with
    `Retry-After: 1` — three audit reads are already running in this process.
    The cap is per server, non-blocking (nothing queues), and is taken only
    after the request validated, so a malformed request is a `400` however busy
    the server is.
  - `503 {"error":"audit query timed out; add a filter or lower limit"}` — the
    query exceeded its 5 s statement timeout.
  - `500 {"error":"internal error"}` — anything else; the database error is
    logged, never returned. A client that disconnects mid-query gets no
    response and is not logged as an error.
  A response must be written within 10 s of the request starting (a write
  deadline), so a client that reads slowly cannot hold the connection open.

Values are JSON as PostgreSQL renders a row: timestamps are ISO-8601 with a
`+00:00` offset (the read pins the session `TimeZone` to UTC, so the offset does
not depend on the database's setting), `NUMERIC`/`FLOAT8` are JSON numbers,
UUIDs are strings, `JSONB` columns are embedded objects, `NULL` is `null`.

**The registry is the security boundary.** The source → table → columns →
filters mapping is one static Go slice (`internal/db/audit.go`); the table and
column names in the SQL come only from it, and every value (`after`/`before`, filter
values, `limit`) is a bind parameter, so a request can neither name a table or
column of its own nor inject SQL. Only the listed columns are ever selected;
a column is served only if it is on the list, so a column added by a later
migration is *not* served until someone adds it (a database test fails until the
new column is either allowed or recorded as excluded).

What is served follows one rule: **no prompt or reply bodies, no error text, no
command lines, and no library paths or titles.** Error text can wrap an upstream
response body (transcript text); `args` and the audio file path carry book
names and endpoint overrides. What *happened* is still there — `job_id`,
`status`, `error_class`, `counters` and the timestamps — and the recent errors
of step runs are on `GET /api/v1/runs`.

| Source (table) | Columns returned | Excluded | Filters |
|---|---|---|---|
| `finding_events` | `id`, `finding_id`, `transcript_id`, `kind`, `from_state`, `to_state`, `outcome`, `reason`†, `actor`†, `recipe_id`, `p`, `evidence`, `fn_call_id`, `chunk_text_sha256`, `issue_type`, `revokes_event_id`, `related_finding_id`, `anchor_offset`, `created_at` | `detail` (JSONB, migration 19: the audio-vote rung's vote snapshot, §2.19; read it with SQL) | `finding_id` (UUID), `transcript_id` (UUID), `recipe_id`, `kind` |
| `judge_passes` | `id`, `transcript_id`, `job_id`, `recipe_id`, `step_run_id`, `status`, `chunks_total`, `chunks_judged`, `chunks_failed`, `chunks_cached`, `findings_kept`, `dropped`, `input_tokens`, `output_tokens`, `cost_usd`, `latency_ms_p50`, `latency_ms_p95`, `book_context_sha256`, `started_at`, `finished_at` | `file_path` (a library path), `error` (error text) | `transcript_id` (UUID), `recipe_id`, `status` |
| `fn_calls` | `id`, `fn`, `prompt_version`, `prompt_sha256`, `model_alias`†, `model_resolved`†, `model_revision`†, `recipe_id`, `input_sha256`, `error_class`, `latency_ms`, `input_tokens`, `output_tokens`, `cost_usd`, `cache_hit`, `cached_from`, `created_at` | `input`, `output` (the JSONB prompt and model reply: large, and the content of the book) | `fn`, `recipe_id`, `error_class` |
| `step_runs` | `id`, `step`, `mode`, `recipe_id`, `model`†, `host`†, `started_at`, `heartbeat_at`, `finished_at`, `status`, `total`, `done`, `counters`, `cost_usd` | `args` (the command line: book names, endpoint overrides), `error` (error text), `last_message` (the current phase, which can name the audio file) | `step`, `status`, `recipe_id` |
| `pipeline_events` | `id`, `job_id`, `stage`, `event`, `runner_host`†, `model`†, `model_version`†, `duration_ms`, `item_count`, `token_count`, `attempt`, `created_at` | `file_path` (a library path), `reason` (failure text), `detail` (JSONB of unbounded, stage-specific shape) | `job_id` (UUID), `stage`, `event` |

† Text that names a model, a host or an actor: externally sourced, so it is cut
to its first 256 characters (`left(col, 256)`). Every other served column is an
id, a UUID, a hash, a number, a timestamp, a boolean, a closed-vocabulary token
(`kind`, `from_state`, `to_state`, `outcome`, `evidence`, `issue_type`, `mode`,
`status`, `stage`, `event`, `step`, `error_class`), a name fixed in code (`fn`,
`prompt_version`) or an embedded counter object. A page therefore cannot be made
large by what a model, a host or an upstream says.

`step` is one of `decide`, `decide_revert`, `scan`, `eval_sample`, `eval_book`,
`eval_backfill`, `eval_rejudge` (`internal/runs`); older rows may carry the
retired `asr_vote` and `asr_pilot` (§1.11).

Embeddings (`transcript_chunks.embedding`), transcript text and segments, and
every other table are not reachable through this endpoint.

**Cost.** The default query of every source (`id > 0 ORDER BY id LIMIT 100`) is an
`Index Scan using <table>_pkey` that stops after the limit; measured against the
live database on 2026-10-23 (`finding_events` ≈ 96k rows, `fn_calls` ≈ 114k,
`pipeline_events` ≈ 40k, `judge_passes` ≈ 8.6k, `step_runs` ≈ 366) it takes
1–4 ms. Each read runs in a read-only transaction with JIT off, the session
`TimeZone` pinned to UTC and a 5 s `statement_timeout`; at most three run at
once per server. A filter is cheap where an index backs it (`finding_id`,
`job_id`, `transcript_id` on `judge_passes`, `status=running` on `step_runs`, the
rare `kind`/`stage` values) or where it is common enough that the PK-order scan
finds its page early (`recipe_id` 5–50 ms). `fn_calls.fn`, `fn_calls.error_class`
and `pipeline_events.event` have no supporting index: a selective value scans the
table in `id` order (0.08–0.5 s at today's size, growing linearly, bounded by
the timeout). No migration was added for them; if `fn_calls` keeps growing, an
index on `(fn, id)` and `(error_class, id)` is the fix. The same filters run as
prepared statements with a forced generic plan — the worst case once PostgreSQL
stops planning per value, as a pgx-style client reaches it — measured
0.002–0.55 s on the live database (`finding_events` by `transcript_id` 0.30 s with
a bitmap scan and a top-N sort; `fn_calls` by `recipe_id` 0.55 s, a PK-order
scan; `judge_passes` by `transcript_id` 2 ms), all inside the timeout. Follow-up
(hardening, not built): run this path under a SELECT-only database role.

**CLI — `earmark audit <source>`.** The same read from a shell, against the
database (`DATABASE_URL`; like every command it applies pending migrations on
connect) instead of the HTTP API: `db.AuditRows` on the same registry, so the
sources, columns, filters, the read-only transaction, UTC timestamps and the 5 s
statement timeout are the endpoint's, and the allowlist above governs the CLI
too. It prints **newest first** (the cursor is `AuditNewest`), at most `-n/--limit`
rows (default 20, `1..500`, never unbounded), narrowed by repeatable
`-f/--filter name=value` (validated against the source's filters before any
query; a value is never echoed back). `--before ID` / `--after ID` page like the
API's cursors (`--after` and `--asc` read oldest first; `--before` and `--after`
do not mix); a full page ends with `N rows · next page: --before ID`
(`--after ID` ascending). The text view is a table in registry column order,
abbreviated: 64-hex digests cut to 12 characters, timestamps to whole seconds
(`…Z`, they are always UTC), cells to 48 characters, `NULL` as `-`;
`-c/--columns a,b` prints just those columns, whole. Non-printable characters
in a value (model, host and actor names and reason codes come from outside the
process) print as `?`. `--json` prints the page exactly as the API returns it —
`{"source":…,"rows":[…],"next":…}` on one line, every column, whole; `--columns`
does not apply to it. Log lines go to stderr, so stdout is the page alone. There
is no `--follow`: a tail is a rerun with a re-read overlap (semantics 1 below).
Exit status: `2` for a bad flag or an unknown source, column or filter; `1` for
a failed read (`add a --filter or lower --limit` on the statement timeout).

**Semantics a consumer must know.**

1. *The cursor is not gap-safe.* It is the `BIGSERIAL`/identity `id`, which is
   allocated at insert but becomes visible only at commit. `finding_events`
   rows are written inside multi-row transactions (a decide batch, a revert
   batch, bulk patch-state changes, a judge-pass commit that fires the
   `transcript_findings` triggers), so a concurrent transaction's lower ids can
   commit after a higher id has already been read — for as long as that
   transaction runs — and a tailing client then never sees them. A client that
   tails must re-read an overlap by default (`after = next − k`) and
   de-duplicate on `id`, `finding_events` above all; paging a settled table
   from `after=0` is unaffected.
2. *Mutable and cascading rows.* `finding_events`, `fn_calls` and
   `pipeline_events` are append-only (the retention prune of §1.7 removes
   `heartbeat` and `runner_availability` rows older than 180 days from
   `pipeline_events`; `earmark prune-fn-calls` overwrites `input`/`output` of
   old cache-hit `fn_calls` rows, §1.9 "Pruning cache-hit bodies" — columns
   this endpoint never serves, so a served `fn_calls` row reads the same), except that `ON DELETE CASCADE` removes a job's
   `pipeline_events` with the job (§1.7) and a finding's `finding_events` with
   the finding (§2.17). `step_runs` (heartbeat, counters, status) and
   `judge_passes` (status, counts, `finished_at`) are updated in place until
   they close: the endpoint returns a row's **current** state and never
   re-sends a row it already returned, so watching a run's progress means
   re-reading it (`?step=decide&status=running`, or `after=<id-1>`), not
   tailing.
3. *Access.* An unauthenticated read like `/api/v1/status` and `/api/v1/runs`,
   so keep the ingress (§2.8) on a trusted network. The
   allowlist above is what keeps it safe to leave open; the concurrency cap, the
   statement timeout and the write deadline keep it cheap.

Out of scope here (follow-ups): any write, SSE/streaming, a union feed across
sources, `--follow`, MCP tools over it, a per-book audit view, a JSON scorecard, indexes for
the unindexed filters, a dedicated connection pool, and a SELECT-only database
role.

#### 2.12.3 ASR runner API — `/api/v1/asr/*`

The ASR runner's job protocol (§1.3, §1.4, §1.5), served over HTTP by the same MCP
pod, so the runner host needs no route to Postgres. It is the runner's only
interface: the runner reads `EARMARK_API_URL` + `EARMARK_RUNNER_TOKEN` from its
environment (§2.4) and exits at startup if either is unset. Every statement is
the runner's SQL running server-side (`internal/db/runnerapi.go`); the API
needs no schema change (the heartbeat's optional self-report is stored in
`runner_reports`, §1.12). The claim also recovers the caller's own orphaned
claim (§1.3 "Claim recovery"). **HTTPS only**: the runner refuses an `http://`
base URL unless `EARMARK_API_ALLOW_HTTP=1` (the token is on every request, so it
would cross the network in cleartext before any redirect could help — and the
runner never follows a redirect anyway).

**Auth.** Every route — reads included — requires
`Authorization: Bearer <RUNNER_API_TOKEN>` (§2.4), compared in constant time,
and **fails closed** with `503 {"error":"runner API token not configured"}`
when the server has none; a missing or wrong token is `401` with
`WWW-Authenticate: Bearer`. It is a separate secret from `CONTROL_API_TOKEN`:
the control token is a `401` on every `/api/v1/asr/*` route and the runner
token a `401` on every control mutation (each route is bound to exactly one
expected token). Setting both to the same value would hand every runner host
the control API's mutations, so the server **refuses to start** when
`RUNNER_API_TOKEN` and `CONTROL_API_TOKEN` are both set and equal (a startup
error naming the two variables, never the value). The prefix is deliberately not `/api/v1/runner/`:
`POST /api/v1/runner/update` is the control-token route an operator uses to
*request* an update. Like the control API, meant for a trusted network only;
an ingress error-page middleware may replace the body of a 502–504 with HTML
but keeps the status, so **clients key on status codes, never on error bodies**.

**Requests.** JSON, camelCase keys, unknown fields **ignored** (the control
API rejects them; here a newer runner may send fields an older server does not
know). Error bodies are `{"error":"…"}`. `{id}` must be a UUID → else `400`.
`runner` is the runner's `RUNNER_IDENTITY` (written to `claimed_by`), required
(1–200 characters) on every call that touches a job → else `400`. A body is
exactly **one JSON value** (or empty) followed only by whitespace: a second
document or any trailing content → `400`. Bodies are capped at **64 KiB**,
**64 MiB** for complete (the largest measured `segments` is 10.7 MB for a
12.3 h track) → `413` past the cap, trailing whitespace included. A body must
arrive within its **read deadline** — 10 s, 2 min for complete — → `408`
otherwise (set per request on the connection, cleared once the body is read,
so it never bounds the database work). A database error is a
logged `500` that echoes nothing — except, on the write routes (heartbeat,
gpu-parked, update-state, claim, and every `jobs/{id}` POST), a write Postgres
rejects for the request's **own data**: a data exception (SQLSTATE class 22 —
`22021` a NUL byte in a text field, `22P02` malformed JSON such as a lone
`\ud800` surrogate in `segments`/`asrParams`, `22003` a number out of range) or an integrity
violation (class 23) is **`422 {"error":"request data rejected by the database
(SQLSTATE <code>)"}`**. Such an error is deterministic — the same request fails
the same way every time — so it must not look transient. Nothing is written (a
job keeps its claim). The complete's metrics are the exception to the
exception: a data error there still only drops the metrics (below).

**Status codes are the client's contract.** The runner and the gate decide on
the status code alone, never the body (see Auth):

- **`400`, `413`, `422` are permanent** — the request itself is bad; resending
  it cannot succeed. The runner marks the job failed (or gives up the call).
- **Every other non-2xx is transient** and retried with backoff, bounded by the
  job's attempts (§1.3): `5xx` (incl. the error page's 502–504), `408` (incl.
  a body past its read deadline), `429`, `3xx` (a redirect is never followed —
  a misconfigured URL, or an ingress redirecting mid-change), and also
  `401`/`403`/`404`/`405` — those appear during a token rotation (server and
  runner briefly disagree) or a rollback to a release without these routes,
  and must not fail work that is otherwise fine.
- The routes' documented outcomes are answers, not errors: `409 claim lost`
  (job heartbeat, complete — stop working on the job), `404` on
  `GET /api/v1/asr/jobs/{id}` (no such job).

| Method | Path | Body | Success |
|---|---|---|---|
| `GET` | `/api/v1/asr/info` | — | `200 {"apiVersion":1,"serverVersion":"<build>","schemaVersion":<goose version>,"features":[…]}` — discovery; `features` names the supported route groups: `control`, `heartbeat`, `gpu-parked`, `update-state`, `claim`, `jobs`, `arbiter-resume`. |
| `GET` | `/api/v1/asr/control` | — | `200 {"paused","runLimit","phase","pendingWork","desiredRunnerVersion","runnerUpdateState","runnerVersion","gpuParked","heartbeatAgeSeconds","desiredRunnerVersionSource"}` — one unlocked read of `runner_control` (missing row → not paused, `runLimit` null, `phase` `"idle"`, versions null; NULL phase → `"idle"`) plus `EXISTS (pending AND attempts < 3)`. `gpuParked` is `runner_gpu_parked` (only a definite `true` means parked); `heartbeatAgeSeconds` is `now() - runner_heartbeat_at` (null = never stamped); `desiredRunnerVersionSource` (added with migration 00021) is `operator`, `follow` or null — who set `desiredRunnerVersion` (§1.4 "Following the server version"), informational. Advisory, like the runner's own reads. |
| `POST` | `/api/v1/asr/heartbeat` | `{"version":string}` + the optional self-report `{"runner","host","pid","startedAt","gpu","lastError","logTail","appliesLexicons"}` (§1.12) | `204` — `runner_heartbeat_at = now()`, plus `runner_version` when `version` is non-empty (empty/absent = liveness only). That UPDATE alone decides the response. With `runner` set, the self-report is then upserted into `runner_reports` best-effort: a malformed report is skipped and a failed upsert logged, never turning the `204` into an error (§1.12). |
| `PUT` | `/api/v1/asr/gpu-parked` | `{"parked":bool}` (required) | `204` — `runner_gpu_parked = parked` (§1.4 "Acknowledgement"). |
| `PUT` | `/api/v1/asr/update-state` | `{"state":"updating"\|"success"\|"failed","error":string\|null,"version"?:string\|null}` | `204` — `runner_update_state`, `runner_update_error` (NUL bytes dropped, truncated to 2000 characters), `runner_update_at = now()`. Any other state, `requested` and `idle` included (the control API's), → `400`. `version` (optional, additive) is the target the transition belongs to: when present the write applies only `WHERE desired_runner_version IS NOT DISTINCT FROM version` and is otherwise a **no-op that still answers `204`** (the target was replaced meanwhile; nothing to retry — §1.4 "Following the server version"); absent or `null` is the legacy unconditional write (older runners). A server that predates the field ignores it (unknown fields are ignored) and writes unconditionally. |
| `POST` | `/api/v1/asr/claim` | `{"runner"}` | `200 {"job":{"id","filePath","checksum","biasTerms":[string]\|null,"lexicon":{"id","asrTerms":[string]}\|null}\|null,"reason":"claimed"\|"paused"\|"run_limit"\|"empty","resumed":bool}` — the gated claim of §1.4 in **one transaction**: `runner_control` row `FOR UPDATE` (missing → not paused, unlimited); paused → `paused`; a job still `claimed` by this runner is recovered (§1.3 "Claim recovery": under 3 attempts it is returned with `attempts + 1` and `resumed:true`, `run_limit` untouched; at 3 it is failed and the claim continues); `run_limit ≤ 0` → `run_limit`; else the §1.3 claim (`FOR UPDATE SKIP LOCKED`, `attempts < 3`, oldest first) and, only when a row was claimed and the run is bounded, `run_limit - 1`. `biasTerms` is `book_metadata.bias_terms` for the track's directory, as stored (the runner strips/filters), read after the commit, best-effort (error → logged, null). `lexicon` is the directory's **current** book lexicon (§2.21; the newest `book_lexicons` row): its `id` and its `asrTerms` (`lexicon.ASRTerms`, ≤ 150 strings — what `GET /api/v1/books/lexicon` serves as `asr_terms`), read after the commit, best-effort (none, error or undecodable terms → null, logged). A runner that boosts with it echoes the `id` as `lexiconId` on complete (§1.2). An older runner ignores the field. |
| `GET` | `/api/v1/asr/jobs/{id}` | — | `200 {"id","status"}`; `404` unknown job. |
| `POST` | `/api/v1/asr/jobs/{id}/heartbeat` | `{"runner"}` | `204` stamped (`updated_at = now()` guarded on `status='claimed' AND claimed_by`); **`409 {"error":"claim lost"}`** when nothing matched. |
| `POST` | `/api/v1/asr/jobs/{id}/complete` | see below | `200 {"status":"done","alreadyDone":bool,"metricsWritten":bool}`; **`409`** claim lost. |
| `POST` | `/api/v1/asr/jobs/{id}/release` | `{"runner"}` | `200 {"released":bool}` — back to `pending`, attempt refunded (`GREATEST(attempts-1,0)`), guarded on the claim; `false` = not this runner's claim, nothing changed. |
| `POST` | `/api/v1/asr/jobs/{id}/release-transient` | `{"runner","error"}` | `200 {"status":"pending"\|"failed"\|null}` — §1.3 "Transient vs permanent failures" (attempt kept; `failed` with `max attempts reached; last transient error: …` at 3 attempts; error NUL-stripped and truncated to 2000); `null` = not this runner's claim. |
| `POST` | `/api/v1/asr/jobs/{id}/fail` | `{"runner","error"}` | `200 {"failed":bool}` — §1.3 "Mark failed" (error NUL-stripped and truncated to 2000 — a NUL, which Postgres text rejects, must not turn a fail into a `422` that leaves the job claimed), guarded on the claim. |
| `POST` | `/api/v1/asr/arbiter/resume` | `{}` (optional `{"actor":string}`, ignored; empty body allowed) | `200 {"rowMissing":false,"yieldCleared":false,"legacyReleased":false}` — a compatibility no-op, see "gpu-arbiter resume" below. |

**complete.** Body `{"runner", "language" (required, non-empty), "modelName" (required,
non-empty), "durationSeconds" (required),
"speakerCount"|null, "segments" (required, a JSON array stored verbatim as
jsonb), "rawText", "embeddedAsin"|null, "asrModelSha256"|null,
"asrRunnerVersion"|null, "asrParams" (object|null), "metrics" (object|null),
"lexiconId" (integer|null, optional)}`. `lexiconId` is the claim's
`lexicon.id` when the runner word-boosted with that lexicon's terms, else
null or absent; the `INSERT` keeps it when it is a lexicon of the job's book
directory (any version), else stores NULL and logs a warning — never a
rejection (§1.2 `lexicon_id`).
**U+0000 is dropped** before the write, from every text field (`rawText`,
`language`, `modelName`, the provenance and metrics strings) and from every
string — values and object keys — inside `segments`, `asrParams` and the
metrics' JSON values: Postgres text (SQLSTATE `22021`) and jsonb (`22P05`)
cannot store it, and rejecting the complete would cost a finished transcript
for a byte the index never needs. A JSON value is only decoded and re-encoded
when its bytes contain a `\u0000` escape (numbers keep their exact text);
otherwise it is stored byte for byte. `runner` is a key and is not altered.
`metrics` carries exactly the runner-owned `run_metrics` columns of §1.5, every
key optional/nullable: `audioBytes, audioChannels, audioSampleRate, audioCodec,
audioFormat, transcribeStartedAt, transcribeFinishedAt` (RFC 3339), `asrModel,
computeType, runnerHost, chunked, nWindows, charCount, wordCount, segmentCount,
asrFamily, asrRuntime, capsApplied, capsRequested, capsSkippedReason` (any JSON →
jsonb; null → NULL), `meanWordConfidence`, `asrGuard` (a JSON object or null →
`run_metrics.asr_guard`, §2.22; a runner without `ASR_NEMOTRON_ENABLED` omits
it, and an absent key writes NULL). `file_path` and `checksum` come from
the job row, never from the body. One server transaction:

1. `SELECT file_path, checksum FROM transcription_jobs WHERE id=$1 AND status='claimed' AND claimed_by=$2 FOR UPDATE`;
   no row → in the same transaction,
   `SELECT 1 … WHERE id=$1 AND status='done' AND claimed_by=$2 FOR UPDATE`: a
   job already `done` **with `claimed_by` = this runner** is
   `200 alreadyDone:true` (a replay whose earlier commit landed — `done` keeps
   `claimed_by`; the metrics upsert, being idempotent, is still attempted
   best-effort, under the step-4 savepoint, while the row lock is held, so a
   concurrent requeue — which resets the job, then deletes its `run_metrics` —
   runs wholly before the replay (→ `409`) or wholly after it, and never leaves
   the replay's metrics on a requeued job), anything else — a job **another
   runner** finished included, whose metrics are left alone — (or no such job)
   is `409` — **nothing is written**;
2. `INSERT INTO transcripts (…, asr_params) … ON CONFLICT (job_id) DO NOTHING`;
3. `UPDATE transcription_jobs SET status='done', error=NULL` (same guard);
4. `SAVEPOINT`, the §1.5 `run_metrics` upsert (`ON CONFLICT (job_id) DO UPDATE …,
   updated_at = now()`); a failure → `ROLLBACK TO SAVEPOINT`, logged,
   `metricsWritten:false` — **it never undoes the transcript**;
5. `COMMIT`.

The metrics object is decoded leniently: a value of the wrong type drops the
metrics (`metricsWritten:false`), not the transcript. Locking the row first
changes no outcome — the only triggers involved are `transcription_jobs`'
`BEFORE UPDATE` stamps (`updated_at`, `completed_at`).

**gpu-arbiter resume.** `POST /api/v1/asr/arbiter/resume` is kept only so the
deployed gpu-arbiter gate's `resume` keeps exiting 0 (it expects `200` and
retries forever on anything else); it can be removed once the gate stops
calling it. It touches no database state: it answers `200` with
`rowMissing`, `yieldCleared` and `legacyReleased` all `false` (the gate logs
those keys), runner auth and the bounded body decode unchanged. The gate's
`busy` reads `gpuParked` from `GET /api/v1/asr/control` (definitely `true` →
released, anything else → busy) and `heartbeat-age` reads
`heartbeatAgeSeconds`.

**Extensibility (binding on both sides).** Every `/api/v1/asr/*` response
object is **additive-only within `apiVersion` 1**: clients MUST ignore unknown
fields; the server MAY add fields, routes and `features` entries. A breaking
change (a removed or renamed field, changed semantics, a changed status code)
needs a new `apiVersion` **and** a new path prefix. Planned scope — runner
configuration served by the server — arrives as new fields, features and routes,
never as changes to these. The runner following the server's version arrived that
way: it needed no new route (the server writes the desired version the runner already
reads) and only added `desiredRunnerVersionSource` to `GET /api/v1/asr/control`. Clients
identify themselves: the runner sends `User-Agent: earmark-asr-runner/<version>`,
the gate `earmark-gpu-gate/<role>`.

**Observability.** `earmark_asr_api_requests_total{route,code}` (§2.16) counts
every request, auth failures included; `route` is the registered pattern. The
server logs claim, complete, fail and both releases at Info.

**Timeouts.** The MCP `http.Server` sets only `ReadHeaderTimeout` (30 s), no
`ReadTimeout`/`WriteTimeout`; each runner route instead sets a read deadline
for its own body (10 s; complete 2 min → `408`, above), cleared once the body
is read, so a slow client cannot hold a request open while a long complete
transaction is never cut by it. Each handler bounds its own database work
(30 s; complete 2 min). Memory: one
complete request peaks at roughly **3–4× its body size** (the body is decoded
whole, `segments` held verbatim, then bound as a query parameter) — ~40 MB for
the largest measured transcript, ~250 MB at the 64 MiB cap; size the MCP pod's
memory limit for the concurrent completes it may see. No migration for the
API itself; the heartbeat self-report is migration 22 (§1.12).

### 2.13 ASR Backend Capability Vocabulary

earmark supports multiple, swappable ASR backends that vary by **model family**,
**runtime**, **compute type**, and **host**, and that may or may not support a
given **capability**. To compare backends honestly (A/B), the data model records
*which* backend ran and *what capabilities it actually applied* vs what was
requested. This section defines the shared vocabulary.

#### Capability enum (closed)

These are the **only** valid capability keys. Both the Go service
(`internal/asr`) and any runner MUST use exactly these strings. Unknown keys are
**ignored with a warning** (forward-compat — a future earmark release may add
keys; an older consumer drops what it doesn't recognize rather than erroring).

| Key | Meaning |
|-----|---------|
| `word_timestamps` | per-word start/end timestamps in `segments[].words` |
| `context_biasing` | word-boosting / context biasing from `book_metadata.bias_terms` |
| `diarization` | speaker labels (`segments[].speaker`, `words[].speaker`) |
| `confidence_scores` | per-word confidence (`words[].score`) |
| `language_detection` | auto language id vs a fixed language |

Languages are modeled **separately** as a string set (ISO-639-1 codes), not as a
boolean capability — "which languages" is the useful fact. (Config carries an
optional per-server `languages` list; there is no `run_metrics` language-set
column in Phase 1.)

#### Capability JSON shapes (`run_metrics` columns)

Each is a JSONB object whose keys are drawn from the enum above. All three are
nullable and runner-written (SHOULD, §2.4):

```jsonc
// caps_applied — what the runner actually did this run (key → bool)
{ "word_timestamps": true, "context_biasing": false, "diarization": false, "confidence_scores": false }

// caps_requested — what the job asked for (snapshot, key → bool). In Phase 1 the
// runner authors this too (it knows it saw bias_terms / ASR_DIARIZE); Phase 3
// moves authorship to earmark at enqueue time. Omitted keys mean "not requested".
{ "context_biasing": true, "diarization": false }

// caps_skipped_reason — why a *requested* capability was NOT applied (key →
// short human-readable reason). Only keys present in caps_requested-but-declined
// appear here; it drives the dashboard's honest-degradation tooltip.
{ "context_biasing": "parakeet-tdt timestamps break under boosting" }
```

`requested && supported && !applied` is a real, recordable outcome (a backend
that *could* do a thing but declined this run) — that is the difference between
"this backend ignored my bias list" and "this backend can't do bias lists", and
both must remain legible after the fact.

#### Recommended `family` / `runtime` ids (open, not enforced)

`family` and `runtime` are **free-form strings**, not a closed enum — a new
runtime must not require an earmark release. earmark does **not** gatekeep which
families/runtimes exist; unknown values render verbatim on the dashboard.
`internal/asr` carries a *recommended* canonical-id set + a `KnownFamily` helper
purely for nice labels. The table below is the convention runners SHOULD converge
on so the same backend reports the same id everywhere:

| Axis | Recommended id | Notes |
|------|----------------|-------|
| family | `nemo-parakeet` | NVIDIA NeMo Parakeet (TDT/CTC) |
| family | `nemo-canary` | NVIDIA NeMo Canary (AED — context biasing works) |
| family | `granite-speech` | IBM Granite Speech |
| family | `whisper` | OpenAI Whisper / faster-whisper / WhisperX |
| family | `nemotron-transcribe` | NVIDIA Nemotron 3.5 Transcribe (speech LLM; §2.22) |
| runtime | `nemo-cuda` | NeMo on CUDA (NVIDIA GPU) |
| runtime | `parakeet-mlx` | Parakeet on Apple Silicon (MLX) |
| runtime | `parakeet.cpp` | Parakeet C++ / sherpa-onnx (CPU) |
| runtime | `whisper.cpp-sycl` | whisper.cpp SYCL (Intel iGPU) |
| runtime | `whisper.cpp` | whisper.cpp (CPU) |
| runtime | `openvino` | OpenVINO runtime |
| runtime | `nemo-speech.cpp` | NeMo-Speech.cpp `nemo-speech serve` (CUDA) |

These ids are **recommendations**; a runner may report any string and earmark
stores/displays it as-is.

### 2.14 AI Endpoint Registry

earmark talks to a pluggable registry of AI endpoints for embeddings (and, in
future, chat/generation) tasks. The registry decouples *which endpoints exist*
from *which function uses each one*, so an operator can swap a backend by
changing config, not code. It is configured via the `AI_ENDPOINTS` and
`AI_ROLES` environment variables. The legacy `EMBEDDINGS_BASE_URL` /
`EMBEDDINGS_MODEL` vars (§2.4) remain valid but **deprecated**: when
`AI_ENDPOINTS` is unset they are synthesized into a single `_legacy` embeddings
endpoint bound to the `embeddings` role, so existing deployments keep working
with no change.

#### `AI_ENDPOINTS` (JSON array)

```jsonc
[
  {
    "id": "embed-1",                 // unique within this deployment (required)
    "type": "embeddings",            // "embeddings" | "chat" | "systemone" (required)
    "backend": "ollama",             // "ollama" | "vllm" | "openai-compat" (required)
    "baseURL": "http://ollama:11434/v1", // OpenAI-compatible base (http/https, required)
    "model": "nomic-embed-text",     // model id passed to the API (required)
    "options": { "temperature": "0", "max_tokens": "256" }, // optional; string values
    "apiKeyEnv": "LITELLM_API_KEY",  // optional; NAME of the env var holding the bearer token
    "gateway": "litellm"             // optional; display/API only (see below)
  }
]
```

`gateway` optionally names the routing gateway the endpoint sits behind
(free-form; trimmed and lower-cased; `litellm` is the one the page knows). It is
**display and API only** — no code path routes or behaves differently on it.
When absent, the Models page infers `litellm` from a host name containing
`litellm` or `llm-gateway` and marks it *(inferred)*; `backend` is not used for
this (LiteLLM, bare vLLM and any OpenAI-compatible server all declare
`openai-compat`). Setting `gateway` on an `ollama` endpoint logs a warning (not
fatal).

All three backends speak the OpenAI-compatible REST API; `backend` selects the
dashboard label only (no behavioral difference today). For the `eval` role's
chat endpoint, `options` are sent in the `/chat/completions` request body:

- **Known keys** are parsed: `temperature` and `top_p` as non-negative numbers,
  `max_tokens` as a positive integer. An unparseable value on a `chat` entry
  is a fatal `AI_ENDPOINTS` error at startup, like a malformed baseURL (fail
  loud — never silently the backend default, and never a judge that silently
  fails to build).
- **`apiKey`** is the deprecated bearer-token fallback (below) and is never
  forwarded.
- **Reserved keys** earmark sets itself — `model`, `messages`, `stream`,
  `response_format`, `reasoning_effort`, `chat_template_kwargs` — are rejected
  the same way (the thinking controls have their own env vars, §2.15).
- **Lexicon-owned keys** — `web_search`, `web_search_context_size` — are read
  by the lexicon step (§2.21 "Web search") and never forwarded by its client.
  The judge forwards them like any other key (its request, and so its
  `fn_calls` input hash, is what it was before the lexicon step existed): on
  an endpoint shared by the `eval` and `lexicon` roles they would reach the
  judge's provider too, so give the lexicon role its own `chat` entry when it
  sets them.
- **Every other key is forwarded** so a future backend needs no code change.
  Option values are strings on the wire, so a value that is a JSON number,
  boolean, array or object is sent as that JSON value (`"top_k": "20"` → `20`,
  `"stop": "[\"END\"]"` → `["END"]`); anything else is sent as the string.

Defaults when unset and the temperature rule for hosted routes are in §2.15
"Request parameters". The embeddings client does not read `options`.

`apiKeyEnv` authenticates an endpoint behind a gateway that requires
`Authorization: Bearer <key>` (e.g. a LiteLLM virtual key). It holds the **name**
of an environment variable, never the token: `AI_ENDPOINTS` is plaintext and
`options` are rendered on the dashboard and in `/api/v1/status`. At startup the
named var is read and the token is sent as the bearer on embeddings requests,
eval-judge chat requests, and the `/models` health probe. The resolved token is
never logged, rendered, or serialized; the var name may be. Omitted → no key:
the embeddings client keeps sending its historical `Bearer ollama` placeholder
and the probe sends no `Authorization` header, so existing Ollama/vLLM
deployments are unchanged. For the eval judge, the resolved key takes precedence
over the deprecated `options.apiKey` (still honored for back-compat; do not put
real secrets there).

#### `systemone` endpoints (TypeSafe System One)

A `systemone` endpoint is a decision model ("Jev") reached through the
LiteLLM pass-through, e.g.

```jsonc
{ "id": "jev", "type": "systemone", "backend": "openai-compat",
  "baseURL": "http://litellm.llm-gateway.svc:4000/typesafe",
  "model": "jev-1.13.0", "apiKeyEnv": "LITELLM_API_KEY" }
```

- `baseURL` is the route prefix: the client (`internal/systemone`) calls
  `POST {baseURL}/v1/systemone` and `GET {baseURL}/v1/models`, with the
  `apiKeyEnv` token as `Authorization: Bearer`. It never follows a redirect.
- `model` MUST name one fixed build: a dotted version (`jev-1.13.0`) or an
  explicit Ollama tag (`clef:27b`, `qwen3.8:27b-q8_0`). Any id containing
  `latest` or `preview` (`jev-latest`, `gemma3:latest`, `x-preview-2`) or an
  id with neither (`jev`, `clef`) is a startup error (`config.PinnedModel`).
  `options` are refused (the client sends only `model`, `state`,
  `questions`).
- **Two routes through LiteLLM.** A `baseURL` of `…/typesafe` is LiteLLM's
  TypeSafe **pass-through**: it forwards to api.typesafe.ai and ignores
  LiteLLM's `model_list`, so only TypeSafe's `jev-*` models can be served
  there. A `baseURL` of the LiteLLM **root** (`http://litellm…:4000`) makes the
  client post to LiteLLM's **unified** `POST /v1/systemone`, which routes
  `model` (the bare name, e.g. `clef:27b`) through `model_list` — the way to
  reach a local decision model such as Clef. Declare one endpoint per route;
  a model setting (§2.20) picks the route by picking the endpoint. A non-`jev-*`
  model on a pass-through endpoint is refused (`config.CheckSystemOneRoute`:
  at startup for `AI_ENDPOINTS`, and for every model setting or override),
  since it would silently be sent to TypeSafe.
- The unified route rebuilds the reply: `usage` may carry `cached_tokens` and
  `cache_write_tokens` (accepted, not used), and a **refused** answer is
  dropped from `answers`. A missing answer is a decode error like any other —
  for `should_apply` a retryable `hold` (`jev_unavailable`), never an apply,
  and never cached, so a later run asks again.
- **Request** `{"model", "state": <string>, "questions": {<name>: {"type",
  "instructions", "criteria"}}}` — `model` always sent (omitting it is a 422);
  every question needs `instructions`; `noul` criteria optional
  (`{"true","false"}`), `choice` criteria 1–255 labels → descriptions, `score`
  criteria a list of ≥ 2 levels. The client validates this before sending.
- **Reply** `{"model", "answers": {<name>: {...}}, "usage": {"input_tokens",
  "output_tokens"}}`; per type `noul` → `noul` ∈ [0,1]; `choice` → `choice`
  (an asked label), `probabilities`, `confidence`; `score` → `score` ∈
  [0, levels−1], `confidence`, `legend`, `probabilities`. Decoding is
  **strict** — a missing answer, a type other than the one asked, a missing
  required field, any probability/confidence outside [0,1] or a score outside
  its levels is an error (`invalid_reply`), never a partial answer; answers
  to unasked questions are dropped.
- **Errors are typed**: 422 (not retryable), 429 (with `Retry-After`), 5xx,
  other statuses, and timeouts (15 s default; the caller's deadline counts) —
  429, 5xx and timeouts are retryable. `Client.With(opts…)` returns a copy with
  its own options (it shares the transport); `earmark decide` uses it to give
  the calls of a cold start a longer timeout (§2.19 "Cold start"). Error values
  carry no request or response body and never the key.
- **Cost**: the `x-litellm-response-cost` header when present and a
  non-negative number, else `input_tokens × usd_per_mtok_in / 1e6` (output is
  not billed) with `usd_per_mtok_in` from `MODELS_FILE`
  `steps.<step>.params` (§2.18), default 0.042.
- Calls go through `internal/fn`, which logs every call in `fn_calls` and
  serves repeats from it (§1.9).

#### `AI_ROLES` (JSON object)

```jsonc
{ "embeddings": "embed-1", "eval": "eval-1", "decide": "jev", "scan": "jev", "lexicon": "eval-1" }
```

`embeddings` is **required** when `AI_ENDPOINTS` is set and MUST resolve to an
endpoint of type `embeddings` — it is the endpoint the worker embeds chunks
with. `eval` is **optional** and MUST resolve to a `chat` endpoint when present
(it is reserved for a future read-only eval layer; absent → no eval).
`decide` and `scan` are **optional** and MUST resolve to `systemone`
endpoints when present (absent → the step is disabled). `lexicon` is
**optional** and MUST resolve to a `chat` endpoint when present — the book
lexicon step (§2.21); absent → the step is off unless a lexicon model setting
names an endpoint (§2.20). It may share the eval role's endpoint. Configs
without them are unaffected.

#### Validation (fail-closed)

Unlike `ASR_SERVERS` (cosmetic; warn-and-degrade), a malformed AI registry is a
**startup error** — embeddings is the critical path and a silent degrade would
cause invisible embed failures. earmark refuses to start when:

- `AI_ENDPOINTS` is not valid JSON, or any entry has a missing `id`, duplicate
  `id`, missing `model`, unknown `type`/`backend`, or a `baseURL` that is not a
  valid http/https URL with a host.
- An entry's `apiKeyEnv` is not a valid env var name (`[A-Za-z_][A-Za-z0-9_]*`),
  or names a var that is unset or empty — a gateway that needs a key would
  otherwise 401 every embed.
- `AI_ENDPOINTS` is set but `AI_ROLES` is absent.
- `AI_ROLES.embeddings` is empty, points at an unknown id, or points at a
  non-`embeddings` endpoint.
- `AI_ROLES.eval` is set but points at an unknown id or a non-`chat` endpoint.
- `AI_ROLES.decide` or `AI_ROLES.scan` is set but points at an unknown id or a
  non-`systemone` endpoint.
- `AI_ROLES.lexicon` is set but points at an unknown id or a non-`chat`
  endpoint.
- A `chat` endpoint's `web_search` option is not `true`/`false`, or its
  `web_search_context_size` is not `low`, `medium` or `high` (§2.21).
- A `systemone` endpoint names an unpinned model or sets `options`.

(When `AI_ENDPOINTS` is **absent**, a malformed `EMBEDDINGS_BASE_URL` is not
re-validated — the legacy path preserves the prior behavior.)

#### Health probe + dashboard

Each endpoint is probed for liveness on every Models page refresh and in
`GET /api/v1/status` (§2.12): a `GET <baseURL>/models` request
(`GET <baseURL>/v1/models` for a `systemone` endpoint) with a 2s
timeout (carrying the endpoint's bearer token when `apiKeyEnv` is set),
TTL-cached so both render paths share one upstream call. State tokens:

| Condition | Page label | API `state` |
|---|---|---|
| 200 OK + model present (or empty model list) | `✓ lists model` (green) | `ready` |
| 200 OK but configured model not in `/models` | `▲ model not listed` (amber); behind LiteLLM `▲ not allowed` — LiteLLM's `/v1/models` lists only the virtual key's allowed models, so the model is off earmark's key allowlist (403 on call) | `model_not_loaded` |
| non-200 / timeout / unreachable | `✗ unreachable` (grey) | `offline` |
| not probed yet | `? unknown` (grey); an `EVAL_CHAT_*` row `? not probed` | `unknown` |

The page labels say what the probe saw rather than "READY", so endpoint
liveness never reads as role health or runner readiness; the API tokens are
unchanged.

**Liveness is not call success.** `lists model` (`ready`) means the gateway lists the model,
not that calls to it succeed: a judge that 401s on every chat call, or that
LiteLLM silently routes to a fallback, still `lists model`. Role health (below)
folds in call outcomes.

#### Models page (`/servers`)

The Models dashboard page (nav label **Models**; the former Servers /
Models/Services page — the URL stays `/servers`) is a **role board**:
observability only, earmark does **not** route work between endpoints. Top to
bottom:

0. **Running now / Recent runs** — the step-runs region (§1.10, `/runs/data`,
   §2.12.1), polled on its own every 3 s, shared with the Pipeline page.
1. **Roles** — one card per configured pipeline role, in fixed order; roles
   in state `not_configured` are not cards but one muted "○ Not configured:"
   line under them, each with the reason (Decide also with its decided
   counts: "decided by humans N · by <model> M", one per decide model). Each card shows *requested* (the model id earmark sends,
   `@ <endpoint id>`), *pinned* (`MODELS_FILE` `expected_model` + revision,
   §2.18; the row is omitted when unpinned), *answered* (what the endpoint
   reported serving the call) with `✓ matches pin` or `≠ expected <x>`, last
   ok / last fail ("no failures" when none), and the step's stale count
   linking to its recipe row. Judge, Embeddings, Decide and Scan also show
   *source* (§2.20): a "db" badge with who set the `model_settings` row and
   when, or "env default". An invalid row turns its card ✗ FAILING with the
   row's model and endpoint, the error and the fix ("earmark models unset
   <step>"); the env model is never shown in its place. Read-only — the
   settings are changed with `earmark models`, not on the page. While a run of the role's step is open (§1.10;
   Decide: `decide`/`decide_revert`, Scan: `scan`, Judge: `eval_*`) the card
   leads with a *running* row linking to its card in the runs panel
   (`#run-<id>`: "decide (write) · 12,400 / 29,000 · page 25: asking
   jev-1.13.0"; a live run wins over a stale one, which is marked "· stale").
   That read has a 1 s deadline and is best-effort: a failure only drops the
   row. A role behind a gateway carries a "via LiteLLM"
   badge in its header. The LiteLLM key allowlist verdict is not a card row:
   a denied model shows as the health line or, when another state outranks
   it, a red "✗ <model> is not on earmark's LiteLLM key allowlist" line.

   | Role | Step | Configured from | Answered from |
   |---|---|---|---|
   | ASR | `asr` | `ASR_SERVERS` primary entry's `model` (else the first) | newest `transcripts` row: `model_name`, `asr_runner_version`, `asr_model_sha256` |
   | Judge | `propose` | `AI_ROLES.eval`, else `EVAL_CHAT_*` (shown as `@ EVAL_CHAT_*`, not probed) | newest `run_metrics.eval_resolved_model` (compared only when newer than the current `propose` recipe); other models seen in 7 days listed as *also* |
   | Embeddings | `embed` | `AI_ROLES.embeddings` | newest `run_metrics.embed_model` |
   | Decide | `decide` | `AI_ROLES.decide` (System One) | newest `fn_calls.model_resolved` of the current recipe's `should_apply` calls |
   | Scan | `scan` | `AI_ROLES.scan` (System One) | newest `fn_calls.model_resolved` of the current recipe's `scan_chunk` calls |
   | Format | `format` | none yet (`not_configured`) | — |

   **Decide and Scan** read `fn_calls` (§1.9) for the rows of the current
   recipe's *request*: its `params.fn`, `model_alias` and `prompt_sha256` —
   the cache key, so errored calls (no `recipe_id`) and fallback replies
   (stamped with the fallback's recipe) count too, while another prompt's or
   model's calls do not. The card shows *last ok* (newest successful
   non-cached call), *last fail* and its `error_class` (fallbacks excluded),
   *calls* (model requests, cache hits, failures in 24 h, fallbacks), and the
   recipe's *since*. Decide adds *decided*: judge findings in a decided
   state (accepted, rejected, applied, reverted) split by `decided_by` —
   **Jev** (`jev:<recipe_id>`), **humans** (`mcp:`, `cli:`, any other value, or
   unattributed), **undone** (`revert:jev:<recipe_id>`, any state) — and the
   proposed backlog awaiting a decision. Scan adds *scanned*: `chunk_scan`
   rows under the current recipe over the library's chunk count. The
   `fn_calls` aggregate is one query with its own 60 s cache and 30 s budget,
   best-effort: its failure (with no earlier good value) marks only Decide and
   Scan `unknown`.

   Role health (`roles[].state` in the API) — a glyph always pairs with the word:

   | Token | Label | Meaning |
   |---|---|---|
   | `healthy` | ✓ HEALTHY | working; the answering model is the expected one |
   | `idle` | ✓ HEALTHY · idle (green, like `healthy`) | configured and reachable, nothing to do, no recent failure |
   | `degraded` | ▲ DEGRADED | works but something is off: the model is not on the LiteLLM key allowlist (calls 403), a different model answered, the model is not loaded, the asr-runner is stopped on a free GPU, GPUs held by games while jobs wait, or no success for a while with work waiting |
   | `failing` | ✗ FAILING | attempts are failing (judge: newest failure after newest success), or an ASR claim is stalled |
   | `down` | ✗ DOWN | configured but unreachable (red — a configured role that cannot be reached is an alarm, unlike the neutral grey `OFFLINE` of an endpoint row) |
   | `not_configured` | ○ Not configured (one line under the cards, not a card) | no binding |
   | `unknown` | ? UNKNOWN | evidence unavailable (the counts snapshot or runner read failed) |

   Precedence, first match wins.
   - **Judge:** not configured → probe offline (`down`) → requested model not
     on the LiteLLM key allowlist (`degraded`, "every call 403s") → last fail
     after last ok (`failing`) → model not loaded (behind LiteLLM: "not on
     earmark's LiteLLM key allowlist (403 on call)") → answered ≠ expected →
     counts or queue stats unavailable (`unknown`) → transcripts unjudged and
     no success yet, or none in 3 h (3× the hourly backfill; `degraded`) →
     nothing unjudged (`idle`; "nothing to judge yet" on an empty library) →
     `healthy`.
   - **Decide / Scan:** not configured (no `AI_ROLES.decide` / `.scan`) →
     offline (`down`) → not on the key allowlist (`degraded`) → last failed
     call after the last ok one (`failing`, with its `error_class`) → model
     not loaded → answered ≠ expected (`degraded`: the reply is stored, never
     served) → counts unavailable (`unknown`) → no current recipe yet
     (`unknown`; `earmark monitor` registers it) → no calls under the current
     recipe (`idle`) → `healthy` (Decide: with the proposed backlog). Both run
     on demand (`earmark decide`, `earmark scan`), so a quiet role is never
     degraded for want of recent calls.
   - **Embeddings:** not configured → offline (`down`) → not on the key
     allowlist → model not loaded → `embed_model` ≠ expected (`degraded`) →
     queue stats unavailable (`unknown`) → backlog with nothing ever embedded,
     or nothing embedded in 1 h (`degraded`) → no backlog (`idle`) → `healthy`.
   - **ASR** (from the runner states; `unknown` when the runner observation
     read failed): any transcribing (`healthy`) → any stalled (`failing`) → any
     ready (`healthy`) → no probed server usable, one of them a free GPU with
     the asr-runner stopped (`degraded`, regardless of the queue — `idle` in the
     `earmark batch` analyze phase, which parks the runner on purpose) → no probed
     server usable, one held by a game or evicting (`degraded` while jobs are
     pending, `idle` when nothing is queued) → every probed server offline
     (`down`) → any idle → no servers (`not_configured`) → `unknown`.

   "answered ≠ expected" compares case-insensitively, ignores a router's
   provider prefix (the same rule as `earmark_model_calls_total`'s `fallback`,
   §2.16: LiteLLM answering `claude-haiku-5-5` for a requested
   `anthropic/claude-haiku-5-5` is a match) and treats Ollama's implicit
   `:latest` as the bare name, but a bare pin does not match an arbitrary tag
   (`qwen3.8` ≠ `qwen3.8:14b`) or a dated snapshot; when unpinned, the answer
   is compared with the requested id. Only an answer **newer than the step's
   current recipe** is compared: when the judge's newest answer predates
   `current_recipes.updated_at` for `propose` (the model or prompt was switched
   and no transcript has needed judging since), *answered* reads "no calls
   since the model changed (now <expected>) <since> · before: <old model>"
   (`answeredMatch: predates_recipe`; "recipe changed" when the old answer is
   the same model) and the card is not `degraded` for it. A different model
   answering after the switch is still `degraded` ("fallback route?"). An
   unknown answer time or no current recipe keeps the comparison. The LiteLLM key-allowlist check stays
   prefix-sensitive — LiteLLM matches the requested name exactly. A failing
   judge shows its last error in red under the state (monospace, clamped to
   two lines; full text on hover); otherwise the last error is a muted "last
   error" row with its time.

   *last ok* on the Judge card is `max(run_metrics.eval_finished_at)`: the
   newest judge success **from any source** (the hourly backfill CronJob,
   in-pipeline judging, the dashboard). earmark records no per-backfill-run
   marker. *failing* counts transcripts whose latest attempt failed (a success
   clears it), not attempts.
2. **Recipes & stale work** — one row per *tracked* step (a step with a
   current recipe): its current recipe (id, model, prompt, since — prompt and
   since hidden on narrow screens) and its `stale_work` count (§1.9), with how
   stale rows converge on hover. Every other step is named on one muted
   "Not tracked:" line (`asr` noted as *provenance per transcript*). Only
   counts are read — never rows.
3. **LiteLLM gateway** — one card per distinct LiteLLM gateway and key (see
   below): readiness, *used by* (role titles; an unbound endpoint by id), key
   alias/status/expiry, spend and budget, rpm/tpm limits, the allowed models,
   and — only when some role's model is not allowed or cannot be checked —
   each role's model marked ✓ allowed / ✗ NOT ALLOWED / ? not checked.
4. **AI endpoints** — the registry as a table: id, role (the role card's
   title, e.g. *Judge* for `eval`), type, gateway (declared, *inferred*, or
   *direct*), host, model, liveness, and options (column shown only when some
   row has options). An env-configured judge appears as an unprobed
   `EVAL_CHAT_*` row.
5. **Judge output** — judge findings by `coalesce(resolved_model, model)`:
   proposed, unanchorable, decided (accepted + rejected + applied + reverted)
   split into *Decided · human* (`mcp:`, `cli:`, other, unattributed) and
   *Decided · decide step* (`jev:<recipe_id>`, plus `revert:jev:<recipe_id>` undos),
   superseded / other (superseded, `duplicate`, and the patch state `stale`), total.
6. **ASR runners** — last in the polled fragment, so the static update form in the shell follows it
   directly. The runner cards (state table above, §2.4, each state paired
   with a glyph; unconfigured history-only hosts only within 30 days), one
   read-only runner version line (running / requested / state, §2.12
   self-update — the update form itself is in the static shell below the
   region; it posts `version` in the form body, and its separate "Clear
   request" control posts an explicit empty `version`, never the typed text),
   a model/runtime/caps table (Runtime and Caps columns hidden while no runner
   reports them; Caps lists only supported capabilities, the full list with
   declined ones and their reasons on hover), and transcript provenance
   grouped by (model, runner version, `.nemo` sha256), newest first, at most 8
   groups; transcripts from a runner that reported no provenance form one
   *not reported* group.
7. **Track record** — its own region in the static shell, below the
   runner-update form (a 5 s poll of the region above never replaces it), at
   `GET /servers/track-record`, polled every 60 s. One row per model alias
   (`recipes.model_alias`; recipes and passes without one are a single
   "(no model alias)" row, last), alphabetical. Two aggregates read in one
   read-only, repeatable-read transaction with JIT off and a 4 s
   `statement_timeout` on each statement (`db.ModelTrackRecord`), no table of
   their own:
   - **Judge passes** — `judge_passes` grouped by the propose recipe's alias
     and status: *Passes* (all, including any still running), *Complete*,
     *Partial / failed* (title: the split) and *Legacy* (backfilled by
     migration 13).
   - **Decisions** — `finding_events` decisions grouped by the decide recipe's
     alias: each finding counts **once per alias**, at the newest decision a
     recipe of that alias made that has **not been revoked** — the same "latest
     unrevoked decision" `decide_scorecard` and `earmark_decisions` use, grouped
     by alias instead of recipe, so a retried hold is one finding, not several,
     and leaving out findings a requeue superseded (archived in place; the same
     audio is re-judged under new ids), as `earmark_decisions` does — as *Apply*, *Hold*, *Reject* or *Duplicate* (the outcome of migration 15:
     the finding agrees with another's fix). *Undone* counts the alias's
     decisions that a `revoke` event has since withdrawn (events, not findings,
     and not in the counts beside it).
   A side the alias never worked on reads "—", not 0. *Last active* is the
   newest pass started or live decision. The table says what each model did,
   not whether it was right — precision against labels is
   `earmark models report` (§2.15 "Labels and scorecards").
   The read scans every decision event and joins its finding (a hash
   aggregate and one sort, ≈0.7 s at ≈100k events on production, linear in the
   log), which is why the region polls at 60 s instead of riding the 5 s
   fragment. Its bound is the handler's 5 s request deadline — the two
   statements each carry a 4 s `statement_timeout`, so the server alone could
   spend about 8 s — and a log that has outgrown it shows "track record
   unavailable" for this section only. The same line appears when the request
   itself fails in transit (a proxy `502`, a reset, the region's 6 s htmx
   timeout) before the first table has rendered; a poll that fails after one
   has rendered leaves that table up until the next success. An integration test fails when a migration adds a decision outcome or
   a judge pass status the table does not count.

Each table's description is a paragraph above its scroll container (not a
`<caption>`, which would scroll out of view on a phone) and labels the table
via `aria-labelledby`. Times are relative, with the absolute UTC time on hover —
except the header's "updated HH:MM:SS UTC" render clock, which stays absolute
because it is the one value that visibly freezes when polling stops.

**Caching.** The page and `GET /api/v1/status` read the same caches, all served
stale-while-revalidate: a value past its TTL is returned immediately and one
background refresh starts (single-flight); only the very first load waits, and
that wait is bounded by the request. A failed refresh keeps the last good value,
logs once, and is not retried for one TTL (a failed *first* stale-count load
retries after 30 s). A panic inside a background load is recovered and recorded
as that refresh's error.

| Data | TTL | Refresh timeout | Header stamp |
|---|---|---|---|
| Aggregates: model activity, current recipes, judge findings by decider, ASR provenance | 30 s | 3 s | "counts as of" |
| Decide/scan `fn_calls` evidence (a full scan of the call log, ≈0.8 s at 150k rows; best-effort, per-role `unknown` on failure) | 60 s | 30 s | — (rides the aggregates' "counts as of") |
| Per-step `stale_work` counts (a full scan of chunks + findings, ≈1.6 s at production size) | 5 min | 30 s | "stale counts as of"; "loading…" for at most 1.5 s on the first load, then shown when ready |
| Queue stats (`GetServiceStatus`: coverage, embed backlog, chunk total and last embed — a full count of `transcript_chunks` — and the runner version). The **page only**: the Pipeline page and `GET /api/v1/status` read them live, and the runner-update POST re-renders with live stats | 15 s | 30 s | — ("—" in the cards for at most 2 s on the first load) |
| LiteLLM gateway readiness + key info | 60 s | 2 s per request (≤ 3 requests) | — |

A slow or failed stale count marks only the stale numbers unavailable; with no
good aggregate snapshot the page shows "counts unavailable" for the sections it
backs and still returns `200`.

#### LiteLLM gateway

For every distinct LiteLLM gateway the registry routes through (`gateway:
litellm`, declared or inferred from the host), earmark reads — with **each
endpoint's own virtual key** (`apiKeyEnv`), never the master key, and never a
model call:

- `GET <base>/health/readiness` (fallback `GET <base>/health/liveliness`):
  proxy health and DB connection. No key needed.
- `GET <base>/key/info` with `Authorization: Bearer <virtual key>` and **no**
  query parameter: LiteLLM returns the caller's own key — `key_alias`,
  `models` (the allowlist; empty = all models; `provider/*` wildcards and
  `all-proxy-models` honored), `spend`, `max_budget`, `budget_duration`,
  `budget_reset_at`, `expires`, `blocked`, `status`, `tpm_limit`, `rpm_limit`.
  Only those fields are decoded; the hashed token and every other field are
  ignored, so no key material is rendered, logged, or returned.

`<base>` is the endpoint `baseURL` without a trailing `/v1`. Requests use a 2 s
timeout, no redirects, http/https only, and a 64 KB body cap. A 401/403 from
`/key/info` degrades the gateway card ("key info not readable by earmark's
key"); roles are then not checked against the allowlist (`modelAllowed:
null`).

**Allowlist verdict.** The endpoint's own `GET /v1/models` probe is
authoritative — behind LiteLLM it lists exactly what the virtual key may call —
and the `/key/info` allowlist never overrides it:

| Allowlist (wildcard-aware) | `/v1/models` probe | `modelAllowed` |
|---|---|---|
| allows | any | `true` |
| does not match | lists the model (`ready`) | `true` — the entry was an access group earmark can't expand |
| does not match | does not list it (`model_not_loaded`) | `false` → role `degraded`, "every call 403s" |
| does not match | offline / not run | `null` — no deny without the probe |
| team key with an empty list (inherits the team's models), `all-team-models`, empty requested model, unreadable key info | — | `null` |

The first load of a gateway's status is waited for at most 1.5 s per render
(shared across gateways); after that it is served from cache.

---

### 2.15 Eval Layer (read-only LLM judge)

> §2.14 defines the AI endpoint registry (#48/#50). This section (#49)
> documents the read-only eval layer, which binds to it.
>
> **Amended (2026-08-18, reviewable patches).** `suggested_correction` is no
> longer a dead end: a finding is now a **proposed patch** that a human can
> accept and apply (§2.17). The eval layer's read-only guarantee below is
> UNCHANGED and still binding — the judge writes nothing but findings. What
> changed is that a *separate, human-gated* component may act on one. Read
> §2.17 before touching either.
>
> **Amended (2026-10, decide step).** "Human-gated" now reads "gated on an
> explicit, recorded decision": a registered decide recipe
> (`decided_by='jev:<recipe_id>'`) may decide too, every such decision is
> recorded in `finding_events`, and `proposed → applied` stays illegal (§2.17
> "Automated decisions"). The judge is still read-only: proposing and deciding
> are different steps, run by different code, under different recipes.

The eval layer is a **read-only LLM-as-judge** (`internal/eval`, `earmark eval`)
that READS transcript chunks and records **suspected** transcription errors as
**proposed patches** — it NEVER edits transcripts itself. The asymmetry is the
whole point: a wrong flag is harmless (triage by confidence, or reject it in
review), a wrong *autonomous correction* would corrupt the corpus, so
`suggested_correction` is recorded and **never applied by the judge**.

**Read-only contract (binding, unchanged):** the eval layer issues no
`UPDATE`/`DELETE`/`ALTER`/`DROP`/`TRUNCATE` against `transcripts`, `segments`, or
`transcript_chunks`. Its only write is `INSERT INTO transcript_findings`. The
findings table carries no foreign key that cascade-mutates the transcript tables.

This is enforced structurally, not by convention: the apply path lives in
`internal/patch`, a different package, so `internal/eval` contains no transcript
write at all and its SQL guard test continues to assert exactly that. If you
find yourself adding an `UPDATE` to `internal/eval`, you are in the wrong
package.

#### Env vars

The chat endpoint is resolved in priority order:

1. `AI_ROLES["eval"]` bound to a `chat` entry in `AI_ENDPOINTS` (preferred — see §2.14).
   Its bearer token is the key resolved from the entry's `apiKeyEnv`, else the
   deprecated `options.apiKey`.
2. Standalone `EVAL_CHAT_*` env vars (fallback when no `eval` role is bound).

The call uses the OpenAI-compatible `POST {base}/chat/completions` shape.

| Env var | Required | Meaning |
|---------|----------|---------|
| `EVAL_CHAT_BASE_URL` | if no `eval` role in `AI_ROLES` | OpenAI-compatible base URL, e.g. `http://vllm:8000/v1` |
| `EVAL_CHAT_MODEL` | if no `eval` role in `AI_ROLES` | judge model id |
| `EVAL_CHAT_API_KEY` | no | bearer token if the endpoint requires one |
| `EVAL_REASONING_EFFORT` | no | `auto` \| `omit` \| a literal value — the deployment-wide default; see "Thinking controls" below |
| `EVAL_CHAT_TEMPLATE_KWARGS` | no | `auto` \| `omit` \| a JSON object — the deployment-wide default; see "Thinking controls" below |

**Thinking controls.** Local reasoning models (Qwen-family on Ollama) must be
told not to think, or they spend the reply on chain-of-thought and return empty
content (`ErrThinkingOnlyResponse`). The two families spell it differently, so by
default (`auto`) the judge sends both `reasoning_effort: "none"` and
`chat_template_kwargs: {"enable_thinking": false}`. Hosted provider routes reject
or mis-map those fields, so for a **hosted route** `auto` omits **both** (and
the temperature, "Request parameters" below). A model id is a hosted route when
it contains, anywhere and case-insensitively (LiteLLM's `<provider>/<model>`
convention, so nested routes match too):

| Marker | Why it is hosted |
|---|---|
| `anthropic/` | Anthropic, direct or via `bedrock/anthropic/…` / `openrouter/anthropic/…`: no `"none"` effort, no chat-template passthrough. |
| `openrouter/` | Every OpenRouter route, whatever model it serves (`openrouter/openai/gpt-6-luna`, `openrouter/qwen/…`): OpenRouter normalizes reasoning itself and has no chat-template passthrough. |
| `openai/` | OpenAI's hosted API (and `openrouter/openai/…`): reasoning models take `reasoning_effort` but no `chat_template_kwargs`, and their effort scale is the provider's, not Qwen's. |

`chat_template_kwargs` is an Ollama/vLLM passthrough into a local chat
template; **no hosted API has one**, so it is never sent to a hosted route by
default. `reasoning_effort` is omitted rather than defaulted to `"none"` there
because the right effort is per model and per provider — it is set per model
instead (below). Local behaviour is unchanged: any other id (`qwen3.8`,
`ollama/qwen3.8:27b-q8_0`, an Ollama tag) still gets both suppression fields.
Two ids the markers cannot judge: a LiteLLM **alias** that hides the provider
(e.g. model `judge` mapped to Claude in the proxy config) is treated as local,
and a local OpenAI-compatible server registered in LiteLLM as `openai/<model>`
is treated as hosted — set the knobs explicitly for either.

Each field is resolved independently from three layers; the first that sets
it wins:

1. **The propose model setting's params** (§2.20): `reasoning_effort`
   (`auto` | `omit` | any token sent verbatim — `none`, `low`, `medium`,
   `high`, …; a string) and `chat_template_kwargs` (`auto` | `omit` | a JSON
   object). They live in the propose step's pin, so they travel with the model
   they were tuned for: `earmark models set propose --model … --param
   reasoning_effort=low` sets them, and switching the judge to another model
   without them drops them (the pin is replaced wholesale). `MODELS_FILE`
   `steps.propose.params` is the env form of the same layer. Only the propose
   step accepts these keys.
2. **`EVAL_REASONING_EFFORT` / `EVAL_CHAT_TEMPLATE_KWARGS`**: the
   deployment-wide default for every judge model.
3. **`auto`**: the route default above.

`auto` in a layer means the route default (it does not fall through to the
next layer); `omit` never sends the field. An invalid value in any layer — an
effort with whitespace or of another type, kwargs that are not a non-empty
JSON object (`{}` could never be sent; use `omit`) —
is a configuration error naming the layer: `earmark models set` refuses it,
and the judge refuses to start (never a silent fallback to the next layer).
`earmark models` and the Models page's Judge card show the knobs the judge
sends and where each came from.

**Recipe consequence.** A knob is a `propose` recipe param (§1.9) only when it
differs from the route default — `reasoning_effort` as sent, or `"omit"` when
a default-sent field is suppressed; `chat_template_kwargs` as the object sent,
or `"omit"`. Every judge on the defaults therefore keeps its recipe id, while
any change to what is sent (a setting's `reasoning_effort: "low"`) is a new
recipe, and its findings are stamped and tracked in `stale_work` accordingly.

**Temperature.** The propose setting also accepts `temperature` (a
non-negative number). It outranks the endpoint's `temperature` option and the
route default ("Request parameters" below), so a hosted model that was
measured at a given temperature keeps it. It is a recipe param whenever it is
sent, like any temperature.

Example — the GPT-6 Luna judge via OpenRouter. The bake-off ran it on code
where `openrouter/` was not yet a hosted route, so it was sent
`temperature: 0`, `reasoning_effort: "low"` (`EVAL_REASONING_EFFORT=low`) and
no `chat_template_kwargs` (`EVAL_CHAT_TEMPLATE_KWARGS=omit`): 0 failures over
450 chunks, while at the provider default reasoning 25 % of chunks hit
`max_tokens` 8192. This row reproduces that request byte for byte:

```bash
earmark models set propose --model openrouter/openai/gpt-6-luna \
  --param reasoning_effort=low --param chat_template_kwargs=omit --param temperature=0
```

(`chat_template_kwargs=omit` equals the hosted-route default; stating it keeps
the row independent of the route rules. Without `temperature=0` the hosted
route would send no temperature — the provider default, which was not
measured.)

Route-independent: `response_format` (JSON schema) and the bearer token from
the endpoint's `apiKeyEnv` (§2.14).

**Request parameters.** From the eval endpoint's `options` (§2.14), with these
defaults when a key is unset (the `EVAL_CHAT_*` fallback has no options, so it
always gets the defaults):

| Field | Default | Why |
|---|---|---|
| `max_tokens` | `8192` (`defaultJudgeMaxTokens`) | The reply itself is small, but on hosted reasoning models (Claude Haiku 5.5 thinks adaptively by default) the output budget is **shared with thinking** — a tight cap gets spent thinking and the answer is truncated. 8192 leaves room for that and is still a ceiling on a runaway generation. Ollama maps it onto `num_predict`. |
| `temperature` | `0` for local models; **omitted** for hosted routes | Local judges need determinism (the same span should flag the same way run to run). Hosted routes (`isHostedRoute`: `anthropic/`, `openrouter/` or `openai/` anywhere in the model id — "Thinking controls" above) are sent no temperature by default, because newer Claude models reject any non-default sampling parameter (`temperature`/`top_p`/`top_k` → 400) and the provider default is the safe choice for an unknown hosted model. An explicit `temperature` option is always sent, on any route; the propose model setting's `temperature` param outranks both ("Thinking controls" above). |
| `top_p` | omitted | Sent only when configured. |

The judge's `propose` recipe params (§1.9) and the span's
`gen_ai.request.temperature` (§2.16) record the temperature **actually sent**,
and omit it when none is. **Recipe consequence:** on a hosted route the recipe
params lose `temperature` (previously always `0`), so the current `propose`
recipe id changes and every prior propose finding from that route is listed in
`stale_work`. That is intended to coincide with the judge model switch (a new
model changes the recipe anyway); nothing re-judges automatically — findings
converge only by re-judging (`earmark eval --backfill-*`). Local routes keep
`temperature: 0` and so keep their recipe id.

**Fail-closed replies.** A reply the judge cannot use is an **error**, never
"no findings" — an empty answer read as zero findings is indistinguishable
from a clean chunk, would latch the transcript as judged (§1.5), and would
never be retried. The client checks the first choice's `finish_reason` and
message, in this order:

| Condition | Error | `error.type` |
|---|---|---|
| `finish_reason` `content_filter` or `refusal`, or a non-empty `message.refusal` | `ErrRefusalResponse` | `refusal` |
| `finish_reason` `length` (hit `max_tokens`; any content is cut off) | `ErrTruncatedResponse` | `truncated` |
| empty/whitespace content with non-empty `reasoning`/`reasoning_content` | `ErrThinkingOnlyResponse` | `thinking_only` |
| empty/whitespace content otherwise (e.g. Haiku 5.5's empty thinking blocks → empty `reasoning_content`) | `ErrEmptyResponse` | `empty` |

Each goes through the existing per-chunk failure path: the chunk is counted
skipped (not evaluated), the run is not complete, and the transcript gets a
failure record (`eval_failed_at`, `eval_error`) instead of `eval_finished_at`
— so `earmark eval --backfill-eval-errors` re-judges it. The content is
dropped; the reported model and usage are still recorded. A reply that has
content but is **not valid findings JSON** fails the chunk the same way
(`ErrInvalidReply`, `error.type` and `fn_calls.error_class` `invalid_reply`)
— it used to be read as "no findings", which counted an unparseable reply as a
clean chunk. None of these is retried ("Judge calls" below).

**Resolved model.** The judge records the model the endpoint **reports** serving
each request (the response's `model` field) next to the requested id, because a
router can resolve an alias to a dated id or fall back to another model:
`transcript_findings.resolved_model` per finding (`model` stays the requested
id) and `run_metrics.eval_resolved_model` per judged job (distinct values,
comma-joined in first-seen order, if a router switched models mid-run). Both are
NULL when the endpoint omits the field. In-pipeline and standalone eval events
carry it as `detail.resolved_model`.

Each finding also carries `recipe_id` (§1.9): the judge's `propose` recipe —
requested model, the model that answered, prompt version (`judge@v2` by
default, `judge@v3` when opted in) and the hash of every static prompt part sent, the confidence floor /
per-chunk cap and, for v3, `book_context` — so a fallback answer is a
different, re-runnable recipe. Bump the prompt version (`judgePromptVersionV2`
/ `judgePromptVersionV3`, `internal/eval/prompt.go`) whenever its prompt, user
template, Book record layout or the response schema changes;
`TestJudgePromptVersionPinned` fails until you do. A change to how the Book
record is rendered bumps `bookContextVersion` (`record@v1`) instead.

#### `transcript_findings` table

```sql
CREATE TABLE transcript_findings (
    id                   UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    transcript_id        UUID        REFERENCES transcripts (id) ON DELETE SET NULL,
                                                  -- NULL once a requeue replaced the transcript (§1.4); never cascades into transcripts
    file_path            TEXT        NOT NULL,
    chunk_id             UUID,                    -- the evaluated chunk (nullable)
    chunk_index          INTEGER,
    start_sec            FLOAT8      NOT NULL,
    end_sec              FLOAT8      NOT NULL,
    original_text        TEXT        NOT NULL,    -- the suspected-wrong span, verbatim
    issue_type           TEXT        NOT NULL,    -- see vocabulary below
    suggested_correction TEXT,                    -- ADVISORY ONLY — never applied
    confidence           FLOAT8      NOT NULL,    -- judge self-score 0..1 (the triage/scoring signal)
    model                TEXT        NOT NULL,    -- judge model id REQUESTED (attribution)
    resolved_model       TEXT,                    -- model the endpoint reported serving it (NULL = not reported)
    transcription_run_id UUID,                    -- transcription_jobs.id — per-backend/run attribution
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    recipe_id            TEXT REFERENCES recipes (recipe_id), -- propose recipe that made it (§1.9); NULL for origin='human'
    superseded_at        TIMESTAMPTZ,         -- when a requeue or clear archived it (§2.17 superseded); NULL otherwise
    -- migration 13 (lineage, below):
    judge_pass_id        BIGINT REFERENCES judge_passes (id) ON DELETE SET NULL,
    fn_call_id           BIGINT REFERENCES fn_calls (id),
    origin_transcript_id UUID,                -- set on INSERT from transcript_id; never changed afterwards
    correction_key       TEXT GENERATED ALWAYS AS (...) STORED,
    duplicate_of         UUID REFERENCES transcript_findings (id) ON DELETE SET NULL
);
-- indexes: file_path, transcript_id, transcription_run_id, issue_type, recipe_id,
--          judge_pass_id, origin_transcript_id, correction_key, duplicate_of (partial)
```

#### Lineage — `judge_passes`, `origin_transcript_id`, `correction_key`

Migration 13 (design: `docs/design/audit-lineage.md`). What a finding records
about where it came from:

- **`judge_pass_id`** — the `judge_passes` row (one per transcript × judge
  recipe: status `running`/`complete`/`partial`/`failed`/`legacy`, chunk
  counters, `findings_kept`, `dropped` counts by reason, tokens, cost, latency
  p50/p95, `book_context_sha256`, `step_run_id` (a plain column: nothing
  references `step_runs`), started/finished, error). It is
  the per-recipe "judged" record; `run_metrics.eval_*` stays the compatibility
  "latest judge" summary. `judge_passes.transcript_id` is a plain column, so a
  pass outlives the requeue that deletes its transcript. **Writers:** every
  path that judges a whole transcript — `earmark eval --rejudge --write`, the
  `--backfill-*` modes with `--write`, and the in-pipeline worker — opens a
  pass as `running` (registering the judge's current recipe) **before its
  first model call**, so a killed run leaves the row as evidence, and closes it
  in ONE transaction (`db.CommitJudgePass`) together with its findings and the
  `run_metrics` eval slice: `complete` when every chunk was judged, `partial`
  when some were, `failed` when none were (a chunk counts as failed whether its
  call failed, its reply was invalid, or the run stopped before reaching it);
  `chunks_judged` includes `chunks_cached` (served from `fn_calls`);
  `findings_kept` is the number of rows the pass inserted; `dropped` counts
  every finding the judge returned that did not become a row of this pass, by
  reason — the pre-filter/floor/cap reasons ("Pre-filters") plus
  `already_recorded` (the same finding is already stored by this recipe or an
  equivalent one, below); tokens and `cost_usd` sum every call the endpoint
  reported them for (failed attempts included); latency p50/p95 are
  nearest-rank over the paid calls (cache hits excluded); `book_context_sha256`
  is the transcript's judge@v3 Book record hash (NULL for path_only). A run
  stopped by SIGINT/SIGTERM closes its in-flight passes `partial`/`failed` with
  the findings of the chunks judged so far and leaves `run_metrics` alone; an
  in-pipeline run whose embed then fails closes its pass `failed` (its findings
  were never stored). Book and `--sample` runs judge a selection of chunks,
  not a transcript, and record no pass. Rows the migration backfilled are
  `legacy` — one
  per (transcript, `recipe_id`) of `origin='judge'` findings with a live
  transcript, and one for the latest judge run of each transcript latched by
  `run_metrics.eval_finished_at` when that run left no finding: its recipe is
  resolved from `eval_model` when exactly one propose recipe's
  `model_alias`/`model_resolved` matches, and the row is added unless the
  transcript already has a pass for that recipe — so a transcript whose older
  recipe left findings and whose newest recipe found nothing has both. An
  unresolved latch gets a NULL-recipe row only when the transcript has no judge
  finding at all (it cannot be told apart from the run that left them). Legacy counters,
  tokens, cost, latency and drop counts were never recorded and are NULL.
- **`fn_call_id`** — the `fn_calls` row of the judge call that produced the
  finding (fn `judge_chunk`; for a finding served from cache, the original
  paid row, not the cache-hit row). Written by every judge path whose judge
  logs calls (all of them in `earmark eval` and the worker against the real
  database); NULL for findings from before this change.
- **`origin_transcript_id`** — the transcript the finding was proposed
  against. A `BEFORE INSERT` trigger (`transcript_findings_keep_origin`) fills
  it from `transcript_id` when NULL, and an UPDATE that changes it once set is
  refused (`restrict_violation`). A requeue's `ON DELETE SET NULL` touches only
  `transcript_id`, so the origin survives and joins to
  `transcript_archive.transcript_id` (§1.4). Findings a requeue archived before
  migration 13 keep it NULL: their transcript id was never recorded.
- **`correction_key`** — `md5(chunk_text_sha256 ‖ U+001F ‖ norm(original_text) ‖
  U+001F ‖ norm(COALESCE(suggested_correction,'')))`, generated and stored;
  NULL when `chunk_text_sha256` is. `norm` collapses every whitespace run
  (ASCII whitespace, NBSP and the other Unicode space separators) to one
  space, trims, and lower-cases under the ICU root collation (`lower(x COLLATE
  "und-x-icu")`): on a cluster initdb'd with `LC_CTYPE=C`, plain
  `lower()` folds ASCII only, so `ÉMILE` and `émile` would otherwise differ.
  Accents are **not** folded: `é` and `e` are different corrections. The
  separator keeps `('ab','c')` and `('a','bc')` apart. It does **not** include
  the recipe: two recipes proposing the same fix to the same chunk text share a
  key, which is how agreement across models (and with earlier, decided
  findings) is found. Code that needs a key reads this column; it never
  recomputes it.
- **`duplicate_of`** — see `duplicate` in §2.17.

`issue_type` is a closed vocabulary the judge prompt advertises; an unknown value
returned by the model is coerced to `other`:

| `issue_type` | Meaning |
|--------------|---------|
| `misheard_proper_noun` | a name/place/brand/title mis-recognized (e.g. "auto sebo" → "Arecibo") |
| `misheard_word` | an ordinary (non-name) word/phrase mis-recognized (e.g. "Placenes" → "place names"). A pure split/merge with the same letters ("logo graphic" → "logographic") is cosmetic since `judge@v2` and dropped |
| `repeated_text` | a word/phrase accidentally duplicated, visible in the span (e.g. "the the" → "the") |
| `number_artifact` | a number/date/unit that came out wrong (NOT numeral-vs-spelled-out style) |
| `homophone` | wrong word, right sound (e.g. "pin name" → "pen name") |
| `dropped_word` | likely omission leaving the sentence broken |
| `other` | coercion sink for an unknown model value — the prompt instructs the judge **never** to choose it |

> **Taxonomy rev 2 (2026-06).** `run_on` was removed: an audit found it over-fired
> on normal long sentences (the genuine, detectable subset — literal duplication —
> is now `repeated_text`). `misheard_word` was added so non-proper-noun
> mis-recognitions get a real category instead of `other`. A model emitting
> `run_on` (or any retired value) coerces to `other`. **Every finding now requires
> a non-empty `suggested_correction`** — the prompt mandates it and the parser
> drops findings without one (the dominant noise class was "flagged, no fix").

#### Sampling / cost

The judge is **sampled, on-demand, or in-pipeline** — never an unbounded
always-on pass: `earmark eval "<book>"` evaluates one book; `earmark eval
--sample N` judges N random chunks library-wide; and with `EVAL_IN_PIPELINE` the
embed worker evaluates each transcript's chunks before embedding (bounded by the
batch the coordinator drives). The unit of evaluation is the **chunk**. The CLI
is dry-run by default (prints what it
would record) and persists only with `--write` (alias `--yes`); the in-pipeline
path always persists.

**Decoupled mode (`EVAL_IN_PIPELINE=false`, `EVAL_GATES_EMBED=false`).** The
recommended shape when the judge is slow or remote (e.g. a hosted model behind
LiteLLM): the worker only embeds — no judge call can delay search — and judging
runs as its own pass, `earmark eval --backfill-unevaluated --write [--limit N]`,
on whatever schedule the deployment chooses (the chart's optional
`evalBackfill` CronJob, §2.7). That pass selects
every done transcript without the `eval_finished_at` latch regardless of embed
state, judges its **stored** chunk rows (so findings reference the real chunk
IDs), and latches it on success (§1.5). Without the gate the embed worker assigns
**random** chunk IDs at insert time, so a transcript that has **not been embedded
yet** is skipped and left unlatched — judging regenerated chunks would record
findings against IDs that never exist (orphans; `chunk_id` has no FK) and latch the job
for good. The next run judges it once it is embedded. (Under
`EVAL_GATES_EMBED=true` chunk IDs are deterministic UUIDv5, so a not-yet-embedded
transcript is judged on regenerated chunks, exactly like the gated eval pass.)
`eval_findings` counts the findings that run actually recorded (re-judge
duplicates of an earlier partial run are not counted twice).

**Gated mode (`EVAL_GATES_EMBED=true`).** When the gate is enabled, eval is
mandatory per-track (not optional/sampled) for any transcript to become
searchable. Cost is still bounded: the batch coordinator drives Phase B in batches
of `--batch-size` tracks per round, so the eval judge processes exactly as many
transcripts as the current batch contains. The gate does NOT change how many
tracks are evaluated per judge call — it changes WHEN (before embed, not after)
and WHAT happens if the judge is unavailable (startup fatal, not skip).

**Fail-closed matrix.**

| `EVAL_GATES_EMBED` | `EVAL_IN_PIPELINE` | Eval judge configured | Behavior |
|---|---|---|---|
| `false` (default) | `false` (default) | — | Today's behavior: eval on-demand only |
| `false` | `true` | yes | Best-effort inline eval before embed (judge nil → logged-skip) |
| `false` | `true` | no | Judge nil (warn at startup), embed proceeds normally |
| `true` | `true` | yes | Gated two-pass: eval pass → embed pass |
| `true` | `true` | no | **Fatal startup error** — gate on without a resolvable judge endpoint is a misconfiguration |
| `true` | `false` | — | **Fatal startup error** — the gate makes eval a strict prerequisite for embed, but the eval judge is only built when `EVAL_IN_PIPELINE=true`; reaching the worker with gate=true + judge=nil would stall the corpus (or risk a nil-judge deref), so startup fails closed |

The gate therefore **requires both** an eval judge endpoint **and**
`EVAL_IN_PIPELINE=true` — the two left-hand `true`-gate rows that lack either
are fatal, so a worker is never constructed with `EvalGatesEmbed=true` and a
nil judge.

**`earmark eval --backfill-unevaluated`** is the one-time migration command for
existing deployments enabling the gate, the retry path for judge runs that
failed, and the judging pass for a deployment that keeps the judge out of the
embed path (below). It selects done jobs with `eval_finished_at IS NULL`
regardless of embed state, judges them, and writes `eval_finished_at` — only
when every chunk was judged (§1.5 "Latch only on success"); a failed transcript
gets the `eval_failed_*` record and is picked up again by the next run. It is
safe over live embedded data: it only INSERTs findings and UPSERTs the eval
slice — it does NOT touch `transcript_chunks` or `transcripts`. Run with
`--write` to persist; omit for a dry-run preview. `--limit N` caps the
transcripts judged **successfully** per run — latched, or in a dry run, that
would latch (0 = all). Transcripts skipped without a judge call (empty raw text,
not embedded yet under an ungated deployment, a read error) and transcripts
whose judging failed do **not** count: neither ever leaves the selection, and
keyset order puts them first on every run, so counting them let a head of
never-latching rows use up the limit on every run and stall the backfill for
good. Counting successes guarantees progress — each run latches N more or
exhausts the selection. The selection is walked in keyset pages of 32 so memory
stays bounded, and the cursor moves past every row it visits, so no row is
selected twice within a run and the run ends at the end of the selection.
`--limit` is the progress target; **`--max-attempts N` is the spend cap**: it
counts every transcript the judge was actually called for, latched or not, and
stops the run when reached. It defaults to **3 × `--limit`** when `--limit` is
set, and is unbounded only when `--limit` is 0 too (an explicit `--max-attempts`
caps an unlimited run). Without it a judge that fails *some* chunk of every
transcript (rate limiting, a flaky endpoint) or a systematic write failure after
judging would leave every transcript unlatched and turn `--limit 25` into a paid
sweep of the whole selection. A dry run counts attempts the same way (its judge
calls cost the same). A `--limit` run also stops early, with an error, after
**5 consecutive transcripts fail on every chunk** — the fast exit for a dead
endpoint. **Exit status:** a backfill that judged at least one transcript but
latched none (`failed > 0`, `latched == 0`) exits **non-zero**, so a dead API
key or endpoint fails the scheduled Job instead of hiding behind exit 0; a run
that latched anything, or only skipped rows, exits 0. **Run
`earmark prune-chunks --yes` before any `--backfill-*`** on a corpus that may
carry orphan chunk tails (§2.17): the backfill judges stored rows, so a finding
judged against an orphan tail that a prune later deletes is anchored to a chunk
that no longer exists. After the command completes, `embedded ⟹ eval'd`
holds for the existing corpus (minus any transcripts the judge failed on, which
remain selectable).

**`earmark eval --backfill-eval-errors`** re-judges done jobs whose judging
**failed**, including legacy ones the pre-fix pipeline latched as done anyway.
A job is selected when any of these holds:

1. `run_metrics.eval_failed_at IS NOT NULL` (a failure recorded under the
   latch-only-on-success rule);
2. it is latched but `eval_skipped > 0` (the old ungated path latched partial
   runs);
3. it is latched but a per-job `pipeline_events` row with `stage='eval'` and
   `event='error'` — or `event='finish'` with a numeric `detail.skipped > 0` —
   was written at/after that job's `eval_started_at` (the old gated pass latched
   every judge failure and zeroed `eval_skipped`, so the event log is the only
   record; this is how the ~85 historical eval errors are found);
4. it is latched with `eval_resolved_model IS NULL`, its `eval_chunks` is lower
   than the number of `transcript_chunks` rows the transcript has, **and** no
   chunk was added since that run's `eval_started_at` (`eval_finished_at` when
   unset). The old CLI backfill stopped on the first client timeout and still
   latched, with `eval_skipped = 0`, the chunks judged so far, and no event. A
   NULL resolved model covers every pre-0a run plus post-0a runs whose endpoint
   reported no model (or that latched with no judge configured); post-0a runs
   latch only on full success, so they cannot have a short `eval_chunks`. The
   chunk-age guard exists because chunks added after the run — a re-embed
   (`requeue --reembed` deletes, the worker re-inserts) or a re-chunk that adds
   rows — change the count without the judge having seen them. An in-place
   stale rebuild keeps `created_at`; it keeps the count too unless the re-chunk
   yields fewer chunks, in which case the tail is pruned (§2.17) and the count
   drops — which can only hide a match, never add a re-judge. `eval_started_at`
   is host time and `created_at` is the database's `now()`, so clock skew
   matters only for chunks written within the skew of the run (a lagging host
   clock hides a match; a leading one can add a re-judge). **Known gap:** a
   legacy aborted run whose chunks were added to or replaced after it cannot be
   detected by this rule — the set it judged is gone from the count. Re-judge
   such a book explicitly (`earmark eval <book> --write`) if needed.

A finding the **same judge recipe** (or one equivalent to it, §1.9) already
recorded for the transcript (same chunk, span, issue type and correction) is
not inserted again; an identical finding from **another** recipe is inserted
— the two rows share a `correction_key`, which is how agreement between models
is recorded ("Re-judge" below). A successful re-judge writes a new
`eval_started_at`, `eval_skipped = 0`, `eval_chunks` = every chunk, and clears
the failure record, so the job leaves all four conditions. Same `--write` / dry-run / `--limit` semantics as
`--backfill-unevaluated`; the two flags are mutually exclusive.

```bash
earmark eval --backfill-eval-errors --limit 10           # preview the first 10
earmark eval --backfill-eval-errors --limit 10 --write   # re-judge them
earmark eval --backfill-eval-errors --write              # all of them
```

#### Judge calls — deadline, retries, `fn_calls`

Every judge model call, in every path (book, `--sample`, `--backfill-*`,
`--rejudge`, the in-pipeline worker):

- **Deadline.** Each attempt runs under a per-call deadline:
  `earmark eval --call-timeout` (default **180 s**, `eval.DefaultCallTimeout`;
  the worker always uses the default). It replaces the chat client's former
  fixed 120 s `http.Client` timeout — the client no longer has one; the
  deadline is on the request context.
- **Retries.** `earmark eval --retries N` (default **4**; the worker's judge
  retries nothing — a failed chunk is recorded and re-judged by a later run)
  retries an attempt that failed **transiently**: an HTTP 429 or 5xx, an
  attempt that hit its own deadline or another network timeout, a connection
  refused or reset, or a connection that closed before the reply arrived
  (`EOF` / unexpected `EOF` from the transport — a bare `EOF` is kept because
  net/http returns it when a server closes a reused keep-alive connection
  before answering; no reply exists, so nothing was billed), a DNS failure
  other than "no such host", or an HTTP/2 stream reset, GOAWAY or lost
  connection. **Never retried:** a failure reading the body of a reply that
  did arrive (`error_class` `body_read`) — the call may have been billed, and
  its usage and cost are lost with the body, so a retry would pay again
  unseen. A TLS certificate failure
  and a `url.Error` that wraps no network failure (a bad URL, an unsupported
  scheme) fail the same way every time and are not retried. The wait is the
  endpoint's `Retry-After` (delta-seconds or an HTTP date, capped at 5 min)
  when a 429/5xx sends one, else exponential backoff with equal jitter (2 s ·
  2^attempt, capped at 1 min, half fixed and half random). Never retried: a
  reply-level failure — `invalid_reply`, `empty`, `thinking_only`,
  `truncated`, `refusal` —, any other status, or anything once the caller has
  stopped.
- **`fn_calls`.** Every attempt is one `fn_calls` row with `fn =
  'judge_chunk'`, written with `db.InsertFnCall` directly (not through
  `internal/fn`, whose pinned-model rule is for System One). `prompt_version`
  / `prompt_sha256` are the judge prompt's (`judge@v2` / `judge@v3`, the hash
  of every static prompt part), `model_alias` the requested model,
  `model_resolved` the model the endpoint reported (the expected model when it
  reports none), `recipe_id` the propose recipe of the reply. Because the cache
  key does not include recipe params, **`input`** carries everything else the
  reply depends on: the model identity the key's `model_alias` (the requested
  id) does not pin — `expected_model` (the recipe's expected model),
  `model_revision` (the pin's revision) and the judge's `step_version` — so a
  revision bump or a new expected model on the same alias is a cache miss,
  never the old model's reply served as the new one's. **Deploy note:** this
  changed the input, so `judge_chunk` rows written before it never hit under
  the new key — the first `--rejudge` (or any judge run) after deploying it
  pays for every chunk once, including the chunks a run killed before the
  deploy had already paid for and a resume after the deploy would otherwise
  have served. Then `chunk_text`,
  `file_path`, `start_sec`/`end_sec`, the
  `prompt_version`, `book_context` (`source`, `sha256`, and the rendered
  `block`) and `request` — every output-affecting request field the client
  sends: `temperature`, `top_p`, `max_tokens`, `reasoning_effort`,
  `chat_template_kwargs` and the forwarded endpoint options. **`output`** is
  `{content, reported_model, kept, dropped, parse_error}`: the reply exactly as
  received, and how the judge read it at call time — the findings it kept and
  every finding it dropped with the reason (the pre-filter, floor and cap
  reasons).
- **Cache.** Before calling, the judge looks the chunk up
  (`db.LookupFnCache`, expected model = the propose recipe's): a successful row
  for the same key is **served** — no model call, no cost — and logged as its
  own `cache_hit` row (`cached_from` = the served row). A served reply is
  re-read under the serving judge's own filters (`EVAL_MIN_CONFIDENCE`,
  `EVAL_MAX_FINDINGS_PER_CHUNK`), so its findings carry the current recipe; a
  finding's `fn_call_id` is the original paid row. This is what makes a killed
  run resumable without paying twice. Rows that never serve: `invalid_reply`,
  any failure, a reply from a model other than the expected one
  (`model_fallback` — its findings are still kept, stamped with the fallback's
  recipe, as before), and `cache_slot_taken`: a successful paid reply whose
  key's cache slot another row already held when it was logged (two identical
  calls in flight) — it is still stored, with its cost, because a paid call is
  never dropped from the log; its findings point at it. Each fn_calls write is
  bounded (30 s) and survives the run's cancellation. **Fallbacks defeat the
  cache:** when the propose step has no pinned `expected_model` and the
  endpoint reports a dated snapshot id for the alias, every reply is a
  `model_fallback` and every run pays again. Runs count them
  (`RunStats.ChunksFallback`); `--rejudge` warns on the first and in its
  summary — pin `steps.propose.expected_model` (§2.18).
- **`invalid_reply`.** A reply with content that is not valid findings JSON
  fails its chunk (`ErrInvalidReply`): it is logged with `error_class =
  'invalid_reply'` and its `output` (the raw content and `parse_error`), the
  chunk counts as failed — `ChunksSkipped`, the run is not complete, nothing
  latches, a judge pass is `partial`/`failed` — and it is never retried or
  served.

#### Re-judge — `earmark eval --rejudge`

Judges, under the **current** judge recipe (the propose step's effective
model, §2.20, and prompt), every done transcript that has stored chunks and
**no `complete` `judge_passes` row under that recipe or one equivalent to it**
(§1.9 `equivalentRecipesCTE`) — partial, failed, running (killed) and legacy
passes do not count. It reads only `transcript_chunks` (per transcript,
`GetEvalChunksForTranscript`) and never the transcripts' text; the selection
is keyset-paged over transcript ids (64 per page), and at most
`--concurrency` transcripts' chunks are in memory at once, so it runs from a
local binary against the database without loading the library.

| Flag | Default | Meaning |
|---|---|---|
| `--write` (`--yes`) | off | record passes, findings and the `run_metrics` latch. **Without it the run still makes PAID model calls**: only `fn_calls` (and `recipes`, `step_runs`) are written — the replies are cached, so the `--write` run that follows serves them without paying again |
| `--expect-recipe <id>` | — | refuse to start unless the current judge recipe is `<id>` or equivalent to it — checked before any model call, pass or step run. Pin it for a long run so a restart under a changed model setting or prompt cannot silently judge under another recipe |
| `--concurrency N` | 16 | judge calls in flight, as ONE bound shared by every chunk of every transcript the run has in flight (`eval.Limiter`); also the cap on transcripts in flight |
| `--call-timeout` / `--retries` | 180 s / 4 | "Judge calls" above |
| `--limit N` | 0 = all | transcripts dispatched (skipped ones included) — not `--backfill-*`'s "latched" count |
| `--book <substr>` | — | only transcripts whose path contains it (case-insensitive) |
| `--shard i/N` | — | only transcripts with `hashtext(transcript_id) mod N = i` (folded non-negative) — `earmark decide --shard`'s partition, so N runners cover the selection disjointly |

Not combinable with `--sample`, `--seed`, `--dump`, `--max-attempts` or the
`--backfill-*` modes.

Per transcript under `--write`: the pass is opened `running`; each chunk is
served from `fn_calls` or called (and logged); then **one transaction** inserts
the findings — stamped with `judge_pass_id` and `fn_call_id`, skipping those
the same recipe (or an equivalent one) already recorded for the transcript
(recipe-scoped dedupe on chunk, span, issue type and correction, under a
transaction-scoped advisory lock per transcript) — closes the pass with its
counters, and writes the `run_metrics` eval slice: the latch when the pass is
complete, the failure record otherwise (§1.5). **Dedupe is scoped to the
recipe on purpose:** a finding identical to one from a *different* recipe is
inserted, so two models agreeing on a fix is recorded as two rows sharing a
`correction_key` (deciding them is §2.19's job).

**Concurrent runs need disjoint `--shard` values.** Two unsharded runs (or
two runs on the same shard) select the same transcripts and pay for them
twice: a `running` pass does not exclude a transcript, because a killed run
leaves one behind and its transcript must stay selectable.

Stop and resume: SIGINT/SIGTERM closes in-flight passes `partial`/`failed`
with the findings judged so far (`run_metrics` untouched) and exits non-zero;
a hard kill leaves the open passes `running`. Either way the transcript has no
complete pass and is selected again; the chunks already answered are served
from `fn_calls` (no second payment) and their findings, if already inserted,
count as `already_recorded`. **Exit status** is non-zero when the recipe check
fails, the run is stopped, a judge@v3 book record cannot be read (the run
stops: never judge path-only under a v3 recipe; that transcript's pass is
closed `failed` and its `run_metrics` is left alone, since nothing was
judged), or transcripts were attempted
and none completed. The run is recorded in `step_runs` as `eval_rejudge`
(§1.10).

```bash
earmark models                                              # the propose step's effective model
earmark eval --rejudge --limit 5                            # preview 5 transcripts (PAID, cached)
earmark eval --rejudge --write --expect-recipe <id>         # the full re-judge
earmark eval --rejudge --write --expect-recipe <id> --shard 0/2   # one of two runners
```

#### Judge prompt (`judge@v2` default; `judge@v3` opt-in)

A finding is only worth a row if the decide step can act on it: rung 0 (§2.19)
rejects a substitution whose changed words do not **sound** like the originals
(Double Metaphone), a `repeated_text` fix that is not an exact repeat removal,
a `dropped_word` fix that is not a 1–2-word insertion, and `other`; apply then
needs exact text evidence. `judge@v2` is written around that. It asks for a
misheard word or name only when (1) the correction read aloud sounds like the
original (repeats and dropped words excepted) and (2) context — the sentence,
the book/track path for names — shows what was said; it forbids grammar, tense
and word-choice fixes, smoothing insertions, case/punctuation/hyphen/spacing
edits, words↔digits number rewrites, and flagging plausible unusual words; it
asks for the minimal span (both copies of a repeat; the words around a gap) and
corrections in the transcript's style (lowercase, no punctuation). The issue
types and the response schema are unchanged from v1. It replaced v1's
repetitive don't-list at less than half the size — **1,105 → 501** cl100k
tokens, so every call costs fewer input tokens — and
`TestSystemPromptTokenBudget` fails if it grows past 520.

`judge@v3` (**opt-in**, pending the A/B below) is v2 plus the book's
catalogue record. Condition (2)
names "the book record or book/track path" as name context, and one rule says
what the record is for: *when the book record lists a name that the misheard
words sound like, prefer the record's spelling; never change a word only
because a record name exists — rule 1 still applies.* 542 cl100k tokens
(`TestSystemPromptV3TokenBudget`, budget 560). Book context is read and sent
only under v3. Selecting it:

| Route | Scope |
|---|---|
| `earmark eval … --judge-prompt v3` (or `v2`) | this run only; outranks the pin param |
| propose pin param `judge_prompt: v3` — `earmark models set propose --model <m> --param judge_prompt=v3`, or MODELS_FILE `steps.propose.params.judge_prompt` | every judge of the deployment: the in-pipeline worker, the dashboard's run-eval buttons, `--backfill-*` (the CronJob), and the startup current recipe |
| neither | `judge@v2` (`eval.DefaultJudgePrompt`) |

`judge_prompt` accepts `v2` / `v3` (or `judge@v2` / `judge@v3`); anything else
is refused when the setting is applied or MODELS_FILE is loaded. Adopt v3 by
default only after the labelled A/B passes — then flip
`eval.DefaultJudgePrompt`, which changes the live judge's recipe on deploy.

#### Book context

Under `judge@v3` (opt-in) each chunk's user message is

```
Book/track: <file_path>
<Book record block, or nothing>Span time: <start>s–<end>s

Transcript span:
<chunk text>
```

The block is rendered from the book's `book_metadata` row (`db.GetBookRecords`,
keyed by `book_dir` = `filepath.Dir(file_path)`; §1.6) **only when the record
has an ASIN** (identity resolved). A book with no row, no catalogue match, or
an identity conflict (its catalogue columns are cleared at ingest, §1.6) gets no
block — the message is then v2's byte for byte. For example:

```
Book record:
- Title: Children of Dune
- Author: Frank Herbert
- Series: Dune #3
- Narrator: Scott Brick, Simon Vance
- Names: Leto, Preacher, Sietch Tabr Ambush, Ghanima Atreides, Alia, Arrakis, Bene Gesserit, Stilgar
```

Rules (`record@v1`, `internal/eval/bookcontext.go`):

- **Budget.** The whole block — header lines included — stays within **200
  cl100k tokens**, counted with the embedded offline tokenizer. There is no
  fallback budget (it would render different bytes under the same
  `record@v1`): if the tokenizer fails, that book's context is a
  `record_error` (below). The output is deterministic.
- **Header.** Title, author, series (`Name #N`, comma-joined), narrator, each
  omitted when empty. Fields are clipped to the first rune cap of 80, 48, 32,
  20 at which the header alone fits the budget, at a word boundary (a single
  over-long word is cut), ending in `…`.
- **Names.** Up to **40**, drawn in priority order from `bias_terms` (NULL
  elements dropped), the chapter titles (in chapter order), then the
  description (HTML tags stripped, script/style dropped, entities decoded), and
  added whole while the block fits. A name is a run of capitalized words (mixed
  case, ≥ 2 letters, no digits; an elided `d'`/`l'` is allowed: `d'Artagnan`).
  Lowercase particles (`da`, `de`, `van`, `von`, `bin`, …) stay inside a run
  between two name words (`Leonardo da Vinci`); a title or a first name that is
  also a common word (`Lord`, `Sir`, `Dr`, `Will`, `May`, …) opens a run only
  when a name word follows (`Lord Leto`, `Will Treaty`). Stopwords, number
  words, all-caps words and roman numerals, and structural words (`Chapter`,
  `Part`, `Book`, `Prologue`, …) break a run and never stand alone;
  punctuation — an em or en dash included (`Leto—Ghanima` is two names) — and a
  possessive end one. A single capitalized word that starts a sentence — or
  sits in a Title Case chapter title — counts only when the same word is
  capitalized mid-sentence elsewhere in the chapters or description. Curly and
  straight apostrophes are the same (output uses `'`). Names are deduplicated
  case-insensitively; a name already visible in a header field is skipped, and
  so is one contained in another candidate (`Paul` when `Paul Atreides` is
  listed, in either order), as are a few publisher-blurb phrases ("New York
  Times").

Per transcript the judge reports its **book context**: `source` =
`asin_record` (the block was sent), `path_only`, or `record_error` (the book
has an ASIN record that could not be used), and `book_context_sha256` =
sha256 hex of the rendered block (`""` for `path_only`) — in
`RunStats.BookContexts` (keyed by transcript id; with `RunStats.PromptVersion`),
on each per-chunk `Result`, in `--dump`, and in a `--backfill-*` dry run's
per-transcript line (`judge@v3 asin_record 1a2b3c4d`; under v2 every
transcript is `path_only` and no record is read). They are not persisted
yet. The records are read once per run (book / sample: the whole chunk set;
backfill and the in-pipeline judge: per transcript), at most
`db.MaxDecideBookBatch` (256) book dirs per query, before the first judge call.
Failures never degrade to path-only (`eval.ErrBookContext`):

- **The record read fails** (or a v3 judge has no record source at all): no
  judge call is made. A book / sample run exits non-zero and a `--backfill-*`
  run stops. The in-pipeline judge — gated or not — records it as an eval
  failure, every chunk failed (`eval_failed_at`, `eval_error`, no latch): the
  job leaves the gated eval pass's selection (no retry loop), an ungated job is
  still embedded, and `--backfill-eval-errors` re-judges it later.
- **One book's record is unusable** — its stored chapters JSON does not decode
  (`db.BookRecord.DecodeError`; `GetBookRecords` never fails the batch for one
  row), or rendering failed: that book's context is `record_error` and each of
  its chunks fails with the reason, like a failed judge call, so only its
  transcripts record an eval failure; other books are judged. (The decide step
  reads the same record without its chapters — less reference text, so fewer
  applies, never more.)

There is no judge reply cache: every chunk is a fresh model call, so a reply
can never be served across a different book context. A future cache must key on
`book_context_sha256` as well as the recipe and chunk text.

**Noise filters (applied per chunk, before persistence).** Three stages trim
the judge's over-flagging, in this order:

0. **Pre-filters** (`internal/eval/prefilter.go`, propose `step_version` 2).
   Deterministic checks on the reply and the chunk text the judge saw — no
   model — dropping findings rung 0 would reject anyway, so they never become
   rows (or take a capped slot):

   | Reason | Dropped when |
   |---|---|
   | `empty_span` / `empty_correction` | no `original_text` / no `suggested_correction` (parse time) |
   | `cosmetic_only` | rung 0's own `cosmetic_only` test (parse time): the same words once case, punctuation, hyphens and **spacing** are folded, where every changed hunk reads aloud the same — so a pure split/merge and a same-reading number re-spelling ("nineteen thirty seven" → "1937") are dropped too. Before step 2 spaces were kept, so a split/merge survived as a row rung 0 then rejected |
   | `unsupported_issue_type` | issue type `other` (an unknown value coerced) |
   | `anchor_missing` | `patch.Locate` cannot place `original_text` in the chunk (absent, or repeated with no anchor saying which copy) |
   | `not_word_bounded` | the located span starts or ends between two letters/digits |
   | `not_substitution` | a `misheard_*`/`homophone`/`number_artifact` fix with a changed hunk that only inserts or only deletes words ("said dogs" → "he said the dogs") |
   | `window_too_long` | a changed hunk exceeds 8 words (not `number_artifact`) or 80 runes on either side, or a side exceeds 256 words |
   | `bad_insertion` | a `dropped_word` fix that is not the original plus 1–2 words |
   | `not_a_removal` | a `repeated_text` fix that is not the original minus some words |

   A "hunk" is a maximal changed region of a word edit-distance alignment —
   the same tokenizer (a numeral such as "1,500" is one token) and alignment,
   copied with its tie-breaks, that rung0@v2 checks a substitution by — so two
   small mishearings far apart in one span are two short hunks, never one long
   first-to-last window. Every filter rejects a subset of what rung0@v2
   rejects, with no exception: nothing rung 0 could pass is lost.
   `TestPrefilterNeverStricter` runs rung 0's own passing test vectors through
   them, including the sound-alike year rewrite rung 0 passes ("nineteen
   thirty seven" → "1938"), which the prompt forbids but only the model can
   catch. The checks with a phonetic step in rung 0 (`not_soundalike`,
   `letter_swap`, `inflection_only`) and the summed `too_many_changes` are not
   pre-filtered. Against the single-window rung0@v1 the per-hunk
   `not_substitution` can also drop an insertion relabelled as a substitution
   that v1 would have scored. The thresholds are copies of rung 0's
   (`MaxSubstitutionTokens`, `MaxSubstitutionRunes`, `MaxInsertedTokens`,
   `MaxDiffTokens`); `internal/eval` never imports `internal/decide`.
1. **Confidence floor.** Findings below `EVAL_MIN_CONFIDENCE` (default **0.6**,
   `<= 0` disables) are dropped. A ground-truth audit found high-confidence
   findings were ~100% real while the low tail was mostly noise, so the floor
   trades a little recall for precision.
2. **Per-chunk cap.** The survivors are capped at `EVAL_MAX_FINDINGS_PER_CHUNK`
   (default **12**, `<= 0` disables) — when a chunk exceeds the cap the
   **highest-confidence** findings are kept and the remainder dropped (logged at
   DEBUG). The cap counts rows, and a name misheard several times in one chunk
   is one row per occurrence: each finding anchors to a single occurrence
   (`anchor_occurrence`, §2.17), so repeats are never collapsed. A repeat
   group larger than the cap is cut like any other overflow — the cut rows are
   counted as `over_cap` and those occurrences stay unpatched. The default
   was 5 until a 150-chunk bake-off showed a 96%-precision judge losing 16
   findings to `over_cap`, 13 of them good name fixes; with the pre-filters and
   floor running first, the cap is now only a bound on a runaway reply. The cap
   is a recipe param (`max_findings_per_chunk`), so changing it — default or
   env — is a new `propose` recipe without a `step_version` bump (§1.9). The
   judge prompt states no count, so it needs no prompt-version bump either.

All are per-chunk and applied before persistence, so they bound noise without
affecting how many chunks are evaluated. Every dropped finding is reported with
its reason (`below_min_confidence`, `over_cap` for these two): the run report's
"Dropped before recording" line, `--dump`, and
`earmark_judge_dropped_findings_total{reason}` (§2.16).

#### Measuring a prompt change

Prompt changes are compared on the **same chunks**, in a dry run (paid calls;
nothing written but the `fn_calls` log of each call, "Judge calls"):

```bash
earmark eval --sample 200 --seed q4 --dump /tmp/judge-v2.jsonl
```

`--seed` (needs `--sample`) orders the library by `md5(seed || ':' || chunk
id)` — the order `earmark scan --seed` uses — so the same seed over the same
library picks the same chunks in any build. `--dump <path>` (`-` = stdout, the
report then goes to stderr; refused with `--write` and with `--backfill-*`)
writes one JSON line per judged chunk: `chunk_id`, `transcript_id`,
`file_path`, `chunk_index`, `text_chars`, `prompt_version`, `prompt_sha256`,
`step_version`, `book_context_source` (`asin_record` / `path_only` /
`record_error`),
`book_context_sha256` (omitted for `path_only`; the block itself is not dumped),
`model`, `resolved_model`, `prompt_tokens` /
`completion_tokens` (the response `usage`; `null` when unreported), `cost_usd`
(LiteLLM's `x-litellm-response-cost` header; `null` when absent), `latency_ms`,
`cached` (the reply was served from `fn_calls` — an identical earlier request
under the same prompt, model and request params: no call, no cost) and
`fn_call_id`, `error` (a skipped chunk, ≤300 runes), `findings` and `dropped` (each
`original`, `correction`, `issue_type`, `confidence`; dropped ones with their
`reason`). Kept plus dropped is everything the judge returned, so two dumps
join on `chunk_id` and the old build's raw output can be re-filtered offline.

A/B of the judge prompt on one build (same chunks; diff the two dumps on
`chunk_id`) — the evidence `judge@v3` needs before it becomes the default:

```bash
earmark eval --seed q4 --sample 300 --dump /tmp/v2.jsonl --judge-prompt v2
earmark eval --seed q4 --sample 300 --dump /tmp/v3.jsonl --judge-prompt v3
```

**Clearing.** Findings only accumulate (re-running eval appends); the `/findings`
dashboard page exposes a token-gated **clear findings** button (and the
`POST /actions/findings-clear` action, §2.12). A clear **archives, it does not
delete** (`db.ClearFindings`): in one transaction it sets `earmark.actor =
<caller's actor>'` (`ClearFindings(ctx, dir, actor)`; the dashboard passes
`mcp:dashboard`) and `earmark.reason = 'cleared'`, then — in one statement,
findings locked in id order before any chunk — moves every finding in scope
that is not already `superseded` to `superseded` (the transaction waits at
most 5 s for any lock, `SET LOCAL lock_timeout`), stamping `superseded_at`
(and clearing an `unanchorable_reason`). Each move is a `transition` in
`finding_events`, so decisions and their history survive. The book scope is
`file_path LIKE likePrefix(dir) || '/%' ESCAPE '\' OR file_path = dir`: a `_`
or `%` in a directory name is a literal, so clearing `Book_1` never reaches
`BookX1`.
Unlike a requeue's archive, a cleared finding keeps its `transcript_id` — the
transcript still exists — so every reader of live findings filters on
`patch_state <> 'superseded'`, not on `transcript_id`: the eval dedupe keys
(`GetFindingKeys`) ignore superseded rows, so re-running eval after a clear
proposes them again. A cleared `accepted`/`applied` finding leaves the
overlay, so the same statement flags its chunk `embedding_stale` (addressed
like an accept) and the next rebuild drops the correction from the served
and embedded text — they match the audit. A rebuild that read the overlay
before the clear cannot clear that flag afterwards: `ClearEmbeddingStale`
keeps any chunk flagged whose replayed correction has left the overlay (§2.17
"The watermark"). After the commit the chunks are flagged once more, as
`earmark decide revert` does — defence in depth for a rebuild still running an
older build during a rollout; it runs detached from the request's
cancellation with a 10 s timeout, and a failure is logged at Error (the clear
stands). Beyond `transcript_findings` (and
`finding_events`, by trigger) the clear writes only that flag — never the
transcript tables or chunk text — so the read-only-transcripts contract
holds.

#### Labels and scorecards

Migration 14 (design: `docs/design/audit-lineage.md` "Model quality over
time"). How well each model has done for us, over time, is a query — not a
spreadsheet kept beside the bake-off.

**`finding_labels`** — append-only quality labels on proposed fixes:

| Column | Meaning |
|---|---|
| `label` | `good` · `junk` · `partial` (right target, still wrong — **counts against** precision, as the bake-off scored it) · `unsure` (excluded) |
| `labeler` | who: `kind:name` — `human:justin`, `opus:bakeoff-2026-10`. `human:` labelers outrank every other labeler |
| `label_set` | the import it came from (`bakeoff-2026-10-qw2`, …) |
| `reason` | free text (≤ 2000) |
| `chunk_id`, `chunk_text_sha256`, `original`, `correction` | the fix and the chunk **revision** it is about |
| `correction_key` | generated: `finding_correction_key(chunk_text_sha256, original, correction)` — the §2.15 "Lineage" expression verbatim, so a label joins every finding of every recipe that proposed that fix to that chunk text, before or after the label. NULL for a legacy finding with no chunk hash |
| `finding_id` | the finding it was resolved through, if any (plain column, no FK); the target of a keyless label |
| `target` | generated: `correction_key`, else `'finding:' ‖ finding_id` |
| `issue_type` | as the source stated it (informational; scorecards use the finding's) |
| `resolved_by` | `finding` · `hash` · `chunk` (below) |
| `source_ref` | the item's id in its source file (`J003`, `Q120`, …) |
| `labelled_at` | when the label was made (the source's date; default the import time) |

UPDATE, DELETE and TRUNCATE are refused (`restrict_violation`); a change of
mind is a newer row. `DEBUG_DB_RESET` drops the table; migration 14's Down
refuses while it has rows unless the session sets
`earmark.allow_data_loss = 'on'` (as 13's Down does for
`transcript_archive`). `finding_id`/`chunk_id` carry no foreign key: chunks
are a disposable projection, and a label outlives what it was resolved
through.

**`finding_label_current`** — the label in force per finding. A label
applies to a finding when its `correction_key` is the finding's current key,
**or a key the finding had before a re-anchor moved it** (the
`reanchor_moved` / `reanchor_placed` transitions keep the old hash, §2.17),
or it was resolved through that finding (`finding_id` — so a legacy
finding's pinned label survives its first anchoring). `human:` labelers
first, then the latest `labelled_at`, then the latest row.

**`earmark labels import --set <name> --labeler <kind:name> [flags] <file>`**
appends a file's labels in one transaction. Each item names a finding
(`finding_id`) or a fix (`chunk_id` + `original` + `correction`, optionally
`chunk_text_sha256`, optionally `context`). Resolution never guesses:

| `resolved_by` | When |
|---|---|
| `finding` | `finding_id` names a finding whose texts match the item's (normalised: Unicode lower case, whitespace runs collapsed) — its recorded hash is used; or the item names no hash and findings proposing the same fix on the chunk recorded the chunk's **current** revision (and the item's context, if any, is in it) |
| `hash` | `chunk_text_sha256` is the current chunk's (whose text must contain the span and context) or one any finding — live or archived — recorded for that chunk |
| `chunk` | only with `--match-current-chunk`: no finding proposed the fix and no hash is given, and the current chunk text contains the span (and context) |

Unresolved, reported with the reason and never stored: `invalid`,
`finding_not_found`, `finding_text_mismatch`, `hash_mismatch`, `no_target`,
`chunk_not_found`, `chunk_changed` (the findings proposing the fix saw
another revision than the chunk's current text — the chunk was re-chunked
since), `unknown_revision`, `no_recorded_revision` (no finding proposed the
fix and `--match-current-chunk` is off), `span_not_in_chunk`,
`context_not_in_chunk`, `conflicting_labels` (items of one file give one fix
different labels or reasons — all of them are refused).

Idempotency: under a per-(set, labeler) advisory lock, an item is skipped
when the latest stored row of its (set, labeler, `target`) has the same
label and reason, or it repeats an earlier item of the same file. So
re-importing a file inserts nothing, while a change of mind — including a
revert, good → junk → good — inserts a row each time (and, with a later
`labelled_at`, is in force). `--dry-run` resolves in a read-only
transaction; `--parse-only` never connects. `--json` prints the report.
Formats (`--format`, default by extension):

- `jsonl` — canonical, one object per line, unknown fields refused:
  `{"id", "finding_id", "chunk_id", "chunk_text_sha256", "original",
  "correction", "issue_type", "context", "label", "reason", "labelled_at"}`;
  `label` is `good|junk|partial|unsure` or `G|B|P|U`; `labelled_at` RFC 3339
  or `YYYY-MM-DD`.
- `bakeoff` — the October 2026 bake-off dumps: a `.json` file or the
  ```` ```json ```` appendix blocks of a `verdict*.md` (every array of objects
  carrying `label`, at any depth, `legend` skipped; `id|bid`,
  `chunk_id|chunk`, `original|orig`, `correction|replacement|corr`;
  `issue_type` a string or a per-arm map, kept only when the arms agree). The
  report's `Date:` is the default `labelled_at`.
- `bakeoff-key` — `judge_items_key.json` with `--labels jlabels.py` (the
  `"J000":("B","reason"),` dict) or a JSON object `{"J000": ["B", "reason"]}`
  (a file starting with `{` must be valid JSON).

`--labelled-at` overrides the file's date for items without their own.

**`recipe_scorecard`** — one row per propose recipe that left a finding or
a judge pass, plus one NULL-recipe row for unattributed legacy findings.
`judge_passes` columns mean what their writer records (§2.15 "Lineage"):
`chunks_judged` includes `chunks_cached` and excludes `chunks_failed`;
`findings_kept` is the rows the pass inserted; `dropped` counts the rest by
reason (only numeric values are summed). Columns: pass counts by status,
transcripts judged (`complete` or `legacy` passes), chunks judged / cached /
failed and the cached share (cached ÷ judged), findings (all, and not
superseded), findings per 1k chunks judged (`findings_kept` +
`dropped.already_recorded`, ÷ `chunks_judged`), `issue_mix` and `state_mix`
(jsonb), `drops`, `parse_failures` (`fn_calls` `judge_chunk` rows with
`error_class = 'invalid_reply'`; the judge logs every attempt there, §2.15
"Judge calls" — a cache hit is its own row with `cache_hit`, no cost and
`cached_from`, and a fallback model's answer is stored under that model's
recipe with `error_class = 'model_fallback'`, so neither counts as an
answered call of this recipe), `decisions` (jsonb: per decide recipe, the
outcome of **that recipe's latest live — unrevoked — decision** on each of
the recipe's findings, with `outcome:reason` counts), `applied_ever` /
`reverted` / `revert_rate` (from `finding_events` transitions to `applied` /
`reverted`), `correction_keys`, `comparable_keys`, `agreed_keys`,
`agreement_rate` = agreed ÷ comparable: a fix is **comparable** when its
transcript was also judged by a recipe of **another configuration** (not
equivalent, §1.9) — a judge pass or a finding of its own there — and
**agreed** when such a configuration proposed the same key (unattributed
findings never count as a partner), labelled good / junk / partial / unsure
counts over the recipe's distinct labelled fixes (the label in force on the
fix's first finding), the same for its `misheard_proper_noun` findings
(`proper_noun_*`) — counts only: precision, good ÷ (good + junk + partial),
is computed by the reader (`db.LabelTally`, `earmark models report`), cost, cost per chunk judged, latency
p50/p95 (`fn_calls` answered calls when the judge logged calls, else
`judge_passes` p50/p95 weighted by chunks; `latency_source` says which),
and first/last activity (last: the latest finding, judge pass, judge call
or `finding_events` row on its findings). A recipe with no recorded
(non-`legacy`) pass and no logged judge call is `legacy = true`: its chunk
counts, cost, latency, drops and parse failures were never recorded and are
NULL — `earmark models report` prints `n/a (legacy)`, never 0. A recipe with
both recorded and legacy passes is `mixed = true`: those columns cover its
recorded passes only, and the report marks them `*`.

**`decide_scorecard`** — one row per decide recipe with a decision or an
`fn_calls` row: decisions, revoked and the revoke rate, findings decided,
the live outcome counts, `outcome_evidence` (outcome → evidence → count, per
live decision), `reasons`, `label_outcomes` (outcome → label counts) and
`label_calibration` **per distinct labelled fix** (correction key, else the
finding; `duplicate` findings excluded; the live decision on the fix's first
finding), `human_calibration` (five p buckets of 0.2, the top one closed at
1; a finding `decided_by` `mcp:…` in `accepted`/`applied` is an accept, in
`rejected`/`reverted` a reject), `human_decided` / `human_agree` (live
applies a human accepted plus live rejects a human rejected),
`prev_recipe_id` / `flips` / `flip_rate` against the previous decide recipe
(the latest non-equivalent one to start deciding before this one; each
recipe's latest decision per finding, revoked or not), and from the
recipe's `fn_calls` rows (dry runs included): answered calls (not cached,
no error), cached, errors, `cost_usd` (every non-cached call, failed
attempts included), `cost_per_call_usd` (the answered calls' cost ÷ their
number), latency p50/p95 over the answered calls; last activity is the
latest decision or call.

Readers query the views with **JIT off** (`SET LOCAL jit = off` in a
read-only transaction): their CTE row estimates push the planner's cost
over `jit_above_cost`, and LLVM compilation then dominates. Measured on a
synthetic dataset of the live scale (33k findings, 4.3k transcripts, 67k
finding events, 135k `fn_calls`, 15.6k judge passes, 1.5k labels; local
Postgres 16): see `docs/design/audit-lineage.md` "Cost".

**`earmark models report [--since <date>] [--step propose|decide] [--json]`**
prints both scorecards — a summary table and one block per recipe, oldest
first; `--since` keeps recipes whose last activity (as defined above) is at
or after the date; `--json` is the rows as the views return them (precision
and calibration rates filled in).

#### Dashboard surfaces (read-only)

The `/findings` page and the per-book Book section both render the **individual
finding rows** (the triage worklist: confidence, issue type, `original →
suggested correction`, and where), not just the per-book roll-up counts — sorted
by confidence DESC. Rows link to the **book** they belong to (`/book?dir=…`); the
deeper track-segment jump is deferred. The Book page's per-book section also
exposes the scoped clear (`POST /actions/findings-clear?dir=…`, token-gated,
re-renders the Book fragment). All of this is read-only/advisory surfacing — no
new route, env var, or column; informational only. The rollups, worklists and
the library's per-book findings count all **exclude `superseded`** findings
(archived by a requeue, §1.4, or a clear), so a re-judged book is not counted
twice, and **`duplicate`** findings (§2.17), whose representative is already
counted; they stay readable through `list_transcript_corrections
state=superseded` / `state=duplicate`. `stale_work`'s propose arm skips both
for the same reason.

#### Two payoffs

1. **Quality observability** — error counts/types and a confidence spread per
   book, on the read-only `/findings` dashboard page.
2. **Backend eval harness** — `transcription_run_id` attributes each finding to
   the ASR run (hence backend) that produced the transcript, so running the same
   judge over Parakeet vs Whisper vs Granite output yields a comparative quality
   metric; `confidence` is the scoring signal. This is the measurement the
   deferred multi-backend A/B needs.

The judge has false positives and misses; because findings are advisory-only
that is harmless. Track judge precision over time by spot-checking high-confidence
findings.

---

### 2.16 Prometheus metrics

Both Go pods expose a Prometheus `/metrics` endpoint (the mcp pod mounts it on
its existing `:8081` mux; the ingest pod on its `INGEST_HTTP_ADDR` listener,
§2.4). The surface is **gauges/counters only — NO per-job series** (high-
cardinality per-job history belongs in Postgres/Grafana, not Prometheus). These
metric **names are load-bearing** — the deployment's alert rules, dashboards,
and scrape config depend on them verbatim; do not rename without updating
those consumers.

The current-state gauges are produced by a scrape-time collector that reads the
DB on each scrape (always fresh, no refresh goroutine). The counters and the
histogram are incremented at the Go-emitted pipeline event sites.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `earmark_jobs` | gauge | `status` (`pending`/`claimed`/`done`/`failed`) | Current `transcription_jobs` count by status. |
| `earmark_embed_backlog` | gauge | — | Completed transcripts with no chunks yet (the embed worker's needs-embedding set). |
| `earmark_eval_coverage_ratio` | gauge | — | Done jobs judged (`run_metrics.eval_finished_at` non-NULL) ÷ done jobs; `0` when no done jobs. |
| `earmark_runner_last_heartbeat_seconds` | gauge | — | Seconds since the runner's last **claim-activity**. The runner only stamps a heartbeat while a job is claimed (no idle heartbeat, §1.7), so this is NOT idle liveness and CANNOT distinguish "idle, queue empty" from "down". **Omitted entirely when there is no claim/completion history** (so an alert can't misread a multi-day age). It also grows while work is pending if the runner is deliberately gated (`paused`, `run_limit=0`, batch analyze phase), so it is not a liveness signal even with a non-empty queue — alert on `earmark_runner_alive_seconds` for that (§1.7). |
| `earmark_runner_alive_seconds` | gauge | — | Seconds since the runner's last **liveness** heartbeat (`runner_control.runner_heartbeat_at`), stamped **every** poll cycle — working, idle, or paused. Unlike `earmark_runner_last_heartbeat_seconds` this stays fresh on a drained queue, so it distinguishes "idle, queue empty" (small value) from "runner down" (large/growing value). **Omitted until the runner has stamped at least once.** |
| `earmark_runner_available` | gauge | — | `1` when the GPU host is free for transcription (gpu-arbiter not gaming), `0` when gaming/evicting. Omitted until a `runner_availability` event has been observed. |
| `earmark_stage_duration_seconds` | histogram | `stage` | Per-stage processing duration, observed at Go-emitted finish events (`embed`, `eval`). |
| `earmark_jobs_completed_total` | counter | — | Go-observable embed-stage completions (best-effort — the **runner** owns the job `done` transition, so this counts the worker's embed finishes, not the runner's mark-done). |
| `earmark_jobs_failed_total` | counter | — | Go-observable job failures (the stale-claim attempt-cap path). Best-effort — runner-side failures are not counted here; `earmark_jobs{status="failed"}` is the authoritative current failed count. |
| `earmark_eta_work_seconds` | gauge | — | Empirical busy-time ETA for the remaining chunks (§4). Omitted when there is no remaining work / no rate history. |
| `earmark_asr_api_requests_total` | counter | `route`, `code` | ASR runner API requests (§2.12.3) by registered route pattern (e.g. `/api/v1/asr/jobs/{id}/complete`, never the raw path) and HTTP status code, auth failures (`401`/`503`) included. A rising `code="409"` on `…/complete` or `…/heartbeat` is a runner losing claims; `code="503"` on `…/arbiter/resume` is a busy control row. |
| `earmark_eta_calendar_seconds` | gauge | — | Empirical calendar ETA (work ÷ runner-availability fraction, §4). Omitted when availability history is absent. |

Standard `go_*` and `process_*` collectors are also registered for baseline
observability. Both pods also serve `/healthz` (liveness, always-200).

#### OpenTelemetry (metrics, traces, logs)

Both Go pods (and `earmark eval`) run the OpenTelemetry SDK (`internal/telemetry`):
one MeterProvider whose instruments are read by **both** a Prometheus pull
exporter — served on the same `/metrics`, next to the metrics above, whose names
are unchanged — and, when an OTLP endpoint is configured, an OTLP push exporter.
The push also carries the client_golang metrics above (bridged, same names), so a
push-only backend sees the whole surface. Traces go out over OTLP only. A
setup error is logged and never stops a process. `earmark monitor` (after its
graceful stop) and `earmark mcp` (on SIGTERM/SIGINT) flush and shut the
providers down, bounded at 10 s / 5 s; `earmark eval` flushes when it
finishes, but installs no signal handler, so an interrupted run drops its
buffered spans. An in-flight `earmark_stale_items` count is cancelled first
and never holds shutdown past that bound.

Configuration is **only** the standard OpenTelemetry environment (§2.4) —
nothing about any collector is hard-coded:

| Variable | Effect |
|---|---|
| `OTEL_SDK_DISABLED=true` | Everything off: no OTel series on `/metrics`, no spans. The metrics above are unaffected. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_{TRACES,METRICS}_ENDPOINT`) | Turns OTLP on. **Unset → no OTLP at all** (no SDK default endpoint), nothing dials. |
| `OTEL_EXPORTER_OTLP_PROTOCOL` (or per signal) | `http/protobuf` only — the spec default and the one exporter earmark ships. Use the collector's OTLP/HTTP port (Alloy `:4318`, not the gRPC `:4317`). Any other value turns that signal's OTLP export off with a warning. |
| `OTEL_METRICS_EXPORTER` | Comma list of `prometheus`, `otlp`, `none`. Default `prometheus,otlp` (otlp only with an endpoint). |
| `OTEL_TRACES_EXPORTER` | `otlp` (default, only with an endpoint) or `none`. |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | Resource; `service.name` defaults to `earmark`, `service.version` to the build. |

The exporters read the rest of the standard set themselves
(`OTEL_EXPORTER_OTLP_HEADERS`, `_INSECURE`, `_TIMEOUT`,
`OTEL_METRIC_EXPORT_INTERVAL`, `OTEL_BSP_*`).

In the Helm chart these are set per workload (e.g. a distinct `OTEL_SERVICE_NAME`)
through `mcp.extraEnv`, `ingest.extraEnv` and `evalBackfill.extraEnv` (§2.7).

> **Do not ingest metrics twice.** If the same Prometheus both scrapes
> `/metrics` (PodMonitor) and receives the OTLP metric push, every series
> arrives twice under different `job` labels. Pick one per deployment — e.g.
> keep the scrape and set `OTEL_METRICS_EXPORTER=prometheus` while traces go
> over OTLP.

The Prometheus exporter emits no `target_info` and no `otel_scope_*` labels:
the series below are the whole addition to `/metrics`.

OpenTelemetry instruments (Prometheus names; the cardinality rule holds —
labels are only step, recipe, model, fn, outcome, the step-run `mode`, the
judge's bounded drop `reason` and the three-value quality scope (`library` · `asin_matched` ·
`unmatched`); book, ASIN and chunk ids go on spans and logs, never labels):

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `earmark_build_info` | gauge = 1 | `version`, `commit` | The running build. |
| `earmark_recipe_info` | gauge = 1 | `step`, `recipe`, `model`, `revision`, `prompt_version` | One per step in `current_recipes` (§1.9), loaded by the ingest pod at startup after it registers them. |
| `earmark_stale_items` | gauge | `step` | Rows of the `stale_work` view per step that has a current recipe (0 included). Ingest pod; refreshed every 5 min (one aggregate per step, ~15 ms at 39k chunks + 34k findings). |
| `earmark_decisions` | gauge | `outcome` (`apply` · `hold` · `reject` · `duplicate`), `issue_type`, `evidence` (`asin_verbatim` · `exact_repeat` · `none`), `recipe` (full decide recipe id) | Findings counted by their **latest unrevoked** decide-recipe `decision` event (§2.17 "Version history", §2.19); findings a requeue superseded excluded. Ingest pod; one aggregate over `finding_events`, refreshed every 5 min. No series until a decision is written. |
| `earmark_quality_index` | gauge | `scope` (`library` · `asin_matched` · `unmatched`), `recipe` | Mean chunk-scan quality per scan recipe, normalized to 0..1, boilerplate (`p_boilerplate > 0.5`) excluded, over chunks whose current text was scanned (§1.9 "Chunk scan"). Ingest pod; refreshed every 5 min. No series until a scan has written rows. |
| `earmark_step_run_active` | gauge | `step` (`decide` · `decide_revert` · `scan` · `eval_sample` · `eval_book` · `eval_backfill` · `eval_rejudge`), `mode` (`dry_run` · `write`) | Step runs (§1.10) open with a live heartbeat (≤ 2 min old); a stale run is not counted. Ingest pod; read from `step_runs` every 15 s. No series while nothing runs. |
| `earmark_step_run_progress_ratio` | gauge | `step` | `done / total` (0..1) of the step's newest live run that knows its total. No series without one. Ingest pod, every 15 s. |
| `earmark_step_run_items_total` | counter | `step`, `outcome` (the run counters of §1.10: `apply`, `hold`, `reject`, `reanchor`, `cached`, `errors`, `scanned`, `written`, `evaluated`, `latched`, …) | Every counter summed over every recorded run in `step_runs` (an observable counter read from the table, so it survives pod restarts). Ingest pod, every 15 s. **No run id is ever a label.** The `outcome` values are not one unit: for `step="decide"`, `outcome="duplicate"` counts findings of the run's own work list classified duplicate (part of `done`) and `outcome="duplicates"` the rows `--yes` wrote as duplicates, group members outside the page included (not part of `done`) — summing them double-counts, as does adding `cached`, `errors` or `conflict_asks` to the decision outcomes (§1.10). |
| `earmark_judge_dropped_findings_total` | counter | `reason` (`empty_span` · `empty_correction` · `cosmetic_only` · `unsupported_issue_type` · `anchor_missing` · `not_word_bounded` · `not_substitution` · `window_too_long` · `bad_insertion` · `not_a_removal` · `below_min_confidence` · `over_cap`) | Findings the judge returned that were dropped before recording (§2.15 "Noise filters"). A rise in one reason after a prompt or model change is the regression signal. |
| `earmark_model_calls_total` | counter | `fn` (`judge`, or a pure function's name), `model` (requested), `outcome` (`ok` · `error` · `fallback` · `cached`) | Every judge call and every pure-function call (§1.9 `fn_calls`). `fallback` = answered by a model other than the registry's `expected_model` (§2.18), compared without a router's route prefix (`anthropic/claude-…` = `claude-…`). `cached` = a pure-function call served from `fn_calls`, no model request made. |

**Traces.** Each judge call is one `chat <model>` client span following the
OpenTelemetry GenAI semantic conventions, **pinned to semconv v1.40.0** (they
are still "development"; earmark's own `earmark.*` attributes are
authoritative): `gen_ai.operation.name=chat`, `gen_ai.provider.name` (the
LiteLLM route prefix of the model id, e.g. `anthropic`, else
`openai_compatible`), `gen_ai.request.model`, `gen_ai.request.temperature`
(only when the request sends one, §2.15),
`gen_ai.response.model` (the resolved model), `gen_ai.usage.input_tokens` /
`output_tokens` (from the response `usage`), `server.address` / `server.port`,
on failure an error status whose description and `error.type` are a bounded
class only — the HTTP status code (`422`), `timeout`, `canceled`, an
unusable-reply class (`thinking_only`, `empty`, `truncated`, `refusal`; §2.15
"Fail-closed replies") or `_OTHER` — never the error text, because an upstream error
body can echo the request (no exception event is recorded; the full error
still reaches the caller's logs), and `earmark.step`, `earmark.fn`,
`earmark.recipe_id` (the recipe that stamped its findings), `earmark.transcript_id`,
`earmark.chunk_id`. Prompt and completion content are **never** recorded.

**Pure-function spans.** Each `internal/fn` call — served from cache or
not — is one `systemone <model>` client span: `gen_ai.operation.name=systemone`
(custom; semconv has no decision operation), `gen_ai.provider.name=typesafe`,
`gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.usage.input_tokens` /
`output_tokens` (when a request was made), `earmark.fn`, `earmark.step`,
`earmark.recipe_id`, `earmark.cache_hit`, and on failure the same bounded
`error.type` / status rule as the judge. The state text, the questions and the
answers are **never** recorded on spans, metrics or logs — only in the
`fn_calls` row.

**Logs.** With `LOG_FORMAT=json`, a record logged with a context inside a span
carries `trace_id` and `span_id`. In MCP stdio mode every log line goes to
stderr (stdout carries JSON-RPC).

### 2.17 Reviewable Patches (decision-gated apply)

> Added 2026-08-18. This section is the counterpart to §2.15: it defines how a
> finding stops being a note and becomes an edit. §2.15's read-only guarantee is
> unchanged — everything here happens in `internal/patch`, never in
> `internal/eval`.
>
> **Amended 2026-10 (migration 8).** The gate was "a human decision"; it is now
> "an explicit, recorded decision" by a human **or** a registered decide
> recipe — see "Automated decisions" and "Version history" below.

A finding is a **proposed patch**. The judge proposes; a decider disposes. No
transcript text changes without an **explicit, recorded decision on a specific
finding**, made by a human (`mcp:`/dashboard attribution) or by a registered
decide recipe (`decided_by='jev:<recipe_id>'`, recorded in `finding_events`).
`proposed → applied` remains illegal: `applied` is reached only by a rebuild
replaying an `accepted` finding.

#### Lifecycle

`transcript_findings.patch_state` holds the state. Legal transitions are
centralised in `patch.CanTransition` so the DB layer and the UI cannot disagree:

```
proposed ──accept──> accepted ──apply──> applied ──revert──> reverted
    │                    │                   │                   │
    └──reject──> rejected┘                   │                   └──> proposed
    │               │                        │
    │               └──> proposed            └──> stale
    │
    ├──reanchor──> unanchorable ──reanchor──> proposed
    │
    └──group────> duplicate ──undo──> proposed

(any state) ──requeue / clear──> superseded    (terminal)
```

- **proposed** — the judge's output. Existing rows migrate here by default.
- **accepted** — a human approved it; in the overlay, not yet reflected in the
  projection (the chunk is flagged `embedding_stale`).
- **applied** — the correction is reflected in the current projection. Both
  `accepted` and `applied` replay on every rebuild — see "Applying" below.
- **rejected** — a human declined it. May return to `proposed` for reconsideration.
- **reverted** — an applied correction was withdrawn; the next rebuild simply
  stops replaying it.
- **stale** — the correction can no longer be replayed (the chunk changed, or
  its anchor no longer resolves), so it describes text that no longer exists.
  **Terminal**: re-run the judge rather than resurrecting it. Stale findings stay
  visible; they are never deleted.
- **unanchorable** — `earmark reanchor` could not place the finding's span in
  the transcript's current chunks: it is in none of them (`anchor_not_found`)
  or in more than one candidate place (`anchor_ambiguous`), recorded in
  `unanchorable_reason`. **Not terminal**, unlike `stale`: a later re-anchor
  (after another re-chunk) that places the span returns it to `proposed`. It is
  never in the overlay, and its only legal moves are back to `proposed` (a
  re-anchor placed it) or to `superseded` (a requeue replaced its transcript) —
  it can never be accepted or applied. Both re-anchor moves belong to the
  re-anchor pass, not to a reviewer: `patch.IsMachineTransition` marks them, and
  the review tool (`decide_transcript_correction`) offers no action on an
  unanchorable finding.
- **duplicate** — the finding proposes the same correction as another finding,
  named by `duplicate_of` (migration 13); typically the same `correction_key`
  from another recipe. It is an agreement, not a rejection: the representative
  carries the decision, and the duplicate is **never in the overlay** and never
  replayed. Its only moves are back to `proposed` (the grouping was undone —
  the same UPDATE must clear `duplicate_of`) or to `superseded`. Both moves into
  and out of it are machine moves (`patch.IsMachineTransition`): no review
  action applies to a duplicate. The database requires `duplicate_of IS NULL OR
  patch_state IN ('duplicate', 'superseded')` — an archived duplicate keeps
  which finding it agreed with. The decide step (§2.19 "Agreeing and
  conflicting findings", step_version 3) is the writer: it groups the
  findings of a chunk that resolve to the same span with the same
  `correction_key`, decides one representative, and records the others as
  duplicates of it (a `duplicate` decision, `decided_by` `jev:<recipe_id>`).
  Duplicates follow their representative on `earmark decide revert`: rejected
  with it when the undo takes it out of the overlay, back to `proposed` when
  the undo returns it there. A reviewer's move of a representative does not
  cascade.
- **superseded** — the finding's transcript was replaced by an operator requeue
  (§1.4), or an operator cleared it (§2.15 "Clearing"). Set by requeue or clear
  only, from **any** other state — human decisions, `unanchorable` and
  `duplicate` included — stamped `superseded_at` (an `unanchorable` finding's
  `unanchorable_reason` is cleared: the schema allows it only on
  `unanchorable` rows). A requeue does it in the same transaction as the
  transcript delete, after which `transcript_id` is NULL; a clear keeps
  `transcript_id`. `patch.IsMachineTransition` marks the move, so
  `SetPatchState` refuses it. **Terminal**, and
  **excluded from the overlay** (`GetCorrectionOverlay` selects only
  `accepted`/`applied`): the new transcript (or the re-run judge) proposes
  afresh. Kept for audit and the bench; never deleted, and
  no review action (`accept`/`reject`/`revert`/`reconsider`) applies to it.
  The re-anchor pass never reads a superseded finding.

`proposed → applied` is deliberately **illegal**. Reaching `applied` requires
passing through `accepted`, which is the decision gate; skipping it would be an
unrecorded correction, which is exactly what §2.15 forbids.

#### Automated decisions (decide step)

A registered `decide` recipe (§1.9) may accept, reject or hold findings in
bulk. It is held to the same gate as a person, plus three guards of its own:

- **Path.** `db.SetPatchStateBulk` (and its in-transaction twin) is the only
  bulk writer. Before any SQL it requires the move to be legal in
  `patch.CanTransition`, not a maintenance move (`patch.IsMachineTransition`),
  and into `accepted`, `rejected`, `reverted` or `proposed` — **never
  `applied`** — and `decided_by` to match `^(jev|revert:jev):[0-9a-f]{64}$`.
  `revert:jev:<id>` is the undo of that recipe's decisions. Humans keep using
  `SetPatchState`, one finding at a time.
- **Attribution cannot be forged.** The MCP surface prefixes every attribution
  with `mcp:` (§2.2.3), so no tool caller can pose as a recipe; the
  transition the bulk write records names the recipe in `recipe_id`, a foreign
  key to `recipes`, so a decision by an unregistered recipe fails.
- **One guarded statement.** Candidates are locked in id order (concurrent bulk
  writes cannot deadlock), each row moves only if it is still in the expected
  state (rows that are not are returned as *skipped*, never clobbered),
  `decided_at` is stamped with `clock_timestamp()` (the watermark
  `ClearEmbeddingStale` compares against), and the chunks of accepted or
  reverted findings are flagged `embedding_stale` — all in one transaction.

Every verdict, including a **hold** (the finding stays `proposed`), is a
`decision` event in `finding_events` carrying the outcome
(`apply`/`hold`/`reject`/`duplicate`), the reason, the model probability `p`, the evidence
class (`asin_verbatim`/`exact_repeat`/`none`), the `fn_calls` row that
answered, and the chunk hash the decider saw. Model calls happen outside the
write transaction. The write is `db.ApplyDecisions(recipe, events)`: one short
transaction that locks the findings (id order, `SKIP LOCKED`, `proposed`
only) then their chunks (`FOR SHARE`) — the repo-wide order — skips any
finding locked elsewhere, no longer proposed, or whose chunk's pristine text no
longer hashes to the event's `chunk_text_sha256`, then records the remaining
decision events and moves `apply` → `accepted` and `reject` → `rejected` as
`jev:<recipe_id>`, and `duplicate` → `duplicate` with `duplicate_of` set to
the event's `related_finding_id` (a machine move, `markDuplicatesSQL`, outside
the bulk path; its transition carries reason `duplicate`). Skipped findings
get no event and are decided again next run.

**More than one decide recipe.** Any registered `decide` recipe may write
through this gate, not only the current one (`current_recipes.decide`, the
`should_apply` recipe). The audio-vote rung (§2.19 "Audio-vote rung") is a
second one: its own recipe, registered when it writes, never made current. It
goes through the same `db.ApplyDecisions` bulk path — same locks, chunk-hash
recheck and guards — and is attributed the same way, `decided_by` and actor
`jev:<its recipe_id>`, so `^(jev|revert:jev):[0-9a-f]{64}$` needs no change and
`earmark decide revert --recipe <its id>` undoes exactly its decisions. It
writes only `apply` and `reject` (no holds), with `p` NULL, `evidence`
`none` (NULL on a rung-0 reject, as for `should_apply`), `fn_call_id` NULL and
the votes it rested on in `detail` (migration 19).

#### Version history

The model is a version-controlled text: `source_text` (the pristine chunk text)
is the **base**, each finding is an anchored **patch**, and the text a reader
sees is the base with the accepted patches **replayed** (see "Applying" below).
`finding_events` (migration 8) is the patch log — append-only, so history can
be read but never rewritten:

```sql
CREATE TABLE finding_events (
    id                BIGSERIAL   PRIMARY KEY,
    finding_id        UUID        NOT NULL REFERENCES transcript_findings ON DELETE CASCADE,
    transcript_id     UUID,                    -- plain column: history outlives a requeue's transcript delete
    kind              TEXT        NOT NULL,    -- transition | decision | revoke
    from_state        TEXT,                    -- transition: NULL for an insert
    to_state          TEXT,                    -- transition
    outcome           TEXT,                    -- decision: apply | hold | reject | duplicate (migration 15)
    reason            TEXT,
    actor             TEXT        NOT NULL,    -- mcp:<who> (§2.2.3) | jev:<recipe> | revert:jev:<recipe> | cli:<who> | system
    recipe_id         TEXT        REFERENCES recipes,
    p                 FLOAT8,                  -- [0,1]
    evidence          TEXT,                    -- asin_verbatim | exact_repeat | none
    fn_call_id        BIGINT      REFERENCES fn_calls,
    chunk_text_sha256 TEXT,
    issue_type        TEXT,                    -- denormalized for reporting
    revokes_event_id  BIGINT      REFERENCES finding_events,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    anchor_offset     INTEGER,                 -- migration 13: the OLD offset of a reanchor_moved transition
    related_finding_id UUID,                   -- migration 15: a duplicate's representative, an overlap_dup's winner
    detail            JSONB                    -- migration 19: a decision's structured audit record (object or NULL)
);
-- indexes: (finding_id, id DESC), (recipe_id, created_at), (transcript_id, created_at),
--          UNIQUE (revokes_event_id) WHERE kind = 'revoke',
--          (related_finding_id) WHERE related_finding_id IS NOT NULL
```

- **transition** — written by triggers on `transcript_findings`, never by
  application code: one row for **every** `patch_state` change from any path
  (a reviewer, the decide step, the rebuild's `applied`/`stale`, re-anchoring,
  a requeue's `superseded`), and one for every finding inserted in a state
  other than `proposed` (a human's direct correction). Attribution: when the
  UPDATE stamped a decision (`decided_at` or `decided_by` changed) the actor is
  `decided_by`; otherwise the transaction-local setting `earmark.actor`
  (`db.SetEventContext`; `SetPatchState` sets it to the reviewer for a
  reconsider), else `system`. `recipe_id` is the setting `earmark.recipe_id`
  when set, else the recipe named by a `jev:`/`revert:jev:` actor. `reason` is
  the transaction-local setting `earmark.reason` (`db.SetEventContext`'s
  `Reason`; migration 13) when set: `requeue` for a requeue's supersede,
  `cleared` for a clear, `duplicate` for the decide step's grouping into
  `duplicate`, `duplicate_of_reverted` for a duplicate an undo rejected with
  its representative, `duplicate_released` for a follower an undo returned to
  `proposed`, NULL otherwise.
  `created_at` is when the transition ran (`clock_timestamp()`), not when its
  transaction committed.
- **reanchor move** (migration 13) — a `transition` with `from_state =
  to_state` (the state before the UPDATE) and reason `reanchor_moved` —
  `reanchor_placed` when the finding had no `anchor_offset` yet (a legacy
  finding's first anchoring) — appended
  by the trigger `transcript_findings_record_reanchor` whenever an UPDATE
  changes a finding's `chunk_text_sha256` or `anchor_offset` (`earmark
  reanchor` is the only writer). It records the **old** hash and offset — the
  row holds the new ones — so where the judge originally saw the span is never
  lost. Attribution follows the transition rule. When the same UPDATE also
  changes `patch_state` (a re-anchor returning an `unanchorable` finding to
  `proposed`) both triggers fire: the reanchor event first (AFTER triggers run
  in name order), then the state transition, so "latest transition at `t`"
  still ends on the new state.
- **decision** — a decide recipe's verdict (`db.InsertDecisionEvents`), see
  above. `actor` is `jev:<recipe_id>`. Since migration 15 the outcome may be
  `duplicate` (reason `duplicate`, no `p`, no evidence) and
  `related_finding_id` names the other finding a decision is about: a
  duplicate's representative (required), the winner an `overlap_dup` reject or
  an `overlap_pending` hold lost to, or — on an undo's `duplicate_of_reverted`
  reject (actor `revert:jev:<recipe>`) — the representative whose undo it
  followed. Since migration 19 `detail` may carry a JSON object: the
  audio-vote rung's snapshot of the votes a decision rested on (§2.19
  "Audio-vote rung"); every other decider writes NULL.
- **revoke** — withdraws one decision (`revokes_event_id`;
  `db.RevokeEvents` revokes every live decision of a recipe). A decision is
  revoked at most once; undo appends, it never edits.

Append-only is enforced by the database: `UPDATE` on `finding_events` raises,
and so does `DELETE` unless it is the cascade from deleting the finding itself.
Migration 8 backfilled one `transition` per finding that already had a
`decided_at` (actor `decided_by`, else `unknown`; `to_state` its state at the
migration; dated `decided_at`) — earlier history was never recorded.

What the log answers:

- **Blame** — `db.FindingHistory(finding)`: every state a patch passed through,
  who moved it, every verdict a recipe gave on it and whether it was revoked.
- **Point in time** — `db.TranscriptPatchSetAt(transcript, t)`: the findings
  that were `accepted`/`applied` at `t` (each finding's latest transition at or
  before `t`). Replayed onto the base, that is the transcript as it read then.
- **Undo scopes** — a single finding (a reviewer's revert or reconsider), a
  whole decide recipe (revoke its decisions and move its findings back with a
  `revert:jev:<recipe_id>` decider: applied → reverted, accepted → rejected,
  rejected → proposed, duplicate → proposed — each moved finding's
  duplicates following it), or everything since a time (the transitions
  after `t`).
  The CLI for recipe, finding and time undo is `earmark decide revert`
  (§2.19), built on these helpers (`db.RevertDecisions`).

#### Anchoring

`original_text` alone cannot locate an edit — a span like `the fox` may occur
several times in one chunk, and patching the wrong occurrence is corpus
corruption that reads as a successful edit. Three additive columns fix that:

| Column | Meaning |
|---|---|
| `anchor_offset` | 0-based **rune** index of the span in the chunk text. NULL = model did not say. |
| `anchor_occurrence` | 0-based index among identical spans. NULL = model did not say. |
| `chunk_text_sha256` | Fingerprint of the chunk **as the judge saw it**. |

Offsets are rune-indexed, not byte-indexed, so an offset can never split a
multi-byte character and the numbers mean the same thing to the review UI as to
the apply path.

`patch.Locate` resolves them most-precise-first: offset hit → occurrence hit →
unique-match recovery (for legacy rows with no anchor) → **refuse**. The refusal
is load-bearing: an ambiguous anchor yields `ErrAnchorAmbiguous` and the patch is
never applied on a guess.

Before replaying, the apply path re-hashes the chunk's **pristine** text and
compares to `chunk_text_sha256`. A mismatch means the chunk changed after the
judge reviewed it, so the patch is marked `stale` rather than applied to text no
model ever saw.

Double-application is impossible by construction rather than by hash: every
rebuild starts from the pristine `source_text` and replays the whole overlay, so
replaying an already-applied correction reproduces the same bytes instead of
compounding. (Replaying onto already-corrected text — which the projection never
does — is separately refused by the hash check.)

#### Re-anchoring (`earmark reanchor`)

> Added 2026-10 (v2 phase 0b). Migration 4.

An anchor names one revision of one chunk, and re-chunking (`requeue
--reembed`, a `CHUNK_SIZE` change, a re-transcription) regenerates every chunk.
The same index can then hold different text, under the same deterministic id
or a new one — so the **hash, not the id**, is what proves an anchor current.
Every finding recorded before it describes text that no longer exists, and the
first rebuild that replays it retires it as `stale` — terminally. Measured
2026-10-06: 25,442 of the 25,452 gemma3:12b-era findings
named a `chunk_id` with no `transcript_chunks` row, and only 5,551 of them had
their span (as a substring) in the chunk at their `chunk_index`.

`earmark reanchor [--book S] [--limit N] [--batch N] [--yes]` re-anchors the
backlog. It reads `proposed` and `unanchorable` findings only — a finding a
human has decided (`accepted`, `applied`, `rejected`, `reverted`), a `stale`
one, or a `superseded` one (archived by a requeue; its `transcript_id` may be
NULL) is never touched — and classifies each with `patch.Reanchor` against the
transcript's current **pristine** chunks (`COALESCE(source_text, text)`):

| Outcome | Meaning | Write (`--yes`) |
|---|---|---|
| `already` | the existing anchor resolves — exactly what replay checks: the chunk the finding addresses (by `chunk_index`, by `chunk_id` only when it recorded no index — "How a finding names its chunk" below) still has the recorded hash and `Locate` places the span. The `chunk_id` itself is not compared — a legacy id that names no row does not stop the anchor from replaying | none |
| `unique` | the one candidate is in the chunk the finding names (same `chunk_index`) | fresh anchor |
| `moved` | the one candidate is in another chunk covering the judged audio window | fresh anchor, on that chunk |
| `ambiguous` | two or more candidates | `unanchorable`, `anchor_ambiguous` |
| `none` | no candidate a single chunk can hold: the span is not in the judged text, or its only occurrence straddles a chunk boundary | `unanchorable`, `anchor_not_found` |
| `pending` | the transcript has no chunks right now (mid re-embed) | none — "no text yet" is not "span gone" |

**The match.** Case-sensitive (replay splices the exact span, so a case-folded
anchor would only go stale later) and **word-bounded**: an edge of the span
that is a word character (Unicode letter, digit, `_`) must not continue a word
in the chunk — `ganema` does not match inside `proganema` — while a
punctuation edge needs no boundary. Overlapping matches count (`ha ha` occurs
twice in `ha ha ha`): two placements are an ambiguity either way.

**Where it looks.** `start_sec`/`end_sec` is the audio window of the chunk the
judge was shown. Audio time does not move when text is re-chunked, so the judged
occurrence always lies in the current chunks overlapping that window — and
nowhere else. Without an offset (no gemma-era row has one), a second copy of the
span inside the window means nobody knows which one the judge meant. So:

1. **Named chunk unchanged** (its pristine text still has the recorded hash):
   it *is* the judged text and alone decides — one match re-anchors, more is
   ambiguous, none means the judge misquoted it (the same words elsewhere are
   a different place).
2. **Otherwise**, the chunks overlapping `[start_sec, end_sec)` are joined in
   `chunk_index` order with `" "` (how the worker joins segments) and searched
   as **one** text, so an occurrence straddling a chunk boundary is still a
   candidate. Exactly one candidate that lies wholly inside one chunk
   re-anchors there; two or more is `ambiguous`; a lone straddler cannot be
   anchored to any single chunk and is `none`. The named `chunk_index` gets no
   preference — after a re-chunk it is just one of the window's chunks — and a
   match outside the window is never a candidate.
3. **No usable window** (`end_sec <= start_sec`; no live row has one): the named
   chunk, then the whole transcript.

**A fresh anchor** is `chunk_id` and `chunk_index` (read FROM the chunk row),
`chunk_text_sha256` = `patch.ChunkHash` of the pristine
text, `anchor_offset` = the rune offset of the match, and `anchor_occurrence` =
its index among the **plain-substring** occurrences — `Locate`'s numbering, so
the existing offset → occurrence ladder lands on exactly this span even when
the word-bounded match is not the first raw substring hit. `reanchored_at` is
stamped; `unanchorable_reason` is cleared. `start_sec`/`end_sec` are **not**
rewritten: the judged window is the evidence the next re-anchor (after the next
re-chunk) searches by, and the chunk's own timing is one join away via
`chunk_id`. An `unanchorable` row keeps its
original anchor columns (the only record of where the judge saw it) and is only
rewritten when its reason changes or it can now be placed.

**Concurrency.** Dry-run (the default) reads without locks and writes no
finding — but like every command it opens the database through `db.New`, which
applies any pending migrations first, so a new binary's dry-run against an
un-migrated database still applies migration 4.
`--yes` walks transcripts in keyset batches (`--batch`, default 25 — the batch
bounds both lock time and the chunk text held in memory), one transaction per
batch: findings are read `FOR UPDATE SKIP LOCKED` (a finding a reviewer is
deciding right now is skipped and picked up next run), then the batch's chunks
`FOR SHARE` (the worker's rebuild upsert waits for the batch instead of changing
the text mid-write; taken after the finding locks, in chunk order, so the two
cannot deadlock). That is the repo-wide order recipes → findings → chunks
(§2.17 "Lock order"): re-anchoring takes no `recipes` lock, never waits on a
finding (SKIP LOCKED), and only waits on chunk rows, which a rebuild locks
after every finding lock it needs. Both writes are compare-and-swaps on the state the row was
read in, and the anchor write re-checks the chunk's pristine hash in SQL, so a
row decided or rebuilt between read and write matches nothing and is reported
as skipped. Every state change is checked against `patch.CanTransition` first.
The pass never stamps `decided_at`/`decided_by` (it is not a review), never
flags `embedding_stale` (a `proposed` finding is not in the overlay) and never
writes chunk text or `transcripts`.

**Idempotent.** A re-anchored finding reads as `already` on the next run; an
unanchorable one with an unchanged reason is left alone. Re-run after every
re-chunk.

**Measuring it without the data.** `internal/db/testdata/reanchor_survival.sql`
is a server-side mirror of the classifier that returns only counts per
`(model, outcome)` — run it bounded (a transcript-id bucket per statement, with
`SET statement_timeout`) rather than pulling chunk text out of Postgres.
`TestIntegrationReanchorSurvivalSQLMatchesGo` pins it to the Go matcher.

#### Applying: the replayable correction overlay

> **Revised 2026-08-19.** The earlier model — "an applied patch rewrites
> `transcript_chunks.text`" — was **wrong and is replaced by this section**. It
> could not work: the embed worker regenerates every chunk from
> `transcripts.segments` (falling back to `raw_text`) on each embed and upserts
> over the existing rows by deterministic UUID, so a correction written into
> `transcript_chunks.text` is destroyed by the next re-embed. Chunks can never
> be authoritative storage for corrections.

Chunking is therefore defined as:

```
regenerate from source  →  replay applied corrections  →  embed
```

##### Three layers, one writer each

| Layer | Tables | Writer | Mutability |
|---|---|---|---|
| Source | `transcripts.segments`, `transcripts.raw_text` | ingest (the ASR runner), once | **immutable** |
| Decisions | `transcript_findings` (+ the `finding_events` log) | a reviewer, or a registered decide recipe | append-only; only `patch_state` transitions, each recorded in `finding_events` |
| Projection | `transcript_chunks` + embeddings | the chunker | **disposable, rebuildable** |

A correction lives in the *decisions* layer and is **replayed** onto the
projection. It is never stored in the projection, because the projection is
thrown away and rebuilt.

##### `source_text` — why a chunk carries two texts

`transcript_chunks.source_text TEXT` (nullable, additive) holds the **pristine
regenerated** chunk — the projection's input. `text` holds
`ApplyCorrections(source_text, overlay)` — the embedded, searched, and displayed
surface. Legacy rows have `source_text IS NULL` and are read as
`COALESCE(source_text, text)`, which is correct because a legacy row has no
corrections applied.

The split exists because of a hard constraint: **the judge must always be shown
pristine text.** It records `anchor_offset`/`anchor_occurrence` and
`chunk_text_sha256` against exactly the text it was given, and replay always
starts from the pristine regenerated text. Judge the corrected surface and every
new finding is born `stale` — its hash could never match the projection's input.
So `evalChunkSelectSQL` (which feeds `earmark eval`) selects
`COALESCE(c.source_text, c.text)`, and the worker's eval passes never replay the
overlay.

##### Replay order is load-bearing

All patches on one chunk were judged against the same revision, so they share
one coordinate system. Replay therefore resolves **every** span against the
pristine input text (never against a partially-patched string), then splices in
**descending start-offset order**, tiebroken by end offset descending then
finding id ascending.

Descending is not a preference. Splicing left-to-right invalidates every later
offset the moment an earlier replacement changes length — a silent corruption
that yields plausible text and no error. Applying from the end backwards leaves
every not-yet-applied span's indices untouched.

Two corrections claiming **overlapping** spans have no well-defined composition
and are refused rather than silently ordered.

##### Byte-identical rebuild

`patch.ApplyCorrections` is pure — no database, no I/O, no clock. Same pristine
text plus same patch set produces a **byte-identical** result on every rebuild
and in any input row order. That property is what makes `transcript_chunks` safe
to throw away: a rebuild cannot make the searchable corpus drift.

##### Capitalisation

A correction is replayed with the **capitalisation of the span it replaces**
when it has none of its own (`patch.Recase`). The judge writes many corrections
in lowercase, and on a cased transcript a verbatim splice would fix a name's
spelling and lose its capital ("Dermstrang" → "durmstrang"). Recase acts only
when the correction has no upper-case letter and the located span has at least
one; a correction that carries any capital is replayed exactly as written.

- **Same number of words** (whitespace-separated): each correction word copies
  its span word's pattern. ALL CAPS (two or more letters, all upper) stays ALL
  CAPS, a leading capital gives a leading capital, lowercase stays lowercase.
  Apostrophes stay where they are ("Creature's" + `kreacher's` →
  "Kreacher's"); a hyphenated word whose parts line up with the span word's
  copies the pattern part by part ("Mary-Jane" + `mary-jayne` → "Mary-Jayne").
- **A different number of words**: the finding's `issue_type` decides. For a
  `misheard_proper_noun` whose span words all start with a capital, every
  correction word does ("Dermstrang" + `durm strang` → "Durm Strang";
  "Dur-Grimst-Injitum" + `durgrimst inge itum` → "Durgrimst Inge Itum"), except
  a minor word after the first — an article, short conjunction or preposition,
  or a name particle such as `le`, `de`, `van` — which stays lowercase
  ("Durm of Strang"). For any other issue type, and for a name whose span is
  not all capitalised, only the first correction word gets a capital, and only
  when the first span word starts with one: a capitalised word that is not a
  name is most likely a sentence opener ("Their" + `they are` as a
  `misheard_word` → "They are"). If the first span word is lowercase, the
  correction is unchanged.

The overlay read (`GetCorrectionOverlay`) carries each finding's `issue_type`
to replay for this; nothing else in replay reads it.

It runs inside the splice that every replay goes through (the embed worker's
rebuild, `ApplyCorrections`, and a reviewer's preview), so the decide apply, the
`decide_transcript_correction` accept and `create_transcript_correction` all get
it. It reads the located pristine span, so a re-anchored or rebuilt overlay
lands the same text, byte-identical, as the first apply. Only the replayed text
changes: `suggested_correction` is stored as proposed, so `correction_key`,
duplicate grouping, the lexicon and spelling checks (all case-insensitive) and
every decide recipe id are unchanged. `applied_after_text` records the text
that landed, recased.

**Rollout: the corpus converges on rebuild.** Nothing re-flags existing
transcripts. A chunk is replayed only when it is next rebuilt (its
`embedding_stale` flag, set by an accept, a decide write, a revert or a
correction, or a re-embed), so a correction applied before this rule keeps its
lowercase text and `applied_after_text` until then. When the rule shipped
(earmark 0.62.3, December 2026) production held two `applied` findings, both on
lowercase parakeet transcripts, so no cased text was affected. To recase an
older applied correction sooner, re-embed its book (`earmark requeue --reembed
<book> --yes`), which rebuilds every chunk and keeps the findings.

##### Stale rule (never delete a finding)

`patch.Replay` is the lenient wrapper the projection uses. A correction that
fails the hash check, the empty-correction check, anchor resolution, or the
overlap check is **quarantined**, not dropped: it is returned with a reason and
written back as `patch_state = 'stale'` plus `stale_reason` ∈

`chunk_changed` · `anchor_not_found` · `anchor_ambiguous` · `overlapping_patch` ·
`empty_correction`

A stale finding **stays visible** — it is an `UPDATE`, never a `DELETE`. Every
correction ends up either applied or explicitly retired; none is silently lost.
`stale` remains terminal (re-run the judge rather than resurrecting it).

##### Invalidation, the rebuild trigger, and the watermark

Accepting or reverting a finding sets `transcript_chunks.embedding_stale = true`
for that one chunk, in the same transaction as the decision.

**How a finding names its chunk.** Every statement that resolves a finding's
chunk — this invalidation, the prune below, the reviewer worklist
(`listCorrectionsSQL`) and the re-anchor pass's named chunk — addresses it by `(transcript_id, chunk_index)` whenever
the finding recorded a `chunk_index`, and by `chunk_id` only when it did not.
`chunk_index` is what the replay is keyed by, so every other statement must
resolve the same row. `chunk_id` is not reliable alone: on 2026-10-06, 25,442
of 32,337 live findings carried a deterministic UUIDv5 `chunk_id` while the row
at their index had a random id from the ungated embed path, so a
`chunk_id`-first lookup flagged nothing on accept and showed reviewers an empty
chunk. Where both resolve to a row they resolve to the same one (verified live:
0 findings whose `chunk_id` names a row at a different index), so index-first
addressing is a strict superset; the arms are mutually exclusive, so a finding
never matches two chunks.

**The rebuild trigger.** The embed worker runs a **rebuild pass** each cycle over
transcripts with at least one flagged chunk, and puts them back through the
normal regenerate → replay → embed path (`GetTranscriptsWithStaleChunks` →
`embedTranscript`). This pass is what closes the loop, and it is load-bearing:
the other three worker selections all require a transcript to have **no** chunks
yet, and findings only ever exist for transcripts that are already embedded — so
without it an accepted correction would sit in the overlay forever and never
reach the searchable text. The pass is bounded by `EMBED_BATCH_SIZE` like every
other selection, and it does **not** run the judge: per this section a
stale-driven re-embed does not require re-judging, and the eval gate's
`run_metrics.eval_finished_at` latch is untouched.

**Ordering.** The replay outcome (`applied` / `stale` / clearing the flag) is
computed during the rebuild but persisted **only after `InsertChunks` succeeds**.
A failed embed or insert means the projection was never written, so recording
corrections as applied — or retiring one to the terminal `stale` state — would
describe something that never happened. Same rule the in-pipeline findings
already follow.

**Re-chunking into fewer chunks: the tail is pruned.** `InsertChunks` upserts on
`(transcript_id, chunk_index)` and, in the **same transaction**, deletes the
transcript's rows at `chunk_index >=` the new chunk count. Without the prune, a
rebuild whose re-chunk yields fewer chunks (a `CHUNK_SIZE` or chunker change
since the first embed) would leave the old tail behind — stale text that still
matches searches and still carries findings. The upsert also refreshes the
position columns (`file_path`, `start_sec`, `end_sec`, `speaker`) on conflict,
not just `text`/`source_text`/`embedding`, because a re-chunk can move a chunk's
boundaries without changing its index; the existing row `id` is kept, since
findings reference it. Nothing has a foreign key to `transcript_chunks`
(`transcript_findings.chunk_id` is a bare UUID, §2.15), so the delete can never
fail or cascade. Findings are **never deleted**: in the same statement, the
findings addressed to the tail — `chunk_index >=` the new count, or (only for a
finding with no `chunk_index`) a `chunk_id` naming a pruned row — that may
legally become `stale` — `proposed`, `accepted`, `applied` — move to `stale`
with `stale_reason = chunk_changed`, which is exactly what
the replay already does to an accepted/applied correction whose chunk index no
longer exists. `decided_at`/`decided_by` are untouched, and `rejected`/`reverted`
decisions keep their state. Without that retire, accepting a `proposed` finding
on a pruned chunk would flag no chunk for rebuild and leave it `accepted` and
invisible forever. An empty chunk set never prunes.

**Lock order.** `SetPatchState` locks the finding and then its chunk. The
prune transaction (both `InsertChunks` and the standalone `prune-chunks`) takes
the same order: before touching any chunk row it row-locks the findings it may
retire (`SELECT … FOR UPDATE OF f` over the transcript's findings at
`chunk_index >= keep`), then upserts and prunes. `InsertChunks` registers its
embed recipe (§1.9) first, in the same transaction — that touches only
`recipes`, which no finding/chunk lock holder waits on — and the upsert
refreshes `recipe_id` on conflict along with the other derived columns. An accept racing a rebuild
therefore waits rather than deadlocks: if the accept committed first, the prune
retires it (its state guard re-checks); if the prune locked first, the accept
then finds the finding `stale` and gets `ErrPatchStateConflict`.

Rows pruned **before** this fix are cleaned up by `earmark prune-chunks`
(dry-run unless `--yes`). It re-chunks every chunked transcript with the
deployment's `CHUNK_SIZE`, compares pristine-text hashes, and prunes only the
clean-rebuild signature: rows `0..n-1` all match the re-chunk and rows `>= n`
exist. A transcript whose head differs was embedded under another chunking —
its extra rows are real coverage — and is reported as `drift` (fix with
`requeue --reembed`), never pruned.

**The watermark.** `InsertChunks` deliberately does **not** clear
`embedding_stale`. An unconditional clear there is a lost update: a human accept
committing between the rebuild's overlay read and its insert sets the flag, and
the clear would wipe it — that correction would never be replayed and never be
re-flagged. Instead `GetCorrectionOverlay` returns the server-side timestamp its
read was taken at, and the clear is guarded: a chunk is only unflagged when it
carries no finding `decided_at` later than that watermark, no finding
still sitting in `accepted`, **and** no correction this rebuild *replayed*
that has since left the overlay states. A blocked chunk simply gets rebuilt
again next cycle, so the failure mode is one redundant re-embed rather than a
lost correction. (The second condition also makes a failed best-effort
`MarkFindingsApplied` self-healing.) Because the watermark is what protects a
concurrent decision, **revert stamps `decided_at` too** — not only accept and
reject.

The third condition (migration 13 era) is what makes withdrawals exact.
Timestamps cannot be: a clear (or revert) whose statement time precedes the
watermark can still commit after the overlay read, and a clear stamps no
`decided_at` at all. So the rebuild passes `ClearEmbeddingStale` the ids of
the corrections it actually applied to the embedded text
(`replayOutcome.applied`, not the quarantined ones), and the clear runs in its
own transaction, bounded by `SET LOCAL lock_timeout = '5s'` (the worker's
context has no deadline; on a timeout the chunk stays flagged, the worker
logs it and the next rebuild clears it): it locks those findings `FOR SHARE`
in id order, then the transcript's flagged chunks `FOR NO KEY UPDATE` in
chunk-id order (the order the decide write locks chunks in, so the two
cannot deadlock over them), then unflags
only chunks where none of them has moved out of `accepted`/`applied`
(`f.id = ANY(replayed) AND f.patch_state <> ALL(overlay states)`). A writer
already holding one of them (a clear, revert, reject — all lock findings
first, in id order) is waited for and its committed state is then seen; one
that comes later waits for this transaction and re-flags the chunk itself.

Invalidation is **exactly one chunk**, and this is a property of the schema
rather than a lucky accident: chunks store their text denormalized and carry no
absolute character offsets into the transcript, so a correction in one chunk
never shifts another's anchors. A correction therefore costs one re-embed, not a
corpus re-embed.

`embedding_stale` exists because `transcript_chunks.embedding` is
`VECTOR(768) NOT NULL` — staleness cannot be signalled by nulling the vector.

**Interaction with `EVAL_GATES_EMBED` (§2.15):** the gate latches on
`run_metrics.eval_finished_at`, which is per-job and unaffected by applying a
correction. A re-embed triggered by `embedding_stale` is therefore independent
of the eval gate and does not require re-judging the job.

**Fail closed.** If the overlay cannot be read, the worker does **not** embed
pristine text as though it were corrected — in the corpus that is
indistinguishable from "there were no corrections". It logs and returns an
error, leaving the transcript for the next cycle.

#### Reversibility

Revert is **"flip `patch_state` and rebuild the projection"**. There is no text
swap: the next rebuild regenerates from source and replays an overlay that no
longer contains the reverted correction, so the correction simply stops being
applied. Reverting sets `embedding_stale` on the affected chunk (which the
rebuild pass then picks up) and stamps `decided_at`/`decided_by` like any other
decision. Every revert is also a `transition` in `finding_events` ("Version
history"), so what was undone, by whom and when stays queryable.

`applied_at` plus `applied_before_text` / `applied_after_text` remain an **audit
trail** of what landed, with one **semantic narrowing**: they now hold the
**span-level** before/after (the located span and its replacement as it
landed, after "Capitalisation"), not the whole chunk. Whole-chunk before/after became ill-defined once a chunk can carry
several corrections — there is no single "before" that attributes a difference
to one finding.

`decided_at` / `decided_by` record who made the latest decision — accept,
reject, **or revert**, by a human or a decide recipe — and `stale_reason` records why a correction was retired. The
machine transitions (`applied`, `stale`, written by the embed worker) never
stamp them, so the record of who approved a correction is not overwritten by a
rebuild.

State transitions go through `patch.CanTransition` at the DB boundary: an
illegal move (notably `proposed → applied`, which would skip the decision gate) is
refused before any SQL runs, and the `UPDATE` is guarded on the expected current
state so a concurrent decision cannot be clobbered.

#### What is deliberately NOT edited

`transcripts.segments` and `transcripts.raw_text` are the **immutable ASR
record** — what the recognizer actually produced. They are provenance, no Go
code writes them, and corrections never touch them. The findings table is the
audit trail of divergence between the ASR output and the reviewed text.

> **Resolved (was: "`raw_text` can drift from the chunks").** Under the overlay
> model `raw_text` cannot drift, because nothing ever writes it. Corrections are
> not stored in any text column: they are replayed onto a projection that is
> regenerated from `segments`/`raw_text` every time. The two can no longer
> disagree about a correction, because only one of them ever carries one.

##### Reader audit — who wants ORIGINAL text, who wants CORRECTED

| Site | Wants | Status |
|---|---|---|
| `worker.processTranscript` / `evalTranscript` / `embedTranscript` empty-guards | ORIGINAL | `raw_text` read only as an emptiness guard |
| `worker.chunkTranscript` (segments + raw-text fallback) | ORIGINAL | it **is** the regeneration step |
| `cmd/eval --backfill-unevaluated` | ORIGINAL | the judge must see pristine text |
| `db` transcript SELECTs (feed the chunker) | ORIGINAL | correct as-is |
| `evalChunkSelectSQL` (feeds `earmark eval`) | ORIGINAL | selects `COALESCE(c.source_text, c.text)` |
| search / `transcript_chunks.text` | CORRECTED | the overlay is replayed before embedding |
| MCP `get_transcript` | CORRECTED | **closed**: serves the chunk projection (`transcript_chunks.text`, `GetCorrectedTranscriptPage`) when any chunk differs from its pristine text, `corrected: true`, no word timestamps; else the segments, `corrected: false` |
| MCP `get_transcript` with `includeWordTimestamps=true` | ORIGINAL (by necessity) | word times exist only on segments; the response flags `corrected: false` and, when corrections exist, says so in `note` |
| web transcript reader (`GetTrackDetail` → segments) | CORRECTED | **KNOWN GAP** |

> **Known gap (narrowed).** `get_transcript` now serves the corrected text —
> the same projection search returns — at **chunk** granularity, because
> corrections are anchored to chunks, not segments. What remains open: corrected
> **word timestamps** (re-aligning corrected chunk text back onto segment/word
> times — a later task), and the web transcript reader, which still renders
> `transcripts.segments` and therefore uncorrected ASR. Mutating segments to
> "fix" either is forbidden: it would destroy the provenance record.

#### The review surface (MCP tools)

> Added 2026-08-19. The lifecycle above is enforced in `internal/patch` and
> `internal/db`; this subsection documents the MCP tools (`internal/mcp`) that
> reach it — the surface an agent or host actually calls. Full parameter tables
> are in §2.2.1 and `internal/mcp/README.md`.

Three tools, three layers written:

| Tool | Writes |
|---|---|
| `list_transcript_corrections` | nothing — a worklist query joining `transcript_findings` to the chunk's pristine text |
| `decide_transcript_correction` | `transcript_findings.patch_state` (+ `decided_at`/`decided_by`); `transcript_chunks.embedding_stale` on accept/revert |
| `create_transcript_correction` | a new `transcript_findings` row at `patch_state='accepted'`; `transcript_chunks.embedding_stale` |

**Provenance: the `origin` column.** `transcript_findings.origin TEXT NOT NULL
DEFAULT 'judge'`, `CHECK (origin IN ('judge','human'))`, added by an additive
`ADD COLUMN IF NOT EXISTS` in the pre-goose inline schema, now part of the
`00001_baseline.sql` migration (§1.8). A
hand-authored edit and a judge finding are structurally identical rows — same
table, same anchor columns, same replay — so without provenance recorded *in the
row* the two are indistinguishable after the fact, and "judge precision"
silently starts counting decisions a person already made instead of the judge's
own guesses.

Consequence for readers: **any metric or dashboard that measures the judge must
filter `origin = 'judge'`.** The existing `/findings` dashboard and
`GetFindingsSummary` do **not** filter yet — this is a known, deferred gap, not
an oversight this section is pretending away. A human-authored correction
recorded through `create_transcript_correction` currently inflates those
counts/rollups as if the judge had proposed it.

**The direct-edit path**, as `create_transcript_correction` runs it:

1. Read the chunk's pristine text — `COALESCE(source_text, text)` — never the
   corrected surface.
2. Verify with `patch.PlanDirectEdit`: non-empty correction → chunk-hash match
   → unambiguous anchor via `patch.Locate` → no overlap with the chunk's
   existing overlay (`GetCorrectionOverlay`/`BuildOverlay`, the same overlay the
   rebuild reads — there is only one definition of "the overlay").
3. INSERT the finding at `patch_state='accepted'`, with `decided_at`/`decided_by`
   stamped in the same statement. The INSERT is an `INSERT … SELECT` over the
   chunk row — `transcript_id`, `file_path`, `chunk_index`, and the timings come
   FROM THE CHUNK, so a caller cannot file a correction against one chunk while
   labelling it another — and the statement **re-checks the chunk fingerprint in
   SQL** (`encode(sha256(convert_to(COALESCE(c.source_text, c.text),
   'UTF8')),'hex') = $12`), so a rebuild racing the edit between verification and
   insert matches zero rows and the edit is refused instead of anchoring to text
   nobody actually verified.
4. Flag `transcript_chunks.embedding_stale` in the **same transaction** as the
   INSERT — a correction recorded without its invalidation would leave the
   corpus permanently showing text that disagrees with its own findings.

**Why `accepted`, not `proposed`.** A direct edit skips the `proposed` state
because there is nothing to propose — the edit itself *is* the human decision,
made by the person calling the tool. It still does not skip `applied`: that
state is reached only by a successful rebuild replaying the overlay (see
"Applying" above), so the audit trail keeps "a human approved this" and "this is
in the searchable corpus" as two distinct, separately-observable facts.

**Reserved sentinels: `model='manual'`, `confidence=1`.** Both columns are
`NOT NULL` on `transcript_findings` and mean "which judge produced this, and its
self-reported score" — a direct edit had no judge, so it needs values that are
honest about that rather than a borrowed model id that would corrupt per-model
attribution, or a confidence that implies uncertainty a human decision doesn't
carry.

**Pristine, always.** Both `list_transcript_corrections` and
`create_transcript_correction` resolve anchors, and return context, against the
chunk's pristine text (`COALESCE(source_text, text)`) — never the corrected
surface. An anchor taken from corrected text would record a fingerprint the
projection's input (the pristine regenerated chunk) can never match, so the
correction would be born `stale` before a reviewer ever saw it.

### 2.18 Model Registry (`MODELS_FILE`)

One registry maps each pipeline step to the model expected behind it. It
annotates the AI endpoint registry (§2.14) rather than duplicating it: *where*
to send a request and *which model id or LiteLLM alias to ask for* still come
from `AI_ENDPOINTS` + `AI_ROLES`. The registry adds what those cannot say, and
those values go into the step's recipe (§1.9). Upgrading a model is a one-line
change here.

```yaml
steps:
  propose:                       # the eval judge — AI_ROLES.eval (or EVAL_CHAT_MODEL)
    alias: earmark-judge         # optional assertion: must equal the model that endpoint requests
    expected_model: anthropic/claude-haiku-4-5-20251001   # what should ANSWER → recipe model_resolved
    revision: "20251001"         # weights pin → recipe model_revision
    prompt_version: judge@v2     # optional: logged as a warning if the build runs another
  embed:                         # AI_ROLES.embeddings
    expected_model: nomic-embed-text
    revision: sha256:0a109f422b47
  asr:                           # checked against what the runner reports (§1.9 ASR stamping); a mismatch is logged
    expected_model: nvidia/parakeet-tdt-1.1b
  decide:                        # AI_ROLES.decide (a systemone endpoint, §2.14)
    alias: jev-1.13.0
    params:
      usd_per_mtok_in: 0.042     # cost estimate when the gateway reports none
      apply_p: 0.85              # optional decide policy keys (§2.19 "Decide policy")
  scan:                          # AI_ROLES.scan — `earmark scan` (§1.9 "Chunk scan")
    alias: jev-1.13.0
audio_vote:                      # optional — `earmark decide --audio-vote` (§2.19 "Audio-vote rung")
  rule: asr_vote@v2              # the vote rule counted (finding_asr_votes.detail.rule)
  models:                        # at least two; every one must agree
    - {model_id: <pilot model id>, revision: <pilot model revision>}
    - {model_id: <pilot model id>, revision: <pilot model revision>}
```

| Key | Meaning |
|---|---|
| `steps.<step>` | one of `asr`, `propose`, `decide`, `propagate`, `scan`, `format`, `embed` |
| `audio_vote` | optional, top level: the audio-vote rung's `rule` (a non-empty token) and `models`, each a `model_id` (`finding_asr_votes.model_id`, no whitespace or `@`) and a `revision` (`finding_asr_votes.model_revision`, non-empty). At least two models, no `model_id` twice (two revisions of one model are one opinion). Decoded strictly (an unknown field is a startup error) and validated at startup; it is part of the rung's recipe, so any change is a new recipe. `earmark decide --audio-rule R --audio-model <id>@<rev> …` replaces it for one run (both flags or neither). Absent → `--audio-vote` refuses to run without those flags |
| `alias` | optional; must equal the configured endpoint's `model` for the step's role (`propose`→`eval`, `embed`→`embeddings`, `decide`→`decide`, `scan`→`scan`) |
| `expected_model` | the model the endpoint should report serving; the current recipe's `model_resolved`. Unset → the requested model |
| `revision` | HF commit / `.nemo` sha256 / Ollama digest / provider snapshot |
| `prompt_version` | the prompt version this deployment expects; the code's own version is authoritative, a mismatch is logged |
| `params` | optional step settings. Known keys: `usd_per_mtok_in` (any step; used by decide, scan) — a non-negative number, the System One input price used when the gateway reports no cost (§2.14); `reasoning_effort`, `chat_template_kwargs` and `temperature` (propose only) — the judge's per-model request knobs (§2.15 "Thinking controls"); `judge_prompt` (propose only) — `v2` (the default) or `v3`, the judge prompt version (§2.15 "Book context"); on `decide` only, the decide policy keys `apply_p`, `reject_p`, `reject_floor`, `lexicon_apply_p` (numbers in [0, 1]), `reject_requires_lowercase` (boolean) and `apply_evidence` (a list, or a comma-separated string, of evidence kinds) — §2.19 "Decide policy". An unknown key, a key the step does not accept, or a bad value is a startup error; a decide policy that is invalid once merged (e.g. `reject_p ≥ apply_p`) fails every decide run |

Because `expected_model` becomes the current recipe's `model_resolved`, a
response served by any other model (a LiteLLM fallback, or an alias silently
re-pointed) stamps a different recipe and shows up in `stale_work`. Behind an
alias, set `expected_model` to the id the endpoint actually reports, or every
finding will read as a fallback.

**Helm.** Set `config.models` to the YAML above (as values). The chart renders
it into the `<fullname>-models` ConfigMap, mounts it read-only at
`/etc/earmark/models.yaml` on every pod that uses the common env/volumes, and
sets `MODELS_FILE` — on both Deployments and the `evalBackfill` CronJob;
`config.models` is in the config checksum, so editing it
rolls the pods. Unset (the default) renders nothing, byte-identical to the chart
without it. `values.schema.json`
rejects unknown steps and fields, and an `audio_vote` without a `rule` or with
fewer than two models. The chart sets no `audio_vote` by default (that would
turn `MODELS_FILE` on for every install); `values.yaml` carries the
deployment's pilot pins as a commented example.

Validation is fail-closed like §2.14: an unreadable file, malformed YAML, an
unknown step or field, or an `alias` that contradicts the endpoint registry
stops startup. Unset → an empty registry: recipes are still stamped, with the
requested model as the expected one and no revision.

The registry pins the **env** model of each step. A runtime model setting
(§2.20) that changes a step's endpoint or model, or sets a pin itself,
replaces that step's pin wholesale with its own pin fields (unset ones are
unpinned); `prompt_version` stays. The decide step's `expected_model` and
`revision` are part of its recipe like every other step's (§2.19).

### 2.19 Decide step — `should_apply`

The decide step turns a **proposed** finding (§2.15) into a decision about
its correction: `apply`, `hold` or `reject`. This section is the contract of
the per-finding decision (`internal/decide`); persisting decisions and moving
`patch_state` are separate (§2.17).

**Pipeline, per finding** (`decide.Evaluator.Evaluate`): rung 0 → text
evidence → the `should_apply` model call → the decision rule. It never returns
an error: every failure after rung 0 is a retryable `hold`.

1. **Rung 0** — the deterministic checks of `internal/decide/rung0.go`
   (version `rung0@v2`): chunk hash and a unique, word-bounded anchor; not a
   cosmetic-only edit; the issue type's edit shape (sound-alike substitution,
   exact repeat removal, 1–2-word insertion); per-chunk dedupe against
   existing accepted/applied corrections. A failure is a
   `reject` with the rung-0 reason (`chunk_changed`, `anchor_missing`,
   `not_word_bounded`, `empty_correction`, `cosmetic_only`,
   `unsupported_issue_type`, `not_soundalike`, `letter_swap`,
   `inflection_only`, `too_many_changes`, `not_exact_repeat`, `bad_insertion`, `overlaps_overlay`)
   and **no model call**. Agreeing candidates are grouped before the dedupe,
   and overlapping different fixes are marked, not decided — both below
   ("Agreeing and conflicting findings"); `overlap_dup` is now the decide
   step's reason for a conflict's loser, ranked by `p`.

   Words are compared lower-cased with punctuation removed (an apostrophe
   joins, a hyphen or any other mark separates; a numeral such as `1,500` or
   `3.5` is one word). The edit is split into **hunks**: the original's and
   the replacement's words are aligned by edit distance (keep, substitute,
   insert, delete — each change costs 1), and each maximal run of changes
   between kept words is one hunk.
   - **`cosmetic_only`** — every hunk reads aloud the same on both sides
     (some spoken reading of each, letters only, is identical:
     `tic tac toe`↔`tic-tac-toe`, `placenames`↔`place names`,
     `one thousand nine hundred thirty seven`↔`1937`). Applies to every
     issue type: a re-spelling of the same spoken words is formatting, not a
     correction. A hunk that inserts or deletes words is never cosmetic.
   - **Substitution** (`misheard_proper_noun`, `misheard_word`, `homophone`,
     `number_artifact`) — **every** hunk must pass, checked on its own (the
     unchanged words between two hunks never pad a score). Per hunk, in
     order: both sides non-empty (else `not_soundalike`: inserting or
     deleting words is not a mishearing); each side at most 8 words (not
     for `number_artifact`) and 80 runes (else `not_soundalike`); a hunk
     that reads the same passes; both sides writing numerals of different
     value fails `not_soundalike`; a swap of one single-letter word for
     another (`c`→`b`, `i`→`a`) fails `letter_swap` (letter names rhyme
     and their one-letter codes carry no evidence); a one-word change that
     is only an inflection (rule below) fails `inflection_only`; otherwise
     the hunk's raw text on each side must score ≥ `phonetic_min_sim` with
     `phonetic.Compare`, which joins the hunk's words (so splits and merges
     such as `auto sebo`↔`Arecibo` compare as one word) and reads numerals
     every common way. Alignment is limited to 256 words per side.
     When every hunk passes, the words changed **in total** — each hunk
     counting its longer side — must not exceed 8 (`MaxChangedWords`), else
     `too_many_changes`: many small hunks add up to a rewrite, not a
     mishearing. `number_artifact` is exempt, as from the per-hunk word
     limit (a spelled-out number is many words but one value, and that type
     is never applied by machine).
   - **Inflection rule** (`inflection_only`, final, no model call). Rung 0
     rejects only clear junk, so the rule is deliberately narrow: compared
     lower-cased, one word must be **exactly** the other plus one of these
     suffixes, with no other stemming or fuzzy matching:
     - `s`, stem ≥ 3 letters not itself ending in `s` (`hair`→`hairs`,
       `book`→`books`; not `les`→`less`, `pas`→`pass`);
     - `es`, stem ≥ 3 letters ending in a sibilant — `s`, `x`, `z`, `ch`,
       `sh` (`box`→`boxes`, `church`→`churches`; not `tim`→`times`);
     - `ed`, stem ≥ 4 letters (`walk`→`walked`).

     Both directions match. **Exempt**: issue type `misheard_proper_noun`,
     and any pair where either word starts with a capital letter (the
     transcript is lower-case, so a capital marks a name: `jon`→`Jones`,
     `luca`→`Lucas`, `robert`→`Roberts`), and any pair where either raw
     word holds an apostrophe, `'` or `’` (tokens drop apostrophes, so a
     contraction or possessive would otherwise read as an `-s` form:
     `there`→`there's`, `that`→`that’s`, `let`→`let's`,
     `father`→`father's`); exempt pairs are scored like any
     other substitution. **Known rejects, kept on purpose**: the rule still
     fails `new`→`news`, `mean`→`means`, `wick`→`wicked`,
     `crook`→`crooked`, and lower-case `luca`→`lucas` (capitalised `Lucas`
     is exempt) — each is a real word pair the narrow rule cannot tell from
     an inflection, and widening it to spare them would let real
     inflections through. There is no `-ing`, `-d` or `-ies`/`-ied` rule —
     `-ing` is where distinct words collide (`even`/`evening`,
     `brown`/`browning`, `mann`/`manning`). Pairs an earlier draft of this
     rule matched and this one does not, now scored phonetically:
     `the`→`thing`, `bee`→`being`, `even`→`evening`, `brown`→`browning`,
     `mann`→`manning`, `jon`→`Jones`, `hugh`→`Hughes`, `luca`→`Lucas`,
     `robert`→`Roberts`, `tim`→`times`, `see`→`seed`, `breed`↔`bring`, and
     the former positives `trades`→`traded` (passes, 0.750), `carries`→
     `carried` (`not_soundalike`, 0.667), `carry`→`carried`,
     `walk`→`walking` (`not_soundalike`, 0.600), `make`→`making` and
     `trade`→`traded`. Because `rung0_version` is in the decide recipe and
     a re-check by a later recipe rejects (and so reverts) an earlier
     recipe's accept that now fails rung 0, a false `inflection_only` would
     undo good fixes — hence the narrow rule.
   - **Known passes the model must catch.** Rung 0 is a junk filter, not a
     verdict. A tense change that sounds alike (`trades`→`traded`, 0.750)
     passes, and so does a spelled-out year rewritten as a nearby
     sound-alike year: `nineteen thirty seven`→`1938` passes at 0.700
     (as `number_artifact`, `misheard_word` or `homophone`) —
     only one side writes a numeral, so the numeral-value check cannot fire,
     and `1938` read as `nineteen thirty eight` shares most of its sounds.
     Jev (`should_apply`) must reject these.
2. **Context** — "sentence" means **ASR segment**: transcript text is
   lowercase with no punctuation, and a chunk is whole segments joined by one
   space. The segments starting at the chunk's `start_sec` are joined until
   they cover the chunk; when that reproduces the pristine chunk text
   (`COALESCE(source_text, text)`) exactly, the sentence is the segment(s)
   holding the span, and BEFORE/AFTER are the neighbouring segments (which may
   lie in the previous/next chunk — context only, never edited). The sentence
   is cut to ±25 words around the span; BEFORE and AFTER keep their 20 words
   nearest it. Otherwise the context falls back to a ±25-word window of the
   chunk with no BEFORE/AFTER.
3. **Book reference** — the `book_metadata` row of the book directory. A book
   with no ASIN (libro.fm, unmatched files, identity conflicts) has **no
   reference**. Title, author, narrator, each series and each chapter title are
   one sentence each; the description is stripped of HTML (block tags break
   sentences, `script`/`style` content dropped, entities decoded) and split
   into sentences. Only **relevant** sentences reach the model: those sharing a
   non-stopword with the span or the replacement, or holding a word whose
   Double Metaphone code matches a span word (or the span read as one word).
   Sentences naming the replacement's new words come first; at most 4
   sentences and 600 characters, a sentence over 200 characters clipped to
   ±12 words around the match.
4. **Text evidence** (rule `d2a_new_tokens_verbatim@v1`):
   - `exact_repeat` — a `repeated_text` finding that passed rung 0;
   - `asin_verbatim` — the words the replacement introduces (its differing
     window against the original) appear contiguously, word-bounded and
     case-insensitively in one sentence of the book reference, **and**
     include at least one non-stopword of ≥ 4 characters;
   - `none` — anything else, including every finding of a book with no
     reference.
5. **Model call** — `fn` `should_apply`, step `decide` (`step_version` 5:
   4 plus the book-lexicon pass, "Book lexicon evidence" below; 4 was 3 plus
   the one-spelling-per-book pass, "One spelling per book" below; 3 was
   2 plus the grouping of agreeing findings and conflicts ranked by `p`),
   prompt `should_apply@v2`, the decide step's effective model — by default
   `jev-1.13.0`, or another pinned System One model through a runtime model
   setting (§2.20; e.g. Clef) — through `internal/fn`
   (logged and cached in `fn_calls`, §1.9) and the System One client (§2.14).
   One `noul` question named `should_apply` with explicit `true`/`false`
   criteria. The prompt hash is `recipe.PromptSHA256` of the question's
   canonical JSON and the state layout's labels, so a change to either is a
   new prompt (pinned by a golden test — changing it requires a new prompt
   version; the hash is also the `fn_calls` cache key's prompt component, so
   answers to an older prompt are never served).

   The question tells the model the text is an audiobook's ASR transcript,
   lowercase and unpunctuated by design; that the edit replaces the `[[ ]]`
   words of ORIGINAL with those of PROPOSED; that ASR mishears words as
   similar-sounding ones and sometimes repeats one; and that the book reference
   spells the book's names. It asks a question the text can settle — *is
   ORIGINAL wrong where it stands, and does PROPOSED restore what was said?*:

   | Criterion | Text |
   |---|---|
   | `true` | ORIGINAL is a garbled word, a misspelt name or a stray repeat, and PROPOSED sounds like it and fits BEFORE and AFTER. |
   | `false` | ORIGINAL is real wording that fits, or PROPOSED only restyles it (spelling variant, number form, tense, rewording), sounds different, or contradicts the book reference. |

   Uncertainty is deliberately not a `false` reason: an undecidable finding
   should land in the hold band, since a reject is final. **The state never
   states the text evidence** (no "found in the reference" or sound-alike
   line): the apply rule's two keys, `p` and evidence, must stay independent,
   and telling the model would raise `p` on exactly the findings the evidence
   gate lets through. The state is a labelled text, byte-deterministic for the
   same inputs:

   ```text
   ISSUE TYPE:
   misheard_proper_noun

   ORIGINAL:
   the dish at [[auto sebo]] picked

   PROPOSED:
   the dish at [[Arecibo]] picked

   BEFORE:
   …

   AFTER:
   …

   BOOK REFERENCE:
   - chapter: The Arecibo Message
   ```

   An empty block reads `(none)`. The `fn_calls` input is `{"state": …}`; the
   output is `{"model", "answers"}` as returned.

   *v1 → v2* (`should_apply@v1` asked "did the narrator actually say the
   replacement", labelled the sentences ORIGINAL SENTENCE / CORRECTED
   SENTENCE, kept ±40 words and up to 6 reference sentences / 1,200
   characters, and named "not enough information" as a `false` reason; its
   answers peaked at p 0.5–0.7 with none ≥ 0.95). v2 asks the question
   above, cuts the state to the sizes in steps 2 and 3, and shortens the
   question from 225 to 161 cl100k tokens as canonical JSON (a test pins a
   170-token budget).
   Measured live in a dry run over the same 887 rung-0 passes, v1 → v2: input
   tokens 641 → 602 per call (−6.1%); mean `p` on findings hand-labelled good
   fixes 0.672 → 0.671 and on junk 0.519 → 0.449 (AUC over 84 text-only
   labels 0.749 → 0.834; the paired-bootstrap 95% interval of the difference
   touches 0). A longer first draft of v2 (+6% tokens over v1, AUC 0.745) and
   a variant adding rung 0's sound-alike score to the state (AUC 0.821, more
   tokens) were measured and not shipped.

6. **Decision rule** — with `p` the `should_apply` `noul`, under the decide
   model's policy (below, "Decide policy"):

   | Condition | Decision | Reason |
   |---|---|---|
   | no usable answer: transport error, timeout, 4xx/5xx, a reply that fails strict decoding, an answer from a model other than the expected one (`jev-1.13.0` by default; fallback), `p` NaN or outside [0, 1], a cancelled context | `hold` (retryable) | `jev_unavailable` |
   | `p ≥ apply_p`, issue type `dropped_word` or `number_artifact` | `hold` | `issue_type_capped` |
   | `p ≥ apply_p`, evidence in `apply_evidence` | `apply` | `confident_with_evidence` |
   | `p ≥ apply_p`, evidence `asin_verbatim`/`exact_repeat` not in `apply_evidence` | `hold` | `evidence_excluded` |
   | `p ≥ apply_p`, evidence `none` | `hold` | `no_evidence` |
   | `reject_p < p < apply_p` | `hold` | `uncertain` |
   | `p ≤ reject_p`, `reject_requires_lowercase`, the replacement has an uppercase letter, `p ≥ reject_floor` | `hold` | `capitalised_replacement` |
   | `p ≤ reject_p` | `reject` | `jev_reject` |

   **Fail-closed rule:** nothing but a decoded, in-range answer from the pinned
   model can produce `apply`. `dropped_word` and `number_artifact` can never be
   applied by machine — their best outcome is `hold`. The audio-vote rung
   ("Audio-vote rung" below) can apply a finding this rule held, but only one
   whose latest hold carries such an answer (`p` recorded) and whose reason
   says the model did not lean reject; it never applies a `jev_unavailable`
   hold, and never a `dropped_word` or `number_artifact`. The book-lexicon
   pass ("Book lexicon evidence" below) is bound the same way: it applies only
   a hold with `p` recorded, of a mishearing issue type, never a reject.

**Decide policy.** The decision rule's knobs are the decide policy, and each
decide model has its own — models calibrate differently, so one threshold
cannot serve them all:

| Key | Default | Meaning |
|---|---|---|
| `apply_p` | 0.85 | `p` at or above it may apply (with allowed evidence) |
| `reject_p` | 0.20 | `p` at or below it rejects |
| `apply_evidence` | `[asin_verbatim, exact_repeat]` | the evidence kinds an apply may rest on; a non-empty subset of `asin_verbatim`, `exact_repeat`, `book_lexicon`, recorded in canonical order. `book_lexicon` is a policy kind only (never a stored `evidence` value): it turns on the book-lexicon pass ("Book lexicon evidence" below) |
| `reject_requires_lowercase` | false | a reject also needs a replacement with no uppercase letter, or `p < reject_floor`; otherwise `hold` (`capitalised_replacement`) |
| `reject_floor` | 0 | with `reject_requires_lowercase`, `p` below it rejects whatever the case |
| `lexicon_apply_p` | 0.20 | with `book_lexicon` in `apply_evidence`, a hold the book's lexicon supports applies at `p` at or above it (`lexicon_supported`) |

Validation (fail closed, `decide.ShouldApplyParams.Validate`):
`0 ≤ reject_p < apply_p ≤ 1`; `apply_evidence` non-empty, known kinds, no
repeats; `0 ≤ reject_floor ≤ reject_p`, and `reject_floor` is 0 unless
`reject_requires_lowercase`; `0 ≤ lexicon_apply_p ≤ 1`. Key types and ranges are also checked when a
setting is stored or `MODELS_FILE` is loaded (§2.18, §2.20).

The effective policy (`decide.ResolvePolicy`) is resolved **per key**, each
layer overriding the one below:

1. `earmark decide --policy key=value` — this run only (source `override`);
2. the decide step's pin params — a `model_settings` row's policy keys
   (source `db`), else `MODELS_FILE` `steps.decide.params` (source `env`).
   A row's policy keys replace the env pin's as a set; a row that changes
   the model replaces the pin wholesale (§2.20), so Jev's env policy keys
   never leak onto Clef;
3. the built-in **preset** for the decide model id (provider prefix dropped):
   `jev-*` → `jev`, `clef*` → `clef` (source `preset`);
4. the default above (source `default`). The default was measured on Jev: a
   model with no preset and no keys set decides under it, `earmark decide`
   logs a warning saying so, and the source reads `default` everywhere the
   policy is shown — set the model's policy before a `--yes` run.

The presets, and the measurement behind them (2,000 held findings scored by
both models, 446 of them labelled from context):

| Preset | Policy | Evidence |
|---|---|---|
| `jev` | the default: `apply_p` 0.85 with either evidence kind, `reject_p` 0.20 | at `p ≥ 0.85` with evidence Jev made 27 applies over the 2,000, 100% precision (the old 0.95 threshold left them held). Jev never rejects usefully below its minimum `p` of 0.20, so `reject_p` stays 0.20 |
| `clef` | `apply_p` 0.85 with `asin_verbatim`, or `book_lexicon` at `lexicon_apply_p` 0.20; `reject_p` 0.20 with `reject_requires_lowercase` and `reject_floor` 0.10 | on `asin_verbatim` alone 26/26 applies at `p ≥ 0.85` were good; Clef over-scores `exact_repeat` (intentional repetition), so that kind is excluded. Its rejects are safe only for an all-lowercase replacement or `p < 0.10` (55 such rejects, 96% junk); a capitalised low-`p` replacement — usually a name Clef does not know — holds. With a book lexicon, 500 of 503 labelled findings the lexicon rule supports are right, and Clef's `p` does not separate right from wrong among them (86 of 87 v1 lifts below `p` 0.40 were right), so `lexicon_apply_p` sits at `reject_p` ("Book lexicon evidence" below) |

The policy is part of the decide recipe's params, so a policy change is a new
recipe, and `current_recipes` follows the resolved policy (`decide.CurrentRecipe`).
The `fn_calls` cache is keyed by function, prompt, model and input — not
params — so re-deciding under a new policy is served from the cached answers
(only failed calls are asked again). A dry run resolves exactly like `--yes`,
so `earmark decide --model clef:27b --sample N --dump F` reports Clef's
outcomes under Clef's policy. The report prints a `policy:` line (JSON
`policy`, `policy_source`); `earmark models` and the Models page show the
effective policy and its source (e.g. `db (reject_floor) over preset clef`).

**Recipe params.** The decide policy (`apply_p`, `reject_p`,
`apply_evidence`, `reject_requires_lowercase`, `reject_floor`),
`phonetic_min_sim` (rung 0's sound-alike threshold, 0.67), `evidence_rule`,
`rung0_version`, the context sizes (`context_words` 25, `neighbour_words` 20,
`fallback_words` 25) and the relevance caps (`max_relevant_sentences` 4,
`max_relevant_runes` 600, `max_sentence_runes` 200, `clip_words` 12) and the
spelling pass (`spelling_rule` `one_spelling@v1`, `spelling_min_pilot` 3) and
the lexicon pass (`lexicon_rule` `lexicon_words@v2`, `lexicon_apply_p`) are all
params of the decide recipe (§1.9), so changing any of them yields a new
recipe. Params must satisfy the policy rules above and
`0 < phonetic_min_sim ≤ 1`. *History:* `apply_p` was 0.95 until the
per-model policy; the new default re-decides the held backlog under a new
recipe.

**Outcome** (what a decision record persists): finding id, decision, reason,
retryable flag, `p` (absent when the model was not asked or gave no usable
answer), evidence kind, the rung-0 verdict (reason, span, evidence text), the
chunk hash decided on, the `fn_calls` row id and the recipe that row was
stamped with, the answering model and whether the answer was a cache hit —
and, for reporting, whether the model was asked, the error class of a
`jev_unavailable` hold, and the call's latency, tokens and cost (zero on a
cache hit). The
decision itself is attributed to the evaluator's decide recipe
(`decide.Evaluator.Recipe`: should_apply, the pinned model, these params) for
every outcome, including rung-0 rejects and holds that made no call; its
decision and evidence values are the `db.Outcome*`/`db.Evidence*` vocabulary
`db.ApplyDecisions` records. Reason and evidence values are a
data contract: new ones may be added, existing ones are never renamed.

**Reads.** `db.GetTranscriptSegments` (at most 32 transcripts per call) and
`db.GetBookRecords` (at most 256 book dirs per call) are read-only, batched and
bounded; neither writes.

#### `earmark decide` (dry run)

`earmark decide [--sample N] [--seed S] [--book X] [--issue-type T]
[--concurrency 4] [--json] [--calibrate] [--rung0-only] [--dump FILE]` runs the pipeline above on a sample
and reports what a full run would do. **It decides nothing**: no
`finding_events`, no state change, no `decided_by`. Its only writes are the
decide recipe row (`recipes`, via `decide.Evaluator.Recipe`) and one `fn_calls`
row per model call — which is the point: the later full run over the same
findings is served from the cache. `--yes` decides and writes (below). Requires
`AI_ROLES.decide` bound to a `systemone` endpoint (or a `decide` model setting,
§2.20); otherwise it exits 2 with a clear error. The model asked is the decide
step's effective model: `--endpoint`/`--model` for the run, else the
`model_settings` row, else the endpoint's `model` — any pinned version. The
built-in `jev-1.13.0` (route prefix and case ignored) is asked verbatim, so
its recipe is unchanged; any other model, and the decide pin's
`expected_model`/`revision`, is another decide recipe. It does not take the
GPU phase gate (System One is hosted).

- **Selection** (read-only, `db.DecideSample`): `origin = 'judge'`,
  `patch_state = 'proposed'`, anchored (`anchor_offset` and
  `chunk_text_sha256` NOT NULL), optionally one book (`file_path ILIKE`) and
  one issue type; ordered `md5(id::text || seed), id`, limit `--sample`
  (1–10,000, default 100). The same seed over the same backlog picks the same
  findings.
- **Loading**, per transcript batch (≤ 32 transcripts): segments
  (`GetTranscriptSegments`), pristine chunks with their other proposed anchored
  judge findings and their accepted/applied overlay (`db.DecideChunks`, ≤ 512
  chunks per call) and catalogue records (`GetBookRecords`). Rung 0 runs per
  chunk over the sampled findings **plus** the chunk's unsampled proposed
  findings, so grouping and dedupe resolve exactly as a full run would. A sampled finding
  whose chunk no longer exists is `chunk_changed`.
- **Model calls** through `internal/fn` with at most `--concurrency` (1–64,
  default **4**) in flight; a rung-0 failure makes no call. 4 is the knee for
  a decision model served locally, which answers one call at a time: measured
  against `clef:27b` (Ollama, one loaded model, through LiteLLM), 1 in flight
  gave 3.3 calls/s, 2 gave 4.5, 4 gave 4.64, and 8, 16 and 32 gave 4.63–4.66
  with p50 latency rising from 0.9 s (4 in flight) to 1.7 s (8) to 6.8 s (32) —
  past 4 calls only queue. The default does not change a decision: concurrency is not a recipe
  param, and every call is independent of its neighbours. Raise it for an
  endpoint that serves calls in parallel.
- **Cold start.** A local decision model is unloaded after its keep-alive
  (`OLLAMA_KEEP_ALIVE=5m`), and loading `clef:27b` takes about 15.4 s — longer
  than the 15 s System One call timeout (§2.14). Left alone, the first calls of
  a run would time out and be recorded as `jev_unavailable` holds while the
  model loaded. So until the first System One call of a run has returned —
  answered or failed — every call gets `decide.ColdStartTimeout` (2 min)
  instead of 15 s (`decide.AskerFromConfig`, `earmark decide` and `--yes`
  alike); after it, the ordinary timeout applies again. This is a longer
  timeout, **not a warm-up call**: no request is made that is not a finding's
  own, so nothing extra is logged in `fn_calls`, cached, counted in the report
  or ticked as an outcome; the requests, cache keys, recipe, policy and
  outcomes are exactly those of a run without it. An endpoint that never
  answers costs one cold timeout, once. It does not re-arm if the model is
  evicted mid-run (a game starting and the GPU arbiter parking it): those calls
  time out at 15 s as before and are retried by the next run.
- **Report** (text, or `--json`; aggregates, except the per-group and
  per-conflict lines of "Agreeing and conflicting findings"):
  outcome classes `apply` / `hold` / `reject` / `duplicate` / `reanchor` — a rung-0
  `chunk_changed` or `anchor_missing` is reported as **reanchor needed**, not a
  reject; outcome × issue type × evidence; decision reasons and rung-0 reject
  reasons; a ten-bucket histogram of `p`; model calls asked / answered /
  unavailable (by error class) / cache hits; latency p50/p95 over uncached
  calls; tokens and cost; and a **projection**: each issue type's outcome
  rates × that issue type's count in the whole scope (`db.DecideBacklog`, an
  aggregate), plus projected calls and cost at the sample's cost per uncached
  answered call. Issue types absent from the sample are reported as
  unprojected. When the lexicon pass ran, a `lexicon pass` line (JSON
  `lexicon`: books, with_lexicon, checked, supported, lifted by prior reason,
  below_p, rejected_supported, verdicts; "Book lexicon evidence" below).
- **`--calibrate`** samples findings a person already decided — `decided_by
  LIKE '<actor>:%'` for each `--human` prefix (default `mcp`, the review
  surface; `--human mcp,cli` adds CLI decisions; `jev`/`revert` are refused),
  `patch_state` `accepted`/
  `applied` (human accept) or `rejected` (human reject), same anchoring rule —
  and runs the same evaluator (still a dry run; the calls are real and
  cached). It reports the human × outcome matrix, apply precision (applies a
  human accepted ÷ applies), apply recall (÷ human accepts), reject precision
  (re-anchor cases excluded) and hold rate, and a `phonetic_min_sim` sweep
  (0.55, 0.60, 0.67, 0.75, 0.85): rung 0 is re-run **offline** at each value
  and each finding re-decided with the `p` already obtained — no new model
  call — so a finding that passes only below the run's threshold is counted
  *unasked*.
- **`--rung0-only`** (replay): the same selection, loading, rung 0 and
  dedupe, then text evidence for each pass — and nothing else. No model call,
  no `recipes` row (the recipe id is computed, not registered), no `fn_calls`
  read or write: the run is read-only, and needs no `AI_ROLES.decide`. The
  report's classes are `rung0_pass` / `reject` / `reanchor` with the rung-0
  reject reasons and the projection; with `--calibrate`, rung-0 passes and
  rejects per human label and the threshold sweep. Two builds over the same
  `--seed` compare rung-0 versions on the same findings. *Side effect:* like
  every `earmark` command that opens the database, it runs `db.New`, which
  applies pending goose migrations (§1.8) — a no-op when the schema is
  current, so point a replay at a database already on this build's schema.
- **`--dump FILE`**: one JSON line per sampled finding, sorted by finding id
  — `finding_id`, `issue_type`, `judge_model` (`resolved_model`, else
  `model`), `confidence`, `patch_state`, `original`, `replacement`, `rung0`
  (`pass`, `reason`, `evidence`), `class`, and for a rung-0 pass `evidence`
  plus, when the model was asked, `outcome`, `reason` and `p`; `duplicate_of`
  for a duplicate, `overlap_winner` for an `overlap_dup` loser,
  `conflicts` (the overlapping candidates ranked by `p`), and `detail` (what
  `finding_events.detail` would record — the spelling or lexicon pass's
  object). Unlike the
  report it holds finding ids and text; it is a local measurement file. It
  works with or without `--rung0-only`, is removed if the run fails, and like
  `--rung0-only` is dry-run only.

#### `earmark decide --yes` (full run)

`earmark decide --yes [--limit N] [--shard i/N] [--batch 20] [--max-accepts N]
[--book X] [--issue-type T] [--concurrency 4] [--json]` decides every finding
in scope and writes the decisions (`decide.Apply`). `--sample`, `--seed` and
`--calibrate` are dry-run only; `--limit`, `--shard` and `--max-accepts` need
`--yes`.

- **Recipe.** `decide.Evaluator.Recipe` is registered once at startup, outside
  any batch transaction (keeping the recipes → findings → chunks lock order).
  Every decision and state change is attributed to it: `decided_by` and the
  event `actor` are `jev:<recipe_id>`.
- **Work list** (`db.DecideWork`, read-only, keyset-paged in finding-id order,
  500 per page): anchored judge findings that are `proposed`, or
  `accepted`/`applied` by **another** decide recipe (`decided_by` `jev:<other>`
  — the re-check below; a person's accept is never re-checked), whose latest
  **unrevoked** `decision` event is absent, by another recipe, this
  recipe's `jev_unavailable` hold, or this recipe's `overlap_pending` hold
  whose winner has left `proposed`. Every other verdict of this recipe is final:
  **a re-run asks nothing again** except holds where the model was
  unavailable. `--book` / `--issue-type` narrow it; `--shard i/N` keeps
  transcripts with `hashtext(transcript_id) mod N = i` (folded non-negative),
  so N runners partition the work by transcript.
- **Compute, then write.** Per page, a compute phase with **no transaction
  held** — loading, rung 0, evidence and the model calls (cached in
  `fn_calls`) — then a write phase of short transactions, one per `--batch`
  transcripts (1–500): `db.ApplyDecisions` for proposed findings,
  `db.ApplyRecheckDecisions` for re-checks. Each locks its findings `FOR
  UPDATE SKIP LOCKED` in id order, then their chunks `FOR SHARE`, and drops
  (as *skipped*, decided again next run) any finding another writer holds —
  a reviewer, `earmark reanchor`, another shard — or no longer in scope, or
  whose chunk's pristine text no longer hashes to what the model saw. No
  network I/O happens while a lock is held.
- **Lock conflicts.** A batch transaction Postgres aborts as a deadlock
  victim (`40P01`) or a serialization failure (`40001`) is rolled back and run
  again from the start — re-locked, re-checked — up to 3 attempts with
  jittered backoff (25–50 ms, then 50–100 ms), each retry logged at Warn.
  Only the attempt that commits is written and counted, so a retry never
  writes a batch twice or skews the counts and `--max-accepts`. After the
  third failure, or on any other error, the run fails as before: earlier
  batches stay committed, the run's `step_runs` row ends `failed`, and the
  next run picks up the rest. The usual partner is the worker clearing
  `embedding_stale` on chunks this run just flagged; it locks a transcript's
  flagged chunks in chunk-id order (`ClearEmbeddingStale`, §2.17 "The
  watermark"), the order this write takes them `FOR SHARE`, so the two
  normally queue rather than deadlock.
- **What is written.** Every decision is a `decision` event (outcome, reason,
  `p`, evidence, `fn_call_id`, chunk hash, related finding). apply → `accepted` (its chunk
  flagged `embedding_stale`; the next rebuild replays it and marks it
  `applied`), reject → `rejected` (rung-0 rejects and `overlap_dup` losers
  included), hold → stays `proposed` (`overlap_pending` losers included),
  duplicate → `duplicate` of its representative — written only with the
  representative locked `FOR SHARE` and still a live fix (`proposed`,
  `accepted` or `applied`; `SKIP LOCKED`: a representative another writer
  holds, e.g. an undo, or one rejected meanwhile makes its duplicates
  *skipped*, grouped again next run). A rung-0 `chunk_changed` / `anchor_missing` is **not written**
  (re-anchoring's job). `proposed → applied` stays illegal: only a rebuild
  applies.
- **`--limit N`** stops after N findings; **`--max-accepts N`** stops after N
  accepts, leaving further applies undecided (no event) for the next run.
  Each accept re-embeds its **whole transcript** on the next rebuild, so
  accepts spread over many transcripts approach a full-library re-embed; the
  rebuild pass runs before new-transcript embedding each cycle and idles in
  the `transcribe` phase. Bound runs with these flags and run the backlog in
  an idle or analyze window.
- **Report**: the dry run's sections plus what was written — accepted,
  rejected, held, duplicates, re-check kept / held for review / reverted, skipped,
  re-anchor needed, over `--max-accepts` — and the undo command.
- **Live progress** (§1.10): the run's `step_runs` row carries the work-list
  size as its total (capped by `--limit`), one tick per decided finding with
  its outcome, the spend, and the phase — which page, and whether it is
  asking the model or writing batch i/n. Progress is written by its own
  goroutine on its own pooled connection, never inside a batch transaction. Watch it on the Pipeline or Models
  page, or `GET /api/v1/runs`.
- No GPU phase gate (System One is hosted).

#### Re-check under a new decide recipe

When the current decide recipe changes (a threshold, the prompt, the model),
`--yes` also re-decides what an older recipe did: its holds (still
`proposed`) and its accepts (`accepted`/`applied` with `decided_by`
`jev:<old>`). For an accept (`db.ApplyRecheckDecisions`):

| New verdict | Effect |
|---|---|
| apply | decision recorded; the fix stays |
| hold | decision recorded; the fix stays and is counted *held for review* |
| reject | decision recorded; the fix is undone — `accepted → rejected`, `applied → reverted` (chunk flagged) — as `jev:<new>` |

A person's accept is never re-checked, and a recipe never re-checks its own —
"its own" includes every recipe **equivalent** to it (§1.9 "Equivalent
recipes"): a release changes neither the decide recipe nor, for a format-1
recipe of the same configuration, what counts as decided. Only a change to
`step_version`, the prompt, the model or a param (thresholds, `rung0_version`,
…) starts a re-check.

#### Agreeing and conflicting findings

Re-judging the library under a new propose recipe proposes many fixes an
older recipe already proposed. Agreement is not a reason to reject, and two
findings of the same fix must not be decided (and applied) twice. Per chunk,
after rung 0's per-candidate checks and before its dedupe (`decide.groupChunk`,
`decide.RankConflicts`; step_version 3):

- **Grouping.** Members are the chunk's accepted/applied findings whose
  correction resolves on the chunk text, and its **proposed** candidates whose
  span rung 0 located (a pass, or a failure on what the finding claims — shape,
  issue type — not on its anchor; a `cosmetic_only` edit, a case-only change
  or a no-op, is no fix and agrees with nothing). Two members agree when they
  have the same stored `correction_key` (chunk revision + normalised original +
  normalised correction, §2.15 "Lineage"), the same **exact** correction
  (whitespace collapsed and trimmed as in the key, but case kept — the key
  folds case, and `Frodo` and `frodo` are different corrections that
  conflict and are ranked by `p`), **and** the same resolved span. A rejected finding is never a member: already-rejected
  findings stay rejected and out of scope (the work list never selects them);
  `correction_key` links them to a re-proposal for reporting only.
- **Representative**, by the first criterion the members differ on:
  accepted/applied (the fix is already in the overlay) › an **existing
  representative** — some finding is already its duplicate, or its latest live
  decision is by this run's recipe or one equivalent to it (§1.9; so a re-run
  never flip-flops) › passes rung
  0 (the same fix labelled with an issue type rung 0 cannot vet loses to one it
  can) › proposed by the **current propose recipe** (`current_recipes`, or an
  equivalent recipe) › newest (`created_at`) › lowest id. The report names the
  criterion.
- **Duplicates.** Every other proposed member becomes a duplicate: a
  `decision` event with outcome `duplicate`, reason `duplicate`,
  `related_finding_id` = the representative, and the move `proposed →
  duplicate` with `duplicate_of` = the representative (transition reason
  `duplicate`), as `jev:<recipe_id>`. No model call; never applied; never a
  rejection. Only the representative is decided (and, on apply, replayed).
  When the run's finding is grouped with proposed findings outside its page or
  sample, `--yes` records those duplicates too, so a later page never decides
  the same fix again.
- **Conflicts.** Different fixes to overlapping text (passing candidates that
  are not duplicates and not refused `overlaps_overlay`) are **all asked**,
  including competitors outside the run, and ranked by the decide model's `p`
  (Clef is local and free) — then judge confidence, then finding id. A member
  the decision rule rejects on its own `p` keeps that reject and is not
  ranked; the others are ranked among themselves, so two overlapping fixes
  are never both kept because a rejected third sat between them. The highest
  is kept (decided on its own `p`); a candidate that overlaps a kept one
  **follows its winner's decision**:
  - winner **applies** → the loser is rejected `overlap_dup`, with its own `p`
    and `related_finding_id` = the winner — **only if the winner's accept is
    written in the same transaction** (`DecisionEvent.RequiresAccepted`).
    When it is not — capped by `--max-accepts`, skipped (locked, chunk
    changed), or the winner is a competitor outside the run, decided on its
    own page — the loser is held `overlap_pending` instead: never rejected for
    a fix that is not in;
  - winner **held** → the loser is held too, reason `overlap_pending`,
    `related_finding_id` = the winner.

  The work list decides an `overlap_pending` loser again unless its winner is
  still `proposed` **and held by this recipe**: once the winner is applied,
  rejected or archived — or was never decided under this recipe (capped,
  skipped, out of the run's scope) — the conflict is re-ranked; while this
  recipe holds the winner, a re-run does not touch the loser (no flip-flop).

  A competitor outside the run is asked only to rank (counted in the report's
  model calls as `conflict_asks`) and decided on its own page. If any member
  got no usable `p` the set is **unranked**: no member is applied (an apply
  becomes a retryable `jev_unavailable` hold) and the set is ranked again next
  run. A member whose call keeps failing therefore keeps its set unranked and
  is re-asked every run, like any `jev_unavailable` hold (errored calls are
  never cached); nothing in the set is applied meanwhile. A `--rung0-only`
  replay ranks nothing: conflicting candidates stay rung-0 passes. The
  calibration sweep re-runs grouping and dedupe at each threshold but does
  not re-rank conflicts.
- **Undo: duplicates follow their representative.** `earmark decide revert`
  moves each representative's duplicates with it, whichever recipe grouped
  them, attributed to the undo of the recipe being reverted
  (`revert:jev:<recipe>`):
  - representative taken **out of the overlay** (`accepted → rejected`,
    `applied → reverted`) → its duplicates are **rejected** (`duplicate_of`
    cleared, transition reason `duplicate_of_reverted`, their `duplicate`
    decisions revoked, and a `reject` decision, reason
    `duplicate_of_reverted`, `related_finding_id` = the representative). The
    undo sticks: re-running the recipe does not bring the fix back through a
    duplicate;
  - representative **returned to proposed** (`rejected → proposed`,
    `reverted → proposed`) → its duplicates, and the findings an earlier undo
    rejected `duplicate_of_reverted` naming it, return to `proposed` (reason
    `duplicate_released`, their decisions revoked), so they are decided again;
  - a duplicate the reverted recipe grouped whose representative the undo
    does not move returns to `proposed`.

  Representatives are undone before duplicates, so this holds across revert
  batches. Undoing again never undoes the undo's own decisions.
- **Report.** The class `duplicate` sits beside apply/hold/reject/reanchor
  (and is projected); `grouping` counts groups, duplicates, conflict sets,
  ranked members, `overlap_dup` losers, `overlap_pending` losers and unranked
  sets. A dry run also lists
  each group (representative, its state and criterion, the fix, the
  duplicates) and each ranked set (each fix with its `p`, kept or
  `overlap_dup → winner`) — the only finding ids in the report. `--dump` adds
  `duplicate_of`, `overlap_winner` and `conflicts`.
- **Models page.** `decided_by` stays `jev:<recipe_id>` — the automated decide
  recipe, whatever its model — and the page labels the decide step's
  decisions by the recipe's `model_alias` (§2.12.1), so a Clef decision is
  never shown as Jev.

#### One spelling per book

A book spells each name one way. The judge, deciding chunk by chunk, does not:
in the 10 pilot books (measured 2026-11-05, 4,431 proposed findings) it
proposed "terrillyn" as both `terrin` and `terrilyn`, and "ilmus" as `ilmas`
and `ilmis`. Applying each on its own `p` leaves the book with two spellings.
The spelling pass (`decide/spelling.go` over the pure `internal/spelling`;
rule `one_spelling@v1`, decide `step_version` 4) runs after `should_apply`
and **before** conflicts are ranked, in the dry run and `--yes` alike. It
works only from the findings and the transcripts — no name list, no name
extraction, no word-type classification, no ebook, no web search.

- **Core.** A finding's core is its differing words: both sides lower-cased
  into word tokens (Unicode letters and digits, `’`→`'`, a possessive `'s`
  dropped), the common leading
  and trailing tokens removed (decide's `diffWindow`). A finding has a core
  only when each side is 1–2 tokens, they differ, and they sound alike
  (`phonetic.SoundAlike`, 0.67); anything else is ignored by the pass.
- **Groups.** The book (`filepath.Dir(file_path)`; files in a sub-directory
  of it are another book and excluded) is modelled once per run from its live
  findings — `proposed`, `accepted`, `applied`, not superseded, not
  duplicates (`db.SpellingFindings`). A book over a read cap (50,000
  findings, 5,000 pilot rows, 200,000 chunks; `db.ErrSpellingCapExceeded`)
  is **skipped**: logged, counted in the report's `spelling_skipped_books`,
  its findings decided as if the pass did not exist; the run goes on.
  Cores are keyed by the unbounded Double Metaphone primary code of their
  letters (`spelling.MetaphoneKeyer`, behind a `Keyer` interface), and each
  finding unions its two keys (union-find), so a group is every spelling
  connected through a finding. A core with no code gets a key of its own.
- **Contradiction.** A group is contradictory when its findings target two
  or more distinct spellings, or one finding goes A → B and another B → A.
  Findings **this run** rejects (on `p` or at rung 0) are left out, so a junk
  A → C at p = 0.02 does not hold a good A → B; the book's findings outside
  the run count as stored. "This run" spans every page of a `--yes` run (the
  rejected set accumulates page by page). **Order asymmetry:** `--yes`
  decides `workPage` (500) findings at a time in finding-id order and writes
  each page before the next, so a junk A → C that is rejected only on a
  *later* page cannot un-hold an A → B already held on an earlier page (a
  recipe's holds are final). A paged `--yes` run can therefore hold more than
  the dry run, which decides its whole sample at once — never apply more. On
  a book whose work fits one page the two agree exactly. Not made
  order-independent because that would mean evaluating every page of a book
  before writing any, which the paged, resumable `--yes` loop does not do;
  the extra holds are revisited under the next recipe.
- **Strong spelling** (exactly one, else none):
  1. `applied` — the one target of the group's **applied** findings (applied
     findings that disagree: no strong spelling, and the pilots are not
     consulted);
  2. else `pilots` — the spelling that at least two pilot models'
     transcripts of the book (`pilot_texts`, scope `full`, the newest
     row per track and model) each contain at least `spelling_min_pilot` = 3
     times, while **no other spelling of the group occurs in any pilot**.
  Production counts (`COALESCE(source_text, text)` of the book's chunks) are
  recorded, never decided on: the production text is what is being
  corrected. Unigram and bigram counts are taken only for the group
  spellings, row by row, keeping no text (every read is LIMITed).
- **Transform.** Only an `apply`, or a hold whose reason is in
  `AudioApplyHoldReasons` (`uncertain`, `no_evidence`, `evidence_excluded`),
  on a rung-0 pass with a core in a group, is looked at. Rejects, duplicates,
  rung-0 failures and every other hold (`jev_unavailable`,
  `issue_type_capped`, `capitalised_replacement`, `overlap_pending`) are
  untouched and get no detail.

  | Group | Finding targets | Outcome |
  |---|---|---|
  | strong spelling | the strong spelling | unchanged — except a `no_evidence` hold when an **applied finding of the same pair** (this original core → the strong spelling) established it: **apply** `spelling_established` |
  | strong spelling | another spelling | **hold** `spelling_off_established` |
  | no strong, contradictory | — | **hold** `spelling_conflict` |
  | no strong, consistent | — | unchanged |

  Promotion needs the exact pair, not just the group: a shared Metaphone key
  is not enough (`right`, `write`, `rot`, `root` all key `RT`, so an applied
  `right → write` never promotes `rot → write`). A hold from the pass keeps the finding's `p`, is not retryable, and names
  the reason it replaced (`detail.prior_reason`). A promotion keeps evidence
  `none` (the column's CHECK) and records the applied spelling in `detail`.
  **Pilot agreement never promotes** — the pilots agree on phonetic
  misspellings of invented names (Fifth Season "shafa" for Schaffa, "nasun"
  for Nassun; Catch-22 "peckham" 119/121 times for Peckem), so it may only
  settle a contradiction in favour of the agreed spelling (proposals toward
  it are not held for conflict) and hold proposals away from it.
- **Conflicts run after.** `resolveConflicts` sees the pass's outcomes: a
  winner the pass held holds its losers `overlap_pending`; a loser of an
  applying winner is still rejected `overlap_dup`. Duplicates follow their
  representative as before.
- **Detail** (`finding_events.detail`, migration 19; one object on every
  outcome the pass looked at): `{"rung":"spelling","rule":"one_spelling@v1",
  "group":[…],"spellings_total":n,"targets":[…],"original":"ilmus",
  "target":"ilmis","contradictory":true,"strong":"ilmas",
  "strong_source":"applied|pilots|","counts":{"ilmas":{"applied":1,
  "pilots":{"<model_id>":4},"production":0},…},"action":
  "kept|promoted|held_off_established|held_conflict","prior_reason":"…"}`.
  `group` lists at most 12 spellings (the finding's two, the strong one and
  the targets first); `counts` covers those listed; `targets` and
  `contradictory` are the run's view (its rejects left out). `action`
  records **only the spelling pass's step**: conflict ranking runs after it
  and may still make the outcome an `overlap_dup` reject or an
  `overlap_pending` hold — the event's `outcome`/`reason` are final, `action`
  is not.
- **Measured** (10 pilot books, 2026-11-05, this grouping): 235
  contradictory groups holding 2,543 of the 4,431 proposals (proper nouns
  only: 94 groups, 1,165 proposals). An applied spelling: 136 proposals
  toward. Pilot strong spellings by N (all issue types; groups / proposals
  toward / away):

  | N | groups | toward | away |
  |---|---|---|---|
  | 1 | 460 | 514 | 305 |
  | 2 | 280 | 383 | 196 |
  | 3 | 222 | 340 | 172 |
  | 5 | 152 | 289 | 126 |
  | 10 | 101 | 246 | 93 |

  N = 3 (`spelling_min_pilot`) is chosen: N = 1 and 2 nearly double the groups
  on one or two chance occurrences, while past 3 the groups fall off faster
  than the proposals they settle.
- **What is wired, what is provided.** Wired: the pass in `DryRun` and
  `Apply`. **Not** wired: the audio-vote rung (`--audio-vote`) re-runs rung 0
  via `prepareWith` and never calls the pass; it is covered indirectly —
  `asr_agree` lifts only a hold whose reason is in `AudioApplyHoldReasons`,
  and the `spelling_*` reasons are not, so a finding the pass held is vetoed
  (`asr_agree_vetoed`). Running the pass inside the audio rung itself is a
  follow-up once the parallel audio-vote change lands. Provided, not wired:
  `decide.EstablishedSpellings` / `spelling.Book.EstablishedSpellings` (a
  book's strong spellings) for a future context consumer; the
  `should_apply` state is unchanged (that would be `should_apply@v3`, and the
  state never states evidence).
- **Known limitation.** `db.DecideWork` treats a recipe's holds as final (it
  retries only `jev_unavailable` and settled `overlap_pending`), so a
  `spelling_*` hold is revisited only under the next decide recipe — not when
  a later apply settles the book's spelling. The book model is a snapshot at
  its first use in a run: decisions written by earlier pages of the same run
  are not seen.
- **No migration.** Reasons are text; `detail` exists since migration 19.

#### Book lexicon evidence

The decide model holds most corrections of invented names: it has never seen
"Glaedr" or "orogenes", so its `p` sits in the uncertain band, and the
catalogue record rarely names them (`asin_verbatim`). The book's lexicon
(§2.21) does: a correction that turns a misheard span into a word the lexicon
spells is a correction toward the book's own spelling. The **lexicon pass**
(`decide/lexicon.go` over the pure `internal/lexmatch`; rule
`lexicon_words@v2`, decide `step_version` 5) runs after the spelling pass and
**before** conflicts are ranked, in the dry run and `--yes` alike, only when
the policy's `apply_evidence` includes `book_lexicon` (the `clef` preset does;
`jev` and the default do not). The lexicon is evidence, not a model input:
the `should_apply` state is unchanged.

- **Lexicon.** Per book dir, the book's current lexicon (§2.21,
  `db.CurrentBookLexicon`), read once per run at first use (a snapshot); a
  book with none is skipped, a read error fails the run. Its words are every
  term's and alias's written form split into word tokens (as the spelling
  pass's core: lower-cased, `’`→`'`, possessive `'s` dropped), keeping words
  of ≥ 3 letters that are not function words; `sounds_like` is never read.
- **Rule** (`lexmatch.Vocab.Check`, verdicts in order):
  1. `no_hunk` — the differing words (common leading and trailing words
     dropped) are not 1–2 words on each side, or the sides are equal. Long
     rewrites are left to the model: a 6-word span that fixes one name can
     leave another wrong one in place;
  2. `added_not_lexicon` — a word the correction adds is not a lexicon word;
  3. `removed_lexicon` — a word it removes is a lexicon word (the book
     already spells it that way: "sanze" → "sanzed");
  4. `removed_function_word` — a word it removes is a closed-class function
     word ("and her" → "Ender": a real phrase, not a mishearing);
  5. `removed_derived` — a word it removes is an added word (≥ 4 letters)
     plus a derivational suffix (`ian`, `ean`, `an`, `ese`, `ish`, `ic`,
     `ite`, their plurals, or `n`/`ns` after a vowel): "trantorian trader" →
     "Trantor trader" and "zimiamvian caravel" → "Zimiamvia caravel" undo a
     right adjective;
  6. `added_common_only` — every added word is common English ("hold" →
     "old" on the strength of an alias "Old Sanze"; "kink" → "king" from
     "Lord … King");
  7. `kept_unknown_word` — a word the correction keeps (every replacement
     word outside the added ones, ≥ 3 letters, no digit, not a function word)
     is neither a lexicon word nor English, accents folded on both sides
     (NFD, combining marks dropped: "hurin" matches "Húrin"): "aragon
     protested but bromm was firm" → "eragon … bromm" fixes one name and
     leaves another misspelt;
  8. `supported`.

  Two embedded, fixed lists, both from SCOWL 2020.12.07 (english, american
  and british word lists, lower-cased, possessive `'s` dropped; SCOWL's
  notice is in `NOTICE`); nothing is fetched at run time. **Common** English
  (`internal/lexmatch/commonwords.txt`, 11,112 words) is sizes 10 and 20,
  apostrophe entries dropped. **English** (`englishwords.txt`, 68,783 more
  words) adds sizes 35 to 60 and the English contractions — 60 is SCOWL's
  recommended spell-checking size. A change to either list, the suffixes,
  the function words or the tokens bumps `lexicon_rule`. Removed
  words that are common content words are allowed on purpose: the ASR maps
  an invented name onto the nearest real word ("origins" → orogenes, "hell
  grind" → Helgrind), and those are most of what the lexicon fixes.
- **Transform.** Only a rung-0 pass of issue type `misheard_proper_noun`,
  `misheard_word` or `homophone` with `p` recorded is looked at. A hold with
  reason `uncertain`, `no_evidence`, `evidence_excluded`,
  `capitalised_replacement`, `spelling_conflict` or `spelling_off_established`
  (`decide.LexiconLiftReasons`) that the lexicon supports, at
  `p ≥ lexicon_apply_p`, becomes **apply** `lexicon_supported`, not
  retryable. Everything else is untouched: rejects (a supported `jev_reject`
  is only counted), applies, duplicates, rung-0 failures, `jev_unavailable`
  (no `p`), `issue_type_capped`, `overlap_pending`. The spelling holds are
  liftable because the spelling pass guards against two spellings of one
  name, and a target the lexicon prints is the book's spelling.
- **Recorded.** Evidence stays `none` (the column's CHECK allows only the
  text kinds; `book_lexicon` is never stored), reason `lexicon_supported`,
  and `finding_events.detail`: `{"rung":"lexicon","rule":"lexicon_words@v2",
  "lexicon_id":n,"added":[…],"removed":[…],"terms":[…],"prior_reason":"…",
  "spelling":{…}}` — `terms` the lexicon terms the added words come from,
  `spelling` the spelling pass's detail when it had held the finding. The
  lexicon id is in the detail, not the recipe: a regenerated lexicon does
  not mint a recipe.
- **`lexicon_apply_p`** (default 0.20). Clef's `p` does not separate right
  from wrong lexicon-supported fixes (pilot lifts by `p` bucket: 0.1–0.2 6,
  0.2–0.3 22, 0.3–0.4 61, 0.4–0.5 271, 0.5–0.6 1,335, 0.6–0.7 624, 0.7–0.8
  385, 0.8–0.9 344, ≥ 0.9 19; 86 of the 87 below 0.40 hand-checked right),
  so the bar is where the model stops leaning reject: `reject_p`. A
  capitalised hold (`p ≤ 0.20`, kept from a reject only by its case) lifts
  only at exactly the bar; lower `lexicon_apply_p` to lift those.
- **Conflicts run after.** A lifted finding is ranked like any apply: an
  overlapping fix with a lower `p` loses `overlap_dup` when the winner applies,
  and a lifted finding can itself lose to a higher-`p` fix (or be held
  `overlap_pending`).
- **Report** (`lexicon`, when the pass ran): books with an eligible finding,
  those with a lexicon, findings checked, supported, lifted by prior reason,
  `below_p`, `rejected_supported`, and the verdict counts.
- **Measured** (prod, dry runs 2026-12-19, `clef:27b`, the `clef` preset,
  rule v2).

  | Scope | Findings | Before apply / hold / reject | After | Lifted |
  |---|---|---|---|---|
  | 10 pilot books, every proposed finding | 6,102 | 0 / 6,101 / 1 | 2,895 / 3,051 / 156 | 3,022 |
  | library `--sample 2000` (142 of 142 books with a lexicon) | 2,000 | 0 / 2,000 / 0 | 670 / 1,295 / 35 | 702 |

  The new rejects are `overlap_dup` losers to a lifted fix. Precision, rule
  by rule against labelled findings and the books' stored lexicons:

  | Label set | Supported: right / wrong / unsure | Held: right / wrong / unsure |
  |---|---|---|
  | blind gold set: 300 library-random findings a v1-style rule supported, 72 books (291 with a stored lexicon) | 272 / 0 / 1 | 9 / 8 / 1 |
  | hand-checked v1 lifts (100 random pilot, all 87 below `p` 0.40, 40 library, 25 from newly stored lexicons; 242 with a stored lexicon) | 228 / 2 / 0 | 11 / 1 / 0 |

  Together 500 of 503 supported are right (99.4%, an unsure counted wrong).
  Still supported and wrong: "coroned" → Corinius where *The Worm Ouroboros*
  means Corund, and "silmarilli" → silmarils where the book prints
  Silmarilli; unsure: "palace" → Pallas (the word occurs literally in that
  book). Held and wrong under v1: partial fixes leaving another misspelt
  name (`kept_unknown_word`: "bromm" twice, "wenus", and "doris" / "chiang"
  where the book's names are Dors and Shi Qiang), derived forms
  (`removed_derived`: Trantorian, Zimiamvian), "cap'n" → captain
  (`added_common_only`), and "annie" → anna (held only because the span also
  keeps "claire", which no list knows — incidental). v1 → v2 held 40 pilot
  and 6 library lifts; of the 44 v1 lifts the rule now holds, about 30 keep
  a misspelt name (Fadawa, Odre, O'Dreide, Sapphira, Vardon) and about 14 are
  right fixes whose span keeps a correct word no list knows (Rivendell,
  Orodreth, cookfire, facto, Mikhail Vadimov).

  **Residual risk** the rule cannot see: the lexicon's own spelling may be
  wrong (the generated term was "Shi Chiang" for a book that prints Shi
  Qiang), a nickname or dialect form may be the printed one ("Annie",
  "Cap'n"), and a name may be swapped for a different lexicon name that
  sounds alike.
- **Not shipped** (measured on the same books): a "closer lexicon name"
  guard — hold when the removed words sound more like another lexicon name
  than the target — caught ~10 wrong names (Corund/Corinius, Orik/Eragon) but
  blocked ~60 right ones (19 "glayda" → Glaedr lost to the place Gil'ead); a
  common-English guard on the removed side cost ~90 mostly right fixes; any
  removed word that merely starts with the added one (not a derivational
  suffix) would have held 64 lifts, nearly all right ("aliah" → Alia,
  "bromm" → Brom); adding SCOWL's capitalised-word lists to the English list
  changed no outcome. Findings longer than 2 words each side are left out
  rather than gated.
- **Known limitation.** As with the spelling pass, `db.DecideWork` treats a
  recipe's holds as final: a book whose lexicon is stored after a `--yes` run
  decided it is not seen until the next decide recipe. Run `--yes` once the
  books' lexicons are stored.
- **No migration.** Reasons are text; `detail` exists since migration 19;
  `book_lexicons` since migration 25.

#### Audio-vote rung (`earmark decide --audio-vote`)

A second, separately registered decide recipe that decides **held** findings
from the second-ASR pilot votes (`finding_asr_votes`, §1.11). It asks no
model. `earmark decide --audio-vote [--yes] [--limit N] [--max-accepts N]
[--shard i/N] [--batch 20] [--book X] [--issue-type T] [--sample N] [--seed S]
[--json] [--audio-rule R --audio-model <model_id>@<revision> …]`
(`decide.AudioVote`). It cannot be combined with `--calibrate`,
`--rung0-only`, `--dump`, `--human`, `--endpoint`, `--model`, `--policy` or
`--concurrency`.

- **Configuration.** The rule and the models come from `MODELS_FILE`
  `audio_vote` (§2.18), or for one run from `--audio-rule` with two or more
  `--audio-model` (both or neither; they replace the file block wholesale).
  Absent → the run refuses before connecting.
- **Recipe.** `step = decide`, `model_alias = asr-vote`, `step_version` 2,
  `prompt_version = asr_vote_decide@v2` (the hash is of the decision table
  below; there is no prompt), params: `fn = asr_vote_decide`, the `rule`, the
  `models` (`{model_id, revision}` sorted), `apply_hold_reasons`,
  `capped_issue_types`, `reject_held_issue_types`, `soundalike_min_key`,
  `rung0_version`, `phonetic_min_sim`. Version 1 rejected every finding both
  models heard the original of; version 2 holds the sound-alike ones and the
  `reject_held_issue_types` ones (below). Changing the rule
  or any model or revision is another recipe. It is never
  `current_recipes.decide`, and it shares no equivalence class with the
  `should_apply` recipe (§1.9), so neither recipe's work list treats the
  other's verdicts as its own. A dry run computes the id without registering
  it; `--yes` registers it once. The report names it.
- **Work list** (`db.AudioVoteWork`, read-only, keyset-paged by finding id,
  500 per page): anchored judge findings that are **held** — `proposed`, and
  the latest unrevoked decision is a `hold`, by **any** recipe — with at least
  one **counted** vote. `--book`, `--issue-type` and `--shard` narrow it as
  for `--yes`.
- **Counted vote** (`db.CurrentASRVotes`): `detail->>'rule'` = the configured
  rule, by a configured `(model_id, model_revision)` (the vote row's own
  columns, §1.11), and `chunk_text_sha256` = the finding's. Among those,
  the current vote per model and revision is the most recently written
  (`updated_at`, then `id`). A vote under another rule, by another revision,
  or against another chunk revision does not exist for the rung. The latest
  vote is picked **among the counted votes only**, so the rung's tallies can
  differ from those of the retired `earmark asr-pilot report`, which took each model's
  latest vote unfiltered (a newer vote under an older rule, or on a stale
  chunk revision, wins there and is ignored here).
- **Evaluation** (`AudioVoteRung.Evaluate`, pure; first match wins):

  | Condition | Outcome | Reason | Written |
  |---|---|---|---|
  | grouping makes it a duplicate of another representative | `duplicate` | `duplicate` | no |
  | rung 0 fails, re-run now exactly as decide runs it (Check, grouping, `Dedupe` against the chunk's proposed findings and overlay; grouping's "decided here" tier is computed relative to `current_recipes.decide`, as the `should_apply` recipe sees it, not the rung's own recipe) | `reject` | the rung-0 reason | yes, except `chunk_changed` / `anchor_missing` (re-anchoring's) |
  | a configured model has no counted vote | `hold` | `asr_vote_missing` | no |
  | every configured model `heard_original`, and the original and the replacement sound alike (below) | `hold` | `asr_soundalike` | no |
  | every configured model `heard_original`, issue type in `reject_held_issue_types` (`misheard_proper_noun`) | `hold` | `asr_reject_type_held` | no |
  | every configured model `heard_original` | `reject` | `asr_heard_original` | yes |
  | every model `heard_replacement`, issue type `dropped_word` / `number_artifact` | `hold` | `issue_type_capped` | no |
  | every model `heard_replacement`, the hold has no `p` or its reason is not in `apply_hold_reasons` | `hold` | `asr_agree_vetoed` | no |
  | every model `heard_replacement`, the finding overlaps a different proposed fix not recorded as having lost to it | `hold` | `asr_agree_conflict` | no |
  | every model `heard_replacement` | `apply` | `asr_agree` | yes |
  | only `heard_replacement` and `heard_original` votes | `hold` | `asr_split` | no |
  | otherwise (`neither`, `unmappable`, `style_only`) | `hold` | `asr_no_agreement` | no |

- **"No existing rung objects"**, required for an `apply`, is exactly:
  1. rung 0 passes now, and grouping leaves the finding a representative,
     not a duplicate;
  2. its issue type is not `dropped_word` or `number_artifact`;
  3. the hold it is held by carries a decoded `p`, and its reason is in
     `apply_hold_reasons` = `uncertain`, `no_evidence`, `evidence_excluded` —
     the pinned model answered and did not lean reject (`uncertain` is
     `reject_p < p < apply_p`; the other two are `p ≥ apply_p`). Holds for
     `jev_unavailable` (no answer), `capitalised_replacement` (`p ≤
     reject_p`), `issue_type_capped` and `overlap_pending` stay held;
  4. every finding its span overlaps (`Verdict.Conflicts`) is held
     `overlap_pending` naming it (`related_finding_id`): it is the recorded
     winner, so a loser is never applied, and two overlapping fixes are never
     both applied.

  A reject on every model `heard_original` needs only rung 0 to pass, whatever
  the hold — and the two readings to sound different, and an issue type
  outside `reject_held_issue_types`.
- **Sound-alike** (`decide.SoundAlikeCore`, before every `heard_original`
  reject). When a fix only re-spells a word that sounds the same, the audio
  cannot tell the two apart, so `heard_original` is no evidence against it
  (`sheana → sheeana`, `syanite → syenite`). Both texts are normalised as the
  votes are (`asrpilot.Normalize`: lowercase, dashes split words, apostrophes
  and other punctuation dropped, numerals spelt out) and the words they share
  at both ends stripped. The differing cores sound alike when both are empty;
  or neither is, and either they have as many words and every word pair is
  identical or shares a Double Metaphone key (`internal/phonetic`, primary or
  alternate), or the cores with spaces removed share one (a re-split or fused
  word: `comm-less` / `commless`). A shared key must carry at least
  `soundalike_min_key` = 2 consonant sounds (Metaphone's leading `A` for an
  initial vowel not counted): Metaphone drops the other vowels, so a shorter
  key would call `in` / `on` or `to` / `two` alike. A core empty on one side
  only — an inserted or dropped word, `over black → over its black` — is a
  sound the audio hears: not alike, rejected. Because Metaphone ignores
  vowels, a vowel-only change (`picked → packed`) also counts as alike and is
  held: the test errs toward holding.
- **`reject_held_issue_types`** = `misheard_proper_noun`: the rung never
  rejects one on the audio. A name spelt differently is what audio cannot
  judge, and a near sound-alike name (`mabella → murbella`) can miss the keys.
  Held, not written (`asr_reject_type_held`); a sound-alike one is held
  `asr_soundalike` first. Applies are unchanged: both pilots independently
  writing the corrected spelling is evidence.
- **What is written** (`--yes`, through `db.ApplyDecisions`, `--batch`
  transcripts per transaction; §2.17 "More than one decide recipe"): only
  `apply` (→ `accepted`) and `reject` (→ `rejected`) decisions, actor and
  `decided_by` `jev:<audio recipe id>`, `p` NULL, `evidence` `none`,
  `fn_call_id` NULL, and `detail`:
  `{"rung": "asr_vote", "rule": …, "votes": [{"vote_id", "model_id",
  "model_revision", "pilot_transcript_id", "vote", "updated_at"}, …]}` — a
  snapshot, because a vote row is overwritten when it is re-voted. **Holds are
  never written**: the hold the finding is held by stays its latest decision,
  so the `should_apply` recipe does not see a decision by another recipe and
  re-decide it. Each event is conditional on the hold it lifts: under the
  finding's row lock, the write checks that the hold is still the latest
  unrevoked decision (`db.DecisionEvent.RequiresLatestDecision`); if another
  decision or a revoke landed since the run read it, the finding is
  *skipped* and considered again next run. `--max-accepts N` stops after N
  accepts (the rest get no event and are decided by the next run); `--limit
  N` caps the findings considered.
- **Dry run** (no `--yes`) writes **nothing** — no recipe row, no event — and
  previews what `--yes` would write under the same `--limit`, `--shard` and
  `--max-accepts`: counts by outcome and by outcome/reason, the reasons of the
  holds considered, the vote patterns, outcome × reason × issue type, and
  `--sample` (default 20; `--sample 0` lists none) findings chosen by
  `sha256(seed, id)`. `--json`
  prints the same as JSON.
- **Duplicates and conflicts** follow the existing rules: applying a
  representative leaves its duplicates `duplicate`, and reverting it rejects
  them with it (`duplicate_of_reverted`); a conflict's loser stays held
  `overlap_pending` while its winner is held, and once the winner is accepted
  the `should_apply` recipe's next `--yes` decides the loser again and rung 0's
  `Dedupe` rejects it (`overlaps_overlay`).
- **Interaction with `should_apply`.** An audio accept is an accept by another
  decide recipe, so the `should_apply` recipe's next `--yes` re-checks it like
  any other ("Re-check under a new decide recipe"): its cached answer usually
  holds again, which keeps the fix and lists it as *held for review*; a
  reject undoes it. An audio reject moves the finding out of `proposed` to
  `rejected`, so neither work list sees it again. Those findings also count as `decide` work in `stale_work`
  (§1.9), since their latest decision is not the current recipe's. The
  scorecards (`decide_scorecard`, `earmark models report`) list the rung under
  `asr-vote`.
- **Undo.** `earmark decide revert --recipe <audio recipe id>` (preview, then
  `--yes`) undoes only the rung's decisions and revokes them. An undone
  **apply** takes the fix out: `accepted → rejected` (`applied → reverted`
  once a rebuild has replayed it), its duplicates rejected with it
  (`duplicate_of_reverted`) — it does not return to `proposed`. Only an undone
  **reject** returns its finding to `proposed`, where it is held again by the
  hold it had. The `should_apply` recipe's decisions are untouched.

#### `earmark decide revert` (undo)

`earmark decide revert [--recipe ID] [--finding UUID] [--since RFC3339]
[--yes] [--json]` undoes automated decisions (`db.RevertDecisions`). At least
one scope flag is required; together they narrow (AND). Dry-run unless
`--yes`: it prints the count per transition and the decisions it would revoke.

- **Candidates**: findings whose `decided_by` is `jev:<recipe>` (in scope by
  recipe, id, or `decided_at ≥ since`). A person's decision, or an undo already
  done (`revert:jev:…`), never matches — which makes revert **idempotent**.
- **Moves** (`db.SetPatchStateBulk`'s guarded compare-and-swap, in
  transactions of ≤ 500 findings, `decided_by` = `revert:jev:<recipe>`):
  `applied → reverted`, `accepted → rejected`, `rejected → proposed`, a
  re-check's `reverted → proposed`, and `duplicate → proposed` with
  `duplicate_of` cleared (machine moves outside the bulk path). In the same
  transaction each moved finding's **followers** move with it ("Undo:
  duplicates follow their representative" above): rejected with a
  representative leaving the overlay, returned to `proposed` with one
  returning there. Candidates are listed representatives first, so a
  duplicate in a later batch was already moved by its representative's batch
  and is neither moved again nor counted skipped. The report counts follower
  moves as `cascaded` (and per transition). `proposed → applied` being illegal, an
  older recipe's fix undone by a re-check is not restored directly: the
  finding goes back to `proposed` and is decided again. Every move is a
  `transition` event.
- **Revoke**: every live `decision` event the recipe made in scope (actor
  `jev:<recipe>`) gets a `revoke` event (actor `revert:jev:<recipe>`) — holds
  included — so the next `--yes` run of that recipe decides those findings
  afresh; so does every moved follower's live `duplicate` (or earlier
  `duplicate_of_reverted`) decision, whatever its recipe. The dry run counts
  both, so its preview matches what `--yes` revokes.
- **Re-flag sweep**: after each batch commits, every moved finding's chunk is
  flagged `embedding_stale`. This closes the window where a rebuild that read
  the overlay before the revert clears the flag after it; since migration 13
  `ClearEmbeddingStale`'s replayed-set guard closes that window by itself, and
  the sweep remains as defence in depth. It costs at most one extra re-embed
  per chunk.

#### Runbook: deciding the backlog

1. **Dry run.** `earmark decide --sample 500 --seed run1` — check the outcome
   mix, the reasons, the p histogram and the projection; the answers are now
   cached. Optionally `earmark decide --sample 300 --calibrate --human mcp,cli`
   against past human decisions before trusting the thresholds.
2. **Bounded run.** `earmark decide --yes --limit 2000 --max-accepts 500`
   (repeat runs pick up where it stopped; so does a run that failed partway,
   e.g. on a lock conflict that outlasted its retries). Run while the pipeline is idle or
   in the analyze phase: every accept costs a whole-transcript re-embed.
3. **Spot-check.** Review a sample of the accepted findings (MCP review tools,
   `db.FindingHistory`) and `earmark_decisions` by issue type and evidence.
4. **Full run.** `earmark decide --yes` (or `--shard i/N` per runner),
   optionally still capped with `--max-accepts` per run.
5. **Undo if needed.** `earmark decide revert --recipe <id>` to preview, then
   `--yes`; narrow with `--finding` or `--since`. Re-running the same recipe
   after a revert re-decides the same findings, so change the recipe
   (thresholds, prompt) before deciding again. The spelling pass's holds and
   `spelling_established` applies are that recipe's decisions
   (`jev:<recipe_id>`) and revert with it, unchanged.

**Checking the spelling pass** ("One spelling per book"), per book, before
any `--yes`:

1. `earmark decide --book "<dir>" --json` (no `--yes`) and read
   `reasons.spelling_conflict`, `reasons.spelling_off_established` and
   `reasons.spelling_established`. This is still not free: it registers the
   decide recipe row and makes the (paid, cached) model calls, which writes
   `fn_calls`. `earmark decide --rung0-only` writes nothing, but asks no model
   and so runs no spelling pass.
2. After a `--yes` run, count the pass's decisions with a read-only query
   (the audit registry filters finding_events by `recipe_id` and `kind`, not
   by reason): `SELECT reason, count(*) FROM finding_events WHERE kind =
   'decision' AND recipe_id = '<id>' AND detail->>'rung' = 'spelling' GROUP
   BY reason`; page through single events with `earmark audit finding_events
   -f recipe_id=<id> -f kind=decision --json`. The run's report also counts
   them per reason.

**Runbook: the audio-vote rung**, over the recorded pilot votes (§1.11; no
new votes are cast):

1. **Dry run.** `earmark decide --audio-vote` (optionally `--book X`) — check
   the outcome and reason mix, the vote patterns and the listed sample. Nothing
   is written. `hold/asr_soundalike` and `hold/asr_reject_type_held` are
   heard_original findings the rung declines to reject (re-spellings that sound
   the same, and names); they stay held for review. Spot-check the
   `reject/asr_heard_original` sample: each should be a fix that changes the
   sound.
2. **Bounded run.** `earmark decide --audio-vote --yes --limit 2000
   --max-accepts 500`, while the pipeline is idle or in the analyze phase
   (every accept re-embeds its transcript). Repeat runs pick up the rest.
3. **Spot-check** the accepted and rejected findings (`earmark audit
   finding_events -f recipe_id=<audio recipe id>`, the MCP review tools); the
   votes behind each are in `finding_events.detail`.
4. **Undo if needed.** `earmark decide revert --recipe <audio recipe id>`,
   then `--yes`.

### 2.20 Runtime step model settings (`model_settings`)

Which model each AI step runs on can change at runtime, without a Helm or
Ansible change: a `model_settings` row overrides the env default for one
step until it is unset. It exists for comparisons such as a four-arm
bake-off (Haiku judge × Jev decide, a local Qwen judge × Jev, Haiku × Clef,
Qwen × Clef) and to make the default model a database decision.

**Steps.** `propose` (the eval judge, `AI_ROLES.eval`, a `chat` endpoint),
`decide` and `scan` (`systemone` endpoints), `embed` (`AI_ROLES.embeddings`,
an `embeddings` endpoint), `lexicon` (the book lexicon, `AI_ROLES.lexicon`, a
`chat` endpoint; §2.21, migration 25). The CLI also accepts `eval`/`judge` and
`embeddings`.

**Precedence.** per-run override (`--endpoint`/`--model` on `earmark eval`,
`decide`, `scan`) > `model_settings` row > env default (`AI_ENDPOINTS` +
`AI_ROLES` + `MODELS_FILE`; `EVAL_CHAT_*` for an unbound judge) > unset (the
step is off). An override never writes `model_settings`.

**What a setting is.** An `AI_ENDPOINTS` id and a model id to request from
it, plus optional pins with `MODELS_FILE` semantics (§2.18):
`expected_model`, `revision`, `params` (known: `usd_per_mtok_in`; on
`propose` also `reasoning_effort`, `chat_template_kwargs` and `temperature`, §2.15 "Thinking
controls", and `judge_prompt` (`v2` default / `v3`), §2.15 "Book context"; on `decide` also the decide policy keys, §2.19 "Decide policy"; on `lexicon` `reasoning_effort`, `chat_template_kwargs`, `temperature`, `web_search`, `web_search_context_size` and `max_terms`, §2.21). URLs and
keys are never stored: where to connect and with which credential stays in
the env registry, so a setting can only choose among endpoints the deployment
already declares. Applying it (`config.(*Config).WithStepSettings`) returns a
clone of the env config, so every consumer — the judge, the System One
clients, the embedder, recipe stamping, `fn_calls`, `step_runs.model` —
sees the effective model unchanged:

- **Same endpoint, another model.** Two roles may share an endpoint (decide
  and scan on one System One route). A setting that asks an endpoint for
  another model binds its role to a synthesized copy `<id>@<step>` (same
  URL, key and options, the other model), so the other role keeps its model.
- **Pins.** When a setting changes the step's endpoint or model, or sets any
  pin field, its pin fields replace the step's env pin wholesale — unset
  fields are unpinned (answers are expected from the requested model), exactly
  like an unpinned env step; `prompt_version` stays. A setting equal to the
  env endpoint and model with no pins keeps the env pin. Decide policy keys
  (§2.19 "Decide policy") are not pin fields: a policy-only decide row on the
  env endpoint and model keeps the env pin (expected model, revision,
  `usd_per_mtok_in`) and its keys replace the env pin's policy keys; on
  another model they ride along with the row's own pin.
- **Back to env.** Whenever a setting — a row, or an override undoing a row —
  resolves to exactly the env endpoint and model with no pins of its own, the
  env `MODELS_FILE` pin (expected model, revision, `usd_per_mtok_in`) is
  restored, so the run stamps the env recipe and keeps the env price.
- **Endpoint-only change.** An override that keeps a pinned row's model id but
  names another endpoint is a new binding: the row's pin does not carry over
  (it pinned what the other endpoint serves). Pass the pins again if they
  still apply.
- **Recipes.** The effective model and pin are recipe inputs exactly like env
  (§1.9): another model is another recipe, unsetting gives back the env one.
  Recipe ids hash the **model** fields, not the endpoint: a row that moves a
  step to another endpoint serving the same model id with no pins keeps the
  env recipe id — exactly as moving the env binding would.

**Validation (fail closed).** The step is settable; the endpoint is a
registered `AI_ENDPOINTS` id (not a synthesized one) of the type the step
needs; the model is non-empty without whitespace and, for `systemone`, a
pinned version (`config.PinnedModel`); params are known keys with valid
values (the `MODELS_FILE` rule); `expected_model` and `revision` hold no
whitespace; a `systemone` model on the TypeSafe pass-through must be `jev-*`
(§2.14). `earmark models set` refuses invalid input before writing; `set
decide` also refuses a row whose decide policy, merged over the model's
preset, does not validate (§2.19 "Decide policy"), and
`set embed` also embeds one probe string through the endpoint and refuses a
model whose vectors are not 768-dimension (or an unreachable endpoint;
`--no-probe` stores without the check). Setting the stored value again writes
nothing and records no event. A stored row that is invalid against the **current**
registry (its endpoint was removed from `AI_ENDPOINTS`, or changed type) is
an error, never a fallback to another model: `eval`/`decide`/`scan` exit with
a message naming the step, the row and the fix (`earmark models unset
<step>`); the worker idles (logged once) while the row is invalid for a step
it runs; the Models page shows the role ✗ FAILING with the row (§2.14);
`earmark models` flags it `db INVALID`; that step's current recipe is left
unchanged. Rows for other steps are unaffected.

**Who reads it, when.**

| Process | Reads `model_settings` | Applies |
|---|---|---|
| `earmark eval` / `decide` / `scan` (incl. `--sample`, `--dump`, `--rung0-only`, `--backfill-*`, the eval-backfill CronJob) | once at start | its own step, strictly, then the run's override |
| `earmark monitor` worker (in-pipeline judge, embedder) | at the start of every cycle (≤ 30 s poll; back-to-back while draining) | `embed`, and `propose` when `EVAL_IN_PIPELINE`, strictly; one config per cycle, so a batch never mixes two models. A new embedder is dimension-probed before the swap; a failed probe idles the cycle. With no row and no usable env judge, inline eval stays off and embedding continues (env behaviour). Also re-registers `current_recipes` (all steps, invalid ones skipped) when they change |
| `earmark mcp` / `serve` search | once **before serving** (synchronous), then every 30 s (`db.ModelSettingsRefresh`) | `embed`, for the query embedder. A new embedder is dimension-probed before the swap; a failed probe, an invalid row or a failed read keeps the embedder in use, is logged, and shows on the Models page Embeddings card (DEGRADED, "search kept its previous embedder") |
| Models page, `GET /api/v1/status` | every render (2 s deadline) | all steps, invalid rows shown as errors; the judge card and "run eval" buttons are enabled by a valid `propose` row even with no env judge |
| Dashboard "run eval" button | each click | `propose`, strictly |
| `POST /api/v1/books/lexicon`, `earmark lexicon generate` | each request / run | `lexicon`, strictly (`generate` then its `--endpoint`/`--model`) |

`earmark batch` (phase coordination) and `earmark backfill` (metadata) call no
model and do not read it.

**Bake-off example** (two judges × two decision models, each arm a dry run
over the same labelled findings; `litellm-s1` is a systemone endpoint whose
baseURL is the LiteLLM root, so `clef:27b` goes through LiteLLM's unified
route rather than the TypeSafe pass-through):

```bash
earmark eval --sample 200 --seed bake --dump /tmp/judge-haiku.jsonl                                   # A: env judge
earmark eval --sample 200 --seed bake --dump /tmp/judge-qwen.jsonl --model ollama/qwen3.8:27b-q8_0    # B: Qwen judge
earmark decide --sample 84 --calibrate --human mcp,cli --json                                          # Jev (env)
earmark decide --sample 84 --calibrate --human mcp,cli --json --endpoint litellm-s1 --model clef:27b   # Clef
earmark models set decide --endpoint litellm-s1 --model clef:27b --note "Clef wins the bake-off"       # make it the default
```

**Changing the embed model** is legitimate but heavier than the others. The
model must produce 768-dimension vectors (`transcript_chunks.embedding` is
`vector(768)`): any other size would fail every chunk insert and every
search, so it is refused three times over — by `models set embed`'s probe,
and by every running process, which probes a new embedder before switching
and keeps the one it has if the probe fails (the worker idles; search keeps
answering with the previous model and the Models page says so). Chunks already embedded are **not**
re-embedded (the worker never re-embeds on a recipe change, §1.9): new chunks
use the new model under a new embed recipe, the old ones are listed stale,
and the index mixes two vector spaces until `earmark requeue --reembed ""
--yes`. Search follows the setting within 30 s, so queries match the new
chunks. `earmark models set embed` prints this.

**Schema** (migration 12):

```sql
CREATE TABLE model_settings (
    step           TEXT        PRIMARY KEY,   -- propose | decide | scan | embed | lexicon (CHECK; lexicon since 25)
    endpoint_id    TEXT        NOT NULL,      -- an AI_ENDPOINTS id; never a URL or key (non-empty, ≤ 256)
    model          TEXT        NOT NULL,      -- the model id to request (non-empty, ≤ 256)
    expected_model TEXT,                      -- pin: what should answer; NULL = the requested model ('' refused)
    revision       TEXT,                      -- pin: weights revision; NULL = unpinned ('' refused)
    params         JSONB       NOT NULL DEFAULT '{}',  -- pin params (object), e.g. {"usd_per_mtok_in": 0.042}
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),  -- same clock as the event
    updated_by     TEXT        NOT NULL       -- e.g. "cli:justin" (non-empty, ≤ 256)
);

CREATE TABLE model_setting_events (           -- append-only (trigger refuses UPDATE/DELETE)
    id         BIGSERIAL   PRIMARY KEY,
    step       TEXT        NOT NULL,           -- propose | decide | scan | embed | lexicon (CHECK; lexicon since 25)
    action     TEXT        NOT NULL,           -- set | unset (set ⇒ new_value, unset ⇒ no new_value)
    old_value  JSONB,                          -- the row before (object); NULL = the env default was in effect
    new_value  JSONB,                          -- the row after (object); NULL = unset
    actor      TEXT        NOT NULL,           -- non-empty, ≤ 256
    note       TEXT,                           -- ≤ 512
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX model_setting_events_step_idx ON model_setting_events (step, id DESC);
```

Every change is one transaction: a per-step advisory lock, the row upsert or
delete, and its event with the value it replaced (`db.SetModelSetting`,
`db.UnsetModelSetting`). Unsetting a step with no row writes nothing.

**CLI.**

```bash
earmark models [--json]                      # per step: source, endpoint, model, pin, env default, who set it; invalid rows;
                                             # decide: its effective decide policy and source (§2.19 "Decide policy")
earmark models set <step> [--endpoint <id>] [--model <id>] [--expected-model <id>] [--revision <r>] \
                          [--param key=value ...] [--note "why"] [--no-probe]
earmark models unset <step> [--note "why"]   # back to the env default
earmark models history [step] [--limit 50] [--json]
earmark eval|decide|scan ... --endpoint <id> --model <id>   # this run only
earmark decide ... --policy key=value                         # this run only: a decide policy key (§2.19)
```

Decide policy keys go on the decide row as `--param` (validated merged over
the model's preset before anything is stored):

```bash
earmark models set decide --endpoint litellm-s1 --model clef:27b                         # Clef, under the clef preset
earmark models set decide --endpoint litellm-s1 --model clef:27b --param reject_floor=0.05
earmark models set decide --param apply_p=0.9 --param apply_evidence=asin_verbatim        # Jev (env endpoint), tighter
```

`set`: `--endpoint` defaults to the step's env endpoint, `--model` to the
endpoint's own model. For an override, an omitted `--endpoint` keeps the
step's effective endpoint and an omitted `--model` takes the named
endpoint's model. Changes are attributed `cli:<$USER>` (the os user when
`$USER` is unset), the convention of other CLI-attributed writes. The
dashboard is read-only for settings; editing them there (and a write route on
the control API) is a follow-up.

### 2.21 Book lexicon (`book_lexicons`)

The ASR (NeMo Parakeet on the GPU host) misspells invented proper nouns —
fantasy names it has never seen. Fed to the recogniser as biasing terms, a
per-book list of those names fixes most of them: on *The Worm Ouroboros* an
oracle name list lifted name recall from ~37 % to ~80 %
(jedwards1230/earmark#240). `book_metadata.bias_terms` (§1.6) holds only
author, narrator, series and title tokens. The **lexicon step** asks a model
for the list from what earmark already knows about the book and stores it.
The runner consuming it is a later change; this section is the producer, the
list the runner will read ("ASR terms" below), and the bookkeeping that keeps
the gap visible ("Coverage" below).

**Driver** (`internal/lexicon`). The LiteLLM driver (`lexicon.LiteLLM`) turns
a `Request` into a `Lexicon` — `Generate(ctx, Request) (Lexicon, error)` — and
fails closed: an unusable answer is an error, never an empty or partial
lexicon. It is the only driver and is called directly; an interface comes with
a second one (the webhook below).

- **Request** — what earmark knows: `book_dir`, `asin`, `title` (required),
  `authors`, `narrators` (the `book_metadata` credits split at commas),
  `series` + `series_position` (the first series), `description` (the ASIN
  catalogue description with its HTML stripped by the decide step's
  `decide.StripHTML`), `chapters` (chapter titles; titles that are only
  numbering and stock words — "Chapter 12", "Part II", "Opening Credits" — are
  dropped, Roman numerals only when upper-case) and free-form `hints`.
  Normalised before use: whitespace collapsed, empty and repeated entries
  dropped, and capped (title 300 runes, description 4,000, ≤ 200 chapters of
  ≤ 120, ≤ 20 hints of ≤ 300, ≤ 10 credits each); a cut is never an error.
- **Term** — `term` (canonical spelling, as printed), `kind` (`character` ·
  `place` · `organization` · `thing` · `term` · `other`), `aliases` (other
  written forms), `sounds_like` (plain-word renderings of how a listener might
  mishear it), `confidence` (0–1), `source` (`knowledge` · `web`).
- **Lexicon** — the terms (most important first, ≥ 1) plus `provider`,
  `model_alias` (requested), `model_resolved` (the response's `model`),
  `web_search`, `prompt_version` + `prompt_sha256`, optional usage/cost, and
  the recipe it was made under.

**LiteLLM driver.** An OpenAI-compatible chat completion through the AI
endpoint registry — `AI_ROLES.lexicon` (§2.14), a `chat` endpoint, with the
runtime lexicon model setting applied (§2.20: per-run `--endpoint`/`--model` >
`model_settings` row > env). It is the judge's chat client
(`eval.NewStructuredChatClient`): the same option parsing and reserved keys,
temperature omitted on hosted routes, the thinking knobs (the lexicon setting's
`reasoning_effort` / `chat_template_kwargs` > the route default — the judge's
`EVAL_*` env vars are **not** read), `response_format` `json_schema` strict
(`book_lexicon`), and the same fail-closed reply checks (empty,
thinking-only, truncated, refused; a 200 whose body is not a chat completion
is `malformed_response`, a `502`). The bearer token is the endpoint's
`apiKeyEnv` key, else its `options.apiKey`, as the judge's
(`eval.EndpointAPIKey`). `max_tokens` defaults to 16,384 (a
150-term reply is ~10k tokens); a reply cut at it fails closed — raise the
endpoint's `max_tokens` option or lower `max_terms`. Each attempt is bounded
(5 min) and retried by the judge's rule (`eval.CallPolicy.RetryDelay`: 429 /
5xx / timeouts / transport errors, 2 retries; never a reply-level failure).
An endpoint option `web_search_options` is refused (the switch below owns it).

**Reply decoding** (`lexicon.DecodeTerms`). The reply's **structure** fails
closed (`invalid_reply`): exactly the schema's object — unknown fields,
trailing content or a wrong type refuse the whole reply, as does any term with
an unknown `kind`/`source`, a `confidence` outside [0, 1], or over 10 aliases
or 5 `sounds_like`. Its **text** is sanitised per entry instead (below): a
term that fails is dropped with its aliases and `sounds_like`, an alias or
`sounds_like` entry that fails is dropped alone, and each drop is counted
(`dropped: {terms, variants}`, stored with the row and returned by the API;
the CLI prints it on stderr). A repeated term (case-insensitive) keeps its
first entry; aliases and `sounds_like` drop blanks, repeats and the term
itself (uncounted); the list is cut to `max_terms` in the model's order, and
drops past the cut are not counted. A reply left with no terms is an error
(`empty`): an empty lexicon is never stored, so it cannot replace a useful
one.

**Sanitising** (`lexicon.CleanEntry`, lexicon `step_version` 2). Web-sourced
text can carry anything — markup, control and zero-width characters, prompt
fragments — and every entry may end up in a recogniser's prompt. Each term,
alias and `sounds_like` entry has its whitespace collapsed (newlines, tabs,
no-break and line-separator spaces become one space), then passes only if it
is 1–48 runes of Unicode letters and combining marks, digits, the ASCII
space, the apostrophes `'` and `’`, the hyphen `-` and the period `.`, with at
least one letter. The cap is measured: on 32 generated lexicons (1,600+
terms) term length was p50 9, p95 19, p99 28, max 40 runes, the longest
variant 42. Real entries that pass: `Nimbus 2000`, `DX3906`, `Imno 27g`,
`Ra'zac`, `Urû'baen`, `Alagaësia`, `Blödhgarm`, `Gorice XII`, `E. R. Eddison`,
`D-X-three-nine-oh-six`. Real entries dropped: `Brisingr!`, `Dungeon Crawler
World: Earth`, `GC, BWR, NW Princess Donut`; so are digits-only entries
(`1984`), `<`, `>`, `{`, `:`, quotes and slashes. Lexicons stored before
`step_version` 2 (100-rune entries, whole-reply refusal) keep their terms and
`dropped` 0; `asr_terms` re-sanitises them on read.

**ASR terms** (`lexicon.ASRTerms`, `MaxASRTerms` = 150). What the recogniser
gets is not the raw term list but `asr_terms` on `GET
/api/v1/books/lexicon` (and in the CLI's output): **at most 150 strings,
terms and aliases counted alike**. The rule (the ASR bench mirrors it):

1. Walk the terms in rank order (the model's order). A term that fails the
   sanitiser is skipped with its aliases.
2. For each term emit the term, then its aliases in order; an alias that fails
   the sanitiser is skipped.
3. Deduplicate case-insensitively: a string already emitted is skipped and not
   counted.
4. Every emitted string counts toward the cap. Stop at the first string that
   would exceed it: a term can be emitted with only some of its aliases, and
   nothing after the cap is emitted.

`sounds_like` entries are never included (they are how a listener mishears a
name, the opposite of what to bias toward). The runner MUST read this list,
never `terms`. A lexicon with many aliases therefore reaches the recogniser
shorter in terms; no lexicon reaches it longer than 150 strings. Why 150, not
the benchmark's 60 (the ASR bench fed `--bias-top 60`): on real lists,
coverage of the corrected / reference names plateaus by rank 60 for the four
public-domain benchmark books, but not for bigger lists — a 122-term *Harry
Potter* list has its corrected names at ranks 69–71 (0 % covered at 60, 100 %
at 80), an 85-term *The Fifth Season* list goes from 50 % to 75 % between 60
and 80. Models list characters first and places later, so a low cap cuts the
places. Lists observed: 1–122 terms, median ~45. The prompt cost is ~4 tokens
a string (150 strings ≈ 600 tokens per 20-minute audio window). A GPU A/B (60
vs 150 on Nemotron) is pending in the bench's Gate 0; the cap is revisited
with its result.

**How the runner uses it.** The claim carries the book's current lexicon
(`job.lexicon: {id, asrTerms}`, §2.12.3), so the runner needs no extra call.
With `ASR_BIASING_ENABLED` on and a provider that biases, the runner boosts
with `asrTerms` when the claim has a lexicon and falls back to
`book_metadata.bias_terms` only when it has none — the lexicon replaces the
bias terms, never merges with them. NeMo word boosting splits the lexicon's
`asrTerms` into single words, deduplicated case-insensitively in first-seen
order (the bench: raw phrases 5.8 % WER, split words 3.2 %); `bias_terms`
fallback terms are sent whole, as before. The split is the NeMo provider's,
not the list's, and it keys off the terms' source passed with them
(`transcribe(audio, bias_terms, bias_source)`). The run's caps (`capsApplied.context_biasing`,
`capsSkippedReason` naming "lexicon terms" or "bias terms") say which source
was used. The runner sends `lexiconId` on complete only when
`context_biasing` was applied with the lexicon's terms; with biasing off
nothing changes — no terms, `lexiconId` null, the same transcript as before.

With `ASR_NEMOTRON_ENABLED` the runner reads the lexicon even when
`ASR_BIASING_ENABLED` is off: Nemotron takes `asrTerms` as prompt context
terms, **whole and in claim order** (`Context terms: a, b, c.`), not the
NeMo split. A Nemotron transcript reports `capsApplied.context_biasing` true
and the claim's `lexiconId`; when the job falls back to parakeet (no lexicon,
or a failed pass) the parakeet result's own caps decide `lexiconId`, as above
(§2.22).

**Prompt `lexicon@v1`.** The system prompt asks for the proper nouns and
invented or unusual words a listener hears in *this* book — characters,
places, peoples and factions, ships, creatures, artefacts, titles, languages,
made-up words — canonical spellings as printed, nothing generic, most
important first; the user message carries the request's fields, then "List up
to N terms." (`max_terms`, default 150, 1–500) and, with web search, an
instruction to search. `prompt_sha256` hashes the system prompt, the user
layout strings and the reply schema; any edit to them bumps the version.

**Recipe.** Step `lexicon`, `step_version` 2 (bump on a change to the
normalisation or decoding; 2 = per-entry sanitising, 48 runes), `model_alias` the requested model,
`model_resolved` the step's pinned `expected_model` else the requested one,
`model_revision` the pin's, prompt `lexicon@v1` + sha, and params: every
request field that shapes the reply (`temperature` when sent, the thinking
knobs, forwarded options, `web_search_options`) except `max_tokens`, plus
`provider`, `max_terms` and `web_search`. Registered only when a lexicon is
stored (a dry run computes the id, writes nothing).

**Web search.** Opt-in, default off. Resolved per knob: a run's
`--web-search` / the API body's `web_search` > the lexicon setting's
`web_search` param > the lexicon endpoint's `web_search` option (`"true"`) >
off; `web_search_context_size` (`low` · `medium` default · `high`) likewise
from the param or the option. On, the request carries LiteLLM's
`web_search_options: {"search_context_size": …}` and the prompt asks for a
search. **Whether a search actually happens depends on the routed model and
provider**: LiteLLM translates the field for providers that support it, and
others may ignore it or reject the request. `web_search` records what was
asked, not what the provider did; terms the model says came from a search
carry `source: "web"`. A `generate --endpoint`/`--model` override replaces the
step's pin (§2.20) but keeps the setting's `web_search`,
`web_search_context_size` and `max_terms` (`config.LexiconRunParams`): they
shape the request, not the model. The model's own knobs (`reasoning_effort`,
`chat_template_kwargs`, `temperature`) and pins do not carry over.

**Storage** (migration 25):

```sql
CREATE TABLE book_lexicons (                    -- append-only: a row trigger refuses UPDATE/DELETE
    id             BIGSERIAL   PRIMARY KEY,
    book_dir       TEXT        NOT NULL,        -- book_metadata.book_dir (non-empty)
    asin           TEXT,                        -- NULL when the book has none ('' refused)
    recipe_id      TEXT        NOT NULL REFERENCES recipes (recipe_id),  -- the lexicon recipe (§1.9)
    provider       TEXT        NOT NULL,        -- ^[a-z][a-z0-9_-]{0,31}$, e.g. litellm
    model_alias    TEXT        NOT NULL,        -- requested (non-empty, ≤ 256)
    model_resolved TEXT,                        -- the response "model"; NULL when not reported
    web_search     BOOLEAN     NOT NULL,        -- what the request asked for
    terms          JSONB       NOT NULL,        -- the Term array; jsonb_array_length(terms) = term_count
    term_count     INTEGER     NOT NULL,        -- 1..500
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by     TEXT        NOT NULL,        -- "api", "cli:<login>" (non-empty, ≤ 256)
    dropped_terms    INTEGER   NOT NULL DEFAULT 0,  -- terms the sanitiser dropped (≥ 0)
    dropped_variants INTEGER   NOT NULL DEFAULT 0   -- aliases / sounds_like dropped alone (≥ 0)
);
CREATE INDEX book_lexicons_book_dir_idx ON book_lexicons (book_dir, id DESC);
CREATE INDEX book_lexicons_asin_idx ON book_lexicons (asin, id DESC) WHERE asin IS NOT NULL;
```

A book's **current** lexicon is its newest row (highest `id`) under its
`book_dir`. Reads are one indexed row, always by directory
(`db.CurrentBookLexicon`); the terms are bounded by the CHECKs, never scanned
across rows. Besides the runner, the decide step reads it: its lexicon pass
applies held corrections toward the book's lexicon spellings (§2.19 "Book
lexicon evidence"). An ASIN — on the `POST`, the `GET` and `generate --book` — is
resolved to its directory through `book_metadata` (`lexicon.ResolveASIN`: at
most 10 directories read; none is a `404`, more than one is ambiguous — `409`
/ an error naming them), so two directories sharing an ASIN never get each
other's lexicon. An API generation runs detached from the request's
cancellation, under its own 20-minute deadline (the driver's attempts are
each bounded by its call policy), and keeps the one-at-a-time slot until it
ends: a client that disconnects or times out after the provider was called
does not lose the billed reply, which is stored when it arrives. The insert
itself is detached too (10 s), so `generate --yes` interrupted after the
reply still stores it.

**Failures** (migration 25). A failed generation that would have been
stored (`POST /api/v1/books/lexicon` without `dry_run`, `earmark lexicon
generate --yes`; not a cancelled one) appends a `lexicon` / `error` pipeline
event (§1.7) naming the book in `detail.book_dir`, with the error class as
`reason`, best-effort on a context detached from the request's (5 s). A dry
run's failure is only returned to its caller. The newest failure per book is
an index read (`pipeline_events_lexicon_idx`).

**Coverage** (migrations 26 and 27; `db.LexiconCoverage`). No silent fail-open: a
book transcribed without its lexicon is flagged for a redo, visibly. Each
transcript records the lexicon it was biased with (`transcripts.lexicon_id`,
§1.2 — NULL = none; the runner echoes the claim's lexicon id when it boosted
with it, and the server keeps it when it is one of the book's lexicons), and
a failed generation is a `lexicon` / `error` pipeline event ("Failures"
above). Every book with a transcript, a stored lexicon or a recorded failure
is classified, worst first:

| State | When |
|---|---|
| `failed` | its newest failure event is newer than its current lexicon (or it has none) |
| `no_lexicon` | it has transcripts and no stored lexicon |
| `redo` | it has a current lexicon and ≥ 1 transcript whose `lexicon_id` is NULL or another lexicon's, **and a runner applies lexicons** |
| `not_applied` | the same, but **no runner applies lexicons**: a requeue would transcribe it without the lexicon again |
| `ok` | otherwise (every transcript carries the current lexicon, or there are none yet) |

**The gate** (`runnerAppliesLexicons`). A runner applies lexicons when its
self-report says so (`appliesLexicons`, `runner_reports.applies_lexicons`,
§1.12; the Python runner reports `ASR_BIASING_ENABLED`). The gate is open
while any runner that applies lexicons reported within the last **7 days**
(`db.LexiconRunnerWindow`), read in the same snapshot as the counts. A runner
that only stopped for a day or a deploy keeps it open; one switched off or
gone for a week closes it. While it is closed, a book whose transcripts
predate its lexicon is `not_applied` — counted in `notAppliedBooks`, never in
`redoBooks` / `redoTranscripts`, and not listed as needing work — so nothing
invites requeues that cannot help. The read is aggregates only,
in one read-only snapshot under a 10 s statement timeout: `(file_path,
lexicon_id)` from `transcripts_lexicon_coverage_idx` (index-only; one book's
read first cuts the raw paths to the byte range under `<book_dir>/`, then
matches the derived directory exactly, so sub-directories and sibling names
are excluded), one `(book_dir, id, created_at)` per lexicon row, the newest failure per book from the partial
`pipeline_events_lexicon_idx`; no transcript text, terms or event detail
beyond its `book_dir`. `GET /api/v1/status` carries the counts as `lexicons`
— `{enabled, runnerAppliesLexicons, books, withLexicon, noLexicon, redoBooks,
redoTranscripts, notAppliedBooks, failedBooks}` (the counters overlap: a
failed book can also need a redo; `redoBooks` and `notAppliedBooks` never
both count, the gate picks one). The
block is always present: `enabled:false` when the lexicon step is off (no
`AI_ROLES.lexicon`, no lexicon model setting) — the counts are still read,
since books transcribed without a lexicon matter either way — and the counts
are `null` when this server keeps no lexicons or the read failed. `earmark
lexicon status` lists the books that need work with the reason (`--json`
adds `needing_work`, the whole worklist's length, plus
`runner_applies_lexicons` and `not_applied_books`; the text says when
`--limit` cut it, and with the gate closed names the not-applied count and why
they are not listed). `--book` shows one book in any state, `not_applied`
included; the directory is trimmed and cleaned (`db.CleanBookDir`: a trailing
or doubled slash names the same book) and must be absolute — a relative path
or `/` is an error, never an empty answer.

**API** (§2.12): `POST /api/v1/books/lexicon` (control token, fails closed) —
synchronous, one generation at a time (`429` while one runs); `GET
/api/v1/books/lexicon?book_dir=…|asin=…` (open: the terms, `asr_terms` and the
row id without a token; the full row with the control token). **CLI:**

```bash
earmark lexicon generate --book <book_dir|asin> [--web-search[=false]] [--max-terms N] [--hint H]... \
                         [--endpoint <id> --model <id>] [--yes]     # dry run (prints JSON) unless --yes; --book with a "/" is a dir
earmark lexicon draft --title T --author A [--author B] [--narrator N] [--series S --series-position P] [--asin X] \
                      [--description-file F|-] [--chapters-file F] [--hint H]... [--web-search] [--search-context-size medium] \
                      --endpoint-url URL --model M [--api-key-env VAR] [--max-terms 150] [--max-tokens 16384] \
                      [--reasoning-effort E] [--timeout 5m] [--retries 2]
earmark lexicon status [--book <book_dir>] [--json] [--limit 50]   # read-only: counts + books needing work, worst first
```

`generate` and `draft` print the lexicon with `dropped` and `asr_terms`, and
a stderr line `lexicon: N terms kept, D dropped by the sanitiser (and V
aliases / sounds_like entries); A ASR terms`.

`draft` needs **no database**: it never reads `DATABASE_URL`, `AI_ENDPOINTS`,
`AI_ROLES`, `MODELS_FILE` or the model settings, never connects, and stores
nothing — the book and the endpoint come from flags, the bearer token from the
environment variable `--api-key-env` names. `--endpoint-url` is the
OpenAI-compatible base (the LiteLLM root ending in `/v1`); the client posts to
`<url>/chat/completions`. It prints the lexicon JSON (with `recipe_id`,
`title`, `stored: false`) on stdout, diagnostics on stderr. It is the entry
point for ASR benchmarks.

**Planned: webhook driver** (not implemented). A second driver — and with it a
provider interface — for an
asynchronous agent (e.g. a claude.ai routine) that researches a book with
tools: `POST` the normalised `Request` plus a callback URL and a one-time
token to the configured webhook; the agent later `POST`s a `{terms:[…]}` reply
to an earmark callback route under the control token, which validates it with
the same decoder (`lexicon.DecodeTerms`) and stores it as a `book_lexicons`
row with its own `provider` and recipe. Until then generation is synchronous
and LiteLLM-only.

### 2.22 Nemotron transcription with a drop guard (runner, `ASR_NEMOTRON_ENABLED`)

Off by default. With `ASR_NEMOTRON_ENABLED=true` the Python runner adds a
second ASR pass to each job: NVIDIA Nemotron 3.5 Transcribe, a speech LLM
served by NeMo-Speech.cpp (`nemo-speech serve`), prompted with the book's
lexicon and checked word by word against the job's parakeet transcript (the
**drop guard**). The ASR bench's Gate 0 (jedwards1230/earmark#240,
2026-12-19) passed with exactly this setup — Nemotron + guard + each book's
stored lexicon: 94.9–95.7 % strict name accuracy (production parakeet 0 %),
93.3–94.7 % name consistency (38.8 %), longest dropped run 3 words. Unguarded,
Nemotron now and then silently skips a passage (up to 428 words in a Gate 0
replay): the decoder jumps ahead, loops, stops early or invents a window, and
nothing in the reply says so (`finish_reason` is always `stop` in v0.3.0).
Without a lexicon it fails Gate 0 (about 61 % strict).

**Per job.**

1. Parakeet transcribes the file exactly as without the flag (boosting,
   chunking, checkpoints). Its transcript is the guard's **reference** and the
   job's **fallback**.
2. No lexicon on the claim (`job.lexicon` null or without a usable term) →
   the parakeet transcript is completed as is ("No lexicon" below).
3. Otherwise the Nemotron pass: the file is downmixed once to 16 kHz mono,
   cut into windows, and each window is sent to the server ("Windows and
   requests").
4. The guard aligns the Nemotron text to the reference, retries each flagged
   span on a short clip and fills from the reference what is still missing.
5. The Nemotron transcript, with times from the reference, is completed with
   the claim's `lexiconId` and the guard's outcome in `metrics.asrGuard`.

The runner's checkpoint (§1.3) covers the parakeet pass only. A job released
during the Nemotron pass (a shutdown, a mid-job GPU yield, which is checked
between request batches) resumes parakeet from its checkpoint and runs the
Nemotron pass again from the start.

**No lexicon: parakeet only.** A book without a lexicon keeps its parakeet
transcript (with `lexiconId` null). Only Nemotron *with* a lexicon passed Gate
0; a lexicon-less Nemotron pass would cost the GPU time and still leave the
book a lexicon `redo` (§2.21 "Coverage") once its lexicon exists. Coverage
already lists such books (`no_lexicon`); generate the lexicon and requeue, and
the redo transcribes with Nemotron. `book_metadata.bias_terms` are not a
lexicon and do not start a Nemotron pass. The fallback is recorded
(`asrGuard.outcome` `fallback`, `reason` `no_lexicon`).

**GPU sequencing.** Nemotron NVFP4 takes the whole 32 GB card, so the two
models never share it:

- With `ASR_NEMOTRON_SERVER_CMD` set (the managed mode, needed on a 32 GB
  card) the runner parks its parakeet model to host RAM (the §1.4 park:
  seconds), starts the server as its own child process, waits for
  `GET /v1/models` (`ASR_NEMOTRON_SERVER_START_TIMEOUT_SECONDS`), runs the
  pass, then stops the server (terminate, then kill after 30 s) and restores
  parakeet. Each Nemotron pass pays one model load (19–33 s measured on
  a GPU workstation). If something already answers at `ASR_NEMOTRON_URL` before the
  start, the runner does not start a second server: the pass fails and the
  job falls back (an unknown process already holds the card). On Windows the
  child is put in a job object that kills it when the runner process ends, so
  a stopped or killed service never leaves the model on the GPU.
- Unset, the runner assumes a server it does not manage is up at
  `ASR_NEMOTRON_URL` and fits beside parakeet; it neither parks nor starts
  anything.

The GPU gate's park (§1.4) also stops a managed server that is somehow
running; `gpuParked` keeps its meaning (the runner holds no GPU memory).

**Windows and requests.** Windows are at most `ASR_NEMOTRON_WINDOW_SECONDS`
(300) long, cut at the midpoint of the last pause of ≥ 0.3 s between two
reference words past half the window, else hard at the limit (the bench cut at
ffmpeg-detected silences; the reference's pauses need no extra pass and exist
under a music bed too). Up to `ASR_NEMOTRON_CONCURRENCY` (4) windows are in
flight at once. Each is one `POST {ASR_NEMOTRON_URL}/v1/chat/completions`:

```jsonc
{"model": "<the first id GET /v1/models lists>", "language": "en",
 "timestamp_granularities": ["word"],
 "messages": [{"role": "user", "content": [
   {"type": "text", "text": "Transcribe with punctuation and capitalization. Context terms: <asrTerms joined by \", \">."},
   {"type": "input_audio", "input_audio": {"data": "<base64 16 kHz mono 16-bit WAV>", "format": "wav"}}]}]}
```

Greedy (no `temperature`, no `seed`) — the request Gate 0 measured. The
reply's `choices[0].message.content` is the window's text; `usage` feeds the
guard's rate rule; the reply's word timestamps are not used (they drift on
long windows). **Per-request deadline:** a request with no reply after
`ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS` (default `30 + 0.1 ×` the request's
seconds of audio) is abandoned and sent again, up to
`ASR_NEMOTRON_REQUEST_ATTEMPTS` (3) tries in all (the bench saw one request
hang until a one-hour timeout; resent, it took 14 s). An HTTP error status is
not resent. A window that fails every try ends the pass (fallback).

**The drop guard (`drop_guard@v1`).** A port of the bench's `guard.py`
(`e4129d5`, `c1864cc`), stdlib only, inside `runner.py` (self-update swaps
that one file). Alignment is on normalised keys — lowercase, accents folded,
numbers and `mr`/`mrs`/`dr`/`st` spelt out, possessive `'s` dropped — so
casing, punctuation and name spellings never count as differences.

Before aligning, the guard drops every reference word that an earlier kept
word with the same keys overlaps in time, or starts at the same instant. Two
spoken words never share time, so such a word is the reference repeating
itself (a window-seam duplicate in a stored parakeet transcript), not speech;
kept, it would read as a Nemotron `drop`. The count is `counts.ref_duplicates`.

| Flag | Rule (thresholds of `drop_guard@v1`) |
|---|---|
| `drop` | ≥ 5 consecutive reference words missing, the reference words before the first and after the last anchor included; a run that repeats the reference words just before it (a parakeet stutter) is ignored |
| `diverge` | ≥ 40 consecutive reference words with no exact match (invented text aligned as substitutions) |
| `insert` | ≥ 15 consecutive Nemotron words with no reference counterpart |
| `ratio` | a window's letters (of normalised keys) outside 0.97–1.03 of the reference's in the same span, by ≥ 40 letters (windows with ≥ 40 reference words; words of a `drop` already flagged count as present) |
| `unanchored` | under half of a window's reference words matched exactly |
| `loop` | an 8-gram written ≥ 3 times, more often than the reference says it there |
| `rate` | completion tokens per reference word under 0.75 × the job's median |
| `echo` | ≥ half of a window's first 30 keys are context-term words the reference does not say in that span |

Repair: each flagged span plus 10 s each side becomes clips of at most 90 s
cut at reference pauses (within 20 s), disjoint. Each clip is transcribed
again up to 3 times — greedy, then `temperature` 0.2 with `seed` 1, then 2 —
with the same prompt, and the first try that aligns clean to the reference
over the clip (no missed run of ≥ 8 words, nor a shorter one away from the
clip's edges; length within 0.9–1.1; no loop, echo or insert) replaces the
Nemotron words anchored in the clip. A clip that fails every try is filled
from the reference when a window rule or `diverge` flagged it; then every
missing run of ≥ 8 reference words still left is filled. A missing run of
5–7 words is left as Nemotron wrote it (`unresolved`); an `insert` that
survived its retries is kept (`unverified`: speech parakeet may have missed
under music). A missing run whose fill span is empty — the reference word
after it starts no later than its first, which only a reference out of time
order produces — is not filled: it is logged at WARNING and recorded as
`skipped_invalid_span`.

**Output.** Every word's times come from the reference alignment: a matched or
substituted word takes its reference word's start and end, an inserted word
sits between its neighbours, a filled word keeps its reference times.
Segments are cut from those words with the §1.2.1 rules
(`ASR_SEGMENT_GAP_SECONDS` / `_MAX_SECONDS` / `_MAX_WORDS`), so chunk
geometry matches a parakeet transcript; `raw_text` is the segments' text
joined. Filled words carry `"src": "ref"` (§1.2.1); `score` and `speaker` are
null (`ASR_DIARIZE` is refused with the flag).

**Provenance of a Nemotron transcript.**

| Field | Value |
|---|---|
| `modelName`, `metrics.asrModel` | `ASR_NEMOTRON_MODEL` |
| `asrModelSha256` | sha256 of `ASR_NEMOTRON_MODEL_FILE`, else null |
| `asrParams` | `{"backend": "nemotron-guard", "instruction", "context_terms": "lexicon", "window_seconds", "decode": "greedy", "guard": {"version", "thresholds"}, "segment_gap_seconds", "segment_max_seconds", "segment_max_words", "language", "reference_model": ASR_MODEL, "reference": <parakeet's asr_params>}` — configuration only, as §1.2 |
| `lexiconId` | the claim's `lexicon.id` |
| `metrics.asrFamily` / `asrRuntime` | `nemotron-transcribe` / `nemo-speech.cpp` (§2.13) |
| `metrics.capsApplied` | `word_timestamps` true (from the reference), `context_biasing` true, the rest false; `capsRequested` `{word_timestamps, context_biasing}` |
| `metrics.computeType` | null (the GGUF decides it) |
| `metrics.transcribeStartedAt` / `FinishedAt` | the parakeet pass's start / the guard's end: both passes |
| `metrics.chunked`, `nWindows` | Nemotron's windows |

A job that falls back sends the parakeet result unchanged, except
`metrics.asrGuard`.

**Outcome record (`run_metrics.asr_guard`).** Every job a runner with the flag
completes carries one object:

- `outcome` `nemotron`: `version`, `windows`, `flags` (each `{kind, t0, t1,
  words, window, detail}`), `clips` (each `{a, b, causes, tries[{attempt, ok,
  why, wall}], result}`), `spans` (each `{t0, t1, kinds, action, ref_words}`
  with `action` `retry_ok` / `filled` / `unresolved` / `unverified` /
  `skipped_invalid_span`), `counts` (`flags`, `flags_by_kind`, `clips`,
  `tries`, `retry_ok`, `retry_failed`, `first_try_ok`, `fills`, `unresolved`,
  `unverified`, `skipped_invalid_span`, `ref_duplicates`), `filled_words`,
  `words`, `ref_words` (after the duplicates are dropped), `residual` (`longest_run`, `runs_ge8`,
  `insert_runs`, `longest_insert`), `retry_wall_sec`, `retried_audio_sec`,
  `nemotron_wall_sec`, `server_start_sec` (null when unmanaged).
- `outcome` `fallback`: `version`, `reason` (`no_lexicon` or `error`) and,
  for `error`, `error` (the redacted message, ≤ 500 characters).

**Failures.** Nothing in the Nemotron pass fails a job: a server that will
not start, a window that fails every try, or an error in the guard is logged
at WARNING (so it reaches the self-report's log tail, §1.12) and the job
completes with its parakeet transcript (`outcome` `fallback`, `reason`
`error`). A shutdown, a mid-job GPU yield and a lost claim are not errors:
they stop the pass, stop a managed server, and act as without the flag.

---

## 3. SCHEMA — pgvector chunks table

The Go service reads completed transcripts, chunks them, and embeds each chunk.
Chunks are stored alongside the transcripts in the same database.

> **Schema changes go through goose migrations (§1.8)**, which every earmark
> process runs on startup under a waiting, non-leaking advisory lock. The DDL
> below is the resulting shape, not something any process executes directly.

```sql
CREATE TABLE transcript_chunks (
    id           UUID        NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    transcript_id UUID       NOT NULL REFERENCES transcripts(id) ON DELETE CASCADE,
    file_path    TEXT        NOT NULL,   -- denormalized for query convenience
    chunk_index  INTEGER     NOT NULL,   -- ordinal position within transcript
    start_sec    FLOAT8      NOT NULL,   -- earliest segment start in this chunk
    end_sec      FLOAT8      NOT NULL,   -- latest segment end in this chunk
    text         TEXT        NOT NULL,   -- CORRECTED surface: source_text + replayed overlay (§2.17)
    source_text  TEXT,                   -- PRISTINE regenerated text; NULL on legacy rows (§2.17)
    speaker      TEXT,                   -- dominant speaker in chunk, or NULL
    embedding    VECTOR(768) NOT NULL,   -- nomic-embed-text dimension, MUST match EMBEDDINGS_MODEL
    embedding_stale BOOLEAN  NOT NULL DEFAULT false,  -- set on accept/revert, cleared on rebuild (§2.17)
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    recipe_id    TEXT        REFERENCES recipes (recipe_id),  -- embed recipe (§1.9); restamped on re-embed

    CONSTRAINT transcript_chunks_transcript_chunk_unique UNIQUE (transcript_id, chunk_index)
);

CREATE INDEX transcript_chunks_embedding_idx
    ON transcript_chunks USING hnsw (embedding vector_cosine_ops);
CREATE INDEX transcript_chunks_file_path_idx ON transcript_chunks (file_path);
CREATE INDEX transcript_chunks_text_trgm_idx
    ON transcript_chunks USING gin (text gin_trgm_ops);              -- text search, `%` arm
CREATE INDEX transcript_chunks_text_fold_trgm_idx
    ON transcript_chunks USING gin (search_fold(text) gin_trgm_ops); -- text search, folded substring arm (migration 30)
```

Chunk size target: **512 tokens** (Go tokenizer), overlap: **64 tokens**.
These are implementation constants in the Go chunker, not a DB concern.

`transcript_chunks` is a **derived projection**, not storage: the embed worker
regenerates every row from `transcripts.segments`/`raw_text` and upserts over
the existing rows. Nothing durable may live only here — see §2.17 for why
corrections are replayed onto it rather than written into it, and what
`source_text` / `embedding_stale` are for.

---

## 4. CHANGE CONTROL

Any change to:
- A column name, type, or constraint in sections 1.1, 1.2, 1.5, 1.6, or 3
- An env var name in section 2.4
- The MCP URL path or port in section 2.2
- The embedding model or vector dimension in section 2.3
- The capability enum or the `caps_*` JSON shapes in section 2.13
- The `AI_ENDPOINTS` / `AI_ROLES` JSON shapes or role names in section 2.14
- The recipe canonical form, `recipe_id` derivation, or step names in section 1.9
- The `MODELS_FILE` shape in section 2.18
- A shipped migration in `internal/db/migrations/` (never edited — add a new one, §1.8)

...requires updating this file **before** writing implementation code. All
three components (this Go service, the ASR runner, the deployment manifests)
must be updated atomically when a contract value changes.
