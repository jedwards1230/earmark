#!/usr/bin/env python3
"""
asr-runner — CUDA transcription worker for earmark.

Polls the transcription_jobs Postgres queue, claims pending jobs, transcribes
audio files with NVIDIA NeMo Parakeet-TDT (word-level timestamps native — no
separate alignment stage), and writes results back per the CONTRACT.md JSON
shape.

The Postgres job-queue logic (claim, heartbeat, mark_done/failed, busy-flag
gate, path-traversal guard) is engine-agnostic and preserved unchanged from the
original runner design. Claims are gated by runner_control (CONTRACT
§1.4): the durable `paused` flag plus a `run_limit` counter (NULL = unlimited)
that the runner decrements per claim for bounded runs (e.g. a single-job smoke
test driven by the Go control API).

GPU self-parking (CONTRACT §1.4): when the runner is paused or runner_control.phase
is 'analyze', it moves its NeMo model OFF the GPU (asr_model.cpu() +
torch.cuda.empty_cache(), parking weights in host RAM — seconds, not a from-disk
reload) so a different GPU tenant (a future eval-judge LLM) can use the card. When
active again (not paused AND phase in NULL/'idle'/'transcribe') it restores the
model (asr_model.cuda()). The park/unpark only happen at the gate between jobs
(a chunked job yields between windows and parks at the next gate — see
_maybe_yield_mid_job), and only on a state change. gpu-arbiter's own
runner_control.arbiter_yield (migration 00018) parks it too. The `phase` column is read
defensively (it may not exist yet in the deployed DB — a separate PR adds it);
a missing column/row degrades to 'idle' (model stays on GPU, today's behavior).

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

Control-plane transport (selected at startup, logged once; never the token):
    HTTP API mode       EARMARK_API_URL + EARMARK_RUNNER_TOKEN both set. Every queue /
                        runner_control read and write goes through the earmark server's
                        authenticated /api/v1/asr/* routes (CONTRACT §2.12); DATABASE_URL
                        is not needed and is ignored if set.
    direct-Postgres     neither set: psycopg2 against DATABASE_URL, exactly as before.
    Exactly one of the two set fails startup and --self-check.

Environment variables (systemd EnvironmentFile on Linux, the service XML on Windows):
    EARMARK_API_URL             HTTP API mode: earmark base URL (e.g. https://earmark.example.com;
                                https only — http:// needs EARMARK_API_ALLOW_HTTP=1; no
                                credentials, query or fragment; a trailing / is fine;
                                redirects are not followed)
    EARMARK_RUNNER_TOKEN        HTTP API mode: bearer token; the server's RUNNER_API_TOKEN
                                (printable ASCII without spaces)
    EARMARK_API_ALLOW_HTTP      default: unset. 1 allows an http:// EARMARK_API_URL (the token
                                is then sent unencrypted; trusted local setups only)
    DATABASE_URL                required in direct-Postgres mode  PostgreSQL DSN for earmark (earmark-pg)
    ASR_BACKEND                 default: nemo-parakeet (backend selector)
    ASR_FAMILY                  default: nemo-parakeet (CONTRACT §2.13 family id → run_metrics.asr_family)
    ASR_RUNTIME                 default: nemo-cuda (CONTRACT §2.13 runtime id → run_metrics.asr_runtime)
    ASR_CAPABILITIES            default: unset (optional JSON map of advertised caps, §2.13)
    ASR_MODEL                   default: nvidia/parakeet-tdt-0.6b-v3
    ASR_DIARIZE                 default: false (true enables NeMo Sortformer)
    ASR_COMPUTE_TYPE            default: bfloat16
    ASR_CHUNK_THRESHOLD_SECONDS default: 900 (single-pass below; chunked above)
    ASR_BIASING_ENABLED         default: false (true applies NeMo boosting_tree word-boosting)
    ASR_BIASING_ALPHA           default: 2.5 (boosting weight; 2–3 is typical, ≥6 injects terms)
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
    RUNNER_RETRY_DB_ATTEMPTS    default: 3 (DB errors writing the transcript; fresh connection)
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
import collections
import ctypes
import errno
import gc
import hashlib
import http.client
import importlib.util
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
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from pathlib import Path, PurePath, PurePosixPath, PureWindowsPath
from typing import Any, TypeVar

import psycopg2
import psycopg2.extras

# ---------------------------------------------------------------------------
# Configuration (env var names fixed by CONTRACT.md §2.4)
# ---------------------------------------------------------------------------

def _transport_config(env: Any) -> tuple[str | None, str | None]:
    """
    Select the control-plane transport from EARMARK_API_URL + EARMARK_RUNNER_TOKEN.

    Both set (non-blank) → (base_url without a trailing '/', token): HTTP API
    mode. Neither → (None, None): direct-Postgres mode, unchanged. Exactly one →
    ValueError, raised at import so a half-configured host fails startup and
    --self-check loudly instead of silently falling back to the DSN.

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
            f"{have} is set but {missing} is not: set both for the HTTP API "
            f"transport, or neither for direct Postgres (DATABASE_URL)"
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


# HTTP API mode when both are set (see _transport_config); None in DB mode.
EARMARK_API_URL, EARMARK_RUNNER_TOKEN = _transport_config(os.environ)
API_MODE: bool = EARMARK_API_URL is not None

# Direct-Postgres mode requires the DSN at import, exactly as before; HTTP API
# mode does not use it (main() logs once when it is set but ignored).
DATABASE_URL: str = (
    os.environ.get("DATABASE_URL", "") if API_MODE else os.environ["DATABASE_URL"]
)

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

# The claim's hard retry cap (CONTRACT §1.3): _CLAIM_SQL only picks rows with
# attempts < this, and a transient release (_release_job_transient) fails the
# job terminally once a claim has used the last attempt.
MAX_ATTEMPTS = 3

# -- Transient-failure retry (CONTRACT §1.3 "Transient vs permanent failures") --
# A transient failure (DB connection loss, CUDA OOM, an unreachable books share,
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
# window (after gc + torch.cuda.empty_cache, no sleep); DB errors in _mark_done
# (each retry on a fresh connection).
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
    mid-job (paused, phase='analyze' or arbiter_yield; CONTRACT §1.4). Like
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
# Database helpers (engine-agnostic — preserved from original design)
# ---------------------------------------------------------------------------


# ---------------------------------------------------------------------------
# HTTP API transport (EARMARK_API_URL + EARMARK_RUNNER_TOKEN; CONTRACT §2.12)
#
# In HTTP API mode _connect() returns an _ApiConn instead of a psycopg2
# connection. It quacks like one where the plumbing looks (closed, close(),
# commit()/rollback() as no-ops), so _ConnRef, _job_write's retry-once on a
# fresh connection, _heartbeat_loop's reconnect and _mark_done_with_retry's
# backoff keep working unchanged; every DB function branches on it at the top
# and calls the matching /api/v1/asr/* route instead of running SQL. One per
# thread, exactly like the psycopg2 connections: each request is independent.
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
# then released transiently with the checkpoint kept (MAX_ATTEMPTS caps it),
# exactly as a rotated DB password (OperationalError, no SQLSTATE) is in
# direct-Postgres mode. A finished multi-hour job is never thrown away over
# control-plane config. The server maps deterministic data errors to 422.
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
    _classify_failure, so today's DB retry/backoff applies; only 400/413/422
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
    so direct-Postgres mode never pays for it): ssl.create_default_context()
    reloads the system trust store — on Windows the whole cert store — and a
    fresh _ApiConn is made every poll cycle. A concurrent first call may build
    two; both are equivalent and one wins."""
    if not _api_ssl_context_cache:
        _api_ssl_context_cache.append(ssl.create_default_context())
    return _api_ssl_context_cache[0]


class _ApiConn:
    """A connection-shaped handle on the earmark runner API (see the section
    comment). Holds the base URL, the token and the runner identity; never
    logs or reprs the token."""

    def __init__(self, base_url: str, token: str, identity: str) -> None:
        self.base_url = base_url.rstrip("/")
        self._token = token
        self.identity = identity
        self.closed = 0
        # file_path → raw bias_terms from the last claim on this handle, read
        # back by _fetch_bias_terms (the claim response carries them).
        self.claim_bias_terms: dict[str, Any] = {}
        # ProxyHandler({}): ignore HTTP(S)_PROXY from the environment, so the
        # bearer token only ever goes straight to EARMARK_API_URL.
        self._opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}),
            _NoRedirect(),
            urllib.request.HTTPSHandler(context=_api_ssl_context()),
        )

    def __repr__(self) -> str:
        return f"_ApiConn({self.base_url!r}, identity={self.identity!r})"

    # psycopg2-connection surface the plumbing uses.
    def close(self) -> None:
        self.closed = 1

    def commit(self) -> None:
        pass

    def rollback(self) -> None:
        pass

    def cursor(self) -> Any:
        raise TypeError("HTTP API mode has no SQL cursor (a DB-only path ran in API mode)")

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
        so a NaN raises ValueError here (permanent) — the same outcome as
        Postgres rejecting it in jsonb in direct-Postgres mode.
        """
        url = self.base_url + _API_PREFIX + path
        headers = {
            "Authorization": f"Bearer {self._token}",
            "User-Agent": _API_USER_AGENT,
            "Accept": "application/json",
        }
        data = None
        if body is not None:
            data = json.dumps(
                body, allow_nan=False, ensure_ascii=False, separators=(",", ":")
            ).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, method=method, headers=headers)
        what = f"{method} {_API_PREFIX}{path}"
        status: int
        raw: bytes
        refused: str | None = None
        try:
            with self._opener.open(req, timeout=timeout) as resp:
                status = int(resp.status)
                raw = resp.read()
        except urllib.error.HTTPError as exc:
            status = int(exc.code)
            try:
                raw = exc.read() or b""
            except Exception:  # noqa: BLE001 — the status is what matters
                raw = b""
            finally:
                exc.close()
        except (OSError, http.client.HTTPException) as exc:
            # URLError (refused, DNS, TLS), socket timeouts, connection resets,
            # RemoteDisconnected, IncompleteRead: the request may or may not
            # have reached the server — retry like a lost DB connection.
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
        if 200 <= status < 300 or status in allow:
            return status, self._decode(what, status, raw)
        raise self._status_error(what, status, raw)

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


