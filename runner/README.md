# ASR Runner

`runner.py` is the external transcription worker that feeds earmark. It runs
**outside** the earmark Go service — natively on a CUDA GPU host — and is the
producer side of the [`docs/CONTRACT.md`](../docs/CONTRACT.md) interface.

## What it does

Claims pending jobs from the `transcription_jobs` queue through the earmark
server's runner API (see [Transport](#transport-the-runner-api)), transcribes
the audio file with NVIDIA NeMo Parakeet-TDT (word-level timestamps native — no
separate alignment stage), and hands back the transcript and its `run_metrics`
in the JSON shape `docs/CONTRACT.md` specifies; the server writes the
`transcripts` + `run_metrics` rows. The runner has no database connection. The
Go service never transcribes; it only enqueues jobs and indexes the results.

It also reacts to the `runner_control` gate (CONTRACT §1.4): besides the
`paused`/`run_limit` claim gate, when `paused` or `phase='analyze'` it **parks its
GPU model to host RAM** (`asr_model.cpu()` + `torch.cuda.empty_cache()`) so a
different GPU tenant can use the card, and restores it (`asr_model.cuda()`) when
active again. A missing or NULL `phase` reads as `idle`.

Each transcript row also carries what produced it and the book's embedded
identity (CONTRACT §1.2, migration 00006): the ASIN tag ffprobe reports in the
file's format/stream tags (`ASIN`, `AUDIBLE_ASIN`, `----:<mean>:ASIN`;
validated, else NULL) as `embedded_asin`, and the provenance the Go side stamps
the asr recipe from — `asr_model_sha256` (sha256 of the `.nemo` the HF cache holds for the model —
`try_to_load_from_cache`, as NeMo does — streamed and computed once per
process at model load), `asr_runner_version` (NULL when the version is
unknown, so the row is not stamped), and `asr_params` (compute type, chunk/segment geometry,
diarization, biasing).
OpenTelemetry in the runner is not implemented yet.

`docs/CONTRACT.md` is **authoritative** for column names, env-var names, the
capability vocabulary (§2.13), and the result shape. This file is just orientation.

## Deployment

Not deployed from this repo: the runner is a native host service on a GPU
machine, not a Kubernetes pod. The host install owns the host concerns — a
Python 3.12 venv, the cu130 torch + NeMo install (see `requirements.txt`), a
service unit, the env file (the `EARMARK_API_URL` + `EARMARK_RUNNER_TOKEN`
pair), a read-only mount of the books
library, and optional GPU-arbiter wiring. Pin `runner.py` to the same earmark
tag as the server, so the contract, runner, and tests version together.

Configuration is entirely env-driven (systemd `EnvironmentFile`); see the module
docstring in `runner.py` for the full variable list. There are no secrets or
host-specific values baked into the source — the code defaults are generic and
the host install supplies the real values.

## Transport: the runner API

The runner reaches the queue and `runner_control` only through the earmark
server's authenticated `/api/v1/asr/*` routes (CONTRACT §2.12.3): every claim,
heartbeat, control read, completion, release and failure. Both variables are
**required**; the runner refuses to start (and `--self-check` fails) naming
both when either is unset. The URL is logged once at startup, never the token.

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

The claim gate (`paused`, `run_limit`) and the 3-attempt cap run server-side in
one transaction; the transcript, its provenance and the `run_metrics` fields go
in one `complete` request, which is idempotent (a retry after a lost response is
answered `alreadyDone`); and a lost claim is a `409` → the job is left alone. A
lost *claim response* costs nothing but an attempt: the server hands a job still
claimed by this `RUNNER_IDENTITY` back on the next poll (`resumed`, logged as
"resumed claim"; run budget not spent again — CONTRACT §1.3 "Claim recovery"),
and the job resumes from its checkpoint. Errors
are classified by status code only: `400`, `413`, `422` (a bad request) are
permanent; every other status (a `3xx` — redirects are never followed — and
`401`/`403`/`404` included) and every transport failure is transient
(`TRANSIENT_DB` in the code) — retried, then released with the checkpoint kept,
never marked failed. A failed `/control` read at the between-jobs gate skips the
cycle (no park/unpark change, no claim). The client is stdlib only (`urllib`,
default TLS verification), so the runner needs no database driver. The request
timeout is 30 s, 300 s for `complete`. On startup the runner logs the server's
`GET /api/v1/asr/info` (API version, server version, schema, features).

