#!/usr/bin/env python3
"""
asr-runner — CUDA transcription worker for earmark.

Claims pending jobs from earmark's transcription queue, transcribes the audio
files with NVIDIA NeMo Parakeet-TDT (word-level timestamps native — no separate
alignment stage), and hands the results back per the CONTRACT.md JSON shape.
Every queue and runner_control read and write goes through the earmark server's
authenticated /api/v1/asr/* routes (CONTRACT §2.12); the runner never talks to
Postgres itself.

The job-queue protocol (claim, heartbeat, mark_done/failed, busy-flag gate,
path-traversal guard) is engine-agnostic. Claims are gated by runner_control
(CONTRACT §1.4): the durable `paused` flag plus a `run_limit` counter (NULL =
unlimited) that the server decrements per claim for bounded runs (e.g. a
single-job smoke test driven by the Go control API).

GPU self-parking (CONTRACT §1.4): when the runner is paused or runner_control.phase
is 'analyze', it moves its NeMo model OFF the GPU (asr_model.cpu() +
torch.cuda.empty_cache(), parking weights in host RAM — seconds, not a from-disk
reload) so a different GPU tenant (a future eval-judge LLM) can use the card. When
active again (not paused AND phase in NULL/'idle'/'transcribe') it restores the
model (asr_model.cuda()). The park/unpark only happen at the gate between jobs
(a chunked job yields between windows and parks at the next gate — see
_maybe_yield_mid_job), and only on a state change. A missing phase degrades to
'idle' (model stays on GPU).

Keep-awake (RUNNER_KEEP_AWAKE): on a GPU workstation that idle-sleeps, a sleeping
host stops the queue. So while there is work the runner asks Windows to keep the
system awake, and lets it sleep again once there is none. It holds the host awake
when a job is in flight, when claimable pending work exists and the control gate
would let it be claimed, or while the batch coordinator is in phase 'transcribe'
or 'analyze' (during 'analyze' the runner is parked, but an eval judge on the same
host is busy). It uses SetThreadExecutionState(ES_CONTINUOUS | ES_SYSTEM_REQUIRED)
— never ES_DISPLAY_REQUIRED / ES_AWAYMODE_REQUIRED — called only on a state change
and only from the main-loop thread (the long-lived thread that runs main() and
transcribes; the request is per-thread and dies with it). Any evaluation failure
releases the hold rather than keeping a host awake while no progress is possible.
This works from a Windows service in session 0 under a non-admin account: the API
needs no privilege, the system "tracks each thread that calls
SetThreadExecutionState" with no interactive-session requirement, and powercfg
/requests + /requestsoverride list "Process, Service, or Driver" as the callers
whose requests block sleep. It only blocks *idle* sleep — never a user-initiated
sleep, lid close or power button — and is released as soon as the work is done,
as the System Sleep Criteria page asks ("Avoid holding ES_SYSTEM_REQUIRED |
ES_CONTINUOUS indefinitely").
See: https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-setthreadexecutionstate
     https://learn.microsoft.com/en-us/windows/win32/power/system-sleep-criteria
     https://learn.microsoft.com/en-us/windows-hardware/design/device-experiences/powercfg-command-line-options
The host-local busy flag (RUNNER_BUSY_FLAG_PATH) is not an input: it pauses claims
for another local GPU tenant, and that tenant's work is no reason to let the host
sleep.

Verified on RTX 5090 (Blackwell, torch 2.12.0+cu130, 2026-06-07): model load,
transcribe(timestamps=True), word timestamps in seconds (hyp.timestamp['word']),
segment text (hyp.timestamp['segment']), bfloat16, and the contract mapping all
work end-to-end.

Long-form chunking verified on RTX 5090 (32 GB, NeMo 2.7.3, 2026-06-10):
single-pass full-attention inference scales ~quadratically in VRAM and OOMs
above ~18 min of audio on the 32 GB card (15 min ≈ 16 GB peak, 18 min ≈ 23 GB
peak, 20 min OOMs). The published "~3 h single pass" figure does NOT hold here.
So the chunked path uses split-and-stitch: ffmpeg-cut the file into overlapping
windows, transcribe each single-pass, and stitch word/segment timestamps back to
absolute file offsets (de-duplicating the overlap). Validated on a 90-min 1984
clip: 9 × 600 s windows, 8.2 GB peak, 0 non-monotonic word boundaries, words
spanning 0.96 s → 5399.68 s. NOT yet exercised on hardware: the diarization
(Sortformer) path — it stays flagged below.

Control-plane transport (logged once at startup; never the token):
    EARMARK_API_URL + EARMARK_RUNNER_TOKEN are both required. main() and
    --self-check exit with an error naming them when either is unset; a
    malformed value (credentials in the URL, http:// without
    EARMARK_API_ALLOW_HTTP=1, whitespace in the token, ...) fails the import.
    `import runner` with neither set still works (runner/resegment.py and the
    tests import it).

Environment variables (systemd EnvironmentFile on Linux, the service XML on Windows):
    EARMARK_API_URL             required: earmark base URL (e.g. https://earmark.example.com;
                                https only — http:// needs EARMARK_API_ALLOW_HTTP=1; no
                                credentials, query or fragment; a trailing / is fine;
                                redirects are not followed)
    EARMARK_RUNNER_TOKEN        required: bearer token; the server's RUNNER_API_TOKEN
                                (printable ASCII without spaces)
    EARMARK_API_ALLOW_HTTP      default: unset. 1 allows an http:// EARMARK_API_URL (the token
                                is then sent unencrypted; trusted local setups only)
    ASR_BACKEND                 default: nemo-parakeet (backend selector)
    ASR_FAMILY                  default: nemo-parakeet (CONTRACT §2.13 family id → run_metrics.asr_family)
    ASR_RUNTIME                 default: nemo-cuda (CONTRACT §2.13 runtime id → run_metrics.asr_runtime)
    ASR_CAPABILITIES            default: unset (optional JSON map of advertised caps, §2.13)
    ASR_MODEL                   default: nvidia/parakeet-tdt-0.6b-v3
    ASR_DIARIZE                 default: false (true enables NeMo Sortformer)
    ASR_COMPUTE_TYPE            default: bfloat16
    ASR_CHUNK_THRESHOLD_SECONDS default: 900 (single-pass below; chunked above)
    ASR_BIASING_ENABLED         default: false (true applies NeMo boosting_tree word-boosting with the
                                book's lexicon asr_terms, else its bias_terms; and reports
                                appliesLexicons, so the server counts lexicon redos)
    ASR_BIASING_ALPHA           default: 2.5 (boosting weight; 2–3 is typical, ≥6 injects terms)
    ASR_NEMOTRON_ENABLED        default: false (also 1/0, yes/no, on/off; anything else fails startup).
                                true adds the Nemotron 3.5 Transcribe pass + drop guard after
                                parakeet for every job whose claim carries a lexicon
                                (CONTRACT §2.22); refused with ASR_DIARIZE=true. The
                                ASR_NEMOTRON_* below are read only when it is on:
    ASR_NEMOTRON_URL            default: http://127.0.0.1:8080 (nemo-speech serve; no proxies, no auth)
    ASR_NEMOTRON_SERVER_CMD     default: unset (server managed elsewhere). A JSON argv array: the
                                runner parks parakeet, starts it per pass and stops it after
                                (log: <RUNNER_TMP_DIR>/nemo-speech-serve.log)
    ASR_NEMOTRON_SERVER_START_TIMEOUT_SECONDS  default: 300
    ASR_NEMOTRON_MODEL          default: NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4 (model_name)
    ASR_NEMOTRON_MODEL_FILE     default: unset (GGUF path; its sha256 is asr_model_sha256)
    ASR_NEMOTRON_WINDOW_SECONDS default: 300 (longest request, cut at the reference's pauses)
    ASR_NEMOTRON_CONCURRENCY    default: 4 (requests in flight)
    ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS  default: 0 = 30 + 0.1 × seconds of audio (per-request deadline)
    ASR_NEMOTRON_REQUEST_ATTEMPTS         default: 3 (tries per window; guard retry clips use 2)
    RUNNER_IDENTITY             default: earmark-runner-pid-<pid>
    RUNNER_POLL_INTERVAL_SECONDS  default: 30
    RUNNER_HEARTBEAT_SECONDS    default: 60
    RUNNER_BUSY_FLAG_PATH       default: /tmp/earmark-asr-busy
    RUNNER_TMP_DIR              default: tempfile.gettempdir() (/tmp on Linux, %TEMP% on Windows).
                                Where the mono/chunk WAVs and the biasing phrases file are
                                created (mkstemp: 0600 on POSIX, directory ACL on Windows);
                                when set, also Python's tempfile.tempdir. Must already exist
                                and be writable, and on Windows be short enough that temp paths
                                stay under MAX_PATH; otherwise startup and --self-check fail.
    BOOKS_MOUNT                 default: /mnt/media/books (this host's books mount; a UNC path on Windows)
    BOOKS_DB_ROOT               default: /books (root the DB file_path is rooted at,
                                i.e. the Go producer's container BOOKS_DIR; re-rooted onto BOOKS_MOUNT)
    BOOKS_PATH_ENCODING         default: none. `sfm` encodes the NTFS-illegal characters in each
                                re-rooted path component (never the BOOKS_MOUNT prefix) to the
                                Services-for-Mac private-use code points, matching a Samba share
                                with `fruit:encoding = native` + vfs_catia (e.g. TrueNAS
                                aapl_name_mangling). Needed for names containing ':' etc. over SMB
                                from Windows. Any other value is rejected at startup.
    RUNNER_KEEP_AWAKE           default: auto (on for Windows, off elsewhere). true/false
                                (also 1/0, yes/no, on/off; case-insensitive) force it. When on,
                                hold the host awake while a job is in flight, claimable work is
                                pending (not paused, run_limit not 0, phase not 'analyze'), or
                                the batch phase is 'transcribe'/'analyze'. Forcing true on a
                                non-Windows host logs once and no-ops. Invalid → startup fails.
    RUNNER_RETRY_BASE_SECONDS   default: 10   } transient-retry backoff (CONTRACT §1.3):
    RUNNER_RETRY_FACTOR         default: 3    } min(MAX, BASE × FACTOR^(n-1)) × U(1 ± JITTER)
    RUNNER_RETRY_MAX_SECONDS    default: 300  }
    RUNNER_RETRY_JITTER         default: 0.2  }
    RUNNER_RETRY_IO_ATTEMPTS    default: 3 (SMB/ffmpeg/ffprobe I/O errors and timeouts)
    RUNNER_RETRY_OOM_ATTEMPTS   default: 2 (per window, after gc + torch.cuda.empty_cache)
    RUNNER_RETRY_DB_ATTEMPTS    default: 3 (control-plane errors writing the transcript)
    RUNNER_TRANSIENT_BACKOFF_MAX_SECONDS default: 600 (main-loop wait after transient releases)
    RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS  default: 120 (also the ffprobe timeout)
    RUNNER_FFMPEG_TIMEOUT_FACTOR         default: 0.5 (× seconds of audio an ffmpeg call decodes)
    RUNNER_CHECKPOINT_DIR       default: C:\\ProgramData\\earmark-asr\\checkpoints on Windows,
                                <RUNNER_TMP_DIR>/earmark-asr-checkpoints elsewhere; "off" disables.
                                Per-job resume-from-window checkpoints (CONTRACT §1.3).

HF_TOKEN is NOT required — Parakeet-TDT and NeMo Sortformer are public models.
"""

from __future__ import annotations

import abc
import base64
import bisect
import collections
import concurrent.futures
import contextlib
import ctypes
import errno
import gc
import hashlib
import http.client
import importlib.util
import io
import itertools
import json
import logging
import math
import os
import posixpath
import random
import re
import shutil
import signal
import socket
import ssl
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import unicodedata
import urllib.error
import urllib.parse
import urllib.request
import wave
from datetime import datetime, timezone
from pathlib import Path, PurePath, PurePosixPath, PureWindowsPath
from typing import Any, TypeVar

# ---------------------------------------------------------------------------
# Configuration (env var names fixed by CONTRACT.md §2.4)
# ---------------------------------------------------------------------------

def _transport_config(env: Any) -> tuple[str | None, str | None]:
    """
    Read the control-plane transport from EARMARK_API_URL + EARMARK_RUNNER_TOKEN.

    Both set (non-blank) → (base_url without a trailing '/', token). Neither →
    (None, None), so `import runner` keeps working without them (resegment.py
    and the tests import it); main() and --self-check refuse to start then
    (_require_transport). Exactly one → ValueError, raised at import so a
    half-configured host fails startup and --self-check loudly.

    The URL must be https:// with a host — http:// only with
    EARMARK_API_ALLOW_HTTP=1, since the bearer token rides on every request —
    and carry no credentials (user:pass@host), query or fragment: the route is
    appended to the base, so a '?' or '#' would swallow it and every call would
    404 forever. The token must be printable ASCII without spaces (anything else
    cannot go in an HTTP header). No error echoes the URL or the token.
    """
    url = (env.get("EARMARK_API_URL") or "").strip()
    token = (env.get("EARMARK_RUNNER_TOKEN") or "").strip()
    if not url and not token:
        return None, None
    if not url or not token:
        have, missing = (
            ("EARMARK_API_URL", "EARMARK_RUNNER_TOKEN")
            if url
            else ("EARMARK_RUNNER_TOKEN", "EARMARK_API_URL")
        )
        raise ValueError(
            f"{have} is set but {missing} is not: the runner needs both "
            f"(the earmark API base URL and its runner token)"
        )
    if "@" in url:
        # A base URL has no business holding an '@'; it is almost certainly
        # user:pass@ userinfo, so never echo the value (it may hold a secret).
        raise ValueError(
            "EARMARK_API_URL must not contain credentials (user:pass@host); "
            "the runner authenticates with EARMARK_RUNNER_TOKEN"
        )
    if "?" in url or "#" in url:
        raise ValueError(
            "EARMARK_API_URL must be a plain base URL without a query ('?') or "
            "fragment ('#'); the runner appends /api/v1/asr/... to it"
        )
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.hostname:
        raise ValueError(
            "EARMARK_API_URL is invalid; expected an https base URL such as "
            "https://earmark.example"
        )
    if parts.scheme == "http" and (env.get("EARMARK_API_ALLOW_HTTP") or "").strip() != "1":
        raise ValueError(
            "EARMARK_API_URL uses http://, which would send EARMARK_RUNNER_TOKEN "
            "unencrypted; use https://, or set EARMARK_API_ALLOW_HTTP=1 to accept "
            "that (trusted local setups only)"
        )
    if not all("!" <= c <= "~" for c in token):
        raise ValueError(
            "EARMARK_RUNNER_TOKEN contains whitespace, a control character or a "
            "non-ASCII character; it must be printable ASCII without spaces"
        )
    return url.rstrip("/"), token


# Both None when unset (see _transport_config); main() then refuses to start.
EARMARK_API_URL, EARMARK_RUNNER_TOKEN = _transport_config(os.environ)

_TRANSPORT_UNSET_MESSAGE = (
    "EARMARK_API_URL and EARMARK_RUNNER_TOKEN must both be set: the runner "
    "reaches earmark only through its /api/v1/asr API (EARMARK_API_URL is the "
    "earmark base URL, EARMARK_RUNNER_TOKEN the server's RUNNER_API_TOKEN)"
)


def _require_transport() -> tuple[str, str]:
    """The configured (EARMARK_API_URL, EARMARK_RUNNER_TOKEN), or SystemExit
    with a message naming both when they are unset. Called by main() and
    --self-check, never at import."""
    if EARMARK_API_URL is None or EARMARK_RUNNER_TOKEN is None:
        raise SystemExit(f"asr-runner: {_TRANSPORT_UNSET_MESSAGE}")
    return EARMARK_API_URL, EARMARK_RUNNER_TOKEN

# ASR backend selector — determines which ASRProvider class is instantiated.
# Accepted values: "nemo-parakeet" (default). Future values: "whisperx", etc.
ASR_BACKEND: str = os.environ.get("ASR_BACKEND", "nemo-parakeet")

# ASR backend descriptor (CONTRACT §2.13) — reported into run_metrics so backends
# can be compared honestly (A/B). family/runtime are free-form-but-conventional
# ids (recommended set in §2.13); they default to this concrete runner's actual
# backend rather than NULL, since this runner *is* the NeMo-Parakeet-on-CUDA one.
#   ASR_FAMILY   — model-family id (e.g. nemo-parakeet, whisper).
#   ASR_RUNTIME  — runtime id (e.g. nemo-cuda, whisper.cpp-sycl).
#   ASR_CAPABILITIES — optional JSON map of the runner's *advertised* (static)
#     capabilities, keys from the §2.13 closed enum → bool. Unset → derived from
#     the provider. Unknown keys are ignored with a warning. This is advisory
#     metadata only; the per-run caps_applied/caps_requested are computed from the
#     actual code behavior, not from this var.
ASR_FAMILY: str = os.environ.get("ASR_FAMILY", "nemo-parakeet")
ASR_RUNTIME: str = os.environ.get("ASR_RUNTIME", "nemo-cuda")

# Closed capability enum (CONTRACT §2.13). The runner uses exactly these keys in
# caps_applied / caps_requested / caps_skipped_reason; any other key is dropped
# with a warning (forward-compat — a newer earmark may add keys an older runner
# does not know).
_CAPABILITY_KEYS: frozenset[str] = frozenset(
    {
        "word_timestamps",
        "context_biasing",
        "diarization",
        "confidence_scores",
        "language_detection",
    }
)


def _parse_advertised_capabilities(raw: str | None) -> dict[str, bool] | None:
    """
    Parse the optional ASR_CAPABILITIES env var (a JSON object of
    capability-key → bool) per CONTRACT §2.13.

    Returns a dict restricted to the closed enum keys, or None when unset/blank.
    Unknown keys are dropped with a warning (forward-compat). A malformed value
    (not JSON, not an object) logs a warning and returns None — it is advisory
    metadata and must never fail startup or a transcription.
    """
    if not raw or not raw.strip():
        return None
    try:
        parsed = json.loads(raw)
    except (ValueError, TypeError) as exc:
        log.warning("ASR_CAPABILITIES is not valid JSON (ignoring): %s", exc)
        return None
    if not isinstance(parsed, dict):
        log.warning(
            "ASR_CAPABILITIES must be a JSON object of capability→bool (ignoring): %r",
            parsed,
        )
        return None
    out: dict[str, bool] = {}
    for key, val in parsed.items():
        if key not in _CAPABILITY_KEYS:
            log.warning("ASR_CAPABILITIES: ignoring unknown capability key %r", key)
            continue
        out[key] = bool(val)
    return out or None


ASR_CAPABILITIES: dict[str, bool] | None = _parse_advertised_capabilities(
    os.environ.get("ASR_CAPABILITIES")
)

# ASR backend configuration (NeMo Parakeet-TDT).
ASR_MODEL_ID: str = os.environ.get(
    "ASR_MODEL", "nvidia/parakeet-tdt-0.6b-v3"
)
ASR_DIARIZE: bool = os.environ.get("ASR_DIARIZE", "false").lower() == "true"
ASR_COMPUTE_TYPE: str = os.environ.get("ASR_COMPUTE_TYPE", "bfloat16")

# Word-boosting via NeMo boosting_tree / key_phrases_file (PR 5).
#
# ASR_BIASING_ENABLED gates the entire feature; when false (the default) the
# runner behaves identically to before PR 5 — no decoding-config mutation, no
# temp file, byte-identical output.
#
# ASR_BIASING_ALPHA controls the context_score weight fed to BoostingTreeModelConfig.
# Measured on RTX 5090: 2–3 is effective, ≥6 starts injecting bias terms even
# when not spoken. Default 2.5 is a conservative midpoint validated in practice.
ASR_BIASING_ENABLED: bool = os.environ.get("ASR_BIASING_ENABLED", "false").lower() == "true"
ASR_BIASING_ALPHA: float = float(os.environ.get("ASR_BIASING_ALPHA", "2.5"))

# Where a job's boosting terms came from (_job_bias): the book's lexicon
# (CONTRACT §2.21 "ASR terms") replaces its bias_terms when it has one. Named in
# caps_skipped_reason; the lexicon's id is reported on complete.
BIAS_SOURCE_LEXICON = "lexicon"
BIAS_SOURCE_BIAS_TERMS = "bias_terms"

# Nemotron 3.5 Transcribe with the drop guard (CONTRACT §2.22). Off by default:
# with ASR_NEMOTRON_ENABLED unset or false none of the Nemotron code runs and
# the other ASR_NEMOTRON_* variables are not read. On, every job whose claim
# carries a lexicon gets a second pass after parakeet: Nemotron through a
# NeMo-Speech.cpp server, checked word by word against parakeet's transcript.
_FLAG_TRUE: frozenset[str] = frozenset({"true", "1", "yes", "on"})
_FLAG_FALSE: frozenset[str] = frozenset({"false", "0", "no", "off", ""})

NEMOTRON_DEFAULT_URL = "http://127.0.0.1:8080"
NEMOTRON_DEFAULT_MODEL = "NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4"
NEMOTRON_INSTRUCTION = "Transcribe with punctuation and capitalization."


def _parse_flag(name: str, raw: str | None) -> bool:
    """A boolean env var: true/false, 1/0, yes/no, on/off (case-insensitive);
    unset or blank is false. Anything else raises ValueError, so a typo fails
    startup (and --self-check) instead of silently leaving the feature off."""
    value = (raw or "").strip().lower()
    if value in _FLAG_TRUE:
        return True
    if value in _FLAG_FALSE:
        return False
    raise ValueError(f"{name}={raw!r} is invalid; expected true or false (or 1/0, yes/no, on/off)")


def _parse_nemotron_url(raw: str | None) -> str:
    """ASR_NEMOTRON_URL: an http(s) base URL with a host and no credentials,
    query or fragment (the routes are appended to it). Returned without a
    trailing '/'. The value is never echoed (it should not hold a secret, but
    a malformed one might)."""
    url = (raw or "").strip() or NEMOTRON_DEFAULT_URL
    if "@" in url or "?" in url or "#" in url:
        raise ValueError(
            "ASR_NEMOTRON_URL must be a plain base URL without credentials, a query or a fragment"
        )
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.hostname:
        raise ValueError("ASR_NEMOTRON_URL is invalid; expected a base URL such as http://127.0.0.1:8080")
    return url.rstrip("/")


def _parse_server_cmd(raw: str | None) -> list[str] | None:
    """ASR_NEMOTRON_SERVER_CMD: unset/blank → None (the server is managed
    outside the runner); else a JSON array of non-empty strings, the argv the
    runner starts `nemo-speech serve` with."""
    if raw is None or not raw.strip():
        return None
    try:
        argv = json.loads(raw)
    except ValueError as exc:
        raise ValueError(f"ASR_NEMOTRON_SERVER_CMD is not valid JSON: {exc}") from None
    if (not isinstance(argv, list) or not argv
            or not all(isinstance(a, str) and a.strip() for a in argv)):
        raise ValueError("ASR_NEMOTRON_SERVER_CMD must be a non-empty JSON array of non-empty strings")
    return argv


def _parse_number(name: str, raw: str | None, default: float, *, minimum: float,
                  integer: bool = False) -> Any:
    """A numeric env var at or above *minimum* (ValueError otherwise)."""
    text = (raw or "").strip()
    if not text:
        return int(default) if integer else float(default)
    try:
        value: Any = int(text) if integer else float(text)
    except ValueError:
        raise ValueError(f"{name}={raw!r} is not a{'n integer' if integer else ' number'}") from None
    if not math.isfinite(value) or value < minimum:
        raise ValueError(f"{name}={raw!r} must be at least {minimum:g}")
    return value


def _nemotron_config(env: Any, diarize: bool) -> dict[str, Any]:
    """The ASR_NEMOTRON_* settings. Read (and validated: ValueError at import)
    only when ASR_NEMOTRON_ENABLED is on; off, the defaults, untouched by env."""
    enabled = _parse_flag("ASR_NEMOTRON_ENABLED", env.get("ASR_NEMOTRON_ENABLED"))
    src = env if enabled else {}
    if enabled and diarize:
        raise ValueError(
            "ASR_NEMOTRON_ENABLED and ASR_DIARIZE cannot both be on: the Nemotron "
            "transcript has no speakers"
        )
    model_file = (src.get("ASR_NEMOTRON_MODEL_FILE") or "").strip()
    return {
        "enabled": enabled,
        "url": _parse_nemotron_url(src.get("ASR_NEMOTRON_URL")),
        "server_cmd": _parse_server_cmd(src.get("ASR_NEMOTRON_SERVER_CMD")),
        "start_timeout": _parse_number(
            "ASR_NEMOTRON_SERVER_START_TIMEOUT_SECONDS",
            src.get("ASR_NEMOTRON_SERVER_START_TIMEOUT_SECONDS"), 300, minimum=1),
        "model": (src.get("ASR_NEMOTRON_MODEL") or "").strip() or NEMOTRON_DEFAULT_MODEL,
        "model_file": Path(model_file) if model_file else None,
        "window": _parse_number(
            "ASR_NEMOTRON_WINDOW_SECONDS", src.get("ASR_NEMOTRON_WINDOW_SECONDS"), 300, minimum=10),
        "concurrency": _parse_number(
            "ASR_NEMOTRON_CONCURRENCY", src.get("ASR_NEMOTRON_CONCURRENCY"), 4, minimum=1,
            integer=True),
        "request_timeout": _parse_number(
            "ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS", src.get("ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS"),
            0, minimum=0),
        "request_attempts": _parse_number(
            "ASR_NEMOTRON_REQUEST_ATTEMPTS", src.get("ASR_NEMOTRON_REQUEST_ATTEMPTS"), 3, minimum=1,
            integer=True),
    }


_NEMOTRON_CONFIG: dict[str, Any] = _nemotron_config(os.environ, ASR_DIARIZE)
ASR_NEMOTRON_ENABLED: bool = _NEMOTRON_CONFIG["enabled"]
ASR_NEMOTRON_URL: str = _NEMOTRON_CONFIG["url"]
ASR_NEMOTRON_SERVER_CMD: list[str] | None = _NEMOTRON_CONFIG["server_cmd"]
ASR_NEMOTRON_SERVER_START_TIMEOUT: float = _NEMOTRON_CONFIG["start_timeout"]
ASR_NEMOTRON_MODEL: str = _NEMOTRON_CONFIG["model"]
ASR_NEMOTRON_MODEL_FILE: Path | None = _NEMOTRON_CONFIG["model_file"]
ASR_NEMOTRON_WINDOW_SECONDS: float = _NEMOTRON_CONFIG["window"]
ASR_NEMOTRON_CONCURRENCY: int = _NEMOTRON_CONFIG["concurrency"]
ASR_NEMOTRON_REQUEST_TIMEOUT: float = _NEMOTRON_CONFIG["request_timeout"]
ASR_NEMOTRON_REQUEST_ATTEMPTS: int = _NEMOTRON_CONFIG["request_attempts"]

RUNNER_IDENTITY: str = os.environ.get(
    "RUNNER_IDENTITY", f"earmark-runner-pid-{os.getpid()}"
)
# When this process started (RFC 3339, UTC) — part of the HTTP-mode self-report.
RUNNER_STARTED_AT: str = datetime.now(timezone.utc).isoformat()

# -- Self-update (CONTRACT §1.4 runner_control, §2.12) -------------------------
# The runner reports the earmark git tag it is RUNNING so the Go service can
# detect skew vs an operator-set desired_runner_version and offer an update
# button. The running version is read from a VERSION file FIRST (written by a
# self-update — it is the authoritative "what am I actually running") and falls
# back to the RUNNER_VERSION env the ansible role renders from
# asr_runner_source_ref. "unknown" until either is present.
RUNNER_INSTALL_PATH: Path = Path(
    os.environ.get("RUNNER_SELF_PATH", os.path.abspath(__file__))
)
RUNNER_VERSION_FILE: Path = Path(
    os.environ.get("RUNNER_VERSION_FILE", str(RUNNER_INSTALL_PATH.parent / "VERSION"))
)
RUNNER_SOURCE_REPO: str = os.environ.get("RUNNER_SOURCE_REPO", "jedwards1230/earmark")
# Self-update is opt-in-on-by-default; set false to pin a host to ansible-only.
RUNNER_SELF_UPDATE_ENABLED: bool = (
    os.environ.get("RUNNER_SELF_UPDATE_ENABLED", "true").lower()
    in ("1", "true", "yes")
)
RUNNER_SELF_UPDATE_TIMEOUT: int = int(
    os.environ.get("RUNNER_SELF_UPDATE_TIMEOUT_SECONDS", "120")
)

# ─── runner_control.runner_update_state vocabulary ────────────────────────────
#
# The self-update state machine is a shared contract, not runner-local trivia.
# The same five tokens are (a) the DB CHECK constraint on
# runner_control.runner_update_state, (b) the `state` enum of the RunnerUpdate
# schema in docs/openapi.yaml (served at GET /api/v1/openapi.yaml), and (c) what
# POST /api/v1/runner/update writes. Naming them here keeps the Python half of
# that contract in one place instead of as bare literals at each transition, so
# a token can be grepped across the Go spec and this file together.
#
# The runner owns the requested → updating → success|failed transitions; the Go
# side only ever writes 'requested' (a request) or 'idle' (a clear).
UPDATE_STATE_IDLE: str = "idle"
UPDATE_STATE_REQUESTED: str = "requested"
UPDATE_STATE_UPDATING: str = "updating"
UPDATE_STATE_SUCCESS: str = "success"
UPDATE_STATE_FAILED: str = "failed"
# The states an update is still in flight in — i.e. not yet finalized.
UPDATE_STATES_IN_FLIGHT: tuple[str, ...] = (
    UPDATE_STATE_REQUESTED,
    UPDATE_STATE_UPDATING,
)


def _read_runner_version() -> str:
    """
    Resolve the version this runner is actually running. A VERSION file (written
    by a successful self-update) wins over the RUNNER_VERSION env (rendered by
    the ansible role from asr_runner_source_ref) — after a self-update the env
    still names the OLD tag until the role re-runs, so the file is the truth.
    """
    try:
        v = RUNNER_VERSION_FILE.read_text(encoding="utf-8").strip()
        if v:
            return v
    except OSError:
        pass
    return os.environ.get("RUNNER_VERSION", "unknown").strip() or "unknown"


RUNNER_VERSION: str = _read_runner_version()
POLL_INTERVAL: int = int(os.environ.get("RUNNER_POLL_INTERVAL_SECONDS", "30"))
HEARTBEAT_INTERVAL: int = int(os.environ.get("RUNNER_HEARTBEAT_SECONDS", "60"))
BUSY_FLAG_PATH: Path = Path(
    os.environ.get("RUNNER_BUSY_FLAG_PATH", "/tmp/earmark-asr-busy")
)

# Windows' classic MAX_PATH. Paths at or over it fail every filesystem call
# (open/stat/CreateProcess args included) unless written in the extended-length
# "\\?\" form — see _extended_length_path.
_WINDOWS_MAX_PATH: int = 260
# Headroom a temp *file name* needs under RUNNER_TMP_DIR: the longest is
# "asr-chunk-<win_idx>-<8 random>.wav" (~30 chars) plus a separator.
_TMP_NAME_BUDGET: int = 48


def _check_tmp_dir_length(tmp_dir: PurePath) -> None:
    r"""Reject a Windows temp dir so long that the temp files under it would reach
    MAX_PATH. Temp paths are handed to ffmpeg and NeMo in their plain form (NeMo's
    audio loaders are not known to accept "\\?\" paths), so the dir has to be
    short enough for that to be safe rather than silently failing mid-job."""
    if isinstance(tmp_dir, PureWindowsPath) and (
        len(str(tmp_dir)) + _TMP_NAME_BUDGET >= _WINDOWS_MAX_PATH
    ):
        raise ValueError(
            f"RUNNER_TMP_DIR {str(tmp_dir)!r} is too long for Windows: temp files "
            f"under it would reach MAX_PATH ({_WINDOWS_MAX_PATH}); use a directory "
            f"under {_WINDOWS_MAX_PATH - _TMP_NAME_BUDGET} characters"
        )


def _resolve_tmp_dir(raw: str | None) -> Path:
    r"""Resolve the directory every runner temp file is created in.

    RUNNER_TMP_DIR when set (it must already exist — a typo fails startup and
    --self-check loudly instead of failing every job at mkstemp), otherwise
    tempfile.gettempdir(): /tmp on Linux unless TMPDIR/TEMP/TMP say otherwise,
    and the service account's %TEMP% on Windows, where "/tmp" means C:\tmp and
    does not exist. It must be writable. Always returned absolute, since the paths built from it are
    handed to ffmpeg and NeMo.
    """
    if raw is None or not raw.strip():
        tmp_dir = Path(tempfile.gettempdir())
    else:
        tmp_dir = Path(raw.strip())
        if not tmp_dir.is_dir():
            raise ValueError(
                f"RUNNER_TMP_DIR={raw!r} does not exist or is not a directory"
            )
        if not os.access(tmp_dir, os.W_OK):
            raise ValueError(f"RUNNER_TMP_DIR={raw!r} is not writable by this process")
    tmp_dir = Path(os.path.abspath(tmp_dir))
    _check_tmp_dir_length(tmp_dir)
    return tmp_dir


# Temp files (mono downmix, chunk windows, biasing phrases) are created here with
# tempfile.mkstemp, which opens them O_EXCL with mode 0o600 (owner-only) on POSIX.
# On Windows the file inherits the directory's ACL: the service account's own
# %TEMP% is private to it, but if its profile is not loaded %TEMP% can fall back
# to a shared dir — set RUNNER_TMP_DIR to a directory only the account can read.
RUNNER_TMP_DIR: Path = _resolve_tmp_dir(os.environ.get("RUNNER_TMP_DIR"))
if os.environ.get("RUNNER_TMP_DIR", "").strip():
    # Also route NeMo's own tempfile use (transcribe manifests) here, so an
    # explicit RUNNER_TMP_DIR covers every temp file this process creates.
    tempfile.tempdir = str(RUNNER_TMP_DIR)
# Made absolute here: on Windows the mount is converted to an extended-length
# "\\?\" path (see _resolve_audio_path), which must be absolute.
BOOKS_MOUNT: Path = Path(
    os.path.abspath(os.environ.get("BOOKS_MOUNT", "/mnt/media/books"))
)
# Producer-side root the DB file_path is rooted at. The Go monitor records
# file_path rooted at its container books mount (BOOKS_DIR, default /books) —
# e.g. "/books/audio-custom/Author/Book.m4b". This host mounts the SAME NFS
# share at BOOKS_MOUNT (a different path), so paths are re-rooted from
# BOOKS_DB_ROOT onto BOOKS_MOUNT before opening the file. Relative file_paths
# (the CONTRACT's nominal form) are joined to BOOKS_MOUNT directly.
# DB file_paths are always POSIX (the producer is a Linux container), whatever OS
# this runner is on — so the root is a PurePosixPath, never a native Path. On
# Windows a native Path("/books/...") has no drive, is_absolute() is False, and
# the re-root would silently be skipped.
BOOKS_DB_ROOT: PurePosixPath = PurePosixPath(
    os.environ.get("BOOKS_DB_ROOT", "/books")
)

# Samba's Services-for-Mac character map (source3/lib/string_replace.c,
# `macos_string_replace_map`), which vfs_fruit installs as `catia:mappings` when
# `fruit:encoding = native`. A file stored on the server as "a:b" is presented to
# SMB clients as "a\uf022b", so a Windows runner must request the mapped name.
# Samba maps these characters wherever they occur; it has NO trailing space /
# trailing period rule (the 0xF028/0xF029 code points of Apple's SFM table are
# not in Samba's map), so neither do we.
_SFM_ENCODE_TABLE: dict[int, str] = {
    **{c: chr(0xF000 + c) for c in range(0x01, 0x20)},
    ord('"'): "\uf020",
    ord("*"): "\uf021",
    ord(":"): "\uf022",
    ord("<"): "\uf023",
    ord(">"): "\uf024",
    ord("?"): "\uf025",
    ord("\\"): "\uf026",
    ord("|"): "\uf027",
}

_BOOKS_PATH_ENCODINGS: frozenset[str] = frozenset({"none", "sfm"})