def _is_api(conn: Any) -> bool:
    """Whether `conn` is the HTTP API handle (else a psycopg2 connection/fake)."""
    return isinstance(conn, _ApiConn)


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
    """The complete body's `metrics` object — exactly _write_run_metrics'
    columns, camelCased. Best-effort like that write: a value that still cannot
    be serialized drops the metrics (logged), never the transcript."""
    metrics = {
        "audioBytes": result.get("audio_bytes"),
        "audioChannels": result.get("audio_channels"),
        "audioSampleRate": result.get("audio_sample_rate"),
        "audioCodec": result.get("audio_codec"),
        "audioFormat": result.get("audio_format"),
        "transcribeStartedAt": _rfc3339(result.get("transcribe_started_at")),
        "transcribeFinishedAt": _rfc3339(result.get("transcribe_finished_at")),
        "asrModel": ASR_MODEL_ID,
        "computeType": ASR_COMPUTE_TYPE,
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
    metrics = _finite_json(metrics)
    try:
        json.dumps(metrics, allow_nan=False)
    except (TypeError, ValueError) as exc:
        log.warning("run metrics not serializable, sending none (non-fatal): %s", exc)
        return None
    return metrics


def _connect(connect_timeout: int | None = None) -> Any:
    """Open a fresh database connection with autocommit disabled.
    `connect_timeout` (seconds) bounds the TCP/auth handshake; the side
    connections (heartbeat, reconnects mid-job) set it so a DB host that is
    down cannot hang them on an OS-level connect timeout.

    In HTTP API mode returns an _ApiConn instead (no network I/O here; each
    request carries its own timeout, so `connect_timeout` is not used)."""
    if API_MODE:
        assert EARMARK_API_URL is not None and EARMARK_RUNNER_TOKEN is not None
        return _ApiConn(EARMARK_API_URL, EARMARK_RUNNER_TOKEN, RUNNER_IDENTITY)
    kwargs: dict[str, Any] = {"cursor_factory": psycopg2.extras.RealDictCursor}
    if connect_timeout:
        kwargs["connect_timeout"] = connect_timeout
    conn = psycopg2.connect(DATABASE_URL, **kwargs)
    conn.autocommit = False
    return conn


# connect_timeout for the side connections (heartbeat, mid-job reconnects).
SIDE_CONNECT_TIMEOUT_SECONDS: int = 10


def _conn_closed(conn: Any) -> bool:
    """Whether psycopg2 has marked `conn` closed (it does after a lost
    connection is detected). A conn without the attribute (test fakes) is open."""
    return conn is None or bool(getattr(conn, "closed", 0))


def _job_write(conn: Any, what: str, write: Any) -> Any:
    """
    Run one job-row write — `write(c)` executes on cursor-holding connection
    `c` and returns a value — then commit. The connection is rolled back
    FIRST: after a failed statement (e.g. a constraint violation in
    _mark_done) psycopg2 leaves it in an aborted transaction that would refuse
    the write. If `conn` is closed or the write fails, it is retried once on a
    fresh connection (closed afterwards): the job connection is often the very
    thing that broke. Returns write()'s value, or raises the last error.
    """
    last: BaseException | None = None
    for attempt in (1, 2):
        own = None
        target = conn
        try:
            if attempt == 2 or _conn_closed(conn):
                own = target = _connect(connect_timeout=SIDE_CONNECT_TIMEOUT_SECONDS)
            else:
                target.rollback()
            value = write(target)
            target.commit()
            return value
        except Exception as exc:  # noqa: BLE001 — retried once, then re-raised
            last = exc
            log.warning("%s failed (try %d): %s", what, attempt, exc)
            try:
                target.rollback()
            except Exception:  # noqa: BLE001, S110 — best-effort cleanup
                pass
        finally:
            _close_quietly(own)
    assert last is not None
    raise last


# Atomic claim of one pending job: oldest pending row with attempts < 3, locked
# SKIP LOCKED so concurrent claimers never block, RETURNING the fields the worker
# needs. Shared by the gated and degrade-safe claim paths.
_CLAIM_SQL = """
    UPDATE transcription_jobs
    SET    status     = 'claimed',
           claimed_by = %s,
           claimed_at = now(),
           attempts   = attempts + 1
    WHERE  id = (
        SELECT id
        FROM   transcription_jobs
        WHERE  status = 'pending'
          AND  attempts < 3
        ORDER  BY created_at ASC
        FOR UPDATE SKIP LOCKED
        LIMIT  1
    )
    RETURNING id, file_path, checksum
"""


def _control_values(row: Any) -> tuple[bool, int | None]:
    """
    Parse a runner_control row into (paused, run_limit).

    A missing row → (False, None): not paused, unlimited. Tolerates dict-like
    (RealDictRow) or tuple rows.
    """
    if row is None:
        return False, None
    if isinstance(row, dict):
        return bool(row["paused"]), row["run_limit"]
    return bool(row[0]), row[1]


def _read_control_row(conn: psycopg2.extensions.connection) -> Any:
    """
    Read the runner_control row (paused, run_limit) for the GPU-park decision,
    WITHOUT a FOR UPDATE lock — this is an advisory read, not the authoritative
    claim gate (that lives in _claim_job and re-reads under a lock). A missing
    row/table degrades to None → not-paused/unlimited. Transaction state is left
    clean (commit on success, rollback on error).

    HTTP API mode: GET /control; any failure → None, the same safe default.
    """
    if _is_api(conn):
        doc = _api_control(conn)
        if doc is None:
            return None
        return {"paused": bool(doc.get("paused")), "run_limit": doc.get("runLimit")}
    try:
        with conn.cursor() as cur:
            cur.execute("SELECT paused, run_limit FROM runner_control WHERE id = 1")
            row = cur.fetchone()
        conn.commit()
        return row
    except Exception as exc:  # noqa: BLE001 — degrade safe on missing table/row
        log.debug("control read failed (%s) — defaulting to not-paused", exc)
        try:
            conn.rollback()
        except Exception:
            pass
        return None


# Phase values the runner understands (CONTRACT §1.4). NULL / 'idle' / 'transcribe'
# all mean "ASR may use the GPU"; only 'analyze' means "step off the GPU".
_PHASE_DEFAULT = "idle"
_PHASE_ON_GPU = {None, "idle", "transcribe"}


def _read_phase(conn: psycopg2.extensions.connection) -> str:
    """
    Read runner_control.phase defensively (CONTRACT §1.4).

    The `phase` column is additive and may not exist in the deployed DB yet (a
    separate PR adds it). A missing column, a missing row, or any DB/schema error
    degrades to the default phase ('idle') so the runner keeps its model on the
    GPU and behaves exactly as it does today. Each call uses its own transaction
    (committed on success, rolled back on error) so the connection's transaction
    state is left clean for the caller's subsequent work.

    HTTP API mode: the phase field of GET /control (the server already maps a
    missing row / NULL to 'idle'); any failure → the default.
    """
    if _is_api(conn):
        doc = _api_control(conn)
        value = doc.get("phase") if doc is not None else None
        return _PHASE_DEFAULT if value is None else str(value)
    try:
        with conn.cursor() as cur:
            cur.execute("SELECT phase FROM runner_control WHERE id = 1")
            row = cur.fetchone()
        conn.commit()
    except Exception as exc:  # noqa: BLE001 — degrade safe on missing column/row/table
        log.debug("phase read failed (%s) — defaulting to %r", exc, _PHASE_DEFAULT)
        try:
            conn.rollback()
        except Exception:
            pass
        return _PHASE_DEFAULT
    if row is None:
        return _PHASE_DEFAULT
    value = row["phase"] if isinstance(row, dict) else row[0]
    return _PHASE_DEFAULT if value is None else str(value)


def _stamp_gpu_parked(conn: psycopg2.extensions.connection, parked: bool) -> None:
    """
    Publish whether this runner's model is currently OFF the GPU (CONTRACT §1.4).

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

    Best-effort and defensive, exactly like [`_read_phase`]: the column is
    additive and may not exist in a deployed DB yet, and a failure here must
    never disturb the claim path. Uses its own transaction so the connection is
    left clean for the caller.

    HTTP API mode: PUT /gpu-parked, equally best-effort.
    """
    if _is_api(conn):
        try:
            conn.request("PUT", "/gpu-parked", {"parked": bool(parked)})
        except Exception as exc:  # noqa: BLE001 — best-effort, like the SQL path
            log.debug("gpu_parked stamp failed (%s) — continuing", exc)
        return
    try:
        with conn.cursor() as cur:
            cur.execute(
                "UPDATE runner_control SET runner_gpu_parked = %s WHERE id = 1",
                (parked,),
            )
        conn.commit()
    except Exception as exc:  # noqa: BLE001 — degrade safe on missing column/row/table
        log.debug("gpu_parked stamp failed (%s) — continuing", exc)
        try:
            conn.rollback()
        except Exception:
            pass


def _read_arbiter_yield(conn: psycopg2.extensions.connection) -> bool:
    """
    Read runner_control.arbiter_yield defensively (CONTRACT §1.4, migration
    00018): gpu-arbiter's own "step off the GPU" request, written only by its
    gpu_gate. A missing column (a database older than 00018), a missing row or
    any error reads as False — exactly the pre-00018 behaviour. Own transaction
    (commit on success, rollback on error), like _read_phase.

    HTTP API mode: the arbiterYield field of GET /control; failure → False.
    """
    if _is_api(conn):
        doc = _api_control(conn)
        return bool(doc.get("arbiterYield")) if doc is not None else False
    try:
        with conn.cursor() as cur:
            cur.execute("SELECT arbiter_yield FROM runner_control WHERE id = 1")
            row = cur.fetchone()
        conn.commit()
    except Exception as exc:  # noqa: BLE001 — degrade safe on missing column/row/table
        log.debug("arbiter_yield read failed (%s) — defaulting to false", exc)
        try:
            conn.rollback()
        except Exception:  # noqa: BLE001, S110 — best-effort cleanup
            pass
        return False
    if row is None:
        return False
    value = row["arbiter_yield"] if isinstance(row, dict) else row[0]
    return bool(value)


def _should_park(paused: bool, phase: str | None, arbiter_yield: bool = False) -> bool:
    """
    Decide whether the ASR model should be parked OFF the GPU (CONTRACT §1.4).

    Pure function (no side effects) so the decision is unit-testable without a
    GPU. The model stays ON the GPU when NOT paused AND phase in
    (NULL/'idle'/'transcribe') AND gpu-arbiter has not asked it to yield; it
    parks to host RAM when paused OR phase is 'analyze' (or any other non-GPU
    phase value) OR arbiter_yield, freeing VRAM for the other tenant.
    """
    if paused or arbiter_yield:
        return True
    return phase not in _PHASE_ON_GPU


def _read_gate_inputs(
    conn: psycopg2.extensions.connection,
    strict: bool = False,
) -> tuple[bool, int | None, str, bool]:
    """
    Read the per-cycle control inputs (paused, run_limit, phase, arbiter_yield)
    once, so the main loop can feed the same snapshot to both the GPU gate and
    the keep-awake decision without re-reading runner_control. Every read is
    advisory and degrades safe (see _read_control_row / _read_phase /
    _read_arbiter_yield).

    HTTP API mode: ONE GET /control yields all four (a failure → not paused,
    unlimited, 'idle', no yield — the same defaults as the three DB reads).

    `strict` (HTTP API mode only; the main loop's between-jobs gate passes it):
    a failed or malformed /control read RAISES instead of degrading. Degrading
    there would read "not paused, idle, no yield" and UNPARK the model during
    an arbiter yield or analyze phase while the control plane is down. In
    direct-Postgres mode an unreachable DB already fails _connect() at the top
    of the loop, before the gate; strict gives HTTP mode that same path (log,
    release keep-awake, wait a poll, no park/unpark change, no claim).
    """
    if _is_api(conn):
        if strict:
            _, doc = conn.request("GET", "/control")
            if not isinstance(doc, dict):
                raise _ApiError(
                    f"GET {_API_PREFIX}/control: expected a JSON object", None, True
                )
        else:
            doc = _api_control(conn)
        if doc is None:
            return False, None, _PHASE_DEFAULT, False
        phase = doc.get("phase")
        return (
            bool(doc.get("paused")),
            doc.get("runLimit"),
            _PHASE_DEFAULT if phase is None else str(phase),
            bool(doc.get("arbiterYield")),
        )
    paused, run_limit = _control_values(_read_control_row(conn))
    return paused, run_limit, _read_phase(conn), _read_arbiter_yield(conn)


def _park_reason(paused: bool, phase: str | None, arbiter_yield: bool) -> str:
    """Operator-facing reason for a park, for the logs."""
    if arbiter_yield:
        return "held by gpu-arbiter (arbiter_yield)"
    if paused:
        return "paused"
    return f"phase={phase}"


def _gate_gpu(
    conn: psycopg2.extensions.connection,
    provider: "ASRProvider",
    inputs: tuple[bool, int | None, str] | None = None,
) -> bool:
    """
    Run one per-cycle GPU gate decision (CONTRACT §1.4) and return whether the
    caller should SKIP claiming a job this cycle.

    Reads paused (advisory, unlocked) + phase (defensive), decides via
    _should_park, and applies the park/unpark side-effect on the provider — but
    only on a state change (the provider tracks parked/loaded state, so a
    steady-state poll does no redundant .cpu()/.cuda()). Returns:
        True  → park the GPU; skip the claim this cycle (model is off the card).
        False → model is active; proceed to claim a job.

    A park()/unpark() failure (e.g. torch unavailable, a CUDA error) is caught
    and logged HERE with accurate context ("GPU park/unpark failed") rather than
    propagating to the main loop's claim handler, where it would be mislabeled a
    "DB error during claim". On a park failure we still skip the claim (fail safe:
    do not start a job we were told not to run); on an unpark failure we skip the
    claim too (don't transcribe on a card we couldn't reclaim) and retry next poll.
    The decision (paused/phase) is computed via the pure helpers, so this function
    is testable with stubs and no real GPU.

    `inputs` is an already-read (paused, run_limit, phase, arbiter_yield)
    snapshot from _read_gate_inputs; None reads it here (same result, one extra
    round trip). A 3-tuple without arbiter_yield reads it as False.
    """
    if inputs is None:
        inputs = _read_gate_inputs(conn)
    paused, _, phase, *rest = inputs
    arbiter_yield = bool(rest[0]) if rest else False
    should_park = _should_park(paused, phase, arbiter_yield)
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
        return True  # skip the claim; do not let a GPU fault masquerade as a DB error
    # Publish the state we actually reached, so a GPU coordinator can confirm a
    # cooperative release instead of guessing (see `_stamp_gpu_parked`).
    _stamp_gpu_parked(conn, should_park)
    if should_park:
        log.debug(
            "GPU parked (%s) — skipping claim", _park_reason(paused, phase, arbiter_yield)
        )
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


def _pending_work_exists(conn: psycopg2.extensions.connection) -> bool:
    """
    Report whether any job the claim query could pick up exists (same row filter
    as _CLAIM_SQL: status 'pending' AND attempts < 3). Commits on success; on
    error rolls back (leaving the connection clean) and RE-RAISES, so the caller
    treats it as a keep-awake evaluation failure instead of guessing an answer.

    HTTP API mode: the pendingWork field of GET /control; errors re-raise too.
    """
    if _is_api(conn):
        _, doc = conn.request("GET", "/control")
        if not isinstance(doc, dict) or "pendingWork" not in doc:
            raise _ApiError("GET /control: no pendingWork in the response", None, False)
        return bool(doc["pendingWork"])
    try:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT EXISTS (SELECT 1 FROM transcription_jobs "
                "WHERE status = 'pending' AND attempts < 3)"
            )
            row = cur.fetchone()
        conn.commit()
    except Exception:
        try:
            conn.rollback()
        except Exception:  # noqa: BLE001, S110 — best-effort cleanup; the original error re-raises
            pass
        raise
    if row is None:
        return False
    value = next(iter(row.values())) if isinstance(row, dict) else row[0]
    return bool(value)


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
    conn: psycopg2.extensions.connection,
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
    workstation awake indefinitely while the DB is unreachable and no progress
    is possible. Releasing is harmless for a transient blip — clearing
    ES_SYSTEM_REQUIRED does not sleep the host, it only lets the normal idle
    timer (minutes) resume counting, and the next successful poll re-acquires.

    Disabled → returns without touching the DB (non-Windows runners see zero
    extra queries).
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


def _claim_one(conn: psycopg2.extensions.connection) -> dict[str, Any] | None:
    """
    Claim a single pending job in the current transaction without gating, then
    commit. Used on the degrade-safe path when the control row can't be read.
    """
    with conn.cursor() as cur:
        cur.execute(_CLAIM_SQL, (RUNNER_IDENTITY,))
        row = cur.fetchone()
        conn.commit()
        return dict(row) if row else None


def _claim_job(
    conn: psycopg2.extensions.connection,
) -> dict[str, Any] | None:
    """
    Atomically claim one pending job, honoring the runner_control gate.

    Gate (CONTRACT §1.4): claim iff (NOT paused) AND
    (run_limit IS NULL OR run_limit > 0). When a bounded run is active
    (run_limit not NULL), the counter is decremented by 1 in the SAME
    transaction as the claim — and only when a row is actually claimed, so an
    empty-queue poll never consumes budget. The runner_control row is locked
    FOR UPDATE so the gate read, the claim, and the decrement are atomic.

    Returns the row dict {id, file_path, checksum}, or None if the queue is
    empty or a gate is set (host-local busy flag, paused, or run_limit
    exhausted). A missing runner_control table/row degrades to
    not-paused/unlimited so the runner still works before the Go service has
    initialized the schema.
    """
    if BUSY_FLAG_PATH.exists():
        log.info("Busy flag present (%s) — skipping claim", BUSY_FLAG_PATH)
        return None
    if _is_api(conn):
        return _api_claim(conn)

    # Gate read, claim, and decrement all happen in ONE cursor under ONE
    # transaction, so the FOR UPDATE lock on runner_control is held continuously
    # from the gate read through the decrement and is released only by the final
    # commit (or rollback). In psycopg2 the transaction belongs to the connection,
    # not the cursor — but keeping everything in a single scope makes the
    # atomicity self-evident and guarantees the lock is released here (rollback on
    # any failure) rather than relying on the caller. On any failure (e.g. the
    # table doesn't exist yet) degrade safe: roll back and claim without gating.
    try:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT paused, run_limit FROM runner_control WHERE id = 1 FOR UPDATE"
            )
            paused, run_limit = _control_values(cur.fetchone())

            if paused:
                conn.commit()  # release the lock; no claim this cycle
                log.info("Pipeline paused (runner_control.paused) — skipping claim")
                return None
            if run_limit is not None and run_limit <= 0:
                conn.commit()  # release the lock; no claim this cycle
                log.info("Run limit reached (run_limit=0) — skipping claim")
                return None

            # Still holding the lock. Claim one job; on success, decrement a
            # bounded run by 1 in the same transaction so N is exact. The
            # decrement runs only when a row was claimed, so an empty-queue poll
            # never consumes budget.
            cur.execute(_CLAIM_SQL, (RUNNER_IDENTITY,))
            row = cur.fetchone()
            if row is not None and run_limit is not None:
                cur.execute(
                    "UPDATE runner_control "
                    "SET run_limit = run_limit - 1, updated_at = now() "
                    "WHERE id = 1"
                )
            conn.commit()  # release the lock after claim + decrement
            return dict(row) if row else None
    except Exception as exc:  # noqa: BLE001 — degrade safe on any DB/schema error
        conn.rollback()  # always release the FOR UPDATE lock on failure
        log.debug("Control/claim failed (%s) — degrading to ungated claim", exc)
        return _claim_one(conn)