## Word boosting and the book lexicon

Off unless `ASR_BIASING_ENABLED=true` (and the provider supports `biasing`);
with it off the runner sends no terms, reports `appliesLexicons: false` and
`lexiconId: null`, and its output is unchanged. With it on, the terms come
from the claim (CONTRACT §2.21 "How the runner uses it"):

- **The book lexicon wins.** When the claim carries `job.lexicon`
  (`{id, asrTerms}`, the book's current lexicon) the runner boosts with its
  `asrTerms`; `book_metadata.bias_terms` (`job.biasTerms`) is the fallback
  only when there is no lexicon. The two are never merged.
- **NeMo splits the lexicon's terms, not `bias_terms`.** The NeMo provider
  splits the lexicon's `asrTerms` into single words, deduplicated
  case-insensitively and keeping the first spelling (the bench: phrases
  5.8 % WER, split words 3.2 %). `bias_terms` fallback terms are sent whole,
  exactly as before the lexicon existed. The provider decides from the
  terms' source, which `transcribe(…, bias_terms, bias_source)` receives
  with the terms.
- **Provenance.** `capsSkippedReason` names the source when boosting is
  skipped ("lexicon terms" / "bias terms"). `complete` carries `lexiconId` —
  the claim's lexicon id — only when `capsApplied.context_biasing` is true and
  the terms were the lexicon's; otherwise null. The server keeps it as
  `transcripts.lexicon_id` when it is one of the book's lexicons (an older
  one, regenerated mid-job, is kept and counts as stale).
- **The gate.** The self-report on every heartbeat carries `appliesLexicons`
  (= `ASR_BIASING_ENABLED` or `ASR_NEMOTRON_ENABLED`). The server counts a book whose transcripts predate
  its lexicon as a `redo` only while a runner reporting `true` was seen in the
  last 7 days; otherwise it is `not_applied` (CONTRACT §2.21 "Coverage").

## Nemotron with the drop guard (`ASR_NEMOTRON_ENABLED`)

Off by default; off, no Nemotron code runs and the runner's requests are
byte-identical to a runner without it (`test_runner.py`
`NemotronFlagOffParityTests`). On (CONTRACT §2.22), every job runs parakeet
first, exactly as today: its transcript is the reference and the fallback.
Then, for a job whose claim carries a lexicon, a second pass:

1. The file is downmixed once to 16 kHz mono and cut into windows of at most
   `ASR_NEMOTRON_WINDOW_SECONDS` (300) at the reference's pauses.
2. Each window goes to NeMo-Speech.cpp's `nemo-speech serve`
   (`POST /v1/chat/completions`) with the prompt "Transcribe with punctuation
   and capitalization. Context terms: <the lexicon's asrTerms, whole>." —
   `ASR_NEMOTRON_CONCURRENCY` (4) at a time, each with a per-request deadline
   (`30 + 0.1 ×` its seconds of audio) after which it is sent again.