def _parse_books_path_encoding(raw: str | None) -> str:
    """Validate BOOKS_PATH_ENCODING ("none" when unset/blank). Raises ValueError
    on anything else so a typo fails startup (and --self-check) loudly instead
    of silently failing every job with "file not found"."""
    value = (raw or "none").strip().lower() or "none"
    if value not in _BOOKS_PATH_ENCODINGS:
        raise ValueError(
            f"BOOKS_PATH_ENCODING={raw!r} is invalid; expected one of "
            f"{sorted(_BOOKS_PATH_ENCODINGS)}"
        )
    return value


BOOKS_PATH_ENCODING: str = _parse_books_path_encoding(
    os.environ.get("BOOKS_PATH_ENCODING")
)

_KEEP_AWAKE_TRUE: frozenset[str] = frozenset({"true", "1", "yes", "on"})
_KEEP_AWAKE_FALSE: frozenset[str] = frozenset({"false", "0", "no", "off"})


def _parse_keep_awake(raw: str | None, os_name: str = os.name) -> bool:
    """Resolve RUNNER_KEEP_AWAKE. Unset/blank/`auto` → on only on Windows
    (os.name == "nt"), the one platform the runner can hold awake; true/false
    (or 1/0, yes/no, on/off; case-insensitive) force it. Raises ValueError on
    anything else so a typo fails startup (and --self-check) loudly instead of
    silently letting the host sleep mid-queue."""
    value = (raw or "").strip().lower()
    if value in ("", "auto"):
        return os_name == "nt"
    if value in _KEEP_AWAKE_TRUE:
        return True
    if value in _KEEP_AWAKE_FALSE:
        return False
    raise ValueError(
        f"RUNNER_KEEP_AWAKE={raw!r} is invalid; expected one of "
        f"['auto', 'true', 'false'] (or 1/0, yes/no, on/off)"
    )


RUNNER_KEEP_AWAKE: bool = _parse_keep_awake(os.environ.get("RUNNER_KEEP_AWAKE"))


def _sfm_encode(component: str) -> str:
    """Encode one path component with Samba's SFM map (see _SFM_ENCODE_TABLE)."""
    return component.translate(_SFM_ENCODE_TABLE)

# Single-pass vs chunked threshold.
#
# Measured on RTX 5090 (32 GB, NeMo 2.7.3, bfloat16, 2026-06-10):
# Parakeet-TDT v3's encoder uses full attention at inference, so peak VRAM grows
# ~quadratically with audio length:
#     5 min ≈ 3.8 GB | 15 min ≈ 16.4 GB | 18 min ≈ 22.7 GB (OK) | 20 min → OOM.
# The often-quoted "handles ~3 h single pass" does NOT hold on a 32 GB card.
#
# Default threshold = 900 s (15 min): single-pass below it peaks ~16 GB, which
# leaves comfortable headroom for other GPU workloads sharing the host. Files
# above it take the split-and-stitch chunked path, which peaks well under 9 GB
# regardless of total length. Overridable via env for tuning, but do not raise
# it past ~1080 s (18 min) without re-measuring VRAM.
CHUNK_THRESHOLD_SECONDS: float = float(
    os.environ.get("ASR_CHUNK_THRESHOLD_SECONDS", "900")
)

# Chunked (split-and-stitch) window geometry, in seconds.
#   CHUNK_WINDOW_SECONDS  — core audio transcribed per window (kept text).
#   CHUNK_OVERLAP_SECONDS — extra audio appended to each window purely for
#                           acoustic context so words straddling a cut aren't
#                           truncated; words starting inside the overlap are
#                           dropped (the next window's core owns them), which
#                           de-duplicates the seam.
# 600 s windows peak ~6-8 GB (far under the single-pass threshold), giving large
# headroom. 15 s overlap comfortably exceeds any single spoken word/clause.
CHUNK_WINDOW_SECONDS: float = float(
    os.environ.get("ASR_CHUNK_WINDOW_SECONDS", "600")
)
CHUNK_OVERLAP_SECONDS: float = float(
    os.environ.get("ASR_CHUNK_OVERLAP_SECONDS", "15")
)

# Fine-grained segmentation geometry (CONTRACT §1.2.1).
#
# NeMo Parakeet-TDT returns exactly ONE segment per transcribe() call regardless
# of clip length (verified on the GPU host: a 60 s multi-sentence clip yields
# N_SEGMENTS=1), so hyp.timestamp['segment'] carries no usable granularity — one
# window == one ~600 s block. We therefore ALWAYS derive segments from the
# per-word timestamps (hyp.timestamp['word'], which are accurate to ~0.1 s) by
# splitting on inter-word silence gaps, with a hard duration/word cap so no
# segment exceeds a few tens of seconds — well under any 5-minute floor — even in
# gap-less narration. Per-second precision is always preserved in each segment's
# words[] array.
#
#   SEGMENT_GAP_SECONDS  — a gap larger than this starts a new segment. 0.6 s
#                          tracks sentence boundaries in audiobook narration
#                          (measured: ~one >0.6 s gap per ~15 words, i.e. roughly
#                          one per sentence) while staying above comma/phrase
#                          pauses (p90 gap ~0.24 s).
#   SEGMENT_MAX_SECONDS  — force a split once the current segment reaches this
#                          duration, bounding granularity in continuous speech.
#   SEGMENT_MAX_WORDS    — force a split once the current segment reaches this
#                          many words (belt-and-suspenders for fast speech).
SEGMENT_GAP_SECONDS: float = float(
    os.environ.get("ASR_SEGMENT_GAP_SECONDS", "0.6")
)
SEGMENT_MAX_SECONDS: float = float(
    os.environ.get("ASR_SEGMENT_MAX_SECONDS", "30")
)
SEGMENT_MAX_WORDS: int = int(
    os.environ.get("ASR_SEGMENT_MAX_WORDS", "80")
)

# Language reported in the transcript.  Parakeet-TDT is English-only; "en"
# is the only valid value in production.
TRANSCRIPT_LANGUAGE: str = "en"

MAX_ERROR_LEN = 2000

# -- Transient-failure retry (CONTRACT §1.3 "Transient vs permanent failures") --
# A transient failure (the control plane unreachable, CUDA OOM, an unreachable books share,
# an ffmpeg/ffprobe timeout) is retried in place with exponential backoff and
# jitter; only when those retries run out is the job released to pending (the
# attempt is NOT refunded). A permanent failure marks the job failed at once.
#   delay(n) = min(RUNNER_RETRY_MAX_SECONDS, BASE × FACTOR^(n-1)) × U(1-J, 1+J)
# so the defaults back off ~10 s, ~30 s, ~90 s.
RETRY_BASE_SECONDS: float = float(os.environ.get("RUNNER_RETRY_BASE_SECONDS", "10"))
RETRY_FACTOR: float = float(os.environ.get("RUNNER_RETRY_FACTOR", "3"))
RETRY_MAX_SECONDS: float = float(os.environ.get("RUNNER_RETRY_MAX_SECONDS", "300"))
RETRY_JITTER: float = float(os.environ.get("RUNNER_RETRY_JITTER", "0.2"))
# Retries per operation: SMB/ffmpeg/ffprobe I/O and timeouts; CUDA OOM per
# window (after gc + torch.cuda.empty_cache, no sleep); control-plane errors in
# _mark_done.
RETRY_IO_ATTEMPTS: int = int(os.environ.get("RUNNER_RETRY_IO_ATTEMPTS", "3"))
RETRY_OOM_ATTEMPTS: int = int(os.environ.get("RUNNER_RETRY_OOM_ATTEMPTS", "2"))
RETRY_DB_ATTEMPTS: int = int(os.environ.get("RUNNER_RETRY_DB_ATTEMPTS", "3"))
# After a job is released for a transient failure the main loop waits before
# its next claim: the same backoff over the count of consecutive transient
# releases, capped here (reset by the next job that completes).
TRANSIENT_BACKOFF_MAX_SECONDS: float = float(
    os.environ.get("RUNNER_TRANSIENT_BACKOFF_MAX_SECONDS", "600")
)

# ffmpeg/ffprobe had no timeout, so a hung SMB read stalled a job forever while
# the heartbeat kept it "alive". Each call now gets
#   max(RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS, FACTOR × seconds of audio it decodes)
# (ffprobe decodes nothing: it gets the floor). A timeout is transient.
FFMPEG_TIMEOUT_FLOOR_SECONDS: float = float(
    os.environ.get("RUNNER_FFMPEG_TIMEOUT_FLOOR_SECONDS", "120")
)
FFMPEG_TIMEOUT_FACTOR: float = float(os.environ.get("RUNNER_FFMPEG_TIMEOUT_FACTOR", "0.5"))


def _default_checkpoint_dir(os_name: str = os.name) -> Path:
    r"""Where per-job resume checkpoints live when RUNNER_CHECKPOINT_DIR is unset:
    C:\ProgramData\earmark-asr\checkpoints on Windows (beside the service's other
    ProgramData state), otherwise a directory under RUNNER_TMP_DIR."""
    if os_name == "nt":
        root = os.environ.get("PROGRAMDATA") or r"C:\ProgramData"
        return Path(root) / "earmark-asr" / "checkpoints"
    return RUNNER_TMP_DIR / "earmark-asr-checkpoints"


def _parse_checkpoint_dir(raw: str | None) -> Path | None:
    """RUNNER_CHECKPOINT_DIR: unset/blank → the default; "off" disables resume."""
    value = (raw or "").strip()
    if value.lower() in ("off", "none", "false", "0"):
        return None
    return Path(value) if value else _default_checkpoint_dir()


# Resume-from-window checkpoints (see _Checkpoint). Created at startup; a dir
# that cannot be created or written disables resume, never a job.
CHECKPOINT_DIR: Path | None = _parse_checkpoint_dir(os.environ.get("RUNNER_CHECKPOINT_DIR"))
CHECKPOINT_MAX_AGE_SECONDS: float = 7 * 24 * 3600

# ---------------------------------------------------------------------------
# Logging
# ---------------------------------------------------------------------------

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s %(levelname)s %(name)s %(message)s",
    datefmt="%Y-%m-%dT%H:%M:%S",
)
log = logging.getLogger("asr-runner")

# ---------------------------------------------------------------------------
# Graceful shutdown
# ---------------------------------------------------------------------------

_shutdown = threading.Event()


class _ShutdownInterrupt(BaseException):
    """Raised by the signal handler to abort an in-flight transcription.

    A BaseException (not Exception) so the job loop's ``except Exception`` —
    which marks the job *failed* — never swallows it: a stop request is not the
    job's fault, so the job is released back to ``pending`` instead.
    """


class _YieldInterrupt(BaseException):
    """Raised between windows of a chunked job when the GPU park gate closed
    mid-job (paused or phase='analyze'; CONTRACT §1.4). Like
    _ShutdownInterrupt it is a BaseException so no ``except Exception`` (a retry
    wrapper, the main loop's failure handler) can swallow it: the main loop
    saves nothing more (the checkpoint already holds the finished windows),
    releases the job with its attempt refunded and parks at the next gate."""


# True only while provider.transcribe() runs on the main thread. The signal
# handler raises _ShutdownInterrupt only inside this window, so a stop request
# can never land mid-_mark_done (half-written transcript) or mid-claim.
_transcribe_interruptible = False


def _handle_signal(signum: int, _frame: Any) -> None:
    global _transcribe_interruptible
    log.info("Received signal %d — initiating graceful shutdown", signum)
    _shutdown.set()
    if _transcribe_interruptible:
        # Abort the transcription (once) so the stop completes within the
        # service wrapper's stop timeout instead of after a multi-minute job.
        _transcribe_interruptible = False
        raise _ShutdownInterrupt(signum)


def _shutdown_signals(sigmod: Any = signal) -> list[int]:
    """The signals that request a graceful stop: SIGTERM, SIGINT (Ctrl+C) and,
    on Windows, SIGBREAK (CTRL_BREAK_EVENT). WinSW stops the service with
    CTRL_C_EVENT, which Python delivers as SIGINT; without this handler that is a
    KeyboardInterrupt (and an unhandled SIGBREAK kills the process), so the runner
    exits non-zero, the wrapper's on-failure restart reads that as a crash and
    respawns it — racing an Ansible restart into an orphaned second runner.
    Handled, every stop releases any in-flight job and exits 0."""
    sigs = [sigmod.SIGTERM, sigmod.SIGINT]
    if hasattr(sigmod, "SIGBREAK"):
        sigs.append(sigmod.SIGBREAK)
    return sigs


for _sig in _shutdown_signals():
    signal.signal(_sig, _handle_signal)

# ---------------------------------------------------------------------------
# Control-plane transport (EARMARK_API_URL + EARMARK_RUNNER_TOKEN; CONTRACT §2.12)
#
# _connect() returns an _ApiConn: the base URL, the token and the runner
# identity. It holds no socket — every request opens its own connection and
# carries its own timeout — so there is nothing to reconnect or roll back; a
# failed call is simply retried. The main loop and the heartbeat thread each
# use their own handle.
# ---------------------------------------------------------------------------

_API_PREFIX = "/api/v1/asr"
# Per-request timeout; complete carries the whole transcript (≈11 MB of
# segments for a 12 h book) and runs one server-side transaction, so it gets
# longer.
API_TIMEOUT_SECONDS: float = 30.0
API_COMPLETE_TIMEOUT_SECONDS: float = 300.0
API_INFO_TIMEOUT_SECONDS: float = 10.0
_API_USER_AGENT = f"earmark-asr-runner/{RUNNER_VERSION}"
# The only statuses that say the REQUEST itself is bad (retrying the same
# bytes cannot help): permanent. Every other non-2xx — 3xx (a redirect is never
# followed: a misconfigured URL, or an ingress briefly redirecting during a
# change), 401/403 (a rotated or mismatched token), 404/405 (a server older
# than this route, or mid-rollout), 409 where not expected, 5xx, 408/429 — is
# TRANSIENT_DB: retried within RETRY_DB_ATTEMPTS,
# then released transiently with the checkpoint kept (the server's 3-attempt
# claim cap, CONTRACT §1.3, bounds it).
# A finished multi-hour job is never thrown away over control-plane config.
# The server maps deterministic data errors to 422.
_API_PERMANENT_STATUSES: frozenset[int] = frozenset({400, 413, 422})
_API_AUTH_HINT = (
    "check EARMARK_RUNNER_TOKEN here and RUNNER_API_TOKEN on the earmark server "
    "(401: the tokens differ; 503: the server has no runner token configured, or "
    "the earmark pod is unavailable)"
)
# Throttle for the auth hint: a misconfigured token fails every request of every
# poll cycle, and the hint only needs saying now and then.
_API_HINT_INTERVAL_SECONDS: float = 300.0
_api_hint_logged: dict[int, float] = {}


class _ApiError(Exception):
    """An /api/v1/asr/* call failed. `transient` (a transport failure — refused,
    reset, timed out — or any status but 400/413/422, see
    _API_PERMANENT_STATUSES; a 3xx included) classifies as TRANSIENT_DB in
    _classify_failure, so the retry/backoff applies; only 400/413/422
    (a bad request) are permanent. Decided by status code only, never by the
    body: a reverse proxy may replace 502–504 bodies with an HTML error page."""

    def __init__(self, message: str, status: int | None, transient: bool) -> None:
        super().__init__(message)
        self.status = status
        self.transient = transient


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Never follow a redirect: urllib would replay the Authorization header to
    wherever it points (another host included) and turn a POST into a GET. A
    3xx surfaces as an HTTPError — a transient _ApiError naming the status
    (retried, then released with the checkpoint kept, like any status but
    400/413/422)."""

    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None


def _api_error_text(raw: bytes) -> str:
    """The server's {"error": "..."} text for a log line, or "" — only ever
    informational (a reverse proxy's 502–504 HTML is ignored); never used to decide."""
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (ValueError, UnicodeDecodeError):
        return ""
    err = doc.get("error") if isinstance(doc, dict) else None
    return str(err)[:200] if err else ""


_api_ssl_context_cache: list[ssl.SSLContext] = []


def _api_ssl_context() -> ssl.SSLContext:
    """The process-wide TLS context, built once on first use (never at import,
    so `import runner` never pays for it): ssl.create_default_context()
    reloads the system trust store — on Windows the whole cert store — and a
    fresh _ApiConn is made every poll cycle. A concurrent first call may build
    two; both are equivalent and one wins."""
    if not _api_ssl_context_cache:
        _api_ssl_context_cache.append(ssl.create_default_context())
    return _api_ssl_context_cache[0]


class _ApiConn:
    """A handle on the earmark runner API (see the section comment). Holds the
    base URL, the token and the runner identity; never logs or reprs the
    token."""

    def __init__(self, base_url: str, token: str, identity: str) -> None:
        self.base_url = base_url.rstrip("/")
        self._token = token
        self.identity = identity
        # file_path → raw bias_terms from the last claim on this handle, read
        # back by _fetch_bias_terms (the claim response carries them).
        self.claim_bias_terms: dict[str, Any] = {}
        # file_path → the raw lexicon block ({id, asrTerms} or None) from the
        # last claim, read back by _fetch_lexicon.
        self.claim_lexicons: dict[str, Any] = {}
        # ProxyHandler({}): ignore HTTP(S)_PROXY from the environment, so the
        # bearer token only ever goes straight to EARMARK_API_URL.
        self._opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}),
            _NoRedirect(),
            urllib.request.HTTPSHandler(context=_api_ssl_context()),
        )

    def __repr__(self) -> str:
        return f"_ApiConn({self.base_url!r}, identity={self.identity!r})"

    def request(
        self,
        method: str,
        path: str,
        body: Any = None,
        *,
        timeout: float = API_TIMEOUT_SECONDS,
        allow: tuple[int, ...] = (),
    ) -> tuple[int, Any]:
        """
        One authenticated call: returns (status, parsed JSON body or None) for a
        2xx or a status in `allow` (e.g. 409 claim lost, 404 unknown job);
        raises _ApiError otherwise. The body is serialized with allow_nan=False,
        so a NaN raises ValueError here (permanent): it can never become valid.
        """
        headers = {"Accept": "application/json"}
        data = None
        if body is not None:
            data = json.dumps(
                body, allow_nan=False, ensure_ascii=False, separators=(",", ":")
            ).encode("utf-8")
            headers["Content-Type"] = "application/json"
        what = f"{method} {_API_PREFIX}{path}"
        status, raw, _ = self._send(method, path, data, headers, timeout, what)
        if 200 <= status < 300 or status in allow:
            return status, self._decode(what, status, raw)
        raise self._status_error(what, status, raw)

    def get_raw(
        self, path: str, *, timeout: float = API_TIMEOUT_SECONDS, accept: str = "*/*"
    ) -> tuple[int, bytes, Any]:
        """One authenticated GET whose body is not JSON (the runner source):
        returns (status, body bytes, response headers) for a 2xx or a 404 — the
        caller decides what a 404 means — and raises _ApiError otherwise, with
        the same classification as request()."""
        what = f"GET {_API_PREFIX}{path}"
        status, raw, resp_headers = self._send(
            "GET", path, None, {"Accept": accept}, timeout, what
        )
        if 200 <= status < 300 or status == 404:
            return status, raw, resp_headers
        raise self._status_error(what, status, raw)

    def _send(
        self,
        method: str,
        path: str,
        data: bytes | None,
        extra_headers: dict[str, str],
        timeout: float,
        what: str,
    ) -> tuple[int, bytes, Any]:
        """Send one authenticated request and return (status, body, headers)
        for ANY HTTP status; a transport failure raises a transient _ApiError.
        The token goes in the Authorization header only and never into an
        error message."""
        url = self.base_url + _API_PREFIX + path
        headers = {
            "Authorization": f"Bearer {self._token}",
            "User-Agent": _API_USER_AGENT,
            **extra_headers,
        }
        req = urllib.request.Request(url, data=data, method=method, headers=headers)
        status: int
        raw: bytes
        resp_headers: Any = None
        refused: str | None = None
        try:
            with self._opener.open(req, timeout=timeout) as resp:
                status = int(resp.status)
                raw = resp.read()
                resp_headers = resp.headers
        except urllib.error.HTTPError as exc:
            status = int(exc.code)
            resp_headers = exc.headers
            try:
                raw = exc.read() or b""
            except Exception:  # noqa: BLE001 — the status is what matters
                raw = b""
            finally:
                exc.close()
        except (OSError, http.client.HTTPException) as exc:
            # URLError (refused, DNS, TLS), socket timeouts, connection resets,
            # RemoteDisconnected, IncompleteRead: the request may or may not
            # have reached the server — retry.
            raise _ApiError(f"{what}: transport error: {exc}", None, True) from exc
        except ValueError as exc:  # UnicodeError included
            # http.client refuses a header value it cannot send (a CR/LF or a
            # non-latin-1 character) with a ValueError whose message QUOTES the
            # value — here, the bearer token. Keep only the type name, and raise
            # outside this handler so the _ApiError has no __context__ at all:
            # neither a traceback nor _exc_chain can reach the message.
            refused = type(exc).__name__
        if refused is not None:
            # Transient: never let it discard a finished job (the startup
            # config check already rejects such a token).
            raise _ApiError(f"{what}: request refused by the HTTP client ({refused})", None, True)
        return status, raw, resp_headers

    def _decode(self, what: str, status: int, raw: bytes) -> Any:
        if not raw.strip():
            return None
        try:
            return json.loads(raw.decode("utf-8"))
        except (ValueError, UnicodeDecodeError) as exc:
            # A 2xx we cannot read is most likely a truncated/proxied response;
            # retrying is safe (every write is guarded and idempotent).
            raise _ApiError(
                f"{what}: HTTP {status} with an unreadable body ({exc})", status, True
            ) from None

    def _status_error(self, what: str, status: int, raw: bytes) -> _ApiError:
        transient = status not in _API_PERMANENT_STATUSES
        detail = _api_error_text(raw)
        msg = f"{what}: HTTP {status}" + (f": {detail}" if detail else "")
        if status in (401, 403, 503):
            now = time.monotonic()
            last = _api_hint_logged.get(status)
            if last is None or now - last >= _API_HINT_INTERVAL_SECONDS:
                _api_hint_logged[status] = now
                log.warning("%s — %s", msg, _API_AUTH_HINT)
            msg = f"{msg} ({_API_AUTH_HINT})"
        elif 300 <= status < 400:
            msg += " (redirects are not followed — check EARMARK_API_URL, e.g. use https://)"
        return _ApiError(msg, status, transient)


def _job_path(job_id: str, action: str = "") -> str:
    path = f"/jobs/{urllib.parse.quote(str(job_id), safe='')}"
    return f"{path}/{action}" if action else path


def _api_control(conn: _ApiConn) -> dict[str, Any] | None:
    """GET /control, or None on any failure (logged at debug, like today's
    advisory runner_control reads — every caller degrades safe on None)."""
    try:
        _, doc = conn.request("GET", "/control")
    except Exception as exc:  # noqa: BLE001 — advisory read, degrade safe
        log.debug("control read failed (%s) — using safe defaults", exc)
        return None
    return doc if isinstance(doc, dict) else None


def _api_info(conn: _ApiConn) -> None:
    """Log the server's /info discovery document once at startup (non-fatal)."""
    try:
        _, doc = conn.request("GET", "/info", timeout=API_INFO_TIMEOUT_SECONDS)
    except Exception as exc:  # noqa: BLE001 — informational only
        log.warning("runner API %s not reachable at startup: %s", conn.base_url, exc)
        return
    doc = doc if isinstance(doc, dict) else {}
    log.info(
        "runner API %s: apiVersion=%s server=%s schema=%s features=%s",
        conn.base_url,
        doc.get("apiVersion"),
        doc.get("serverVersion"),
        doc.get("schemaVersion"),
        ",".join(str(f) for f in doc.get("features") or []),
    )


def _rfc3339(value: Any) -> Any:
    """A datetime as RFC 3339 with a timezone (naive → UTC); other values as-is."""
    if isinstance(value, datetime):
        if value.tzinfo is None:
            value = value.replace(tzinfo=timezone.utc)
        return value.isoformat()
    return value