def _api_claim(conn: _ApiConn) -> dict[str, Any] | None:
    """
    HTTP API mode claim: POST /claim runs the whole gated claim (paused,
    run_limit, SKIP LOCKED claim, decrement) server-side in one transaction.
    There is no ungated fallback here — the server owns the gate — so an error
    raises to the main loop (logged, retried next poll). Not retried in place:
    a claim whose response was lost is recovered by the server on the next poll
    (the job still claimed by this runner comes back with "resumed": true). The
    book's raw bias_terms ride along and are stashed for _fetch_bias_terms.
    """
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
    return {"id": job["id"], "file_path": file_path, "checksum": job.get("checksum")}


def _heartbeat(conn: psycopg2.extensions.connection, job_id: str) -> bool | None:
    """Update updated_at to prevent stale-claim recovery from the Go service.
    Guarded on this runner's claim, so it never keeps another claim's row
    fresh. Returns True when stamped, False when the write failed (the caller
    reconnects), None when the row is no longer claimed by this runner.
    HTTP API mode: POST /jobs/{id}/heartbeat — 204 True, 409 None, else False."""
    if _is_api(conn):
        try:
            status, _ = conn.request(
                "POST", _job_path(job_id, "heartbeat"), {"runner": conn.identity},
                allow=(409,),
            )
        except Exception as exc:  # noqa: BLE001 — the loop reconnects next tick
            log.warning("Heartbeat failed for job %s: %s", job_id, exc)
            return False
        return None if status == 409 else True
    try:
        with conn.cursor() as cur:
            cur.execute(
                """
                UPDATE transcription_jobs
                SET    updated_at = now()
                WHERE  id = %s AND status = 'claimed' AND claimed_by = %s
                """,
                (job_id, RUNNER_IDENTITY),
            )
            stamped = getattr(cur, "rowcount", 1) != 0
        conn.commit()
        return True if stamped else None
    except Exception as exc:
        log.warning("Heartbeat failed for job %s: %s", job_id, exc)
        try:
            conn.rollback()
        except Exception:
            pass
        return False


