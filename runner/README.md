# ASR Runner

`runner.py` is the external transcription worker that feeds earmark. It runs
**outside** the earmark Go service — natively on a CUDA GPU host — and is the
producer side of the [`docs/CONTRACT.md`](../docs/CONTRACT.md) interface.

## What it does

Polls the `transcription_jobs` Postgres queue (`FOR UPDATE SKIP LOCKED`), claims
pending jobs, transcribes the audio file with NVIDIA NeMo Parakeet-TDT (word-level
timestamps native — no separate alignment stage), and writes `transcripts` +
`run_metrics` rows in the JSON shape `docs/CONTRACT.md` specifies — either
directly in Postgres or through the earmark server's runner API (see
[Transport](#transport-http-api-or-direct-postgres)). The Go service never
transcribes; it only enqueues jobs and indexes the results.

It also reacts to the `runner_control` gate (CONTRACT §1.4): besides the
`paused`/`run_limit` claim gate, when `paused` or `phase='analyze'` it **parks its
GPU model to host RAM** (`asr_model.cpu()` + `torch.cuda.empty_cache()`) so a
different GPU tenant can use the card, and restores it (`asr_model.cuda()`) when
active again. The `phase` column is read defensively — a DB without it behaves
exactly as before.

Each transcript row also carries what produced it and the book's embedded
identity (CONTRACT §1.2, migration 00006): the ASIN tag ffprobe reports in the
file's format/stream tags (`ASIN`, `AUDIBLE_ASIN`, `----:<mean>:ASIN`;
validated, else NULL) as `embedded_asin`, and the provenance the Go side stamps
the asr recipe from — `asr_model_sha256` (sha256 of the `.nemo` the HF cache holds for the model —
`try_to_load_from_cache`, as NeMo does — streamed and computed once per
process at model load), `asr_runner_version` (NULL when the version is
unknown, so the row is not stamped), and `asr_params` (compute type, chunk/segment geometry,
diarization, biasing). Against a database without those columns the runner
writes the original row, so it can update before earmark migrates.
OpenTelemetry in the runner is not implemented yet.

`docs/CONTRACT.md` is **authoritative** for column names, env-var names, the
capability vocabulary (§2.13), and the result shape. This file is just orientation.

## Deployment