def _finite_json(value: Any) -> Any:
    """Non-finite floats → None, recursively (JSON has no NaN/Infinity)."""
    if isinstance(value, float):
        return value if math.isfinite(value) else None
    if isinstance(value, dict):
        return {k: _finite_json(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_finite_json(v) for v in value]
    return value


def _api_metrics(result: dict[str, Any]) -> dict[str, Any] | None:
    """The complete body's `metrics` object — the run_metrics columns the
    runner owns (CONTRACT §1.5, §2.13), camelCased. Best-effort: a value that
    still cannot be serialized drops the metrics (logged), never the
    transcript."""
    metrics = {
        "audioBytes": result.get("audio_bytes"),
        "audioChannels": result.get("audio_channels"),
        "audioSampleRate": result.get("audio_sample_rate"),
        "audioCodec": result.get("audio_codec"),
        "audioFormat": result.get("audio_format"),
        "transcribeStartedAt": _rfc3339(result.get("transcribe_started_at")),
        "transcribeFinishedAt": _rfc3339(result.get("transcribe_finished_at")),
        # A Nemotron transcript (§2.22) names its own model; parakeet's never
        # carries these keys, so its metrics are unchanged.
        "asrModel": result.get("asr_model", ASR_MODEL_ID),
        "computeType": result.get("compute_type", ASR_COMPUTE_TYPE),
        "runnerHost": _RUNNER_HOST,
        "chunked": result.get("chunked"),
        "nWindows": result.get("n_windows"),
        "charCount": result.get("char_count"),
        "wordCount": result.get("word_count"),
        "segmentCount": result.get("segment_count"),
        "asrFamily": result.get("asr_family", ASR_FAMILY),
        "asrRuntime": result.get("asr_runtime", ASR_RUNTIME),
        "capsApplied": result.get("caps_applied"),
        "capsRequested": result.get("caps_requested"),
        "capsSkippedReason": result.get("caps_skipped_reason"),
        "meanWordConfidence": result.get("mean_word_confidence"),
    }
    if "asr_guard" in result:
        # The drop guard's outcome (§2.22) — only ASR_NEMOTRON_ENABLED sets it.
        metrics["asrGuard"] = result["asr_guard"]
    metrics = _finite_json(metrics)
    try:
        json.dumps(metrics, allow_nan=False)
    except (TypeError, ValueError) as exc:
        log.warning("run metrics not serializable, sending none (non-fatal): %s", exc)
        return None
    return metrics


def _connect() -> _ApiConn:
    """A handle on the earmark runner API (no network I/O here; each request
    carries its own timeout). SystemExit when the transport is unset."""
    url, token = _require_transport()
    return _ApiConn(url, token, RUNNER_IDENTITY)


def _job_write(conn: _ApiConn, what: str, write: Any) -> Any:
    """
    Run one job-row write — `write(conn)` makes the request and returns a
    value — retrying it once on failure (the control plane may have blipped).
    Returns write()'s value, or raises the last error.
    """
    last: BaseException | None = None
    for attempt in (1, 2):
        try:
            return write(conn)
        except Exception as exc:  # noqa: BLE001 — retried once, then re-raised
            last = exc
            log.warning("%s failed (try %d): %s", what, attempt, exc)
    assert last is not None
    raise last


# Phase values the runner understands (CONTRACT §1.4). NULL / 'idle' / 'transcribe'
# all mean "ASR may use the GPU"; only 'analyze' means "step off the GPU".
_PHASE_DEFAULT = "idle"
_PHASE_ON_GPU = {None, "idle", "transcribe"}


def _stamp_gpu_parked(conn: _ApiConn, parked: bool) -> None:
    """
    Publish whether this runner's model is currently OFF the GPU (CONTRACT §1.4)
    via PUT /gpu-parked.

    The runner already knows this — `ASRProvider._parked` — but that lived purely
    in-process, so nothing outside could tell whether a park had actually
    happened. A GPU coordinator that asks a tenant to step off the card
    (`phase='analyze'`) then has no way to confirm the VRAM was really released,
    and "asked politely" is not "the card is free": it must either trust the
    request blindly or wait out a timeout and stop the service anyway, throwing
    away the in-flight job the cooperative path exists to protect.

    Written **after** the park/unpark side-effect and reflecting its real
    outcome, so a park that raised is published as NOT parked. That direction is
    load-bearing: a coordinator reading `true` concludes the VRAM is free and
    hands the card to something else, so this must never claim a park that did
    not happen. The reverse error — reporting `false` while actually parked —
    only costs a redundant escalation.

    Best-effort: a failure here must never disturb the claim path.
    """
    try:
        conn.request("PUT", "/gpu-parked", {"parked": bool(parked)})
    except Exception as exc:  # noqa: BLE001 — best-effort
        log.debug("gpu_parked stamp failed (%s) — continuing", exc)


def _should_park(paused: bool, phase: str | None) -> bool:
    """
    Decide whether the ASR model should be parked OFF the GPU (CONTRACT §1.4).

    Pure function (no side effects) so the decision is unit-testable without a
    GPU. The model stays ON the GPU when NOT paused AND phase in
    (NULL/'idle'/'transcribe'); it parks to host RAM when paused OR phase is
    'analyze' (or any other non-GPU phase value), freeing VRAM for the other
    tenant.
    """
    if paused:
        return True
    return phase not in _PHASE_ON_GPU


def _read_gate_inputs(
    conn: _ApiConn,
    strict: bool = False,
) -> tuple[bool, int | None, str]:
    """
    Read the per-cycle control inputs (paused, run_limit, phase) with ONE
    GET /control, so the main loop can feed the same snapshot to both the GPU
    gate and the keep-awake decision. A failed read degrades to not paused,
    unlimited, 'idle' (the server already maps a missing row / NULL phase to
    'idle').

    `strict` (the main loop's between-jobs gate passes it): a failed or
    malformed /control read RAISES instead of degrading. Degrading there would
    read "not paused, idle" and UNPARK the model during an analyze phase while
    the control plane is down; raising takes the main loop's error path (log,
    release keep-awake, wait a poll, no park/unpark change, no claim).
    """
    if strict:
        _, doc = conn.request("GET", "/control")
        if not isinstance(doc, dict):
            raise _ApiError(
                f"GET {_API_PREFIX}/control: expected a JSON object", None, True
            )
    else:
        doc = _api_control(conn)
    if doc is None:
        return False, None, _PHASE_DEFAULT
    phase = doc.get("phase")
    return (
        bool(doc.get("paused")),
        doc.get("runLimit"),
        _PHASE_DEFAULT if phase is None else str(phase),
    )


def _park_reason(paused: bool, phase: str | None) -> str:
    """Operator-facing reason for a park, for the logs."""
    if paused:
        return "paused"
    return f"phase={phase}"


def _gate_gpu(
    conn: _ApiConn,
    provider: "ASRProvider",
    inputs: tuple[bool, int | None, str] | None = None,
) -> bool:
    """
    Run one per-cycle GPU gate decision (CONTRACT §1.4) and return whether the
    caller should SKIP claiming a job this cycle.

    Reads paused + phase, decides via _should_park, and applies the park/unpark
    side-effect on the provider — but only on a state change (the provider
    tracks parked/loaded state, so a steady-state poll does no redundant
    .cpu()/.cuda()). Returns:
        True  → park the GPU; skip the claim this cycle (model is off the card).
        False → model is active; proceed to claim a job.

    A park()/unpark() failure (e.g. torch unavailable, a CUDA error) is caught
    and logged HERE with accurate context ("GPU park/unpark failed") rather than
    propagating to the main loop's claim handler, where it would be mislabeled
    an "API error during claim". On a park failure we still skip the claim (fail
    safe: do not start a job we were told not to run); on an unpark failure we
    skip the claim too (don't transcribe on a card we couldn't reclaim) and
    retry next poll. The decision (paused/phase) is computed via the pure
    helpers, so this function is testable with stubs and no real GPU.

    `inputs` is an already-read (paused, run_limit, phase) snapshot from
    _read_gate_inputs; None reads it here (same result, one extra round trip).
    """
    if inputs is None:
        inputs = _read_gate_inputs(conn)
    paused, _, phase = inputs
    should_park = _should_park(paused, phase)
    try:
        if should_park:
            provider.park()
        else:
            provider.unpark()
    except Exception as exc:  # noqa: BLE001 — isolate GPU faults from the claim path
        log.error(
            "GPU %s failed (paused=%s phase=%s): %s — skipping claim this cycle",
            "park" if should_park else "unpark",
            paused,
            phase,
            exc,
        )
        # The side-effect did NOT complete, so whatever we intended, the card is
        # not in the state we asked for. Publish "not parked" — a coordinator
        # must never conclude the VRAM is free off the back of a failed park.
        _stamp_gpu_parked(conn, False)
        return True  # skip the claim; do not let a GPU fault masquerade as an API error
    # Publish the state we actually reached, so a GPU coordinator can confirm a
    # cooperative release instead of guessing (see `_stamp_gpu_parked`).
    _stamp_gpu_parked(conn, should_park)
    if should_park:
        log.debug("GPU parked (%s) — skipping claim", _park_reason(paused, phase))
    return should_park


# ---------------------------------------------------------------------------
# Keep-awake (RUNNER_KEEP_AWAKE): hold an idle-sleeping host awake while there
# is work, then let it sleep.
# ---------------------------------------------------------------------------

# SetThreadExecutionState flags. Only SYSTEM_REQUIRED is ever requested: the
# runner needs the machine running, not the display on, and never away mode.
_ES_CONTINUOUS = 0x80000000
_ES_SYSTEM_REQUIRED = 0x00000001

# Batch-coordinator phases during which the host must stay awake regardless of
# the runner's own queue (CONTRACT §1.4): 'transcribe' drives ASR work, and
# during 'analyze' the runner is parked but the eval judge on the same host is
# busy.
_KEEP_AWAKE_PHASES = frozenset({"transcribe", "analyze"})


def _should_keep_awake(
    in_flight: bool,
    pending_claimable: bool,
    paused: bool,
    run_limit: int | None,
    phase: str | None,
) -> bool:
    """
    Decide whether the runner should hold the host awake. Pure (no side effects).

    Hold iff ANY of:
      (a) a job is in flight;
      (b) claimable work is pending AND the control gate would let this runner
          claim it: not paused, run_limit is NULL or > 0, and phase != 'analyze'
          (`pending_claimable` is the claim query's row filter — a pending job
          with attempts < 3 exists; this function applies the gate on top);
      (c) the batch coordinator is active: phase in ('transcribe', 'analyze').
          During 'analyze' the runner itself is parked, but the eval judge on the
          same host needs it awake.
    Otherwise release, so the host's normal idle-sleep timer applies.
    """
    if in_flight:
        return True
    if phase in _KEEP_AWAKE_PHASES:
        return True
    return (
        pending_claimable
        and not paused
        and (run_limit is None or run_limit > 0)
        and phase != "analyze"
    )


def _pending_work_exists(conn: _ApiConn) -> bool:
    """
    Report whether any job the claim could pick up exists (a pending job under
    the 3-attempt cap, CONTRACT §1.3): the pendingWork field of GET /control. Errors
    RE-RAISE, so the caller treats them as a keep-awake evaluation failure
    instead of guessing an answer.
    """
    _, doc = conn.request("GET", "/control")
    if not isinstance(doc, dict) or "pendingWork" not in doc:
        raise _ApiError("GET /control: no pendingWork in the response", None, False)
    return bool(doc["pendingWork"])


class _KeepAwake:
    """
    Stateful wrapper around Win32 SetThreadExecutionState.

    Holding = SetThreadExecutionState(ES_CONTINUOUS | ES_SYSTEM_REQUIRED);
    releasing = SetThreadExecutionState(ES_CONTINUOUS). The call is made only on
    a state change, never on every poll.

    THREAD: the execution state is per-thread and is cleared when that thread
    exits, so every call must come from the long-lived main-loop thread — the one
    that runs main() and also transcribes. (NOT the per-job heartbeat thread,
    which dies after each job and would take the hold with it.) ES_CONTINUOUS
    persists until changed, so acquiring before the blocking
    provider.transcribe(...) keeps the host awake for the whole job. The first
    caller's thread id is recorded and a different caller is warned about.

    A return of 0 means the call failed: log a WARNING once per attempted
    transition (not every poll), leave the tracked state unchanged so the next
    poll retries, and stay quiet on repeat failures of the same transition.

    Disabled (RUNNER_KEEP_AWAKE off, or forced on where there is no kernel32)
    → every method is a no-op. `kernel32` is injectable for tests; otherwise it
    is resolved lazily via ctypes.windll (which only exists on Windows).
    """

    def __init__(
        self, enabled: bool, kernel32: Any = None, os_name: str = os.name
    ) -> None:
        self.requested = enabled
        self.enabled = enabled and (kernel32 is not None or os_name == "nt")
        self._kernel32 = kernel32
        self._held = False
        self._failed_want: bool | None = None
        self._thread_id: int | None = None
        self._thread_warned = False

    @property
    def held(self) -> bool:
        return self._held

    @property
    def unsupported(self) -> bool:
        """Forced on, but this OS has no SetThreadExecutionState → no-op."""
        return self.requested and not self.enabled

    def _set_state(self, flags: int) -> int:
        if self._kernel32 is None:
            kernel32 = ctypes.windll.kernel32  # type: ignore[attr-defined]
            fn = kernel32.SetThreadExecutionState
            # c_uint so 0x80000000 is passed as-is rather than overflowing c_int.
            fn.argtypes = [ctypes.c_uint]
            fn.restype = ctypes.c_uint
            self._kernel32 = kernel32
        return int(self._kernel32.SetThreadExecutionState(flags))

    def _check_thread(self) -> None:
        ident = threading.get_ident()
        if self._thread_id is None:
            self._thread_id = ident
        elif ident != self._thread_id and not self._thread_warned:
            self._thread_warned = True
            log.warning(
                "keep-awake called from a different thread than the main loop — "
                "the execution state is per-thread and may not hold"
            )

    def update(self, want: bool, reason: str) -> None:
        """Move to `want` (hold/release) if that is a change; no-op otherwise."""
        if not self.enabled:
            return
        self._check_thread()
        if want == self._held:
            self._failed_want = None  # the pending transition is no longer wanted
            return
        flags = _ES_CONTINUOUS | _ES_SYSTEM_REQUIRED if want else _ES_CONTINUOUS
        verb = "acquire" if want else "release"
        try:
            prev = self._set_state(flags)
            error = "SetThreadExecutionState returned 0"
        except Exception as exc:  # noqa: BLE001 — never let this break the loop
            prev = 0
            error = str(exc)
        if not prev:
            if self._failed_want != want:
                self._failed_want = want
                log.warning(
                    "keep-awake %s failed (%s; reason: %s) — will retry next poll",
                    verb,
                    error,
                    reason,
                )
            return
        self._held = want
        self._failed_want = None
        log.info("keep-awake %s (reason: %s)", "acquired" if want else "released", reason)

    def release(self, reason: str) -> None:
        self.update(False, reason)


_keep_awake = _KeepAwake(RUNNER_KEEP_AWAKE)


def _evaluate_keep_awake(
    conn: _ApiConn,
    in_flight: bool,
    paused: bool,
    run_limit: int | None,
    phase: str | None,
    keep_awake: _KeepAwake | None = None,
) -> None:
    """
    Per-cycle keep-awake evaluation: query (only if the answer matters) →
    _should_keep_awake → update. Never raises: evaluation must not block or
    break job processing, so any failure releases the hold instead.

    Why release on failure rather than hold: holding on errors could keep a
    workstation awake indefinitely while earmark is unreachable and no progress
    is possible. Releasing is harmless for a transient blip — clearing
    ES_SYSTEM_REQUIRED does not sleep the host, it only lets the normal idle
    timer (minutes) resume counting, and the next successful poll re-acquires.

    Disabled → returns without a request (non-Windows runners see zero extra
    calls).
    """
    ka = _keep_awake if keep_awake is None else keep_awake
    if not ka.enabled:
        return
    try:
        if in_flight:
            ka.update(True, "job in flight")
            return
        if phase in _KEEP_AWAKE_PHASES:
            ka.update(True, f"batch phase={phase}")
            return
        pending = _pending_work_exists(conn)
        want = _should_keep_awake(False, pending, paused, run_limit, phase)
        ka.update(want, "claimable pending work" if want else "idle")
    except Exception as exc:  # noqa: BLE001 — keep-awake must never break the loop
        ka.release(f"evaluation failed: {exc}")


def _claim_job(conn: _ApiConn) -> dict[str, Any] | None:
    """
    Claim one pending job, honoring the runner_control gate (CONTRACT §1.4).

    POST /claim runs the whole gated claim (paused, run_limit, SKIP LOCKED
    claim, decrement) server-side in one transaction. Returns the row dict
    {id, file_path, checksum}, or None if the queue is empty or a gate is set
    (host-local busy flag, paused, or run_limit exhausted). There is no
    ungated fallback — the server owns the gate — so an error raises to the
    main loop (logged, retried next poll). Not retried in place: a claim whose
    response was lost is recovered by the server on the next poll (the job
    still claimed by this runner comes back with "resumed": true). The book's
    raw bias_terms and current lexicon ride along and are stashed for
    _fetch_bias_terms / _fetch_lexicon.
    """
    if BUSY_FLAG_PATH.exists():
        log.info("Busy flag present (%s) — skipping claim", BUSY_FLAG_PATH)
        return None
    _, doc = conn.request("POST", "/claim", {"runner": conn.identity})
    doc = doc if isinstance(doc, dict) else {}
    job = doc.get("job")
    if not job:
        reason = doc.get("reason")
        if reason == "paused":
            log.info("Pipeline paused (runner_control.paused) — skipping claim")
        elif reason == "run_limit":
            log.info("Run limit reached (run_limit=0) — skipping claim")
        return None
    if not isinstance(job, dict) or not job.get("id") or not job.get("filePath"):
        if isinstance(job, dict) and job.get("id"):
            # The server claimed a row we cannot run: hand it straight back
            # (best-effort; refunds the attempt) instead of stranding it in
            # 'claimed' until the stale sweep.
            _release_job(conn, str(job["id"]), reason="malformed claim response")
        raise _ApiError(f"POST {_API_PREFIX}/claim: malformed job {job!r}", None, False)
    file_path = str(job["filePath"])
    if doc.get("resumed") is True:
        # The server handed back a job this runner already held: an earlier
        # claim's response was lost, or this process restarted under the same
        # RUNNER_IDENTITY (CONTRACT §1.3 "Claim recovery"). It resumes from its
        # checkpoint like any claim; the attempt counter moved on by one.
        log.info("resumed claim %s (still claimed by %s)", job["id"], conn.identity)
    conn.claim_bias_terms[file_path] = job.get("biasTerms")
    conn.claim_lexicons[file_path] = job.get("lexicon")  # absent from an older server
    return {"id": job["id"], "file_path": file_path, "checksum": job.get("checksum")}


def _heartbeat(conn: _ApiConn, job_id: str) -> bool | None:
    """Stamp the claimed job's updated_at (POST /jobs/{id}/heartbeat) so the Go
    stale-claim recovery leaves it alone. Guarded server-side on this runner's
    claim, so it never keeps another claim's row fresh. Returns True when
    stamped (204), None when the row is no longer claimed by this runner (409),
    False when the call failed (retried next tick)."""
    try:
        status, _ = conn.request(
            "POST", _job_path(job_id, "heartbeat"), {"runner": conn.identity},
            allow=(409,),
        )
    except Exception as exc:  # noqa: BLE001 — retried next tick
        log.warning("Heartbeat failed for job %s: %s", job_id, exc)
        return False
    return None if status == 409 else True


def _heartbeat_loop(
    stop: threading.Event,
    job_id: str,
    interval: float | None = None,
    connect: Any = None,
) -> None:
    """
    The per-job heartbeat thread body: stamp the claimed row every `interval`
    seconds on its OWN API handle. A failed stamp is logged and retried on the
    next tick — a silent heartbeat lets the Go stale sweep (CONTRACT §1.3) hand
    a job that is still running to another claim and burn an attempt. When the
    server says the job is no longer ours (409), the thread flags the active
    job's claim as lost and stops.
    """
    interval = HEARTBEAT_INTERVAL if interval is None else interval
    hb_conn = (connect or _connect)()
    while not stop.wait(interval):
        if _heartbeat(hb_conn, job_id) is None:
            log.warning(
                "Job %s is no longer claimed by %s — heartbeat stopped; "
                "the job stops at its next window", job_id, RUNNER_IDENTITY,
            )
            ctx = _active_job
            if ctx is not None and ctx.job_id == job_id:
                ctx.claim_lost.set()
            return


# ─── Self-report (CONTRACT §1.12) ─────────────────────────────────────────────
#
# The liveness heartbeat carries a self-report so the GPU host
# can be checked without a remote shell: identity, host, pid, start time, a GPU
# snapshot, the latest failure and the last WARNING-and-above log records. The
# server stores the latest copy (runner_reports) and serves it read-only.
#
# Everything is redacted (_redact) before it enters the log ring buffer and
# again when the report is built, so no secret leaves the process; every
# message is capped, and the whole report is kept under REPORT_MAX_BYTES by
# dropping the oldest log records first. The server re-caps what it stores.

REPORT_MAX_MESSAGE: int = 1000
REPORT_MAX_LOG_RECORDS: int = 50
REPORT_MAX_BYTES: int = 32 * 1024
# The GPU probe runs at most this often; the value is cached in between.
GPU_STATS_INTERVAL_SECONDS: float = 60.0
NVIDIA_SMI_TIMEOUT_SECONDS: float = 5.0

_REDACTED = "***"
# "Bearer <x>" / "Basic <x>" / "Digest <x>" anywhere (an Authorization header
# echoed into an error).
_REDACT_BEARER_RE = re.compile(r"(?i)\b(bearer|basic|digest)\s+[^\s'\",;]+")
# URL userinfo with a password: scheme://user:pass@ → scheme://user:***@ (DSNs too).
# The scheme is bounded so a long run of letters cannot make the scan quadratic.
_REDACT_USERINFO_RE = re.compile(r"(?i)\b([a-z][a-z0-9+.\-]{0,31}://[^/\s:@]*):[^@\s]*?@")
# URL userinfo cut off before its "@": scheme://user:pa<end of text>. Applied
# only to a message that _report_text pre-cut, where the "@" may have been cut.
_REDACT_USERINFO_TAIL_RE = re.compile(r"(?i)\b([a-z][a-z0-9+.\-]{0,31}://[^/\s:@]*):[^@\s]*\Z")
# key=value / key: value pairs whose key ENDS in a secret-ish word (password=…,
# PGPASSWORD=…, token=…, EARMARK_RUNNER_TOKEN=…, "secret": "…", api_key=…,
# AWS_SECRET_ACCESS_KEY=…, ?key=…, auth=…, sig=…, cookie=…, session=…). Broad on
# purpose: over-masking a log line is cheap, a leaked credential is not. Only
# the word is matched, not the key's prefix, which keeps the scan linear. A
# quoted value runs to its closing quote, skipping backslash-escaped characters
# ("ab\"cd" is one value), or to the end of the text when it has none (a cut or
# truncated message): an unterminated quoted secret is masked to the end. Each
# alternative consumes greedily and cannot fail once the quote matched, so the
# scan never backtracks.
_REDACT_PAIR_RE = re.compile(
    r"""(?i)((?:password|passwd|pwd|pass|secret|token|key|auth|sig|signature|cookie"""
    r"""|credentials?|session)["']?\s*[=:]\s*)"""
    r"""("(?:[^"\\]|\\.?)*"?|'(?:[^'\\]|\\.?)*'?|[^\s&;,"'}\]]+)""",
    re.DOTALL,
)


def _redact(text: Any) -> str:
    """`text` as a string with secrets masked: the literal EARMARK_RUNNER_TOKEN
    value, `Bearer <x>`, URL userinfo passwords and password=/token=-style
    pairs. Pure; never raises on a str."""
    out = str(text)
    token = EARMARK_RUNNER_TOKEN
    if token:
        out = out.replace(token, _REDACTED)
    out = _REDACT_BEARER_RE.sub(r"\1 " + _REDACTED, out)
    out = _REDACT_USERINFO_RE.sub(r"\1:" + _REDACTED + "@", out)
    return _REDACT_PAIR_RE.sub(r"\1" + _REDACTED, out)


def _report_text(text: Any, limit: int = REPORT_MAX_MESSAGE) -> str:
    """Redacted, then capped at `limit` characters (redact first: a cut could
    leave half a secret that no longer matches). The input is pre-cut to 4×
    `limit` to bound the work on a huge message; the cut is made safe for
    secrets that run across it: the runner token is replaced in the whole text
    first (a linear str.replace), an unterminated quoted pair value is masked
    to the end (_REDACT_PAIR_RE), and so is URL userinfo whose "@" was cut
    (_REDACT_USERINFO_TAIL_RE). Lone surrogates (a non-UTF-8 file name decoded
    with surrogateescape) become "?", so the report always encodes."""
    out = str(text)
    token = EARMARK_RUNNER_TOKEN
    if token:
        out = out.replace(token, _REDACTED)
    cut = len(out) > 4 * limit
    out = _redact(out[: 4 * limit])
    if cut:
        out = _REDACT_USERINFO_TAIL_RE.sub(r"\1:" + _REDACTED, out)
    out = out.encode("utf-8", "replace").decode("utf-8")
    return out if len(out) <= limit else out[: limit - 1] + "…"


def _utc_iso(ts: float | None = None) -> str:
    return datetime.fromtimestamp(time.time() if ts is None else ts, timezone.utc).isoformat()


class _LogRing(logging.Handler):
    """A bounded, thread-safe ring of the runner logger's last WARNING-and-above
    records, already redacted and capped. emit() only formats and appends: it
    never logs, never does I/O and never calls into the heartbeat, so it cannot
    re-enter it. Handler.handle() holds self.lock around emit(); snapshot()
    takes the same lock."""

    def __init__(self, capacity: int = REPORT_MAX_LOG_RECORDS) -> None:
        super().__init__(level=logging.WARNING)
        self._records: collections.deque[dict[str, str]] = collections.deque(maxlen=capacity)

    def emit(self, record: logging.LogRecord) -> None:
        try:
            try:
                message = record.getMessage()
            except Exception:  # noqa: BLE001 — a bad format string still gets recorded
                message = str(record.msg)
            if record.exc_info and record.exc_info[1] is not None:
                exc = record.exc_info[1]
                message = f"{message} | {type(exc).__name__}: {exc}"
            self._records.append({
                "at": _utc_iso(record.created),
                "level": record.levelname,
                "logger": record.name,
                "message": _report_text(message),
            })
        except Exception:  # noqa: BLE001, S110 — logging must never break the runner
            pass

    def snapshot(self) -> list[dict[str, str]]:
        """The buffered records, oldest first (copies)."""
        with self.lock:  # type: ignore[union-attr]  # createLock() always ran
            return [dict(r) for r in self._records]


_log_ring = _LogRing()


def _install_log_ring() -> None:
    """Attach the ring buffer to the runner's logger (main() does, at startup)."""
    if _log_ring not in log.handlers:
        log.addHandler(_log_ring)


_last_error_lock = threading.Lock()
_last_error: dict[str, str] | None = None

# lastError kinds (CONTRACT §1.12).
LAST_ERROR_JOB_FAILED = "job_failed"
LAST_ERROR_JOB_TRANSIENT = "job_transient"
LAST_ERROR_CLAIM_LOOP = "claim_loop"


def _record_last_error(kind: str, message: Any) -> None:
    """Remember the latest failure for the self-report (redacted, capped)."""
    global _last_error
    entry = {"message": _report_text(message), "at": _utc_iso(), "kind": kind}
    with _last_error_lock:
        _last_error = entry


def _last_error_snapshot() -> dict[str, str] | None:
    with _last_error_lock:
        return dict(_last_error) if _last_error is not None else None


_gpu_lock = threading.Lock()
_gpu_cache: dict[str, Any] = {"at": None, "value": None}


def _gpu_number(value: Any) -> float | None:
    try:
        out = float(value)
    except (TypeError, ValueError):
        return None
    return out if math.isfinite(out) else None


def _gpu_from_torch() -> dict[str, Any]:
    """Name + device-wide VRAM from torch.cuda — looked up, never imported (tests
    and CPU hosts have no torch), so it only answers once the model loaded it."""
    torch = sys.modules.get("torch")
    if torch is None or not torch.cuda.is_available():
        return {}
    dev = torch.cuda.current_device()
    free, total = torch.cuda.mem_get_info(dev)
    return {
        "name": str(torch.cuda.get_device_name(dev)),
        "vramUsedMb": round((total - free) / 2**20),
        "vramTotalMb": round(total / 2**20),
    }


def _gpu_from_nvml() -> dict[str, Any] | None:
    """Utilization (and name/VRAM) via pynvml when importable; None when not."""
    try:
        import pynvml  # type: ignore[import-not-found]  # optional
    except Exception:  # noqa: BLE001 — not installed / broken: fall through
        return None
    pynvml.nvmlInit()
    try:
        handle = pynvml.nvmlDeviceGetHandleByIndex(0)
        util = pynvml.nvmlDeviceGetUtilizationRates(handle)
        mem = pynvml.nvmlDeviceGetMemoryInfo(handle)
        name = pynvml.nvmlDeviceGetName(handle)
    finally:
        pynvml.nvmlShutdown()
    if isinstance(name, bytes):
        name = name.decode("utf-8", "replace")
    return {
        "name": str(name),
        "vramUsedMb": round(mem.used / 2**20),
        "vramTotalMb": round(mem.total / 2**20),
        "utilPercent": _gpu_number(util.gpu),
    }


def _gpu_from_nvidia_smi() -> dict[str, Any] | None:
    """The first GPU's line of nvidia-smi's CSV query; None when not on PATH."""
    exe = shutil.which("nvidia-smi")
    if exe is None:
        return None
    proc = subprocess.run(
        [exe, "--query-gpu=utilization.gpu,memory.used,memory.total,name",
         "--format=csv,noheader,nounits"],
        check=True, capture_output=True, encoding="utf-8", errors="replace",
        timeout=NVIDIA_SMI_TIMEOUT_SECONDS,
    )
    line = (proc.stdout or "").strip().splitlines()[0]
    util, used, total, name = (part.strip() for part in line.split(",", 3))
    return {
        "name": name or None,
        "vramUsedMb": _gpu_number(used),
        "vramTotalMb": _gpu_number(total),
        "utilPercent": _gpu_number(util),
    }


def _probe_gpu() -> dict[str, Any] | None:
    """One GPU snapshot {name, vramUsedMb, vramTotalMb, utilPercent} (each may be
    None), or None when nothing could be read. torch first (free: the model has
    it loaded), then pynvml, else nvidia-smi for whatever is still missing —
    utilization at least. Every source is best-effort."""
    stats: dict[str, Any] = {"name": None, "vramUsedMb": None, "vramTotalMb": None,
                             "utilPercent": None}
    for source in (_gpu_from_torch, _gpu_from_nvml, _gpu_from_nvidia_smi):
        if all(v is not None for v in stats.values()):
            break
        try:
            found = source()
        except Exception as exc:  # noqa: BLE001 — best-effort, next source
            log.debug("GPU probe %s failed: %s", source.__name__, exc)
            continue
        if found is None:
            continue
        for key, value in found.items():
            if stats.get(key) is None and value is not None:
                stats[key] = value
        if source is _gpu_from_nvml:
            break  # pynvml answered: no need to spawn nvidia-smi
    if all(v is None for v in stats.values()):
        return None
    if stats["name"] is not None:
        stats["name"] = _report_text(stats["name"], 200)
    return stats


def _gpu_stats(now: float | None = None) -> dict[str, Any] | None:
    """The GPU snapshot, probed at most every GPU_STATS_INTERVAL_SECONDS and
    cached in between (a failure caches None the same way). Never raises."""
    now = time.monotonic() if now is None else now
    with _gpu_lock:
        at = _gpu_cache["at"]
        if at is None or now - at >= GPU_STATS_INTERVAL_SECONDS:
            try:
                value = _probe_gpu()
            except Exception:  # noqa: BLE001 — never break the heartbeat
                value = None
            _gpu_cache["at"], _gpu_cache["value"] = now, value
        value = _gpu_cache["value"]
        return dict(value) if value is not None else None


def _report_size(doc: Any) -> int:
    return len(json.dumps(doc, ensure_ascii=False, separators=(",", ":"), allow_nan=False)
               .encode("utf-8"))


def _self_report() -> dict[str, Any]:
    """The heartbeat's self-report (CONTRACT §1.12), redacted, capped and at most
    REPORT_MAX_BYTES serialized: the newest log records that fit are kept."""
    last_error = _last_error_snapshot()
    if last_error is not None:
        last_error = {k: _report_text(v) for k, v in last_error.items()}
    logs = [dict(r, message=_report_text(r.get("message", "")),
                 logger=_report_text(r.get("logger", ""), 200))
            for r in _log_ring.snapshot()]
    logs = logs[-REPORT_MAX_LOG_RECORDS:]
    report: dict[str, Any] = {
        "runner": _report_text(RUNNER_IDENTITY, 200),
        "host": _report_text(socket.gethostname(), 255),
        "pid": os.getpid(),
        "startedAt": RUNNER_STARTED_AT,
        "gpu": _gpu_stats(),
        "lastError": last_error,
        # The lexicon coverage's redo gate (CONTRACT §2.21 "Coverage"): this
        # runner boosts with the claim's lexicon terms, or prompts Nemotron
        # with them (§2.22).
        "appliesLexicons": ASR_BIASING_ENABLED or ASR_NEMOTRON_ENABLED,
        "logTail": [],
    }
    budget = REPORT_MAX_BYTES - _report_size(report)
    kept: list[dict[str, str]] = []
    for entry in reversed(logs):  # newest first: drop the oldest
        cost = _report_size(entry) + 1  # + the separating comma
        if cost > budget:
            break
        budget -= cost
        kept.append(entry)
    report["logTail"] = kept[::-1]
    return report


def _runner_heartbeat(conn: _ApiConn) -> None:
    """
    Stamp a liveness heartbeat on the singleton runner_control row EVERY poll
    cycle (POST /heartbeat) — whether the runner is working, idle (empty
    queue), or parked/paused.

    This is the signal that distinguishes "alive but idle" from "down": the Go
    collector exposes it as earmark_runner_alive_seconds (seconds since this
    stamp). It is DISTINCT from _heartbeat(), which only stamps
    transcription_jobs.updated_at while a job is claimed (stale-claim recovery)
    and therefore goes quiet the moment the queue drains — the exact case that
    made an idle runner look identical to a dead one.

    It also carries runner_version (the tag this runner runs) so the Go service
    can detect version skew (CONTRACT §1.4), and the self-report (_self_report,
    CONTRACT §1.12) — a report that cannot be built is left out, never the
    heartbeat. Best-effort: any failure is logged at DEBUG and swallowed so it
    can never disturb the claim/transcribe path.
    """
    body: dict[str, Any] = {"version": RUNNER_VERSION}
    try:
        body.update(_self_report())
    except Exception as exc:  # noqa: BLE001 — the report never blocks liveness
        log.debug("self-report skipped (non-fatal): %s", exc)
    try:
        conn.request("POST", "/heartbeat", body)
    except Exception as exc:  # noqa: BLE001 — best-effort
        log.debug("Runner liveness heartbeat failed (non-fatal): %s", exc)


# ─── Self-update (control-plane-driven pull; CONTRACT §1.4 + §2.12) ──────────────────────
#
# The dashboard writes runner_control.desired_runner_version + update state
# 'requested'. Each poll cycle, BETWEEN jobs, the runner compares it to its own
# RUNNER_VERSION and — when behind and not in the eval (analyze) phase — fetches
# runner.py for the desired tag from the earmark server itself (the copy
# embedded in its build, GET /api/v1/asr/runner-source; GitHub raw only when the
# server answers 404), self-checks the fetched file in a subprocess, atomically
# swaps it in (keeping a .backup), writes the VERSION file, and re-execs. The Go
# side marks the update 'success' only once it sees a heartbeat carrying the new
# version; the runner itself stamps that success on its first post-re-exec cycle.


def _should_self_update(
    current: str, desired: str | None, state: str | None
) -> bool:
    """
    Pure gate: attempt a self-update only when an operator has REQUESTED a
    specific, different version. Returns True only when BOTH hold:
      - `desired` is non-empty AND differs from `current`, AND
      - `state` is exactly "requested".
    Any other state ("updating"/"failed"/"success"/None) returns False, so there
    is no retry loop after a failed/in-flight attempt — the operator must press
    the button again (which resets state to "requested") to retry.
    """
    if not desired or desired == current:
        return False
    return state == UPDATE_STATE_REQUESTED


# Who set desired_runner_version (migration 00021; CONTRACT §1.4 "Following the
# server version"): an operator's explicit request, or the server following its
# own release tag (RUNNER_FOLLOW_SERVER_VERSION). Informational only — the
# update rule above does not depend on it; it goes in the self-update log line.
UPDATE_SOURCES: tuple[str, ...] = ("operator", "follow")


def _update_source(value: object) -> str | None:
    """A desired_runner_version_source value if it names a known owner, else
    None (absent on an older server/schema, null, an unknown token)."""
    return value if isinstance(value, str) and value in UPDATE_SOURCES else None


def _set_update_state(
    conn: _ApiConn,
    state: str,
    error: str | None,
    version: str | None = None,
) -> None:
    """Record the self-update state machine transition (PUT /update-state,
    best-effort).

    `version` is the target the transition belongs to (the desired version
    being attempted or reached): the server then applies the write only while
    that is still desired_runner_version, so an attempt at a target the
    server's follower (or an operator) replaced meanwhile cannot stamp the new
    target (CONTRACT §1.4 "Following the server version"). None =
    unconditional. A server that predates the field ignores it and writes
    unconditionally."""
    body: dict[str, str | None] = {"state": state, "error": error}
    if version is not None:
        body["version"] = version
    try:
        conn.request("PUT", "/update-state", body)
    except Exception as exc:  # noqa: BLE001 — best-effort
        log.debug("update-state write failed (non-fatal): %s", exc)


# The response header carrying the served file's SHA-256 (lowercase hex); the
# runner refuses a body that does not match it.
RUNNER_SOURCE_SHA256_HEADER = "X-Runner-Source-SHA256"
_SHA256_HEX_RE = re.compile(r"[0-9a-f]{64}")
_VERSION_REF_RE = re.compile(r"[A-Za-z0-9._-]+")


def _validate_version_ref(version: str) -> None:
    """`version` originates from the dashboard/API; a git tag or sha is the only
    legitimate value. Whitelist it before it reaches a URL — defence-in-depth
    against path traversal / URL injection even though desired_runner_version
    is operator-controlled behind the CONTROL_API_TOKEN gate."""
    if not _VERSION_REF_RE.fullmatch(version):
        raise RuntimeError(f"refusing to fetch invalid version string: {version!r}")


def _fetch_runner_source(version: str, conn: _ApiConn) -> bytes:
    """Fetch runner.py for `version` from the earmark server
    (GET /api/v1/asr/runner-source, CONTRACT §2.12.3): the file embedded in the
    server's own build, sent with the runner token and checked against the
    X-Runner-Source-SHA256 header.

    Falls back to GitHub raw ONLY when the server answers 404: a server older
    than the route, or one that does not serve this version (it serves only
    its own build). Any other failure — 401/403 (a token problem), 5xx, a
    transport error, a digest mismatch — raises, with no fallback."""
    _validate_version_ref(version)
    path = "/runner-source?" + urllib.parse.urlencode({"version": version})
    status, data, headers = conn.get_raw(
        path, timeout=RUNNER_SELF_UPDATE_TIMEOUT, accept="text/x-python"
    )
    if status == 404:
        detail = _api_error_text(data)
        log.info(
            "earmark server does not serve runner %s (HTTP 404%s); falling back "
            "to GitHub raw",
            version,
            f": {detail}" if detail else "",
        )
        try:
            return _fetch_runner_source_github(version)
        except Exception as exc:
            raise RuntimeError(
                f"earmark server answered 404 for runner {version} and the GitHub "
                f"fallback failed: {exc}"
            ) from exc
    if status != 200:
        raise RuntimeError(f"runner source {version}: unexpected HTTP {status}")
    want = ((headers.get(RUNNER_SOURCE_SHA256_HEADER) if headers is not None else None)
            or "").strip().lower()
    if not _SHA256_HEX_RE.fullmatch(want):
        raise RuntimeError(
            f"runner source {version}: response has no valid "
            f"{RUNNER_SOURCE_SHA256_HEADER} header; refusing it"
        )
    if not data:
        raise RuntimeError(f"runner source {version}: the server sent an empty body")
    got = hashlib.sha256(data).hexdigest()
    if got != want:
        raise RuntimeError(
            f"runner source {version}: sha256 mismatch (header {want}, body {got}); "
            f"refusing it"
        )
    return data


def _fetch_runner_source_github(version: str) -> bytes:
    """Fetch runner/runner.py at the given tag from GitHub raw (outbound-only,
    no token). The fallback for a server that does not serve the version; it
    works only while the repository is public."""
    _validate_version_ref(version)
    url = (
        f"https://raw.githubusercontent.com/{RUNNER_SOURCE_REPO}/"
        f"{version}/runner/runner.py"
    )
    req = urllib.request.Request(url, headers={"User-Agent": "earmark-asr-runner"})
    with urllib.request.urlopen(req, timeout=RUNNER_SELF_UPDATE_TIMEOUT) as resp:
        if resp.status != 200:
            raise RuntimeError(f"fetch {url} returned HTTP {resp.status}")
        data = resp.read()
    if not data:
        raise RuntimeError(f"fetched empty runner.py from {url}")
    return data


def _self_check_file(path: Path) -> tuple[bool, str]:
    """Run `python <path> --self-check` in a subprocess: it parses+imports the
    candidate without loading the model. Gates the swap so a syntactically or
    importably broken version can never replace the running one."""
    # Harden the subprocess against module-search-path injection (CWE-426): run
    # the candidate in isolated mode (-I → ignore PYTHONPATH/PYTHONHOME, don't put
    # cwd/script-dir on sys.path) AND strip the Python path-injection vars from a
    # COPY of the env. We copy-and-strip rather than whitelist because the
    # candidate's --self-check requires EARMARK_API_URL + EARMARK_RUNNER_TOKEN
    # (and validates them at import), so a bare allow-list would make every
    # --self-check fail spuriously. The venv's own packages still import (they
    # are located via the venv interpreter, not PYTHONPATH).
    check_env = {
        k: v
        for k, v in os.environ.items()
        if k not in ("PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "PYTHONUSERBASE")
    }
    try:
        proc = subprocess.run(
            # -X utf8: the child's piped stdio is UTF-8 on Windows too (where it
            # would otherwise be the ANSI code page), matching the decode below.
            # A -X option, not PYTHONIOENCODING, because -I ignores PYTHON* env.
            [sys.executable, "-I", "-X", "utf8", str(path), "--self-check"],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=RUNNER_SELF_UPDATE_TIMEOUT,
            check=False,
            env=check_env,
        )
    except Exception as exc:  # subprocess failed to even launch
        return False, f"self-check could not run: {exc}"
    if proc.returncode != 0:
        return False, (proc.stderr or proc.stdout or "non-zero exit").strip()[
            :MAX_ERROR_LEN
        ]
    return True, ""


def _process_user() -> str:
    """Identify the account this process runs as, for error messages. os.getuid
    does not exist on Windows (AttributeError), so fall back to the user name."""
    getuid = getattr(os, "getuid", None)
    if getuid is not None:
        return f"uid={getuid()}"
    return f"user={os.environ.get('USERNAME', 'unknown')}"


def _perform_self_update(desired: str, conn: _ApiConn) -> None:
    """Fetch → temp-write → self-check → atomic swap (keep .backup) → write
    VERSION. Raises on any failure WITHOUT having replaced the running file
    (the swap is the last, atomic step; a half-fetch leaves the original intact).
    """
    target = RUNNER_INSTALL_PATH
    # Fail fast (before the network fetch) if the install dir is not writable by
    # this process: the swap writes <name>.new and renames it into this dir, so a
    # root-owned install dir would otherwise fail mid-operation with a cryptic
    # EACCES on runner.py.new. The asr-runner role must own the dir + runner.py as
    # the runner user (earmark#92).
    install_dir = target.parent
    if not os.access(install_dir, os.W_OK):
        raise RuntimeError(
            f"install dir {install_dir} is not writable by the runner user "
            f"({_process_user()}): self-update needs the install dir + runner.py "
            f"owned by the runner user (see the asr-runner role / earmark#92)"
        )
    data = _fetch_runner_source(desired, conn)
    # Log the integrity digest so it can be matched against the ansible role's
    # asr_runner_source_checksum for the same tag (provenance audit trail).
    # A server-sourced file was already checked against the server's digest.
    log.info(
        "fetched runner %s (%d bytes) sha256=%s",
        desired,
        len(data),
        hashlib.sha256(data).hexdigest(),
    )
    tmp = target.with_name(target.name + ".new")
    backup = target.with_name(target.name + ".backup")
    tmp.write_bytes(data)
    try:
        ok, detail = _self_check_file(tmp)
        if not ok:
            raise RuntimeError(f"candidate {desired} failed --self-check: {detail}")
        # Keep a rollback copy of the currently-running file, then swap atomically.
        try:
            shutil.copy2(target, backup)
        except FileNotFoundError:
            pass
        os.replace(tmp, target)  # atomic on the same filesystem
    finally:
        try:
            if tmp.exists():
                tmp.unlink()
        except OSError:
            pass
    # Record what we now run, so the re-exec'd process reports the new version
    # even before the ansible role catches up.
    try:
        RUNNER_VERSION_FILE.write_text(desired + "\n", encoding="utf-8")
    except OSError as exc:
        log.warning("self-update swapped but VERSION file write failed: %s", exc)


# Exit status used on Windows in place of an exec (see _reexec): non-zero so the
# service wrapper's on-failure restart fires. EX_TEMPFAIL — "try again".
_REEXEC_RESTART_EXIT_CODE: int = 75


def _reexec() -> None:
    """Replace this process image with a fresh interpreter running the (now
    swapped) runner file. systemd keeps the unit; the new process reads the new
    VERSION file and reports the new version on its next heartbeat."""
    if os.name == "nt":
        # Windows has no exec: os.execv starts a NEW process and exits this one
        # with status 0. The service wrapper (WinSW) supervises this PID, so a
        # clean exit reads as "service stopped" — the child it spawned would run
        # unsupervised, and no restart would fire. Exit non-zero instead, so the
        # wrapper's on-failure restart relaunches onto the swapped file.
        log.info(
            "self-update staged; exiting for the service wrapper to restart "
            "onto %s (no exec on Windows)",
            RUNNER_INSTALL_PATH,
        )
        sys.exit(_REEXEC_RESTART_EXIT_CODE)
    log.info("re-execing into %s", RUNNER_INSTALL_PATH)
    try:
        os.execv(sys.executable, [sys.executable, str(RUNNER_INSTALL_PATH)])
    except Exception as exc:
        # os.execv only returns on failure. The new runner.py is already on disk,
        # so continuing would run stale in-memory code that would misreport itself
        # as the updated version on the next heartbeat (a false "success"). Exit
        # instead and let systemd (Restart=on-failure) restart cleanly onto the
        # swapped file.
        log.critical(
            "re-exec failed after staged self-update; exiting to avoid stale "
            "state: %s",
            exc,
        )
        sys.exit(1)


def _maybe_self_update(conn: _ApiConn) -> bool:
    """
    Called at the between-jobs gate (no claimed job by construction). Returns
    True only on the unreachable post-re-exec path; False otherwise.

    Also finalizes the state machine: when this process already IS the desired
    version (i.e. we are the freshly re-exec'd new runner), it stamps the
    in-flight update 'success'.
    """
    if not RUNNER_SELF_UPDATE_ENABLED:
        return False
    # Desired version, state, phase AND the update source come from ONE control
    # document. Reading the phase separately would let a failed second read
    # degrade to 'idle' and re-exec into a GPU the judge owns.
    doc = _api_control(conn)
    if doc is None:
        log.debug("self-update check skipped: control read failed")
        return False
    desired, state = doc.get("desiredRunnerVersion"), doc.get("runnerUpdateState")
    raw_phase = doc.get("phase")
    phase = raw_phase if isinstance(raw_phase, str) and raw_phase else None
    source = _update_source(doc.get("desiredRunnerVersionSource"))

    # We are already the desired version → close out any in-flight update.
    if desired and desired == RUNNER_VERSION:
        if state in UPDATE_STATES_IN_FLIGHT:
            log.info("self-update to %s complete", desired)
            _set_update_state(conn, UPDATE_STATE_SUCCESS, None, desired)
        return False

    if not _should_self_update(RUNNER_VERSION, desired, state):
        return False

    # Don't reload the model (which the re-exec'd process does at startup) while
    # the eval judge owns the GPU. Other GPU-yield (gaming) is handled by the
    # normal park gate on the next startup; updating while paused is fine (idle).
    # A control document without a phase is no evidence the GPU is free →
    # defer, never assume idle.
    if phase is None:
        log.info("self-update to %s deferred: the control read carried no phase", desired)
        return False
    if phase == "analyze":
        log.info("self-update to %s deferred: analyze phase owns the GPU", desired)
        return False

    log.info(
        "self-update requested: %s -> %s (requested by: %s)",
        RUNNER_VERSION,
        desired,
        source or "unrecorded",
    )
    _set_update_state(conn, UPDATE_STATE_UPDATING, None, desired)
    try:
        _perform_self_update(desired, conn)  # type: ignore[arg-type]
    except Exception as exc:
        log.exception("self-update to %s failed", desired)
        _set_update_state(
            conn, UPDATE_STATE_FAILED, str(exc)[:MAX_ERROR_LEN], desired
        )
        return False

    log.info("self-update staged (%s -> %s); re-execing", RUNNER_VERSION, desired)
    _reexec()  # replaces the process image; never returns (exits on failure)
    return True  # unreachable


def _fetch_bias_terms(conn: _ApiConn, file_path: str) -> list[str] | None:
    """
    The book's bias_terms (book_metadata.bias_terms for the parent directory of
    *file_path*), as the claim response carried them.

    Returns a non-empty list of strings, or None when the claim carried none
    (no row, NULL, or the server's lookup failed — it logs that), the value is
    not a list, or the list is empty after stripping whitespace. Best-effort:
    the job proceeds with plain (unbiased) transcription.
    """
    # posixpath, not os.path: file_path is a POSIX DB path even on a Windows runner.
    book_dir = posixpath.dirname(file_path)
    raw = conn.claim_bias_terms.get(file_path)
    if raw is None:
        log.debug("No bias_terms for book_dir=%r — no biasing", book_dir)
        return None
    if not isinstance(raw, list):
        log.warning(
            "bias_terms for book_dir=%r is not a list (proceeding without biasing)",
            book_dir,
        )
        return None
    return _clean_bias_terms(raw, book_dir)


def _fetch_lexicon(conn: _ApiConn, file_path: str) -> tuple[int, list[str]] | None:
    """
    The book's current lexicon as the claim response carried it (CONTRACT
    §2.21 "ASR terms"): (lexicon id, asr_terms stripped of blanks).

    None when the claim carried none (the book has no lexicon, the server
    could not read it, or the server predates lexicons), the block is
    malformed, or no term is left — the job then falls back to the book's
    bias_terms. Never raises.
    """
    book_dir = posixpath.dirname(file_path)
    raw = conn.claim_lexicons.get(file_path)
    if raw is None:
        return None
    lexicon_id = raw.get("id") if isinstance(raw, dict) else None
    terms = raw.get("asrTerms") if isinstance(raw, dict) else None
    if (not isinstance(lexicon_id, int) or isinstance(lexicon_id, bool)
            or not isinstance(terms, list)):
        log.warning("lexicon for book_dir=%r is malformed (falling back to bias_terms)", book_dir)
        return None
    cleaned = [t.strip() for t in terms if isinstance(t, str) and t.strip()]
    if not cleaned:
        return None
    log.info("Loaded %d lexicon term(s) (lexicon #%d) for book_dir=%r",
             len(cleaned), lexicon_id, book_dir)
    return lexicon_id, cleaned


def _job_bias(conn: _ApiConn, file_path: str) -> tuple[list[str] | None, int | None, str | None]:
    """
    The terms to boost this job with, the lexicon they came from and their
    source: the claim's lexicon when it has one (its asr_terms replace the
    bias_terms), else the book's bias_terms (lexicon None), else nothing.
    Called only when boosting is on (ASR_BIASING_ENABLED, a provider with
    "biasing").
    """
    lexicon = _fetch_lexicon(conn, file_path)
    if lexicon is not None:
        return lexicon[1], lexicon[0], BIAS_SOURCE_LEXICON
    terms = _fetch_bias_terms(conn, file_path)
    return terms, None, (BIAS_SOURCE_BIAS_TERMS if terms else None)


def _applied_lexicon_id(result: dict[str, Any], lexicon_id: int | None) -> int | None:
    """The complete body's lexiconId: the job's lexicon only when word-boosting
    actually ran (caps_applied.context_biasing true) — with its terms, as
    _job_bias chose them — else None."""
    if lexicon_id is None:
        return None
    caps = result.get("caps_applied")
    if not isinstance(caps, dict) or caps.get("context_biasing") is not True:
        return None
    return lexicon_id


def _clean_bias_terms(raw: list[Any] | None, book_dir: str) -> list[str] | None:
    """Strip the terms and drop blanks; None when nothing is left."""
    if not raw:
        return None

    terms = [t.strip() for t in raw if isinstance(t, str) and t.strip()]
    if not terms:
        return None

    log.info(
        "Loaded %d bias term(s) for book_dir=%r",
        len(terms),
        book_dir,
    )
    return terms


class _ClaimLost(Exception):
    """The job row is no longer claimed by this runner (the stale sweep re-pended
    it, or another claim took it over): this runner must not write its status.
    Not a failure of the job — the main loop leaves the row alone and keeps the
    checkpoint, so whoever holds the claim now can resume from it."""


def _mark_done(
    conn: _ApiConn, job_id: str, file_path: str, result: dict[str, Any]
) -> None:
    """
    Hand the finished transcript back: one POST /jobs/{id}/complete carrying
    the transcript (result keys: language, duration_seconds, speaker_count,
    segments, raw_text, + optional embedded_asin), the ASR provenance the Go
    worker stamps the asr recipe from (CONTRACT §1.9) and the run_metrics
    fields (§1.5); the server writes transcript + status + metrics in one
    transaction (file_path/checksum come from its job row).

    200 is success — alreadyDone included (an earlier commit of this very write
    landed); 409 → _ClaimLost. Transport errors and every status but
    400/413/422 (3xx/401/403/404 included) raise a transient _ApiError
    (TRANSIENT_DB), so _mark_done_with_retry retries them and, once spent,
    main() releases transiently and keeps the checkpoint; segments are
    serialized with allow_nan=False, so a NaN is a ValueError (permanent).
    """
    body = {
        "runner": conn.identity,
        "language": result["language"],
        "durationSeconds": result["duration_seconds"],
        "speakerCount": result.get("speaker_count"),
        "segments": result["segments"],
        "rawText": result["raw_text"],
        # A Nemotron transcript (§2.22) carries its own provenance; parakeet's
        # result has none of these keys.
        "modelName": result.get("model_name", ASR_MODEL_ID),
        "embeddedAsin": result.get("embedded_asin"),
        "asrModelSha256": result.get("asr_model_sha256", _ASR_MODEL_SHA256),
        "asrRunnerVersion": _provenance_runner_version(),
        "asrParams": result["asr_params"] if "asr_params" in result else _asr_params(),
        "metrics": _api_metrics(result),
        # The lexicon word-boosting ran with (main: _applied_lexicon_id), else
        # null; an older server ignores the key.
        "lexiconId": result.get("lexicon_id"),
    }
    status, doc = conn.request(
        "POST", _job_path(job_id, "complete"), body,
        timeout=API_COMPLETE_TIMEOUT_SECONDS, allow=(409,),
    )
    if status == 409:
        raise _ClaimLost(f"job {job_id} is no longer claimed by {conn.identity}")
    doc = doc if isinstance(doc, dict) else {}
    if doc.get("alreadyDone"):
        log.info("Job %s already done (an earlier commit landed)", job_id)
    else:
        log.info("Job %s marked done (file: %s)", job_id, file_path)
    if doc.get("metricsWritten") is False:
        log.warning("run_metrics not written for job %s (server-side, non-fatal)", job_id)
    else:
        log.debug("run_metrics sent with the transcript for job %s", job_id)


def _release_job(
    conn: _ApiConn,
    job_id: str,
    reason: str = "graceful shutdown",
) -> None:
    """
    Hand an in-flight job back to the queue on a graceful stop or a mid-job
    GPU yield (POST /jobs/{id}/release; `reason` is only logged).

    Same reset as the Go stale-claim recovery (CONTRACT §1.3) but immediate, so
    the job is not stranded in 'claimed' for STALE_JOB_TIMEOUT. The claim's
    attempt is refunded: an operator/service stop is not the job's fault, and
    repeated deploy restarts must not push a long book over the 3-attempt cap
    (a job that crashes the runner never reaches this path, so the cap still
    catches poison jobs). Guarded server-side on status + claimed_by so it
    never touches a job another runner (or the stale-claim sweep) has since
    taken over.

    Best-effort: a failure is logged and the stale-claim recovery remains the
    backstop.
    """
    def write(c: _ApiConn) -> Any:
        _, doc = c.request("POST", _job_path(job_id, "release"), {"runner": c.identity})
        return doc.get("released") if isinstance(doc, dict) else None

    try:
        released = _job_write(conn, f"release job {job_id}", write)
        if released is False:
            log.info("Job %s not released (%s): no longer claimed by this runner", job_id, reason)
        else:
            log.info("Job %s released back to pending (%s)", job_id, reason)
    except Exception as exc:  # noqa: BLE001 — the stale sweep is the backstop
        log.error("Failed to release job %s (%s): %s", job_id, reason, exc)


def _release_job_transient(conn: _ApiConn, job_id: str, error: str) -> None:
    """
    Release a job whose transient retries are exhausted (CONTRACT §1.3;
    POST /jobs/{id}/release-transient). Unlike _release_job the attempt is NOT
    refunded, so the 3-attempt cap still bounds a job that keeps failing
    transiently: the server sends it back to pending with the error recorded,
    or fails it when that claim used its last attempt. Retried once; if that
    fails too the Go stale sweep remains the backstop.
    """
    truncated = error[:MAX_ERROR_LEN]

    def write(c: _ApiConn) -> Any:
        _, doc = c.request(
            "POST", _job_path(job_id, "release-transient"),
            {"runner": c.identity, "error": truncated},
        )
        return doc.get("status") if isinstance(doc, dict) else None

    try:
        status = _job_write(conn, f"transient release of job {job_id}", write)
    except Exception as exc:  # noqa: BLE001 — the stale sweep is the backstop
        log.error("Failed to release job %s after a transient failure: %s", job_id, exc)
        return
    log.warning(
        "Job %s released after transient failure (now %s): %s",
        job_id,
        status or "unchanged — no longer claimed by this runner",
        truncated,
    )


def _mark_failed(conn: _ApiConn, job_id: str, error: str) -> None:
    """Mark a job as permanently failed (POST /jobs/{id}/fail) with a truncated
    error message."""
    truncated = error[:MAX_ERROR_LEN]

    def write(c: _ApiConn) -> None:
        c.request(
            "POST", _job_path(job_id, "fail"), {"runner": c.identity, "error": truncated}
        )

    try:
        _job_write(conn, f"mark job {job_id} failed", write)
        log.error("Job %s marked failed: %s", job_id, truncated)
    except Exception as exc:  # noqa: BLE001 — the stale sweep is the backstop
        log.error("Failed to mark job %s as failed: %s", job_id, exc)


# ---------------------------------------------------------------------------
# Transient vs permanent failures, retry with backoff (CONTRACT §1.3)
# ---------------------------------------------------------------------------

TRANSIENT_DB = "db"
TRANSIENT_OOM = "oom"
TRANSIENT_IO = "io"
TRANSIENT_TIMEOUT = "timeout"

# Windows network errors (WinError): 53 network path not found, 59 unexpected
# network error, 64 network name no longer available, 67 network name not
# found, 1231 network location unreachable.
_TRANSIENT_WINERRORS: frozenset[int] = frozenset({53, 59, 64, 67, 1231})
_TRANSIENT_ERRNOS: frozenset[int] = frozenset(
    getattr(errno, name)
    for name in (
        "ETIMEDOUT", "EHOSTUNREACH", "ENETUNREACH", "ENETDOWN", "ECONNRESET",
        "ECONNABORTED", "ECONNREFUSED", "EIO", "ESTALE", "EHOSTDOWN",
    )
    if hasattr(errno, name)
)
# ffmpeg/ffprobe stderr that means the READ failed, not the file: libav's
# AVERROR(EIO/ETIMEDOUT/ECONNRESET/...) strings and the Windows network texts.
_FFMPEG_TRANSIENT_RE = re.compile(
    r"input/output error|i/o error|connection (reset|timed out|refused)|timed out"
    r"|network (name|path|location)|host is (down|unreachable)|no route to host"
    r"|resource temporarily unavailable|stale file handle"
    r"|error number -(5|110|104|113|116) ",
    re.IGNORECASE,
)


SHARE_PROBE_TIMEOUT_SECONDS: float = 10.0
_share_probe: threading.Thread | None = None


def _books_share_reachable() -> bool:
    """Whether the books mount (BOOKS_MOUNT, a UNC share on Windows) answers.
    Distinguishes "file is missing" (permanent) from "share is down" (transient).

    It must list at least one entry, not merely exist: on Linux the mountpoint
    directory outlives a dropped NFS/SMB mount (isdir stays true, the dir is
    empty), and a books share is never legitimately empty. Only the first
    entry is read. On Windows a down UNC share fails the listing outright.

    The listing runs in a daemon thread bounded by SHARE_PROBE_TIMEOUT_SECONDS,
    so a hung NFS/SMB mount cannot stall the main loop (and with it the
    heartbeat and the GPU gate); a probe that is still hung from an earlier
    call answers "unreachable" without starting another thread.
    """
    global _share_probe
    if _share_probe is not None and _share_probe.is_alive():
        return False
    result: list[bool] = []

    def probe() -> None:
        try:
            with os.scandir(BOOKS_MOUNT) as it:
                result.append(next(it, None) is not None)
        except Exception:  # noqa: BLE001 — unreachable either way
            result.append(False)

    _share_probe = threading.Thread(target=probe, name="books-share-probe", daemon=True)
    _share_probe.start()
    _share_probe.join(SHARE_PROBE_TIMEOUT_SECONDS)
    if _share_probe.is_alive():
        log.warning("Books share probe of %s timed out after %.0f s", BOOKS_MOUNT, SHARE_PROBE_TIMEOUT_SECONDS)
        return False
    return bool(result and result[0])


def _exc_chain(exc: BaseException) -> list[BaseException]:
    """exc plus its __cause__/__context__ chain (bounded, cycle-safe)."""
    out: list[BaseException] = []
    cur: BaseException | None = exc
    while cur is not None and cur not in out and len(out) < 8:
        out.append(cur)
        cur = cur.__cause__ or cur.__context__
    return out


def _class_names(exc: BaseException) -> set[str]:
    return {k.__name__ for k in type(exc).__mro__}


def _subprocess_stderr(exc: BaseException) -> str:
    raw = getattr(exc, "stderr", None)
    if isinstance(raw, bytes):
        raw = raw.decode("utf-8", errors="replace")
    return raw if isinstance(raw, str) else ""


def _classify_failure(exc: BaseException) -> str | None:
    """
    Classify a job failure: a TRANSIENT_* kind (retry, then release the job to
    pending) or None (permanent: mark it failed). Matches by class NAME where the
    type lives in an optional dependency, so it needs no torch. Walks the cause
    chain (_audio_probe wraps ffprobe's error).

      db       a transient _ApiError: the control plane (a transport failure, or
               any HTTP status but 400/413/422 — those are permanent)
      oom      torch.cuda.OutOfMemoryError, or "CUDA out of memory" in the text
      timeout  an ffmpeg/ffprobe call outlived its timeout (TimeoutExpired)
      io       a network OSError (WinError 53/59/64/67/1231, ETIMEDOUT,
               EHOSTUNREACH, ECONNRESET, EIO, …), an ffmpeg/ffprobe I/O error,
               or any file/ffmpeg error while the books share is unreachable
    Everything else is permanent — including a missing file, a permission
    error or undecodable audio on a share that IS reachable.
    """
    chain = _exc_chain(exc)
    for e in chain:
        if isinstance(e, _ApiError):
            # A transport failure or any status but 400/413/422 (a 3xx
            # included) → the control plane is unreachable or misconfigured
            # (retry + backoff, checkpoint kept); those three mean the request
            # itself is bad → permanent. Checked first so the wrapped URLError
            # (an OSError) never reaches the books-share probe below.
            return TRANSIENT_DB if e.transient else None
        names = _class_names(e)
        if "OutOfMemoryError" in names or "CUDA out of memory" in str(e):
            return TRANSIENT_OOM
        if isinstance(e, subprocess.TimeoutExpired):
            return TRANSIENT_TIMEOUT
    for e in chain:
        if isinstance(e, OSError) and (
            getattr(e, "winerror", None) in _TRANSIENT_WINERRORS
            or e.errno in _TRANSIENT_ERRNOS
        ):
            return TRANSIENT_IO
        if isinstance(e, subprocess.CalledProcessError) and _FFMPEG_TRANSIENT_RE.search(
            _subprocess_stderr(e)
        ):
            return TRANSIENT_IO
    if any(isinstance(e, (OSError, subprocess.CalledProcessError)) for e in chain):
        return None if _books_share_reachable() else TRANSIENT_IO
    return None


def _failure_message(exc: BaseException) -> str:
    """The error text recorded on the job: str(exc), plus the tail of a failed
    ffmpeg's stderr (CalledProcessError's own text omits it)."""
    msg = str(exc) or type(exc).__name__
    if isinstance(exc, subprocess.CalledProcessError):
        tail = _subprocess_stderr(exc).strip()[-500:]
        if tail:
            msg = f"{msg}: {tail}"
    return msg


_jitter_rng = random.SystemRandom()
# Bound on backoff growth steps (and on the main loop's consecutive-transient
# counter, which only feeds _backoff_delay): far past any cap.
_MAX_BACKOFF_STEPS = 64


def _backoff_delay(attempt: int, cap: float | None = None) -> float:
    """Exponential backoff with jitter for retry number `attempt` (1-based):
    min(cap, BASE × FACTOR^(attempt-1)) × U(1-JITTER, 1+JITTER)."""
    cap = RETRY_MAX_SECONDS if cap is None else cap
    # Multiply up to the cap instead of RETRY_FACTOR ** n: a large attempt
    # count (or factor) can never overflow a float, and the loop is bounded.
    delay = RETRY_BASE_SECONDS
    for _ in range(min(max(0, attempt - 1), _MAX_BACKOFF_STEPS)):
        if delay >= cap:
            break
        delay *= RETRY_FACTOR
    delay = min(cap, delay)
    if RETRY_JITTER > 0:
        delay *= _jitter_rng.uniform(1 - RETRY_JITTER, 1 + RETRY_JITTER)
    return max(0.0, delay)


def _retry_wait(delay: float) -> None:
    """Sleep `delay` seconds unless a stop is requested; a stop raises
    _ShutdownInterrupt so the job is released, not failed."""
    if _shutdown.wait(delay):
        raise _ShutdownInterrupt(0)


def _free_cuda_memory() -> None:
    """After a CUDA OOM: drop garbage and return cached blocks to the driver.
    torch is looked up, never imported (tests and CPU hosts have none)."""
    gc.collect()
    torch = sys.modules.get("torch")
    try:
        if torch is not None and torch.cuda.is_available():
            torch.cuda.empty_cache()
    except Exception as exc:  # noqa: BLE001 — best-effort
        log.warning("torch.cuda.empty_cache() after OOM failed: %s", exc)


def _with_retries(what: str, fn: Any, *args: Any, **kwargs: Any) -> Any:
    """
    Call fn(*args, **kwargs), retrying transient failures in place (see
    _classify_failure): CUDA OOM up to RETRY_OOM_ATTEMPTS times after
    _free_cuda_memory (no sleep); I/O and timeouts up to RETRY_IO_ATTEMPTS times
    after a backoff. A permanent failure, an exhausted budget, or any other kind
    re-raises the last error for the caller (the main loop) to classify.
    """
    tries: dict[str, int] = {}
    while True:
        try:
            return fn(*args, **kwargs)
        except Exception as exc:
            kind = _classify_failure(exc)
            if kind not in (TRANSIENT_OOM, TRANSIENT_IO, TRANSIENT_TIMEOUT):
                raise
            budget = RETRY_OOM_ATTEMPTS if kind == TRANSIENT_OOM else RETRY_IO_ATTEMPTS
            n = tries[kind] = tries.get(kind, 0) + 1
            if n > budget:
                log.error("%s: transient %s error, %d retries exhausted: %s", what, kind, budget, exc)
                raise
            if kind == TRANSIENT_OOM:
                log.warning("%s: CUDA OOM — freeing cache, retry %d/%d", what, n, budget)
                _free_cuda_memory()
                continue
            delay = _backoff_delay(n)
            log.warning(
                "%s: transient %s error (%s) — retry %d/%d in %.0f s",
                what, kind, _failure_message(exc)[:300], n, budget, delay,
            )
            _retry_wait(delay)


def _mark_done_with_retry(
    conn: _ApiConn, job_id: str, file_path: str, result: dict[str, Any]
) -> None:
    """
    _mark_done, retrying a control-plane error (TRANSIENT_DB) up to
    RETRY_DB_ATTEMPTS times after a backoff, so a blip at the end of a
    multi-hour job does not throw the transcript away. A retry is safe even
    when the earlier request landed and only its response was lost: the
    server answers alreadyDone. Re-raises the last error when the budget is
    spent.
    """
    tries = 0
    while True:
        try:
            _mark_done(conn, job_id, file_path, result)
            return
        except Exception as exc:
            if _classify_failure(exc) != TRANSIENT_DB:
                raise
            tries += 1
            if tries > RETRY_DB_ATTEMPTS:
                log.error("Job %s: API error marking done, %d retries exhausted: %s",
                          job_id, RETRY_DB_ATTEMPTS, exc)
                raise
            delay = _backoff_delay(tries)
            log.warning("Job %s: API error marking done (%s) — retry %d/%d in %.0f s",
                        job_id, exc, tries, RETRY_DB_ATTEMPTS, delay)
            _retry_wait(delay)


def _ffmpeg_timeout(audio_seconds: float | None) -> float:
    """Timeout for one ffmpeg/ffprobe call over `audio_seconds` of audio."""
    scaled = FFMPEG_TIMEOUT_FACTOR * audio_seconds if audio_seconds else 0.0
    return max(FFMPEG_TIMEOUT_FLOOR_SECONDS, scaled)


def _run_ffmpeg(cmd: list[str], audio_seconds: float | None) -> None:
    """Run one ffmpeg command with a timeout, capturing stderr so a failure can
    be classified (_classify_failure) and recorded (_failure_message); the
    stderr of a failure is also logged, as it used to reach the service log."""
    try:
        subprocess.run(
            cmd,
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            encoding="utf-8",
            errors="replace",
            timeout=_ffmpeg_timeout(audio_seconds),
        )
    except subprocess.CalledProcessError as exc:
        log.warning("ffmpeg failed (exit %s): %s", exc.returncode,
                    _subprocess_stderr(exc).strip()[-500:] or "(no stderr)")
        raise


# ---------------------------------------------------------------------------
# Audio probe helper (duration + format metadata — single ffprobe call)
# ---------------------------------------------------------------------------


def _sanitize_probe_text(value: Any, max_len: int) -> str:
    """
    Sanitize a free-text ffprobe field (codec_name/format_name) for safe logging
    and DB storage.

    ffprobe JSON is derived from an untrusted, producer-supplied audio file, so
    these fields could carry control characters (newlines/CR → log-forging or
    DB-injection-style noise) or be unboundedly long. We replace any control
    character (incl. \\n, \\r, \\t) with a space and truncate to ``max_len``.
    This never fails the probe — bad input is sanitized, not rejected.
    """
    text = str(value or "")
    cleaned = "".join(" " if ord(ch) < 0x20 or ord(ch) == 0x7F else ch for ch in text)
    cleaned = cleaned.strip()
    if len(cleaned) > max_len:
        cleaned = cleaned[:max_len]
    if cleaned != text:
        log.warning(
            "Sanitized suspicious ffprobe field (control chars or overlength): %r -> %r",
            text[:120],
            cleaned,
        )
    return cleaned


def _probe_stderr(stderr: Any) -> str:
    """ffprobe's stderr, trimmed for an error message (or a placeholder)."""
    text = stderr.strip() if isinstance(stderr, str) else ""
    return text[:500] if text else "(no stderr)"


def _audio_probe(audio_path: Path) -> dict[str, Any]:
    """
    Return audio metadata via a single ffprobe call.

    Returned dict keys:
        duration       float   — seconds
        channels       int     — number of audio channels (1=mono, 2=stereo, …)
        sample_rate    int     — samples per second (e.g. 44100)
        codec_name     str     — codec short name (e.g. "aac", "mp3", "pcm_s16le")
        format_name    str     — container format (e.g. "mov,mp4,m4a,3gp,3g2,mj2")
        size_bytes     int     — file size in bytes (from format.size)
    """
    # ffprobe writes its JSON as UTF-8 on every platform. Decode it as such
    # (errors="replace": a stray invalid byte in a tag must not fail the job);
    # text=True alone decodes with the locale code page — cp1252 on Windows —
    # which cannot decode bytes such as 0x9D (the tail of UTF-8 U+201D, a
    # closing curly quote in a title tag). On Windows that decode happens in
    # subprocess's reader thread, whose exception is swallowed, leaving stdout
    # None and failing the job as json.loads(None).
    #
    # "-v error" (not "quiet") so a failure explains itself on stderr.
    try:
        result = subprocess.run(
            [
                "ffprobe",
                "-v", "error",
                "-print_format", "json",
                "-show_format",
                "-show_streams",
                "-select_streams", "a:0",  # first audio stream only
                str(audio_path),
            ],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=True,
            timeout=_ffmpeg_timeout(None),
        )
    except subprocess.CalledProcessError as exc:
        raise RuntimeError(
            f"ffprobe failed (exit {exc.returncode}) on {str(audio_path)!r}: "
            f"{_probe_stderr(exc.stderr)}"
        ) from exc
    if not result.stdout or not result.stdout.strip():
        raise RuntimeError(
            f"ffprobe produced no output for {str(audio_path)!r}: "
            f"{_probe_stderr(getattr(result, 'stderr', None))}"
        )
    try:
        data = json.loads(result.stdout)
    except ValueError as exc:
        raise RuntimeError(
            f"ffprobe output for {str(audio_path)!r} is not valid JSON ({exc}): "
            f"{_probe_stderr(getattr(result, 'stderr', None))}"
        ) from exc

    fmt = data.get("format", {})
    streams = data.get("streams", [{}])
    stream = streams[0] if streams else {}

    duration = float(fmt.get("duration") or stream.get("duration") or 0.0)
    channels = int(stream.get("channels") or 1)
    sample_rate = int(stream.get("sample_rate") or 0)
    # codec_name/format_name are free-text fields from untrusted ffprobe JSON
    # (the audio file is producer-supplied). Sanitize before they reach logs or
    # the DB: strip control characters (newlines/CR/etc. → log/DB injection) and
    # truncate to a sane length. Don't fail the probe on suspicious input —
    # sanitize and continue (warn if anything was changed).
    codec_name = _sanitize_probe_text(stream.get("codec_name"), max_len=50)
    format_name = _sanitize_probe_text(fmt.get("format_name"), max_len=100)
    size_bytes = int(fmt.get("size") or 0)

    return {
        "duration": duration,
        "channels": channels,
        "sample_rate": sample_rate,
        "codec_name": codec_name,
        "format_name": format_name,
        "size_bytes": size_bytes,
        "embedded_asin": _extract_embedded_asin(data),
    }


# ---------------------------------------------------------------------------
# Embedded ASIN tag (CONTRACT §1.6 — the third ASIN source)
# ---------------------------------------------------------------------------

# Tag names (after normalisation, see _asin_tag_name) that carry an Audible ASIN.
# ffprobe exposes an MP4 freeform atom as its bare name ("ASIN"), or with its
# mean prefix ("----:com.apple.iTunes:ASIN"); an ID3 TXXX frame as its
# description ("ASIN", "AUDIBLE_ASIN"). Libation/tone write AUDIBLE_ASIN.
_ASIN_TAG_NAMES: frozenset[str] = frozenset({"ASIN", "AUDIBLE_ASIN", "AUDIBLEASIN"})

# The catalogue-id shapes earmark accepts as an ASIN — the same alternation as
# the Go side's library.asinIDPattern: an Audible "B0" id, an ISBN-10 with an X
# check digit, or an all-digit id of 6+ digits.
_ASIN_VALUE_RE = re.compile(r"B0[0-9A-Z]{8}|[0-9]{9}X|[0-9]{6,}")


def _asin_tag_name(key: str) -> str:
    """Normalise an ffprobe tag key: drop a freeform "----:<mean>:" prefix
    (and any "iTunes:"-style namespace), upper-case."""
    name = key.rsplit(":", 1)[-1] if ":" in key else key
    return name.strip().upper()


def _extract_embedded_asin(probe: dict[str, Any]) -> str | None:
    """
    Return the ASIN tag embedded in the audio, or None.

    Looks in the container (format) tags first, then the selected audio
    stream's tags. Tag VALUES are producer-supplied, so only a value with a
    catalogue-id shape is returned (upper-cased, whitespace stripped);
    anything else ("N/A", a URL, free text) is ignored rather than reported.
    """
    sources: list[Any] = [(probe.get("format") or {}).get("tags")]
    for stream in probe.get("streams") or []:
        if isinstance(stream, dict):
            sources.append(stream.get("tags"))
    for tags in sources:
        if not isinstance(tags, dict):
            continue
        for key, value in tags.items():
            if not isinstance(key, str) or _asin_tag_name(key) not in _ASIN_TAG_NAMES:
                continue
            if not isinstance(value, str):
                continue
            candidate = value.strip().upper()
            if _ASIN_VALUE_RE.fullmatch(candidate):
                return candidate
    return None


# ---------------------------------------------------------------------------
# ASR provenance (CONTRACT §1.9): the .nemo sha256 + parameters the Go side
# builds the asr recipe from.
# ---------------------------------------------------------------------------

# path → sha256 hex. A model file is multi-GB and immutable for the life of the
# process, so it is hashed at most once per process.
_SHA256_CACHE: dict[str, str] = {}
_SHA256_BLOCK: int = 8 * 1024 * 1024

# Set by the provider's load(): the sha256 of the model file it loaded, or
# None when it cannot be located (the asr recipe then has no model_revision).
_ASR_MODEL_SHA256: str | None = None


def _file_sha256(path: Path) -> str:
    """sha256 of *path*, streamed in 8 MiB blocks and cached per process."""
    key = str(path)
    cached = _SHA256_CACHE.get(key)
    if cached is not None:
        return cached
    h = hashlib.sha256()
    with open(path, "rb") as f:
        while True:
            block = f.read(_SHA256_BLOCK)
            if not block:
                break
            h.update(block)
    digest = h.hexdigest()
    _SHA256_CACHE[key] = digest
    return digest


def _resolve_nemo_path(model_id: str) -> Path | None:
    """
    Locate the .nemo file behind *model_id* in the local Hugging Face cache,
    the way NeMo's from_pretrained does: try_to_load_from_cache(repo_id,
    "<model name>.nemo"). Cache-only — never a network call. Returns None
    when it is not cached there (e.g. an NGC-hosted model, or a repo without
    a .nemo, which NeMo keeps in its own cache); the recipe then has no
    model_revision.
    """
    filename = model_id.rsplit("/", 1)[-1] + ".nemo"
    try:
        from huggingface_hub import try_to_load_from_cache  # type: ignore[import]

        found = try_to_load_from_cache(repo_id=model_id, filename=filename)
    except Exception as exc:  # noqa: BLE001 — provenance is best-effort
        log.warning("cannot look up %s for %s in the HF cache: %s", filename, model_id, exc)
        return None
    # try_to_load_from_cache returns a path str, None (unknown), or a
    # "cached as missing" sentinel object.
    if not isinstance(found, str):
        log.warning("%s for %s is not in the HF cache", filename, model_id)
        return None
    return Path(found)


def _model_sha256(model_id: str) -> str | None:
    """sha256 of the .nemo file for *model_id*, or None when unavailable."""
    path = _resolve_nemo_path(model_id)
    if path is None:
        return None
    try:
        digest = _file_sha256(path)
    except OSError as exc:
        log.warning("cannot hash %s: %s", path, exc)
        return None
    log.info("ASR model %s: %s sha256=%s", model_id, path.name, digest)
    return digest


def _provenance_runner_version() -> str | None:
    """
    The runner version recorded as the asr recipe's code_version, or None when
    the runner cannot tell its own version ("unknown"): earmark never stamps a
    recipe it would have to invent (CONTRACT §1.9), so such rows stay unstamped.
    """
    v = RUNNER_VERSION.strip()
    if not v or v == "unknown":
        return None
    return v


def _asr_params() -> dict[str, Any]:
    """
    The runner settings that shape transcript output — the asr recipe's
    params (CONTRACT §1.9). Configuration only: per-job facts (whether this
    book had bias terms) are inputs, not recipe.
    """
    params: dict[str, Any] = {
        "backend": ASR_BACKEND,
        "compute_type": ASR_COMPUTE_TYPE,
        "chunk_threshold_seconds": CHUNK_THRESHOLD_SECONDS,
        "chunk_window_seconds": CHUNK_WINDOW_SECONDS,
        "chunk_overlap_seconds": CHUNK_OVERLAP_SECONDS,
        "segment_gap_seconds": SEGMENT_GAP_SECONDS,
        "segment_max_seconds": SEGMENT_MAX_SECONDS,
        "segment_max_words": SEGMENT_MAX_WORDS,
        "diarize": ASR_DIARIZE,
        "biasing_enabled": ASR_BIASING_ENABLED,
        "language": TRANSCRIPT_LANGUAGE,
    }
    if ASR_BIASING_ENABLED:
        params["biasing_alpha"] = ASR_BIASING_ALPHA
    return params


def _audio_duration(audio_path: Path) -> float:
    """Return duration in seconds. Thin wrapper over _audio_probe for back-compat."""
    return _audio_probe(audio_path)["duration"]


# ---------------------------------------------------------------------------
# NeMo helpers (module-level, called by NeMoParakeetProvider)
# ---------------------------------------------------------------------------


def _to_mono_wav(audio_path: Path, audio_seconds: float | None = None) -> Path:
    """
    Downmix any audio file to a 16 kHz mono WAV in a temp file and return its
    path.  The caller is responsible for deleting it (use a try/finally).

    This is the canonical ffmpeg downmix call shared by:
      - the single-pass path (stereo crash fix: NeMo crashes on multi-channel
        input with shape [1, C, N] where C > 1; must be [1, 1, N] mono), and
      - _cut_window (each chunk window also runs through this conversion so
        both paths emit identically-normalised audio to the model).

    ``-ac 1`` forces mono downmix; ``-ar 16000`` resamples to 16 kHz (the
    sample rate Parakeet-TDT was trained on).  Using ``-y`` (overwrite) is safe
    because the target is a fresh temp file. ``audio_seconds`` (the file's
    duration) scales the ffmpeg timeout (_ffmpeg_timeout).
    """
    fd, tmp = tempfile.mkstemp(
        prefix="asr-mono-", suffix=".wav", dir=RUNNER_TMP_DIR
    )
    os.close(fd)
    try:
        _run_ffmpeg(
            [
                "ffmpeg", "-y", "-loglevel", "error",
                "-i", str(audio_path),
                "-ac", "1",
                "-ar", "16000",
                tmp,
            ],
            audio_seconds,
        )
    except BaseException:
        # ffmpeg failed (or was interrupted) — the temp file would otherwise
        # leak because the caller's finally only runs once we return the path.
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise
    return Path(tmp)


def _mean_word_confidence(segments: list[dict[str, Any]]) -> float | None:
    """
    Mean of per-word ``score`` across all segments, or None when the model emits
    no per-word confidence.

    CONTRACT §1.5 / §2.13: ``mean_word_confidence`` is written only when the model
    produces per-word scores; NULL ("unknown") otherwise. NeMo Parakeet-TDT does
    NOT emit alignment confidence — every word's ``score`` is None (see
    _build_segments) — so this returns None for the current backend. The
    computation is generic so a future scoring backend reusing this code path
    populates the column automatically.
    """
    scores = [
        w["score"]
        for seg in segments
        for w in seg.get("words", [])
        if w.get("score") is not None
    ]
    if not scores:
        return None
    return sum(scores) / len(scores)


def _build_capability_descriptor(
    segments: list[dict[str, Any]],
    speaker_count: int | None,
    *,
    requested_biasing: bool,
    applied_biasing: bool,
    requested_diarization: bool,
    bias_source: str | None = None,
) -> dict[str, Any]:
    """
    Derive the CONTRACT §2.13 backend descriptor (caps_applied, caps_requested,
    caps_skipped_reason, mean_word_confidence) from the ACTUAL run, not assumptions.

    Capability truth for NeMo Parakeet-TDT (established from this module's code):
      - word_timestamps   APPLIED: Parakeet-TDT emits native per-word timestamps
        (_build_segments builds words[] with start/end); always requested
        (asr_model.transcribe(..., timestamps=True) on every path).
      - context_biasing   APPLIED iff word-boosting actually ran this job
        (provider's ``active_terms`` = terms present AND ASR_BIASING_ENABLED);
        REQUESTED iff the job had non-empty terms — the book's lexicon asr_terms,
        else its bias_terms (_job_bias). requested-but-not-applied →
        caps_skipped_reason (e.g. ASR_BIASING_ENABLED is off), naming the
        terms' source (``bias_source``, BIAS_SOURCE_*: "lexicon terms" or
        "bias terms").
      - diarization       APPLIED iff Sortformer ran AND produced speakers
        (speaker_count not None); REQUESTED iff ASR_DIARIZE.
      - confidence_scores APPLIED is always false — the TDT decoder emits no
        per-word alignment confidence (every words[].score is None). Phase 1 never
        *requests* it, so no skipped-reason is recorded.
      - language_detection APPLIED is always false — Parakeet-TDT is fixed-English
        ("en"), not auto-detected. Not requested in Phase 1.

    caps_requested only carries keys the job actually asked for (omitted = not
    requested, per §2.13). caps_skipped_reason only carries requested-but-declined
    keys.
    """
    word_timestamps_applied = any(seg.get("words") for seg in segments)
    diarization_applied = requested_diarization and speaker_count is not None

    caps_applied: dict[str, bool] = {
        "word_timestamps": word_timestamps_applied,
        "context_biasing": applied_biasing,
        "diarization": diarization_applied,
        "confidence_scores": False,  # TDT decoder emits no per-word confidence
        "language_detection": False,  # fixed-English, not auto-detected
    }

    # caps_requested: only keys the job asked for. word_timestamps is requested on
    # every job (timestamps=True is unconditional). context_biasing/diarization are
    # per-job. confidence_scores / language_detection are not requested in Phase 1.
    caps_requested: dict[str, bool] = {"word_timestamps": True}
    if requested_biasing:
        caps_requested["context_biasing"] = True
    if requested_diarization:
        caps_requested["diarization"] = True

    # caps_skipped_reason: requested-but-not-applied keys → short reason.
    caps_skipped_reason: dict[str, str] = {}
    if requested_biasing and not applied_biasing:
        # Name the terms' source (_job_bias): the lexicon's or the bias_terms.
        terms = "lexicon terms" if bias_source == BIAS_SOURCE_LEXICON else "bias terms"
        if not ASR_BIASING_ENABLED:
            caps_skipped_reason["context_biasing"] = (
                f"ASR_BIASING_ENABLED is off; {terms} present but boosting disabled"
            )
        else:
            caps_skipped_reason["context_biasing"] = (
                f"{terms} could not be applied this run"
            )
    if requested_diarization and not diarization_applied:
        caps_skipped_reason["diarization"] = (
            "diarization requested but no speakers were assigned"
        )

    return {
        "asr_family": ASR_FAMILY,
        "asr_runtime": ASR_RUNTIME,
        "caps_applied": caps_applied,
        "caps_requested": caps_requested,
        # Omit the column entirely (→ NULL) when no requested cap was skipped, so
        # the dashboard's honest-degradation tooltip only fires on real skips.
        "caps_skipped_reason": caps_skipped_reason or None,
        "mean_word_confidence": _mean_word_confidence(segments),
    }


def _transcribe_file(
    audio_path: Path,
    asr_model: Any,
    diarize_model: Any | None,
    *,
    requested_biasing: bool = False,
    applied_biasing: bool = False,
    bias_source: str | None = None,
) -> dict[str, Any]:
    """
    Run NeMo Parakeet-TDT on one audio file.

    Returns a dict matching the transcript shape in CONTRACT.md §1.2.1:
      language, duration_seconds, speaker_count, segments, raw_text

    plus runner-side metrics fields (see run_metrics table in CONTRACT.md §1.5):
      transcribe_started_at, transcribe_finished_at, chunked, n_windows,
      char_count, word_count, segment_count, audio_channels, audio_sample_rate,
      audio_codec, audio_format, audio_bytes

    and the §2.13 backend descriptor:
      asr_family, asr_runtime, caps_applied, caps_requested,
      caps_skipped_reason, mean_word_confidence

    Parakeet-TDT emits native word-level timestamps — no separate alignment
    stage is needed (the WhisperX wav2vec alignment step is eliminated).

    score is always null: Parakeet-TDT (TDT decoder) does not produce
    per-word alignment confidence scores. CONTRACT.md §1.2.1 explicitly
    permits null for score.

    ``requested_biasing`` / ``applied_biasing`` are passed by the provider so the
    capability descriptor records what was asked for vs what actually ran:
    requested = the book had non-empty bias_terms; applied = boosting was actually
    applied to the model this job. They default false for the plain/back-compat
    call path. ``bias_source`` (BIAS_SOURCE_*) only names the terms in
    caps_skipped_reason.
    """
    log.info("Transcribing %s", audio_path)

    # Single ffprobe call: duration AND format metadata (channels, sample_rate,
    # codec, format, size) — used for both the threshold decision and run_metrics.
    probe = _with_retries("ffprobe", _audio_probe, audio_path)
    duration_seconds = probe["duration"]
    log.info(
        "Audio duration: %.1f s  channels=%d  sample_rate=%d  codec=%s",
        duration_seconds,
        probe["channels"],
        probe["sample_rate"],
        probe["codec_name"],
    )

    # Single-pass vs chunked inference (threshold + VRAM rationale documented
    # at CHUNK_THRESHOLD_SECONDS). Files at/under the threshold transcribe in one
    # pass; longer files take the split-and-stitch chunked path to stay within
    # VRAM (single-pass OOMs above ~18 min on the 32 GB 5090).
    #   - timestamps=True is supported for TDT models in NeMo 2.7 (verified).
    #   - batch_size=1 is safe; activation memory, not batch, is the limiter.

    # transcribe_started_at/finished_at define a TOTAL transcription wall-clock
    # that INCLUDES audio preprocessing (ffmpeg downmix on the single-pass path,
    # per-window cuts on the chunked path), not model-inference-only. The chunked
    # path inherently measures this — it interleaves _cut_window + inference in a
    # loop, so there is no clean inference-only boundary to isolate. We deliberately
    # start the single-pass clock here, BEFORE _to_mono_wav, so both paths report
    # the same metric definition. Keep this consistent with CONTRACT §1.5.
    transcribe_started_at = datetime.now(timezone.utc)

    if duration_seconds <= CHUNK_THRESHOLD_SECONDS:
        # Single-pass path: downmix to 16 kHz mono first.
        # NeMo Parakeet-TDT crashes with "Input shape … torch.Size([1, 2, N])"
        # when given a stereo (or any multi-channel) file directly. The chunked
        # path is immune because _cut_window always runs ffmpeg -ac 1 -ar 16000.
        # Fix: convert via _to_mono_wav so the model always receives shape [1, 1, N].
        hypotheses = _with_retries(
            "single-pass", _transcribe_single_pass, asr_model, audio_path, duration_seconds
        )
        chunked = False
        n_windows = 1
    else:
        log.info(
            "File exceeds %.0f s threshold — using split-and-stitch chunked "
            "inference",
            CHUNK_THRESHOLD_SECONDS,
        )
        hypotheses, n_windows = _transcribe_chunked(asr_model, audio_path, duration_seconds)
        chunked = True

    transcribe_finished_at = datetime.now(timezone.utc)

    # NeMo transcribe() returns a list of Hypothesis objects (one per file).
    # MUST VERIFY ON THE GPU HOST: the Hypothesis attribute names below.
    # In NeMo 2.7, Hypothesis.text is the transcript string.
    # Hypothesis.timestamp is a dict with keys 'word' and 'segment', each
    # a list of dicts.  The exact key names may vary — check nemo source:
    #   nemo/collections/asr/parts/utils/rnnt_utils.py  (Hypothesis dataclass)
    if not hypotheses:
        raise RuntimeError("NeMo transcribe() returned empty hypotheses list")

    hyp = hypotheses[0]

    # Build contract-compliant output from NeMo hypothesis.
    segments, speaker_count = _build_segments(hyp, diarize_model, audio_path)

    raw_text = " ".join(seg["text"].strip() for seg in segments)

    # Compute text statistics for run_metrics.
    word_count = sum(len(seg.get("words", [])) for seg in segments)
    char_count = len(raw_text)
    segment_count = len(segments)

    # CONTRACT §2.13 backend descriptor — what this run actually did vs requested.
    descriptor = _build_capability_descriptor(
        segments,
        speaker_count,
        requested_biasing=requested_biasing,
        applied_biasing=applied_biasing,
        requested_diarization=ASR_DIARIZE,
        bias_source=bias_source,
    )

    return {
        # CONTRACT §1.2.1 transcript fields
        "language": TRANSCRIPT_LANGUAGE,
        "duration_seconds": duration_seconds,
        "speaker_count": speaker_count,
        "segments": segments,
        "raw_text": raw_text,
        # run_metrics fields (CONTRACT §1.5)
        "transcribe_started_at": transcribe_started_at,
        "transcribe_finished_at": transcribe_finished_at,
        "chunked": chunked,
        "n_windows": n_windows,
        "char_count": char_count,
        "word_count": word_count,
        "segment_count": segment_count,
        "audio_channels": probe["channels"],
        "audio_sample_rate": probe["sample_rate"],
        "audio_codec": probe["codec_name"],
        "audio_format": probe["format_name"],
        "audio_bytes": probe["size_bytes"],
        # transcripts.embedded_asin (CONTRACT §1.6)
        "embedded_asin": probe.get("embedded_asin"),
        # run_metrics §2.13 backend descriptor
        **descriptor,
    }


# ---------------------------------------------------------------------------
# Resume from the last finished window (CONTRACT §1.3 "Resume checkpoints")
# ---------------------------------------------------------------------------

_CHECKPOINT_FORMAT = 1


class _JobContext:
    """
    What the chunked path needs to know about the job it is running, set by
    main() around provider.transcribe() (the ASRProvider seam stays unchanged):
    the job id + DB file_path (checkpoint key and fingerprint), the bias terms
    applied (they change the words), and `should_yield`, which returns a reason
    when the GPU park gate closed mid-job, else None.
    """

    def __init__(
        self,
        job_id: str,
        file_path: str,
        bias_terms: list[str] | None = None,
        should_yield: Any = None,
        checksum: str | None = None,
    ) -> None:
        self.job_id = job_id
        self.file_path = file_path
        self.bias_terms = bias_terms
        self.should_yield = should_yield
        # The job's content checksum (transcription_jobs.checksum): a same-size,
        # same-mtime replacement of the file still invalidates its checkpoint.
        self.checksum = checksum
        # Set by the heartbeat thread when the row is no longer claimed by this
        # runner; the chunked path stops at its next window.
        self.claim_lost = threading.Event()


# The job main() is transcribing, or None (direct calls, tests, self-check).
_active_job: _JobContext | None = None


def _checkpoint_path(job_id: str) -> Path | None:
    if CHECKPOINT_DIR is None:
        return None
    safe = re.sub(r"[^A-Za-z0-9_.-]", "_", job_id)[:100]
    return CHECKPOINT_DIR / f"job-{safe}.json"


def _checkpoint_fingerprint(ctx: _JobContext, audio_path: Path) -> dict[str, Any] | None:
    """
    Everything that, if changed, makes saved windows wrong for this run: the
    source file (path, size, mtime), the model and dtype, the backend, the
    window geometry, the runner version and the bias terms. None when the file
    cannot be stat'ed (no checkpoint then — never a failed job).
    """
    try:
        st = os.stat(audio_path)
    except OSError as exc:
        log.warning("checkpoint disabled for job %s: cannot stat %s: %s", ctx.job_id, audio_path, exc)
        return None
    bias = None
    if ctx.bias_terms:
        bias = hashlib.sha256("\n".join(sorted(ctx.bias_terms)).encode("utf-8")).hexdigest()
    return {
        "file_path": ctx.file_path,
        "size": st.st_size,
        "mtime": int(st.st_mtime),
        "backend": ASR_BACKEND,
        "model": ASR_MODEL_ID,
        "compute_type": ASR_COMPUTE_TYPE,
        "window_seconds": CHUNK_WINDOW_SECONDS,
        "overlap_seconds": CHUNK_OVERLAP_SECONDS,
        "runner_version": RUNNER_VERSION,
        "bias_terms_sha256": bias,
        "checksum": ctx.checksum,
        # New weights under the same ASR_MODEL id must not mix into old windows.
        "model_sha256": _ASR_MODEL_SHA256,
        # Everything else that shapes the output (dtype, geometry, biasing alpha…).
        "asr_params": _asr_params(),
    }


def _json_default(value: Any) -> Any:
    """json.dumps fallback for model output scalars (numpy / torch .item())."""
    item = getattr(value, "item", None)
    if callable(item):
        return item()
    return str(value)


class _Checkpoint:
    """
    One job's local resume state: the stitched words + segments of every
    finished window and the offset of the next window, saved atomically
    (temp file + fsync + os.replace) after each window, so an interrupted job —
    a mid-job yield, a stop, a crash, an exhausted transient retry — restarts
    at its next window instead of at 0 s. Keyed by job id and invalidated by
    its fingerprint. Purely local and best-effort: any checkpoint I/O failure
    logs and turns checkpointing off for the job, never fails it. The
    transcript is still written once, at the end (chunking runs Go-side on it).
    """

    def __init__(self, path: Path, job_id: str, fingerprint: dict[str, Any]) -> None:
        self.path = path
        self.job_id = job_id
        self.fields = fingerprint
        self.digest = hashlib.sha256(
            json.dumps(fingerprint, sort_keys=True).encode("utf-8")
        ).hexdigest()
        self.enabled = True

    def load(self) -> tuple[float, int, list[dict[str, Any]], list[dict[str, Any]]] | None:
        """(next_offset, next_win_idx, words, segments) from a valid checkpoint,
        else None. A stale or unreadable one is deleted."""
        try:
            raw = self.path.read_text(encoding="utf-8")
        except FileNotFoundError:
            return None
        except OSError as exc:
            log.warning("checkpoint %s unreadable (%s) — starting job %s from 0 s", self.path, exc, self.job_id)
            return None
        try:
            data = json.loads(raw)
            if data.get("format") != _CHECKPOINT_FORMAT or data.get("fingerprint") != self.digest:
                log.info("checkpoint for job %s does not match this run — discarding", self.job_id)
                self.delete()
                return None
            state = (
                float(data["next_offset"]),
                int(data["next_win_idx"]),
                list(data["words"]),
                list(data["segments"]),
            )
        except (ValueError, KeyError, TypeError, AttributeError) as exc:
            log.warning("checkpoint for job %s is corrupt (%s) — discarding", self.job_id, exc)
            self.delete()
            return None
        return state

    def save(
        self,
        next_offset: float,
        next_win_idx: int,
        words: list[dict[str, Any]],
        segments: list[dict[str, Any]],
    ) -> None:
        if not self.enabled:
            return
        payload = {
            "format": _CHECKPOINT_FORMAT,
            "fingerprint": self.digest,
            "fields": self.fields,
            "job_id": self.job_id,
            "next_offset": next_offset,
            "next_win_idx": next_win_idx,
            "saved_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "words": words,
            "segments": segments,
        }
        tmp: str | None = None
        try:
            fd, tmp = tempfile.mkstemp(prefix=self.path.name + ".", suffix=".tmp", dir=self.path.parent)
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                json.dump(payload, fh, default=_json_default)
                fh.flush()
                os.fsync(fh.fileno())
            os.replace(tmp, self.path)
            tmp = None
        except Exception as exc:  # noqa: BLE001 — never fail a job over its checkpoint
            log.warning("checkpoint save failed for job %s (%s) — resume off for this job", self.job_id, exc)
            self.enabled = False
        finally:
            if tmp is not None:
                try:
                    os.unlink(tmp)
                except OSError:
                    pass

    def delete(self) -> None:
        try:
            self.path.unlink()
        except FileNotFoundError:
            pass
        except OSError as exc:
            log.warning("cannot delete checkpoint %s: %s", self.path, exc)


def _open_checkpoint(audio_path: Path) -> _Checkpoint | None:
    """The checkpoint for the job main() is running, or None (no job context,
    resume disabled, or the file cannot be fingerprinted)."""
    ctx = _active_job
    if ctx is None:
        return None
    path = _checkpoint_path(ctx.job_id)
    if path is None:
        return None
    fingerprint = _checkpoint_fingerprint(ctx, audio_path)
    if fingerprint is None:
        return None
    return _Checkpoint(path, ctx.job_id, fingerprint)


def _delete_checkpoint(job_id: str) -> None:
    path = _checkpoint_path(job_id)
    if path is not None:
        _Checkpoint(path, job_id, {}).delete()


def _init_checkpoint_dir(now: float | None = None) -> None:
    """
    Startup: create CHECKPOINT_DIR, and prune checkpoints (and orphaned temp
    files) older than 7 days — jobs that were finished elsewhere, requeued or
    abandoned. A directory that cannot be created disables resume.
    """
    global CHECKPOINT_DIR
    if CHECKPOINT_DIR is None:
        log.info("resume checkpoints disabled (RUNNER_CHECKPOINT_DIR=off)")
        return
    try:
        CHECKPOINT_DIR.mkdir(parents=True, exist_ok=True)
        if not os.access(CHECKPOINT_DIR, os.W_OK):
            raise PermissionError(f"{CHECKPOINT_DIR} is not writable")
    except OSError as exc:
        log.warning("resume checkpoints disabled: %s", exc)
        CHECKPOINT_DIR = None
        return
    cutoff = (time.time() if now is None else now) - CHECKPOINT_MAX_AGE_SECONDS
    pruned = 0
    for entry in CHECKPOINT_DIR.glob("job-*"):
        try:
            if entry.is_file() and entry.stat().st_mtime < cutoff:
                entry.unlink()
                pruned += 1
        except OSError as exc:
            log.warning("cannot prune checkpoint %s: %s", entry, exc)
    log.info("resume checkpoints in %s (pruned %d older than 7 days)", CHECKPOINT_DIR, pruned)


def _maybe_yield_mid_job() -> None:
    """Between windows: when the park gate closed (CONTRACT §1.4), stop the job
    here — its checkpoint already holds every finished window — by raising
    _YieldInterrupt. A failing gate read keeps working (fail open)."""
    ctx = _active_job
    if ctx is None or ctx.should_yield is None:
        return
    try:
        reason = ctx.should_yield()
    except Exception as exc:  # noqa: BLE001 — a gate read must not fail the job
        log.debug("mid-job yield check failed (%s) — continuing", exc)
        return
    if reason:
        log.info("Job %s: GPU park gate closed mid-job (%s) — yielding after this window", ctx.job_id, reason)
        raise _YieldInterrupt(reason)


def _transcribe_single_pass(asr_model: Any, audio_path: Path, duration_seconds: float) -> Any:
    """Downmix + transcribe a file at/under the chunk threshold in one pass
    (one retryable unit for _with_retries)."""
    mono_path = _to_mono_wav(audio_path, audio_seconds=duration_seconds)
    try:
        return asr_model.transcribe(
            [str(mono_path)],
            batch_size=1,
            timestamps=True,
        )
    finally:
        try:
            mono_path.unlink()
        except OSError:
            pass


class _StitchedHypothesis:
    """
    Minimal stand-in for a NeMo Hypothesis, carrying exactly the two attributes
    the downstream code reads: ``.text`` and ``.timestamp`` (a dict with 'word'
    and 'segment' lists). This lets the split-and-stitch chunked path return the
    same object shape as ``model.transcribe(timestamps=True)`` so
    ``_build_segments`` consumes it identically.
    """

    def __init__(
        self,
        text: str,
        word_ts: list[dict[str, Any]],
        segment_ts: list[dict[str, Any]],
    ) -> None:
        self.text = text
        self.timestamp = {"word": word_ts, "segment": segment_ts}


def _offset_timestamps(
    entries: list[dict[str, Any]],
    offset: float,
    keep_start: float,
    keep_end: float | None,
) -> list[dict[str, Any]]:
    """
    Shift one window's per-window-relative timestamp entries to absolute file
    time and drop entries outside this window's "core" range.

    Pure function (no NeMo/torch) so it is unit-testable off-hardware.

    Args:
        entries:    list of {'word'|'segment': str, 'start': float, 'end': float}
                    with times relative to the start of this window's clip.
        offset:     absolute file time (s) of this window's clip start.
        keep_start: window-relative start (s) of the core range to keep. Entries
                    starting before this (i.e. inside the leading overlap that
                    the previous window already owns) are dropped.
        keep_end:   window-relative end (s) of the core range, or None to keep
                    everything to the end of the clip (used for the final
                    window, whose trailing overlap is real audio, not overlap).

    Returns the kept entries with 'start'/'end' rebased to absolute file time.
    """
    out: list[dict[str, Any]] = []
    for e in entries:
        rel_start = float(e.get("start", 0.0))
        if rel_start < keep_start:
            # Inside the leading overlap — owned by the previous window's core.
            continue
        if keep_end is not None and rel_start >= keep_end:
            # Inside the trailing overlap — owned by the next window's core.
            continue
        shifted = dict(e)
        shifted["start"] = rel_start + offset
        rel_end = float(e.get("end", rel_start))
        if rel_end < rel_start:
            # Defensive: NeMo 2.7.3 always emits a sane 'end', but guard against
            # model-output drift producing an inverted/zero-duration entry rather
            # than silently propagating a backwards word into the transcript.
            log.warning(
                "Malformed timestamp entry %r: end %.3f < start %.3f; clamping end=start",
                _entry_text(e),
                rel_end,
                rel_start,
            )
            rel_end = rel_start
        shifted["end"] = rel_end + offset
        out.append(shifted)
    return out


# Seam de-dup tolerance: an incoming entry is treated as a duplicate of an
# already-accepted one if it has the same text and starts within this many
# seconds of it. The model emits times on a 0.08 s frame grid and genuine
# distinct words are spaced well above 0.25 s, so this never collapses real
# words while it absorbs the ~0.1 s jitter a boundary word shows across windows.
_SEAM_DEDUP_TOLERANCE = 0.25


def _entry_text(e: dict[str, Any]) -> str:
    """Text of a word ('word') or segment ('segment') entry."""
    return e.get("word", e.get("segment", ""))


def _append_monotonic(
    acc: list[dict[str, Any]], incoming: list[dict[str, Any]]
) -> None:
    """
    Append ``incoming`` absolute-time entries onto ``acc`` in place, dropping
    seam duplicates so stitched timestamps progress forward without repeats.

    The core-range filter in _offset_timestamps removes the bulk of each
    window's trailing overlap, but a word straddling the exact cut can be
    emitted near the seam by BOTH the window before it and the window after it,
    at slightly different times (timestamp jitter). An incoming entry is dropped
    when it is non-advancing (start <= the last accepted start) OR it repeats the
    text of a recently accepted entry within _SEAM_DEDUP_TOLERANCE seconds.
    Pure function — unit-testable off-hardware.
    """
    last_start = acc[-1]["start"] if acc else float("-inf")
    for e in incoming:
        start = e["start"]
        if start <= last_start:
            continue
        # Text-aware seam de-dup: skip a near-coincident repeat of the tail of
        # acc (only need to look back over the jitter window, not all of acc).
        is_dup = False
        for prev in reversed(acc):
            if start - prev["start"] > _SEAM_DEDUP_TOLERANCE:
                break
            if _entry_text(prev) == _entry_text(e):
                is_dup = True
                break
        if is_dup:
            continue
        acc.append(e)
        last_start = start


def _transcribe_chunked(
    asr_model: Any, audio_path: Path, duration_seconds: float
) -> tuple[list[Any], int]:
    """
    Long-form transcription via split-and-stitch (see header docstring for why
    the NeMo buffered TDT decoders are not used: they return text only and do
    not surface word-level timestamps).

    Cuts the file into windows of CHUNK_WINDOW_SECONDS that each carry
    CHUNK_OVERLAP_SECONDS of trailing context, transcribes each window single-
    pass with native word/segment timestamps, then stitches the timestamps back
    to absolute file offsets. De-duplication is two-layered: the core-range
    filter (_offset_timestamps) drops each window's trailing-overlap entries, and
    a strictly-increasing-start guard (_append_monotonic) removes any residual
    boundary word that two windows both emit due to timestamp jitter.

    Returns ``(hypotheses, n_windows)`` where ``hypotheses`` is a single-element
    list ``[hyp]`` matching the ``model.transcribe()`` contract (``hyp`` exposes
    ``.text`` and ``.timestamp['word'|'segment']`` with absolute-time entries)
    and ``n_windows`` is the number of windows actually processed (used by the
    run_metrics writer).
    """
    window = CHUNK_WINDOW_SECONDS
    overlap = CHUNK_OVERLAP_SECONDS

    all_words: list[dict[str, Any]] = []
    all_segments: list[dict[str, Any]] = []

    offset = 0.0
    win_idx = 0
    n_windows = max(1, math.ceil(duration_seconds / window))

    # Resume (CONTRACT §1.3): a valid checkpoint for this job skips every
    # window it already finished.
    checkpoint = _open_checkpoint(audio_path)
    resumed = checkpoint.load() if checkpoint is not None else None
    if resumed is not None:
        offset, win_idx, all_words, all_segments = resumed
        log.info(
            "Resuming from checkpoint: window %d/%d at %.0f s (%d words kept)",
            win_idx + 1, n_windows, offset, len(all_words),
        )

    while offset < duration_seconds:
        is_last = (offset + window) >= duration_seconds
        # Each window covers [offset, offset + window + overlap]; the trailing
        # overlap is acoustic context only (its words are owned by the next
        # window's core), except on the final window where it is real audio.
        clip_len = window + (0.0 if is_last else overlap)
        ts = _with_retries(
            f"chunk {win_idx + 1}/{n_windows}",
            _transcribe_window,
            asr_model, audio_path, offset, clip_len, win_idx, n_windows,
        )
        keep_end = None if is_last else window
        _append_monotonic(
            all_words,
            _offset_timestamps(ts.get("word", []), offset, 0.0, keep_end),
        )
        _append_monotonic(
            all_segments,
            _offset_timestamps(ts.get("segment", []), offset, 0.0, keep_end),
        )

        offset += window
        win_idx += 1
        if checkpoint is not None:
            checkpoint.save(offset, win_idx, all_words, all_segments)
        ctx = _active_job
        if offset < duration_seconds and ctx is not None and ctx.claim_lost.is_set():
            # The heartbeat found the row taken over: stop spending GPU on it.
            raise _ClaimLost(f"job {ctx.job_id} is no longer claimed by {RUNNER_IDENTITY}")
        if offset < duration_seconds and checkpoint is not None and checkpoint.enabled:
            # Mid-job yield (CONTRACT §1.4): an eviction costs at most a window.
            # Only with a durable checkpoint — a yield without one would throw
            # the finished windows away, so a flapping gate could cycle the
            # job forever; without one the job finishes, then parks.
            _maybe_yield_mid_job()

    raw_text = " ".join(
        (s.get("segment") or "").strip() for s in all_segments
    ).strip()
    if not raw_text:
        raw_text = " ".join(w.get("word", "") for w in all_words).strip()

    return [_StitchedHypothesis(raw_text, all_words, all_segments)], n_windows


def _transcribe_window(
    asr_model: Any,
    audio_path: Path,
    offset: float,
    clip_len: float,
    win_idx: int,
    n_windows: int,
) -> dict[str, Any]:
    """Cut + transcribe one window; returns its window-relative timestamp dict
    (one retryable unit for _with_retries)."""
    clip_path = _cut_window(audio_path, offset, clip_len, win_idx)
    try:
        log.info(
            "Chunk %d/%d: transcribing window [%.0f s, %.0f s)",
            win_idx + 1,
            n_windows,
            offset,
            offset + clip_len,
        )
        hyps = asr_model.transcribe(
            [str(clip_path)], batch_size=1, timestamps=True
        )
        if not hyps:
            raise RuntimeError(
                f"empty hypotheses for chunk {win_idx} of {audio_path}"
            )
        return getattr(hyps[0], "timestamp", None) or {}
    finally:
        try:
            clip_path.unlink()
        except OSError:
            pass


def _cut_window(
    audio_path: Path, offset: float, length: float, win_idx: int
) -> Path:
    """
    ffmpeg-cut one window to a 16 kHz mono WAV in a temp file and return its
    path (caller deletes it).

    Uses fast input seeking (-ss before -i): ffmpeg seeks to the nearest point
    before re-decoding, so the window genuinely starts at ``offset`` seconds and
    its emitted timestamps are window-relative from 0 — which is exactly what
    _offset_timestamps rebases by ``offset``. This avoids decoding the whole
    file from the start for every window (critical for multi-hour books, where
    -ss after -i would re-decode O(n²) audio total). Validated seamless on
    RTX 5090: a 90-min split into 600 s windows produced 0 non-monotonic word
    boundaries across all seams.
    """
    fd, tmp = tempfile.mkstemp(
        prefix=f"asr-chunk-{win_idx}-", suffix=".wav", dir=RUNNER_TMP_DIR
    )
    os.close(fd)
    try:
        _run_ffmpeg(
            [
                "ffmpeg", "-y", "-loglevel", "error",
                "-ss", str(offset),
                "-i", str(audio_path),
                "-t", str(length),
                "-ac", "1",
                "-ar", "16000",
                tmp,
            ],
            length,
        )
    except BaseException:
        # ffmpeg failed (or was interrupted) — the temp file would otherwise
        # leak because the caller's finally only runs once we return the path.
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise
    return Path(tmp)


def _build_segments(
    hyp: Any,
    diarize_model: Any | None,
    audio_path: Path,
) -> tuple[list[dict[str, Any]], int | None]:
    """
    Convert a NeMo Hypothesis into the CONTRACT.md §1.2.1 segment list.

    Word timestamps come from hyp.timestamp['word'] (NeMo 2.7 TDT models),
    accurate to ~0.1 s. Segments are ALWAYS rebuilt from those words via
    _words_to_segments — NeMo Parakeet-TDT returns exactly one coarse segment per
    transcribe() call (one per ~600 s window), so its segment-level timestamps
    carry no usable granularity and are not used for boundaries.

    Verified on the GPU host (parakeet-tdt-1.1b, NeMo 2.7):
      - hyp.timestamp keys are ['timestep', 'char', 'word', 'segment'].
      - A 60 s multi-sentence clip yields exactly one 'segment' entry (hence the
        re-segment-from-words approach).
      - Each word entry is {'word': str, 'start': float, 'end': float} in
        seconds (not frame offsets).

    score is always null: TDT alignment does not produce confidence values.
    CONTRACT.md §1.2.1 explicitly allows null for score.
    """
    ts = getattr(hyp, "timestamp", None) or {}
    word_ts: list[dict[str, Any]] = ts.get("word", [])
    seg_ts: list[dict[str, Any]] = ts.get("segment", [])

    # ---------------------------------------------------------------------------
    # Speaker assignment (optional, gated by ASR_DIARIZE)
    # ---------------------------------------------------------------------------
    # Default: all words/segments have speaker=null (correct for single-narrator
    # audiobooks).
    word_speakers: list[str | None] = [None] * len(word_ts)
    speaker_count: int | None = None

    if diarize_model is not None and word_ts:
        word_speakers, speaker_count = _assign_speakers(
            diarize_model, audio_path, word_ts
        )

    # ---------------------------------------------------------------------------
    # Build word list (CONTRACT format)
    # ---------------------------------------------------------------------------
    words_out: list[dict[str, Any]] = []
    for i, w in enumerate(word_ts):
        words_out.append(
            {
                # MUST VERIFY ON THE GPU HOST: NeMo may use 'word' or 'char' key.
                "word": w.get("word", ""),
                "start": float(w.get("start", 0.0)),
                "end": float(w.get("end", 0.0)),
                # score is null — TDT does not emit alignment confidence.
                "score": None,
                "speaker": word_speakers[i],
            }
        )

    # ---------------------------------------------------------------------------
    # Build segment list (CONTRACT format)
    # ---------------------------------------------------------------------------
    # Always derive segments from the per-word timestamps. NeMo Parakeet-TDT
    # emits exactly ONE coarse "segment" per transcribe() call — one per ~600 s
    # window (verified on the GPU host: even a 60 s clip yields a single segment) —
    # so hyp.timestamp['segment'] carries no usable granularity. We re-segment
    # from words instead (CONTRACT §1.2.1). seg_ts is logged for diagnostics.
    log.debug(
        "re-segmenting from %d words (NeMo returned %d coarse segment(s))",
        len(word_ts),
        len(seg_ts),
    )
    segments: list[dict[str, Any]] = _words_to_segments(words_out, word_speakers)

    return segments, speaker_count


def _normalize_words(
    words: list[dict[str, Any]],
    word_speakers: list[str | None],
) -> tuple[list[dict[str, Any]], list[str | None]]:
    """
    Sort words by time and drop overlapping-window duplicate boundary words.

    Long-audio ASR (NeMo Parakeet-TDT) transcribes in overlapping windows, so a
    word near a window seam can appear twice with near-identical timestamps, and
    the per-window words[] arrays — concatenated in storage order by
    resegment_existing — are not globally time-ordered. Feeding that raw stream
    into segmentation produces non-monotonic segments (end < start) and
    duplicated seam text.

    We sort by (start, end), keeping word_speakers aligned, then drop a word when
    it repeats the previous token at an overlapping timestamp (same word text,
    starting before the previous word ended), or when it is an exact repeat of
    the previous word (same text, start and end). The second rule catches
    zero-length duplicates (start == end), which the overlap test misses because
    start < prev.end is false for them. A legitimately repeated word
    ("very very") starts after the previous one ends, so it is kept.
    """
    if not words:
        return [], []
    order = sorted(
        range(len(words)),
        key=lambda i: (words[i]["start"], words[i]["end"]),
    )
    out_words: list[dict[str, Any]] = []
    out_speakers: list[str | None] = []
    for i in order:
        w = words[i]
        if out_words:
            prev = out_words[-1]
            if w["word"] == prev["word"] and (
                w["start"] < prev["end"]
                or (w["start"] == prev["start"] and w["end"] == prev["end"])
            ):
                continue  # overlapping-window or exact (zero-length) duplicate
        out_words.append(w)
        out_speakers.append(word_speakers[i] if i < len(word_speakers) else None)
    return out_words, out_speakers


def _words_to_segments(
    words: list[dict[str, Any]],
    word_speakers: list[str | None],
) -> list[dict[str, Any]]:
    """
    Group word-level timestamps into sentence-sized segments.

    A new segment starts when any of these hold for the next word:
      - the silence gap from the previous word exceeds SEGMENT_GAP_SECONDS
        (≈ a sentence boundary in audiobook narration), or
      - the speaker changes (when diarization is active), or
      - the current segment has reached SEGMENT_MAX_SECONDS or
        SEGMENT_MAX_WORDS — a hard cap that bounds granularity in continuous,
        gap-less speech so no segment exceeds a few tens of seconds.

    Per-second precision is preserved regardless: every segment keeps its
    words[] array (CONTRACT §1.2.1).
    """
    if not words:
        return []

    # Long-audio ASR transcribes in overlapping windows, so the raw words[] is
    # not globally time-ordered and boundary words can repeat. Normalize first,
    # or a segment can end up non-monotonic (its last word predates its first →
    # end < start) with duplicated seam text.
    words, word_speakers = _normalize_words(words, word_speakers)
    if not words:
        return []

    segments: list[dict[str, Any]] = []
    current_words: list[dict[str, Any]] = [words[0]]

    for i in range(1, len(words)):
        prev = words[i - 1]
        curr = words[i]
        gap = curr["start"] - prev["end"]
        speaker_change = (
            word_speakers[i] is not None
            and word_speakers[i - 1] is not None
            and word_speakers[i] != word_speakers[i - 1]
        )
        # Duration of the segment-so-far (start of first word → end of prev).
        seg_duration = prev["end"] - current_words[0]["start"]
        over_cap = (
            seg_duration >= SEGMENT_MAX_SECONDS
            or len(current_words) >= SEGMENT_MAX_WORDS
        )

        if gap > SEGMENT_GAP_SECONDS or speaker_change or over_cap:
            segments.append(_flush_segment(len(segments), current_words))
            current_words = [curr]
        else:
            current_words.append(curr)

    if current_words:
        segments.append(_flush_segment(len(segments), current_words))

    return segments


def _flush_segment(
    idx: int, words: list[dict[str, Any]]
) -> dict[str, Any]:
    """Build one CONTRACT-format segment from a list of word dicts."""
    text = " ".join(w["word"] for w in words).strip()
    seg_speakers = [w["speaker"] for w in words if w["speaker"]]
    seg_speaker = max(set(seg_speakers), key=seg_speakers.count) if seg_speakers else None
    return {
        "id": idx,
        # min/max (not words[0]/words[-1]) so the segment is monotonic even if a
        # caller ever passes unsorted words: end can never precede start.
        "start": min(w["start"] for w in words),
        "end": max(w["end"] for w in words),
        "text": text,
        "speaker": seg_speaker,
        "words": words,
    }


def resegment_existing(
    segments: list[dict[str, Any]],
) -> list[dict[str, Any]]:
    """
    Re-derive fine-grained segments from the per-word timestamps already stored
    in an existing transcript's ``segments`` JSONB — WITHOUT re-running ASR.

    Transcripts produced before fine-grained segmentation store one ~600 s
    "segment" per window, but each already carries a full words[] array with
    accurate per-word timestamps. This flattens every segment's words[] (in
    order) and re-runs _words_to_segments, yielding the same sentence-sized
    segments a fresh transcription would now produce.

    Idempotent: applying it to already-fine segments reproduces them, so the
    backfill (runner/resegment.py) is safe to re-run. Returns ``[]`` only when
    the input carries no words (callers must guard against overwriting a
    non-empty transcript with an empty result).
    """
    words: list[dict[str, Any]] = []
    for seg in segments:
        for w in seg.get("words") or []:
            word = {
                "word": w.get("word", ""),
                "start": float(w.get("start", 0.0)),
                "end": float(w.get("end", 0.0)),
                "score": w.get("score"),
                "speaker": w.get("speaker"),
            }
            # The Nemotron guard marks words filled from the parakeet
            # reference (src="ref"); keep that marker, only when present.
            if "src" in w:
                word["src"] = w["src"]
            words.append(word)
    word_speakers: list[str | None] = [w["speaker"] for w in words]
    return _words_to_segments(words, word_speakers)


def _assign_speakers(
    diarize_model: Any,
    audio_path: Path,
    word_ts: list[dict[str, Any]],
) -> tuple[list[str | None], int]:
    """
    Run NeMo Sortformer diarization and greedily assign a speaker label to each
    word timestamp.

    Returns (word_speakers list, speaker_count).

    MUST VERIFY ON THE GPU HOST — this entire function is a best-effort port of
    the NeMo 2.7.x Sortformer diarization API.  In particular:
      - diarize_model.diarize() may not exist; the correct entrypoint may be
        diarize_model.transcribe() with specific kwargs, or a ClusteringDiarizer
        wrapper.  Check the NeMo 2.7.x docs for SortformerEncLabelModel.
      - The output format of diarize() — whether it returns RTTM-style turns or
        structured dicts — is unconfirmed.  Adjust _parse_diarize_output()
        accordingly.
    """
    log.info("Running NeMo Sortformer diarization on %s", audio_path)

    # MUST VERIFY ON THE GPU HOST: correct NeMo 2.7 Sortformer API.
    # NOT verified: on Windows audio_path is the extended-length ("\\?\") source
    # path, not a plain 16 kHz mono WAV like the ASR model receives.
    diar_output = diarize_model.diarize([str(audio_path)])

    # Parse diarization output into a list of (start, end, speaker) turns.
    turns: list[tuple[float, float, str]] = _parse_diarize_output(diar_output)

    # Greedy word→speaker assignment: each word gets the speaker whose turn
    # overlaps the word midpoint.
    word_speakers: list[str | None] = []
    for w in word_ts:
        mid = (w.get("start", 0.0) + w.get("end", 0.0)) / 2.0
        assigned: str | None = None
        for t_start, t_end, speaker in turns:
            if t_start <= mid <= t_end:
                assigned = speaker
                break
        word_speakers.append(assigned)

    all_speakers = {s for s in word_speakers if s is not None}
    speaker_count = len(all_speakers) if all_speakers else 0
    return word_speakers, speaker_count


def _parse_diarize_output(diar_output: Any) -> list[tuple[float, float, str]]:
    """
    Parse NeMo Sortformer diarization output into (start, end, speaker) tuples.

    MUST VERIFY ON THE GPU HOST: the actual output format of
    SortformerEncLabelModel.diarize() in NeMo 2.7.x.  This function makes a
    reasonable guess based on NeMo 2.6 RTTM-style output but may need changes.

    Expected input: list of dicts with keys 'start', 'end', 'speaker' per turn,
    OR a list of RTTM-format line strings.  Adjust as needed.
    """
    turns: list[tuple[float, float, str]] = []

    if not diar_output:
        return turns

    # Handle list-of-dict format (preferred NeMo structured output).
    if isinstance(diar_output, list):
        for item in diar_output:
            if isinstance(item, dict):
                start = float(item.get("start", item.get("start_sec", 0.0)))
                end = float(item.get("end", item.get("end_sec", 0.0)))
                speaker = str(item.get("speaker", item.get("label", "SPEAKER_00")))
                turns.append((start, end, speaker))
            elif isinstance(item, str):
                # RTTM-format line: SPEAKER <file> <ch> <start> <dur> ...
                parts = item.strip().split()
                if len(parts) >= 6 and parts[0] == "SPEAKER":
                    start = float(parts[3])
                    duration = float(parts[4])
                    speaker = parts[7] if len(parts) > 7 else "SPEAKER_00"
                    turns.append((start, start + duration, speaker))

    return turns


def _map_db_path(
    file_path: str,
    mount: PurePath,
    db_root: PurePosixPath,
    encoding: str = "none",
) -> PurePath:
    r"""Lexically map a DB file_path onto *mount* (pure — no filesystem access).

    file_path is always a POSIX path (the Go producer runs in a Linux container),
    so it is parsed as PurePosixPath regardless of the runner's OS. An absolute
    file_path is re-rooted from *db_root*; a relative one (the CONTRACT's nominal
    form) is taken as-is. The components are then joined onto *mount* one by one,
    so the result uses the mount's own flavour — e.g. a Windows UNC share
    (PureWindowsPath(r"\\host\books")) yields r"\\host\books\a\b.m4b".

    With encoding="sfm" each relative component (never the mount prefix) is
    passed through _sfm_encode after validation, so "Part I: Chapter 2" is
    requested as "Part I\uf022 Chapter 2" — the name a Samba share with
    `fruit:encoding = native` presents for that file.

    Raises ValueError for an empty path, an absolute path outside *db_root*, any
    ".." component (traversal), or a component the mount's flavour would not
    treat as a single plain name (e.g. "C:x" or "a\..\b" on Windows, which
    would otherwise re-anchor or escape the join).
    """
    if not file_path:
        # "" → "." would map to the mount dir itself (a dir, not an audio file);
        # reject explicitly rather than fail confusingly in ffprobe.
        raise ValueError("file_path must not be empty")

    p = PurePosixPath(file_path)
    if p.is_absolute():
        try:
            rel = p.relative_to(db_root)
        except ValueError as exc:
            raise ValueError(
                f"file_path {file_path!r} is absolute but not under "
                f"BOOKS_DB_ROOT={db_root}"
            ) from exc
    else:
        rel = p

    # PurePosixPath.parts never yields "" or "." (it collapses "//" and "/./"),
    # so every part here is a real name or ".."; the flavour re-parse below
    # therefore only trips on names the mount's OS would split or re-anchor.
    # The traversal check runs on the raw POSIX parts; the flavour re-parse runs
    # on the component as it will actually be requested (after encoding), so a
    # ':' that sfm maps to U+F022 is legitimate while an unencoded "C:x" on a
    # Windows mount is still rejected.
    flavour = type(mount)
    out: list[str] = []
    for part in rel.parts:
        if part == "..":
            raise ValueError(
                f"file_path {file_path!r} escapes BOOKS_MOUNT (path traversal)"
            )
        name = _sfm_encode(part) if encoding == "sfm" else part
        parsed = flavour(name)
        if parsed.anchor or parsed.parts != (name,):
            raise ValueError(
                f"file_path {file_path!r} has component {name!r} that is not a "
                f"single plain name under BOOKS_MOUNT={mount} "
                f"(BOOKS_PATH_ENCODING={encoding})"
            )
        out.append(name)
    return mount.joinpath(*out)


def _resolve_audio_path(file_path: str) -> Path:
    r"""Map a DB file_path to this host's local file under BOOKS_MOUNT.

    file_path is recorded by the Go producer rooted at its container books mount
    (BOOKS_DB_ROOT, default /books), e.g. "/books/audio-custom/Author/Book.m4b".
    This host mounts the same share at BOOKS_MOUNT (an NFS mount on Linux, a UNC
    path such as \\nas\books on Windows), so an absolute file_path is
    re-rooted from BOOKS_DB_ROOT onto BOOKS_MOUNT; a relative file_path is joined
    to BOOKS_MOUNT directly. See _map_db_path for the lexical mapping.

    Naively doing `BOOKS_MOUNT / file_path` is wrong: on POSIX pathlib discards
    the base when the right operand is absolute, and on Windows a native
    Path("/books/…") is not absolute at all, so the re-root is skipped and the
    result is "<mount>\books\…".

    The result is additionally validated (after resolve()) to stay under
    BOOKS_MOUNT, which also guards against symlink escapes.

    On Windows the result is in extended-length form (see _extended_length_path)
    so books whose host path reaches MAX_PATH still open. Both sides of the
    containment check are put in that form after resolve(), because resolve()
    keeps a "\\?\" prefix it was given but may or may not add one itself; on
    POSIX both conversions are no-ops.
    """
    mapped = Path(
        _map_db_path(file_path, BOOKS_MOUNT, BOOKS_DB_ROOT, BOOKS_PATH_ENCODING)
    )
    # Prefix BEFORE resolve() too: resolve() (ntpath.realpath) opens the path to
    # follow links, and an unprefixed path of 260+ chars cannot be opened, so it
    # would come back unresolved (symlinks not followed). A prefixed input is
    # resolved and returned still prefixed. The outer call is then a no-op
    # safety net. Both are no-ops on POSIX.
    audio_path = _extended_length_path(_extended_length_path(mapped).resolve())
    mount_root = _extended_length_path(BOOKS_MOUNT.resolve())
    if not audio_path.is_relative_to(mount_root):
        raise ValueError(
            f"file_path {file_path!r} escapes BOOKS_MOUNT (path traversal): "
            f"resolved to host path {str(audio_path)!r}"
        )
    return audio_path


PurePathT = TypeVar("PurePathT", bound=PurePath)

_EXTENDED_PREFIX: str = "\\\\?\\"
_EXTENDED_UNC_PREFIX: str = "\\\\?\\UNC\\"
_DEVICE_PREFIX: str = "\\\\.\\"


def _extended_length_path(path: PurePathT) -> PurePathT:
    r"""Return *path* in Windows extended-length form; POSIX paths pass through.

    Windows refuses any path of MAX_PATH (260) characters or more — in os.stat,
    open, and in the ffprobe/ffmpeg command lines — unless it is written as
    \\?\C:\... (drive) or \\?\UNC\server\share\... (UNC). A book whose re-rooted
    and SFM-encoded host path crosses 260 then fails as "Audio file not found"
    even though it exists. The prefix is applied unconditionally, not only to
    long paths, so every book takes the same code path.

    The prefix switches off Win32 normalisation: the path is used verbatim, so it
    must already be absolute, backslash-separated, and free of "." / "..".
    PureWindowsPath renders "/" as "\" and drops "." components; a relative path
    or a ".." (which _map_db_path already rejects) raises ValueError here rather
    than being passed through with a meaning Windows would no longer normalise.
    Already-prefixed paths (and \\.\ device paths) are returned unchanged, so the
    conversion is idempotent.
    """
    if not isinstance(path, PureWindowsPath):
        return path
    text = str(path)
    if text.startswith((_EXTENDED_PREFIX, _DEVICE_PREFIX)):
        return path
    if not path.is_absolute():
        raise ValueError(
            f"cannot make an extended-length path from non-absolute {text!r}"
        )
    if ".." in path.parts:
        raise ValueError(
            f"cannot make an extended-length path from {text!r}: it contains '..'"
        )
    if text.startswith("\\\\"):
        return type(path)(_EXTENDED_UNC_PREFIX + text[2:])
    return type(path)(_EXTENDED_PREFIX + text)


# The runner host reported in run_metrics.runner_host (sent with complete).
_RUNNER_HOST: str = os.environ.get("HOSTNAME", "") or socket.gethostname()


# ---------------------------------------------------------------------------
# ASRProvider protocol — the backend seam
# ---------------------------------------------------------------------------


class ASRProvider(abc.ABC):
    """
    Abstract base class for ASR backends.

    Implementors must provide:
      - load()       Load the model(s) once at startup (called before the main loop).
      - transcribe() Run inference on one audio file; return the CONTRACT §1.2.1
                     result dict (same shape as _transcribe_file).
      - capabilities() Return the set of feature strings this backend supports.
                       Used for future feature-gating (e.g. "biasing" in PR 5).

    The ``bias_terms`` parameter on ``transcribe`` carries per-book domain terms
    read from book_metadata.bias_terms at claim time.  Implementations that do
    not support biasing MUST accept the parameter and silently ignore it (do not
    raise).
    """

    @abc.abstractmethod
    def load(self) -> None:
        """Load model(s).  Called once at startup before the main loop."""

    @abc.abstractmethod
    def transcribe(
        self,
        audio_path: Path,
        bias_terms: list[str] | None = None,
        bias_source: str | None = None,
    ) -> dict[str, Any]:
        """
        Transcribe *audio_path* and return a CONTRACT §1.2.1 result dict.

        The dict must contain at minimum:
            language, duration_seconds, speaker_count, segments, raw_text,
            transcribe_started_at, transcribe_finished_at, chunked, n_windows,
            char_count, word_count, segment_count,
            audio_channels, audio_sample_rate, audio_codec, audio_format,
            audio_bytes.

        ``bias_terms`` is a list of domain-specific phrases to boost (from
        book_metadata.bias_terms).  Backends that do not support biasing MUST
        accept the parameter and silently ignore it (do not raise).

        ``bias_source`` says where ``bias_terms`` came from (BIAS_SOURCE_LEXICON:
        the book lexicon's asrTerms; BIAS_SOURCE_BIAS_TERMS: book_metadata;
        None: unknown, treated as bias_terms). A backend may shape the terms by
        it — NeMo splits only a lexicon's terms into words — or ignore it.
        """

    @abc.abstractmethod
    def capabilities(self) -> set[str]:
        """
        Return the set of capability strings this backend supports.

        Currently defined capabilities:
            "word_timestamps"  — backend returns per-word start/end times.
            "biasing"          — backend supports bias_terms hint via NeMo
                                 boosting_tree / key_phrases_file; present only
                                 when ASR_BIASING_ENABLED=true.
        """

    def park(self) -> None:
        """
        Free GPU VRAM by moving the loaded model OFF the GPU (CONTRACT §1.4).

        Called at the gate between jobs (never mid-transcription) when the runner
        is paused or phase='analyze', so another GPU tenant (the eval judge) can
        use the card. Default is a no-op for CPU-only backends. Implementations
        must be idempotent (the caller only calls this on a state change, but a
        redundant call must not corrupt state).
        """

    def unpark(self) -> None:
        """
        Restore the model TO the GPU after a park (CONTRACT §1.4).

        The inverse of park(); default no-op. Must be idempotent and never leave
        the model half-moved.
        """


# ---------------------------------------------------------------------------
# NeMo Parakeet-TDT provider
# ---------------------------------------------------------------------------


def _apply_boosting_config(
    model: Any,
    phrases_path: str,
    alpha: float,
) -> None:
    """
    Mutate *model*'s decoding config in-place to enable boosting_tree word-boosting.

    Uses the GLOBAL boosting_tree path fed a key_phrases FILE — the only NeMo path
    that biases AND preserves TDT word-level timestamps.  Verified recipe (RTX 5090,
    NeMo 2.7.3):

      - boosting_tree on model.cfg.decoding.greedy is set with context_score=1.0
        and depth_scaling=2.0 (MUST be 2.0 for TDT; 1.0 is Canary-only).
      - boosting_tree_alpha carries the per-call weight (typically 2–3).
      - open_dict(model.cfg.decoding.greedy) is REQUIRED to unlock OmegaConf's
        struct mode before mutating; without it OmegaConf raises ConfigAttributeError.
      - model.change_decoding_strategy(model.cfg.decoding) re-initialises the TDT
        decoder from the mutated config so the change takes effect.

    TRAPS avoided:
      - per-stream path (enable_per_stream_biasing) CRASHES TDT word-timestamp
        computation (_compute_offsets_tdt: NoneType) — do NOT use it.
      - inline key_phrases_list=[...] silently NO-OPS — must be a FILE.
      - use_triton only when Triton is importable (_triton_available): it enables
        GPU-accelerated trie traversal (safe on RTX 5090), but an explicit True
        overrides NeMo's own availability check and fails decoding where Triton
        is not installed — e.g. a native Windows runner, which has no official
        Triton wheels.
    """
    from omegaconf import open_dict  # type: ignore[import]
    from nemo.collections.asr.parts.context_biasing.boosting_graph_batched import (  # type: ignore[import]
        BoostingTreeModelConfig,
    )

    with open_dict(model.cfg.decoding.greedy):
        model.cfg.decoding.greedy.boosting_tree = BoostingTreeModelConfig(
            key_phrases_file=phrases_path,
            context_score=1.0,
            depth_scaling=2.0,  # MUST be 2.0 for TDT (1.0 = Canary-only)
            use_triton=_triton_available(),
        )
        model.cfg.decoding.greedy.boosting_tree_alpha = alpha

    model.change_decoding_strategy(model.cfg.decoding)


def _triton_available() -> bool:
    """Whether Triton can be imported here — NeMo's own TRITON_AVAILABLE test.
    BoostingTreeModelConfig.use_triton is a plain bool (no "auto"), so the
    runner decides instead of hard-coding True."""
    return importlib.util.find_spec("triton") is not None


def _clear_boosting_config(model: Any) -> None:
    """
    Remove the boosting_tree config from *model* so subsequent un-biased calls
    are unaffected.

    Sets boosting_tree to None and boosting_tree_alpha to 0.0, then re-initialises
    the decoder via change_decoding_strategy.  Called in a finally block so it runs
    even if the transcription raises.

    Exceptions are logged and re-raised: silently swallowing them would leave the
    model in a stale biased state and silently corrupt the next un-biased job's
    transcription — a worse outcome than failing the current job loudly.
    """
    try:
        from omegaconf import open_dict  # type: ignore[import]

        with open_dict(model.cfg.decoding.greedy):
            model.cfg.decoding.greedy.boosting_tree = None
            model.cfg.decoding.greedy.boosting_tree_alpha = 0.0

        model.change_decoding_strategy(model.cfg.decoding)
    except Exception as exc:
        log.error(
            "Failed to clear boosting config — model state may be corrupted; "
            "re-raising so the job fails loudly rather than silently poisoning "
            "subsequent jobs: %s",
            exc,
        )
        raise


def _boosting_words(terms: list[str]) -> list[str]:
    """
    NeMo word boosting's view of a term list: each term split on whitespace
    into single words, deduplicated ignoring case (the first spelling kept), in
    order. Multi-word phrases in the boosting tree wreck Parakeet-TDT's WER —
    the ASR bench measured 5.8 % with whole lexicon phrases vs 3.2 % split —
    while the single name words keep the gain.
    """
    words: list[str] = []
    seen: set[str] = set()
    for term in terms:
        for word in term.split():
            key = word.casefold()
            if key not in seen:
                seen.add(key)
                words.append(word)
    return words


class NeMoParakeetProvider(ASRProvider):
    """
    ASRProvider backed by NVIDIA NeMo Parakeet-TDT (the original implementation).

    Model loading and transcription logic are identical to the pre-refactor
    _load_models / _transcribe_file functions — this class is a pure relocation
    of that logic behind the ASRProvider interface.

    When ASR_BIASING_ENABLED is true and bias_terms is non-empty, transcribe()
    applies the NeMo boosting_tree / key_phrases_file word-boosting recipe
    (verified on RTX 5090, NeMo 2.7.3) before calling the model, then restores
    a clean config afterward.  When disabled or bias_terms is empty/None, plain
    transcription is used (byte-identical to pre-PR-5 behavior).
    """

    def __init__(self) -> None:
        self._asr_model: Any = None
        self._diarize_model: Any | None = None
        self._parked: bool = False

    def load(self) -> None:
        """
        Load NeMo Parakeet-TDT once at startup.

        Parakeet-TDT 0.6B v3 is a public model — no HF token required.
        NeMo Sortformer (diarization) is also public — no token required.

        MUST VERIFY ON THE GPU HOST: NeMo downloads models to ~/.cache/huggingface
        or a NeMo-specific cache directory on first run.  Ensure the runner user
        has write access to that directory.
        """
        import torch

        if not torch.cuda.is_available():
            raise RuntimeError(
                "CUDA not available — check NVIDIA driver and nvidia-open-dkms."
            )

        log.info(
            "Loading NeMo ASR model=%s compute_type=%s",
            ASR_MODEL_ID,
            ASR_COMPUTE_TYPE,
        )

        # Import here so the module is only required at runtime (not at import
        # time, which helps with syntax-only validation without NeMo installed).
        from nemo.collections.asr.models import ASRModel  # type: ignore[import]

        asr_model = ASRModel.from_pretrained(ASR_MODEL_ID)
        asr_model = asr_model.cuda()

        # Apply compute type.
        # MUST VERIFY ON THE GPU HOST: bfloat16 is the recommended dtype for
        # Blackwell (RTX 5090 / Ampere+).  NeMo 2.7.x supports model.to(dtype)
        # but some model internals may not support bf16 — verify no warnings.
        if ASR_COMPUTE_TYPE == "bfloat16":
            asr_model = asr_model.to(torch.bfloat16)
        elif ASR_COMPUTE_TYPE == "float16":
            asr_model = asr_model.to(torch.float16)
        # float32 / default: leave as-is

        asr_model.eval()

        diarize_model: Any | None = None
        if ASR_DIARIZE:
            # NeMo Sortformer speaker diarization — public model, no token needed.
            # MUST VERIFY ON THE GPU HOST: the exact model id and the NeMo 2.7.x
            # API for loading a SortformerEncLabelModel.  The from_pretrained call
            # and the diarize() API shape are correct per NeMo 2.7 docs but require
            # runtime confirmation (we cannot test NeMo on this Mac).
            log.info("Loading NeMo Sortformer diarization model")
            from nemo.collections.asr.models import SortformerEncLabelModel  # type: ignore[import]

            diarize_model = SortformerEncLabelModel.from_pretrained(
                "nvidia/diar_sortformer_4spk-v1"
            )
            diarize_model = diarize_model.cuda().eval()

        # Provenance (CONTRACT §1.9): hash the .nemo once per process so every
        # transcript records exactly which weights produced it.
        global _ASR_MODEL_SHA256
        _ASR_MODEL_SHA256 = _model_sha256(ASR_MODEL_ID)
        if _provenance_runner_version() is None:
            log.warning(
                "runner version unknown (no VERSION file / RUNNER_VERSION): "
                "transcripts will not be stamped with an asr recipe"
            )

        log.info("Models loaded successfully")
        self._asr_model = asr_model
        self._diarize_model = diarize_model

    def transcribe(
        self,
        audio_path: Path,
        bias_terms: list[str] | None = None,
        bias_source: str | None = None,
    ) -> dict[str, Any]:
        """
        Transcribe *audio_path* using NeMo Parakeet-TDT.

        When ASR_BIASING_ENABLED is true and *bias_terms* is non-empty, applies
        the boosting_tree word-boosting recipe to the model before inference:
          1. Writes bias_terms to a temp file, one per line — split into single
             words (_boosting_words) when they are the book lexicon's
             (bias_source == BIAS_SOURCE_LEXICON), as given otherwise.
          2. Calls _apply_boosting_config() to mutate model.cfg.decoding.greedy
             and re-initialise the TDT decoder via change_decoding_strategy().
          3. Runs transcription (single-pass or chunked — model config is already
             set, so both paths pick up the boosting automatically).
          4. Clears the boosting config in a finally block so subsequent un-biased
             calls are unaffected.

        When disabled (ASR_BIASING_ENABLED=false) or bias_terms is empty/None,
        the plain path is taken — no model mutation, byte-identical output.
        """
        if self._asr_model is None:
            raise RuntimeError(
                "NeMoParakeetProvider.load() must be called before transcribe()"
            )

        # A lexicon's terms reach the boosting tree as single words, not phrases
        # (_boosting_words) — in this NeMo path only, so a backend that reads
        # phrases can take them whole. bias_terms (no lexicon) go in as before.
        active_terms = None
        if bias_terms and ASR_BIASING_ENABLED:
            active_terms = _boosting_words(bias_terms) if bias_source == BIAS_SOURCE_LEXICON else bias_terms

        # Capability descriptor signals (CONTRACT §2.13):
        #   requested_biasing = the book had non-empty bias_terms (it asked for it),
        #     regardless of whether boosting is enabled on this runner.
        #   applied_biasing   = boosting was actually applied this run (active_terms).
        requested_biasing = bool(bias_terms)

        if not active_terms:
            # Plain path: boosting not applied (disabled or no terms). Still record
            # whether biasing was *requested* so a requested-but-skipped book is
            # legible in caps_skipped_reason.
            return _transcribe_file(
                audio_path,
                self._asr_model,
                self._diarize_model,
                requested_biasing=requested_biasing,
                applied_biasing=False,
                bias_source=bias_source,
            )

        # Write bias terms to a temp file (one per line) and apply boosting config.
        # The model config is mutated BEFORE _transcribe_file so both the single-pass
        # and chunked paths inside it pick up the boosting without needing to know
        # about it — they just call asr_model.transcribe() as usual.
        #
        # Explicit 0o600: mkstemp guarantees owner-only by default, but an operator
        # umask misconfiguration could widen those bits.  Bias terms are domain
        # terminology from book metadata — defense-in-depth keeps them private.
        #
        # UTF-8 + "\n" explicitly: the terms come from book metadata and are often
        # non-ASCII, and the platform default on Windows is the ANSI code page
        # (cp1252), which either raises on the write or hands NeMo mojibake. The
        # file is fully written and CLOSED before NeMo opens it by path — Windows
        # will not let another open (or the unlink below) touch a file this
        # process still holds open — and the chmod runs under the fdopen so a
        # failure there still closes the fd before the unlink.
        fd, phrases_path = tempfile.mkstemp(
            prefix="asr-bias-", suffix=".txt", dir=RUNNER_TMP_DIR
        )
        try:
            with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as fh:
                os.chmod(phrases_path, 0o600)
                fh.write("\n".join(active_terms) + "\n")

            log.info(
                "Applying word-boosting: %d term(s), alpha=%.2f",
                len(active_terms),
                ASR_BIASING_ALPHA,
            )
            _apply_boosting_config(self._asr_model, phrases_path, ASR_BIASING_ALPHA)
            try:
                return _transcribe_file(
                    audio_path,
                    self._asr_model,
                    self._diarize_model,
                    requested_biasing=requested_biasing,
                    applied_biasing=True,
                    bias_source=bias_source,
                )
            finally:
                _clear_boosting_config(self._asr_model)
        finally:
            try:
                os.unlink(phrases_path)
            except OSError:
                pass

    def capabilities(self) -> set[str]:
        """Return capabilities supported by this backend."""
        caps = {"word_timestamps"}
        if ASR_BIASING_ENABLED:
            caps.add("biasing")
        return caps

    def park(self) -> None:
        """
        Move the loaded model(s) to host RAM and release the GPU cache.

        Parks weights in CPU memory (~seconds) — NOT a from-disk reload — so the
        next unpark() is fast. Idempotent: a no-op if no model is loaded or the
        model is already parked. Calls torch.cuda.empty_cache() so the freed VRAM
        is actually returned to the driver (so the eval judge can allocate it).
        """
        if self._asr_model is None or self._parked:
            return
        import torch

        self._asr_model.cpu()
        if self._diarize_model is not None:
            self._diarize_model.cpu()
        torch.cuda.empty_cache()
        self._parked = True
        log.info("freed GPU, model parked to CPU")

    def unpark(self) -> None:
        """
        Move the parked model(s) back onto the GPU.

        Idempotent: a no-op if no model is loaded or the model is not parked.
        """
        if self._asr_model is None or not self._parked:
            return
        self._asr_model.cuda()
        if self._diarize_model is not None:
            self._diarize_model.cuda()
        self._parked = False
        log.info("model restored to GPU")


# ---------------------------------------------------------------------------
# Nemotron drop guard (CONTRACT §2.22): text keys and alignment.
#
# Ported from the ASR bench (bench/asr/textnorm.py, align.py, guard.py at
# jedwards1230/earmark e4129d5 + c1864cc), stdlib only and inside this file
# because self-update swaps runner.py alone. Keep the rules in step with the
# bench: the Gate 0 numbers were measured with them.
# ---------------------------------------------------------------------------

_TN_ONES = ["zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine",
            "ten", "eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen",
            "seventeen", "eighteen", "nineteen"]
_TN_TENS = ["_", "_", "twenty", "thirty", "forty", "fifty", "sixty", "seventy", "eighty", "ninety"]
_TN_ORD = {"one": "first", "two": "second", "three": "third", "five": "fifth",
           "eight": "eighth", "nine": "ninth", "twelve": "twelfth"}
_TN_TITLES = {"mr": "mister", "mrs": "missus", "dr": "doctor", "st": "saint"}
# Archaic hyphenation that narrators and every ASR model write joined.
_TN_JOINED = {"to-day": "today", "to-night": "tonight", "to-morrow": "tomorrow",
              "to-morrow's": "tomorrow's", "to-day's": "today's"}
_TN_ROMAN = {"i": 1, "v": 5, "x": 10, "l": 50, "c": 100}
_TN_HEADING_WORDS = {"chapter", "letter", "book", "volume", "part"}
_TN_QUOTES = str.maketrans({"‘": "'", "’": "'", "“": '"', "”": '"',
                            "—": " - ", "–": " - ", "‒": " - ", "―": " - "})
_TN_STRIP = re.compile(r"[^\w']+")


def _tn_int_words(n: int) -> list[str]:
    """Cardinal words for 0 <= n < 1_000_000."""
    if n < 20:
        return [_TN_ONES[n]]
    if n < 100:
        t, o = divmod(n, 10)
        return [_TN_TENS[t]] + ([_TN_ONES[o]] if o else [])
    if n < 1000:
        h, r = divmod(n, 100)
        return [_TN_ONES[h], "hundred"] + (_tn_int_words(r) if r else [])
    th, r = divmod(n, 1000)
    return _tn_int_words(th) + ["thousand"] + (_tn_int_words(r) if r else [])


def _tn_year_words(n: int) -> list[str]:
    """Years read in pairs: 1897 -> eighteen ninety seven, 1900 -> nineteen hundred."""
    hi, lo = divmod(n, 100)
    if lo == 0:
        return _tn_int_words(hi) + ["hundred"]
    if lo < 10:
        return _tn_int_words(hi) + ["oh"] + _tn_int_words(lo)
    return _tn_int_words(hi) + _tn_int_words(lo)


def _tn_ordinal_words(n: int) -> list[str]:
    words = _tn_int_words(n)
    last = words[-1]
    if last in _TN_ORD:
        words[-1] = _TN_ORD[last]
    elif last.endswith("y"):
        words[-1] = last[:-1] + "ieth"
    else:
        words[-1] = last + "th"
    return words


def _tn_roman_value(s: str) -> int | None:
    s = s.lower()
    if not s or any(c not in _TN_ROMAN for c in s):
        return None
    total, prev = 0, 0
    for c in reversed(s):
        v = _TN_ROMAN[c]
        total = total - v if v < prev else total + v
        prev = max(prev, v)
    return total if 0 < total < 400 else None


def _tn_number_words(tok: str) -> list[str] | None:
    """Spell out a numeric token, or None if it is not one."""
    t = tok.replace(",", "")
    m = re.fullmatch(r"(\d+)(st|nd|rd|th)", t)
    if m:
        return _tn_ordinal_words(int(m.group(1)))
    if re.fullmatch(r"\d+\.\d+", t):
        a, b = t.split(".")
        return _tn_int_words(int(a)) + ["point"] + [_TN_ONES[int(d)] for d in b]
    if re.fullmatch(r"\d+", t):
        n = int(t)
        if 1100 <= n <= 1999 or 2010 <= n <= 2099:
            return _tn_year_words(n)
        if n < 1_000_000:
            return _tn_int_words(n)
    return None


def _tn_fold_accents(s: str) -> str:
    return "".join(c for c in unicodedata.normalize("NFKD", s) if not unicodedata.combining(c))


def _tn_name_key(norm: str) -> str:
    """A name's base form: possessive dropped (``harker's`` -> ``harker``)."""
    return norm.removesuffix("'s")


def _tn_clean_raw(text: str) -> str:
    text = unicodedata.normalize("NFKC", text).translate(_TN_QUOTES)
    text = re.sub(r"\[(Illustration|Footnote|Transcriber)[^\]]*\]", " ", text, flags=re.IGNORECASE)
    return text.replace("_", "")


def _tn_tokenize(text: str) -> list[tuple[str, str]]:
    """Split text into (raw, norm) tokens: lowercase, accents folded, dashes and
    slashes split words, numbers/years/ordinals spelt out, mr/mrs/dr/st folded,
    other punctuation dropped. A raw word that normalises to several words
    (``1897`` becomes three) yields one token per normalised word; the extra
    ones carry an empty raw."""
    out: list[tuple[str, str]] = []
    prev_heading = False
    for raw in _tn_clean_raw(text).split():
        low = raw.lower().strip("\"'()[]{}*.,;:!?")
        parts = [_TN_JOINED[low]] if low in _TN_JOINED else [p for p in re.split(r"[-/]+", raw) if p]
        first = True
        for part in parts:
            bare = part.strip("\"'()[]{}*,;:!?").rstrip(".")
            if re.fullmatch(r"\d+\.\d+", bare):  # a decimal: keep its point
                core = bare
            else:
                core = _TN_STRIP.sub(" ", _tn_fold_accents(part.lower())).strip()
            norms: list[str] = []
            for c in core.split():
                c = c.strip("'")
                if not c:
                    continue
                num = _tn_number_words(c)
                rv = _tn_roman_value(c) if prev_heading and c != "i" else None
                if num:
                    norms.extend(num)
                elif rv:
                    norms.extend(_tn_int_words(rv))
                else:
                    norms.append(_TN_TITLES.get(c, c))
            for n in norms:
                out.append((raw if first else "", n))
                first = False
        prev_heading = low in _TN_HEADING_WORDS
    return out


def _tn_keys(text: str) -> list[str]:
    """The comparison keys of *text*: normalised words, possessives dropped."""
    return [_tn_name_key(norm) for _, norm in _tn_tokenize(text)]


_AL_OK, _AL_SUB, _AL_DEL, _AL_INS = "ok", "sub", "del", "ins"
_AL_MAX_GAP_CELLS = 4_000_000  # ~2000 x 2000 words; bigger gaps pair words by position


class _AlOp(collections.namedtuple("_AlOp", "kind ref hyp")):
    """One alignment step: kind ok|sub|del|ins, reference and hypothesis key
    indices (ref None for ins, hyp None for del)."""

    __slots__ = ()


class _Alignment(collections.namedtuple(
        "_Alignment", "ops ref_start ref_end hyp_head hyp_tail anchors coarse_gaps")):
    """``ops`` over the anchored range [ref_start, ref_end); hyp_head/hyp_tail
    unaligned hypothesis keys before the first / after the last anchor."""

    __slots__ = ()


def _al_ngrams(words: list[str], n: int) -> dict[tuple[str, ...], int]:
    """n-gram -> position, only for n-grams that occur exactly once."""
    seen: dict[tuple[str, ...], int] = {}
    dup: set[tuple[str, ...]] = set()
    for i in range(len(words) - n + 1):
        g = tuple(words[i:i + n])
        if g in seen:
            dup.add(g)
        else:
            seen[g] = i
    for g in dup:
        del seen[g]
    return seen


def _al_lis(pairs: list[tuple[int, int]]) -> list[tuple[int, int]]:
    """Longest chain strictly increasing in both coordinates (pairs sorted by h)."""
    tails: list[int] = []
    tail_idx: list[int] = []
    prev = [-1] * len(pairs)
    for i, (_, r) in enumerate(pairs):
        k = bisect.bisect_left(tails, r)
        if k == len(tails):
            tails.append(r)
            tail_idx.append(i)
        else:
            tails[k] = r
            tail_idx[k] = i
        prev[i] = tail_idx[k - 1] if k else -1
    out = []
    i = tail_idx[-1] if tail_idx else -1
    while i >= 0:
        out.append(pairs[i])
        i = prev[i]
    return out[::-1]


def _al_main_run(chain: list[tuple[int, int]], slack: int = 300,
                 min_run: int = 8) -> list[tuple[int, int]]:
    """Drop chance anchors far from the rest: split the chain where the
    reference jumps much further than the hypothesis, keep the largest run plus
    every run of at least ``min_run`` anchors (a second long run is the text
    resuming after a skipped passage, whose words then align as deletions)."""
    if not chain:
        return chain
    runs: list[list[tuple[int, int]]] = [[chain[0]]]
    for prev, cur in itertools.pairwise(chain):
        dh, dr = cur[0] - prev[0], cur[1] - prev[1]
        if abs(dr - dh) > max(slack, dh):
            runs.append([])
        runs[-1].append(cur)
    main = max(runs, key=len)
    return [a for run in runs if run is main or len(run) >= min_run for a in run]


def _al_levenshtein_ops(ref: list[str], hyp: list[str], r0: int = 0, h0: int = 0) -> list[_AlOp]:
    """Exact word alignment (substitution preferred over del+ins on ties)."""
    n, m = len(ref), len(hyp)
    if n == 0:
        return [_AlOp(_AL_INS, None, h0 + j) for j in range(m)]
    if m == 0:
        return [_AlOp(_AL_DEL, r0 + i, None) for i in range(n)]
    if n * m > _AL_MAX_GAP_CELLS:
        k = min(n, m)
        ops = [_AlOp(_AL_OK if ref[i] == hyp[i] else _AL_SUB, r0 + i, h0 + i) for i in range(k)]
        ops += [_AlOp(_AL_DEL, r0 + i, None) for i in range(k, n)]
        ops += [_AlOp(_AL_INS, None, h0 + j) for j in range(k, m)]
        return ops
    prev_row = list(range(m + 1))
    rows = [prev_row]
    for i in range(1, n + 1):
        row = [i] + [0] * m
        ri = ref[i - 1]
        for j in range(1, m + 1):
            row[j] = min(prev_row[j - 1] + (ri != hyp[j - 1]), prev_row[j] + 1, row[j - 1] + 1)
        rows.append(row)
        prev_row = row
    ops: list[_AlOp] = []
    i, j = n, m
    while i > 0 or j > 0:
        if i > 0 and j > 0 and rows[i][j] == rows[i - 1][j - 1] + (ref[i - 1] != hyp[j - 1]):
            ops.append(_AlOp(_AL_OK if ref[i - 1] == hyp[j - 1] else _AL_SUB, r0 + i - 1, h0 + j - 1))
            i, j = i - 1, j - 1
        elif i > 0 and rows[i][j] == rows[i - 1][j] + 1:
            ops.append(_AlOp(_AL_DEL, r0 + i - 1, None))
            i -= 1
        else:
            ops.append(_AlOp(_AL_INS, None, h0 + j - 1))
            j -= 1
    return ops[::-1]


def _al_align(ref: list[str], hyp: list[str], n: int = 4) -> _Alignment:
    """Locate ``hyp`` inside ``ref`` (anchors: n-grams unique in both, chained
    by LIS) and align it word by word between the anchors."""
    if not hyp:
        return _Alignment([], 0, 0, 0, 0, 0, 0)
    rg = _al_ngrams(ref, n)
    hg = _al_ngrams(hyp, n)
    pairs = sorted((h, rg[g]) for g, h in hg.items() if g in rg)
    chain = _al_main_run(_al_lis(pairs))
    if not chain:
        return _Alignment([], 0, 0, len(hyp), 0, 0, 0)
    matched: list[tuple[int, int]] = []
    for h, r in chain:
        for k in range(n):
            if not matched or (h + k > matched[-1][0] and r + k > matched[-1][1]):
                matched.append((h + k, r + k))
    ops: list[_AlOp] = []
    coarse = 0
    for (h_a, r_a), (h_b, r_b) in itertools.pairwise(matched):
        ops.append(_AlOp(_AL_OK, r_a, h_a))
        gr, gh = ref[r_a + 1:r_b], hyp[h_a + 1:h_b]
        if gr or gh:
            if len(gr) * len(gh) > _AL_MAX_GAP_CELLS:
                coarse += 1
            ops.extend(_al_levenshtein_ops(gr, gh, r_a + 1, h_a + 1))
    h_last, r_last = matched[-1]
    ops.append(_AlOp(_AL_OK, r_last, h_last))
    return _Alignment(ops, matched[0][1], r_last + 1, matched[0][0], len(hyp) - h_last - 1,
                      len(chain), coarse)


def _al_miss_runs(ops: list[_AlOp], count_sub: bool) -> list[tuple[int, int]]:
    """``(start, end)`` of each run of consecutive reference words in ``ops``
    that are deleted, or with ``count_sub`` deleted or substituted."""
    out: list[tuple[int, int]] = []
    start = end = -1
    for op in ops:
        if op.kind == _AL_INS:
            continue
        if op.kind == _AL_DEL or (count_sub and op.kind == _AL_SUB):
            if start < 0:
                start = op.ref
            end = op.ref + 1
        elif start >= 0:
            out.append((start, end))
            start = -1
    if start >= 0:
        out.append((start, end))
    return out


def _al_dropped_spans(al: _Alignment, ref: list[str], hyp: list[str]) -> list[tuple[int, int]]:
    """Every run of reference words the hypothesis is missing, as ``(start, end)``.

    Inside the anchored range a run is consecutive deletions. Before the first
    anchor and after the last, both sides are aligned word by word and a run is
    consecutive reference words with no exact match; an edge where under half
    the reference words match exactly is one run as a whole (invented text
    pairs up common words by chance)."""
    def edge(r0: int, r1: int, h0: int, h1: int) -> list[tuple[int, int]]:
        ops = _al_levenshtein_ops(ref[r0:r1], hyp[h0:h1], r0, h0)
        if 2 * sum(op.kind == _AL_OK for op in ops) < r1 - r0:
            return [(r0, r1)] if r1 > r0 else []
        return _al_miss_runs(ops, count_sub=True)

    if not al.ops:
        return edge(0, len(ref), 0, len(hyp))
    h_end = len(hyp) - al.hyp_tail
    return (edge(0, al.ref_start, 0, al.hyp_head) + _al_miss_runs(al.ops, count_sub=False)
            + edge(al.ref_end, len(ref), h_end, len(hyp)))


# ---------------------------------------------------------------------------
# Nemotron drop guard (CONTRACT §2.22): detection, retries and fills.
# ---------------------------------------------------------------------------

GUARD_VERSION = "drop_guard@v1"
_GUARD_TH: dict[str, float] = {
    "drop_min": 5, "fill_min": 8, "diverge_min": 40, "insert_min": 15,
    "ratio_lo": 0.97, "ratio_hi": 1.03, "ratio_slack": 40, "min_ref_words": 40,
    "anchor_min": 0.5, "loop_n": 8, "loop_repeats": 3,
    "rate_rel": 0.75, "echo_words": 30, "echo_share": 0.5,
    "retry_pad": 10.0, "retry_max": 90.0, "snap": 20.0, "attempts": 3,
    "clip_ratio_lo": 0.9, "clip_ratio_hi": 1.1, "clip_ratio_slack": 25,
}
_GUARD_WINDOW_KINDS = frozenset({"ratio", "unanchored", "loop", "rate", "echo"})


class _GWord:
    """One written word: its raw form, its normalised keys (``1893`` has three),
    its reference-anchored time, its source (``n`` Nemotron, ``ref`` filled
    from the reference) and, when filled, its index in the reference words."""

    __slots__ = ("raw", "keys", "t", "src", "ref_i")

    def __init__(self, raw: str, keys: list[str], t: float = math.nan, src: str = "n",
                 ref_i: int = -1) -> None:
        self.raw = raw
        self.keys = keys
        self.t = t
        self.src = src
        self.ref_i = ref_i


def _g_words_of(text: str) -> list[_GWord]:
    out: list[_GWord] = []
    for raw, norm in _tn_tokenize(text):
        if raw or not out:
            out.append(_GWord(raw or norm, []))
        out[-1].keys.append(_tn_name_key(norm))
    return out


def _g_dedupe_ref(words: list[list[Any]]) -> tuple[list[list[Any]], int]:
    """``words`` without the reference's repeats of itself: a word dropped when
    an earlier kept word with the same keys overlaps it in time (or starts at
    the same instant). Two spoken words never share time, so such a pair is a
    seam duplicate in the reference — parakeet re-emitting a passage with the
    same timestamps — not speech. Kept as the truth, it reads as a Nemotron
    drop. Returns (kept words, words dropped)."""
    seen: dict[tuple[str, ...], tuple[list[float], list[float]]] = {}
    kept: list[list[Any]] = []
    for row in words:
        w, s, e = row[0], float(row[1]), float(row[2])
        starts, ends = seen.setdefault(tuple(_tn_keys(str(w))), ([], []))
        # Kept same-key intervals are disjoint, so the latest start before this
        # word's end has the latest end of them: the only one that can overlap.
        i = (bisect.bisect_left(starts, e) if e > s else bisect.bisect_right(starts, s)) - 1
        if i >= 0 and (ends[i] > s or starts[i] == s):
            continue
        j = bisect.bisect_right(starts, s)
        starts.insert(j, s)
        ends.insert(j, e)
        kept.append(row)
    return kept, len(words) - len(kept)


class _GRef:
    """The reference words ([word, start, end]) flattened to keys, each key with
    its word's times, after `_g_dedupe_ref` (``dropped`` counts what it took
    out). Parakeet's words are time-ordered, so `between` bisects (with a
    linear scan for a reference that is not)."""

    def __init__(self, words: list[list[Any]], keys: list[str] | None = None,
                 s: list[float] | None = None, e: list[float] | None = None,
                 word_of: list[int] | None = None) -> None:
        self.words = words
        self.keys = keys if keys is not None else []
        self.s = s if s is not None else []
        self.e = e if e is not None else []
        self.word_of = word_of if word_of is not None else []
        self._sorted: tuple[int, bool] | None = None  # (len(s) when checked, sorted?)
        self.dropped = 0

    @classmethod
    def build(cls, words: list[list[Any]]) -> "_GRef":
        kept, dropped = _g_dedupe_ref(words)
        r = cls(kept)
        r.dropped = dropped
        for i, (w, s, e) in enumerate(kept):
            for k in _tn_keys(str(w)):
                r.keys.append(k)
                r.s.append(float(s))
                r.e.append(float(e))
                r.word_of.append(i)
        return r

    def between(self, a: float, b: float) -> list[int]:
        """Key indices whose word starts in [a, b)."""
        s = self.s
        if self._sorted is None or self._sorted[0] != len(s):
            self._sorted = (len(s), all(x <= y for x, y in itertools.pairwise(s)))
        if self._sorted[1]:
            return list(range(bisect.bisect_left(s, a), bisect.bisect_left(s, b)))
        return [i for i, t in enumerate(s) if a <= t < b]

    def fill_words(self, a: float, b: float) -> list[_GWord]:
        seen: list[_GWord] = []
        for i, (w, s, _) in enumerate(self.words):
            if a <= float(s) < b:
                seen.append(_GWord(str(w), _tn_keys(str(w)), float(s), "ref", i))
        return [w for w in seen if w.keys]


def _g_flat(words: list[_GWord]) -> tuple[list[str], list[int]]:
    keys: list[str] = []
    owner: list[int] = []
    for i, w in enumerate(words):
        keys.extend(w.keys)
        owner.extend([i] * len(w.keys))
    return keys, owner


def _g_full_ops(ref: list[str], hyp: list[str]) -> list[_AlOp]:
    """``_al_align`` plus word-by-word alignment of the unanchored head and tail."""
    al = _al_align(ref, hyp)
    if not al.ops:
        return _al_levenshtein_ops(ref, hyp)
    h_end = len(hyp) - al.hyp_tail
    return (_al_levenshtein_ops(ref[:al.ref_start], hyp[:al.hyp_head]) + al.ops
            + _al_levenshtein_ops(ref[al.ref_end:], hyp[h_end:], al.ref_end, h_end))


def _g_anchor_times(ops: list[_AlOp], ref: _GRef, n_hyp: int) -> list[float]:
    """A time per hypothesis key: its reference word's start for a match or a
    substitution; an insertion takes the previous matched time (the next one
    before any match)."""
    t: list[float] = [math.nan] * n_hyp
    last = math.nan
    for op in ops:
        if op.kind in (_AL_OK, _AL_SUB):
            last = ref.s[op.ref]
            t[op.hyp] = last
        elif op.kind == _AL_INS:
            t[op.hyp] = last
    nxt = math.nan
    for i in range(n_hyp - 1, -1, -1):
        if math.isnan(t[i]):
            t[i] = nxt
        else:
            nxt = t[i]
    return t


def _g_stamp(words: list[_GWord], ref: _GRef, fallback: float = 0.0) -> list[_AlOp]:
    """Align ``words`` to ``ref`` and set each word's time from its first key."""
    keys, owner = _g_flat(words)
    ops = _g_full_ops(ref.keys, keys)
    times = _g_anchor_times(ops, ref, len(keys))
    for w in words:
        w.t = math.nan
    for k, i in enumerate(owner):
        if math.isnan(words[i].t):
            words[i].t = times[k]
    for w in words:
        if math.isnan(w.t):
            w.t = fallback
    return ops


class _GFlag:
    """One guard finding: kind drop|diverge|insert|ratio|unanchored|loop|rate|echo
    over [t0, t1]; ``words`` = reference words (drop/diverge) or Nemotron words
    (insert); r0/r1 = the reference key range of a drop/diverge."""

    __slots__ = ("kind", "t0", "t1", "words", "window", "detail", "r0", "r1")

    def __init__(self, kind: str, t0: float, t1: float, words: int = 0,
                 window: int | None = None, detail: str = "", r0: int = -1, r1: int = -1) -> None:
        self.kind = kind
        self.t0 = t0
        self.t1 = t1
        self.words = words
        self.window = window
        self.detail = detail
        self.r0 = r0
        self.r1 = r1

    def as_dict(self) -> dict[str, Any]:
        return {"kind": self.kind, "t0": round(self.t0, 2), "t1": round(self.t1, 2),
                "words": self.words, "window": self.window, "detail": self.detail}


def _g_is_ref_repeat(keys: list[str], a: int, b: int) -> bool:
    """A reference run that repeats the words just before it (parakeet stutter)."""
    n = b - a
    return a - n >= 0 and keys[a - n:a] == keys[a:b]


def _g_miss_spans(ops: list[_AlOp], ref: _GRef, hyp: list[str], th: dict[str, float]) -> list[_GFlag]:
    """Drop flags: deleted runs (and unmatched edges), and long runs of reference
    words with no exact match (invented text aligned as substitutions)."""
    flags: list[_GFlag] = []
    al = _al_align(ref.keys, hyp)
    for a, b in _al_dropped_spans(al, ref.keys, hyp):
        if b - a >= th["drop_min"] and not _g_is_ref_repeat(ref.keys, a, b):
            flags.append(_GFlag("drop", ref.s[a], ref.e[b - 1], b - a, r0=a, r1=b))
    start = -1
    run = 0
    covered = [(f.t0, f.t1) for f in flags]

    def close(end: int) -> None:
        if run >= th["diverge_min"]:
            t0, t1 = ref.s[start], ref.e[end - 1]
            if not any(c0 <= t0 and t1 <= c1 for c0, c1 in covered):
                flags.append(_GFlag("diverge", t0, t1, run, r0=start, r1=end))

    for op in ops:
        if op.kind == _AL_INS:
            continue
        if op.kind == _AL_OK:
            if start >= 0:
                close(op.ref)
            start, run = -1, 0
        else:
            if start < 0:
                start = op.ref
            run += 1
    if start >= 0:
        close(len(ref.keys))
    return flags


def _g_insert_spans(ops: list[_AlOp], ref: _GRef, th: dict[str, float]) -> list[_GFlag]:
    flags: list[_GFlag] = []
    run, t0 = 0, math.nan
    last = ref.s[0] if ref.s else 0.0
    for op in ops:
        if op.kind == _AL_INS:
            if not run:
                t0 = last
            run += 1
            continue
        if run >= th["insert_min"]:
            flags.append(_GFlag("insert", t0, ref.s[op.ref], run))
        run = 0
        last = ref.e[op.ref]
    if run >= th["insert_min"]:
        flags.append(_GFlag("insert", t0, ref.e[-1] if ref.e else t0, run))
    return flags


def _g_has_loop(keys: list[str], ref_keys: list[str], n: int, repeats: int) -> str:
    """An ``n``-gram written at least ``repeats`` times, more often than the
    reference says it in the same span (a refrain the book repeats is no loop)."""
    grams = collections.Counter(tuple(keys[i:i + n]) for i in range(len(keys) - n + 1))
    if not grams:
        return ""
    g, c = grams.most_common(1)[0]
    if c < repeats:
        return ""
    in_ref = sum(tuple(ref_keys[i:i + n]) == g for i in range(len(ref_keys) - n + 1))
    return " ".join(g) if c > in_ref + 1 else ""


def _g_term_keys(terms: list[str]) -> set[str]:
    return {k for term in terms for k in _tn_keys(term)}


def _g_letters(keys: list[str]) -> int:
    return sum(len(k) for k in keys)


def _g_off_ratio(hyp: list[str], ref: list[str], lo: float, hi: float, slack: float) -> bool:
    """Hypothesis length outside lo-hi of the reference's, by at least ``slack`` letters."""
    h, r = _g_letters(hyp), _g_letters(ref)
    return (h < lo * r or h > hi * r) and abs(h - r) >= slack


def _g_is_echo(head: list[str], ref_keys: list[str], tk: set[str], share: float) -> bool:
    """Most of ``head`` is context-term words the reference does not say here."""
    if not tk or len(head) < 10:
        return False
    said = set(ref_keys)
    return sum(k in tk and k not in said for k in head) >= share * len(head)


def _g_completion_rate(meta: dict[str, Any] | None, ref_words: int) -> float | None:
    """Completion tokens per reference word (about 1.2-1.3 for a clean window)."""
    usage = (meta or {}).get("usage") or {}
    n = usage.get("completion_tokens") if isinstance(usage, dict) else None
    if isinstance(n, bool) or not isinstance(n, (int, float)) or ref_words <= 0:
        return None
    return n / ref_words


def _g_window_flags(ref: _GRef, wins: list[list[Any]], win_words: list[list[_GWord]],
                    ops: list[_AlOp], owner: list[int], word_win: list[int],
                    meta: list[dict[str, Any] | None], terms: list[str], th: dict[str, float],
                    drops: list[_GFlag]) -> list[_GFlag]:
    """Window failures. The length ratio counts the reference words of ``drops``
    as present: a skip flagged on its own is retried on its own span and need
    not send the whole window back."""
    flags: list[_GFlag] = []
    dropped = {j for f in drops if f.r0 >= 0 for j in range(f.r0, f.r1)}
    ok_per_win = collections.Counter(word_win[owner[op.hyp]] for op in ops if op.kind == _AL_OK)
    tk = _g_term_keys(terms)
    spans = [ref.between(a, b) for a, b, *_ in wins]
    n_refs = [len(idx) for idx in spans]
    rates = [_g_completion_rate(m, n) for n, m in zip(n_refs, meta)]
    big = [n >= th["min_ref_words"] for n in n_refs]
    usable = [r for r, ok in zip(rates, big) if ok and r is not None]
    median = statistics.median(usable) if usable else None
    for i, ((a, b, *_), ws) in enumerate(zip(wins, win_words)):
        n_ref = n_refs[i]
        rk = [ref.keys[j] for j in spans[i]]
        hk = [k for w in ws for k in w.keys]
        why: list[tuple[str, str]] = []
        if big[i]:
            known = [ref.keys[j] for j in spans[i] if j in dropped]
            if _g_off_ratio(hk + known, rk, th["ratio_lo"], th["ratio_hi"], th["ratio_slack"]):
                why.append(("ratio", f"{len(hk)}/{n_ref} words, {_g_letters(hk)}/{_g_letters(rk)} letters"))
            if ok_per_win[i] < th["anchor_min"] * n_ref:
                why.append(("unanchored", f"{ok_per_win[i]}/{n_ref} matched"))
            r = rates[i]
            if r is not None and median and r < th["rate_rel"] * median:
                why.append(("rate", f"{r:.2f} tokens/word (median {median:.2f})"))
        loop = _g_has_loop(hk, rk, int(th["loop_n"]), int(th["loop_repeats"]))
        if loop:
            why.append(("loop", loop))
        head = hk[:int(th["echo_words"])]
        if _g_is_echo(head, rk, tk, th["echo_share"]):
            why.append(("echo", " ".join(head[:12])))
        for kind, detail in why:
            flags.append(_GFlag(kind, a, b, n_ref, i, detail))
    return flags


def _g_plan_clips(spans: list[tuple[float, float]], silences: list[float], duration: float,
                  th: dict[str, float]) -> list[tuple[float, float]]:
    """Silence-cut clips of at most ``retry_max`` s covering every span plus
    ``retry_pad``: a clip starts at the last silence up to ``snap`` s before the
    padded span and ends at the first silence up to ``snap`` s after it; a span
    too long for one clip is cut at the last silence past half of each clip.
    Clips never overlap."""
    pad, maxlen, snap = th["retry_pad"], th["retry_max"], th["snap"]
    iv = sorted((max(0.0, a - pad), min(duration, b + pad)) for a, b in spans)
    merged: list[list[float]] = []
    for a, b in iv:
        if merged and a <= merged[-1][1]:
            merged[-1][1] = max(merged[-1][1], b)
        else:
            merged.append([a, b])
    sil = sorted(silences)
    out: list[tuple[float, float]] = []
    for lo, hi in merged:
        before = [s for s in sil if lo - snap <= s <= lo]
        a = before[-1] if before else lo
        if out:
            a = max(a, out[-1][1])
        while a < hi:
            limit = min(duration, a + maxlen)
            if hi <= limit:
                after = [s for s in sil if hi <= s <= min(limit, hi + snap)]
                b = after[0] if after else hi
            else:
                cut = [s for s in sil if a + maxlen / 2 < s <= limit]
                b = cut[-1] if cut else limit
            if b - a < 0.05:
                break
            out.append((round(a, 3), round(b, 3)))
            a = b
    return out


def _g_check_clip(ref: _GRef, a: float, b: float, text: str, terms: list[str],
                  th: dict[str, float]) -> tuple[bool, list[_GWord], list[str]]:
    """Whether a retry of [a, b) is clean against the reference over the same span."""
    idx = ref.between(a, b)
    sub = _GRef(ref.words, [ref.keys[i] for i in idx], [ref.s[i] for i in idx],
                [ref.e[i] for i in idx], [ref.word_of[i] for i in idx])
    words = _g_words_of(text)
    keys, _ = _g_flat(words)
    ops = _g_stamp(words, sub, a)
    why: list[str] = []
    n = len(sub.keys)
    for f in _g_miss_spans(ops, sub, keys, th):
        # The cut sits in a pause, but a reference word can straddle it: allow
        # a short miss at the very edge of the clip.
        at_edge = f.r0 <= 1 or f.r1 >= n - 1
        if f.words >= th["fill_min"] or not at_edge:
            why.append(f"{f.kind} {f.words}")
    if n and _g_off_ratio(keys, sub.keys, th["clip_ratio_lo"], th["clip_ratio_hi"],
                          th["clip_ratio_slack"]):
        why.append(f"ratio {len(keys)}/{n}")
    if not n and len(keys) >= th["insert_min"]:
        why.append(f"insert {len(keys)}")
    if _g_has_loop(keys, sub.keys, int(th["loop_n"]), int(th["loop_repeats"])):
        why.append("loop")
    if _g_is_echo(keys[:int(th["echo_words"])], sub.keys, _g_term_keys(terms), th["echo_share"]):
        why.append("echo")
    return not why, words, why


def _g_replace(cur: list[_GWord], a: float, b: float, new: list[_GWord]) -> list[_GWord]:
    """``cur`` with every word anchored in [a, b) swapped for ``new``. The sort
    is stable, so words sharing a time keep their order."""
    keep = [w for w in cur if not a <= w.t < b]
    return sorted(keep + new, key=lambda w: w.t)


def _g_restamp(final: list[_GWord], ref: _GRef) -> None:
    """Re-anchor Nemotron words after splicing; filled words keep their times."""
    keep = {id(w): w.t for w in final if w.src == "ref"}
    _g_stamp(final, ref)
    for w in final:
        if id(w) in keep:
            w.t = keep[id(w)]
    final.sort(key=lambda w: w.t)


def _guard_track(ref_words: list[list[Any]], raw: dict[str, Any], terms: list[str],
                 silences: list[float], duration: float, transcribe: Any | None,
                 th: dict[str, float] | None = None) -> tuple[list[_GWord], dict[str, Any]]:
    """Run the whole guard on one track: (final words, report).

    ``raw`` = {"windows": [[a, b, text], ...], "window_meta": [{"usage": ...}|None, ...]};
    ``transcribe(a, b, attempt)`` returns the text of audio [a, b) for retry
    ``attempt`` (0-based), or None for no retries. A failed retry request is a
    failed try, never a failed track — except a lost claim, which stops it."""
    th = {**_GUARD_TH, **(th or {})}
    ref = _GRef.build(ref_words)
    wins = raw.get("windows") or [[0.0, duration, raw.get("text", "")]]
    meta = raw.get("window_meta") or [None] * len(wins)
    win_words = [_g_words_of(w[2]) for w in wins]
    words: list[_GWord] = []
    word_win: list[int] = []
    for i, ws in enumerate(win_words):
        words.extend(ws)
        word_win.extend([i] * len(ws))
    keys, owner = _g_flat(words)
    ops = _g_stamp(words, ref)
    drops = _g_miss_spans(ops, ref, keys, th)
    flags = (drops + _g_insert_spans(ops, ref, th)
             + _g_window_flags(ref, wins, win_words, ops, owner, word_win, meta, terms, th, drops))
    flags.sort(key=lambda f: (f.t0, f.kind))

    # 1. retry every flagged span on short clips
    clips = _g_plan_clips([(f.t0, f.t1) for f in flags], silences, duration, th)
    clip_rows: list[dict[str, Any]] = []
    accepted: list[tuple[float, float, list[_GWord]]] = []
    retry_wall = 0.0
    for a, b in clips:
        causes = sorted({f.kind for f in flags if f.t0 < b and f.t1 >= a})
        row: dict[str, Any] = {"a": a, "b": b, "causes": causes, "tries": [], "result": "not_tried"}
        if transcribe is not None:
            row["result"] = "failed"
            for attempt in range(int(th["attempts"])):
                t = time.perf_counter()
                try:
                    text = transcribe(a, b, attempt)
                    ok, new, why = _g_check_clip(ref, a, b, text, terms, th)
                except _ClaimLost:
                    raise
                except Exception as exc:  # noqa: BLE001 — a failed request is a failed try
                    ok, new, why = False, [], [_report_text(f"error {type(exc).__name__}: {exc}", 200)]
                wall = time.perf_counter() - t
                retry_wall += wall
                row["tries"].append({"attempt": attempt, "ok": ok, "why": why, "wall": round(wall, 2)})
                if ok:
                    row["result"] = "retry_ok"
                    accepted.append((a, b, new))
                    break
        clip_rows.append(row)

    final = list(words)
    for a, b, new in accepted:
        final = _g_replace(final, a, b, new)

    # 2. fill: failed window clips whole, then every remaining long missing run
    spans: list[dict[str, Any]] = []
    for row in clip_rows:
        if row["result"] == "retry_ok":
            spans.append({"t0": row["a"], "t1": row["b"], "kinds": row["causes"], "action": "retry_ok"})
        elif (_GUARD_WINDOW_KINDS | {"diverge"}) & set(row["causes"]):
            fill = ref.fill_words(row["a"], row["b"])
            final = _g_replace(final, row["a"], row["b"], fill)
            spans.append({"t0": row["a"], "t1": row["b"], "kinds": row["causes"], "action": "filled",
                          "ref_words": len(fill)})
        elif "insert" in row["causes"]:
            spans.append({"t0": row["a"], "t1": row["b"], "kinds": row["causes"], "action": "unverified"})
    _g_restamp(final, ref)
    fkeys, _ = _g_flat(final)
    fops = _g_full_ops(ref.keys, fkeys)
    for f in _g_miss_spans(fops, ref, fkeys, th):
        if f.words >= th["fill_min"]:
            a = ref.s[f.r0]
            b = ref.s[f.r1] if f.r1 < len(ref.s) else math.inf
            fill = ref.fill_words(a, b) if b > a else []
            if not fill:
                # Only a reference out of time order gets here (the run's next
                # word starts no later than its first): nothing to fill from.
                log.warning("Guard: missing run of %d reference words at %.2f-%.2f s has an "
                            "empty fill span (%.2f-%.2f s); skipped", f.words, f.t0, f.t1, a, b)
                spans.append({"t0": round(f.t0, 2), "t1": round(f.t1, 2), "kinds": [f.kind],
                              "action": "skipped_invalid_span", "ref_words": f.words})
                continue
            final = _g_replace(final, a, b, fill)
            spans.append({"t0": round(a, 2), "t1": round(f.t1, 2), "kinds": [f.kind],
                          "action": "filled", "ref_words": len(fill)})
        else:
            spans.append({"t0": round(f.t0, 2), "t1": round(f.t1, 2), "kinds": [f.kind],
                          "action": "unresolved", "ref_words": f.words})

    # 3. the residual check against the reference
    fkeys, _ = _g_flat(final)
    residual = [b - a for a, b in _al_dropped_spans(_al_align(ref.keys, fkeys), ref.keys, fkeys)]
    inserts = _g_insert_spans(_g_full_ops(ref.keys, fkeys), ref, th)
    tried = [r for r in clip_rows if r["tries"]]
    report = {
        "version": GUARD_VERSION,
        "flags": [f.as_dict() for f in flags],
        "clips": clip_rows,
        "spans": spans,
        "counts": {
            "flags": len(flags),
            "flags_by_kind": dict(collections.Counter(f.kind for f in flags)),
            "clips": len(clip_rows), "tries": sum(len(r["tries"]) for r in clip_rows),
            "retry_ok": sum(r["result"] == "retry_ok" for r in clip_rows),
            "retry_failed": sum(r["result"] == "failed" for r in clip_rows),
            "first_try_ok": sum(bool(r["tries"]) and r["tries"][0]["ok"] for r in clip_rows),
            "fills": sum(s["action"] == "filled" for s in spans),
            "unresolved": sum(s["action"] == "unresolved" for s in spans),
            "unverified": sum(s["action"] == "unverified" for s in spans),
            "skipped_invalid_span": sum(s["action"] == "skipped_invalid_span" for s in spans),
            "ref_duplicates": ref.dropped,
        },
        "filled_words": sum(1 for w in final if w.src == "ref"),
        "words": len(final),
        "ref_words": len(ref.words),
        "retry_wall_sec": round(retry_wall, 2),
        "retried_audio_sec": round(sum(r["b"] - r["a"] for r in tried), 1),
        "residual": {"longest_run": max(residual, default=0),
                     "runs_ge8": sum(n >= 8 for n in residual),
                     "insert_runs": len(inserts),
                     "longest_insert": max((f.words for f in inserts), default=0)},
    }
    return final, report


def _g_word_rows(final: list[_GWord], ref: _GRef) -> list[list[Any]]:
    """[word, start, end] (plus ``"ref"`` for filled words), times from the
    reference: a matched or substituted word takes its reference word's start
    and end, an inserted word sits between its neighbours, a filled word keeps
    its reference word's times."""
    keys, owner = _g_flat(final)
    ops = _g_full_ops(ref.keys, keys)
    se: list[list[float]] = [[math.nan, math.nan] for _ in final]
    for op in ops:
        if op.hyp is None or op.ref is None:
            continue
        w = se[owner[op.hyp]]
        if math.isnan(w[0]):
            w[0] = ref.s[op.ref]
        w[1] = ref.e[op.ref]
    for i, w in enumerate(final):
        if w.src == "ref" and 0 <= w.ref_i < len(ref.words):
            se[i] = [float(ref.words[w.ref_i][1]), float(ref.words[w.ref_i][2])]
    prev_end = 0.0
    nxt_start = [math.nan] * len(se)
    upcoming = math.nan
    for i in range(len(se) - 1, -1, -1):
        nxt_start[i] = upcoming
        if not math.isnan(se[i][0]):
            upcoming = se[i][0]
    for i in range(len(se)):
        if math.isnan(se[i][0]):
            nxt = nxt_start[i] if not math.isnan(nxt_start[i]) else prev_end
            se[i] = [prev_end, max(prev_end, nxt)]
        prev_end = se[i][1]
    return [[w.raw, round(s, 3), round(e, 3), *(["ref"] if w.src == "ref" else [])]
            for w, (s, e) in zip(final, se)]


# ---------------------------------------------------------------------------
# Nemotron pass (CONTRACT §2.22): server, requests, provider
# ---------------------------------------------------------------------------

_NEMOTRON_MODEL_SHA256: str | None = None  # sha256 of ASR_NEMOTRON_MODEL_FILE, set by load()
_NEMOTRON_PAUSE_SECONDS = 0.3     # a gap between reference words this long is a pause
_NEMOTRON_RETRY_ATTEMPTS = 2      # request tries per guard retry clip (the bench's)
_NEMOTRON_STOP_TIMEOUT_SECONDS = 30.0
_NEMOTRON_PROBE_TIMEOUT_SECONDS = 5.0
_NEMOTRON_ERROR_MAX = 500


def _nemotron_opener() -> urllib.request.OpenerDirector:
    """urllib opener for the nemo-speech server: no environment proxies (the
    server is local) and no redirects."""
    return urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())


def _nemotron_deadline(audio_seconds: float, timeout: float | None = None) -> float:
    """Seconds one nemo-speech request may take before it is abandoned and sent
    again: ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS when > 0, else 30 s + 0.1 × the
    request's seconds of audio (about ten times the latency measured on
    desktop-2 — 1.3 s for 120 s, 3.4 s for 300 s, 14 s for 1,200 s — plus slack
    for a busy server)."""
    if timeout is None:
        timeout = ASR_NEMOTRON_REQUEST_TIMEOUT
    if timeout and timeout > 0:
        return float(timeout)
    return 30.0 + 0.1 * audio_seconds


def _nemotron_post(opener: Any, url: str, body: dict[str, Any], deadline: float,
                   attempts: int) -> dict[str, Any]:
    """POST *body* and return the JSON reply. A request with no reply after
    *deadline* seconds (or a dropped connection) is abandoned and sent again,
    *attempts* times in all; an HTTP error status is not resent."""
    data = json.dumps(body).encode("utf-8")
    attempts = max(1, int(attempts))
    for attempt in range(1, attempts + 1):
        req = urllib.request.Request(url, data=data, method="POST",
                                     headers={"Content-Type": "application/json"})
        try:
            with opener.open(req, timeout=deadline) as resp:
                raw = resp.read()
        except urllib.error.HTTPError as exc:
            detail = _api_error_text(exc.read() if exc.fp is not None else b"")
            raise RuntimeError(f"nemo-speech HTTP {exc.code}: {detail}") from None
        except (TimeoutError, urllib.error.URLError, ConnectionError, http.client.HTTPException) as exc:
            log.warning("nemo-speech request failed (%s), deadline %.0f s, attempt %d/%d",
                        exc, deadline, attempt, attempts)
            if attempt == attempts:
                raise RuntimeError(f"nemo-speech: no reply in {attempts} attempt(s): {exc}") from None
            continue
        try:
            reply = json.loads(raw)
        except ValueError:
            raise RuntimeError("nemo-speech returned a reply that is not JSON") from None
        if not isinstance(reply, dict):
            raise RuntimeError("nemo-speech returned a reply that is not a JSON object")
        return reply
    raise AssertionError("unreachable")


def _nemotron_parse_reply(reply: dict[str, Any]) -> tuple[str, dict[str, Any]]:
    """A chat.completion → (text, meta{finish_reason, usage}). The reply's word
    timestamps are not used (they drift on long windows)."""
    try:
        choice = reply["choices"][0]
        content = choice["message"]["content"]
    except (KeyError, IndexError, TypeError):
        raise RuntimeError("nemo-speech reply has no choices[0].message.content") from None
    if not isinstance(content, str):
        raise RuntimeError("nemo-speech reply content is not a string")
    usage = reply.get("usage")
    return content.strip(), {"finish_reason": choice.get("finish_reason"),
                             "usage": usage if isinstance(usage, dict) else None}


def _nemotron_prompt(terms: list[str]) -> str:
    """The instruction plus the lexicon's terms, whole and in claim order."""
    return NEMOTRON_INSTRUCTION + (f" Context terms: {', '.join(terms)}." if terms else "")


class _NemotronClient:
    """One nemo-speech server's /v1/chat/completions, for one model id."""

    def __init__(self, base_url: str, model_id: str, opener: Any | None = None) -> None:
        self.url = base_url.rstrip("/") + "/v1/chat/completions"
        self.model_id = model_id
        self.opener = opener or _nemotron_opener()

    def request_body(self, wav: bytes, terms: list[str], temperature: float | None = None,
                     seed: int | None = None) -> dict[str, Any]:
        body: dict[str, Any] = {
            "model": self.model_id, "language": TRANSCRIPT_LANGUAGE,
            "timestamp_granularities": ["word"],
            "messages": [{"role": "user", "content": [
                {"type": "text", "text": _nemotron_prompt(terms)},
                {"type": "input_audio", "input_audio": {
                    "data": base64.b64encode(wav).decode("ascii"), "format": "wav"}}]}],
        }
        if temperature is not None:
            body["temperature"] = temperature
        if seed is not None:
            body["seed"] = seed
        return body

    def transcribe(self, wav: bytes, audio_seconds: float, terms: list[str], *,
                   temperature: float | None = None, seed: int | None = None,
                   attempts: int | None = None) -> tuple[str, dict[str, Any]]:
        body = self.request_body(wav, terms, temperature, seed)
        reply = _nemotron_post(self.opener, self.url, body, _nemotron_deadline(audio_seconds),
                               ASR_NEMOTRON_REQUEST_ATTEMPTS if attempts is None else attempts)
        return _nemotron_parse_reply(reply)


def _nemotron_model_id(base_url: str, opener: Any, timeout: float) -> str:
    """The first model id GET /v1/models lists (a required request field)."""
    with opener.open(base_url.rstrip("/") + "/v1/models", timeout=timeout) as resp:
        doc = json.loads(resp.read())
    try:
        model_id = doc["data"][0]["id"]
    except (KeyError, IndexError, TypeError):
        raise RuntimeError("nemo-speech /v1/models lists no model") from None
    if not isinstance(model_id, str) or not model_id:
        raise RuntimeError("nemo-speech /v1/models lists no model id")
    return model_id


def _nemotron_answers(base_url: str, opener: Any) -> bool:
    """Whether anything answers HTTP at *base_url* (any status counts)."""
    try:
        with opener.open(base_url.rstrip("/") + "/v1/models",
                         timeout=_NEMOTRON_PROBE_TIMEOUT_SECONDS):
            return True
    except urllib.error.HTTPError:
        return True
    except (OSError, http.client.HTTPException, ValueError):
        return False


def _windows_kill_on_close_job(proc: Any) -> Any:
    """Put *proc* in a Windows job object that kills it when the last handle to
    the job closes — i.e. when the runner process ends, however it ends — so a
    stopped or crashed service never leaves the model on the GPU. Returns the
    job handle (keep it open while the child runs), or None off Windows or on
    any failure (logged; the runner still stops the child itself)."""
    if os.name != "nt":
        return None
    try:
        from ctypes import wintypes

        class _BasicLimit(ctypes.Structure):
            _fields_ = [("PerProcessUserTimeLimit", ctypes.c_int64),
                        ("PerJobUserTimeLimit", ctypes.c_int64),
                        ("LimitFlags", wintypes.DWORD),
                        ("MinimumWorkingSetSize", ctypes.c_size_t),
                        ("MaximumWorkingSetSize", ctypes.c_size_t),
                        ("ActiveProcessLimit", wintypes.DWORD),
                        ("Affinity", ctypes.c_size_t),
                        ("PriorityClass", wintypes.DWORD),
                        ("SchedulingClass", wintypes.DWORD)]

        class _IoCounters(ctypes.Structure):
            _fields_ = [(name, ctypes.c_uint64) for name in (
                "ReadOperationCount", "WriteOperationCount", "OtherOperationCount",
                "ReadTransferCount", "WriteTransferCount", "OtherTransferCount")]

        class _ExtendedLimit(ctypes.Structure):
            _fields_ = [("BasicLimitInformation", _BasicLimit),
                        ("IoInfo", _IoCounters),
                        ("ProcessMemoryLimit", ctypes.c_size_t),
                        ("JobMemoryLimit", ctypes.c_size_t),
                        ("PeakProcessMemoryUsed", ctypes.c_size_t),
                        ("PeakJobMemoryUsed", ctypes.c_size_t)]

        kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)  # type: ignore[attr-defined]
        kernel32.CreateJobObjectW.restype = wintypes.HANDLE
        kernel32.CreateJobObjectW.argtypes = [ctypes.c_void_p, wintypes.LPCWSTR]
        kernel32.SetInformationJobObject.restype = wintypes.BOOL
        kernel32.SetInformationJobObject.argtypes = [
            wintypes.HANDLE, ctypes.c_int, ctypes.c_void_p, wintypes.DWORD]
        kernel32.AssignProcessToJobObject.restype = wintypes.BOOL
        kernel32.AssignProcessToJobObject.argtypes = [wintypes.HANDLE, wintypes.HANDLE]
        kernel32.CloseHandle.argtypes = [wintypes.HANDLE]

        job = kernel32.CreateJobObjectW(None, None)
        if not job:
            raise OSError(ctypes.get_last_error(), "CreateJobObjectW failed")  # type: ignore[attr-defined]
        info = _ExtendedLimit()
        info.BasicLimitInformation.LimitFlags = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
        ok = kernel32.SetInformationJobObject(job, 9, ctypes.byref(info), ctypes.sizeof(info))
        if ok:  # 9 = JobObjectExtendedLimitInformation
            ok = kernel32.AssignProcessToJobObject(job, int(proc._handle))
        if not ok:
            err = ctypes.get_last_error()  # type: ignore[attr-defined]
            kernel32.CloseHandle(job)
            raise OSError(err, "could not put the server in a kill-on-close job object")
        return (kernel32, job)
    except Exception as exc:  # noqa: BLE001 — best-effort; stop() still ends the child
        log.warning("nemo-speech server not tied to the runner's lifetime: %s", exc)
        return None