def _heartbeat_loop(
    stop: threading.Event,
    job_id: str,
    interval: float | None = None,
    connect: Any = None,
) -> None:
    """
    The per-job heartbeat thread body: stamp the claimed row every `interval`
    seconds on its OWN connection (concurrent commits must never split the main
    thread's _mark_done transaction — psycopg2 connections are not shared).

    A failed open or a failed stamp drops the connection and reconnects on the
    next tick, instead of (as before) going quiet for the rest of the job — a
    silent heartbeat lets the Go stale sweep (CONTRACT §1.3) hand a job that is
    still running to another claim and burn an attempt.
    """
    interval = HEARTBEAT_INTERVAL if interval is None else interval
    if connect is None:
        def connect() -> Any:
            return _connect(connect_timeout=SIDE_CONNECT_TIMEOUT_SECONDS)
    hb_conn: Any = None
    try:
        while not stop.wait(interval):
            if hb_conn is None:
                try:
                    hb_conn = connect()
                except Exception as exc:  # noqa: BLE001 — retried next tick
                    log.warning("Heartbeat connection failed for job %s: %s", job_id, exc)
                    continue
            ok = _heartbeat(hb_conn, job_id)
            if ok is None:
                log.warning(
                    "Job %s is no longer claimed by %s — heartbeat stopped; "
                    "the job stops at its next window", job_id, RUNNER_IDENTITY,
                )
                ctx = _active_job
                if ctx is not None and ctx.job_id == job_id:
                    ctx.claim_lost.set()
                return
            if not ok:
                _close_quietly(hb_conn)
                hb_conn = None  # reconnect on the next tick
    finally:
        _close_quietly(hb_conn)


def _close_quietly(conn: Any) -> None:
    """Close a connection, ignoring every error (it may already be dead)."""
    if conn is None:
        return
    try:
        conn.close()
    except Exception:  # noqa: BLE001, S110 — best-effort cleanup
        pass



# ─── Self-report (HTTP API mode; CONTRACT §1.12) ──────────────────────────────
#
# In HTTP API mode the liveness heartbeat carries a self-report so the GPU host
# can be checked without a remote shell: identity, host, pid, start time, a GPU
# snapshot, the latest failure and the last WARNING-and-above log records. The
# server stores the latest copy (runner_reports) and serves it read-only. DB
# mode sends nothing new.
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
    """Attach the ring buffer to the runner's logger (HTTP API mode only)."""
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


def _runner_heartbeat(conn: psycopg2.extensions.connection) -> None:
    """
    Stamp a liveness heartbeat on the singleton runner_control row EVERY poll
    cycle — whether the runner is working, idle (empty queue), or parked/paused.

    This is the signal that distinguishes "alive but idle" from "down": the Go
    collector exposes it as earmark_runner_alive_seconds (seconds since this
    stamp). It is DISTINCT from _heartbeat(), which only stamps
    transcription_jobs.updated_at while a job is claimed (stale-claim recovery)
    and therefore goes quiet the moment the queue drains — the exact case that
    made an idle runner look identical to a dead one.

    It also stamps runner_version (the tag this runner runs) so the Go service
    can detect version skew (CONTRACT §1.4). The combined UPDATE is tried first;
    if runner_version is not yet in the schema it falls back to a liveness-only
    UPDATE so the heartbeat still records.

    Best-effort: any failure (e.g. the columns not yet deployed) is logged at
    DEBUG and swallowed so it can never disturb the claim/transcribe path. Uses
    its own commit/rollback so the connection is left clean for the subsequent
    gate + claim.

    HTTP API mode: POST /heartbeat (the server runs the same UPDATE), equally
    best-effort, carrying the self-report (_self_report, CONTRACT §1.12) — a
    report that cannot be built is left out, never the heartbeat.
    """
    if _is_api(conn):
        body: dict[str, Any] = {"version": RUNNER_VERSION}
        try:
            body.update(_self_report())
        except Exception as exc:  # noqa: BLE001 — the report never blocks liveness
            log.debug("self-report skipped (non-fatal): %s", exc)
        try:
            conn.request("POST", "/heartbeat", body)
        except Exception as exc:  # noqa: BLE001 — best-effort, like the SQL path
            log.debug("Runner liveness heartbeat failed (non-fatal): %s", exc)
        return
    try:
        with conn.cursor() as cur:
            cur.execute(
                "UPDATE runner_control "
                "SET runner_heartbeat_at = now(), runner_version = %s",
                (RUNNER_VERSION,),
            )
        conn.commit()
        return
    except Exception as exc:
        log.debug(
            "heartbeat+version stamp failed (%s); falling back to liveness-only",
            exc,
        )
        try:
            conn.rollback()
        except Exception:
            pass
    # Fallback: record liveness even if runner_version is not in the schema yet.
    try:
        with conn.cursor() as cur:
            cur.execute("UPDATE runner_control SET runner_heartbeat_at = now()")
        conn.commit()
    except Exception as exc:
        log.debug("Runner liveness heartbeat failed (non-fatal): %s", exc)
        try:
            conn.rollback()
        except Exception:
            pass


# ─── Self-update (DB-driven pull; CONTRACT §1.4 + §2.12) ──────────────────────
#
# The dashboard writes runner_control.desired_runner_version + update state
# 'requested'. Each poll cycle, BETWEEN jobs, the runner compares it to its own
# RUNNER_VERSION and — when behind and not in the eval (analyze) phase — fetches
# runner.py at the desired tag from raw.githubusercontent.com (mirroring the
# ansible get_url), self-checks the fetched file in a subprocess, atomically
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


def _read_update_request(
    conn: psycopg2.extensions.connection,
) -> tuple[str | None, str | None]:
    """Read (desired_runner_version, runner_update_state); ((None, None) if the
    columns are absent — defensive, like the phase read). HTTP API mode: the
    desiredRunnerVersion / runnerUpdateState fields of GET /control."""
    if _is_api(conn):
        doc = _api_control(conn)
        if doc is None:
            return None, None
        return doc.get("desiredRunnerVersion"), doc.get("runnerUpdateState")
    try:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT desired_runner_version, runner_update_state "
                "FROM runner_control WHERE id = 1"
            )
            row = cur.fetchone()
        conn.commit()
    except Exception as exc:
        log.debug("update-request read failed (%s) — assuming none", exc)
        try:
            conn.rollback()
        except Exception:
            pass
        return None, None
    if not row:
        return None, None
    if isinstance(row, dict):
        return row["desired_runner_version"], row["runner_update_state"]
    return row[0], row[1]


# Who set desired_runner_version (migration 00021; CONTRACT §1.4 "Following the
# server version"): an operator's explicit request, or the server following its
# own release tag (RUNNER_FOLLOW_SERVER_VERSION). Informational only — the
# update rule above does not depend on it; it goes in the self-update log line.
UPDATE_SOURCES: tuple[str, ...] = ("operator", "follow")


def _update_source(value: object) -> str | None:
    """A desired_runner_version_source value if it names a known owner, else
    None (absent on an older server/schema, null, an unknown token)."""
    return value if isinstance(value, str) and value in UPDATE_SOURCES else None


def _read_update_source(conn: psycopg2.extensions.connection) -> str | None:
    """Best-effort read of desired_runner_version_source; None when unknown (a
    server/schema predating it, a read error, or no request). HTTP API mode:
    the desiredRunnerVersionSource field of GET /control — _maybe_self_update
    takes it from its own single control document instead of calling this."""
    if _is_api(conn):
        doc = _api_control(conn)
        value = doc.get("desiredRunnerVersionSource") if doc else None
    else:
        try:
            with conn.cursor() as cur:
                cur.execute(
                    "SELECT desired_runner_version_source "
                    "FROM runner_control WHERE id = 1"
                )
                row = cur.fetchone()
            conn.commit()
        except Exception as exc:  # noqa: BLE001 — informational; pre-00021 schema
            log.debug("update-source read failed (%s) — unknown", exc)
            try:
                conn.rollback()
            except Exception:
                pass
            return None
        if isinstance(row, dict):
            value = row.get("desired_runner_version_source")
        else:
            value = row[0] if row else None
    return _update_source(value)


