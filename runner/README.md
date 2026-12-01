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

Not deployed from this repo: the runner is a native host service on a GPU
machine, not a Kubernetes pod. The host install owns the host concerns — a
Python 3.12 venv, the cu130 torch + NeMo install (see `requirements.txt`), a
service unit, the env file (the `DATABASE_URL` DSN, or the `EARMARK_API_URL` +
`EARMARK_RUNNER_TOKEN` pair for the HTTP API), a read-only mount of the books
library, and optional GPU-arbiter wiring. Pin `runner.py` to the same earmark
tag as the server, so the contract, runner, and tests version together.

Configuration is entirely env-driven (systemd `EnvironmentFile`); see the module
docstring in `runner.py` for the full variable list. There are no secrets or
host-specific values baked into the source — the code defaults are generic and
the host install supplies the real values.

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
both unset and the runner stays on `DATABASE_URL`. **Cutover:** once HTTP mode is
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