class _NemotronServer:
    """The nemo-speech server for one Nemotron pass.

    Managed (ASR_NEMOTRON_SERVER_CMD set): `session()` refuses to start when
    something already answers at the URL, runs *before_start* (park parakeet),
    starts the server, waits for GET /v1/models, yields (model id, start
    seconds), then stops the server and runs *after_stop* (unpark parakeet).
    Unmanaged: `session()` only asks the running server for its model id.
    """

    def __init__(self, base_url: str, cmd: list[str] | None, start_timeout: float,
                 opener: Any | None = None, popen: Any = subprocess.Popen,
                 log_path: Path | None = None, poll_seconds: float = 1.0) -> None:
        self.base_url = base_url
        self.cmd = cmd
        self.start_timeout = start_timeout
        self.opener = opener or _nemotron_opener()
        self._popen = popen
        self.log_path = log_path or (RUNNER_TMP_DIR / "nemo-speech-serve.log")
        self.poll_seconds = poll_seconds
        self._proc: Any = None
        self._log: Any = None
        self._job: Any = None

    @property
    def managed(self) -> bool:
        return self.cmd is not None

    @property
    def running(self) -> bool:
        return self._proc is not None

    @contextlib.contextmanager
    def session(self, before_start: Any = None, after_stop: Any = None) -> Any:
        if not self.managed:
            yield _nemotron_model_id(self.base_url, self.opener, 30.0), None
            return
        if _nemotron_answers(self.base_url, self.opener):
            raise RuntimeError(
                "something already answers at ASR_NEMOTRON_URL; not starting a second "
                "nemo-speech server (an unknown process may hold the GPU)"
            )
        try:
            if before_start is not None:
                before_start()
            started = time.monotonic()
            model_id = self._start()
            yield model_id, round(time.monotonic() - started, 1)
        finally:
            try:
                self.stop()
            finally:
                if after_stop is not None:
                    after_stop()

    def _start(self) -> str:
        assert self.cmd is not None
        log.info("Starting nemo-speech server: %s", self.cmd[0])
        self._log = open(self.log_path, "wb")  # noqa: SIM115 — closed in stop()
        kwargs: dict[str, Any] = {"stdin": subprocess.DEVNULL, "stdout": self._log,
                                  "stderr": subprocess.STDOUT}
        if os.name == "nt":
            # Its own process group: the service's console stop events are the
            # runner's to handle (it stops the server itself).
            kwargs["creationflags"] = getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)
        try:
            self._proc = self._popen(self.cmd, **kwargs)
        except BaseException:
            self._log.close()
            self._log = None
            raise
        self._job = _windows_kill_on_close_job(self._proc)
        deadline = time.monotonic() + self.start_timeout
        while True:
            code = self._proc.poll()
            if code is not None:
                raise RuntimeError(f"nemo-speech server exited with code {code} while loading "
                                   f"(see {self.log_path})")
            try:
                model_id = _nemotron_model_id(self.base_url, self.opener,
                                              _NEMOTRON_PROBE_TIMEOUT_SECONDS)
            except (OSError, http.client.HTTPException, ValueError, RuntimeError):
                model_id = None
            if model_id:
                log.info("nemo-speech server ready (model id %s)", model_id)
                return model_id
            if time.monotonic() >= deadline:
                raise RuntimeError(
                    f"nemo-speech server did not answer within {self.start_timeout:.0f} s "
                    f"(see {self.log_path})"
                )
            time.sleep(self.poll_seconds)

    def stop(self) -> None:
        """Stop a managed server (terminate, then kill after 30 s). Idempotent."""
        proc, self._proc = self._proc, None
        try:
            if proc is not None and proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=_NEMOTRON_STOP_TIMEOUT_SECONDS)
                except subprocess.TimeoutExpired:
                    log.warning("nemo-speech server ignored terminate; killing it")
                    proc.kill()
                    proc.wait(timeout=_NEMOTRON_STOP_TIMEOUT_SECONDS)
            if proc is not None:
                log.info("nemo-speech server stopped")
        finally:
            if self._job is not None:
                kernel32, handle = self._job
                self._job = None
                kernel32.CloseHandle(handle)
            if self._log is not None:
                self._log.close()
                self._log = None