def _set_update_state(
    conn: psycopg2.extensions.connection,
    state: str,
    error: str | None,
    version: str | None = None,
) -> None:
    """Record the self-update state machine transition (best-effort).

    `version` is the target the transition belongs to (the desired version
    being attempted or reached): the write then applies only while that is
    still desired_runner_version, so an attempt at a target the server's
    follower (or an operator) replaced meanwhile cannot stamp the new target
    (CONTRACT §1.4 "Following the server version"). None = unconditional.
    HTTP API mode: PUT /update-state with the optional `version` field (a
    server that predates it ignores it and writes unconditionally)."""
    if _is_api(conn):
        body: dict[str, str | None] = {"state": state, "error": error}
        if version is not None:
            body["version"] = version
        try:
            conn.request("PUT", "/update-state", body)
        except Exception as exc:  # noqa: BLE001 — best-effort, like the SQL path
            log.debug("update-state write failed (non-fatal): %s", exc)
        return
    sql = (
        "UPDATE runner_control SET runner_update_state = %s, "
        "runner_update_error = %s, runner_update_at = now()"
    )
    params: tuple[str | None, ...] = (state, error)
    if version is not None:
        sql += " WHERE desired_runner_version IS NOT DISTINCT FROM %s"
        params += (version,)
    try:
        with conn.cursor() as cur:
            cur.execute(sql, params)
        conn.commit()
    except Exception as exc:
        log.debug("update-state write failed (non-fatal): %s", exc)
        try:
            conn.rollback()
        except Exception:
            pass


def _fetch_runner_source(version: str) -> bytes:
    """Fetch runner/runner.py at the given tag from GitHub raw (outbound-only,
    public repo, no token — same provenance as the ansible get_url)."""
    # `version` originates from the dashboard/API; a git tag or sha is the only
    # legitimate value. Whitelist it before it reaches the URL — defence-in-depth
    # against path traversal / URL injection even though desired_runner_version is
    # operator-controlled behind the CONTROL_API_TOKEN gate.
    if not re.fullmatch(r"[A-Za-z0-9._-]+", version):
        raise RuntimeError(f"refusing to fetch invalid version string: {version!r}")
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
    # COPY of the env. We copy-and-strip rather than whitelist because runner.py
    # reads its transport config at import time (EARMARK_API_URL +
    # EARMARK_RUNNER_TOKEN, else DATABASE_URL), so a bare allow-list would make
    # every --self-check fail spuriously. The venv's own packages still import (they are
    # located via the venv interpreter, not PYTHONPATH).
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


def _perform_self_update(desired: str) -> None:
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
    data = _fetch_runner_source(desired)
    # Log the integrity digest so it can be matched against the ansible role's
    # asr_runner_source_checksum for the same tag (provenance audit trail).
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


def _maybe_self_update(conn: psycopg2.extensions.connection) -> bool:
    """
    Called at the between-jobs gate (no claimed job by construction). Returns
    True only on the unreachable post-re-exec path; False otherwise.

    Also finalizes the state machine: when this process already IS the desired
    version (i.e. we are the freshly re-exec'd new runner), it stamps the
    in-flight update 'success'.
    """
    if not RUNNER_SELF_UPDATE_ENABLED:
        return False
    # HTTP API mode: desired version, state, phase AND the update source come
    # from ONE control document. Reading the phase separately (_read_phase)
    # would let a failed second read degrade to 'idle' and re-exec into a GPU
    # the judge owns.
    phase: str | None = None
    source: str | None = None
    if _is_api(conn):
        doc = _api_control(conn)
        if doc is None:
            log.debug("self-update check skipped: control read failed")
            return False
        desired, state = doc.get("desiredRunnerVersion"), doc.get("runnerUpdateState")
        raw_phase = doc.get("phase")
        phase = raw_phase if isinstance(raw_phase, str) and raw_phase else None
        source = _update_source(doc.get("desiredRunnerVersionSource"))
    else:
        desired, state = _read_update_request(conn)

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
    # HTTP API mode: a control document without a phase is no evidence the GPU
    # is free → defer, never assume idle.
    if _is_api(conn):
        if phase is None:
            log.info("self-update to %s deferred: the control read carried no phase", desired)
            return False
    else:
        phase = _read_phase(conn)
        source = _read_update_source(conn)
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
        _perform_self_update(desired)  # type: ignore[arg-type]
    except Exception as exc:
        log.exception("self-update to %s failed", desired)
        _set_update_state(
            conn, UPDATE_STATE_FAILED, str(exc)[:MAX_ERROR_LEN], desired
        )
        return False

    log.info("self-update staged (%s -> %s); re-execing", RUNNER_VERSION, desired)
    # Clear any pending transaction before orphaning the connection across the
    # re-exec — the process image is about to be replaced, so leave no half-open
    # transaction behind.
    try:
        conn.rollback()
    except Exception:
        pass
    try:
        conn.close()
    except Exception:
        pass
    _reexec()  # replaces the process image; never returns (exits on failure)
    return True  # unreachable


def _fetch_bias_terms(
    conn: psycopg2.extensions.connection,
    file_path: str,
) -> list[str] | None:
    """
    Look up book_metadata.bias_terms for the book that owns *file_path*.

    The book_dir key is derived from file_path by taking its parent directory
    component (os.path.dirname), matching the convention used by the Go service
    when it inserts rows into book_metadata.

    Returns a non-empty list of strings on success, or None when:
      - the row does not exist,
      - bias_terms is NULL,
      - the list is empty after stripping whitespace,
      - any DB / schema error occurs.

    This call is best-effort: any error is logged at WARNING level and the
    function returns None so the job proceeds with plain (unbiased) transcription.
    The connection transaction state is left clean (commit on success, rollback on
    any error) so the caller's subsequent heartbeat / mark_done calls are not
    affected.
    """
    # posixpath, not os.path: file_path is a POSIX DB path even on a Windows runner.
    book_dir = posixpath.dirname(file_path)
    if _is_api(conn):
        # HTTP API mode: the claim response already carried the raw array
        # (null when absent or when the server's lookup failed — it logs that).
        raw_api = conn.claim_bias_terms.get(file_path)
        if raw_api is None:
            log.debug("No bias_terms for book_dir=%r — no biasing", book_dir)
            return None
        if not isinstance(raw_api, list):
            log.warning(
                "bias_terms for book_dir=%r is not a list (proceeding without biasing)",
                book_dir,
            )
            return None
        return _clean_bias_terms(raw_api, book_dir)
    try:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT bias_terms FROM book_metadata WHERE book_dir = %s",
                (book_dir,),
            )
            row = cur.fetchone()
        conn.commit()
    except Exception as exc:  # noqa: BLE001
        log.warning(
            "bias_terms lookup failed for book_dir=%r (proceeding without biasing): %s",
            book_dir,
            exc,
        )
        try:
            conn.rollback()
        except Exception:
            pass
        return None

    if row is None:
        log.debug("No book_metadata row for book_dir=%r — no biasing", book_dir)
        return None

    # bias_terms is a TEXT[] column; psycopg2 returns it as a Python list or None.
    raw: list[str] | None = row["bias_terms"] if isinstance(row, dict) else row[0]
    return _clean_bias_terms(raw, book_dir)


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


# Whether transcripts has the provenance columns (migration 00006). Probed once
# per process, and only cached once True: a schema that lacks them now may be
# migrated while the runner is up.
_PROVENANCE_COLUMNS: bool = False


def _has_provenance_columns(conn: psycopg2.extensions.connection) -> bool:
    """True when transcripts has the 00006 provenance columns. Always True in
    HTTP API mode: the server's schema is current."""
    global _PROVENANCE_COLUMNS
    if _is_api(conn):
        return True
    if _PROVENANCE_COLUMNS:
        return True
    with conn.cursor() as cur:
        cur.execute(
            """
            SELECT count(*) FROM information_schema.columns
             WHERE table_schema = current_schema()
               AND table_name = 'transcripts'
               AND column_name IN ('embedded_asin', 'asr_model_sha256',
                                   'asr_runner_version', 'asr_params')
            """
        )
        row = cur.fetchone()
    # _connect() uses RealDictCursor: the row is a dict ({"count": n}), and
    # row[0] on it raises KeyError — accept both shapes.
    count = (next(iter(row.values())) if isinstance(row, dict) else row[0]) if row else 0
    _PROVENANCE_COLUMNS = int(count) == 4
    return _PROVENANCE_COLUMNS


class _ClaimLost(Exception):
    """The job row is no longer claimed by this runner (the stale sweep re-pended
    it, or another claim took it over): this runner must not write its status.
    Not a failure of the job — the main loop leaves the row alone and keeps the
    checkpoint, so whoever holds the claim now can resume from it."""