3. The **drop guard** (a port of the bench's `guard.py`) aligns Nemotron's
   text to parakeet's, flags skipped passages, loops, invented or cut-short
   windows and term-list echoes, retries each flagged span on a clip of at
   most 90 s (greedy, then two sampled tries) and fills what is still missing
   from parakeet's words, marked `"src": "ref"`. Every word's times come from
   parakeet's.
4. `complete` carries the Nemotron transcript, the lexicon's id and the
   guard's report as `metrics.asrGuard` (`run_metrics.asr_guard`).

A book without a lexicon keeps its parakeet transcript (`asrGuard.reason`
`no_lexicon`): Nemotron passed Gate 0 only with one, and the book stays a
lexicon `redo` until it has one. Any error in the pass (server will not start,
a window fails every try) is logged and the job completes with parakeet's
transcript (`reason` `error`); a shutdown, GPU yield or lost claim stop it like
any job.

**GPU.** Nemotron NVFP4 needs the whole 32 GB card. With
`ASR_NEMOTRON_SERVER_CMD` (a JSON argv array) the runner parks parakeet to
host RAM, starts the server for the pass, waits for `GET /v1/models`, and
stops it after (on Windows inside a kill-on-close job object, so the service
dying never strands it on the GPU); each pass pays one model load (19–33 s
measured). Unset, the runner uses a server someone else keeps up at
`ASR_NEMOTRON_URL` and parks nothing. It refuses to start a server when
something already answers at the URL. Output: `<RUNNER_TMP_DIR>/nemo-speech-serve.log`.

Deployment example (desktop-2):

```text
ASR_MODEL=nvidia/parakeet-tdt-1.1b
ASR_NEMOTRON_ENABLED=true
ASR_NEMOTRON_SERVER_CMD=["C:\\Program Files\\earmark-asr\\nemo-speech\\bin\\nemo-speech.exe","serve","--asr-model","C:\\ProgramData\\earmark-asr\\models\\NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4.gguf","--host","127.0.0.1","--port","8080"]
ASR_NEMOTRON_MODEL_FILE=C:\ProgramData\earmark-asr\models\NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4.gguf
```

## Failures, retries and resume

Failures are classified (`_classify_failure`, CONTRACT §1.3 "Transient vs
permanent failures"). **Transient** ones — an unreachable control plane, CUDA OOM, an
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
runner re-checks the park gate — `paused` or `phase='analyze'` (CONTRACT §1.4)
— and, if it closed, releases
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
| `RUNNER_RETRY_DB_ATTEMPTS` | `3` | retries for a control-plane error while handing back the transcript |
| `RUNNER_TRANSIENT_BACKOFF_MAX_SECONDS` | `600` | cap on the main-loop wait after consecutive transient releases |
| `RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS` | `120` | minimum ffmpeg timeout; the ffprobe timeout |
| `RUNNER_FFMPEG_TIMEOUT_FACTOR` | `0.5` | ffmpeg timeout = max(floor, factor × seconds of audio decoded) |
| `RUNNER_CHECKPOINT_DIR` | `C:\ProgramData\earmark-asr\checkpoints` (Windows), `<RUNNER_TMP_DIR>/earmark-asr-checkpoints` (else) | resume checkpoints; `off` disables; pruned after 7 days |

## Self-update: following the server, trying a branch, rolling back

Each poll, between jobs and outside the `analyze` phase, the runner compares the
version it runs (`VERSION` file, else `RUNNER_VERSION`) with
`runner_control.desired_runner_version`. When they differ and the update state is
`requested`, it fetches `runner/runner.py` for that ref from the earmark server
(`GET /api/v1/asr/runner-source?version=<ref>`, with `EARMARK_RUNNER_TOKEN`): the
file built into the server, checked against its `X-Runner-Source-SHA256` header,
so the runner host needs no GitHub access. The server serves only its own build
(its `vX.Y.Z` tag or full commit SHA); for any other ref it answers `404` and the
runner falls back to `raw.githubusercontent.com/<RUNNER_SOURCE_REPO>/<ref>/`, which
works only while the repository is public. Nothing but a `404` falls back: a
`401`/`403` (token), a server error or a digest mismatch fails the update. It then
runs the candidate's `--self-check`, swaps it in atomically (keeping `runner.py.backup`), writes
`VERSION` and restarts, reporting `updating` → `success` | `failed` (CONTRACT
§1.4). `RUNNER_SELF_UPDATE_ENABLED=false`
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
SHA (branch names contain `/`, which the runner's ref check refuses). The
earmark server serves only its own build, so a SHA that is not the deployed
server's commit comes from GitHub raw: that works only while the repository is
public. With a private repository, deploy that commit's server image instead.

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

A candidate's `--self-check` runs with the host's environment, so it must accept
`EARMARK_API_URL` + `EARMARK_RUNNER_TOKEN`. A runner tag **older than the HTTP
API** needs `DATABASE_URL` instead: on a host without it, that candidate cannot
import, its `--self-check` refuses it and the update ends `failed`.

## Running the tests

```bash
pip install pytest
python -m pytest runner/test_runner.py -v
```

`test_runner.py` exercises the claim/complete logic, the capability descriptor,
path re-rooting, and the busy/pause gates against an in-process fake and a local
fake HTTP server. It imports only the stdlib — **no torch/NeMo, no psycopg2** —
so it runs on any machine with no GPU. earmark CI runs this suite on every push.

The one-off `resegment.py` backfill is the exception: it connects to Postgres
directly (`DATABASE_URL`) and needs `pip install -r runner/requirements-resegment.txt`
to run. Its pure helpers (which rows change, backstep and duplicate counts) are
tested in `test_runner.py` without that driver, which it imports only in `main()`.

## Re-segmenting stored transcripts (`resegment.py`)

```bash
cd runner
python3 resegment.py --emit-segments /tmp/reseg-new.jsonl      # dry run 1: new segments of every changed row
earmark chunk-count < /tmp/reseg-new.jsonl > /tmp/reseg-counts.jsonl   # chunks each would re-embed into
python3 resegment.py --chunk-counts /tmp/reseg-counts.jsonl --report /tmp/reseg.jsonl   # dry run 2
python3 resegment.py --chunk-counts /tmp/reseg-counts.jsonl --apply --backup-dir /tmp/reseg-backup \
  --ids-file /tmp/reseg.ids --limit 5                           # smoke test on 5 of the reported rows
python3 resegment.py --chunk-counts /tmp/reseg-counts.jsonl --apply --backup-dir /tmp/reseg-backup \
  --ids-file /tmp/reseg.ids
```

Dry runs use a read-only session and write nothing. `earmark chunk-count` is
the Go chunker with no database: run it with the deployment's `CHUNK_SIZE`
(e.g. `kubectl exec -i -n earmark deploy/earmark-ingest -- /earmark chunk-count`,
or `go run . chunk-count --chunk-size 512` from the repo root).

A row is rewritten when its words or their grouping change, not when its
segment count does (CONTRACT §1.2.1). The report has one JSON line per changed
row: words and segments before → after, exact duplicate words and time
backsteps before → after, `kind` (`words` when the word stream changes —
a word's `(word, start, end, src)`, `src` being the Nemotron guard's `"ref"`
marker, which re-segmenting keeps —
`boundaries` when only the grouping does), the file's transcript count, the
job's status, its chunk, live-finding and accepted/applied-finding counts,
`chunks_kept_at_least` (the chunk count the re-embed builds; `tail_bound`
`exact` from `--chunk-counts`, else `lower_bound`), `tail_proposed_findings`,
and `raw_text_action`. A row that still has a backstep after re-segmenting is
logged as a warning. Statements time out after 60 s, and `--sleep` (default
0.05 s) paces the per-row reads.

`raw_text` is rebuilt (segment texts joined by single spaces, as the runner
does) only for rows whose words change and whose stored `raw_text` is exactly
that form of the old segments; otherwise it is kept (`kept_not_runner_form`).
These rows are reported but never written:

| `status` | Why |
|---|---|
| `held_textless` | a segment has `text` but no `words`; re-segmenting would drop its text |
| `held_text_mismatch` | a segment's `text` is not the join of its `words` (the runner never writes one); re-segmenting would replace that text |
| `held_empty` | the result would be empty (stored `words` missing) |
| `held_decided` | accepted/applied findings: the re-embed retires them as `stale` (`chunk_changed`) and reanchor does not restore them (CONTRACT §2.17). `--allow-decided` writes the row anyway |
| `held_tail_findings` | the re-embed builds fewer chunks and a `proposed` finding is addressed to the dropped tail: the prune retires it as `stale` (terminal) and reanchor reads only proposed/unanchorable findings, so it would be lost. Without `--chunk-counts` the count is a lower bound, so more rows are held than need to be |

The `UPDATE` re-checks both holds, so a finding decided or proposed into the
tail mid-run also holds the row (`held_at_write`, a second report line).
The closing summary line counts `changed` (rows whose content would change),
`writable` (those not held at the dry check or by the `UPDATE` guard),
`written`, and `not_written` by reason.

`--apply` saves each row's old `segments` and `raw_text` to
`<backup-dir>/<id>.json` before updating it. If the `UPDATE` raises, the
backup is deleted only when the row is confirmed not to hold the new segments;
otherwise it is kept and its path printed. Then, for each rewritten file:

```bash
earmark requeue --reembed "<file path>" --yes   # rebuild its chunks
earmark reanchor --book "<file path>" --yes     # re-anchor its proposed findings
```