def _reference_words(segments: list[dict[str, Any]]) -> list[list[Any]]:
    """The parakeet transcript's words as [word, start, end], in time order."""
    rows = [[w.get("word", ""), float(w.get("start", 0.0)), float(w.get("end", 0.0))]
            for seg in segments for w in seg.get("words", []) or []]
    rows.sort(key=lambda r: (r[1], r[2]))
    return rows


def _reference_pauses(ref_words: list[list[Any]], min_gap: float = _NEMOTRON_PAUSE_SECONDS) -> list[float]:
    """Midpoints of the gaps of at least *min_gap* seconds between consecutive
    reference words: where windows and retry clips are cut."""
    out: list[float] = []
    for (_, _, end), (_, start, _) in itertools.pairwise(ref_words):
        if start - end >= min_gap:
            out.append(round((end + start) / 2, 3))
    return out


def _plan_windows(duration: float, pauses: list[float], window: float) -> list[tuple[float, float]]:
    """Cut [0, duration] into windows of at most *window* s, each at the last
    pause past half the window, else hard at the limit."""
    cuts: list[tuple[float, float]] = []
    start = 0.0
    sil = sorted(pauses)
    while duration - start > window:
        limit = start + window
        best = None
        for s in sil:
            if s <= start + window / 2:
                continue
            if s > limit:
                break
            best = s
        end = best if best is not None else limit
        cuts.append((start, end))
        start = end
    cuts.append((start, duration))
    return [(round(a, 3), round(b, 3)) for a, b in cuts if b - a > 0.05]