def _mark_done(
    conn: psycopg2.extensions.connection,
    job_id: str,
    file_path: str,
    checksum: str,
    result: dict[str, Any],
) -> None:
    """
    Write transcript row and mark job done in a single transaction.

    result keys: language, duration_seconds, speaker_count, segments, raw_text
    (+ optional embedded_asin)

    When the database has the provenance columns (migration 00006) the row
    also carries the ASR provenance the Go worker stamps the asr recipe from
    (CONTRACT §1.9) and the embedded ASIN tag (§1.6). Against an older schema
    the original INSERT is used, so a runner that updates before earmark
    migrates keeps working.

    HTTP API mode: POST /jobs/{id}/complete (see _api_mark_done).
    """
    if _is_api(conn):
        _api_mark_done(conn, job_id, file_path, result)
        return
    base = (
        job_id,
        file_path,
        checksum,
        result["language"],
        result["duration_seconds"],
        result.get("speaker_count"),
        json.dumps(result["segments"]),
        result["raw_text"],
        ASR_MODEL_ID,
    )
    with conn.cursor() as cur:
        if _has_provenance_columns(conn):
            cur.execute(
                """
                INSERT INTO transcripts
                    (job_id, file_path, checksum, language, duration_seconds,
                     speaker_count, segments, raw_text, model_name,
                     embedded_asin, asr_model_sha256, asr_runner_version, asr_params)
                VALUES (%s, %s, %s, %s, %s, %s, %s::jsonb, %s, %s,
                        %s, %s, %s, %s::jsonb)
                ON CONFLICT (job_id) DO NOTHING
                """,
                base
                + (
                    result.get("embedded_asin"),
                    _ASR_MODEL_SHA256,
                    _provenance_runner_version(),
                    json.dumps(_asr_params(), sort_keys=True),
                ),
            )
        else:
            cur.execute(
                """
                INSERT INTO transcripts
                    (job_id, file_path, checksum, language, duration_seconds,
                     speaker_count, segments, raw_text, model_name)
                VALUES (%s, %s, %s, %s, %s, %s, %s::jsonb, %s, %s)
                ON CONFLICT (job_id) DO NOTHING
                """,
                base,
            )
        # The INSERT is ON CONFLICT (job_id) DO NOTHING so a replayed write is
        # harmless. The UPDATE is guarded on this runner's claim: a reconnect-retried write (or a job
        # the stale sweep re-pended mid-run and another claim since took over,
        # requeued or finished) must never be overwritten to 'done'. No row
        # matched → roll back the transcript INSERT too and report _ClaimLost.
        cur.execute(
            """
            UPDATE transcription_jobs
            SET    status = 'done',
                   error  = NULL
            WHERE  id = %s AND status = 'claimed' AND claimed_by = %s
            """,
            (job_id, RUNNER_IDENTITY),
        )
        claimed = getattr(cur, "rowcount", 1) != 0
    if not claimed:
        conn.rollback()
        # Idempotent: a job already 'done' (an earlier commit of this very
        # write landed before its connection dropped) is success, not a loss.
        if _job_status(conn, job_id) == "done":
            log.info("Job %s already done (an earlier commit landed)", job_id)
            return
        raise _ClaimLost(f"job {job_id} is no longer claimed by {RUNNER_IDENTITY}")
    conn.commit()
    log.info("Job %s marked done (file: %s)", job_id, file_path)


def _api_mark_done(
    conn: _ApiConn, job_id: str, file_path: str, result: dict[str, Any]
) -> None:
    """
    HTTP API mode _mark_done: one POST /jobs/{id}/complete carrying the
    transcript, its provenance and the run_metrics fields; the server writes
    transcript + status + metrics in one transaction (file_path/checksum come
    from its job row). 200 is success — alreadyDone included (an earlier commit
    of this very write landed); 409 → _ClaimLost. Transport errors and every
    status but 400/413/422 (3xx/401/403/404 included) raise a transient
    _ApiError (TRANSIENT_DB), so _mark_done_with_retry retries them and, once
    spent, main() releases transiently and keeps the checkpoint; segments are serialized with allow_nan=False, so a NaN is a
    ValueError (permanent), as Postgres' jsonb rejection is in DB mode.
    """
    body = {
        "runner": conn.identity,
        "language": result["language"],
        "durationSeconds": result["duration_seconds"],
        "speakerCount": result.get("speaker_count"),
        "segments": result["segments"],
        "rawText": result["raw_text"],
        "modelName": ASR_MODEL_ID,
        "embeddedAsin": result.get("embedded_asin"),
        "asrModelSha256": _ASR_MODEL_SHA256,
        "asrRunnerVersion": _provenance_runner_version(),
        "asrParams": _asr_params(),
        "metrics": _api_metrics(result),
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
    conn: psycopg2.extensions.connection,
    job_id: str,
    reason: str = "graceful shutdown",
) -> None:
    """
    Hand an in-flight job back to the queue on a graceful stop or a mid-job
    GPU yield (`reason` is only logged).

    Same reset as the Go stale-claim recovery (CONTRACT §1.3) but immediate, so
    the job is not stranded in 'claimed' for STALE_JOB_TIMEOUT. The claim's
    attempt is refunded: an operator/service stop is not the job's fault, and
    repeated deploy restarts must not push a long book over the 3-attempt cap
    (a job that crashes the runner never reaches this path, so the cap still
    catches poison jobs). Guarded on status + claimed_by so it never touches a
    job another runner (or the stale-claim sweep) has since taken over.

    Best-effort: a failure is logged and the stale-claim recovery remains the
    backstop. HTTP API mode: POST /jobs/{id}/release.
    """
    def write(c: Any) -> Any:
        if _is_api(c):
            _, doc = c.request("POST", _job_path(job_id, "release"), {"runner": c.identity})
            return doc.get("released") if isinstance(doc, dict) else None
        with c.cursor() as cur:
            cur.execute(
                """
                UPDATE transcription_jobs
                SET    status     = 'pending',
                       claimed_by = NULL,
                       claimed_at = NULL,
                       attempts   = GREATEST(attempts - 1, 0),
                       updated_at = now()
                WHERE  id = %s AND status = 'claimed' AND claimed_by = %s
                """,
                (job_id, RUNNER_IDENTITY),
            )

    try:
        released = _job_write(conn, f"release job {job_id}", write)
        if released is False:
            log.info("Job %s not released (%s): no longer claimed by this runner", job_id, reason)
        else:
            log.info("Job %s released back to pending (%s)", job_id, reason)
    except Exception as exc:  # noqa: BLE001 — the stale sweep is the backstop
        log.error("Failed to release job %s (%s): %s", job_id, reason, exc)


# Release after transient retries ran out (CONTRACT §1.3). Unlike _release_job
# the attempt is NOT refunded, so MAX_ATTEMPTS still bounds a job that keeps
# failing transiently; the claim that used the last attempt fails the job here
# instead of leaving it 'pending' with attempts at the cap (a row no claim and
# no stale sweep would ever pick up again). The error is recorded either way.
_RELEASE_TRANSIENT_SQL = f"""
    UPDATE transcription_jobs
    SET    status     = CASE WHEN attempts >= {MAX_ATTEMPTS} THEN 'failed' ELSE 'pending' END,
           claimed_by = CASE WHEN attempts >= {MAX_ATTEMPTS} THEN claimed_by END,
           claimed_at = CASE WHEN attempts >= {MAX_ATTEMPTS} THEN claimed_at END,
           error      = CASE WHEN attempts >= {MAX_ATTEMPTS}
                             THEN 'max attempts reached; last transient error: ' || %s
                             ELSE %s END,
           updated_at = now()
    WHERE  id = %s AND status = 'claimed' AND claimed_by = %s
    RETURNING status
"""


def _release_job_transient(
    conn: psycopg2.extensions.connection, job_id: str, error: str
) -> None:
    """
    Release a job whose transient retries are exhausted (_RELEASE_TRANSIENT_SQL):
    back to pending with the attempt kept and the error recorded, or failed when
    that was its last attempt. The job connection may be the thing that broke,
    so a failure is retried once on a fresh connection; if that fails too the
    Go stale sweep remains the backstop.
    """
    truncated = error[:MAX_ERROR_LEN]
    params = (truncated, truncated, job_id, RUNNER_IDENTITY)

    def write(c: Any) -> Any:
        if _is_api(c):
            _, doc = c.request(
                "POST", _job_path(job_id, "release-transient"),
                {"runner": c.identity, "error": truncated},
            )
            return {"status": doc.get("status")} if isinstance(doc, dict) else None
        with c.cursor() as cur:
            cur.execute(_RELEASE_TRANSIENT_SQL, params)
            return cur.fetchone()

    try:
        row = _job_write(conn, f"transient release of job {job_id}", write)
    except Exception as exc:  # noqa: BLE001 — the stale sweep is the backstop
        log.error("Failed to release job %s after a transient failure: %s", job_id, exc)
        return
    status = (row.get("status") if isinstance(row, dict) else row[0]) if row else None
    log.warning(
        "Job %s released after transient failure (now %s): %s",
        job_id,
        status or "unchanged — no longer claimed by this runner",
        truncated,
    )


def _mark_failed(
    conn: psycopg2.extensions.connection, job_id: str, error: str
) -> None:
    """Mark a job as permanently failed with a truncated error message."""
    truncated = error[:MAX_ERROR_LEN]

    def write(c: Any) -> None:
        if _is_api(c):
            c.request(
                "POST", _job_path(job_id, "fail"), {"runner": c.identity, "error": truncated}
            )
            return
        with c.cursor() as cur:
            cur.execute(
                """
                UPDATE transcription_jobs
                SET    status = 'failed',
                       error  = %s
                WHERE  id = %s AND status = 'claimed' AND claimed_by = %s
                """,
                (truncated, job_id, RUNNER_IDENTITY),
            )

    try:
        # _job_write rolls back first: a permanent SQL error in _mark_done
        # leaves the job connection in an aborted transaction.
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


# SQLSTATEs that mean the connection, not the statement, failed: class 08
# (connection exception) and 57P01-57P03 (admin/crash shutdown, cannot connect
# now). Any other OperationalError (a statement timeout, a lock timeout, out of
# disk) is the statement's own failure and is permanent.
_DB_TRANSIENT_SQLSTATE_PREFIXES: tuple[str, ...] = ("08", "57P01", "57P02", "57P03")


def _is_connection_failure(exc: BaseException) -> bool:
    """For a psycopg2 OperationalError/InterfaceError: an InterfaceError
    (the connection is closed), no SQLSTATE at all (a client-side connection
    loss, "server closed the connection unexpectedly"), or a connection-class
    SQLSTATE."""
    if "InterfaceError" in _class_names(exc):
        return True
    pgcode = getattr(exc, "pgcode", None)
    return not pgcode or str(pgcode).startswith(_DB_TRANSIENT_SQLSTATE_PREFIXES)