Not deployed from this repo. The [homelab-ansible](https://github.com/jedwards1230/homelab-ansible)
`asr-runner` role owns the host concerns — Python 3.12 venv, the cu130 torch +
NeMo install, the systemd unit, the env file (the `DATABASE_URL` DSN, or the
`EARMARK_API_URL` + `EARMARK_RUNNER_TOKEN` pair for the HTTP API),
the NFS books mount, and GPU-arbiter wiring. The role fetches this `runner.py`
from a pinned earmark tag, so the contract, runner, and tests version together.

Configuration is entirely env-driven (systemd `EnvironmentFile`); see the module
docstring in `runner.py` for the full variable list. There are no secrets or
host-specific values baked into the source — the code defaults are generic and
the role supplies the real values.

## Transport: HTTP API or direct Postgres

The runner reaches the queue and `runner_control` one of two ways, chosen at
startup and logged once (the URL, never the token or the DSN):

| `EARMARK_API_URL` | `EARMARK_RUNNER_TOKEN` | Mode |
|---|---|---|
| set | set | **HTTP API**: every claim, heartbeat, control read, completion, release and failure goes through the earmark server's authenticated `/api/v1/asr/*` routes (CONTRACT §2.12.3). `DATABASE_URL` is not needed and is ignored (logged once if set). |
| unset | unset | **Direct Postgres** with psycopg2 against `DATABASE_URL`, exactly as before (`DATABASE_URL` required). |
| one set | | Startup error, also reported by `--self-check`. |

- `EARMARK_API_URL` — the earmark base URL, e.g. `https://earmark.example`
  (a trailing `/` is fine). It must be **`https://`**: the token is on every
  request, so a plain `http://` URL is a startup (and `--self-check`) error
  unless `EARMARK_API_ALLOW_HTTP=1` is set — for a trusted local test setup
  only; the runner then logs a warning that the token travels in clear. Also
  startup errors: `user:pass@`, a query (`?…`) or a fragment (`#…`) in the URL
  (the route is appended to it, so either would swallow the route and every
  call would 404 forever). None of these errors echo the value. Redirects are
  never followed and environment proxies are ignored, so the token goes only
  to this host: point it at the final `https://` URL.
- `EARMARK_RUNNER_TOKEN` — sent as `Authorization: Bearer …`; it must equal the
  server's `RUNNER_API_TOKEN` (not `CONTROL_API_TOKEN` — the two are separate).
  Printable ASCII without spaces only: a token with inner whitespace, a control
  character or a non-ASCII character is a startup error that never shows it.
  A `401` or `503` logs a hint naming both variables (`503` also covers a server
  with no runner token configured).

HTTP mode keeps the runner's behaviour: the claim gate (`paused`, `run_limit`)
runs server-side in one transaction, the transcript, its provenance and the
`run_metrics` fields go in one `complete` request (so the separate metrics write
is a no-op), and a lost claim is still a `409` → the job is left alone. A lost
*claim response* costs nothing but an attempt: the server hands a job still
claimed by this `RUNNER_IDENTITY` back on the next poll (`resumed`, logged as
"resumed claim"; run budget not spent again — CONTRACT §1.3 "Claim recovery"),
and the job resumes from its checkpoint. Errors
are classified by status code only: `400`, `413`, `422` (a bad request) are
permanent; every other status (a `3xx` — redirects are never followed — and
`401`/`403`/`404` included) and every transport failure is `TRANSIENT_DB` —
retried, then released with the checkpoint kept, never marked failed. A failed `/control` read at the
between-jobs gate skips the cycle (no park/unpark change, no claim), like an
unreachable DB. The client is stdlib only
(`urllib`, default TLS verification), so there is no new dependency. The request timeout is
30 s, 300 s for `complete`. On startup the runner logs the server's
`GET /api/v1/asr/info` (API version, server version, schema, features).

**Deploy order is free**: the modes are chosen per host, so the server (with
`RUNNER_API_TOKEN` set) and the runner can ship in either order. Switch a host
over by setting both variables (the ansible role renders them) once the server
release that serves `/api/v1/asr/*` is live; until then, or to roll back, leave
both unset and the runner stays on `DATABASE_URL`. `runner/pilot.py` is not
affected — it still talks to Postgres directly. **Cutover:** once HTTP mode is
verified on a host, remove `DATABASE_URL` from its service env — otherwise a
self-update rollback to a pre-HTTP runner tag would silently fall back to the DB.

## Failures, retries and resume

Failures are classified (`_classify_failure`, CONTRACT §1.3 "Transient vs
permanent failures"). **Transient** ones — a lost DB connection, CUDA OOM, an
unreachable books share or an SMB/ffmpeg I/O error, an ffmpeg/ffprobe timeout —
are retried in place with exponential backoff and jitter; when those retries run
out the job goes back to `pending` **without** its attempt refunded (so the
3-attempt cap still bounds it; the last attempt fails it) with the error
recorded, and the main loop backs off before the next claim (and holds claims
while the share stays down). **Permanent** ones — a missing file on a reachable
share, undecodable audio, a bad path — mark the job failed, as before.

Long (chunked) jobs write a local checkpoint after every window, so a
restart, a crash, an exhausted retry or a mid-job GPU yield resumes at the next
window instead of 0 s (CONTRACT §1.3 "Resume checkpoints"). Between windows the
runner re-checks the park gate — `paused`, `phase='analyze'`, or gpu-arbiter's
`arbiter_yield` (migration 00018, CONTRACT §1.4) — and, if it closed, releases
the job (attempt refunded) and parks: an eviction costs at most one window.
Pausing therefore also stops a long job at its next window boundary. Single-pass
files (≤ `ASR_CHUNK_THRESHOLD_SECONDS`) and jobs whose checkpoint is disabled
finish first. While claims are held after a transient failure, the heartbeat,
self-update check and GPU gate keep running every poll.

| Variable | Default | What |
|---|---|---|
| `RUNNER_RETRY_BASE_SECONDS` | `10` | first backoff delay |
| `RUNNER_RETRY_FACTOR` | `3` | backoff multiplier (10 → 30 → 90 s) |
| `RUNNER_RETRY_MAX_SECONDS` | `300` | cap on one retry delay |
| `RUNNER_RETRY_JITTER` | `0.2` | ± fraction of random jitter on each delay |
| `RUNNER_RETRY_IO_ATTEMPTS` | `3` | retries for SMB/ffmpeg/ffprobe I/O errors and timeouts |
| `RUNNER_RETRY_OOM_ATTEMPTS` | `2` | retries per window after a CUDA OOM (`gc` + `torch.cuda.empty_cache()`, no sleep) |
| `RUNNER_RETRY_DB_ATTEMPTS` | `3` | reconnect-and-retry for a DB error while writing the transcript |
| `RUNNER_TRANSIENT_BACKOFF_MAX_SECONDS` | `600` | cap on the main-loop wait after consecutive transient releases |
| `RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS` | `120` | minimum ffmpeg timeout; the ffprobe timeout |
| `RUNNER_FFMPEG_TIMEOUT_FACTOR` | `0.5` | ffmpeg timeout = max(floor, factor × seconds of audio decoded) |
| `RUNNER_CHECKPOINT_DIR` | `C:\ProgramData\earmark-asr\checkpoints` (Windows), `<RUNNER_TMP_DIR>/earmark-asr-checkpoints` (else) | resume checkpoints; `off` disables; pruned after 7 days |

## Self-update: following the server, trying a branch, rolling back

Each poll, between jobs and outside the `analyze` phase, the runner compares the
version it runs (`VERSION` file, else `RUNNER_VERSION`) with
`runner_control.desired_runner_version`. When they differ and the update state is
`requested`, it fetches `runner/runner.py` at that ref from
`raw.githubusercontent.com/<RUNNER_SOURCE_REPO>/<ref>/`, runs the candidate's
`--self-check`, swaps it in atomically (keeping `runner.py.backup`), writes
`VERSION` and restarts, reporting `updating` → `success` | `failed` (CONTRACT
§1.4). It works the same in DB and HTTP mode. `RUNNER_SELF_UPDATE_ENABLED=false`
pins a host to its deployment tooling.

**Following the server.** With `RUNNER_FOLLOW_SERVER_VERSION=true` on the
earmark server (chart `mcp.runnerFollowServerVersion: true`), the server
writes its own release tag (`vX.Y.Z`) as the desired version at startup and
every minute, so a released and deployed earmark updates the runner with no
re-pin on the runner host. A non-release server build (`dev`, dirty) writes
nothing. An operator's explicit request always wins until it is cleared; a
follow target that failed is not requested again automatically until the
server's release changes — clearing the request re-arms following, which is how
you retry it. The runner's update-state stamps carry the target they belong to,
so an attempt at a target the server replaced meanwhile never marks the new
one, and the server does not replace a target while an attempt is in flight —
a clear made mid-attempt keeps the `updating` state, so following resumes only
once that attempt is past the 15-minute in-flight bound (CONTRACT §1.4
"Following the server version").

**Try a pull request's runner** — pin the PR head's full 40-character commit
SHA (branch names contain `/`, which the runner's ref check refuses):

```bash
curl -fsS -X POST https://earmark.example/api/v1/runner/update \
  -H "Authorization: Bearer $CONTROL_API_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"version":"<40-char sha>"}'
```

**Watch it** — `curl -fsS https://earmark.example/api/v1/status | jq .runnerUpdate`
(open), or `GET /api/v1/asr/control` with the runner token. Look for `state`
going `requested` → `updating` → `success`, `runningVersion` (`runnerVersion`)
becoming the SHA, and `desiredSource` (`desiredRunnerVersionSource`) =
`operator`. A job in flight or a batch analyze phase delays the swap until the
next between-jobs poll. `failed` comes with the reason in `error` (fetch
failure, `--self-check` failure, a non-writable install dir) and leaves the
running file unchanged. The host's service log has the same story: `self-update
requested: <old> -> <new> (requested by: operator)`, the fetched file's
sha256, and the restart.

**Roll back** — clear the request (`-d '{"version":""}'` or the Models page's
clear): with follow mode on, the server requests its release tag again within a
minute and the runner returns to it. Or pin an explicit older tag
(`-d '{"version":"v0.50.0"}'`), which stays until cleared. Rolling the server
back does not roll a following runner back (it only ever moves forward on its
own); pin the older tag for that.

**What does not follow.** Self-update replaces `runner.py` only. Everything the
host's deployment tooling installs stays as that tooling last applied it:

- the venv and its pip requirements — a `runner.py` that needs a new dependency
  cannot self-update into it (its `--self-check` fails the import, the update
  ends `failed`); ship the dependency through the host tooling first;
- the gpu-arbiter gate helper, the stop/reap helpers, and the service wrapper's
  configuration and environment (including `RUNNER_VERSION`).

Rolling an HTTP-mode host back to a runner tag **older than the HTTP API**
silently returns it to direct Postgres if `DATABASE_URL` is still in its service
env. Once it is removed (the cutover step above), such a candidate cannot import
and its `--self-check` refuses it.

## Running the tests

```bash
pip install psycopg2-binary pytest
python -m pytest runner/test_runner.py -v
```

`test_runner.py` exercises the queue logic, the capability descriptor, path
re-rooting, and the busy/pause gates with mocked Postgres. It imports only stdlib
+ psycopg2 — **no torch/NeMo**, so it runs on any machine with no GPU. earmark CI
runs this suite on every push.

## Pilot backends

`pilot.py` is a **one-shot** second-ASR pilot, separate from the production
runner. It re-transcribes the tracks of a few books with a second model and
stores the result **alongside** production in `pilot_transcripts` (migration
00017). It never touches `transcription_jobs`, `runner_control`, `transcripts`,
chunks or embeddings. It does not import `runner.py`. Its only write is one
transaction per finished track. A track that does not finish writes nothing.

Both backends produce **window-level text**: one segment per window, words
without start/end, `has_word_times=false`, casing and punctuation verbatim. The
asr_vote step aligns that text against the production (parakeet) word times, so
neither model needs timestamps.

| `--backend` | Model (revision via `PILOT_MODEL_REVISION`) | Runtime | Window (default / hard max) | `--batch-size` default |
|---|---|---|---|---|
| `granite` | `ibm-granite/granite-speech-4.1-2b` (base; pin `823ca793aa49925d4eb2e758709b7f2c98513e8e`) | transformers, bf16, `sdpa` (`flash_attention_2` if `flash_attn` is importable) | 90 s / 120 s | 16 |
| `canary` | `nvidia/canary-qwen-2.5b` | NeMo SALM (`speechlm2`), bf16 autocast on CUDA | 38 s / 40 s | 32 |

The Granite -plus timestamp mode was dropped: it budgets about 4× the output
tokens and ran at batch 1, an estimated ~14 h for the pilot set.

### How a track is processed

- **Track selection.** Tracks are the files of the given ASINs that have a
  production transcript: `book_metadata.asin`, then `book_dir`, then the jobs
  whose `file_path` directory equals `book_dir`, then `transcripts`.
- **Window planning.** Windows are cut from the **production** (parakeet) word
  times, read one track at a time. Each cut sits at the largest inter-word gap in
  the last 25% of the target window, so no word is split. No window exceeds the
  backend's hard max. With no production words, the cuts fall at fixed intervals.
  A final window shorter than 5 s is folded into the previous one when the merged
  window still fits the hard max.
- **Batching.** Windows go through `generate()` in batches of `--batch-size`,
  within a track and across tracks (short chapter files fill a batch together).
  - Granite: the audio is zero-padded to the longest window, the prompt is
    left-padded, and each row's new tokens are sliced off past the shared input
    length.
  - Canary: `SALM.generate` gets one prompt per row with padded `audios` and
    `audio_lens`.
  - `max_new_tokens` is sized by the batch's **longest** window: 5 tokens per
    audio second for Granite and 8 for Canary, × 1.25, with a floor of 64 / 128.
    Narration is about 2.3 words/s, roughly 3 tokens/s.
  - **Per-row stop (Granite).** A `transformers` `StoppingCriteria` stops each
    batch row on its own once its newest 8-token n-gram has occurred 3 times. In
    transformers 5.22.1 a criterion returns one flag per row, and `generate()`
    pads the finished rows. One re-reading row therefore no longer holds the
    whole batch until `max_new_tokens`.
  - A CUDA OOM halves the batch size and retries that batch. The smaller size is
    kept for the rest of the run, and the out-file records it as `batch_size_used`.
- **Audio.** Audio is decoded in chunks of contiguous windows (`ffmpeg -ss … -t …`
  to 16 kHz mono float32). A chunk lasts max(30 min, batch size × window) so it
  holds a full batch: Granite 16 × 90 s fits in 30 min, about 115 MB. In findings
  scope, only the merged spans are decoded. ffmpeg's output is streamed into a
  buffer sized for the chunk, so memory does not grow with track length. Each
  chunk has a timeout of 120 s + 5% of its length, and each window gets its own
  writable copy.
- **Granite prompt.** Taken verbatim from the card: `<|audio|>transcribe the speech
  with proper punctuation and capitalization.` It runs with `num_beams=1`,
  `do_sample=False` and `--repetition-penalty` (default 1.0: the base card gives
  none). `--no-repeat-ngram-size N` (default off) is for experiments only. Leaked
  special tokens such as `<|fim_middle|>` are stripped from the decoded text of
  both backends before it is stored.
- **Why Granite windows are 90 s (max 120 s).** On desktop-2 (The Fifth Season),
  windows under 130 s were 0/5 degenerate and about 95% word-complete against
  production. At 150 s and over, 45/65 were degenerate: the model transcribes
  the window, misses the end of the transcript, and re-reads it. Even the clean
  long windows dropped about 22% of the words.
- **Canary prompt.** `Transcribe the following: <audio_locator_tag>`, from the card.
- **Offline model loading.** Runs set `HF_HUB_OFFLINE=1`, and every model file is
  prefetched at deploy time. pilot.py reads the snapshot directories from the HF
  cache layout itself (`models--<org>--<name>/snapshots/<sha>/`). It never calls
  the hub, needs no `refs/main`, and hands the models local directories, never
  repo ids.
  - The snapshots are pinned in pilot.py as `DEFAULT_MODEL_REVISIONS`,
    `QWEN_REVISION` and `PREFETCH_ALLOW_PATTERNS`, and
    `--print-prefetch-spec` prints them.
  - Granite loads from its snapshot of `ibm-granite/granite-speech-4.1-2b`.
  - Canary needs two snapshots: `nvidia/canary-qwen-2.5b` (`config.json`,
    `model.safetensors`), and `Qwen/Qwen3-1.7B` at `70d244cc86ccca08cf5af4e1e306ecf908b1ad5e`
    for the LLM config and tokenizer files only.
  - `SALM.from_pretrained` is not used for Canary, because it would resolve the
    config's `pretrained_llm: Qwen/Qwen3-1.7B` by repo id. pilot.py repeats what
    NeMo's `HFHubMixin._from_pretrained` does instead: it reads `config.json`,
    points `pretrained_llm` and `tokenizer_path` at the local Qwen snapshot, sets
    `pretrained_weights=False`, then calls `SALM(cfg)` and
    `SALM._load_as_safetensor(model, model.safetensors, "cpu", strict=False)`.
    The Qwen weights are never read.
  - A missing snapshot or file fails the load. The error names the role's
    `asr_pilot_windows_<key>_allow_patterns` variable to fix.
  - Each load also sets `HF_HUB_OFFLINE=1` and `TRANSFORMERS_OFFLINE=1`
    in-process, so the run stays offline even if the deploy forgets to.
- **Degenerate windows.** A window is marked degenerate for one of these reasons:
  - `repetition`: an n-gram repeats back-to-back (a single word 8 times, longer
    n-grams 4 to 5 times), or a re-read: the same 8-word run 3 times or the same
    16-word run twice anywhere in the window;
  - `token_limit`: the window hit its token limit;
  - `overlong`: more than 4 words per audio second (narration is about 2.3);
  - `empty`: no text came back;
  - `language`: the text does not look like English. Two checks run with no
    extra dependencies. Text whose letters are mostly non-Latin (Japanese, for
    example) is flagged. Otherwise, with at least 8 tokens, the text is flagged
    when fewer than 15% of them are common English function words and Spanish,
    French, German or Portuguese function words score higher. Granite is
    multilingual (en, fr, de, es, pt, ja) and its card documents no way to pin
    the output language. Canary-Qwen is English-only, but it gets the same check.

  Its segment carries the optional keys `"degenerate": true` and
  `"degenerate_reason"`. The out-file lists every degenerate window.
- **`--scope findings`** (flag only; `full` is the default). It transcribes just
  the windows around a track's **held** findings, for targeted checks. A held
  finding is `patch_state='proposed'`, not superseded, with
  `end_sec > start_sec`, and its latest decision event not revoked by a `revoke`
  event is a `hold`. Spans are padded by ±5 s, each padded edge snaps to the
  largest production gap inside the pad, and overlapping spans are merged. Rows
  carry `scope='findings'`.
- **Idempotency.** A row is keyed by `(file_path, model_id, model_revision,
  scope)`. Tracks already stored are skipped. `--force` deletes the old row and
  inserts the new one in the same transaction.
- **Gaming check.** With `--arbiter-url`, gpu-arbiter `GET /status` is read
  before the model loads and before each track, decode chunk and batch. State `gaming` or `evicting` stops
  the run with exit 4. An unreadable status is retried once after 2 s and then
  counts as gaming.
- **Stop file.** If `PILOT_STOP_FILE` is set and that file exists, checked at the
  same points, the run stops cleanly with exit 5.
- **On either stop:** unfinished tracks, including those in the current batch,
  are not written. Finished tracks stay done, so a re-run resumes.
- **Run visibility (`step_runs`).** A real run writes one `step_runs` row
  (step `asr_pilot`, mode `write`), so it shows in the dashboard's **Running now**
  panel and `GET /api/v1/runs` next to decide and eval (CONTRACT §1.10).
  - The row is inserted at start, with total = tracks to do and message
    `loading model`.
  - It is updated after every batch with done = finished tracks and the
    message `track i/n · W windows · D degenerate · rtfx R · eta T`. The
    counters are `tracks_written`, `tracks_failed`, `tracks_skipped`,
    `windows`, `degenerate`, `audio_sec`, `rtfx` and `eta_sec`; all are integers,
    and rtfx and the ETA are wall clock including decode.
  - A writer thread heartbeats at least every 30 s (and at most every 2 s)
    while a long batch runs.
  - It is closed `done`; `failed` (a track failed, or an error); or `cancelled`
    (gaming, or `PILOT_STOP_FILE`).
  - It writes through its own autocommit connection with a 5 s statement
    timeout. A failed write is logged once (then every 20th) and never affects
    the run.
  - `--dry-run`, `--bench` and `--self-check` record nothing.
- **Write order.** The per-track JSON is written to the out dir **before** the
  DB write, so a failed write never loses the GPU work. Right before the write,
  the connection is pinged and reopened if it died during the track.
- **Metrics per track:**
  - `audio_sec`;
  - `wall_sec`: the track's share of batch time, split by audio length,
    excluding decode;
  - `rtfx = audio_sec / wall_sec`;
  - `peak_vram_mib` and `peak_reserved_mib`: the max over the batches the track
    was in;
  - out-file only: `decode_sec`, `batch_size` and `batch_size_used`. The table
    has no columns for these.

### CLI

```text
python pilot.py --backend {granite,canary} --asin A1,A2,...
                [--scope full|findings] [--limit-tracks N] [--track-limit-per-book N]
                [--batch-size N] [--repetition-penalty P] [--force] [--dry-run]
                [--out-dir DIR] [--arbiter-url URL] [--self-check]
                [--bench [--bench-batches 1,8,16,32] [--bench-windows 60,90,120] [--bench-max-sec S]]
                [--no-repeat-ngram-size N]
```

| Flag | Effect |
|---|---|
| `--track-limit-per-book N` | Keeps the first N tracks of each book (by `file_path`). The set is stable across re-runs. |
| `--limit-tracks N` | Caps how many not-yet-done tracks this run processes. |
| `--batch-size N` | Windows per `generate()` call. Defaults: granite 16, canary 32. |
| `--repetition-penalty P` | Granite only. Default 1.0 (off). |
| `--dry-run` | Prints one JSON line per track a real run would process, after the already-done filter and `--limit-tracks`, with its window plan. It reads the DB in a read-only session. It loads no model, decodes no audio and writes nothing. |
| `--bench` | Gathers windows from the tracks in `--asin` order, then by `file_path` within a book, until it has `max(--bench-batches) × 2` of them at the longest `--bench-windows` length. Batches span tracks. The total benched audio is capped at `--bench-max-sec`, default `max(--bench-batches) × 2 × longest window`: granite at 32 × 90 s is 5760 s, canary at 32 × 38 s is 2432 s. The window that would cross the cap is not taken, though at least one window always is. **`--limit-tracks` is ignored** in bench mode; `--track-limit-per-book` still applies. Every window length × batch size row re-plans **the same audio regions** at its window length, cutting at production pauses. It prints one JSON object: `{"bench": {backend, model_id, model_revision, file_path (first track), tracks, windows, windows_wanted, window_sec, window_secs, max_sec, results: [{window_sec, batch_size, batch_size_used, tracks, windows, batches, windows_per_batch: {mean, min}, starved, audio_sec, wall_sec, decode_sec, rtfx, peak_vram_mib, peak_reserved_mib, degenerate_windows, degenerate_rate, word_completeness}]}}`. `batches` counts the generate calls made. `word_completeness` is the multiset recall of the production words in each window's span (case and punctuation ignored, empty windows count as 0), or null without production words. A row is `starved` when there are fewer windows than its batch size, and a warning is logged. No DB writes. It runs the same gaming and stop-file checks as a real run (exit 4 / 5, nothing printed). It exits 3 when a sweep row failed (that row is `{window_sec, batch_size, error}`) or no window could be planned. |
| `--bench-windows 60,90,120` | Window lengths (s) for `--bench` to sweep, each within the backend's hard max. Default: the configured window. |
| `--no-repeat-ngram-size N` | Granite `generate()` `no_repeat_ngram_size`, for experiments. Default 0 (off). |
| `--out-dir` | Where each finished track's JSON goes (plan, segments, metrics, degenerate windows). The default is `PILOT_OUT_DIR`, else `<tempdir>/earmark-asr-pilot-out`. |
| `--self-check` | Loads the model and transcribes a bundled English clip, decoded through the normal ffmpeg path. It prints one JSON line `{backend, model, revision, torch, cuda, vram, clip, expected, output, wer, max_wer, language_scores, degenerate_reason, passed, attn_implementation, ffmpeg, ffprobe}`. It exits **6** when the transcript is not English, is degenerate, or has a WER above 0.35 against the expected text, and **2** when the clip is missing. Needs no DB. It cannot be combined with `--dry-run` or `--bench`. |
| `--print-prefetch-spec` | Prints the HF snapshots a backend loads as JSON (`{backend, hf_hub_cache, ignore_patterns, snapshots: [{role_key, repo_id, revision, allow_patterns}]}`), then exits 0. Needs no DB, no `--asin`, and no `PILOT_MODEL_REVISION`; the pinned default is used when it is unset. `test_pilot.py` asserts these lists match the homelab-ansible `asr_pilot_windows` role. |
| `--self-check-audio PATH` | Clip for `--self-check`; the expected text is `PATH` with a `.txt` suffix. Default: `testdata/selfcheck_en.flac` next to `pilot.py`, a 5.9 s LibriSpeech dev-clean utterance under CC BY 4.0 (see `runner/testdata/README.md`). |

### Environment

| Variable | Meaning |
|---|---|
| `DATABASE_URL` | Required, except with `--self-check`. |
| `PILOT_MODEL_REVISION` | **Required.** The HF commit sha to load. Unpinned runs are refused (exit 2). |
| `PILOT_MODEL_ID` | Defaults to the model in the table above. |
| `HF_HOME` | The pilot's own HF cache. Snapshots are read from the cache huggingface_hub 2.4.0 itself uses: `HF_HUB_CACHE`, else `HUGGINGFACE_HUB_CACHE`, else `$HF_HOME/hub`, with `HF_HOME` defaulting to `$XDG_CACHE_HOME/huggingface` (`~/.cache/huggingface`). |
| `PILOT_QWEN_MODEL_ID`, `PILOT_QWEN_REVISION` | Canary's LLM snapshot. Defaults: `Qwen/Qwen3-1.7B` at `70d244cc86ccca08cf5af4e1e306ecf908b1ad5e`. |
| `BOOKS_MOUNT`, `BOOKS_DB_ROOT`, `BOOKS_PATH_ENCODING` | Same meaning as in `runner.py`. |
| `FFMPEG_BIN`, `FFPROBE_BIN` | Default `ffmpeg` / `ffprobe`. `runner.py` has no env names for these; it runs them from `PATH`. |
| `PILOT_WINDOW_SEC` | Target window length. Values above the backend's hard max are a config error. |
| `PILOT_DEVICE` | Default `cuda`. bf16 autocast (Canary) is only used on a CUDA device. |
| `PILOT_OUT_DIR` | Default out dir when `--out-dir` is not given. |
| `PILOT_STOP_FILE` | Optional path. If the file exists, the run stops cleanly with exit 5. |

**Exit codes:** `0` ok, `2` config error, `3` some tracks failed, `4` stopped for gaming, `5` stopped by `PILOT_STOP_FILE`, `6` `--self-check` transcript wrong or not English.

### Install layout

The asr_pilot_windows role (homelab-ansible) installs the pilot on desktop-2:

- `C:\Program Files\earmark-asr-pilot\pilot.py`, fetched with a sha256 pin from
  an earmark ref.
- `testdata\selfcheck_en.flac` and `selfcheck_en.txt` next to it, pinned the same
  way (sha256 in `runner/testdata/README.md`). They are needed by `--self-check`;
  without them it exits 2.
- Two venvs: `...\venv-granite` (`requirements-pilot-granite.txt`) and
  `...\venv-canary` (`requirements-pilot-canary.txt`).
- Data under `C:\ProgramData\earmark-asr-pilot\{hf,out,logs}`, plus its own
  `uv-python`.

Both venvs are **separate from the frozen production venv** (torch
2.12.0+cu130, nemo_toolkit 2.7.3, transformers 4.57.6) and must never be
installed into it. Granite needs transformers ≥ 5.8, and SALM needs NeMo trunk.
The path must not contain `C:\Program Files\earmark-asr\runner.py`, because the
one-runner reaper kills anything that does. Both requirements files are fully
pinned for Windows x86_64 / CPython 3.12. `flash_attn` is not included, since it
has no official Windows wheels, so Granite runs on `sdpa`. Install each with:

```text
uv pip install --no-deps -r <file> --extra-index-url https://download.pytorch.org/whl/cu130 --index-strategy unsafe-best-match
```

### Expected cost (UNMEASURED)

None of this has run on real hardware. The pilot set is 143 h of audio.

- **Target:** RTFx ≥ 100 for each backend, which is about 1 h per backend over
  the whole set.
- **Granite 2B (base):** the Open ASR leaderboard lists RTFx 231. Expect about
  4–6 GB of bf16 weights plus activations for 16 × 90 s windows.
- **Canary-Qwen 2.5B:** the model card reports RTFx 418 on an A100 (batched).
  Expect about 5–6 GB of weights plus 32 × 38 s windows.

Measure both with `--bench` on desktop-2 before a full run, and set
`--batch-size` from the result.

### Tests

`python -m pytest runner/test_pilot.py -v` stubs the backend, the decoder and
Postgres. It needs no torch, transformers, NeMo, numpy or ffmpeg.