def _wav_slice(path: Path, a: float, b: float) -> bytes:
    """[a, b) of a 16-bit WAV file as a standalone WAV (bytes). Opens its own
    reader, so concurrent calls are safe."""
    with wave.open(str(path), "rb") as src:
        rate = src.getframerate()
        first = max(0, int(a * rate))
        count = max(0, min(src.getnframes(), int(b * rate)) - first)
        src.setpos(min(first, src.getnframes()))
        frames = src.readframes(count)
        buf = io.BytesIO()
        with wave.open(buf, "wb") as dst:
            dst.setnchannels(src.getnchannels())
            dst.setsampwidth(src.getsampwidth())
            dst.setframerate(rate)
            dst.writeframes(frames)
    return buf.getvalue()


def _check_job_interrupts() -> None:
    """Between Nemotron request batches and retries: stop on a lost claim
    (_ClaimLost) or a closed GPU park gate (_YieldInterrupt)."""
    ctx = _active_job
    if ctx is not None and ctx.claim_lost.is_set():
        raise _ClaimLost(f"job {ctx.job_id} is no longer claimed by {RUNNER_IDENTITY}")
    _maybe_yield_mid_job()


def _nemotron_asr_params() -> dict[str, Any]:
    """The Nemotron transcript's asr recipe params (CONTRACT §1.9, §2.22):
    configuration only, with parakeet's params as the reference's."""
    return {
        "backend": "nemotron-guard",
        "instruction": NEMOTRON_INSTRUCTION,
        "context_terms": "lexicon",
        "window_seconds": ASR_NEMOTRON_WINDOW_SECONDS,
        "decode": "greedy",
        "guard": {"version": GUARD_VERSION, "thresholds": dict(_GUARD_TH)},
        "segment_gap_seconds": SEGMENT_GAP_SECONDS,
        "segment_max_seconds": SEGMENT_MAX_SECONDS,
        "segment_max_words": SEGMENT_MAX_WORDS,
        "language": TRANSCRIPT_LANGUAGE,
        "reference_model": ASR_MODEL_ID,
        "reference": _asr_params(),
    }