def _classify_failure(exc: BaseException) -> str | None:
    """
    Classify a job failure: a TRANSIENT_* kind (retry, then release the job to
    pending) or None (permanent: mark it failed). Matches by class NAME where the
    type lives in an optional dependency, so it needs neither a real psycopg2
    nor torch. Walks the cause chain (_audio_probe wraps ffprobe's error).

      db       psycopg2 OperationalError / InterfaceError that is a connection
               loss (InterfaceError, no SQLSTATE, SQLSTATE 08xxx / 57P01-03);
               in HTTP API mode a transient _ApiError (transport failure, or any
               HTTP status but 400/413/422 — those are permanent)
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
            # HTTP API mode: a transport failure or any status but 400/413/422
            # (a 3xx included) → the control plane is unreachable or
            # misconfigured (retry + backoff like a DB drop, checkpoint kept);
            # those three mean the request itself is bad → permanent. Checked
            # first so the wrapped URLError (an OSError) never reaches the
            # books-share probe below.
            return TRANSIENT_DB if e.transient else None
        names = _class_names(e)
        if names & {"OperationalError", "InterfaceError"} and "psycopg2" in (
            type(e).__module__ or ""
        ) and _is_connection_failure(e):
            return TRANSIENT_DB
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


class _ConnRef:
    """The main loop's job connection, replaceable when a DB retry reconnects."""

    def __init__(self, conn: Any) -> None:
        self.conn = conn

    def live(self) -> Any:
        """ref.conn, reconnected first when psycopg2 has marked it closed (the
        new connection replaces it). A failed reconnect leaves the dead one
        (every reader degrades safe; every job write falls back to a fresh
        connection itself)."""
        if _conn_closed(self.conn):
            try:
                fresh = _connect(connect_timeout=SIDE_CONNECT_TIMEOUT_SECONDS)
            except Exception as exc:  # noqa: BLE001 — callers degrade safe
                log.warning("job connection lost and reconnect failed: %s", exc)
                return self.conn
            _close_quietly(self.conn)
            self.conn = fresh
        return self.conn


def _job_status(conn: psycopg2.extensions.connection, job_id: str) -> str | None:
    """The job's current status (own transaction), for _mark_done's retry.
    HTTP API mode: GET /jobs/{id} (404 → None)."""
    if _is_api(conn):
        status, doc = conn.request("GET", _job_path(job_id), allow=(404,))
        if status == 404 or not isinstance(doc, dict) or doc.get("status") is None:
            return None
        return str(doc["status"])
    with conn.cursor() as cur:
        cur.execute("SELECT status FROM transcription_jobs WHERE id = %s", (job_id,))
        row = cur.fetchone()
    conn.commit()
    if row is None:
        return None
    return str(row["status"] if isinstance(row, dict) else row[0])


def _mark_done_with_retry(
    ref: _ConnRef, job_id: str, file_path: str, checksum: str, result: dict[str, Any]
) -> None:
    """
    _mark_done, retrying a DB connection error (TRANSIENT_DB) up to
    RETRY_DB_ATTEMPTS times on a fresh connection after a backoff, so a DB blip
    at the end of a multi-hour job no longer throws the transcript away.

    A commit can fail AFTER the server applied it (the connection died while the
    COMMIT reply was in flight), so before writing again the retry checks the
    job: already 'done' means the first write landed (re-inserting would hit the
    job_id UNIQUE and fail a finished job). The live connection is left in
    ref.conn for the caller. Re-raises the last error when the budget is spent.
    """
    tries = 0
    while True:
        try:
            # Reconnect here, inside the try, so a failed reconnect is this try
            # (one budget unit), not a closed-connection error on the next one.
            if _conn_closed(ref.conn):
                ref.conn = _connect(connect_timeout=SIDE_CONNECT_TIMEOUT_SECONDS)
            if tries and _job_status(ref.conn, job_id) == "done":
                log.info("Job %s already done (the earlier commit landed)", job_id)
                return
            _mark_done(ref.conn, job_id, file_path, checksum, result)
            return
        except Exception as exc:
            if _classify_failure(exc) != TRANSIENT_DB:
                raise
            tries += 1
            if tries > RETRY_DB_ATTEMPTS:
                log.error("Job %s: DB error marking done, %d retries exhausted: %s",
                          job_id, RETRY_DB_ATTEMPTS, exc)
                raise
            delay = _backoff_delay(tries)
            log.warning("Job %s: DB error marking done (%s) — reconnecting, retry %d/%d in %.0f s",
                        job_id, exc, tries, RETRY_DB_ATTEMPTS, delay)
            _close_quietly(ref.conn)
            ref.conn = None  # reconnected at the top of the next try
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
) -> dict[str, Any]:
    """
    Derive the CONTRACT §2.13 backend descriptor (caps_applied, caps_requested,
    caps_skipped_reason, mean_word_confidence) from the ACTUAL run, not assumptions.

    Capability truth for NeMo Parakeet-TDT (established from this module's code):
      - word_timestamps   APPLIED: Parakeet-TDT emits native per-word timestamps
        (_build_segments builds words[] with start/end); always requested
        (asr_model.transcribe(..., timestamps=True) on every path).
      - context_biasing   APPLIED iff word-boosting actually ran this job
        (provider's ``active_terms`` = bias_terms present AND ASR_BIASING_ENABLED);
        REQUESTED iff the book had non-empty bias_terms. requested-but-not-applied
        → caps_skipped_reason (e.g. ASR_BIASING_ENABLED is off).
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
        if not ASR_BIASING_ENABLED:
            caps_skipped_reason["context_biasing"] = (
                "ASR_BIASING_ENABLED is off; bias terms present but boosting disabled"
            )
        else:
            caps_skipped_reason["context_biasing"] = (
                "bias terms could not be applied this run"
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
    call path.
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
    starting before the previous word ended). A legitimately repeated word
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
            if w["word"] == prev["word"] and w["start"] < prev["end"]:
                continue  # overlapping-window duplicate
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
            words.append(
                {
                    "word": w.get("word", ""),
                    "start": float(w.get("start", 0.0)),
                    "end": float(w.get("end", 0.0)),
                    "score": w.get("score"),
                    "speaker": w.get("speaker"),
                }
            )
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


# ---------------------------------------------------------------------------
# Run metrics writer (best-effort — must never fail the core transcript write)
# ---------------------------------------------------------------------------

_RUNNER_HOST: str = os.environ.get("HOSTNAME", "") or socket.gethostname()

_METRICS_UPSERT_SQL = """
    INSERT INTO run_metrics (
        job_id, audio_bytes, audio_channels, audio_sample_rate, audio_codec,
        audio_format, transcribe_started_at, transcribe_finished_at, asr_model,
        compute_type, runner_host, chunked, n_windows, char_count, word_count,
        segment_count,
        asr_family, asr_runtime, caps_applied, caps_requested,
        caps_skipped_reason, mean_word_confidence
    ) VALUES (
        %s, %s, %s, %s, %s,
        %s, %s, %s, %s,
        %s, %s, %s, %s, %s, %s,
        %s,
        %s, %s, %s::jsonb, %s::jsonb,
        %s::jsonb, %s
    )
    ON CONFLICT (job_id) DO UPDATE SET
        audio_bytes            = EXCLUDED.audio_bytes,
        audio_channels         = EXCLUDED.audio_channels,
        audio_sample_rate      = EXCLUDED.audio_sample_rate,
        audio_codec            = EXCLUDED.audio_codec,
        audio_format           = EXCLUDED.audio_format,
        transcribe_started_at  = EXCLUDED.transcribe_started_at,
        transcribe_finished_at = EXCLUDED.transcribe_finished_at,
        asr_model              = EXCLUDED.asr_model,
        compute_type           = EXCLUDED.compute_type,
        runner_host            = EXCLUDED.runner_host,
        chunked                = EXCLUDED.chunked,
        n_windows              = EXCLUDED.n_windows,
        char_count             = EXCLUDED.char_count,
        word_count             = EXCLUDED.word_count,
        segment_count          = EXCLUDED.segment_count,
        asr_family             = EXCLUDED.asr_family,
        asr_runtime            = EXCLUDED.asr_runtime,
        caps_applied           = EXCLUDED.caps_applied,
        caps_requested         = EXCLUDED.caps_requested,
        caps_skipped_reason    = EXCLUDED.caps_skipped_reason,
        mean_word_confidence   = EXCLUDED.mean_word_confidence,
        updated_at             = now()