def _guard_fallback(reason: str, error: str | None = None) -> dict[str, Any]:
    out: dict[str, Any] = {"outcome": "fallback", "version": GUARD_VERSION, "reason": reason}
    if error is not None:
        out["error"] = _report_text(error, _NEMOTRON_ERROR_MAX)
    return out


class NemotronGuardProvider(ASRProvider):
    """
    ASR_NEMOTRON_ENABLED (CONTRACT §2.22): parakeet first — its transcript is
    the reference and the fallback — then, for a job with a lexicon, Nemotron
    3.5 Transcribe through nemo-speech, repaired by the drop guard. Any error in
    the Nemotron pass falls back to the parakeet transcript; a shutdown, a GPU
    yield or a lost claim stop it like any job.
    """

    def __init__(self, reference: ASRProvider, server: _NemotronServer | None = None,
                 client_factory: Any = None) -> None:
        self._ref = reference
        self._server = server or _NemotronServer(
            ASR_NEMOTRON_URL, ASR_NEMOTRON_SERVER_CMD, ASR_NEMOTRON_SERVER_START_TIMEOUT)
        self._client_factory = client_factory or (
            lambda model_id: _NemotronClient(ASR_NEMOTRON_URL, model_id))

    def load(self) -> None:
        self._ref.load()
        global _NEMOTRON_MODEL_SHA256
        if ASR_NEMOTRON_MODEL_FILE is not None:
            try:
                _NEMOTRON_MODEL_SHA256 = _file_sha256(ASR_NEMOTRON_MODEL_FILE)
                log.info("Nemotron model %s sha256=%s", ASR_NEMOTRON_MODEL_FILE.name,
                         _NEMOTRON_MODEL_SHA256)
            except OSError as exc:
                log.warning("cannot hash ASR_NEMOTRON_MODEL_FILE: %s", exc)
        log.info("Nemotron pass on: url=%s managed=%s window=%.0f s concurrency=%d",
                 ASR_NEMOTRON_URL, self._server.managed, ASR_NEMOTRON_WINDOW_SECONDS,
                 ASR_NEMOTRON_CONCURRENCY)

    def capabilities(self) -> set[str]:
        # "biasing": main() reads the claim's lexicon for every job.
        return self._ref.capabilities() | {"biasing"}

    def park(self) -> None:
        self._server.stop()
        self._ref.park()

    def unpark(self) -> None:
        self._ref.unpark()

    def transcribe(
        self,
        audio_path: Path,
        bias_terms: list[str] | None = None,
        bias_source: str | None = None,
    ) -> dict[str, Any]:
        reference = self._ref.transcribe(audio_path, bias_terms=bias_terms, bias_source=bias_source)
        terms = list(bias_terms or []) if bias_source == BIAS_SOURCE_LEXICON else []
        if not terms:
            log.info("No lexicon for this job — keeping the parakeet transcript")
            return {**reference, "asr_guard": _guard_fallback("no_lexicon")}
        try:
            return self._nemotron(audio_path, reference, terms)
        except _ClaimLost:
            raise
        except Exception as exc:  # noqa: BLE001 — the Nemotron pass never fails a job
            message = _redact(f"{type(exc).__name__}: {exc}")
            log.warning("Nemotron pass failed, keeping the parakeet transcript: %s", message,
                        exc_info=True)
            return {**reference, "asr_guard": _guard_fallback("error", message)}

    def _nemotron(self, audio_path: Path, reference: dict[str, Any],
                  terms: list[str]) -> dict[str, Any]:
        duration = float(reference["duration_seconds"])
        ref_words = _reference_words(reference["segments"])
        pauses = _reference_pauses(ref_words)
        windows = _plan_windows(duration, pauses, ASR_NEMOTRON_WINDOW_SECONDS)
        log.info("Nemotron pass: %d window(s), %d lexicon term(s)", len(windows), len(terms))
        mono = _with_retries("nemotron downmix", _to_mono_wav, audio_path, duration)
        try:
            with self._server.session(self._ref.park, self._ref.unpark) as (model_id, start_sec):
                client = self._client_factory(model_id)
                started = time.monotonic()
                texts, meta = self._transcribe_windows(client, mono, windows, terms)
                nemotron_wall = time.monotonic() - started

                def retry(a: float, b: float, attempt: int) -> str:
                    _check_job_interrupts()
                    text, _ = client.transcribe(
                        _wav_slice(mono, a, b), b - a, terms,
                        temperature=None if attempt == 0 else 0.2,
                        seed=None if attempt == 0 else attempt,
                        attempts=_NEMOTRON_RETRY_ATTEMPTS)
                    return text

                raw = {"windows": [[a, b, t] for (a, b), t in zip(windows, texts)],
                       "window_meta": meta}
                final, report = _guard_track(ref_words, raw, terms, pauses, duration, retry)
        finally:
            try:
                os.unlink(mono)
            except OSError:
                pass
        rows = _g_word_rows(final, _GRef.build(ref_words))
        words: list[dict[str, Any]] = []
        for row in rows:
            word = {"word": row[0], "start": row[1], "end": row[2], "score": None, "speaker": None}
            if len(row) > 3:
                word["src"] = "ref"
            words.append(word)
        segments = _words_to_segments(words, [None] * len(words))
        raw_text = " ".join(seg["text"].strip() for seg in segments)
        report.update({"outcome": "nemotron", "windows": len(windows),
                       "nemotron_wall_sec": round(nemotron_wall, 2),
                       "server_start_sec": start_sec})
        c = report["counts"]
        log.info("Guard: %d flag(s), %d clip(s), %d retried ok, %d fill(s) (%d words), "
                 "residual longest %d", c["flags"], c["clips"], c["retry_ok"], c["fills"],
                 report["filled_words"], report["residual"]["longest_run"])
        return {
            **reference,
            "speaker_count": None,
            "segments": segments,
            "raw_text": raw_text,
            "transcribe_finished_at": datetime.now(timezone.utc),
            "chunked": len(windows) > 1,
            "n_windows": len(windows),
            "char_count": len(raw_text),
            "word_count": sum(len(seg["words"]) for seg in segments),
            "segment_count": len(segments),
            "asr_family": "nemotron-transcribe",
            "asr_runtime": "nemo-speech.cpp",
            "caps_applied": {
                "word_timestamps": bool(words),
                "context_biasing": True,
                "diarization": False,
                "confidence_scores": False,
                "language_detection": False,
            },
            "caps_requested": {"word_timestamps": True, "context_biasing": True},
            "caps_skipped_reason": None,
            "mean_word_confidence": None,
            "model_name": ASR_NEMOTRON_MODEL,
            "asr_model": ASR_NEMOTRON_MODEL,
            "asr_model_sha256": _NEMOTRON_MODEL_SHA256,
            "asr_params": _nemotron_asr_params(),
            "compute_type": None,
            "asr_guard": report,
        }

    def _transcribe_windows(self, client: _NemotronClient, mono: Path,
                            windows: list[tuple[float, float]],
                            terms: list[str]) -> tuple[list[str], list[dict[str, Any]]]:
        """Every window through the server, ASR_NEMOTRON_CONCURRENCY at a time;
        the job's interrupts are checked between batches. A window that fails
        every try raises (the pass falls back)."""
        def one(span: tuple[float, float]) -> tuple[str, dict[str, Any]]:
            a, b = span
            return client.transcribe(_wav_slice(mono, a, b), b - a, terms)

        texts: list[str] = []
        meta: list[dict[str, Any]] = []
        size = max(1, ASR_NEMOTRON_CONCURRENCY)
        pool = concurrent.futures.ThreadPoolExecutor(max_workers=size,
                                                     thread_name_prefix="nemotron")
        try:
            for i in range(0, len(windows), size):
                _check_job_interrupts()
                futures = [pool.submit(one, span) for span in windows[i:i + size]]
                for fut in futures:
                    text, m = fut.result()
                    texts.append(text)
                    meta.append(m)
        finally:
            pool.shutdown(wait=False, cancel_futures=True)
        return texts, meta