"""


def _json_or_none(value: Any) -> str | None:
    """Serialize a dict to a JSON string for a ``%s::jsonb`` bind, or None.

    psycopg2 binds Python None → SQL NULL, and ``NULL::jsonb`` is NULL — so an
    omitted/empty descriptor field stays NULL ("unknown") in the column rather
    than the JSON literal ``null``.
    """
    if value is None:
        return None
    return json.dumps(value)


def _write_run_metrics(
    conn: psycopg2.extensions.connection,
    job_id: str,
    result: dict[str, Any],
) -> None:
    """
    Write per-run metrics into the ``run_metrics`` table (best-effort).

    CONTRACT §1.5 — the runner owns these columns:
        audio_bytes, audio_channels, audio_sample_rate, audio_codec,
        audio_format, transcribe_started_at, transcribe_finished_at,
        asr_model, compute_type, runner_host, chunked, n_windows,
        char_count, word_count, segment_count,
        and the §2.13 backend descriptor: asr_family, asr_runtime,
        caps_applied, caps_requested, caps_skipped_reason, mean_word_confidence.

    The embed_* columns are written by the embedding worker, not here.

    This call happens AFTER _mark_done has committed, so the transcript write
    is already durable.  The entire function is wrapped in try/except so any
    failure (missing table, schema mismatch, network drop) is logged as a
    warning and swallowed — it MUST NOT roll back the transcript or raise.

    Failure isolation is by try/except + rollback, not an explicit SAVEPOINT:
    the single INSERT … ON CONFLICT is followed by conn.commit() on success; on
    any exception the except clause rolls the connection back, discarding the
    failed statement and leaving the connection clean for the next job. The
    transcript was already committed by _mark_done before this call, so a rollback
    here can never undo it — there is no partial write either way (one statement,
    then commit-or-rollback).

    HTTP API mode: a no-op — the metrics rode with POST /jobs/{id}/complete and
    the server upserted them in the transcript's transaction.
    """
    if _is_api(conn):
        log.debug("run_metrics for job %s were sent with complete", job_id)
        return
    try:
        with conn.cursor() as cur:
            cur.execute(
                _METRICS_UPSERT_SQL,
                (
                    job_id,
                    result.get("audio_bytes"),
                    result.get("audio_channels"),
                    result.get("audio_sample_rate"),
                    result.get("audio_codec"),
                    result.get("audio_format"),
                    result.get("transcribe_started_at"),
                    result.get("transcribe_finished_at"),
                    ASR_MODEL_ID,
                    ASR_COMPUTE_TYPE,
                    _RUNNER_HOST,
                    result.get("chunked"),
                    result.get("n_windows"),
                    result.get("char_count"),
                    result.get("word_count"),
                    result.get("segment_count"),
                    # §2.13 backend descriptor. family/runtime come from the
                    # module-level env-derived constants (so they are populated
                    # even if a result dict predates the descriptor); the caps_*
                    # JSONB shapes and mean_word_confidence come from the result.
                    result.get("asr_family", ASR_FAMILY),
                    result.get("asr_runtime", ASR_RUNTIME),
                    _json_or_none(result.get("caps_applied")),
                    _json_or_none(result.get("caps_requested")),
                    _json_or_none(result.get("caps_skipped_reason")),
                    result.get("mean_word_confidence"),
                ),
            )
        conn.commit()
        log.info("run_metrics written for job %s", job_id)
    except Exception as exc:  # noqa: BLE001
        log.warning(
            "run_metrics write failed for job %s (non-fatal): %s", job_id, exc
        )
        try:
            conn.rollback()
        except Exception:
            pass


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
    ) -> dict[str, Any]:
        """
        Transcribe *audio_path* using NeMo Parakeet-TDT.

        When ASR_BIASING_ENABLED is true and *bias_terms* is non-empty, applies
        the boosting_tree word-boosting recipe to the model before inference:
          1. Writes bias_terms to a temp file (one term per line).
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

        active_terms = bias_terms if (bias_terms and ASR_BIASING_ENABLED) else None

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
# Provider factory
# ---------------------------------------------------------------------------


def _make_provider(backend: str) -> ASRProvider:
    """
    Instantiate the ASRProvider for the requested backend name.

    Currently supported:
        "nemo-parakeet"  — NeMoParakeetProvider (default)

    Raises ValueError for unrecognised backend names so a misconfigured
    ASR_BACKEND env var fails loudly at startup rather than silently.
    """
    if backend == "nemo-parakeet":
        return NeMoParakeetProvider()
    raise ValueError(
        f"Unknown ASR_BACKEND {backend!r}. Supported: 'nemo-parakeet'"
    )


# ---------------------------------------------------------------------------
# Main loop
# ---------------------------------------------------------------------------


def _transcribe_interruptibly(
    provider: ASRProvider, audio_path: Path, bias_terms: list[str] | None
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
        return provider.transcribe(audio_path, bias_terms=bias_terms)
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


def _mid_job_park_reason(ref: _ConnRef) -> str | None:
    """The mid-job yield check (CONTRACT §1.4): the same park gate as between
    jobs — paused, phase not on the GPU, or arbiter_yield — read on the idle job
    connection. Every read degrades safe, which on a dead connection would read
    "keep going" forever, so the connection is reconnected first when closed,
    and once more if the reads found it dead."""
    conn = ref.live()
    paused, _, phase, arbiter_yield = _read_gate_inputs(conn)
    if _conn_closed(conn) and ref.live() is not conn:
        paused, _, phase, arbiter_yield = _read_gate_inputs(ref.conn)
    if _should_park(paused, phase, arbiter_yield):
        return _park_reason(paused, phase, arbiter_yield)
    return None


def _log_transport() -> None:
    """Log the control-plane transport once at startup — the URL, never the
    token or the DSN — and, in HTTP API mode, the server's /info document."""
    if not API_MODE:
        log.info("transport: direct Postgres (DATABASE_URL)")
        return
    log.info("transport: HTTP API %s (EARMARK_RUNNER_TOKEN set)", EARMARK_API_URL)
    if os.environ.get("DATABASE_URL", "").strip():
        log.info("DATABASE_URL is set but ignored: the HTTP API transport is selected")
    if urllib.parse.urlsplit(EARMARK_API_URL or "").scheme == "http":
        log.warning("EARMARK_API_URL is plain http: the runner token is sent unencrypted")
    _api_info(_connect())


def main() -> None:
    global _active_job  # the job context the chunked path reads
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
    if API_MODE:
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
        conn: psycopg2.extensions.connection | None = None
        try:
            conn = _connect()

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
            # strict: in HTTP API mode a failed /control read raises to the
            # handler below (as an unreachable DB fails _connect() in DB mode)
            # rather than degrading to "not paused, idle" and unparking the
            # model mid-yield.
            gate_inputs = _read_gate_inputs(conn, strict=True)
            if _gate_gpu(conn, provider, gate_inputs):
                _evaluate_keep_awake(conn, False, *gate_inputs[:3])
                conn.close()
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
                _evaluate_keep_awake(conn, False, *gate_inputs[:3])
                conn.close()
                _shutdown.wait(min(POLL_INTERVAL, remaining) if remaining > 0 else POLL_INTERVAL)
                continue

            job = _claim_job(conn)
            if job is None:
                _evaluate_keep_awake(conn, False, *gate_inputs[:3])
        except Exception as exc:
            log.error("%s error during claim: %s", "API" if API_MODE else "DB", exc)
            _record_last_error(
                LAST_ERROR_CLAIM_LOOP, f"{'API' if API_MODE else 'DB'} error during claim: {exc}"
            )
            # Release rather than hold: with the DB unreachable no progress is
            # possible, and holding could keep the host awake indefinitely.
            # Harmless for a blip — releasing only lets the idle timer resume
            # counting; the next successful poll re-acquires.
            _keep_awake.release(f"evaluation failed: {exc}")
            if conn is not None:
                try:
                    conn.rollback()
                    conn.close()
                except Exception:
                    pass
            _shutdown.wait(POLL_INTERVAL)
            continue

        if job is None:
            conn.close()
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

        # Look up bias_terms for this book before starting the heartbeat thread.
        # This read uses the same connection as the claim (already committed), so
        # it is a clean new transaction.  Best-effort: a DB error here logs and
        # returns None so the job proceeds without biasing rather than failing.
        bias_terms: list[str] | None = None
        if ASR_BIASING_ENABLED and "biasing" in provider.capabilities():
            bias_terms = _fetch_bias_terms(conn, file_path)

        # Heartbeat thread with its OWN connection so concurrent commits cannot
        # split the _mark_done transaction (psycopg2 thread-safety); it
        # reconnects on failure (_heartbeat_loop).
        stop_hb = threading.Event()
        hb_thread = threading.Thread(
            target=_heartbeat_loop, args=(stop_hb, job_id), daemon=True
        )
        hb_thread.start()

        # The job connection; a DB retry in _mark_done_with_retry may replace it.
        ref = _ConnRef(conn)
        _active_job = _JobContext(
            job_id,
            file_path,
            bias_terms=bias_terms,
            should_yield=lambda ref=ref: _mid_job_park_reason(ref),
            checksum=checksum,
        )
        try:
            # Re-root the producer's BOOKS_DB_ROOT-relative file_path onto this
            # host's BOOKS_MOUNT; this also rejects DB-sourced paths that escape
            # the books mount (path traversal). Computed inside the try so a bad
            # path marks the job failed rather than crashing the loop. A missing
            # file is retried only while the share itself is unreachable.
            audio_path = _with_retries("open audio", _require_audio, file_path)

            result = _transcribe_interruptibly(provider, audio_path, bias_terms)
            _mark_done_with_retry(ref, job_id, file_path, checksum, result)
            _delete_checkpoint(job_id)
            consecutive_transient, claim_not_before, hold_for_share = 0, 0.0, False
            # Best-effort metrics write — AFTER the transcript commit.
            # _write_run_metrics catches all exceptions internally and never
            # raises, so a missing run_metrics table (sibling schema PR not yet
            # deployed) or any other failure cannot affect the transcript write.
            _write_run_metrics(ref.conn, job_id, result)

        except _ShutdownInterrupt:
            log.warning(
                "Shutdown requested mid-transcription — releasing job %s", job_id
            )
            _release_job(ref.live(), job_id)
        except _ClaimLost as exc:
            log.warning("Job %s: %s — leaving the row alone (checkpoint kept)", job_id, exc)
        except _YieldInterrupt as yi:
            # The checkpoint holds every finished window; refund the attempt (a
            # yield is not the job's fault) and park at the next gate, at once.
            _release_job(ref.live(), job_id, reason=f"mid-job GPU yield: {yi}")
        except Exception as exc:
            kind = _classify_failure(exc)
            message = _failure_message(exc)
            if kind is None:
                log.exception("Transcription failed for job %s (permanent)", job_id)
                _record_last_error(LAST_ERROR_JOB_FAILED, f"job {job_id}: {message}")
                _mark_failed(ref.live(), job_id, message)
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
                    ref.live(), job_id, f"transient {kind} error (retries exhausted): {message}"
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
            _close_quietly(ref.conn)

    _keep_awake.release("shutdown")  # process exit would clear it too
    log.info("asr-runner shut down cleanly")


if __name__ == "__main__":
    # `--self-check`: reaching this line means the module parsed and imported
    # cleanly (all top-level code ran). The self-update path runs this on a
    # freshly-fetched candidate BEFORE swapping it in, so a broken version can
    # never replace the running one. No model load, no DB connection.
    if "--self-check" in sys.argv[1:]:
        print(f"self-check ok: runner {RUNNER_VERSION}")
        sys.exit(0)
    main()