# ---------------------------------------------------------------------------
# Provider factory
# ---------------------------------------------------------------------------


def _make_provider(backend: str) -> ASRProvider:
    """
    Instantiate the ASRProvider for the requested backend name.

    Currently supported:
        "nemo-parakeet"  — NeMoParakeetProvider (default)

    With ASR_NEMOTRON_ENABLED the provider is wrapped in NemotronGuardProvider
    (CONTRACT §2.22); off, the plain provider is returned.

    Raises ValueError for unrecognised backend names so a misconfigured
    ASR_BACKEND env var fails loudly at startup rather than silently.
    """
    if backend == "nemo-parakeet":
        provider: ASRProvider = NeMoParakeetProvider()
        if ASR_NEMOTRON_ENABLED:
            return NemotronGuardProvider(provider)
        return provider
    raise ValueError(
        f"Unknown ASR_BACKEND {backend!r}. Supported: 'nemo-parakeet'"
    )


# ---------------------------------------------------------------------------
# Main loop
# ---------------------------------------------------------------------------


def _transcribe_interruptibly(
    provider: ASRProvider,
    audio_path: Path,
    bias_terms: list[str] | None,
    bias_source: str | None = None,
) -> Any:
    """Run provider.transcribe() with the stop-signal window open, so a
    SIGTERM/SIGINT/SIGBREAK aborts it with _ShutdownInterrupt (see
    _handle_signal) instead of the stop waiting out a multi-minute job. The
    window opens BEFORE the shutdown check, so a signal can't slip in between
    the two: one that arrived earlier is caught by the check, one that arrives
    later raises from the handler."""
    global _transcribe_interruptible
    _transcribe_interruptible = True
    try:
        if _shutdown.is_set():
            raise _ShutdownInterrupt(0)
        return provider.transcribe(audio_path, bias_terms=bias_terms, bias_source=bias_source)
    finally:
        _transcribe_interruptible = False


def _require_audio(file_path: str) -> Path:
    """Resolve the job's DB file_path to this host's audio path and require it
    to exist (FileNotFoundError otherwise, which _classify_failure treats as
    transient only while the books share is unreachable)."""
    audio_path = _resolve_audio_path(file_path)
    if not audio_path.exists():
        raise FileNotFoundError(
            errno.ENOENT,
            f"Audio file not found: db path {file_path!r} -> host path "
            f"{str(audio_path)!r}. Check BOOKS_MOUNT={BOOKS_MOUNT}, "
            f"BOOKS_DB_ROOT={BOOKS_DB_ROOT}, "
            f"BOOKS_PATH_ENCODING={BOOKS_PATH_ENCODING} and the share mount.",
        )
    return audio_path


def _mid_job_park_reason(conn: _ApiConn) -> str | None:
    """The mid-job yield check (CONTRACT §1.4): the same park gate as between
    jobs — paused, or phase not on the GPU — read with one GET /control. A
    failed read degrades to "keep going"."""
    paused, _, phase = _read_gate_inputs(conn)
    if _should_park(paused, phase):
        return _park_reason(paused, phase)
    return None


def _log_transport() -> None:
    """Log the control-plane URL once at startup — never the token — and the
    server's /info document."""
    log.info("transport: HTTP API %s (EARMARK_RUNNER_TOKEN set)", EARMARK_API_URL)
    if urllib.parse.urlsplit(EARMARK_API_URL or "").scheme == "http":
        log.warning("EARMARK_API_URL is plain http: the runner token is sent unencrypted")
    _api_info(_connect())


def main() -> None:
    global _active_job  # the job context the chunked path reads
    _require_transport()  # fail fast, before the model load, when unset
    log.info(
        "asr-runner starting: identity=%s backend=%s model=%s diarize=%s compute=%s "
        "books_mount=%s books_db_root=%s books_path_encoding=%s keep_awake=%s",
        RUNNER_IDENTITY,
        ASR_BACKEND,
        ASR_MODEL_ID,
        ASR_DIARIZE,
        ASR_COMPUTE_TYPE,
        BOOKS_MOUNT,
        BOOKS_DB_ROOT,
        BOOKS_PATH_ENCODING,
        RUNNER_KEEP_AWAKE,
    )
    _install_log_ring()  # the self-report's log tail (CONTRACT §1.12)
    _log_transport()
    if _keep_awake.unsupported:
        log.warning(
            "RUNNER_KEEP_AWAKE=true but keep-awake is unsupported on this OS "
            "(os.name=%s) — ignoring",
            os.name,
        )

    # Instantiate and load the provider once at startup (model load is expensive;
    # amortized over all jobs in the queue).
    provider = _make_provider(ASR_BACKEND)
    provider.load()
    _init_checkpoint_dir()

    # After a job is released for a transient failure the next CLAIM waits
    # (only the claim: heartbeat, self-update and the GPU gate keep running
    # every cycle, so the runner still parks for a game and still reads as
    # alive). consecutive_transient (reset by a completed job, bounded) drives
    # the backoff; after an io release, claims also wait for the books share.
    consecutive_transient = 0
    claim_not_before = 0.0  # time.monotonic() deadline
    hold_for_share = False

    while not _shutdown.is_set():
        conn = _connect()
        try:

            # Liveness heartbeat every cycle — working, idle, or parked/paused —
            # so "alive but idle" is distinguishable from "down" (Go exposes it as
            # earmark_runner_alive_seconds). Best-effort; never blocks the claim.
            _runner_heartbeat(conn)

            # Self-update gate (CONTRACT §1.4 + §2.12): between jobs (no claim
            # yet this cycle), if an operator set a different desired version,
            # fetch+verify+swap and re-exec. _maybe_self_update never returns
            # when it re-execs; otherwise it falls through to the normal gate.
            _maybe_self_update(conn)

            # Gate the GPU first (CONTRACT §1.4): when paused or phase='analyze'
            # the model parks off the GPU so the eval judge can use the card; when
            # active again it is restored. _gate_gpu applies the park/unpark only
            # on a state change and only here at the gate between jobs — never
            # mid-transcription — and isolates any GPU fault from the claim path.
            # When it returns True the model is parked (or could not be reclaimed):
            # skip the claim entirely, there's no point claiming a job we won't run.
            #
            # The gate inputs are read once and shared with the keep-awake
            # evaluation (_evaluate_keep_awake never raises and is a no-op when
            # disabled, so it cannot block or break the claim path).
            #
            # strict: a failed /control read raises to the handler below
            # rather than degrading to "not paused, idle" and unparking the
            # model mid-park.
            gate_inputs = _read_gate_inputs(conn, strict=True)
            if _gate_gpu(conn, provider, gate_inputs):
                _evaluate_keep_awake(conn, False, *gate_inputs)
                _shutdown.wait(POLL_INTERVAL)
                continue

            if hold_for_share and _books_share_reachable():
                log.info("Books share %s answers again — claims resume", BOOKS_MOUNT)
                hold_for_share = False
            remaining = claim_not_before - time.monotonic()
            if remaining > 0 or hold_for_share:
                # Wait in slices of at most one poll, so the next cycle re-runs
                # the heartbeat and the GPU gate while claims are held.
                log.debug(
                    "Claim held (%s)",
                    f"backoff, {remaining:.0f} s left" if remaining > 0
                    else f"books share {BOOKS_MOUNT} unreachable",
                )
                _evaluate_keep_awake(conn, False, *gate_inputs)
                _shutdown.wait(min(POLL_INTERVAL, remaining) if remaining > 0 else POLL_INTERVAL)
                continue

            job = _claim_job(conn)
            if job is None:
                _evaluate_keep_awake(conn, False, *gate_inputs)
        except Exception as exc:
            log.error("API error during claim: %s", exc)
            _record_last_error(LAST_ERROR_CLAIM_LOOP, f"API error during claim: {exc}")
            # Release rather than hold: with earmark unreachable no progress is
            # possible, and holding could keep the host awake indefinitely.
            # Harmless for a blip — releasing only lets the idle timer resume
            # counting; the next successful poll re-acquires.
            _keep_awake.release(f"evaluation failed: {exc}")
            _shutdown.wait(POLL_INTERVAL)
            continue

        if job is None:
            log.debug("No pending jobs — sleeping %ds", POLL_INTERVAL)
            _shutdown.wait(POLL_INTERVAL)
            continue

        job_id: str = str(job["id"])
        file_path: str = job["file_path"]
        checksum: str = job["checksum"]

        log.info("Claimed job %s (file: %s)", job_id, file_path)

        # Hold the host awake BEFORE the (blocking) transcription, on this — the
        # main-loop — thread: ES_CONTINUOUS persists until changed, so the hold
        # covers the whole job. The next cycle re-evaluates once it finishes.
        _keep_awake.update(True, "job in flight")

        # The book's lexicon and bias_terms rode with the claim response: the
        # lexicon's asr_terms when it has one, else the bias_terms. Best-effort:
        # missing or unusable terms mean the job proceeds without biasing.
        # With ASR_BIASING_ENABLED and ASR_NEMOTRON_ENABLED off nothing is read
        # and lexicon_id stays None.
        bias_terms: list[str] | None = None
        lexicon_id: int | None = None
        bias_source: str | None = None
        if (ASR_BIASING_ENABLED or ASR_NEMOTRON_ENABLED) and "biasing" in provider.capabilities():
            try:
                bias_terms, lexicon_id, bias_source = _job_bias(conn, file_path)
            except Exception:  # the terms must never fail or stall the job
                log.exception(
                    "Bias terms unreadable for job %s; transcribing unbiased", job_id
                )
                bias_terms, lexicon_id, bias_source = None, None, None

        # Heartbeat thread with its OWN API handle (_heartbeat_loop).
        stop_hb = threading.Event()
        hb_thread = threading.Thread(
            target=_heartbeat_loop, args=(stop_hb, job_id), daemon=True
        )
        hb_thread.start()

        _active_job = _JobContext(
            job_id,
            file_path,
            bias_terms=bias_terms,
            should_yield=lambda conn=conn: _mid_job_park_reason(conn),
            checksum=checksum,
        )
        try:
            # Re-root the producer's BOOKS_DB_ROOT-relative file_path onto this
            # host's BOOKS_MOUNT; this also rejects DB-sourced paths that escape
            # the books mount (path traversal). Computed inside the try so a bad
            # path marks the job failed rather than crashing the loop. A missing
            # file is retried only while the share itself is unreachable.
            audio_path = _with_retries("open audio", _require_audio, file_path)

            result = _transcribe_interruptibly(provider, audio_path, bias_terms, bias_source)
            if lexicon_id is not None:
                result["lexicon_id"] = _applied_lexicon_id(result, lexicon_id)
            _mark_done_with_retry(conn, job_id, file_path, result)
            _delete_checkpoint(job_id)
            consecutive_transient, claim_not_before, hold_for_share = 0, 0.0, False

        except _ShutdownInterrupt:
            log.warning(
                "Shutdown requested mid-transcription — releasing job %s", job_id
            )
            _release_job(conn, job_id)
        except _ClaimLost as exc:
            log.warning("Job %s: %s — leaving the row alone (checkpoint kept)", job_id, exc)
        except _YieldInterrupt as yi:
            # The checkpoint holds every finished window; refund the attempt (a
            # yield is not the job's fault) and park at the next gate, at once.
            _release_job(conn, job_id, reason=f"mid-job GPU yield: {yi}")
        except Exception as exc:
            kind = _classify_failure(exc)
            message = _failure_message(exc)
            if kind is None:
                log.exception("Transcription failed for job %s (permanent)", job_id)
                _record_last_error(LAST_ERROR_JOB_FAILED, f"job {job_id}: {message}")
                _mark_failed(conn, job_id, message)
                _delete_checkpoint(job_id)
            else:
                # Retries in place are spent: back to pending, attempt kept, the
                # checkpoint kept for the next claim to resume from.
                log.warning("Job %s: transient %s failure, retries exhausted", job_id, kind,
                            exc_info=True)
                _record_last_error(
                    LAST_ERROR_JOB_TRANSIENT,
                    f"job {job_id}: transient {kind} error (retries exhausted): {message}",
                )
                _release_job_transient(
                    conn, job_id, f"transient {kind} error (retries exhausted): {message}"
                )
                consecutive_transient = min(consecutive_transient + 1, _MAX_BACKOFF_STEPS)
                delay = _backoff_delay(consecutive_transient, cap=TRANSIENT_BACKOFF_MAX_SECONDS)
                claim_not_before = time.monotonic() + delay
                # Don't burn other jobs' attempts on a share that is still down.
                hold_for_share = kind == TRANSIENT_IO
                log.info(
                    "Holding claims for %.0f s (%d consecutive transient failures)%s",
                    delay, consecutive_transient,
                    " and until the books share answers" if hold_for_share else "",
                )
        finally:
            _active_job = None
            stop_hb.set()
            hb_thread.join(timeout=5)

    _keep_awake.release("shutdown")  # process exit would clear it too
    log.info("asr-runner shut down cleanly")


if __name__ == "__main__":
    # `--self-check`: reaching this line means the module parsed and imported
    # cleanly (all top-level code ran). The self-update path runs this on a
    # freshly-fetched candidate BEFORE swapping it in, so a broken version can
    # never replace the running one. It also requires the transport env, so a
    # version that could not start here is never swapped in. No model load, no
    # network call.
    if "--self-check" in sys.argv[1:]:
        _require_transport()
        print(f"self-check ok: runner {RUNNER_VERSION}")
        sys.exit(0)
    main()
