#!/usr/bin/env python3
"""
Unit tests for the asr-runner (runner.py).

No GPU stack, no database and no earmark server: the control-plane calls run
against _FakeAPI, a real HTTP server on 127.0.0.1 that answers the
/api/v1/asr/* routes from canned replies, so this runs anywhere:

    python -m pytest runner/test_runner.py
"""

from __future__ import annotations

import contextlib
import hashlib
import http.server
import importlib.util
import io
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import types
import unittest
from datetime import datetime, timezone
from pathlib import Path, PurePosixPath, PureWindowsPath
from typing import Any, ClassVar
from unittest import mock

# runner.py imports without its transport env (resegment.py relies on that);
# tests that need a handle build an _ApiConn against _FakeAPI. A developer
# shell that exports the pair (or only one of them) must not change the import.
os.environ.pop("EARMARK_API_URL", None)
os.environ.pop("EARMARK_RUNNER_TOKEN", None)

_RUNNER_PATH = Path(__file__).with_name("runner.py")
_spec = importlib.util.spec_from_file_location("asr_runner_under_test", _RUNNER_PATH)
assert _spec and _spec.loader
runner = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(runner)


# ── In-process control-plane stub ──────────────────────────────────────────────
class StubConn:
    """An in-process stand-in for runner._ApiConn (no sockets): request()
    answers from `routes` — (method, path under /api/v1/asr) → (status, doc),
    an exception to raise, or a callable(body) returning either — and records
    every call. An unrouted call raises a transient _ApiError (like a 404).
    The HTTP behaviour itself is covered against _FakeAPI further down."""

    def __init__(
        self,
        routes: dict[tuple[str, str], Any] | None = None,
        control: dict[str, Any] | None = None,
        identity: str = "runner-under-test",
    ) -> None:
        self.routes: dict[tuple[str, str], Any] = dict(routes or {})
        if control is not None:
            self.routes[("GET", "/control")] = (200, control)
        self.identity = identity
        self.base_url = "https://earmark.test"
        self.claim_bias_terms: dict[str, Any] = {}
        self.claim_lexicons: dict[str, Any] = {}
        self.calls: list[tuple[str, str, Any]] = []

    def request(
        self,
        method: str,
        path: str,
        body: Any = None,
        *,
        timeout: float = 0.0,
        allow: tuple[int, ...] = (),
    ) -> tuple[int, Any]:
        self.calls.append((method, path, body))
        reply = self.routes.get((method, path))
        if reply is None:
            raise runner._ApiError(f"{method} {path}: HTTP 404", 404, True)
        if callable(reply) and not isinstance(reply, BaseException):
            reply = reply(body)
        if isinstance(reply, BaseException):
            raise reply
        return reply

    def bodies(self, method: str, path: str) -> list[Any]:
        """The bodies sent to one route, in order."""
        return [b for m, p, b in self.calls if (m, p) == (method, path)]


class RunnerHeartbeatTests(unittest.TestCase):
    """_runner_heartbeat posts liveness + version every cycle, best-effort."""

    def test_posts_the_version(self) -> None:
        conn = StubConn({("POST", "/heartbeat"): (204, None)})
        with mock.patch.object(runner, "_self_report", return_value={}):
            runner._runner_heartbeat(conn)
        self.assertEqual(conn.bodies("POST", "/heartbeat"), [{"version": runner.RUNNER_VERSION}])

    def test_swallows_errors(self) -> None:
        conn = StubConn({("POST", "/heartbeat"): runner._ApiError("boom", 503, True)})
        with mock.patch.object(runner, "_self_report", return_value={}):
            runner._runner_heartbeat(conn)  # must not raise
        self.assertEqual(len(conn.calls), 1)


# A self-contained candidate that PASSES `python <file> --self-check` without
# importing nemo (so the swap's self-check works in CI).
_GOOD_SOURCE = b"import sys\nif '--self-check' in sys.argv[1:]:\n    print('ok')\n    sys.exit(0)\n"
# A syntactically broken candidate that FAILS --self-check (must NOT be swapped in).
_BAD_SOURCE = b"def (:\n    pass\n"


def _upd_conn(desired: object, state: object, phase: object = "idle",
              source: object = None) -> StubConn:
    """A StubConn whose GET /control carries a self-update request."""
    return StubConn(
        {("PUT", "/update-state"): (204, None)},
        control={"desiredRunnerVersion": desired, "runnerUpdateState": state,
                 "phase": phase, "desiredRunnerVersionSource": source},
    )


class _ReexecCalled(Exception):
    pass


class SelfUpdateTests(unittest.TestCase):
    """Version reporting + control-plane-driven self-update gate, fetch/swap, rollback."""

    def setUp(self) -> None:
        self._saved = {
            k: getattr(runner, k)
            for k in (
                "RUNNER_INSTALL_PATH",
                "RUNNER_VERSION_FILE",
                "RUNNER_VERSION",
                "RUNNER_SELF_UPDATE_ENABLED",
                "_fetch_runner_source",
                "_perform_self_update",
                "_reexec",
            )
        }
        runner.RUNNER_SELF_UPDATE_ENABLED = True

    def tearDown(self) -> None:
        for k, v in self._saved.items():
            setattr(runner, k, v)

    # ── version model ────────────────────────────────────────────────────────
    def test_version_file_wins_over_env(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            vf = Path(d) / "VERSION"
            vf.write_text("v9.9.9\n")
            runner.RUNNER_VERSION_FILE = vf
            os.environ["RUNNER_VERSION"] = "v0.0.1"
            try:
                self.assertEqual(runner._read_runner_version(), "v9.9.9")
            finally:
                del os.environ["RUNNER_VERSION"]

    def test_version_falls_back_to_env_then_unknown(self) -> None:
        runner.RUNNER_VERSION_FILE = Path("/nonexistent/earmark-VERSION")
        os.environ.pop("RUNNER_VERSION", None)
        self.assertEqual(runner._read_runner_version(), "unknown")
        os.environ["RUNNER_VERSION"] = "v1.2.3"
        try:
            self.assertEqual(runner._read_runner_version(), "v1.2.3")
        finally:
            del os.environ["RUNNER_VERSION"]

    # ── wire vocabulary ──────────────────────────────────────────────────────
    def test_update_state_tokens_are_the_wire_contract(self) -> None:
        # These five strings are a cross-language contract: the CHECK constraint
        # on runner_control.runner_update_state, the `state` enum of the
        # RunnerUpdate schema in docs/openapi.yaml, and what
        # POST /api/v1/runner/update writes. Renaming a constant must not
        # silently change the value that goes on the wire, so pin them.
        self.assertEqual(runner.UPDATE_STATE_IDLE, "idle")
        self.assertEqual(runner.UPDATE_STATE_REQUESTED, "requested")
        self.assertEqual(runner.UPDATE_STATE_UPDATING, "updating")
        self.assertEqual(runner.UPDATE_STATE_SUCCESS, "success")
        self.assertEqual(runner.UPDATE_STATE_FAILED, "failed")
        # In-flight = the two non-terminal states the runner finalizes from.
        self.assertEqual(
            runner.UPDATE_STATES_IN_FLIGHT, ("requested", "updating")
        )

    # ── pure gate ────────────────────────────────────────────────────────────
    def test_should_self_update_truth_table(self) -> None:
        self.assertTrue(runner._should_self_update("v1", "v2", "requested"))
        self.assertFalse(runner._should_self_update("v1", "v1", "requested"))  # converged
        self.assertFalse(runner._should_self_update("v1", "v2", "updating"))   # in-flight
        self.assertFalse(runner._should_self_update("v1", "v2", "failed"))     # no retry
        self.assertFalse(runner._should_self_update("v1", None, "requested"))  # nothing set

    def test_fetch_rejects_invalid_version(self) -> None:
        # `version` is interpolated into the GitHub raw URL, so a non-tag string
        # must be refused by the whitelist BEFORE any network call — each of these
        # raises without fetching.
        for bad in ("../../etc/passwd", "v1/../x", "v1 2", "v1;rm -rf", "", "a\nb"):
            with self.assertRaises(RuntimeError):
                runner._fetch_runner_source(bad, StubConn())

    # ── fetch → self-check → atomic swap ─────────────────────────────────────
    def test_perform_self_update_swaps_and_writes_version(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            target = Path(d) / "runner.py"
            target.write_bytes(b"# OLD RUNNER\n")
            runner.RUNNER_INSTALL_PATH = target
            runner.RUNNER_VERSION_FILE = Path(d) / "VERSION"
            runner._fetch_runner_source = lambda v, c: _GOOD_SOURCE
            runner._perform_self_update("v2.0.0", StubConn())
            self.assertEqual(target.read_bytes(), _GOOD_SOURCE)            # swapped
            self.assertEqual(runner.RUNNER_VERSION_FILE.read_text().strip(), "v2.0.0")
            self.assertEqual((target.with_name("runner.py.backup")).read_bytes(),
                             b"# OLD RUNNER\n")                            # backup kept
            self.assertFalse((target.with_name("runner.py.new")).exists())  # temp cleaned

    def test_perform_self_update_rolls_back_on_bad_candidate(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            target = Path(d) / "runner.py"
            target.write_bytes(b"# OLD RUNNER\n")
            runner.RUNNER_INSTALL_PATH = target
            runner.RUNNER_VERSION_FILE = Path(d) / "VERSION"
            runner._fetch_runner_source = lambda v, c: _BAD_SOURCE
            with self.assertRaises(RuntimeError):
                runner._perform_self_update("v2.0.0", StubConn())
            self.assertEqual(target.read_bytes(), b"# OLD RUNNER\n")       # untouched
            self.assertFalse((target.with_name("runner.py.new")).exists())  # temp cleaned
            self.assertFalse(runner.RUNNER_VERSION_FILE.exists())          # no version write

    def test_perform_self_update_fails_fast_when_dir_not_writable(self) -> None:
        # A non-writable install dir must raise an actionable error BEFORE any
        # network fetch — guards the root-owned-dir EACCES footgun (earmark#92).
        import unittest.mock as mock

        with tempfile.TemporaryDirectory() as d:
            runner.RUNNER_INSTALL_PATH = Path(d) / "runner.py"
            runner.RUNNER_VERSION_FILE = Path(d) / "VERSION"

            def _boom(_v: str, _c: object) -> bytes:  # must never be reached
                raise AssertionError("fetched despite non-writable install dir")

            runner._fetch_runner_source = _boom
            with mock.patch.object(runner.os, "access", return_value=False):
                with self.assertRaises(RuntimeError) as ctx:
                    runner._perform_self_update("v2.0.0", StubConn())
            self.assertIn("not writable", str(ctx.exception))
            self.assertFalse(runner.RUNNER_VERSION_FILE.exists())  # nothing written

    # ── _maybe_self_update orchestration ─────────────────────────────────────
    def test_maybe_update_finalizes_success_when_already_desired(self) -> None:
        conn = _upd_conn(runner.RUNNER_VERSION, "updating")
        self.assertFalse(runner._maybe_self_update(conn))
        self.assertEqual([b["state"] for b in conn.bodies("PUT", "/update-state")], ["success"])

    def test_maybe_update_noop_when_disabled(self) -> None:
        runner.RUNNER_SELF_UPDATE_ENABLED = False
        conn = _upd_conn("v9.9.9", "requested")
        self.assertFalse(runner._maybe_self_update(conn))
        self.assertEqual(conn.calls, [])

    def test_maybe_update_triggers_and_reexecs(self) -> None:
        runner.RUNNER_VERSION = "v1.0.0"
        calls: list[str] = []
        runner._perform_self_update = lambda v, c: calls.append(v)

        def _boom() -> None:
            raise _ReexecCalled()

        runner._reexec = _boom
        conn = _upd_conn("v2.0.0", "requested", phase="idle")
        with self.assertRaises(_ReexecCalled):
            runner._maybe_self_update(conn)
        self.assertEqual(calls, ["v2.0.0"])
        self.assertEqual([b["state"] for b in conn.bodies("PUT", "/update-state")], ["updating"])

    def test_maybe_update_logs_the_source(self) -> None:
        runner.RUNNER_VERSION = "v1.0.0"
        runner._perform_self_update = lambda v, c: None

        def _boom() -> None:
            raise _ReexecCalled()

        runner._reexec = _boom
        conn = _upd_conn("v2.0.0", "requested", phase="idle", source="follow")
        with self.assertLogs(runner.log, level="INFO") as logs, \
                self.assertRaises(_ReexecCalled):
            runner._maybe_self_update(conn)
        self.assertTrue(any("v1.0.0 -> v2.0.0 (requested by: follow)" in m for m in logs.output),
                        logs.output)

    def test_fetch_accepts_a_full_commit_sha(self) -> None:
        # POST /api/v1/runner/update with a PR's 40-character commit SHA is the
        # documented way to try a branch's runner: the ref whitelist passes it
        # into the raw URL unchanged.
        sha = "9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"
        seen: list[str] = []

        class _Resp:
            status = 200

            def __enter__(self) -> "_Resp":
                return self

            def __exit__(self, *exc: object) -> None:
                return None

            def read(self) -> bytes:
                return _GOOD_SOURCE

        def _urlopen(req: object, timeout: float = 0) -> _Resp:
            seen.append(req.full_url)  # type: ignore[attr-defined]
            return _Resp()

        with mock.patch.object(runner.urllib.request, "urlopen", _urlopen):
            self.assertEqual(runner._fetch_runner_source_github(sha), _GOOD_SOURCE)
        self.assertEqual(
            seen, [f"https://raw.githubusercontent.com/{runner.RUNNER_SOURCE_REPO}/{sha}/runner/runner.py"]
        )

    def test_maybe_update_defers_in_analyze_phase(self) -> None:
        runner.RUNNER_VERSION = "v1.0.0"
        calls: list[str] = []
        runner._perform_self_update = lambda v, c: calls.append(v)
        conn = _upd_conn("v2.0.0", "requested", phase="analyze")
        self.assertFalse(runner._maybe_self_update(conn))
        self.assertEqual(calls, [])  # deferred: eval owns the GPU

    def test_maybe_update_marks_failed_on_error(self) -> None:
        runner.RUNNER_VERSION = "v1.0.0"

        def _raise(v: str, c: object) -> None:
            raise RuntimeError("fetch exploded")

        runner._perform_self_update = _raise
        conn = _upd_conn("v2.0.0", "requested", phase="idle")
        self.assertFalse(runner._maybe_self_update(conn))
        self.assertEqual(conn.bodies("PUT", "/update-state")[-1]["state"], "failed")

    # ── target-scoped state stamps (CONTRACT §1.4 "Following the server version")
    def test_set_update_state_scoped_to_target(self) -> None:
        # With a version the server applies the write only while that version
        # is still desired, so a replaced target is never stamped by an older
        # attempt.
        conn = StubConn({("PUT", "/update-state"): (204, None)})
        runner._set_update_state(conn, runner.UPDATE_STATE_FAILED, "boom", "v1.0.0")
        self.assertEqual(conn.bodies("PUT", "/update-state"),
                         [{"state": "failed", "error": "boom", "version": "v1.0.0"}])

    def test_set_update_state_without_version_is_unconditional(self) -> None:
        conn = StubConn({("PUT", "/update-state"): (204, None)})
        runner._set_update_state(conn, runner.UPDATE_STATE_FAILED, "boom")
        self.assertEqual(conn.bodies("PUT", "/update-state"),
                         [{"state": "failed", "error": "boom"}])

    def test_maybe_update_stamps_carry_the_attempted_target(self) -> None:
        runner.RUNNER_VERSION = "v1.0.0"

        def _raise(v: str, c: object) -> None:
            raise RuntimeError("fetch exploded")

        runner._perform_self_update = _raise
        conn = _upd_conn("v2.0.0", "requested", phase="idle")
        self.assertFalse(runner._maybe_self_update(conn))
        self.assertEqual([(b["state"], b["version"]) for b in conn.bodies("PUT", "/update-state")],
                         [("updating", "v2.0.0"), ("failed", "v2.0.0")])

    def test_maybe_update_success_carries_the_reached_target(self) -> None:
        conn = _upd_conn(runner.RUNNER_VERSION, "updating")
        self.assertFalse(runner._maybe_self_update(conn))
        self.assertEqual(conn.bodies("PUT", "/update-state"),
                         [{"state": "success", "error": None, "version": runner.RUNNER_VERSION}])


class ShouldParkTests(unittest.TestCase):
    """_should_park is a pure decision: paused/phase → park the GPU model?"""

    def test_active_unlimited_stays_on_gpu(self) -> None:
        # Not paused + the GPU-allowed phases → model stays loaded (do not park).
        for phase in (None, "idle", "transcribe"):
            self.assertFalse(runner._should_park(False, phase), f"phase={phase!r}")

    def test_paused_parks_regardless_of_phase(self) -> None:
        # Paused dominates: park even on an otherwise-on-GPU phase.
        for phase in (None, "idle", "transcribe", "analyze"):
            self.assertTrue(runner._should_park(True, phase), f"phase={phase!r}")

    def test_analyze_phase_parks_when_not_paused(self) -> None:
        self.assertTrue(runner._should_park(False, "analyze"))

    def test_unknown_phase_parks_failsafe(self) -> None:
        # An unrecognised phase value is treated as "not safe to use the GPU".
        self.assertTrue(runner._should_park(False, "something-new"))


def _gate_conn(paused: bool = False, phase: object = "idle", parked_fails: bool = False,
               **extra: Any) -> StubConn:
    """A StubConn whose GET /control carries the gate inputs and whose
    PUT /gpu-parked records the published parked state (or fails)."""
    control: dict[str, Any] = {"paused": paused, "runLimit": None, **extra}
    if phase is not None:
        control["phase"] = phase
    parked: Any = runner._ApiError("PUT /gpu-parked: HTTP 503", 503, True) if parked_fails \
        else (204, None)
    return StubConn({("PUT", "/gpu-parked"): parked}, control=control)


def _parked_stamps(conn: StubConn) -> list[Any]:
    """What a GPU coordinator would observe: the parked values that reached
    the server (a failed PUT records nothing)."""
    if isinstance(conn.routes.get(("PUT", "/gpu-parked")), BaseException):
        return []
    return [b["parked"] for b in conn.bodies("PUT", "/gpu-parked")]


class ParkUnparkTests(unittest.TestCase):
    """NeMoParakeetProvider.park/unpark move the model and are idempotent."""

    def _provider_with_fake_torch(self):
        """A provider holding a fake model, with torch.cuda.empty_cache stubbed."""
        import unittest.mock as mock

        provider = runner.NeMoParakeetProvider()
        provider._asr_model = mock.MagicMock()
        # Stub the runtime `import torch` inside park() via sys.modules.
        fake_torch = types.ModuleType("torch")
        fake_torch.cuda = types.SimpleNamespace(empty_cache=mock.MagicMock())
        return provider, fake_torch

    def test_park_moves_to_cpu_and_empties_cache(self) -> None:
        import unittest.mock as mock

        provider, fake_torch = self._provider_with_fake_torch()
        with mock.patch.dict(sys.modules, {"torch": fake_torch}):
            provider.park()
        provider._asr_model.cpu.assert_called_once()
        fake_torch.cuda.empty_cache.assert_called_once()
        self.assertTrue(provider._parked)

    def test_park_is_idempotent(self) -> None:
        import unittest.mock as mock

        provider, fake_torch = self._provider_with_fake_torch()
        with mock.patch.dict(sys.modules, {"torch": fake_torch}):
            provider.park()
            provider.park()  # second call must be a no-op
        provider._asr_model.cpu.assert_called_once()
        self.assertEqual(fake_torch.cuda.empty_cache.call_count, 1)

    def test_unpark_restores_to_gpu(self) -> None:
        import unittest.mock as mock

        provider, fake_torch = self._provider_with_fake_torch()
        with mock.patch.dict(sys.modules, {"torch": fake_torch}):
            provider.park()
        provider.unpark()
        provider._asr_model.cuda.assert_called_once()
        self.assertFalse(provider._parked)

    def test_unpark_without_park_is_noop(self) -> None:
        provider, _ = self._provider_with_fake_torch()
        provider.unpark()  # never parked → no move
        provider._asr_model.cuda.assert_not_called()

    def test_park_with_no_model_is_noop(self) -> None:
        provider = runner.NeMoParakeetProvider()  # _asr_model is None
        provider.park()  # must not raise / not import torch
        self.assertFalse(provider._parked)

    def test_diarize_model_parks_too(self) -> None:
        import unittest.mock as mock

        provider, fake_torch = self._provider_with_fake_torch()
        provider._diarize_model = mock.MagicMock()
        with mock.patch.dict(sys.modules, {"torch": fake_torch}):
            provider.park()
        provider._diarize_model.cpu.assert_called_once()
        provider.unpark()
        provider._diarize_model.cuda.assert_called_once()

    def test_repeated_transitions_track_state(self) -> None:
        # Drive ONE provider through park → unpark → park → unpark and assert the
        # _parked flag and the underlying .cpu()/.cuda()/empty_cache() call counts
        # land in the right state at each step. Catches a stuck/inverted flag where
        # a second transition silently no-ops because state wasn't toggled.
        import unittest.mock as mock

        provider, fake_torch = self._provider_with_fake_torch()
        cpu, cuda = provider._asr_model.cpu, provider._asr_model.cuda
        empty_cache = fake_torch.cuda.empty_cache

        with mock.patch.dict(sys.modules, {"torch": fake_torch}):
            # 1) park
            provider.park()
            self.assertTrue(provider._parked)
            self.assertEqual(cpu.call_count, 1)
            self.assertEqual(cuda.call_count, 0)
            self.assertEqual(empty_cache.call_count, 1)

            # 2) unpark
            provider.unpark()
            self.assertFalse(provider._parked)
            self.assertEqual(cpu.call_count, 1)
            self.assertEqual(cuda.call_count, 1)
            self.assertEqual(empty_cache.call_count, 1)  # unpark does not empty cache

            # 3) park again — must actually move (not a stuck-flag no-op)
            provider.park()
            self.assertTrue(provider._parked)
            self.assertEqual(cpu.call_count, 2)
            self.assertEqual(cuda.call_count, 1)
            self.assertEqual(empty_cache.call_count, 2)

            # 4) unpark again
            provider.unpark()
            self.assertFalse(provider._parked)
            self.assertEqual(cpu.call_count, 2)
            self.assertEqual(cuda.call_count, 2)
            self.assertEqual(empty_cache.call_count, 2)


class _RecordingProvider:
    """A stub ASRProvider that records park/unpark calls (no real GPU)."""

    def __init__(self, park_raises: bool = False, unpark_raises: bool = False) -> None:
        self.parked = 0
        self.unparked = 0
        self.park_raises = park_raises
        self.unpark_raises = unpark_raises

    def park(self) -> None:
        self.parked += 1
        if self.park_raises:
            raise RuntimeError("simulated torch/CUDA failure")

    def unpark(self) -> None:
        self.unparked += 1
        if self.unpark_raises:
            raise RuntimeError("simulated torch/CUDA failure")


class GateGpuTests(unittest.TestCase):
    """_gate_gpu orchestrates the per-cycle sequence: read paused+phase →
    _should_park → park-and-skip-claim vs unpark-then-proceed. No real torch/GPU/server."""

    def test_active_unparks_and_proceeds_to_claim(self) -> None:
        # not paused + on-GPU phase → unpark, do not skip the claim.
        conn = _gate_conn(paused=False, phase="transcribe")
        provider = _RecordingProvider()
        skip = runner._gate_gpu(conn, provider)
        self.assertFalse(skip)  # claiming proceeds this cycle
        self.assertEqual(provider.unparked, 1)
        self.assertEqual(provider.parked, 0)

    def test_paused_parks_and_skips_claim(self) -> None:
        conn = _gate_conn(paused=True, phase="idle")
        provider = _RecordingProvider()
        skip = runner._gate_gpu(conn, provider)
        self.assertTrue(skip)  # claim skipped this cycle
        self.assertEqual(provider.parked, 1)
        self.assertEqual(provider.unparked, 0)

    def test_analyze_phase_parks_and_skips_claim(self) -> None:
        conn = _gate_conn(paused=False, phase="analyze")
        provider = _RecordingProvider()
        skip = runner._gate_gpu(conn, provider)
        self.assertTrue(skip)
        self.assertEqual(provider.parked, 1)

    def test_control_without_phase_keeps_model_active(self) -> None:
        # No phase in the control document → defaults to 'idle' → active.
        conn = _gate_conn(paused=False, phase=None)
        provider = _RecordingProvider()
        skip = runner._gate_gpu(conn, provider)
        self.assertFalse(skip)
        self.assertEqual(provider.unparked, 1)

    def test_park_failure_is_isolated_and_skips_claim(self) -> None:
        # A park() failure (e.g. torch unavailable) must NOT propagate to the
        # caller's claim handler. _gate_gpu catches it and still skips the claim.
        conn = _gate_conn(paused=True, phase="idle")
        provider = _RecordingProvider(park_raises=True)
        skip = runner._gate_gpu(conn, provider)  # must not raise
        self.assertTrue(skip)
        self.assertEqual(provider.parked, 1)

    def test_unpark_failure_is_isolated_and_skips_claim(self) -> None:
        # An unpark() failure means we couldn't reclaim the card → skip the claim
        # (don't transcribe on a card we don't own) rather than crash the loop.
        conn = _gate_conn(paused=False, phase="transcribe")
        provider = _RecordingProvider(unpark_raises=True)
        skip = runner._gate_gpu(conn, provider)  # must not raise
        self.assertTrue(skip)
        self.assertEqual(provider.unparked, 1)

    # ── published parked state (what a GPU coordinator reads) ──────────────

    def test_parking_publishes_parked_true(self) -> None:
        # The whole point: a coordinator that asked for phase='analyze' can
        # confirm the VRAM was actually released instead of guessing.
        conn = _gate_conn(paused=False, phase="analyze")
        provider = _RecordingProvider()
        runner._gate_gpu(conn, provider)
        self.assertEqual(_parked_stamps(conn), [True])

    def test_active_publishes_parked_false(self) -> None:
        conn = _gate_conn(paused=False, phase="transcribe")
        provider = _RecordingProvider()
        runner._gate_gpu(conn, provider)
        self.assertEqual(_parked_stamps(conn), [False])

    def test_failed_park_publishes_parked_false(self) -> None:
        # The safety-critical case. park() raised, so the model may still be on
        # the card. Publishing True here would tell a coordinator the VRAM is
        # free and let it hand the GPU to something else on top of a tenant that
        # never left — so a failed park must read as NOT parked.
        conn = _gate_conn(paused=True, phase="idle")
        provider = _RecordingProvider(park_raises=True)
        runner._gate_gpu(conn, provider)
        self.assertEqual(
            _parked_stamps(conn),
            [False],
            "a park that raised must never be published as parked",
        )

    def test_failed_unpark_publishes_parked_false(self) -> None:
        # unpark() raised: we could not reclaim the card. We were not asked to
        # park, so 'not parked' is both the intent and the conservative answer.
        conn = _gate_conn(paused=False, phase="transcribe")
        provider = _RecordingProvider(unpark_raises=True)
        runner._gate_gpu(conn, provider)
        self.assertEqual(_parked_stamps(conn), [False])

    def test_failed_parked_stamp_does_not_break_the_gate(self) -> None:
        # A failed stamp must never disturb the gate decision or propagate to
        # the claim path.
        conn = _gate_conn(paused=False, phase="analyze", parked_fails=True)
        provider = _RecordingProvider()
        skip = runner._gate_gpu(conn, provider)  # must not raise
        self.assertTrue(skip)
        self.assertEqual(provider.parked, 1)
        self.assertEqual(_parked_stamps(conn), [])  # nothing recorded; it raised


class ResolveAudioPathTests(unittest.TestCase):
    """_resolve_audio_path re-roots the producer's file_path onto BOOKS_MOUNT."""

    def setUp(self) -> None:
        self._mount = runner.BOOKS_MOUNT
        self._dbroot = runner.BOOKS_DB_ROOT
        runner.BOOKS_MOUNT = Path("/mnt/media/books")
        runner.BOOKS_DB_ROOT = PurePosixPath("/books")

    def tearDown(self) -> None:
        runner.BOOKS_MOUNT = self._mount
        runner.BOOKS_DB_ROOT = self._dbroot

    def test_absolute_db_path_is_rerooted(self) -> None:
        # The real prod case: "/books/..." must land under BOOKS_MOUNT, NOT "/books/...".
        got = runner._resolve_audio_path(
            "/books/audio-custom/Benjamin Schumacher/The Science of Information [1629976067].m4b"
        )
        self.assertEqual(
            got,
            Path("/mnt/media/books/audio-custom/Benjamin Schumacher/"
                 "The Science of Information [1629976067].m4b"),
        )

    def test_relative_path_is_joined(self) -> None:
        # The CONTRACT's nominal relative form also works.
        got = runner._resolve_audio_path("audio-libation/W. Gibson/Neuromancer/01.mp3")
        self.assertEqual(
            got, Path("/mnt/media/books/audio-libation/W. Gibson/Neuromancer/01.mp3")
        )

    def test_traversal_is_rejected(self) -> None:
        for bad in ("/books/../../etc/passwd", "../../etc/passwd", "audio/../../../etc/shadow"):
            with self.subTest(path=bad):
                with self.assertRaisesRegex(ValueError, "escapes BOOKS_MOUNT"):
                    runner._resolve_audio_path(bad)

    def test_empty_string_is_rejected(self) -> None:
        # "" → Path(".") → would resolve to the mount dir itself; reject explicitly.
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            runner._resolve_audio_path("")

    def test_relative_parent_is_rejected(self) -> None:
        # A bare relative ".." escapes BOOKS_MOUNT and must be rejected.
        with self.assertRaisesRegex(ValueError, "escapes BOOKS_MOUNT"):
            runner._resolve_audio_path("..")

    def test_absolute_outside_dbroot_is_rejected(self) -> None:
        with self.assertRaisesRegex(ValueError, "not under"):
            runner._resolve_audio_path("/etc/passwd")

    def test_books_prefix_collision_is_rejected(self) -> None:
        # relative_to is part-based, so BOOKS_DB_ROOT=/books must NOT match
        # /bookshelf/... (a string-prefix collision).
        with self.assertRaisesRegex(ValueError, "not under"):
            runner._resolve_audio_path("/bookshelf/file.m4b")

    def test_dots_in_filename_are_safe(self) -> None:
        # Literal ".." inside a filename (not a path component) is not traversal.
        got = runner._resolve_audio_path("/books/audio/file..name.m4b")
        self.assertEqual(got, Path("/mnt/media/books/audio/file..name.m4b"))


class MapDbPathWindowsTests(unittest.TestCase):
    """_map_db_path on a Windows runner (simulated with PureWindowsPath on any OS).

    Regression: a native Windows runner runs with BOOKS_MOUNT set to a UNC
    share. A native WindowsPath("/books/...") has no drive, so is_absolute() was
    False, the BOOKS_DB_ROOT re-root was skipped, and every job resolved to
    \\\\host\\books\\books\\... -> "Audio file not found".
    """

    MOUNT = PureWindowsPath(r"\\nas\books")
    DB_ROOT = PurePosixPath("/books")

    def _map(self, file_path: str):
        return runner._map_db_path(file_path, self.MOUNT, self.DB_ROOT)

    def test_absolute_posix_db_path_is_rerooted_onto_unc_mount(self) -> None:
        got = self._map(
            "/books/audio-libation/Neil Postman/Amusing Ourselves to Death [B002V5ISZ6]"
            "/Amusing Ourselves to Death [B002V5ISZ6] - 03 - Part I\u2215 Chapter 2.m4b"
        )
        self.assertEqual(
            got,
            PureWindowsPath(
                r"\\nas\books\audio-libation\Neil Postman"
                r"\Amusing Ourselves to Death [B002V5ISZ6]"
                "\\Amusing Ourselves to Death [B002V5ISZ6] - 03 - Part I\u2215 Chapter 2.m4b"
            ),
        )
        # The bug's signature: the DB root must not be duplicated under the mount.
        self.assertNotIn("books\\books", str(got))
        self.assertEqual(got.anchor, "\\\\nas\\books\\")

    def test_colon_inside_filename_is_kept_as_one_component(self) -> None:
        # ":" mid-name is not a drive; the lexical mapping keeps it verbatim
        # (whether SMB can serve it is a share-config question, not ours).
        got = self._map("/books/a/Part I: Chapter 2: Media as Epistemology.m4b")
        self.assertEqual(got.name, "Part I: Chapter 2: Media as Epistemology.m4b")
        self.assertEqual(got.parent, PureWindowsPath(r"\\nas\books\a"))

    def test_relative_path_is_joined(self) -> None:
        got = self._map("audio-libation/W. Gibson/Neuromancer/01.mp3")
        self.assertEqual(
            got, PureWindowsPath(r"\\nas\books\audio-libation\W. Gibson\Neuromancer\01.mp3")
        )

    def test_root_mismatch_is_rejected(self) -> None:
        for bad in ("/etc/passwd", "/bookshelf/file.m4b"):
            with self.subTest(path=bad):
                with self.assertRaisesRegex(ValueError, "not under"):
                    self._map(bad)

    def test_traversal_is_rejected(self) -> None:
        for bad in ("/books/../../etc/passwd", "../x.m4b", "audio/../../../x.m4b", ".."):
            with self.subTest(path=bad):
                with self.assertRaisesRegex(ValueError, "escapes BOOKS_MOUNT"):
                    self._map(bad)

    def test_windows_only_separators_and_drives_are_rejected(self) -> None:
        # Single POSIX components that Windows would split or re-anchor: a
        # backslash traversal, a drive-letter prefix, and a UNC-ish name.
        for bad in ("/books/a\\..\\..\\x.m4b", "/books/C:x.m4b", "/books/a/D:/x.m4b"):
            with self.subTest(path=bad):
                with self.assertRaisesRegex(ValueError, "single plain name"):
                    self._map(bad)

    def test_empty_string_is_rejected(self) -> None:
        with self.assertRaisesRegex(ValueError, "must not be empty"):
            self._map("")

    def test_dot_and_empty_components_are_collapsed(self) -> None:
        # PurePosixPath drops "." and empty parts, so they never reach the
        # component check; dot-leading/trailing names stay single components.
        got = self._map("/books/./a//.hidden/b..m4b")
        self.assertEqual(got, PureWindowsPath(r"\\nas\books\a\.hidden\b..m4b"))

    def test_posix_mount_still_works(self) -> None:
        # Same helper, Linux runner flavour.
        got = runner._map_db_path(
            "/books/a/b.m4b", PurePosixPath("/mnt/media/books"), self.DB_ROOT
        )
        self.assertEqual(got, PurePosixPath("/mnt/media/books/a/b.m4b"))


class BooksPathEncodingTests(unittest.TestCase):
    """BOOKS_PATH_ENCODING=sfm: request names as a Samba share with
    `fruit:encoding = native` (vfs_catia macos_string_replace_map) presents them."""

    MOUNT = PureWindowsPath(r"\\nas\books")
    DB_ROOT = PurePosixPath("/books")
    TITLE = (
        "Amusing Ourselves to Death: Public Discourse in the Age of Show Business"
        " [B002V5ISZ6]"
    )
    FILE = TITLE + " - 03 - Part I: Chapter 2: Media as Epistemology.m4b"

    def _map(self, file_path: str, encoding: str):
        return runner._map_db_path(file_path, self.MOUNT, self.DB_ROOT, encoding)

    def test_real_title_colons_in_dir_and_file_are_encoded(self) -> None:
        got = self._map(f"/books/audio-libation/Neil Postman/{self.TITLE}/{self.FILE}", "sfm")
        self.assertEqual(
            got,
            PureWindowsPath(
                r"\\nas\books\audio-libation\Neil Postman",
                self.TITLE.replace(":", "\uf022"),
                self.FILE.replace(":", "\uf022"),
            ),
        )
        # Only the relative components are encoded; the mount prefix is intact.
        self.assertEqual(got.anchor, "\\\\nas\\books\\")
        self.assertNotIn(":", str(got))

    def test_none_is_passthrough(self) -> None:
        got = self._map(f"/books/a/{self.FILE}", "none")
        self.assertEqual(got.name, self.FILE)

    def test_division_slash_is_untouched(self) -> None:
        # U+2215 is what Libation writes for "/" in titles; it is not in the map.
        got = self._map("/books/a/AC\u2215DC: Live.m4b", "sfm")
        self.assertEqual(got.name, "AC\u2215DC\uf022 Live.m4b")

    def test_full_sfm_table(self) -> None:
        # Samba source3/lib/string_replace.c macos_string_replace_map.
        expected = {
            '"': "\uf020", "*": "\uf021", ":": "\uf022", "<": "\uf023",
            ">": "\uf024", "?": "\uf025", "\\": "\uf026", "|": "\uf027",
            "\x01": "\uf001", "\x1f": "\uf01f",
        }
        for raw, enc in expected.items():
            with self.subTest(char=hex(ord(raw))):
                self.assertEqual(runner._sfm_encode(f"a{raw}b"), f"a{enc}b")
        # Everything outside the map, incl. "/" handling chars, is untouched.
        self.assertEqual(runner._sfm_encode("plain name [1].m4b"), "plain name [1].m4b")

    def test_trailing_dot_and_space_are_not_mapped(self) -> None:
        # Samba's map has no trailing-char rule (unlike Apple's 0xF028/0xF029).
        got = self._map("/books/Vol. 2./Chapter one .m4b ", "sfm")
        self.assertEqual(got.parts[-2:], ("Vol. 2.", "Chapter one .m4b "))

    def test_backslash_is_encoded_not_split_under_sfm(self) -> None:
        # Raw "\\" would be a separator on Windows; encoded it is one plain name.
        got = self._map("/books/a/b\\c.m4b", "sfm")
        self.assertEqual(got.name, "b\uf026c.m4b")

    def test_traversal_still_rejected_under_sfm(self) -> None:
        for bad in ("/books/../x.m4b", "a/../../x.m4b"):
            with self.subTest(path=bad):
                with self.assertRaisesRegex(ValueError, "escapes BOOKS_MOUNT"):
                    self._map(bad, "sfm")

    def test_drive_prefix_is_safe_under_sfm_but_rejected_under_none(self) -> None:
        self.assertEqual(self._map("/books/C:x.m4b", "sfm").name, "C\uf022x.m4b")
        with self.assertRaisesRegex(ValueError, "single plain name"):
            self._map("/books/C:x.m4b", "none")

    def test_parse_env_value(self) -> None:
        self.assertEqual(runner._parse_books_path_encoding(None), "none")
        self.assertEqual(runner._parse_books_path_encoding(""), "none")
        self.assertEqual(runner._parse_books_path_encoding(" SFM "), "sfm")
        for bad in ("catia", "native", "utf8"):
            with self.subTest(value=bad):
                with self.assertRaisesRegex(ValueError, "BOOKS_PATH_ENCODING=.*invalid"):
                    runner._parse_books_path_encoding(bad)


class OffsetTimestampsTests(unittest.TestCase):
    """_offset_timestamps rebases per-window timestamps to absolute file time
    and drops entries outside the window's core (de-duplicating seams)."""

    def test_rebases_to_absolute_time(self) -> None:
        entries = [
            {"word": "hello", "start": 1.0, "end": 1.5},
            {"word": "world", "start": 2.0, "end": 2.4},
        ]
        # Window starts at 600 s; core is the whole clip (keep_end=None).
        got = runner._offset_timestamps(entries, offset=600.0, keep_start=0.0, keep_end=None)
        self.assertEqual(
            got,
            [
                {"word": "hello", "start": 601.0, "end": 601.5},
                {"word": "world", "start": 602.0, "end": 602.4},
            ],
        )

    def test_drops_leading_overlap(self) -> None:
        # Entries starting before keep_start belong to the previous window.
        entries = [
            {"word": "prev", "start": 2.0, "end": 2.5},   # in leading overlap
            {"word": "core", "start": 6.0, "end": 6.3},   # kept
        ]
        got = runner._offset_timestamps(entries, offset=100.0, keep_start=5.0, keep_end=None)
        self.assertEqual(got, [{"word": "core", "start": 106.0, "end": 106.3}])

    def test_drops_trailing_overlap(self) -> None:
        # Entries starting at/after keep_end belong to the NEXT window's core,
        # so the trailing-overlap context audio doesn't duplicate words.
        entries = [
            {"word": "core", "start": 10.0, "end": 10.4},   # kept (< window)
            {"word": "ctx", "start": 605.0, "end": 605.3},  # in trailing overlap
        ]
        got = runner._offset_timestamps(entries, offset=0.0, keep_start=0.0, keep_end=600.0)
        self.assertEqual(got, [{"word": "core", "start": 10.0, "end": 10.4}])

    def test_segment_entries_preserve_text_key(self) -> None:
        # The 'segment' text key must survive the rebase untouched.
        entries = [{"segment": "A sentence.", "start": 3.0, "end": 8.0}]
        got = runner._offset_timestamps(entries, offset=1200.0, keep_start=0.0, keep_end=600.0)
        self.assertEqual(
            got, [{"segment": "A sentence.", "start": 1203.0, "end": 1208.0}]
        )

    def test_empty_input(self) -> None:
        self.assertEqual(
            runner._offset_timestamps([], offset=0.0, keep_start=0.0, keep_end=None), []
        )

    def test_boundary_word_at_keep_end_is_dropped(self) -> None:
        # A word starting exactly at keep_end is owned by the next window (>=).
        entries = [{"word": "edge", "start": 600.0, "end": 600.3}]
        got = runner._offset_timestamps(entries, offset=0.0, keep_start=0.0, keep_end=600.0)
        self.assertEqual(got, [])

    def test_does_not_mutate_input(self) -> None:
        entries = [{"word": "x", "start": 1.0, "end": 1.2}]
        runner._offset_timestamps(entries, offset=50.0, keep_start=0.0, keep_end=None)
        self.assertEqual(entries, [{"word": "x", "start": 1.0, "end": 1.2}])


class AppendMonotonicTests(unittest.TestCase):
    """_append_monotonic enforces strictly-increasing starts across seams."""

    def test_appends_increasing(self) -> None:
        acc: list = []
        runner._append_monotonic(acc, [{"word": "a", "start": 1.0, "end": 1.2}])
        runner._append_monotonic(acc, [{"word": "b", "start": 2.0, "end": 2.2}])
        self.assertEqual([w["word"] for w in acc], ["a", "b"])

    def test_drops_seam_duplicate(self) -> None:
        # Window N ends with a word at 599.9; window N+1 re-emits it at 600.0
        # (jitter) plus the genuine next word. Only forward-progress survives.
        acc = [{"word": "Police.", "start": 599.9, "end": 600.4}]
        incoming = [
            {"word": "Police.", "start": 600.0, "end": 600.5},  # duplicate-ish
            {"word": "That", "start": 601.3, "end": 601.6},     # genuine next
        ]
        runner._append_monotonic(acc, incoming)
        self.assertEqual([w["word"] for w in acc], ["Police.", "That"])

    def test_drops_equal_start(self) -> None:
        acc = [{"word": "x", "start": 5.0, "end": 5.2}]
        runner._append_monotonic(acc, [{"word": "x2", "start": 5.0, "end": 5.3}])
        self.assertEqual(len(acc), 1)

    def test_empty_acc_takes_first(self) -> None:
        acc: list = []
        runner._append_monotonic(acc, [{"word": "first", "start": 0.96, "end": 2.0}])
        self.assertEqual(acc[0]["word"], "first")

    def test_keeps_distinct_close_words(self) -> None:
        # Two genuinely different words 0.1 s apart (under tolerance) must both
        # survive — only same-text near-coincident repeats are dropped.
        acc = [{"word": "the", "start": 10.0, "end": 10.1}]
        runner._append_monotonic(acc, [{"word": "cat", "start": 10.1, "end": 10.3}])
        self.assertEqual([w["word"] for w in acc], ["the", "cat"])

    def test_segment_seam_dedup_by_text(self) -> None:
        acc = [{"segment": "Police.", "start": 599.9, "end": 600.4}]
        runner._append_monotonic(
            acc, [{"segment": "Police.", "start": 600.0, "end": 600.5}]
        )
        self.assertEqual(len(acc), 1)

    def test_result_is_strictly_increasing(self) -> None:
        acc: list = []
        for chunk in (
            [{"word": "a", "start": 0.0, "end": 0.5}, {"word": "b", "start": 1.0, "end": 1.5}],
            [{"word": "b2", "start": 1.0, "end": 1.4}, {"word": "c", "start": 2.0, "end": 2.5}],
        ):
            runner._append_monotonic(acc, chunk)
        starts = [w["start"] for w in acc]
        self.assertEqual(starts, sorted(set(starts)))
        self.assertEqual([w["word"] for w in acc], ["a", "b", "c"])


class StitchedHypothesisTests(unittest.TestCase):
    """_StitchedHypothesis mimics the NeMo Hypothesis shape _build_segments reads."""

    def test_exposes_text_and_timestamp(self) -> None:
        words = [{"word": "hi", "start": 0.0, "end": 0.3}]
        segs = [{"segment": "Hi.", "start": 0.0, "end": 0.5}]
        hyp = runner._StitchedHypothesis("Hi.", words, segs)
        self.assertEqual(hyp.text, "Hi.")
        self.assertEqual(hyp.timestamp["word"], words)
        self.assertEqual(hyp.timestamp["segment"], segs)

    def test_build_segments_consumes_stitched_hypothesis(self) -> None:
        # End-to-end: a stitched hypothesis must flow through _build_segments
        # exactly like a real NeMo hypothesis (no diarization).
        words = [
            {"word": "It", "start": 100.0, "end": 100.2},
            {"word": "was", "start": 100.2, "end": 100.4},
        ]
        segs = [{"segment": "It was", "start": 100.0, "end": 100.4}]
        hyp = runner._StitchedHypothesis("It was", words, segs)
        segments, speaker_count = runner._build_segments(hyp, None, Path("/x.wav"))
        self.assertIsNone(speaker_count)
        self.assertEqual(len(segments), 1)
        self.assertEqual(segments[0]["text"], "It was")
        self.assertEqual(segments[0]["start"], 100.0)
        self.assertEqual(segments[0]["end"], 100.4)
        self.assertEqual(len(segments[0]["words"]), 2)
        self.assertEqual(segments[0]["words"][0]["word"], "It")

    def test_offset_clamps_inverted_end(self) -> None:
        # A drifted entry with end < start must be clamped to zero-duration
        # (end == start), not propagate a backwards word.
        out = runner._offset_timestamps(
            [{"word": "x", "start": 5.0, "end": 4.0}], offset=10.0, keep_start=0.0, keep_end=None
        )
        self.assertEqual(len(out), 1)
        self.assertEqual(out[0]["start"], 15.0)
        self.assertEqual(out[0]["end"], 15.0)  # clamped: end == start


class WordsToSegmentsTests(unittest.TestCase):
    """
    _words_to_segments groups words into sentence-sized segments on silence gaps
    (SEGMENT_GAP_SECONDS) with a hard duration/word cap (SEGMENT_MAX_SECONDS /
    SEGMENT_MAX_WORDS) so granularity is bounded even in gap-less speech.
    """

    def test_empty_words(self) -> None:
        self.assertEqual(runner._words_to_segments([], []), [])

    def test_single_segment_small_gaps(self) -> None:
        # All gaps (~0.1 s) are below SEGMENT_GAP_SECONDS → one segment.
        words = [
            {"word": "the", "start": 0.0, "end": 0.2, "speaker": None},
            {"word": "quick", "start": 0.3, "end": 0.7, "speaker": None},
            {"word": "fox", "start": 0.8, "end": 1.1, "speaker": None},
        ]
        self.assertEqual(len(runner._words_to_segments(words, [None, None, None])), 1)

    def test_splits_on_silence_gap(self) -> None:
        # 1.7 s gap (> SEGMENT_GAP_SECONDS) between "silence" and "then" → split.
        words = [
            {"word": "the", "start": 0.0, "end": 0.2, "speaker": None},
            {"word": "silence", "start": 0.2, "end": 0.8, "speaker": None},
            {"word": "then", "start": 2.5, "end": 2.7, "speaker": None},
        ]
        self.assertEqual(len(runner._words_to_segments(words, [None, None, None])), 2)

    def test_gap_threshold_boundary(self) -> None:
        # A gap just under SEGMENT_GAP_SECONDS does not split; just over does.
        g = runner.SEGMENT_GAP_SECONDS
        below = [
            {"word": "a", "start": 0.0, "end": 1.0, "speaker": None},
            {"word": "b", "start": 1.0 + g - 0.05, "end": 2.0, "speaker": None},
        ]
        above = [
            {"word": "a", "start": 0.0, "end": 1.0, "speaker": None},
            {"word": "b", "start": 1.0 + g + 0.05, "end": 2.0, "speaker": None},
        ]
        self.assertEqual(len(runner._words_to_segments(below, [None, None])), 1)
        self.assertEqual(len(runner._words_to_segments(above, [None, None])), 2)

    def test_splits_on_speaker_change(self) -> None:
        # Same timing (no silence gap) but the speaker changes → split.
        words = [
            {"word": "hi", "start": 0.0, "end": 0.2, "speaker": "SPEAKER_00"},
            {"word": "there", "start": 0.3, "end": 0.6, "speaker": "SPEAKER_01"},
        ]
        self.assertEqual(
            len(runner._words_to_segments(words, ["SPEAKER_00", "SPEAKER_01"])), 2
        )

    def test_duration_cap_splits_gapless_speech(self) -> None:
        # Contiguous words (zero gap) spanning > SEGMENT_MAX_SECONDS still split,
        # and no resulting segment exceeds the cap.
        n = int(runner.SEGMENT_MAX_SECONDS) + 5
        words = [
            {"word": str(i), "start": float(i), "end": float(i + 1), "speaker": None}
            for i in range(n)
        ]
        segs = runner._words_to_segments(words, [None] * n)
        self.assertGreater(len(segs), 1)
        for s in segs:
            self.assertLessEqual(
                s["end"] - s["start"], runner.SEGMENT_MAX_SECONDS + 1.0
            )

    def test_word_cap_splits_dense_speech(self) -> None:
        # Many tiny contiguous words (short total duration) split on the word cap.
        n = runner.SEGMENT_MAX_WORDS + 5
        words = [
            {"word": "x", "start": i * 0.01, "end": (i + 1) * 0.01, "speaker": None}
            for i in range(n)
        ]
        segs = runner._words_to_segments(words, [None] * n)
        self.assertGreater(len(segs), 1)
        for s in segs:
            self.assertLessEqual(len(s["words"]), runner.SEGMENT_MAX_WORDS)

    def test_segment_shape_ids_and_words_preserved(self) -> None:
        words = [
            {"word": "one", "start": 0.0, "end": 0.2, "speaker": None},
            {"word": "two", "start": 0.3, "end": 0.7, "speaker": None},
            {"word": "three", "start": 5.0, "end": 5.4, "speaker": None},  # gap → split
        ]
        segs = runner._words_to_segments(words, [None, None, None])
        self.assertEqual([s["id"] for s in segs], list(range(len(segs))))
        self.assertEqual(segs[0]["text"], "one two")
        self.assertEqual(segs[0]["start"], 0.0)
        self.assertEqual(segs[0]["end"], 0.7)
        self.assertEqual(len(segs[0]["words"]), 2)
        self.assertEqual(segs[-1]["text"], "three")

    def test_build_segments_ignores_nemo_coarse_segment(self) -> None:
        # Even when NeMo supplies a (coarse) whole-window segment entry,
        # _build_segments ignores it and re-segments from words: a gap larger
        # than SEGMENT_GAP_SECONDS splits the run into two.
        words = [
            {"word": "one", "start": 0.0, "end": 0.2},
            {"word": "two", "start": 0.3, "end": 0.7},
            {"word": "three", "start": 3.0, "end": 3.3},  # gap → split
        ]
        coarse = [{"segment": "one two three", "start": 0.0, "end": 3.3}]
        hyp = runner._StitchedHypothesis("one two three", words, coarse)
        segments, _ = runner._build_segments(hyp, None, Path("/x.wav"))
        self.assertEqual(len(segments), 2)


class ResegmentExistingTests(unittest.TestCase):
    """resegment_existing rebuilds fine segments from a transcript's stored words."""

    def _coarse(self) -> list[dict[str, object]]:
        # One ~coarse segment carrying words that span two sentence-gaps.
        words = [
            {"word": "one", "start": 0.0, "end": 0.2, "score": None, "speaker": None},
            {"word": "two", "start": 0.3, "end": 0.7, "score": None, "speaker": None},
            {"word": "three", "start": 3.0, "end": 3.3, "score": None, "speaker": None},
            {"word": "four", "start": 6.0, "end": 6.4, "score": None, "speaker": None},
        ]
        return [{"id": 0, "start": 0.0, "end": 6.4, "text": "one two three four",
                 "speaker": None, "words": words}]

    def test_splits_coarse_segment_into_fine(self) -> None:
        out = runner.resegment_existing(self._coarse())
        # Two >0.6 s gaps → three fine segments.
        self.assertEqual(len(out), 3)
        self.assertEqual(out[0]["text"], "one two")

    def test_idempotent(self) -> None:
        once = runner.resegment_existing(self._coarse())
        twice = runner.resegment_existing(once)
        self.assertEqual(once, twice)

    def test_empty_words_yields_empty(self) -> None:
        # No words → empty result (caller must guard before overwriting).
        self.assertEqual(
            runner.resegment_existing([{"id": 0, "start": 0, "end": 0, "words": []}]),
            [],
        )


class AudioProbeTests(unittest.TestCase):
    """_audio_probe returns a dict; _audio_duration remains callable via wrapper."""

    def _fake_probe_output(self, **overrides: object) -> str:
        """Build a minimal ffprobe JSON blob for a given set of values."""
        defaults = {
            "channels": 2,
            "sample_rate": "44100",
            "codec_name": "aac",
            "format_name": "mov,mp4,m4a,3gp,3g2,mj2",
            "duration": "123.456",
            "size": "1048576",
        }
        defaults.update(overrides)  # type: ignore[arg-type]
        import json as _json
        return _json.dumps({
            "streams": [{
                "channels": defaults["channels"],
                "sample_rate": defaults["sample_rate"],
                "codec_name": defaults["codec_name"],
                "duration": defaults["duration"],
            }],
            "format": {
                "format_name": defaults["format_name"],
                "duration": defaults["duration"],
                "size": defaults["size"],
            },
        })

    def _patch_run(self, output: str):
        """Context manager: patch subprocess.run to return a fake ffprobe result."""
        import unittest.mock as mock
        fake = mock.MagicMock()
        fake.stdout = output
        return mock.patch.object(runner.subprocess, "run", return_value=fake)

    def test_probe_returns_expected_keys(self) -> None:
        with self._patch_run(self._fake_probe_output()):
            result = runner._audio_probe(Path("/fake/file.m4b"))
        self.assertAlmostEqual(result["duration"], 123.456, places=2)
        self.assertEqual(result["channels"], 2)
        self.assertEqual(result["sample_rate"], 44100)
        self.assertEqual(result["codec_name"], "aac")
        self.assertEqual(result["format_name"], "mov,mp4,m4a,3gp,3g2,mj2")
        self.assertEqual(result["size_bytes"], 1048576)

    def test_audio_duration_wrapper(self) -> None:
        # _audio_duration must still return just the float duration.
        with self._patch_run(self._fake_probe_output(duration="300.0")):
            dur = runner._audio_duration(Path("/fake/file.mp3"))
        self.assertAlmostEqual(dur, 300.0, places=1)

    def test_probe_mono_file(self) -> None:
        with self._patch_run(self._fake_probe_output(channels=1)):
            result = runner._audio_probe(Path("/fake/mono.wav"))
        self.assertEqual(result["channels"], 1)

    def test_probe_stereo_file(self) -> None:
        with self._patch_run(self._fake_probe_output(channels=2)):
            result = runner._audio_probe(Path("/fake/stereo.m4b"))
        self.assertEqual(result["channels"], 2)

    def test_probe_sanitizes_control_chars(self) -> None:
        """
        codec_name/format_name come from untrusted ffprobe JSON; control chars
        (newlines/CR/tabs) must be stripped (log/DB injection guard) and the
        probe must NOT fail — it sanitizes and continues.
        """
        evil_codec = "aac\nFAKE LOG LINE\r"
        evil_format = "mp4\t\x00inj"
        with self._patch_run(self._fake_probe_output(
                codec_name=evil_codec, format_name=evil_format)):
            result = runner._audio_probe(Path("/fake/evil.m4b"))
        # No newline/CR/tab/NUL/control chars survive.
        for bad in ("\n", "\r", "\t", "\x00"):
            self.assertNotIn(bad, result["codec_name"])
            self.assertNotIn(bad, result["format_name"])
        # Real content preserved (control chars → spaces, then stripped at edges).
        self.assertTrue(result["codec_name"].startswith("aac"))
        self.assertTrue(result["format_name"].startswith("mp4"))

    def test_probe_truncates_overlong_fields(self) -> None:
        """Overlong codec_name/format_name are truncated to the documented caps."""
        with self._patch_run(self._fake_probe_output(
                codec_name="a" * 200, format_name="b" * 300)):
            result = runner._audio_probe(Path("/fake/long.m4b"))
        self.assertLessEqual(len(result["codec_name"]), 50)
        self.assertLessEqual(len(result["format_name"]), 100)


class MonoDownmixTests(unittest.TestCase):
    """_to_mono_wav calls ffmpeg -ac 1 -ar 16000 and returns a temp WAV path."""

    def test_to_mono_wav_calls_ffmpeg_with_mono_args(self) -> None:
        """_to_mono_wav must invoke ffmpeg with -ac 1 -ar 16000 for any input."""
        import unittest.mock as mock

        with mock.patch.object(runner.subprocess, "run") as mock_run, \
             mock.patch.object(runner.tempfile, "mkstemp",
                               return_value=(99, "/tmp/asr-mono-test.wav")), \
             mock.patch.object(runner.os, "close"):
            runner._to_mono_wav(Path("/fake/stereo.m4b"))

        mock_run.assert_called_once()
        cmd = mock_run.call_args[0][0]
        # Must include -ac 1 and -ar 16000 (force mono + resample).
        self.assertIn("-ac", cmd)
        self.assertEqual(cmd[cmd.index("-ac") + 1], "1")
        self.assertIn("-ar", cmd)
        self.assertEqual(cmd[cmd.index("-ar") + 1], "16000")

    def test_to_mono_wav_returns_path(self) -> None:
        import unittest.mock as mock

        with mock.patch.object(runner.subprocess, "run"), \
             mock.patch.object(runner.tempfile, "mkstemp",
                               return_value=(99, "/tmp/asr-mono-test.wav")), \
             mock.patch.object(runner.os, "close"):
            result = runner._to_mono_wav(Path("/fake/any.m4b"))

        self.assertEqual(result, Path("/tmp/asr-mono-test.wav"))

    def test_to_mono_wav_cleans_up_on_ffmpeg_failure(self) -> None:
        """
        When ffmpeg fails (check=True → CalledProcessError), _to_mono_wav must
        re-raise AND unlink the temp file it created (no leak — the caller's
        finally never runs because no path is returned).
        """
        import subprocess as _sp
        import unittest.mock as mock

        tmp_path = "/tmp/asr-mono-test.wav"
        with mock.patch.object(runner.subprocess, "run",
                               side_effect=_sp.CalledProcessError(1, "ffmpeg")), \
             mock.patch.object(runner.tempfile, "mkstemp",
                               return_value=(99, tmp_path)), \
             mock.patch.object(runner.os, "close"), \
             mock.patch.object(runner.os, "unlink") as mock_unlink:
            with self.assertRaises(_sp.CalledProcessError):
                runner._to_mono_wav(Path("/fake/any.m4b"))

        # The created temp file must be unlinked on failure.
        mock_unlink.assert_called_once_with(tmp_path)

    def test_cut_window_cleans_up_on_ffmpeg_failure(self) -> None:
        """_cut_window has the identical leak guard as _to_mono_wav."""
        import subprocess as _sp
        import unittest.mock as mock

        tmp_path = "/tmp/asr-chunk-0-test.wav"
        with mock.patch.object(runner.subprocess, "run",
                               side_effect=_sp.CalledProcessError(1, "ffmpeg")), \
             mock.patch.object(runner.tempfile, "mkstemp",
                               return_value=(99, tmp_path)), \
             mock.patch.object(runner.os, "close"), \
             mock.patch.object(runner.os, "unlink") as mock_unlink:
            with self.assertRaises(_sp.CalledProcessError):
                runner._cut_window(Path("/fake/any.m4b"), 0.0, 600.0, 0)

        mock_unlink.assert_called_once_with(tmp_path)

    def test_single_pass_invokes_to_mono_wav(self) -> None:
        """
        The single-pass branch of _transcribe_file must call _to_mono_wav so
        NeMo receives a mono WAV regardless of the source file's channel count.

        We patch _audio_probe (returns stereo 2-ch, short 60 s), _to_mono_wav
        (returns a fake temp path), and asr_model.transcribe so we can assert
        the path handed to transcribe is the mono path, not the original.
        """
        import unittest.mock as mock

        fake_probe = {
            "duration": 60.0,
            "channels": 2,
            "sample_rate": 44100,
            "codec_name": "aac",
            "format_name": "m4b",
            "size_bytes": 1000,
        }
        mono_path = Path("/tmp/asr-mono-test.wav")
        # Build a minimal fake hypothesis so _build_segments doesn't crash.
        fake_hyp = runner._StitchedHypothesis(
            "hello world",
            [{"word": "hello", "start": 0.0, "end": 0.4},
             {"word": "world", "start": 0.5, "end": 0.9}],
            [{"segment": "hello world", "start": 0.0, "end": 0.9}],
        )
        mock_model = mock.MagicMock()
        mock_model.transcribe.return_value = [fake_hyp]

        # Patch Path.unlink at the class level so the finally block in
        # _transcribe_file doesn't fail trying to delete a non-existent file.
        # Use a MagicMock (not a no-op lambda) so we can ASSERT the temp file is
        # cleaned up — a removed/broken finally must fail this test.
        with mock.patch.object(runner, "_audio_probe", return_value=fake_probe), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path) as mock_tmw, \
             mock.patch.object(runner.Path, "unlink") as mock_unlink:

            source_path = Path("/fake/stereo.m4b")
            result = runner._transcribe_file(source_path, mock_model, None)

        # _to_mono_wav must have been called with the source audio path (and its
        # duration, which scales the ffmpeg timeout).
        mock_tmw.assert_called_once_with(source_path, audio_seconds=60.0)
        # The mono temp file MUST be cleaned up (finally block in single-pass path).
        mock_unlink.assert_called()
        # The model's transcribe must receive the mono path, not the original.
        transcribed_path = mock_model.transcribe.call_args[0][0][0]
        self.assertEqual(transcribed_path, str(mono_path))
        # Result must include the run_metrics fields.
        self.assertFalse(result["chunked"])
        self.assertEqual(result["n_windows"], 1)
        self.assertIn("transcribe_started_at", result)
        self.assertIn("transcribe_finished_at", result)
        self.assertEqual(result["audio_channels"], 2)

    def test_single_pass_mono_source_still_downmixes(self) -> None:
        """
        _to_mono_wav is called UNCONDITIONALLY on the single-pass path, even for
        an already-mono (channels=1) source — it also resamples to 16 kHz, which
        a 1-channel-but-wrong-rate file still needs. Cleanup must still happen.
        """
        import unittest.mock as mock

        fake_probe = {
            "duration": 30.0,
            "channels": 1,
            "sample_rate": 22050,
            "codec_name": "mp3",
            "format_name": "mp3",
            "size_bytes": 500,
        }
        mono_path = Path("/tmp/asr-mono-test.wav")
        fake_hyp = runner._StitchedHypothesis(
            "hi there",
            [{"word": "hi", "start": 0.0, "end": 0.2},
             {"word": "there", "start": 0.3, "end": 0.6}],
            [{"segment": "hi there", "start": 0.0, "end": 0.6}],
        )
        mock_model = mock.MagicMock()
        mock_model.transcribe.return_value = [fake_hyp]

        with mock.patch.object(runner, "_audio_probe", return_value=fake_probe), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path) as mock_tmw, \
             mock.patch.object(runner.Path, "unlink") as mock_unlink:

            source_path = Path("/fake/mono.mp3")
            result = runner._transcribe_file(source_path, mock_model, None)

        # Even a mono source goes through _to_mono_wav (resample to 16 kHz).
        mock_tmw.assert_called_once_with(source_path, audio_seconds=30.0)
        mock_unlink.assert_called()
        transcribed_path = mock_model.transcribe.call_args[0][0][0]
        self.assertEqual(transcribed_path, str(mono_path))
        self.assertEqual(result["audio_channels"], 1)
        self.assertFalse(result["chunked"])


class RunMetricsTests(unittest.TestCase):
    """_api_metrics: the run_metrics fields sent with complete, best-effort."""

    def _make_result(self, **overrides: object) -> dict:
        base: dict = {
            "transcribe_started_at": None,
            "transcribe_finished_at": None,
            "chunked": False,
            "n_windows": 1,
            "char_count": 42,
            "word_count": 8,
            "segment_count": 2,
            "audio_channels": 2,
            "audio_sample_rate": 44100,
            "audio_codec": "aac",
            "audio_format": "m4b",
            "audio_bytes": 1048576,
            # §2.13 backend descriptor.
            "asr_family": "nemo-parakeet",
            "asr_runtime": "nemo-cuda",
            "caps_applied": {"word_timestamps": True, "context_biasing": False},
            "caps_requested": {"word_timestamps": True},
            "caps_skipped_reason": None,
            "mean_word_confidence": None,
        }
        base.update(overrides)
        return base

    # The runner owns exactly these 21 run_metrics columns (CONTRACT §1.5 /
    # §2.13; job_id is the server's), sent camelCased as the complete body's
    # `metrics` object. A column added/dropped without updating both fails.
    _RUNNER_METRIC_KEYS = (
        "audioBytes", "audioChannels", "audioSampleRate", "audioCodec",
        "audioFormat", "transcribeStartedAt", "transcribeFinishedAt",
        "asrModel", "computeType", "runnerHost", "chunked", "nWindows",
        "charCount", "wordCount", "segmentCount",
        # §2.13 backend descriptor.
        "asrFamily", "asrRuntime", "capsApplied", "capsRequested",
        "capsSkippedReason", "meanWordConfidence",
    )

    def test_metrics_carry_exactly_the_runner_columns(self) -> None:
        metrics = runner._api_metrics(self._make_result())
        self.assertEqual(len(self._RUNNER_METRIC_KEYS), 21)
        self.assertEqual(set(metrics), set(self._RUNNER_METRIC_KEYS))
        self.assertEqual(metrics["audioBytes"], 1048576)
        self.assertEqual(metrics["asrModel"], runner.ASR_MODEL_ID)

    def test_unserializable_metrics_are_dropped_not_raised(self) -> None:
        """A value JSON cannot carry drops the metrics (logged), never raises."""
        with self.assertLogs(runner.log, level="WARNING"):
            self.assertIsNone(runner._api_metrics(self._make_result(audio_codec=object())))


class ASRProviderTests(unittest.TestCase):
    """
    Tests for the ASRProvider seam: factory, NeMoParakeetProvider interface,
    and bias_terms behavior (disabled by default; active when ASR_BIASING_ENABLED=true).

    These tests do NOT require a GPU, NeMo, or torch — heavy imports are
    guarded by the same stub mechanism used throughout this file.
    """

    def setUp(self) -> None:
        # Ensure biasing is disabled for the baseline tests that verify plain-path
        # behavior.  Individual tests that exercise the biasing path set it to True.
        runner.ASR_BIASING_ENABLED = False

    def tearDown(self) -> None:
        runner.ASR_BIASING_ENABLED = False

    def test_make_provider_default_returns_nemo(self) -> None:
        """_make_provider('nemo-parakeet') must return NeMoParakeetProvider."""
        provider = runner._make_provider("nemo-parakeet")
        self.assertIsInstance(provider, runner.NeMoParakeetProvider)

    def test_make_provider_unknown_raises(self) -> None:
        """_make_provider with an unknown/empty/None backend must raise ValueError."""
        for bad in ("unknown-backend", "", None):
            with self.assertRaises(ValueError):
                runner._make_provider(bad)  # type: ignore[arg-type]

    def test_make_provider_env_default(self) -> None:
        """ASR_BACKEND module-level var defaults to 'nemo-parakeet'."""
        self.assertEqual(runner.ASR_BACKEND, "nemo-parakeet")

    def test_nemo_provider_capabilities_biasing_disabled(self) -> None:
        """capabilities() must be exactly {'word_timestamps'} when biasing is off."""
        runner.ASR_BIASING_ENABLED = False
        provider = runner.NeMoParakeetProvider()
        self.assertEqual(provider.capabilities(), {"word_timestamps"})
        self.assertNotIn("biasing", provider.capabilities())

    def test_nemo_provider_capabilities_biasing_enabled(self) -> None:
        """capabilities() must include 'biasing' when ASR_BIASING_ENABLED=true."""
        runner.ASR_BIASING_ENABLED = True
        provider = runner.NeMoParakeetProvider()
        caps = provider.capabilities()
        self.assertIn("word_timestamps", caps)
        self.assertIn("biasing", caps)

    def test_nemo_provider_transcribe_before_load_raises(self) -> None:
        """Calling transcribe() before load() must raise RuntimeError."""
        provider = runner.NeMoParakeetProvider()
        with self.assertRaises(RuntimeError):
            provider.transcribe(Path("/fake/file.m4b"))

    def test_nemo_provider_transcribe_accepts_bias_terms_none(self) -> None:
        """
        transcribe() must accept bias_terms=None without error.

        We use the same mock pattern as test_single_pass_invokes_to_mono_wav:
        patch _audio_probe, _to_mono_wav, and asr_model.transcribe so the call
        completes without real I/O or GPU access.
        """
        import unittest.mock as mock

        fake_probe = {
            "duration": 60.0,
            "channels": 1,
            "sample_rate": 16000,
            "codec_name": "pcm_s16le",
            "format_name": "wav",
            "size_bytes": 1920000,
        }
        mono_path = Path("/tmp/asr-mono-test.wav")
        fake_hyp = runner._StitchedHypothesis(
            "hello",
            [{"word": "hello", "start": 0.0, "end": 0.4}],
            [{"segment": "hello", "start": 0.0, "end": 0.4}],
        )
        mock_model = mock.MagicMock()
        mock_model.transcribe.return_value = [fake_hyp]

        provider = runner.NeMoParakeetProvider()
        provider._asr_model = mock_model
        provider._diarize_model = None

        with mock.patch.object(runner, "_audio_probe", return_value=fake_probe), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"):
            # bias_terms=None — must not raise
            result = provider.transcribe(Path("/fake/file.wav"), bias_terms=None)

        # Deeper CONTRACT-field checks (not just language) so a real divergence
        # in the transcribe path under bias_terms would actually be caught.
        for field in ("language", "duration_seconds", "speaker_count",
                      "segments", "raw_text"):
            self.assertIn(field, result)
        self.assertEqual(result["language"], "en")
        self.assertEqual(result["raw_text"], "hello")
        self.assertTrue(result["segments"], "segments must be non-empty")
        # Verify segment structure, not just non-emptiness (CONTRACT §1.2.1).
        seg0 = result["segments"][0]
        for key in ("text", "start", "end"):
            self.assertIn(key, seg0)

    def test_nemo_provider_transcribe_bias_terms_ignored_when_disabled(self) -> None:
        """
        With ASR_BIASING_ENABLED=false (default), bias_terms is ignored:
        biased, empty, and plain calls must produce identical CONTRACT fields,
        and no boosting config must be applied (_apply_boosting_config not called).
        """
        import unittest.mock as mock

        runner.ASR_BIASING_ENABLED = False

        fake_probe = {
            "duration": 30.0,
            "channels": 1,
            "sample_rate": 16000,
            "codec_name": "pcm_s16le",
            "format_name": "wav",
            "size_bytes": 960000,
        }
        mono_path = Path("/tmp/asr-mono-test.wav")
        fake_hyp = runner._StitchedHypothesis(
            "world",
            [{"word": "world", "start": 0.0, "end": 0.3}],
            [{"segment": "world", "start": 0.0, "end": 0.3}],
        )
        mock_model = mock.MagicMock()
        mock_model.transcribe.return_value = [fake_hyp]

        provider = runner.NeMoParakeetProvider()
        provider._asr_model = mock_model
        provider._diarize_model = None

        with mock.patch.object(runner, "_audio_probe", return_value=fake_probe), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config") as mock_apply:

            result_biased = provider.transcribe(
                Path("/fake/file.wav"), bias_terms=["Parakeet", "NeMo"]
            )
            mock_model.reset_mock()
            mock_model.transcribe.return_value = [fake_hyp]

            result_empty = provider.transcribe(
                Path("/fake/file.wav"), bias_terms=[]
            )
            mock_model.reset_mock()
            mock_model.transcribe.return_value = [fake_hyp]

            result_plain = provider.transcribe(Path("/fake/file.wav"))

        # Boosting must NOT have been applied when disabled.
        mock_apply.assert_not_called()

        # All three forms must yield identical core CONTRACT fields.
        for r in (result_biased, result_empty):
            self.assertEqual(r["language"], result_plain["language"])
            self.assertEqual(r["raw_text"], result_plain["raw_text"])
            self.assertEqual(r["segments"], result_plain["segments"])
            self.assertEqual(r["speaker_count"], result_plain["speaker_count"])
            self.assertEqual(r["duration_seconds"], result_plain["duration_seconds"])

    def test_asr_provider_is_abstract(self) -> None:
        """ASRProvider cannot be instantiated directly (it is an ABC)."""
        with self.assertRaises(TypeError):
            runner.ASRProvider()  # type: ignore[abstract]


class BiasTermsTests(unittest.TestCase):
    """
    Tests for _fetch_bias_terms: the claim response's book_metadata.bias_terms,
    stashed on the handle by _claim_job (ApiClaimTests covers the stashing).
    """

    @staticmethod
    def _conn(file_path: str, bias_terms_value: object) -> StubConn:
        conn = StubConn()
        conn.claim_bias_terms[file_path] = bias_terms_value
        return conn

    def test_returns_terms_for_known_book(self) -> None:
        """A populated bias_terms list is returned stripped and non-empty."""
        path = "/books/Tolkien/LOTR/01.m4b"
        conn = self._conn(path, ["Mithrandir", "Valinor", "Numenor"])
        self.assertEqual(runner._fetch_bias_terms(conn, path), ["Mithrandir", "Valinor", "Numenor"])
        self.assertEqual(conn.calls, [])  # no request: the claim carried them

    def test_returns_none_when_the_claim_carried_none(self) -> None:
        """No terms for this file (no row, or another job's claim) → None."""
        conn = self._conn("/books/Other/Book.m4b", ["x"])
        self.assertIsNone(runner._fetch_bias_terms(conn, "/books/Unknown/Book.m4b"))

    def test_returns_none_for_null_or_non_list(self) -> None:
        for value in (None, "Mithrandir", {"a": 1}):
            with self.subTest(value=value):
                path = "/books/Author/Title.m4b"
                self.assertIsNone(runner._fetch_bias_terms(self._conn(path, value), path))

    def test_returns_none_for_empty_list(self) -> None:
        """An empty bias_terms array must return None (nothing to boost)."""
        path = "/books/Author/Title.m4b"
        self.assertIsNone(runner._fetch_bias_terms(self._conn(path, []), path))

    def test_strips_whitespace_terms(self) -> None:
        """Whitespace-only and non-string entries are filtered out; spaces stripped."""
        path = "/books/Tolkien/Silmarillion.m4b"
        conn = self._conn(path, ["  Elrond  ", "  ", "", 7, "Rivendell"])
        self.assertEqual(runner._fetch_bias_terms(conn, path), ["Elrond", "Rivendell"])

    def test_all_whitespace_returns_none(self) -> None:
        """If all terms are whitespace after stripping, return None."""
        path = "/books/Any/Book.m4b"
        self.assertIsNone(runner._fetch_bias_terms(self._conn(path, ["   ", "  "]), path))


class LexiconTermsTests(unittest.TestCase):
    """
    The claim's lexicon (CONTRACT §2.21 "ASR terms"): _fetch_lexicon reads it,
    _job_bias prefers it to the bias_terms, _applied_lexicon_id reports it only
    when boosting ran, and _boosting_words splits it for NeMo.
    """

    PATH = "/books/Herbert/Dune/01.m4b"

    def _conn(self, lexicon: object, bias_terms: object = None) -> StubConn:
        conn = StubConn()
        conn.claim_lexicons[self.PATH] = lexicon
        conn.claim_bias_terms[self.PATH] = bias_terms
        return conn

    def test_fetch_lexicon(self) -> None:
        conn = self._conn({"id": 12, "asrTerms": ["  Muad'Dib ", "", 7, "Usul"]})
        self.assertEqual(runner._fetch_lexicon(conn, self.PATH), (12, ["Muad'Dib", "Usul"]))
        self.assertEqual(conn.calls, [])  # the claim carried it

    def test_fetch_lexicon_none_or_malformed(self) -> None:
        for value in (None, [], "x", {"id": "12", "asrTerms": ["a"]}, {"id": True, "asrTerms": ["a"]},
                      {"id": 12}, {"id": 12, "asrTerms": "a"}, {"id": 12, "asrTerms": [" ", ""]}):
            with self.subTest(value=value):
                self.assertIsNone(runner._fetch_lexicon(self._conn(value), self.PATH))
        self.assertIsNone(runner._fetch_lexicon(StubConn(), self.PATH), "an older server sends no lexicon")

    def test_job_bias_prefers_the_lexicon(self) -> None:
        conn = self._conn({"id": 12, "asrTerms": ["Kwisatz Haderach"]}, ["Herbert"])
        self.assertEqual(runner._job_bias(conn, self.PATH),
                         (["Kwisatz Haderach"], 12, runner.BIAS_SOURCE_LEXICON))
        conn = self._conn(None, ["Herbert"])
        self.assertEqual(runner._job_bias(conn, self.PATH), (["Herbert"], None, runner.BIAS_SOURCE_BIAS_TERMS))
        conn = self._conn({"id": 12, "asrTerms": []}, ["Herbert"])
        self.assertEqual(runner._job_bias(conn, self.PATH), (["Herbert"], None, runner.BIAS_SOURCE_BIAS_TERMS),
                         "a lexicon with no usable term falls back to the bias_terms")
        self.assertEqual(runner._job_bias(self._conn(None, None), self.PATH), (None, None, None))

    def test_applied_lexicon_id_only_when_boosting_ran(self) -> None:
        ran = {"caps_applied": {"context_biasing": True}}
        self.assertEqual(runner._applied_lexicon_id(ran, 12), 12)
        self.assertIsNone(runner._applied_lexicon_id(ran, None))
        for result in ({"caps_applied": {"context_biasing": False}}, {"caps_applied": None}, {}):
            with self.subTest(result=result):
                self.assertIsNone(runner._applied_lexicon_id(result, 12))

    def test_boosting_words_split_and_dedupe(self) -> None:
        self.assertEqual(
            runner._boosting_words(["Kwisatz  Haderach", "Muad'Dib", "muad'dib", "Paul Muad'Dib", "E. R. Eddison"]),
            ["Kwisatz", "Haderach", "Muad'Dib", "Paul", "E.", "R.", "Eddison"],
        )
        self.assertEqual(runner._boosting_words([]), [])


class BiasConfigTests(unittest.TestCase):
    """
    Tests for NeMoParakeetProvider.transcribe() with ASR_BIASING_ENABLED=true:
    verify _apply_boosting_config is called with a key_phrases file containing the
    terms, change_decoding_strategy is called, word timestamps are preserved, and
    the config is cleared afterward (even on error).

    NeMo/torch are NOT imported — the model is a MagicMock and _apply_boosting_config
    / _clear_boosting_config are patched so the test runs anywhere.
    """

    def setUp(self) -> None:
        runner.ASR_BIASING_ENABLED = True
        runner.ASR_BIASING_ALPHA = 2.5

    def tearDown(self) -> None:
        runner.ASR_BIASING_ENABLED = False
        runner.ASR_BIASING_ALPHA = 2.5

    def _make_provider_with_mock_model(self, fake_hyp: object) -> tuple[
        "runner.NeMoParakeetProvider", object
    ]:
        import unittest.mock as mock

        mock_model = mock.MagicMock()
        mock_model.transcribe.return_value = [fake_hyp]
        provider = runner.NeMoParakeetProvider()
        provider._asr_model = mock_model
        provider._diarize_model = None
        return provider, mock_model

    def _fake_probe(self, duration: float = 60.0) -> dict:
        return {
            "duration": duration,
            "channels": 1,
            "sample_rate": 16000,
            "codec_name": "pcm_s16le",
            "format_name": "wav",
            "size_bytes": 960000,
        }

    def _fake_hyp(self) -> object:
        return runner._StitchedHypothesis(
            "Mithrandir Valinor",
            [
                {"word": "Mithrandir", "start": 0.0, "end": 0.5},
                {"word": "Valinor", "start": 0.6, "end": 1.0},
            ],
            [{"segment": "Mithrandir Valinor", "start": 0.0, "end": 1.0}],
        )

    def test_boosting_config_applied_with_correct_terms(self) -> None:
        """
        With biasing enabled and non-empty bias_terms, _apply_boosting_config must
        be called with a path to a key_phrases file that contains the terms
        (one per line), and change_decoding_strategy must have been called on the
        model (indirectly via _apply_boosting_config).
        """
        import unittest.mock as mock
        import os as _os

        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())
        mono_path = Path("/tmp/asr-mono-test.wav")
        terms = ["Mithrandir", "Valinor", "Numenor"]

        written_content: list[str] = []

        def capture_apply(model: object, phrases_path: str, alpha: float) -> None:
            with open(phrases_path) as f:
                written_content.append(f.read())

        with mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config",
                               side_effect=capture_apply) as mock_apply, \
             mock.patch.object(runner, "_clear_boosting_config") as mock_clear:

            result = provider.transcribe(Path("/fake/file.wav"), bias_terms=terms)

        # _apply_boosting_config must have been called exactly once.
        mock_apply.assert_called_once()
        _model_arg, phrases_path_arg, alpha_arg = mock_apply.call_args[0]
        self.assertEqual(alpha_arg, 2.5)

        # The key_phrases file must contain one term per line.
        self.assertEqual(len(written_content), 1)
        file_lines = [ln for ln in written_content[0].splitlines() if ln]
        self.assertEqual(file_lines, terms)

        # A lexicon's multi-word terms reach the boosting tree as single words,
        # deduplicated ignoring case (_boosting_words); bias_terms, or terms of
        # no stated source, go in whole, as they always did. The source is the
        # argument, not the module's _active_job: a job context that says
        # otherwise changes nothing.
        phrases = ["Kwisatz Haderach", "kwisatz", "Usul"]
        stray = runner._JobContext("j", "/b/x.m4b", bias_terms=phrases)
        for source, want in (
            (runner.BIAS_SOURCE_LEXICON, ["Kwisatz", "Haderach", "Usul"]),
            (runner.BIAS_SOURCE_BIAS_TERMS, phrases),
            (None, phrases),
        ):
            for ctx in (None, stray):
                written_content.clear()
                with mock.patch.object(runner, "_active_job", ctx), \
                     mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
                     mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
                     mock.patch.object(runner.Path, "unlink"), \
                     mock.patch.object(runner, "_apply_boosting_config", side_effect=capture_apply), \
                     mock.patch.object(runner, "_clear_boosting_config"):
                    if source is None:
                        provider.transcribe(Path("/fake/file.wav"), bias_terms=phrases)
                    else:
                        provider.transcribe(Path("/fake/file.wav"), bias_terms=phrases, bias_source=source)
                self.assertEqual([ln for ln in written_content[0].splitlines() if ln], want, (source, ctx))

        # Boosting config must always be cleared afterward.
        mock_clear.assert_called_once()

        # Word timestamps must survive biasing (CONTRACT §1.2.1).
        self.assertEqual(result["raw_text"], "Mithrandir Valinor")
        segs = result["segments"]
        self.assertGreater(len(segs), 0)
        words = segs[0]["words"]
        self.assertGreater(len(words), 0)
        self.assertEqual(words[0]["word"], "Mithrandir")
        self.assertIsNotNone(words[0]["start"])
        self.assertIsNotNone(words[0]["end"])

    def test_boosting_config_cleared_after_transcription_error(self) -> None:
        """
        If _transcribe_file raises, _clear_boosting_config must still be called
        (finally block) so the next un-biased job does not inherit stale config.
        The original transcription error must propagate to the caller.
        """
        import unittest.mock as mock

        provider, mock_model = self._make_provider_with_mock_model(None)
        # Make _transcribe_file raise inside the provider.
        with mock.patch.object(runner, "_audio_probe",
                               side_effect=RuntimeError("probe failed")), \
             mock.patch.object(runner, "_apply_boosting_config") as mock_apply, \
             mock.patch.object(runner, "_clear_boosting_config") as mock_clear:

            with self.assertRaises(RuntimeError, msg="transcription error must propagate"):
                provider.transcribe(Path("/fake/file.wav"),
                                    bias_terms=["Mithrandir"])

        mock_apply.assert_called_once()
        mock_clear.assert_called_once()

    def test_clear_config_raises_on_failure(self) -> None:
        """
        _clear_boosting_config must re-raise exceptions rather than swallowing them.
        Swallowing would silently leave the model in a stale biased state and corrupt
        subsequent un-biased jobs.
        """
        import unittest.mock as mock

        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())
        mono_path = Path("/tmp/asr-mono-test.wav")

        with mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config"), \
             mock.patch.object(runner, "_clear_boosting_config",
                               side_effect=RuntimeError("clear failed")):

            # The re-raised error from _clear_boosting_config must propagate.
            with self.assertRaises(RuntimeError, msg="clear error must propagate"):
                provider.transcribe(Path("/fake/file.wav"),
                                    bias_terms=["Mithrandir"])

    def test_empty_bias_terms_skips_boosting(self) -> None:
        """
        An empty bias_terms list must NOT apply boosting even when biasing is
        enabled (nothing to write to the key_phrases file).
        """
        import unittest.mock as mock

        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())
        mono_path = Path("/tmp/asr-mono-test.wav")

        with mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config") as mock_apply:

            provider.transcribe(Path("/fake/file.wav"), bias_terms=[])

        mock_apply.assert_not_called()

    def test_none_bias_terms_skips_boosting(self) -> None:
        """bias_terms=None must skip boosting even when biasing is enabled."""
        import unittest.mock as mock

        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())
        mono_path = Path("/tmp/asr-mono-test.wav")

        with mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config") as mock_apply:

            provider.transcribe(Path("/fake/file.wav"), bias_terms=None)

        mock_apply.assert_not_called()

    def test_boosting_applied_on_chunked_path(self) -> None:
        """
        The chunked transcription path picks up boosting because _apply_boosting_config
        mutates the model before _transcribe_file is called — both single-pass and
        chunked paths call asr_model.transcribe() and see the same model config.

        We simulate the chunked path by setting duration > CHUNK_THRESHOLD_SECONDS.
        _transcribe_chunked is patched to return a stitched hypothesis so we do
        not need a real ffmpeg or GPU.
        """
        import unittest.mock as mock

        # duration > CHUNK_THRESHOLD_SECONDS to trigger chunked path
        long_duration = runner.CHUNK_THRESHOLD_SECONDS + 10.0
        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())

        fake_probe = self._fake_probe(duration=long_duration)
        chunked_hyp = self._fake_hyp()

        with mock.patch.object(runner, "_audio_probe", return_value=fake_probe), \
             mock.patch.object(runner, "_transcribe_chunked",
                               return_value=([chunked_hyp], 2)) as mock_chunked, \
             mock.patch.object(runner, "_apply_boosting_config") as mock_apply, \
             mock.patch.object(runner, "_clear_boosting_config") as mock_clear:

            result = provider.transcribe(
                Path("/fake/long.wav"), bias_terms=["Mithrandir"]
            )

        # Boosting must be applied (before _transcribe_file calls _transcribe_chunked).
        mock_apply.assert_called_once()
        # Chunked path must have been taken.
        mock_chunked.assert_called_once()
        # Config cleared afterward.
        mock_clear.assert_called_once()
        # Word timestamps survive.
        self.assertEqual(result["raw_text"], "Mithrandir Valinor")

    def test_key_phrases_tempfile_has_restrictive_permissions(self) -> None:
        """
        os.chmod must be called with 0o600 on the key_phrases temp file immediately
        after mkstemp — before any data is written — regardless of process umask.
        Bias terms are domain metadata; defense-in-depth keeps them owner-only.
        """
        import unittest.mock as mock

        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())
        mono_path = Path("/tmp/asr-mono-test.wav")
        created_path: list[str] = []
        chmod_calls: list[tuple] = []

        real_mkstemp = runner.tempfile.mkstemp

        def capturing_mkstemp(**kwargs: object) -> tuple[int, str]:
            fd, path = real_mkstemp(**kwargs)
            created_path.append(path)
            return fd, path

        real_chmod = runner.os.chmod

        def capturing_chmod(path: str, mode: int) -> None:
            chmod_calls.append((path, mode))
            real_chmod(path, mode)

        with mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config"), \
             mock.patch.object(runner, "_clear_boosting_config"), \
             mock.patch.object(runner.tempfile, "mkstemp",
                               side_effect=capturing_mkstemp), \
             mock.patch.object(runner.os, "chmod", side_effect=capturing_chmod):

            provider.transcribe(Path("/fake/file.wav"), bias_terms=["term"])

        bias_files = [p for p in created_path if "asr-bias-" in p]
        self.assertGreater(len(bias_files), 0)
        # chmod(path, 0o600) must have been called for each bias tempfile.
        for path in bias_files:
            matching = [(p, m) for p, m in chmod_calls if p == path]
            self.assertEqual(len(matching), 1, f"expected one chmod call for {path}")
            self.assertEqual(matching[0][1], 0o600,
                             f"expected 0o600 but got {oct(matching[0][1])}")

    def test_key_phrases_tempfile_deleted_after_transcription(self) -> None:
        """
        The key_phrases temp file must be deleted after transcription — whether
        it succeeded or not — to avoid /tmp leaks.
        """
        import unittest.mock as mock

        provider, mock_model = self._make_provider_with_mock_model(self._fake_hyp())
        mono_path = Path("/tmp/asr-mono-test.wav")
        created_files: list[str] = []

        real_mkstemp = runner.tempfile.mkstemp

        def capturing_mkstemp(**kwargs: object) -> tuple[int, str]:
            fd, path = real_mkstemp(**kwargs)
            created_files.append(path)
            return fd, path

        with mock.patch.object(runner, "_audio_probe", return_value=self._fake_probe()), \
             mock.patch.object(runner, "_to_mono_wav", return_value=mono_path), \
             mock.patch.object(runner.Path, "unlink"), \
             mock.patch.object(runner, "_apply_boosting_config"), \
             mock.patch.object(runner, "_clear_boosting_config"), \
             mock.patch.object(runner.tempfile, "mkstemp",
                               side_effect=capturing_mkstemp):

            provider.transcribe(Path("/fake/file.wav"), bias_terms=["term"])

        # Every temp file created by the biasing path must be gone.
        bias_files = [p for p in created_files if "asr-bias-" in p]
        self.assertGreater(len(bias_files), 0, "expected at least one bias tempfile")
        for path in bias_files:
            self.assertFalse(
                Path(path).exists(),
                f"temp key_phrases file leaked: {path}",
            )


class CapabilityDescriptorTests(unittest.TestCase):
    """
    CONTRACT §2.13 backend descriptor: _build_capability_descriptor,
    _mean_word_confidence, ASR_CAPABILITIES parsing, and the env-derived
    family/runtime defaults — derived from the runner's ACTUAL code behavior.
    """

    def setUp(self) -> None:
        self._orig_diarize = runner.ASR_DIARIZE
        self._orig_biasing = runner.ASR_BIASING_ENABLED

    def tearDown(self) -> None:
        runner.ASR_DIARIZE = self._orig_diarize
        runner.ASR_BIASING_ENABLED = self._orig_biasing

    # -- _mean_word_confidence ------------------------------------------------

    def test_mean_word_confidence_none_when_no_scores(self) -> None:
        """Parakeet-TDT emits score=None for every word → mean is None (NULL)."""
        segments = [
            {"words": [{"word": "a", "score": None}, {"word": "b", "score": None}]},
            {"words": [{"word": "c", "score": None}]},
        ]
        self.assertIsNone(runner._mean_word_confidence(segments))

    def test_mean_word_confidence_none_when_no_words(self) -> None:
        self.assertIsNone(runner._mean_word_confidence([{"words": []}]))
        self.assertIsNone(runner._mean_word_confidence([]))

    def test_mean_word_confidence_averages_present_scores(self) -> None:
        """Generic averaging works for a (hypothetical) scoring backend."""
        segments = [
            {"words": [{"word": "a", "score": 0.8}, {"word": "b", "score": 0.6}]},
            {"words": [{"word": "c", "score": 1.0}]},
        ]
        self.assertAlmostEqual(runner._mean_word_confidence(segments), 0.8)

    def test_mean_word_confidence_skips_missing_scores(self) -> None:
        """Words without a numeric score are ignored, not treated as 0."""
        segments = [
            {"words": [{"word": "a", "score": 0.5}, {"word": "b", "score": None}]},
        ]
        self.assertAlmostEqual(runner._mean_word_confidence(segments), 0.5)

    # -- _build_capability_descriptor -----------------------------------------

    def _segments_with_words(self, speaker: object = None) -> list:
        return [
            {
                "words": [
                    {"word": "hi", "start": 0.0, "end": 0.2, "score": None,
                     "speaker": speaker},
                ],
            }
        ]

    def test_descriptor_plain_run_no_bias_no_diarize(self) -> None:
        """Baseline single-narrator run: only word_timestamps applied/requested."""
        runner.ASR_DIARIZE = False
        d = runner._build_capability_descriptor(
            self._segments_with_words(),
            speaker_count=None,
            requested_biasing=False,
            applied_biasing=False,
            requested_diarization=False,
        )
        self.assertEqual(d["asr_family"], runner.ASR_FAMILY)
        self.assertEqual(d["asr_runtime"], runner.ASR_RUNTIME)
        self.assertEqual(
            d["caps_applied"],
            {
                "word_timestamps": True,
                "context_biasing": False,
                "diarization": False,
                "confidence_scores": False,
                "language_detection": False,
            },
        )
        # Only word_timestamps is requested on a plain job.
        self.assertEqual(d["caps_requested"], {"word_timestamps": True})
        # No requested cap was skipped → NULL (column omitted).
        self.assertIsNone(d["caps_skipped_reason"])
        # Parakeet-TDT emits no scores → NULL.
        self.assertIsNone(d["mean_word_confidence"])

    def test_descriptor_biasing_applied(self) -> None:
        """Bias terms present AND boosting applied → context_biasing applied+requested."""
        d = runner._build_capability_descriptor(
            self._segments_with_words(),
            speaker_count=None,
            requested_biasing=True,
            applied_biasing=True,
            requested_diarization=False,
        )
        self.assertTrue(d["caps_applied"]["context_biasing"])
        self.assertTrue(d["caps_requested"]["context_biasing"])
        # Applied → no skip reason.
        self.assertIsNone(d["caps_skipped_reason"])

    def test_descriptor_biasing_requested_but_declined(self) -> None:
        """
        The honest-degradation case (§2.13): the book had bias_terms but boosting
        was NOT applied (ASR_BIASING_ENABLED off). context_biasing must be
        applied=false, requested=true, with a skip reason.
        """
        runner.ASR_BIASING_ENABLED = False
        d = runner._build_capability_descriptor(
            self._segments_with_words(),
            speaker_count=None,
            requested_biasing=True,
            applied_biasing=False,
            requested_diarization=False,
        )
        self.assertFalse(d["caps_applied"]["context_biasing"])
        self.assertTrue(d["caps_requested"]["context_biasing"])
        self.assertIn("context_biasing", d["caps_skipped_reason"])
        self.assertIn("bias terms", d["caps_skipped_reason"]["context_biasing"])

        # The reason names the terms' source, passed in: the book's lexicon.
        runner.ASR_BIASING_ENABLED = True
        d = runner._build_capability_descriptor(
            self._segments_with_words(), speaker_count=None,
            requested_biasing=True, applied_biasing=False, requested_diarization=False,
            bias_source=runner.BIAS_SOURCE_LEXICON,
        )
        self.assertEqual(d["caps_skipped_reason"]["context_biasing"], "lexicon terms could not be applied this run")

    def test_descriptor_diarization_applied(self) -> None:
        """ASR_DIARIZE on AND speakers assigned → diarization applied+requested."""
        d = runner._build_capability_descriptor(
            self._segments_with_words(speaker="SPEAKER_00"),
            speaker_count=2,
            requested_biasing=False,
            applied_biasing=False,
            requested_diarization=True,
        )
        self.assertTrue(d["caps_applied"]["diarization"])
        self.assertTrue(d["caps_requested"]["diarization"])
        self.assertIsNone(d["caps_skipped_reason"])

    def test_descriptor_diarization_requested_but_no_speakers(self) -> None:
        """ASR_DIARIZE on but speaker_count is None → declined with a reason."""
        d = runner._build_capability_descriptor(
            self._segments_with_words(),
            speaker_count=None,
            requested_biasing=False,
            applied_biasing=False,
            requested_diarization=True,
        )
        self.assertFalse(d["caps_applied"]["diarization"])
        self.assertTrue(d["caps_requested"]["diarization"])
        self.assertIn("diarization", d["caps_skipped_reason"])

    def test_descriptor_word_timestamps_false_when_no_words(self) -> None:
        """If no segment carries words, word_timestamps applied=false (honest)."""
        d = runner._build_capability_descriptor(
            [{"words": []}],
            speaker_count=None,
            requested_biasing=False,
            applied_biasing=False,
            requested_diarization=False,
        )
        self.assertFalse(d["caps_applied"]["word_timestamps"])

    def test_descriptor_caps_are_closed_enum_keys(self) -> None:
        """caps_applied keys must be a subset of the §2.13 closed enum."""
        d = runner._build_capability_descriptor(
            self._segments_with_words(),
            speaker_count=None,
            requested_biasing=True,
            applied_biasing=False,
            requested_diarization=True,
        )
        for key in d["caps_applied"]:
            self.assertIn(key, runner._CAPABILITY_KEYS)
        for key in d["caps_requested"]:
            self.assertIn(key, runner._CAPABILITY_KEYS)
        for key in d["caps_skipped_reason"]:
            self.assertIn(key, runner._CAPABILITY_KEYS)

    # -- ASR_CAPABILITIES parsing ---------------------------------------------

    def test_parse_capabilities_none_when_unset(self) -> None:
        self.assertIsNone(runner._parse_advertised_capabilities(None))
        self.assertIsNone(runner._parse_advertised_capabilities(""))
        self.assertIsNone(runner._parse_advertised_capabilities("   "))

    def test_parse_capabilities_valid_json(self) -> None:
        out = runner._parse_advertised_capabilities(
            '{"word_timestamps": true, "context_biasing": false}'
        )
        self.assertEqual(out, {"word_timestamps": True, "context_biasing": False})

    def test_parse_capabilities_drops_unknown_keys(self) -> None:
        """Unknown enum keys are ignored (forward-compat), known keys kept."""
        out = runner._parse_advertised_capabilities(
            '{"word_timestamps": true, "telepathy": true}'
        )
        self.assertEqual(out, {"word_timestamps": True})

    def test_parse_capabilities_malformed_returns_none(self) -> None:
        """Malformed/non-object JSON is advisory-only: warn and return None."""
        self.assertIsNone(runner._parse_advertised_capabilities("not json"))
        self.assertIsNone(runner._parse_advertised_capabilities("[1, 2, 3]"))
        self.assertIsNone(runner._parse_advertised_capabilities('"a string"'))

    # -- env-derived family/runtime defaults ----------------------------------

    def test_family_runtime_defaults(self) -> None:
        """Defaults describe this concrete runner: nemo-parakeet on nemo-cuda."""
        self.assertEqual(runner.ASR_FAMILY, "nemo-parakeet")
        self.assertEqual(runner.ASR_RUNTIME, "nemo-cuda")

    # -- end-to-end through _transcribe_file ----------------------------------

    def test_transcribe_file_emits_descriptor(self) -> None:
        """
        _transcribe_file's result dict must carry the §2.13 descriptor keys, with
        word_timestamps applied (Parakeet-TDT native), confidence_scores/
        language_detection always false, and mean_word_confidence None.
        """
        import unittest.mock as mock

        runner.ASR_DIARIZE = False
        fake_probe = {
            "duration": 30.0, "channels": 1, "sample_rate": 16000,
            "codec_name": "pcm_s16le", "format_name": "wav", "size_bytes": 100,
        }
        fake_hyp = runner._StitchedHypothesis(
            "hello world",
            [{"word": "hello", "start": 0.0, "end": 0.4},
             {"word": "world", "start": 0.5, "end": 0.9}],
            [{"segment": "hello world", "start": 0.0, "end": 0.9}],
        )
        mock_model = mock.MagicMock()
        mock_model.transcribe.return_value = [fake_hyp]

        with mock.patch.object(runner, "_audio_probe", return_value=fake_probe), \
             mock.patch.object(runner, "_to_mono_wav", return_value=Path("/tmp/x.wav")), \
             mock.patch.object(runner.Path, "unlink"):
            result = runner._transcribe_file(
                Path("/fake/file.wav"), mock_model, None,
                requested_biasing=False, applied_biasing=False,
            )

        self.assertEqual(result["asr_family"], "nemo-parakeet")
        self.assertEqual(result["asr_runtime"], "nemo-cuda")
        self.assertTrue(result["caps_applied"]["word_timestamps"])
        self.assertFalse(result["caps_applied"]["confidence_scores"])
        self.assertFalse(result["caps_applied"]["language_detection"])
        self.assertEqual(result["caps_requested"], {"word_timestamps": True})
        self.assertIsNone(result["caps_skipped_reason"])
        self.assertIsNone(result["mean_word_confidence"])


class RunMetricsDescriptorBindingTests(unittest.TestCase):
    """The §2.13 descriptor fields ride in the complete body's metrics."""

    def _result(self) -> dict:
        return {
            "transcribe_started_at": None, "transcribe_finished_at": None,
            "chunked": False, "n_windows": 1, "char_count": 5, "word_count": 1,
            "segment_count": 1, "audio_channels": 1, "audio_sample_rate": 16000,
            "audio_codec": "pcm_s16le", "audio_format": "wav", "audio_bytes": 100,
            "asr_family": "nemo-parakeet", "asr_runtime": "nemo-cuda",
            "caps_applied": {"word_timestamps": True, "context_biasing": False},
            "caps_requested": {"word_timestamps": True, "context_biasing": True},
            "caps_skipped_reason": {"context_biasing": "biasing disabled"},
            "mean_word_confidence": None,
        }

    def test_descriptor_sent_as_json_objects(self) -> None:
        metrics = runner._api_metrics(self._result())
        self.assertEqual(metrics["asrFamily"], "nemo-parakeet")
        self.assertEqual(metrics["asrRuntime"], "nemo-cuda")
        # The caps travel as JSON objects (the server stores them as jsonb).
        self.assertEqual(metrics["capsApplied"], {"word_timestamps": True, "context_biasing": False})
        self.assertEqual(metrics["capsRequested"], {"word_timestamps": True, "context_biasing": True})
        self.assertEqual(metrics["capsSkippedReason"], {"context_biasing": "biasing disabled"})
        self.assertIsNone(metrics["meanWordConfidence"])

    def test_null_caps_skipped_reason_stays_null(self) -> None:
        """A None caps_skipped_reason is sent as JSON null (SQL NULL), never "null"."""
        result = self._result()
        result["caps_skipped_reason"] = None
        metrics = runner._api_metrics(result)
        self.assertIsNone(metrics["capsSkippedReason"])


class ResegmentOrderingTests(unittest.TestCase):
    """_normalize_words / _words_to_segments monotonicity (overlapping windows)."""

    @staticmethod
    def _w(word: str, start: float, end: float, speaker: str | None = None):
        return {"word": word, "start": start, "end": end, "score": None, "speaker": speaker}

    def _all_monotonic(self, segments):
        for s in segments:
            self.assertLessEqual(
                s["start"], s["end"], f"segment not monotonic: {s['text']!r}"
            )

    def test_segments_are_monotonic_and_sorted(self):
        # Out-of-order input (a late word sorts before an earlier-listed one).
        words = [
            self._w("the", 10.0, 10.3),
            self._w("door", 10.4, 10.8),
            self._w("here", 1.0, 1.4),  # belongs first
            self._w("now", 1.5, 1.8),
        ]
        segs = runner._words_to_segments(words, [None] * len(words))
        self._all_monotonic(segs)
        flat = [w["word"] for s in segs for w in s["words"]]
        self.assertEqual(flat, ["here", "now", "the", "door"])

    def test_drops_overlapping_window_duplicate(self):
        # "then" repeats at an overlapping seam timestamp → one copy survives.
        words = [
            self._w("surprised", 600.0, 600.5),
            self._w("then", 600.6, 600.9),
            self._w("then", 600.6, 600.9),  # overlapping-window duplicate
            self._w("here", 601.0, 601.4),
        ]
        segs = runner._words_to_segments(words, [None] * len(words))
        self._all_monotonic(segs)
        flat = [w["word"] for s in segs for w in s["words"]]
        self.assertEqual(flat.count("then"), 1)

    def test_keeps_legitimate_repeated_word(self):
        # Non-overlapping repeat ("very very") must be preserved.
        words = [
            self._w("very", 5.0, 5.3),
            self._w("very", 5.4, 5.7),  # starts after prev ends → kept
            self._w("good", 5.8, 6.1),
        ]
        segs = runner._words_to_segments(words, [None] * len(words))
        flat = [w["word"] for s in segs for w in s["words"]]
        self.assertEqual(flat.count("very"), 2)

    def test_regression_non_monotonic_seam(self):
        # The exact failure shape seen in prod: a duplicated phrase whose words
        # carry earlier timestamps appended after a later-starting word.
        words = [
            self._w("here", 606.7, 607.0),
            self._w("dry", 607.1, 607.4),
            self._w("then", 600.3, 600.6),  # stale duplicate, big silence gap back
            self._w("surprised", 600.7, 601.8),
        ]
        segs = runner._words_to_segments(words, [None] * len(words))
        self._all_monotonic(segs)

    def test_drops_exact_zero_length_repeat(self):
        # dracula-23 at 607.36 s: "be" stored twice with start == end. The
        # overlap test (start < prev.end) is false for it, so only the exact
        # repeat rule catches it.
        words = [
            self._w("to", 607.0, 607.3),
            self._w("be", 607.36, 607.36),
            self._w("be", 607.36, 607.36),
            self._w("sure", 607.4, 607.7),
        ]
        segs = runner._words_to_segments(words, [None] * len(words))
        flat = [w["word"] for s in segs for w in s["words"]]
        self.assertEqual(flat, ["to", "be", "sure"])

    def test_keeps_distinct_zero_length_words(self):
        # Different words sharing a zero-length timestamp are not duplicates.
        words = [
            self._w("a", 5.0, 5.0),
            self._w("b", 5.0, 5.0),
        ]
        segs = runner._words_to_segments(words, [None] * len(words))
        flat = [w["word"] for s in segs for w in s["words"]]
        self.assertEqual(flat, ["a", "b"])


def _load_resegment():
    # resegment.py does `import runner`; point that at the module under test
    # so it is not imported twice. psycopg2 is imported only inside main().
    sys.modules.setdefault("runner", runner)
    spec = importlib.util.spec_from_file_location(
        "resegment_under_test", Path(__file__).with_name("resegment.py")
    )
    assert spec and spec.loader
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


resegment = _load_resegment()


class ResegmentBackfillTests(unittest.TestCase):
    """runner/resegment.py: which stored rows the backfill rewrites (#265)."""

    @staticmethod
    def _w(word: str, start: float, end: float):
        return {"word": word, "start": start, "end": end, "score": None, "speaker": None}

    def _clean_words(self):
        # Two sentences separated by a > SEGMENT_GAP_SECONDS silence.
        first = [self._w(f"a{i}", 590.0 + i * 0.3, 590.25 + i * 0.3) for i in range(3)]
        second = [self._w(f"w{i}", 600.0 + i * 0.3, 600.25 + i * 0.3) for i in range(10)]
        return first, second

    def _clean_segments(self):
        first, second = self._clean_words()
        words = first + second
        return runner._words_to_segments(words, [None] * len(words))

    def test_seam_duplicate_with_same_segment_count_is_changed(self):
        # The worm-ouroboros-24 shape: the last segment holds its real words,
        # then a repeat of most of them carrying the first copy's timestamps.
        # Re-segmenting drops the repeat but yields the same segment count, so
        # the old len()-based check skipped the row.
        clean = self._clean_segments()
        self.assertEqual(len(clean), 2)
        stored = json.loads(json.dumps(clean))
        repeat = [dict(w) for w in stored[1]["words"][2:]]
        stored[1]["words"] = stored[1]["words"] + repeat
        # The #88 backfill built text from those words, repeat included.
        stored[1]["text"] = " ".join(w["word"] for w in stored[1]["words"])

        status, new_segments, stats = resegment.resegment_row(stored)
        self.assertEqual(status, "changed", "seam duplicate must be detected as changed")
        self.assertEqual(len(new_segments), len(stored))  # count unchanged
        self.assertEqual(
            resegment.segment_content(new_segments), resegment.segment_content(clean)
        )
        self.assertEqual(stats["kind"], "words")
        self.assertEqual(stats["words_removed"], len(repeat))
        self.assertEqual(stats["dup_words_before"], len(repeat))
        self.assertEqual(stats["dup_words_after"], 0)
        self.assertEqual(stats["backsteps_before"], 1)
        self.assertEqual(stats["backsteps_after"], 0)
        self.assertEqual(stats["segments_before"], stats["segments_after"])

    def test_clean_row_is_a_no_op(self):
        self.assertEqual(resegment.resegment_row(self._clean_segments())[0], "unchanged")

    def test_representation_only_differences_are_a_no_op(self):
        # Integer seconds and a missing score are what resegment_existing
        # normalizes; they are not content, so the row is not rewritten.
        stored = [
            {
                "id": 0, "start": 1, "end": 3, "text": "one two", "speaker": None,
                "words": [
                    {"word": "one", "start": 1, "end": 2},
                    {"word": "two", "start": 2, "end": 3},
                ],
            }
        ]
        self.assertEqual(resegment.resegment_row(stored)[0], "unchanged")

    def test_coarse_window_segment_is_regrouped(self):
        # The original backfill case: one ~600 s window segment, no duplicates.
        first, second = self._clean_words()
        words = first + second
        stored = [{
            "id": 0, "start": 590.0, "end": 602.95, "speaker": None,
            "text": " ".join(w["word"] for w in words), "words": words,
        }]
        status, new_segments, stats = resegment.resegment_row(stored)
        self.assertEqual(status, "changed")
        self.assertEqual(len(new_segments), 2)
        self.assertEqual(stats["kind"], "boundaries")
        self.assertEqual(stats["words_removed"], 0)

    def test_empty_result_guard_holds_the_row(self):
        stored = [{"id": 0, "start": 0.0, "end": 600.0, "text": "", "words": []}]
        self.assertEqual(resegment.resegment_row(stored)[0], "held_empty")

    def test_text_without_words_holds_the_row(self):
        # CONTRACT §1.2 allows words: []. Re-segmenting rebuilds text from words
        # only, so a segment with text and no words would lose its text even
        # when other segments carry words — the row must be left alone.
        clean = self._clean_segments()
        stored = clean + [{"id": 2, "start": 700.0, "end": 705.0,
                           "text": "spoken but untimed", "speaker": None, "words": []}]
        status, new_segments, stats = resegment.resegment_row(stored)
        self.assertEqual(status, "held_textless")
        self.assertIsNone(new_segments)
        self.assertEqual(resegment.textless_segments(stored), 1)

    def test_text_not_matching_words_holds_the_row(self):
        # A segment whose text says more than its words (e.g. a legacy NeMo
        # window text) would have that text replaced: hold the row.
        stored = json.loads(json.dumps(self._clean_segments()))
        stored[1]["text"] = stored[1]["text"] + " and more"
        self.assertEqual(resegment.resegment_row(stored)[0], "held_text_mismatch")
        self.assertEqual(resegment.text_mismatch_segments(stored), 1)
        self.assertEqual(resegment.text_mismatch_segments(self._clean_segments()), 0)

    def test_count_backsteps(self):
        self.assertEqual(resegment.count_backsteps(self._clean_segments()), 0)
        segs = [{"words": [self._w("a", 5.0, 5.2), self._w("b", 4.0, 4.2),
                           self._w("c", 6.0, 6.2), self._w("d", 1.0, 1.2)]}]
        self.assertEqual(resegment.count_backsteps(segs), 2)

    def test_raw_text_plan_rebuilds_only_the_runner_form(self):
        old = [{"text": "one two two"}]
        new = [{"text": "one two"}]
        self.assertEqual(
            resegment.raw_text_plan("one two two", old, new), ("rebuild", "one two")
        )
        # Any other stored form (legacy stitched text, word-join fallback) is
        # kept: the segments cannot reproduce it.
        self.assertEqual(
            resegment.raw_text_plan("One two, two.", old, new),
            ("kept_not_runner_form", None),
        )

    def test_ref_marked_words_keep_their_src(self):
        # The Nemotron guard marks words it filled from the parakeet reference
        # with src="ref". Re-segmenting must keep that marker, only where set.
        stored = json.loads(json.dumps(self._clean_segments()))
        stored[1]["words"][3]["src"] = "ref"
        new = runner.resegment_existing(stored)
        flat = [w for seg in new for w in seg["words"]]
        self.assertEqual([w.get("src") for w in flat].count("ref"), 1)
        self.assertEqual(flat[3 + 3]["src"], "ref")
        self.assertNotIn("src", flat[0])
        # so a clean row carrying a marker is not rewritten
        self.assertEqual(resegment.resegment_row(stored)[0], "unchanged")

    def test_losing_src_counts_as_a_content_change(self):
        old = json.loads(json.dumps(self._clean_segments()))
        old[0]["words"][0]["src"] = "ref"
        stripped = json.loads(json.dumps(old))
        del stripped[0]["words"][0]["src"]
        self.assertTrue(resegment.content_changed(old, stripped))

    def test_first_changed_start(self):
        old = self._clean_segments()
        self.assertIsNone(resegment.first_changed_start(old, old))
        new = json.loads(json.dumps(old))
        new[1]["words"] = new[1]["words"][:-1]
        self.assertEqual(resegment.first_changed_start(old, new), old[1]["start"])

    def test_raw_text_of_matches_the_runner_form(self):
        segs = [{"text": " one two "}, {"text": "three"}]
        self.assertEqual(resegment.raw_text_of(segs), "one two three")

    def test_raw_text_of_tolerates_missing_or_null_text(self):
        # Must not raise mid-apply on a segment without a text key or with null.
        segs = [{"text": "one"}, {"words": []}, {"text": None}, {"text": "two"}]
        self.assertEqual(resegment.raw_text_of(segs), "one   two")


class _FakeReseDB:
    """A stand-in for the transcripts database behind a fake psycopg2 module.

    rows: transcript id -> {"segments", "raw_text", "file_path"}. Records every
    statement, the session settings (and whether they came before any query),
    and for each UPDATE whether that row's backup was already on disk holding
    the row's old segments.

    proposed: id -> chunk indexes of its proposed findings (the tail check
    counts those >= keep). first_chunk: id -> the chunk_index the lower-bound
    query returns. update_raises: ids whose UPDATE raises; landed: id -> what
    the post-failure check returns (an Exception instance is raised instead).
    """

    def __init__(self, rows, decided=None, update_rowcount=None, backup_dir=None,
                 proposed=None, first_chunk=None, update_raises=(), landed=None):
        self.rows = rows
        self.decided = decided or {}
        self.update_rowcount = update_rowcount or {}
        self.backup_dir = backup_dir
        self.proposed = proposed or {}
        self.first_chunk = first_chunk or {}
        self.update_raises = set(update_raises)
        self.landed = landed or {}
        self.log: list[str] = []
        self.session: dict[str, Any] | None = None
        self.session_before_query: bool | None = None
        self.updates: list[tuple[str, bool]] = []
        self.update_params: dict[str, tuple] = {}
        self.tail_keeps: dict[str, int] = {}
        self.connects = 0

    def module(self) -> types.ModuleType:
        mod = types.ModuleType("psycopg2")
        mod.connect = self.connect  # type: ignore[attr-defined]
        return mod

    def connect(self, dsn, **kwargs):
        self.connects += 1
        return _FakeReseConn(self)


class _FakeReseConn:
    def __init__(self, db: _FakeReseDB) -> None:
        self.db = db

    def set_session(self, readonly=None, autocommit=None):
        if self.db.session is None:
            self.db.session_before_query = not self.db.log
        self.db.session = {"readonly": readonly, "autocommit": autocommit}

    def cursor(self):
        return _FakeReseCursor(self.db)

    def commit(self):
        self.db.log.append("COMMIT")

    def close(self):
        pass


class _FakeReseCursor:
    def __init__(self, db: _FakeReseDB) -> None:
        self.db = db
        self._rows: list[tuple] = []
        self.rowcount = -1

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def execute(self, sql, params=()):
        db = self.db
        q = " ".join(sql.split())
        db.log.append(q)
        self.rowcount = -1
        if q.startswith("SELECT id::text FROM transcripts"):
            self._rows = [(i,) for i in db.rows]
        elif q.startswith("SELECT segments, file_path"):
            r = db.rows[params[0]]
            segs = json.loads(json.dumps(r["segments"]))
            self._rows = [(segs, r["file_path"], None, "job-" + params[0])]
        elif q.startswith("SELECT count(*) FROM transcript_findings f"):
            tid, keep = params[0], params[1]
            db.tail_keeps[tid] = keep
            self._rows = [(sum(1 for i in db.proposed.get(tid, []) if i >= keep),)]
        elif q.startswith("SELECT count(*) FROM transcript_findings"):
            self._rows = [(db.decided.get(params[0], 0),)]
        elif q.startswith("SELECT coalesce(max(chunk_index)"):
            self._rows = [(db.first_chunk.get(params[1], 0),)]
        elif q.startswith("SELECT segments = %s::jsonb"):
            got = db.landed.get(params[1], False)
            if isinstance(got, Exception):
                raise got
            self._rows = [(got,)]
        elif q.startswith("SELECT raw_text FROM transcripts"):
            self._rows = [(db.rows[params[0]]["raw_text"],)]
        elif q.startswith("SELECT (SELECT count(*) FROM transcripts"):
            self._rows = [(1, "done", 3, 0)]
        elif q.startswith("UPDATE transcripts"):
            tid = next(p for p in params if isinstance(p, str) and p in db.rows)
            db.update_params[tid] = tuple(params)
            backed_up = False
            if db.backup_dir:
                path = os.path.join(db.backup_dir, f"{tid}.json")
                if os.path.exists(path):
                    with open(path, encoding="utf-8") as f:
                        backed_up = json.load(f)["segments"] == db.rows[tid]["segments"]
            db.updates.append((tid, backed_up))
            if tid in db.update_raises:
                raise OSError("server closed the connection unexpectedly")
            self.rowcount = db.update_rowcount.get(tid, 1)
            self._rows = []
        else:
            raise AssertionError(f"unexpected SQL: {q}")

    def fetchone(self):
        return self._rows[0] if self._rows else None

    def fetchall(self):
        return list(self._rows)


class ResegmentMainTests(unittest.TestCase):
    """resegment.main() against a fake psycopg2: the backfill's safety claims."""

    @staticmethod
    def _seam_row(path: str) -> dict[str, Any]:
        w = ResegmentBackfillTests._w
        first = [w(f"a{i}", 590.0 + i * 0.3, 590.25 + i * 0.3) for i in range(3)]
        second = [w(f"w{i}", 600.0 + i * 0.3, 600.25 + i * 0.3) for i in range(10)]
        words = first + second
        segs = json.loads(json.dumps(runner._words_to_segments(words, [None] * len(words))))
        segs[1]["words"] += [dict(x) for x in segs[1]["words"][2:]]
        segs[1]["text"] = " ".join(x["word"] for x in segs[1]["words"])
        return {"segments": segs, "raw_text": resegment.raw_text_of(segs), "file_path": path}

    @staticmethod
    def _clean_row(path: str) -> dict[str, Any]:
        w = ResegmentBackfillTests._w
        words = [w(f"c{i}", 10.0 + i * 0.3, 10.25 + i * 0.3) for i in range(5)]
        segs = runner._words_to_segments(words, [None] * len(words))
        return {"segments": segs, "raw_text": resegment.raw_text_of(segs), "file_path": path}

    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.backup = os.path.join(self.tmp.name, "backup")
        self.rows = {
            "t-dup": self._seam_row("/books/A/a.m4b"),
            "t-dec": self._seam_row("/books/B/b.m4b"),
            "t-clean": self._clean_row("/books/C/c.m4b"),
        }

    def _db(self, **kw) -> _FakeReseDB:
        return _FakeReseDB(self.rows, decided={"t-dec": 2}, backup_dir=self.backup, **kw)

    def _run(self, db: _FakeReseDB, *argv: str) -> tuple[int, str, str]:
        out, err = io.StringIO(), io.StringIO()
        with mock.patch.dict(sys.modules, {"psycopg2": db.module()}), \
                mock.patch.dict(os.environ, {"DATABASE_URL": "postgres://fake"}), \
                mock.patch.object(sys, "argv", ["resegment.py", "--sleep", "0", *argv]), \
                contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            rc = resegment.main()
        return rc, out.getvalue(), err.getvalue()

    def _backup(self, tid: str) -> str:
        return os.path.join(self.backup, f"{tid}.json")

    def test_apply_without_backup_dir_is_refused(self):
        db = self._db()
        rc, _, err = self._run(db, "--apply")
        self.assertEqual(rc, 2)
        self.assertIn("--backup-dir", err)
        self.assertEqual(db.connects, 0)
        self.assertEqual(db.updates, [])

    def test_dry_run_is_read_only_autocommit_and_writes_nothing(self):
        db = self._db()
        report = os.path.join(self.tmp.name, "r.jsonl")
        rc, out, _ = self._run(db, "--report", report)
        self.assertEqual(rc, 0)
        self.assertEqual(db.session, {"readonly": True, "autocommit": True})
        self.assertTrue(db.session_before_query, "session must be set before any query")
        self.assertFalse([q for q in db.log if q.startswith("UPDATE")])
        self.assertFalse(os.path.exists(self.backup))
        self.assertIn("changed=2 ", out)
        self.assertIn("writable=1 ", out)
        with open(report, encoding="utf-8") as f:
            statuses = {r["id"]: r["status"] for r in map(json.loads, f)}
        self.assertEqual(statuses, {"t-dup": "changed", "t-dec": "held_decided"})

    def test_apply_backs_up_each_row_before_its_update(self):
        db = self._db()
        rc, out, _ = self._run(db, "--apply", "--backup-dir", self.backup)
        self.assertEqual(rc, 0)
        self.assertEqual(db.session, {"readonly": False, "autocommit": True})
        self.assertEqual(db.updates, [("t-dup", True)])
        self.assertTrue(os.path.exists(self._backup("t-dup")))
        self.assertIn("written=1 ", out)

    def test_held_decided_row_is_never_backed_up_or_updated(self):
        db = self._db()
        self._run(db, "--apply", "--backup-dir", self.backup)
        self.assertNotIn("t-dec", [tid for tid, _ in db.updates])
        self.assertFalse(os.path.exists(self._backup("t-dec")))
        # --allow-decided is the only way through.
        db = self._db()
        self._run(db, "--apply", "--allow-decided", "--backup-dir", self.backup)
        self.assertIn(("t-dec", True), db.updates)

    def test_write_time_hold_removes_backup_and_is_reported(self):
        # The UPDATE's NOT EXISTS guard matched nothing: a decision landed
        # between the dry check and the write.
        db = self._db(update_rowcount={"t-dup": 0})
        report = os.path.join(self.tmp.name, "r.jsonl")
        rc, out, err = self._run(db, "--apply", "--backup-dir", self.backup, "--report", report)
        self.assertEqual(rc, 0)
        self.assertEqual(db.updates, [("t-dup", True)])  # backed up, then guarded
        self.assertFalse(os.path.exists(self._backup("t-dup")))
        self.assertIn("written=0 ", out)
        self.assertIn("writable=0 ", out)
        self.assertIn('"held_at_write": 1', out)
        self.assertIn("appeared since the dry check", err)
        with open(report, encoding="utf-8") as f:
            last = {r["id"]: r["status"] for r in map(json.loads, f)}
        self.assertEqual(last["t-dup"], "held_at_write")

    # -- proposed findings in a chunk tail the re-embed drops (CONTRACT §2.17) --

    def test_proposed_finding_in_dropped_tail_holds_the_row(self):
        # The re-embed of t-dup builds 1 chunk; a proposed finding at chunk 1
        # would be retired as stale by the prune and never re-anchored.
        counts = os.path.join(self.tmp.name, "counts.jsonl")
        with open(counts, "w", encoding="utf-8") as f:
            f.write(json.dumps({"id": "t-dup", "chunks": 1}) + "\n")
            f.write(json.dumps({"id": "t-dec", "chunks": 1}) + "\n")
        db = self._db(proposed={"t-dup": [0, 1]})
        report = os.path.join(self.tmp.name, "r.jsonl")
        rc, out, _ = self._run(db, "--chunk-counts", counts, "--report", report)
        self.assertEqual(rc, 0)
        self.assertEqual(db.tail_keeps["t-dup"], 1)
        self.assertIn("writable=0 ", out)
        self.assertIn('"held_tail_findings": 1', out)
        with open(report, encoding="utf-8") as f:
            rec = {r["id"]: r for r in map(json.loads, f)}
        self.assertEqual(rec["t-dup"]["status"], "held_tail_findings")
        self.assertEqual(rec["t-dup"]["tail_proposed_findings"], 1)
        self.assertEqual(rec["t-dup"]["tail_bound"], "exact")
        # and --apply never writes it
        db = self._db(proposed={"t-dup": [0, 1]})
        self._run(db, "--chunk-counts", counts, "--apply", "--backup-dir", self.backup)
        self.assertEqual(db.updates, [])
        self.assertFalse(os.path.exists(self._backup("t-dup")))

    def test_proposed_finding_inside_kept_chunks_does_not_hold(self):
        counts = os.path.join(self.tmp.name, "counts.jsonl")
        with open(counts, "w", encoding="utf-8") as f:
            f.write(json.dumps({"id": "t-dup", "chunks": 2}) + "\n")
        db = self._db(proposed={"t-dup": [0, 1]})
        rc, out, _ = self._run(db, "--chunk-counts", counts, "--apply",
                               "--backup-dir", self.backup)
        self.assertEqual(rc, 0)
        self.assertEqual(db.updates, [("t-dup", True)])
        # The UPDATE re-checks the tail with the same keep.
        self.assertEqual(db.update_params["t-dup"][-2:], (2, 2))
        self.assertIn("NOT EXISTS", [q for q in db.log if q.startswith("UPDATE")][0])

    def test_without_chunk_counts_the_lower_bound_is_used(self):
        # No exact count: keep = (chunk holding the first changed segment) + 1.
        db = self._db(proposed={"t-dup": [3]}, first_chunk={"t-dup": 2})
        report = os.path.join(self.tmp.name, "r.jsonl")
        self._run(db, "--report", report)
        self.assertEqual(db.tail_keeps["t-dup"], 3)
        with open(report, encoding="utf-8") as f:
            rec = {r["id"]: r for r in map(json.loads, f)}
        self.assertEqual(rec["t-dup"]["status"], "held_tail_findings")
        self.assertEqual(rec["t-dup"]["tail_bound"], "lower_bound")
        # The bound asks for the start of the first segment whose content changed.
        bound_q = [q for q in db.log if q.startswith("SELECT coalesce(max(chunk_index)")]
        self.assertTrue(bound_q)

    def test_emit_segments_writes_each_changed_rows_new_segments(self):
        emit = os.path.join(self.tmp.name, "new.jsonl")
        self._run(self._db(), "--emit-segments", emit)
        with open(emit, encoding="utf-8") as f:
            recs = [json.loads(x) for x in f]
        self.assertEqual(sorted(r["id"] for r in recs), ["t-dec", "t-dup"])
        new = runner.resegment_existing(self.rows["t-dup"]["segments"])
        got = next(r for r in recs if r["id"] == "t-dup")["segments"]
        self.assertEqual(resegment.segment_content(got), resegment.segment_content(new))

    # -- an UPDATE that raises (thread: the backup may be the only copy) --

    def _apply_with_failed_update(self, landed):
        db = self._db(update_raises={"t-dup"}, landed={"t-dup": landed})
        with self.assertRaises(OSError):
            self._run(db, "--apply", "--backup-dir", self.backup)
        return db

    def test_failed_update_that_did_not_land_removes_the_backup(self):
        db = self._apply_with_failed_update(False)
        self.assertFalse(os.path.exists(self._backup("t-dup")))
        tid_params = db.update_params["t-dup"]
        new = runner.resegment_existing(self.rows["t-dup"]["segments"])
        # segments, the rebuilt runner-form raw_text, id, then the guard params
        self.assertEqual(json.loads(tid_params[0]), new)
        self.assertEqual(tid_params[1], resegment.raw_text_of(new))
        self.assertEqual(tid_params[2], "t-dup")

    def test_failed_update_that_landed_keeps_the_backup(self):
        self._apply_with_failed_update(True)
        self.assertTrue(os.path.exists(self._backup("t-dup")))
        with open(self._backup("t-dup"), encoding="utf-8") as f:
            self.assertEqual(json.load(f)["segments"], self.rows["t-dup"]["segments"])

    def test_failed_update_with_unknown_outcome_keeps_the_backup(self):
        self._apply_with_failed_update(OSError("connection already closed"))
        self.assertTrue(os.path.exists(self._backup("t-dup")))


class RunnerTmpDirTests(unittest.TestCase):
    """RUNNER_TMP_DIR resolution and its use by every temp-file call site.

    The runner used to hard-code mkstemp(dir="/tmp"), which on Windows means
    C:\\tmp — absent there, so every job failed at its first ffmpeg temp file.
    """

    def test_unset_or_blank_uses_platform_tempdir(self) -> None:
        for raw in (None, "", "   "):
            with self.subTest(raw=raw):
                got = runner._resolve_tmp_dir(raw)
                self.assertEqual(got, Path(os.path.abspath(tempfile.gettempdir())))
                self.assertTrue(got.is_absolute())

    def test_env_override_is_used(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            self.assertEqual(runner._resolve_tmp_dir(d), Path(d))
            # Surrounding whitespace (a common env-file slip) is ignored.
            self.assertEqual(runner._resolve_tmp_dir(f"  {d}\n"), Path(d))

    def test_missing_dir_fails_loudly(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            missing = os.path.join(d, "does-not-exist")
            with self.assertRaisesRegex(ValueError, "RUNNER_TMP_DIR.*does not exist"):
                runner._resolve_tmp_dir(missing)

    @unittest.skipIf(
        os.name == "nt" or (hasattr(os, "geteuid") and os.geteuid() == 0),
        "POSIX mode bits; root bypasses them",
    )
    def test_read_only_dir_fails(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            os.chmod(d, 0o500)
            try:
                with self.assertRaisesRegex(ValueError, "not writable"):
                    runner._resolve_tmp_dir(d)
            finally:
                os.chmod(d, 0o700)

    def test_file_instead_of_dir_fails(self) -> None:
        with tempfile.NamedTemporaryFile() as f:
            with self.assertRaisesRegex(ValueError, "not a directory"):
                runner._resolve_tmp_dir(f.name)

    def test_windows_length_guard(self) -> None:
        # A normal %TEMP% is fine...
        runner._check_tmp_dir_length(
            PureWindowsPath(r"C:\Users\svc-asr\AppData\Local\Temp")
        )
        # ...but a dir whose temp files would reach MAX_PATH is rejected.
        long_dir = PureWindowsPath("C:\\" + "d" * 220)
        with self.assertRaisesRegex(ValueError, "MAX_PATH"):
            runner._check_tmp_dir_length(long_dir)
        # POSIX has no MAX_PATH of that kind: never rejected.
        runner._check_tmp_dir_length(PurePosixPath("/" + "d" * 400))

    def test_startup_and_self_check_fail_on_missing_dir(self) -> None:
        """Module import (so both service start and --self-check) must fail on a
        bad RUNNER_TMP_DIR instead of letting every job fail at mkstemp."""
        import subprocess as _sp

        with tempfile.TemporaryDirectory() as d:
            env = {**os.environ, "EARMARK_API_URL": "https://e.example",
                   "EARMARK_RUNNER_TOKEN": "t"}
            env["RUNNER_TMP_DIR"] = os.path.join(d, "missing")
            bad = _sp.run(
                [sys.executable, str(_RUNNER_PATH), "--self-check"],
                capture_output=True, text=True, env=env, timeout=60, check=False,
            )
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("RUNNER_TMP_DIR", bad.stderr)

            env["RUNNER_TMP_DIR"] = d
            good = _sp.run(
                [sys.executable, str(_RUNNER_PATH), "--self-check"],
                capture_output=True, text=True, env=env, timeout=60, check=False,
            )
            self.assertEqual(good.returncode, 0, good.stderr)
            self.assertIn("self-check ok", good.stdout)

    def test_ffmpeg_temp_files_land_in_runner_tmp_dir(self) -> None:
        import unittest.mock as mock

        saved = runner.RUNNER_TMP_DIR
        try:
            with tempfile.TemporaryDirectory() as d:
                runner.RUNNER_TMP_DIR = Path(d)
                with mock.patch.object(runner.subprocess, "run"):
                    mono = runner._to_mono_wav(Path("/fake/in.m4b"))
                    chunk = runner._cut_window(Path("/fake/in.m4b"), 0.0, 10.0, 3)
                for p, prefix in ((mono, "asr-mono-"), (chunk, "asr-chunk-3-")):
                    with self.subTest(prefix=prefix):
                        self.assertEqual(p.parent, Path(d))
                        self.assertTrue(p.name.startswith(prefix))
                        # The fd is closed before ffmpeg gets the path (Windows
                        # cannot reopen a file this process holds open): the
                        # file can be removed immediately.
                        p.unlink()
        finally:
            runner.RUNNER_TMP_DIR = saved


class BiasPhrasesFileTests(unittest.TestCase):
    """The key_phrases file NeMo reads: location, encoding, closed before use."""

    def setUp(self) -> None:
        self._saved = (runner.ASR_BIASING_ENABLED, runner.RUNNER_TMP_DIR)
        runner.ASR_BIASING_ENABLED = True

    def tearDown(self) -> None:
        runner.ASR_BIASING_ENABLED, runner.RUNNER_TMP_DIR = self._saved

    def test_phrases_file_is_utf8_in_tmp_dir_and_closed(self) -> None:
        import unittest.mock as mock

        # Non-ASCII terms, including ones outside cp1252 (the Windows ANSI code
        # page the old bare os.fdopen(fd, "w") would have used).
        terms = ["Łódź", "Tōkyō", "Café", "Москва"]
        seen: dict[str, object] = {}

        def capture_apply(model: object, phrases_path: str, alpha: float) -> None:
            seen["path"] = phrases_path
            # NeMo opens the file by path; reading the raw bytes here proves it
            # is complete (closed/flushed) and UTF-8 with "\n" line endings.
            with open(phrases_path, "rb") as f:
                seen["bytes"] = f.read()

        provider = runner.NeMoParakeetProvider()
        provider._asr_model = mock.MagicMock()
        provider._diarize_model = None
        real_fdopen = os.fdopen
        with tempfile.TemporaryDirectory() as d:
            runner.RUNNER_TMP_DIR = Path(d)
            with mock.patch.object(runner, "_apply_boosting_config",
                                   side_effect=capture_apply), \
                 mock.patch.object(runner, "_clear_boosting_config"), \
                 mock.patch.object(runner, "_transcribe_file", return_value={}), \
                 mock.patch.object(runner.os, "fdopen",
                                   side_effect=lambda *a, **k: real_fdopen(*a, **k)) as fdo:
                provider.transcribe(Path("/fake/file.wav"), bias_terms=terms)
            # The encoding must be explicit: on Linux CI the locale default is
            # already UTF-8, so the bytes alone would not catch a regression.
            self.assertEqual(fdo.call_args.kwargs.get("encoding"), "utf-8")
            self.assertEqual(fdo.call_args.kwargs.get("newline"), "\n")
            self.assertEqual(Path(seen["path"]).parent, Path(d))  # type: ignore[arg-type]
            self.assertEqual(
                seen["bytes"], ("\n".join(terms) + "\n").encode("utf-8")
            )
            self.assertEqual(os.listdir(d), [], "phrases file not deleted")

    def test_use_triton_follows_availability(self) -> None:
        import importlib.util as ilu
        import unittest.mock as mock

        with mock.patch.object(ilu, "find_spec", return_value=None):
            self.assertFalse(runner._triton_available())
        with mock.patch.object(ilu, "find_spec", return_value=object()):
            self.assertTrue(runner._triton_available())


class ExtendedLengthPathTests(unittest.TestCase):
    r"""_extended_length_path: \\?\ form on Windows, identity on POSIX."""

    W = PureWindowsPath

    def test_unc_path(self) -> None:
        got = runner._extended_length_path(self.W(r"\\nas\books\a b\c.m4b"))
        self.assertEqual(str(got), r"\\?\UNC\nas\books\a b\c.m4b")
        self.assertIsInstance(got, PureWindowsPath)

    def test_drive_path(self) -> None:
        got = runner._extended_length_path(self.W(r"C:\Users\svc\Temp\x.wav"))
        self.assertEqual(str(got), r"\\?\C:\Users\svc\Temp\x.wav")

    def test_forward_slashes_are_normalised(self) -> None:
        got = runner._extended_length_path(self.W("C:/data/books/x.m4b"))
        self.assertEqual(str(got), r"\\?\C:\data\books\x.m4b")

    def test_never_double_prefixed(self) -> None:
        for s in (r"\\?\UNC\nas\books\x.m4b", r"\\?\C:\x.m4b", r"\\.\pipe\x"):
            with self.subTest(path=s):
                self.assertEqual(str(runner._extended_length_path(self.W(s))), s)
        once = runner._extended_length_path(self.W(r"\\nas\books\x.m4b"))
        self.assertEqual(runner._extended_length_path(once), once)

    def test_posix_paths_pass_through(self) -> None:
        for p in (PurePosixPath("/mnt/media/books/x.m4b"), Path("/tmp/x.wav")):
            with self.subTest(path=p):
                self.assertIs(runner._extended_length_path(p), p)

    def test_relative_or_dotdot_rejected(self) -> None:
        # The prefix disables Win32 normalisation, so these must never get it.
        for s in (r"books\x.m4b", r"C:books\x.m4b", r"\books\x.m4b",
                  r"\\nas\books\..\secret\x.m4b"):
            with self.subTest(path=s):
                with self.assertRaises(ValueError):
                    runner._extended_length_path(self.W(s))

    def test_long_sfm_path_from_db_row(self) -> None:
        """The real failure: a DB path whose re-rooted, SFM-encoded Windows host
        path is >= 260 chars. The mapped path must convert losslessly."""
        db_path = (
            "/books/audio-libation/Neil Postman/Amusing Ourselves to Death: "
            "Public Discourse in the Age of Show Business/Amusing Ourselves to "
            "Death: Public Discourse in the Age of Show Business [B002V5ISZ6] - "
            "02 - Part I: Chapter 1: The Medium Is the Metaphor.m4b"
        )
        mount = self.W(r"\\fileserver\books")
        mapped = runner._map_db_path(db_path, mount, PurePosixPath("/books"), "sfm")
        self.assertGreaterEqual(len(str(mapped)), 260)
        got = runner._extended_length_path(mapped)
        self.assertEqual(str(got), "\\\\?\\UNC\\" + str(mapped)[2:])
        self.assertIn("\uf022", str(got))
        # Containment still holds when both sides are in the same form.
        self.assertTrue(got.is_relative_to(runner._extended_length_path(mount)))
        self.assertFalse(
            got.is_relative_to(runner._extended_length_path(self.W(r"\\fileserver\other")))
        )


class ResolveAudioPathExtendedTests(unittest.TestCase):
    """_resolve_audio_path routes both sides of the guard through the helper."""

    def test_both_sides_converted_after_resolve(self) -> None:
        import unittest.mock as mock

        saved = (runner.BOOKS_MOUNT, runner.BOOKS_DB_ROOT)
        runner.BOOKS_MOUNT = Path("/mnt/media/books")
        runner.BOOKS_DB_ROOT = PurePosixPath("/books")
        calls: list[PurePosixPath] = []
        real = runner._extended_length_path

        def spy(p):  # type: ignore[no-untyped-def]
            calls.append(p)
            return real(p)

        try:
            with mock.patch.object(runner, "_extended_length_path", side_effect=spy):
                got = runner._resolve_audio_path("/books/a/b.m4b")
        finally:
            runner.BOOKS_MOUNT, runner.BOOKS_DB_ROOT = saved
        self.assertEqual(got, Path("/mnt/media/books/a/b.m4b"))
        # The mount side of the guard goes through the helper too.
        self.assertIn(Path("/mnt/media/books"), calls)

    def test_windows_containment_mixed_prefix_and_case(self) -> None:
        r"""What the double conversion is for: resolve() may hand back the audio
        path prefixed (and in the server's case) but the mount unprefixed. Both
        converted, containment holds; unconverted, it would not."""
        W = PureWindowsPath
        aud = runner._extended_length_path(W(r"\\?\UNC\FileServer\Books\a\b.m4b"))
        mnt = runner._extended_length_path(W(r"\\fileserver\books"))
        self.assertTrue(aud.is_relative_to(mnt))
        self.assertFalse(aud.is_relative_to(W(r"\\fileserver\books")))
        other = runner._extended_length_path(W(r"\\fileserver\private"))
        self.assertFalse(aud.is_relative_to(other))


class AudioProbeFailureTests(unittest.TestCase):
    """ffprobe must be decoded as UTF-8 and fail with a readable error."""

    def _run_result(self, stdout: object, stderr: object = "") -> object:
        import unittest.mock as mock

        fake = mock.MagicMock()
        fake.stdout = stdout
        fake.stderr = stderr
        return fake

    def test_decodes_utf8_with_replace(self) -> None:
        import unittest.mock as mock

        with mock.patch.object(runner.subprocess, "run",
                               return_value=self._run_result('{"format": {}}')) as run:
            runner._audio_probe(Path("/fake/x.m4b"))
        kwargs = run.call_args.kwargs
        self.assertEqual(kwargs.get("encoding"), "utf-8")
        self.assertEqual(kwargs.get("errors"), "replace")

    def test_no_stdout_raises_with_stderr(self) -> None:
        # stdout=None is what a swallowed decode error in subprocess's Windows
        # reader thread leaves behind; json.loads(None) was the old symptom.
        import unittest.mock as mock

        for out in (None, "", "  \n"):
            with self.subTest(stdout=out):
                with mock.patch.object(
                    runner.subprocess, "run",
                    return_value=self._run_result(out, "Invalid data found"),
                ):
                    with self.assertRaisesRegex(
                        RuntimeError, "ffprobe produced no output.*Invalid data found"
                    ):
                        runner._audio_probe(Path("/fake/x.m4b"))

    def test_nonzero_exit_raises_with_stderr(self) -> None:
        import subprocess as _sp
        import unittest.mock as mock

        err = _sp.CalledProcessError(1, "ffprobe", output="", stderr="No such file")
        with mock.patch.object(runner.subprocess, "run", side_effect=err):
            with self.assertRaisesRegex(RuntimeError, r"ffprobe failed \(exit 1\).*No such file"):
                runner._audio_probe(Path("/fake/x.m4b"))

    def test_invalid_json_raises(self) -> None:
        import unittest.mock as mock

        with mock.patch.object(runner.subprocess, "run",
                               return_value=self._run_result("{not json")):
            with self.assertRaisesRegex(RuntimeError, "not valid JSON"):
                runner._audio_probe(Path("/fake/x.m4b"))

    @unittest.skipIf(os.name == "nt", "fake ffprobe is a shebang script")
    def test_real_process_non_ascii_tags(self) -> None:
        """End to end through a real child process: a fake ffprobe on PATH emits
        UTF-8 JSON with the curly-quote title that failed on Windows."""
        import stat

        title = "Part II: Chapter 7: \u201cNow . . . This\u201d"
        payload = (
            '{"streams": [{"channels": 1, "sample_rate": "16000"}], '
            '"format": {"duration": "12.5", "size": "10", "tags": {"title": '
            + __import__("json").dumps(title, ensure_ascii=False)
            + "}}}"
        ).encode("utf-8")
        with tempfile.TemporaryDirectory() as d:
            (Path(d) / "payload.json").write_bytes(payload)
            script = Path(d) / "ffprobe"
            script.write_text(
                f"#!{sys.executable}\n"
                "import sys, pathlib\n"
                f"sys.stdout.buffer.write(pathlib.Path({str(Path(d) / 'payload.json')!r})"
                ".read_bytes())\n",
                encoding="utf-8",
            )
            script.chmod(script.stat().st_mode | stat.S_IXUSR)
            old_path = os.environ.get("PATH", "")
            os.environ["PATH"] = d + os.pathsep + old_path
            try:
                got = runner._audio_probe(Path(d) / "x.m4b")
            finally:
                os.environ["PATH"] = old_path
        self.assertAlmostEqual(got["duration"], 12.5)


class WindowsProcessTests(unittest.TestCase):
    """Self-update helpers that assumed POSIX process semantics."""

    def test_process_user_without_getuid(self) -> None:
        import unittest.mock as mock

        had = hasattr(os, "getuid")
        saved = getattr(os, "getuid", None)
        try:
            if had:
                del os.getuid  # type: ignore[attr-defined]
            with mock.patch.dict(os.environ, {"USERNAME": "svc-asr"}):
                self.assertEqual(runner._process_user(), "user=svc-asr")
        finally:
            if had:
                os.getuid = saved  # type: ignore[attr-defined,assignment]
        if had:
            self.assertTrue(runner._process_user().startswith("uid="))

    def test_reexec_on_windows_exits_nonzero_instead_of_exec(self) -> None:
        import unittest.mock as mock

        with mock.patch.object(runner.os, "name", "nt"), \
             mock.patch.object(runner.os, "execv") as execv:
            with self.assertRaises(SystemExit) as cm:
                runner._reexec()
        execv.assert_not_called()
        self.assertEqual(cm.exception.code, runner._REEXEC_RESTART_EXIT_CODE)
        self.assertNotEqual(cm.exception.code, 0)

    def test_reexec_on_posix_still_execs(self) -> None:
        import unittest.mock as mock

        with mock.patch.object(runner.os, "name", "posix"), \
             mock.patch.object(runner.os, "execv") as execv:
            runner._reexec()
        execv.assert_called_once()


# ── Keep-awake (RUNNER_KEEP_AWAKE) ─────────────────────────────────────────────
_HOLD = 0x80000001  # ES_CONTINUOUS | ES_SYSTEM_REQUIRED
_RELEASE = 0x80000000  # ES_CONTINUOUS


def _mock_kernel32(return_value: int = 1) -> mock.MagicMock:
    k32 = mock.MagicMock()
    k32.SetThreadExecutionState.return_value = return_value
    return k32


class ShouldKeepAwakeTests(unittest.TestCase):
    """_should_keep_awake: in flight OR (claimable pending AND gate open) OR
    batch phase in transcribe/analyze."""

    def ka(self, **kw: object) -> bool:
        args: dict[str, object] = {
            "in_flight": False,
            "pending_claimable": False,
            "paused": False,
            "run_limit": None,
            "phase": "idle",
        }
        args.update(kw)
        return runner._should_keep_awake(**args)  # type: ignore[arg-type]

    def test_in_flight_alone_holds(self) -> None:
        self.assertTrue(self.ka(in_flight=True))
        # even when every gate says no
        self.assertTrue(self.ka(in_flight=True, paused=True, run_limit=0, phase="analyze"))

    def test_pending_with_open_gate_holds(self) -> None:
        for phase in ("idle", None, "transcribe"):
            for run_limit in (None, 3):
                with self.subTest(phase=phase, run_limit=run_limit):
                    self.assertTrue(
                        self.ka(pending_claimable=True, run_limit=run_limit, phase=phase)
                    )

    def test_pending_but_paused_does_not_hold(self) -> None:
        self.assertFalse(self.ka(pending_claimable=True, paused=True))
        self.assertFalse(self.ka(pending_claimable=True, paused=True, phase=None))

    def test_pending_but_run_limit_zero_does_not_hold(self) -> None:
        self.assertFalse(self.ka(pending_claimable=True, run_limit=0))

    def test_pending_during_analyze_holds_via_phase_only(self) -> None:
        # (b) is closed by phase='analyze', but (c) keeps the judge's host awake.
        self.assertTrue(self.ka(pending_claimable=True, phase="analyze"))

    def test_batch_phase_holds_with_nothing_pending_and_paused(self) -> None:
        for phase in ("transcribe", "analyze"):
            with self.subTest(phase=phase):
                self.assertTrue(self.ka(phase=phase, paused=True, run_limit=0))

    def test_all_idle_releases(self) -> None:
        self.assertFalse(self.ka())
        self.assertFalse(self.ka(phase=None))
        self.assertFalse(self.ka(phase="something-else"))


class ParseKeepAwakeTests(unittest.TestCase):
    def test_auto_unset_blank_follow_os(self) -> None:
        for raw in (None, "", "   ", "auto", "AUTO", " Auto "):
            with self.subTest(raw=raw):
                self.assertTrue(runner._parse_keep_awake(raw, os_name="nt"))
                self.assertFalse(runner._parse_keep_awake(raw, os_name="posix"))

    def test_explicit_values_force(self) -> None:
        for raw in ("true", "TRUE", " True ", "1", "yes", "on"):
            with self.subTest(raw=raw):
                self.assertTrue(runner._parse_keep_awake(raw, os_name="posix"))
        for raw in ("false", "FALSE", " False ", "0", "no", "off"):
            with self.subTest(raw=raw):
                self.assertFalse(runner._parse_keep_awake(raw, os_name="nt"))

    def test_invalid_raises(self) -> None:
        for raw in ("bogus", "tru", "2"):
            with self.subTest(raw=raw), self.assertRaisesRegex(
                ValueError, "RUNNER_KEEP_AWAKE=.*is invalid"
            ):
                runner._parse_keep_awake(raw, os_name="nt")

    def test_module_default_is_off_on_this_linux_test_host(self) -> None:
        if os.environ.get("RUNNER_KEEP_AWAKE") is None and os.name != "nt":
            self.assertFalse(runner.RUNNER_KEEP_AWAKE)
            self.assertFalse(runner._keep_awake.enabled)


class KeepAwakeTests(unittest.TestCase):
    """_KeepAwake calls SetThreadExecutionState only on a state change."""

    def test_acquire_and_release_flags(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        with self.assertLogs("asr-runner", level="INFO") as cm:
            ka.update(True, "job in flight")
        k32.SetThreadExecutionState.assert_called_once_with(_HOLD)
        self.assertTrue(ka.held)
        self.assertIn("keep-awake acquired (reason: job in flight)", "\n".join(cm.output))

        k32.SetThreadExecutionState.reset_mock()
        with self.assertLogs("asr-runner", level="INFO") as cm:
            ka.release("idle")
        k32.SetThreadExecutionState.assert_called_once_with(_RELEASE)
        self.assertFalse(ka.held)
        self.assertIn("keep-awake released (reason: idle)", "\n".join(cm.output))

    def test_repeated_same_state_calls_once(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        for _ in range(5):
            ka.update(True, "claimable pending work")
        self.assertEqual(k32.SetThreadExecutionState.call_count, 1)
        # Releasing while not held after a release is also a no-op.
        ka.release("idle")
        ka.release("idle")
        ka.release("evaluation failed: x")
        self.assertEqual(k32.SetThreadExecutionState.call_count, 2)

    def test_initial_release_is_noop(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        ka.release("idle")
        k32.SetThreadExecutionState.assert_not_called()

    def test_disabled_never_calls(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(False, kernel32=k32)
        ka.update(True, "job in flight")
        ka.release("shutdown")
        k32.SetThreadExecutionState.assert_not_called()
        self.assertFalse(ka.enabled)
        self.assertFalse(ka.unsupported)

    def test_forced_on_without_kernel32_off_windows_is_unsupported_noop(self) -> None:
        ka = runner._KeepAwake(True, os_name="posix")
        self.assertFalse(ka.enabled)
        self.assertTrue(ka.unsupported)
        ka.update(True, "job in flight")  # must not touch ctypes.windll / raise
        self.assertFalse(ka.held)

    def test_failure_warns_once_and_retries(self) -> None:
        k32 = _mock_kernel32(return_value=0)
        ka = runner._KeepAwake(True, kernel32=k32)
        with self.assertLogs("asr-runner", level="WARNING") as cm:
            ka.update(True, "job in flight")
            ka.update(True, "job in flight")
            ka.update(True, "claimable pending work")
        warnings = [r for r in cm.records if r.levelname == "WARNING"]
        self.assertEqual(len(warnings), 1)
        self.assertIn("keep-awake acquire failed", warnings[0].getMessage())
        self.assertEqual(k32.SetThreadExecutionState.call_count, 3)  # retried each poll
        self.assertFalse(ka.held)

        # Recovery: next attempt succeeds → state tracked + INFO transition.
        k32.SetThreadExecutionState.return_value = 1
        with self.assertLogs("asr-runner", level="INFO") as cm:
            ka.update(True, "job in flight")
        self.assertTrue(ka.held)
        self.assertIn("keep-awake acquired", "\n".join(cm.output))

    def test_exception_from_kernel32_is_treated_as_failure(self) -> None:
        k32 = mock.MagicMock()
        k32.SetThreadExecutionState.side_effect = OSError("boom")
        ka = runner._KeepAwake(True, kernel32=k32)
        with self.assertLogs("asr-runner", level="WARNING"):
            ka.update(True, "job in flight")  # must not raise
        self.assertFalse(ka.held)

    def test_other_thread_warns(self) -> None:
        import threading

        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        ka.update(True, "job in flight")
        with self.assertLogs("asr-runner", level="WARNING") as cm:
            t = threading.Thread(target=ka.release, args=("idle",))
            t.start()
            t.join()
        self.assertIn("different thread", "\n".join(cm.output))


def _pending_conn(pending: bool | None = None) -> StubConn:
    """A StubConn whose GET /control reports pendingWork, or (None) fails."""
    if pending is None:
        return StubConn({("GET", "/control"): runner._ApiError("connection lost", None, True)})
    return StubConn(control={"pendingWork": pending})


class EvaluateKeepAwakeTests(unittest.TestCase):
    """_evaluate_keep_awake: ask only when it matters; never raises."""

    def test_disabled_runs_no_query(self) -> None:
        conn = _pending_conn()  # any query would raise
        ka = runner._KeepAwake(False, kernel32=_mock_kernel32())
        runner._evaluate_keep_awake(conn, False, False, None, "idle", keep_awake=ka)
        self.assertEqual(conn.calls, [])

    def test_pending_claimable_acquires(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        runner._evaluate_keep_awake(
            _pending_conn(True), False, False, None, "idle", keep_awake=ka
        )
        k32.SetThreadExecutionState.assert_called_once_with(_HOLD)

    def test_pending_but_paused_releases(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        ka.update(True, "job in flight")
        with self.assertLogs("asr-runner", level="INFO") as cm:
            runner._evaluate_keep_awake(
                _pending_conn(True), False, True, None, "idle", keep_awake=ka
            )
        self.assertFalse(ka.held)
        self.assertIn("keep-awake released (reason: idle)", "\n".join(cm.output))

    def test_batch_phase_holds_without_querying(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        conn = _pending_conn()
        with self.assertLogs("asr-runner", level="INFO") as cm:
            runner._evaluate_keep_awake(conn, False, True, 0, "analyze", keep_awake=ka)
        self.assertTrue(ka.held)
        self.assertIn("batch phase=analyze", "\n".join(cm.output))

    def test_in_flight_holds_without_querying(self) -> None:
        ka = runner._KeepAwake(True, kernel32=_mock_kernel32())
        runner._evaluate_keep_awake(_pending_conn(), True, True, 0, "idle", keep_awake=ka)
        self.assertTrue(ka.held)

    def test_query_error_releases_and_does_not_raise(self) -> None:
        k32 = _mock_kernel32()
        ka = runner._KeepAwake(True, kernel32=k32)
        ka.update(True, "claimable pending work")
        conn = _pending_conn()
        with self.assertLogs("asr-runner", level="INFO") as cm:
            runner._evaluate_keep_awake(conn, False, False, None, "idle", keep_awake=ka)
        self.assertFalse(ka.held)
        k32.SetThreadExecutionState.assert_called_with(_RELEASE)
        self.assertIn("released (reason: evaluation failed: connection lost)", "\n".join(cm.output))


class GateGpuInputsTests(unittest.TestCase):
    def test_read_gate_inputs(self) -> None:
        conn = StubConn(control={"paused": True, "runLimit": 4, "phase": "analyze"})
        self.assertEqual(runner._read_gate_inputs(conn), (True, 4, "analyze"))
        self.assertEqual(len(conn.calls), 1)  # one GET /control for all three

    def test_passed_inputs_do_not_reread_control(self) -> None:
        conn = _gate_conn(paused=False, phase="idle")
        provider = _RecordingProvider()
        skip = runner._gate_gpu(conn, provider, (False, None, "analyze"))
        self.assertTrue(skip)
        self.assertEqual(provider.parked, 1)
        self.assertEqual(conn.bodies("GET", "/control"), [])


class _LoopProvider:
    """Minimal provider for driving main(): load() is a no-op and transcribe()
    runs a caller-supplied hook (e.g. to deliver a stop signal mid-job)."""

    def __init__(self, on_transcribe: Any = None) -> None:
        self.on_transcribe = on_transcribe
        self.transcribed = 0

    def load(self) -> None:
        pass

    def capabilities(self) -> set[str]:
        return set()

    def transcribe(self, _audio_path: Any, bias_terms: Any = None, bias_source: Any = None) -> Any:
        self.transcribed += 1
        if self.on_transcribe is not None:
            self.on_transcribe()
        return object()


class _MainLoopHarness(unittest.TestCase):
    """Drives runner.main() for a cycle or two with the control plane
    (StubConn), GPU gate and keep-awake stubbed, so loop-level behaviour
    (heartbeat placement, shutdown) is testable without a server or ML stack."""

    claim_reply: ClassVar[Any] = (200, {"job": None})

    def setUp(self) -> None:
        runner._shutdown.clear()
        runner._transcribe_interruptible = False
        self.addCleanup(runner._shutdown.clear)
        self.conns: list[StubConn] = []
        stack = [
            mock.patch.object(runner, "EARMARK_API_URL", "https://earmark.test"),
            mock.patch.object(runner, "EARMARK_RUNNER_TOKEN", _TOKEN),
            mock.patch.object(runner, "_connect", side_effect=self._new_conn),
            mock.patch.object(runner, "_install_log_ring"),
            mock.patch.object(runner, "_self_report", return_value={}),
            mock.patch.object(runner, "_maybe_self_update", return_value=False),
            mock.patch.object(runner, "_read_gate_inputs", return_value=(False, 0, "idle")),
            mock.patch.object(runner, "_gate_gpu", return_value=False),
            mock.patch.object(runner, "_evaluate_keep_awake"),
            mock.patch.object(runner, "POLL_INTERVAL", 0),
        ]
        for p in stack:
            p.start()
            self.addCleanup(p.stop)

    def _routes(self) -> dict[tuple[str, str], Any]:
        """The server's answers; job-1 is the job the claim hands out."""
        return {
            ("GET", "/info"): (200, {}),
            ("POST", "/heartbeat"): (204, None),
            ("POST", "/claim"): self.claim_reply,
            ("POST", "/jobs/job-1/heartbeat"): (204, None),
            ("POST", "/jobs/job-1/release"): (200, {"released": True}),
            ("POST", "/jobs/job-1/release-transient"): (200, {"status": "pending"}),
            ("POST", "/jobs/job-1/fail"): (204, None),
        }

    def _new_conn(self) -> StubConn:
        conn = StubConn(self._routes())
        self.conns.append(conn)
        return conn

    def _calls(self, method: str | None = None, path: str | None = None) -> list[Any]:
        """Every call made on any handle; with a route, just its bodies."""
        calls = [c for conn in self.conns for c in conn.calls]
        if method is None:
            return calls
        return [b for m, p, b in calls if (m, p) == (method, path)]


_JOB_1: dict[str, str] = {"id": "job-1", "filePath": "Author/Book/01.mp3", "checksum": "abc"}


class GatedRunnerHeartbeatTests(_MainLoopHarness):
    """A budget-gated runner (run_limit=0, `earmark batch` analyze phase or a
    stale coordinator exit) is alive: it must keep stamping the runner-level
    liveness heartbeat every cycle even though it claims nothing."""

    claim_reply = (200, {"job": None, "reason": "run_limit"})  # run_limit=0 → gated

    def test_gated_cycle_still_stamps_liveness_heartbeat(self) -> None:
        cycles = {"n": 0}
        real_claim = runner._claim_job

        def claim_then_stop_after_two(conn: Any) -> Any:
            cycles["n"] += 1
            if cycles["n"] >= 2:
                runner._shutdown.set()
            return real_claim(conn)

        with mock.patch.object(runner, "_make_provider", return_value=_LoopProvider()), \
                mock.patch.object(runner, "_claim_job", side_effect=claim_then_stop_after_two), \
                self.assertLogs(runner.log, level="INFO") as logs:
            runner.main()

        stamps = self._calls("POST", "/heartbeat")
        self.assertEqual(len(stamps), 2, "one liveness stamp per gated poll cycle")
        self.assertEqual(len(self._calls("POST", "/claim")), 2)
        self.assertTrue(any("Run limit reached" in m for m in logs.output))


class GracefulShutdownTests(_MainLoopHarness):
    """A stop signal (SIGTERM / SIGINT / Windows SIGBREAK) mid-job releases the
    job back to pending and main() returns normally (exit 0) — never marks the
    job failed, never exits non-zero (which WinSW's on-failure restart would
    treat as a crash and respawn a second runner)."""

    claim_reply = (200, {"job": _JOB_1})

    def _run_main(self, provider: _LoopProvider) -> None:
        with mock.patch.object(runner, "_make_provider", return_value=provider), \
                mock.patch.object(runner, "_resolve_audio_path") as resolve, \
                mock.patch.object(runner, "_mark_done") as mark_done, \
                mock.patch.object(runner, "_mark_failed") as mark_failed:
            resolve.return_value.exists.return_value = True
            runner.main()  # returning (not raising / sys.exit) == exit status 0
        self.mark_done, self.mark_failed = mark_done, mark_failed

    def test_signal_mid_transcription_releases_job_and_exits_cleanly(self) -> None:
        import signal as _signal

        # SIGINT is what WinSW's stop (CTRL_C_EVENT) delivers; SIGTERM is systemd's.
        for sig in (_signal.SIGINT, _signal.SIGTERM):
            with self.subTest(signal=sig):
                runner._shutdown.clear()
                self.conns.clear()
                self._assert_released_on(sig)

    def test_sigint_handler_is_installed(self) -> None:
        import signal as _signal

        # Not Python's default KeyboardInterrupt handler, which would exit non-zero.
        self.assertIs(_signal.getsignal(_signal.SIGINT), runner._handle_signal)

    def _assert_released_on(self, sig: int) -> None:
        provider = _LoopProvider(on_transcribe=lambda: runner._handle_signal(sig, None))
        self._run_main(provider)

        self.assertEqual(provider.transcribed, 1)
        self.mark_done.assert_not_called()
        self.mark_failed.assert_not_called()
        # POST /release refunds the attempt server-side (CONTRACT §2.12).
        release = self._calls("POST", "/jobs/job-1/release")
        self.assertEqual(release, [{"runner": "runner-under-test"}], self._calls())
        self.assertFalse(runner._transcribe_interruptible)

    def test_stop_requested_before_transcribe_releases_without_running(self) -> None:
        provider = _LoopProvider()
        real_claim = runner._claim_job

        def claim_then_signal(conn: Any) -> Any:
            job = real_claim(conn)
            runner._shutdown.set()  # signal lands between claim and transcribe
            return job

        with mock.patch.object(runner, "_claim_job", side_effect=claim_then_signal):
            self._run_main(provider)
        self.assertEqual(provider.transcribed, 0)
        self.mark_failed.assert_not_called()
        self.assertEqual(len(self._calls("POST", "/jobs/job-1/release")), 1)


class ShutdownSignalTests(unittest.TestCase):
    def setUp(self) -> None:
        runner._shutdown.clear()
        runner._transcribe_interruptible = False
        self.addCleanup(runner._shutdown.clear)

    def test_windows_sigbreak_is_a_shutdown_signal(self) -> None:
        win = types.SimpleNamespace(SIGTERM=15, SIGINT=2, SIGBREAK=21)
        self.assertEqual(runner._shutdown_signals(win), [15, 2, 21])
        posix = types.SimpleNamespace(SIGTERM=15, SIGINT=2)
        self.assertEqual(runner._shutdown_signals(posix), [15, 2])

    def test_handler_outside_transcription_only_requests_stop(self) -> None:
        runner._handle_signal(2, None)  # must not raise between jobs
        self.assertTrue(runner._shutdown.is_set())

    def test_handler_inside_transcription_raises_once(self) -> None:
        runner._transcribe_interruptible = True
        with self.assertRaises(runner._ShutdownInterrupt):
            runner._handle_signal(15, None)
        self.assertFalse(runner._transcribe_interruptible)
        runner._handle_signal(15, None)  # a second signal does not raise again

    def test_signal_between_window_open_and_check_still_aborts(self) -> None:
        # A signal landing just as the shutdown flag is checked (the race window
        # between "check" and "open the interrupt window") must abort, not let a
        # multi-minute transcription start.
        provider = _LoopProvider()

        class _SignalOnCheck:
            def set(self) -> None:
                pass

            def is_set(self) -> bool:
                runner._handle_signal(15, None)
                return False

        with mock.patch.object(runner, "_shutdown", _SignalOnCheck()), \
                self.assertRaises(runner._ShutdownInterrupt):
            runner._transcribe_interruptibly(provider, Path("x.mp3"), None)
        self.assertEqual(provider.transcribed, 0)
        self.assertFalse(runner._transcribe_interruptible)

    def test_self_update_reexec_exit_code_unchanged(self) -> None:
        self.assertEqual(runner._REEXEC_RESTART_EXIT_CODE, 75)


if __name__ == "__main__":
    unittest.main(verbosity=2)


# ── Embedded ASIN tag + ASR provenance (CONTRACT §1.6, §1.9) ───────────────────
class EmbeddedASINTests(unittest.TestCase):
    """_extract_embedded_asin reads the ASIN tag from ffprobe JSON."""

    def test_m4b_freeform_atom(self) -> None:
        # ffprobe on an MP4/M4B: a freeform ----:com.apple.iTunes:ASIN atom.
        probe = {"format": {"tags": {"title": "Children of Dune",
                                     "----:com.apple.iTunes:ASIN": "B002V57VRC"}}}
        self.assertEqual(runner._extract_embedded_asin(probe), "B002V57VRC")

    def test_libation_audible_asin_lowercase_value(self) -> None:
        probe = {"format": {"tags": {"AUDIBLE_ASIN": " b08g9prs1k "}}}
        self.assertEqual(runner._extract_embedded_asin(probe), "B08G9PRS1K")

    def test_mp3_txxx_lowercase_key(self) -> None:
        # ffprobe on an MP3: an ID3 TXXX frame surfaces under its description.
        probe = {"format": {"tags": {"asin": "059341635X"}}}
        self.assertEqual(runner._extract_embedded_asin(probe), "059341635X")

    def test_stream_tags_fallback(self) -> None:
        probe = {"format": {"tags": {}}, "streams": [{"tags": {"ASIN": "B002V57VRC"}}]}
        self.assertEqual(runner._extract_embedded_asin(probe), "B002V57VRC")

    def test_junk_values_rejected(self) -> None:
        for junk in ("N/A", "Children of Dune", "https://audible.com/pd/B002V57VRC", "", "B0SHORT"):
            probe = {"format": {"tags": {"ASIN": junk}}}
            self.assertIsNone(runner._extract_embedded_asin(probe), junk)

    def test_unrelated_tags_ignored(self) -> None:
        probe = {"format": {"tags": {"comment": "B002V57VRC", "isbn": "9780593135204"}}}
        self.assertIsNone(runner._extract_embedded_asin(probe))

    def test_no_tags(self) -> None:
        self.assertIsNone(runner._extract_embedded_asin({}))
        self.assertIsNone(runner._extract_embedded_asin({"format": {}, "streams": [{}]}))

    def test_audio_probe_reports_asin(self) -> None:
        import json as _json
        fake = mock.MagicMock()
        fake.stdout = _json.dumps({
            "streams": [{"channels": 2, "sample_rate": "44100", "codec_name": "aac"}],
            "format": {"format_name": "mov,mp4,m4a,3gp,3g2,mj2", "duration": "60",
                       "size": "10", "tags": {"----:com.apple.iTunes:ASIN": "B002V57VRC"}},
        })
        with mock.patch.object(runner.subprocess, "run", return_value=fake):
            probe = runner._audio_probe(Path("/fake/book.m4b"))
        self.assertEqual(probe["embedded_asin"], "B002V57VRC")


class ModelSHA256Tests(unittest.TestCase):
    """_file_sha256 streams the model file and hashes it once per process."""

    def setUp(self) -> None:
        runner._SHA256_CACHE.clear()

    def tearDown(self) -> None:
        runner._SHA256_CACHE.clear()

    def test_hash_matches_and_is_cached(self) -> None:
        import hashlib as _hashlib
        data = os.urandom(3 * 1024 + 7)
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / "model.nemo"
            p.write_bytes(data)
            with mock.patch.object(runner, "_SHA256_BLOCK", 1024):  # force several blocks
                first = runner._file_sha256(p)
            self.assertEqual(first, _hashlib.sha256(data).hexdigest())
            # Second call must not re-read the (multi-GB in production) file.
            with mock.patch("builtins.open", side_effect=AssertionError("re-read")) as m:
                again = runner._file_sha256(p)
            self.assertEqual(again, first)
            m.assert_not_called()

    def test_model_sha256_none_when_unresolvable(self) -> None:
        with mock.patch.object(runner, "_resolve_nemo_path", return_value=None):
            self.assertIsNone(runner._model_sha256("nvidia/parakeet-tdt-1.1b"))

    def test_model_sha256_hashes_resolved_file(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            p = Path(d) / "parakeet-tdt-1.1b.nemo"
            p.write_bytes(b"weights")
            with mock.patch.object(runner, "_resolve_nemo_path", return_value=p):
                import hashlib as _hashlib
                self.assertEqual(runner._model_sha256("m"), _hashlib.sha256(b"weights").hexdigest())


class ProvenanceRunnerVersionTests(unittest.TestCase):
    """An unknown runner version is written as NULL, never as "unknown"."""

    def test_unknown_is_none(self) -> None:
        for v in ("unknown", "", "  "):
            with mock.patch.object(runner, "RUNNER_VERSION", v):
                self.assertIsNone(runner._provenance_runner_version(), repr(v))

    def test_known_passes_through(self) -> None:
        with mock.patch.object(runner, "RUNNER_VERSION", "v0.41.0"):
            self.assertEqual(runner._provenance_runner_version(), "v0.41.0")


class ResolveNemoPathTests(unittest.TestCase):
    """_resolve_nemo_path asks the HF cache for <name>.nemo, as NeMo does."""

    def _with_hub(self, fn: Any):
        hub = types.ModuleType("huggingface_hub")
        hub.try_to_load_from_cache = fn  # type: ignore[attr-defined]
        return mock.patch.dict(sys.modules, {"huggingface_hub": hub})

    def test_cached_file(self) -> None:
        calls: list[tuple[str, str]] = []

        def fake(repo_id: str, filename: str) -> str:
            calls.append((repo_id, filename))
            return "/cache/models--nvidia--parakeet-tdt-1.1b/snapshots/x/parakeet-tdt-1.1b.nemo"

        with self._with_hub(fake):
            p = runner._resolve_nemo_path("nvidia/parakeet-tdt-1.1b")
        self.assertEqual(calls, [("nvidia/parakeet-tdt-1.1b", "parakeet-tdt-1.1b.nemo")])
        self.assertEqual(p, Path("/cache/models--nvidia--parakeet-tdt-1.1b/snapshots/x/parakeet-tdt-1.1b.nemo"))

    def test_not_cached_or_sentinel(self) -> None:
        for ret in (None, object()):
            with self._with_hub(lambda repo_id, filename, r=ret: r):
                self.assertIsNone(runner._resolve_nemo_path("nvidia/parakeet-tdt-1.1b"))

    def test_lookup_error(self) -> None:
        def boom(repo_id: str, filename: str) -> str:
            raise ValueError("bad repo id")

        with self._with_hub(boom):
            self.assertIsNone(runner._resolve_nemo_path("nvidia/parakeet-tdt-1.1b"))


# ── Hardening: transient vs permanent failures, retry, resume, mid-job yield ──
# (CONTRACT §1.3 "Transient vs permanent failures" / "Resume checkpoints".)


def _api_down(message: str = "transport error: connection refused") -> Exception:
    """A transient control-plane failure (TRANSIENT_DB)."""
    return runner._ApiError(message, None, True)


def _api_bad_request(message: str = "HTTP 422") -> Exception:
    """A permanent control-plane failure: the request itself is bad."""
    return runner._ApiError(message, 422, False)


class ClassifyFailureTests(unittest.TestCase):
    def _classify(self, exc: BaseException, reachable: bool = True) -> str | None:
        with mock.patch.object(runner, "_books_share_reachable", return_value=reachable):
            return runner._classify_failure(exc)

    def test_control_plane_errors_follow_the_api_error(self) -> None:
        self.assertEqual(self._classify(_api_down()), runner.TRANSIENT_DB)
        self.assertIsNone(self._classify(_api_bad_request()))
        # A DB driver's error class name alone is no longer special.
        self.assertIsNone(self._classify(type("OperationalError", (Exception,), {})("x")))

    def test_cuda_oom_by_class_name_or_message(self) -> None:
        oom_cls = type("OutOfMemoryError", (RuntimeError,), {})
        self.assertEqual(self._classify(oom_cls("boom")), runner.TRANSIENT_OOM)
        self.assertEqual(
            self._classify(RuntimeError("CUDA out of memory. Tried to allocate 2.00 GiB")),
            runner.TRANSIENT_OOM,
        )

    def test_subprocess_timeout_is_transient(self) -> None:
        import subprocess as _sp

        self.assertEqual(self._classify(_sp.TimeoutExpired("ffmpeg", 120)), runner.TRANSIENT_TIMEOUT)

    def test_network_oserrors_are_transient_even_on_a_reachable_share(self) -> None:
        import errno as _errno

        for winerror in (53, 59, 64, 67, 1231):
            exc = OSError("network")
            exc.winerror = winerror  # type: ignore[attr-defined]
            with self.subTest(winerror=winerror):
                self.assertEqual(self._classify(exc), runner.TRANSIENT_IO)
        for code in (_errno.ETIMEDOUT, _errno.EHOSTUNREACH, _errno.ECONNRESET, _errno.EIO):
            with self.subTest(errno=code):
                self.assertEqual(self._classify(OSError(code, "x")), runner.TRANSIENT_IO)

    def test_missing_file_is_permanent_only_on_a_reachable_share(self) -> None:
        import errno as _errno

        missing = FileNotFoundError(_errno.ENOENT, "Audio file not found")
        self.assertIsNone(self._classify(missing, reachable=True))
        self.assertEqual(self._classify(missing, reachable=False), runner.TRANSIENT_IO)
        self.assertIsNone(self._classify(PermissionError(_errno.EACCES, "denied"), reachable=True))

    def test_ffmpeg_io_error_is_transient_bad_audio_permanent(self) -> None:
        import subprocess as _sp

        io_err = _sp.CalledProcessError(1, "ffmpeg", stderr="in.m4b: Input/output error\n")
        bad = _sp.CalledProcessError(1, "ffmpeg", stderr="Invalid data found when processing input")
        self.assertEqual(self._classify(io_err), runner.TRANSIENT_IO)
        self.assertIsNone(self._classify(bad, reachable=True))
        self.assertEqual(self._classify(bad, reachable=False), runner.TRANSIENT_IO)

    def test_ffprobe_wrapped_error_follows_the_cause_chain(self) -> None:
        import subprocess as _sp

        cause = _sp.CalledProcessError(1, "ffprobe", stderr="Connection timed out")
        try:
            try:
                raise cause
            except _sp.CalledProcessError as exc:
                raise RuntimeError("ffprobe failed (exit 1)") from exc
        except RuntimeError as wrapped:
            self.assertEqual(self._classify(wrapped), runner.TRANSIENT_IO)

    def test_everything_else_is_permanent(self) -> None:
        for exc in (ValueError("traversal"), RuntimeError("empty hypotheses"), KeyError("x")):
            with self.subTest(exc=exc):
                self.assertIsNone(self._classify(exc, reachable=False))

    def test_failure_message_appends_ffmpeg_stderr(self) -> None:
        import subprocess as _sp

        exc = _sp.CalledProcessError(1, ["ffmpeg"], stderr="line1\nI/O error here\n")
        self.assertIn("I/O error here", runner._failure_message(exc))
        self.assertEqual(runner._failure_message(ValueError("v")), "v")


class BackoffTests(unittest.TestCase):
    def test_exponential_schedule_without_jitter(self) -> None:
        with mock.patch.object(runner, "RETRY_JITTER", 0.0):
            self.assertEqual([runner._backoff_delay(n) for n in (1, 2, 3)], [10.0, 30.0, 90.0])
            self.assertEqual(runner._backoff_delay(9), runner.RETRY_MAX_SECONDS)
            self.assertEqual(runner._backoff_delay(9, cap=600.0), 600.0)

    def test_huge_attempt_counts_and_factors_never_overflow(self) -> None:
        with mock.patch.object(runner, "RETRY_JITTER", 0.0):
            self.assertEqual(runner._backoff_delay(10**9), runner.RETRY_MAX_SECONDS)
            with mock.patch.object(runner, "RETRY_FACTOR", 1e300):
                self.assertEqual(runner._backoff_delay(10**6, cap=600.0), 600.0)

    def test_jitter_stays_within_bounds(self) -> None:
        for _ in range(50):
            d = runner._backoff_delay(2)
            self.assertGreaterEqual(d, 30.0 * (1 - runner.RETRY_JITTER))
            self.assertLessEqual(d, 30.0 * (1 + runner.RETRY_JITTER))


class WithRetriesTests(unittest.TestCase):
    def setUp(self) -> None:
        self.waits: list[float] = []
        patcher = mock.patch.object(runner, "_retry_wait", side_effect=self.waits.append)
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_transient_io_is_retried_with_backoff_then_succeeds(self) -> None:
        import subprocess as _sp

        fn = mock.Mock(side_effect=[_sp.TimeoutExpired("ffmpeg", 1), _sp.TimeoutExpired("ffmpeg", 1), "ok"])
        self.assertEqual(runner._with_retries("t", fn, 1, k=2), "ok")
        self.assertEqual(fn.call_count, 3)
        fn.assert_called_with(1, k=2)
        self.assertEqual(len(self.waits), 2)
        self.assertLess(self.waits[0], self.waits[1])

    def test_io_budget_is_bounded(self) -> None:
        import subprocess as _sp

        fn = mock.Mock(side_effect=_sp.TimeoutExpired("ffmpeg", 1))
        with self.assertRaises(_sp.TimeoutExpired):
            runner._with_retries("t", fn)
        self.assertEqual(fn.call_count, runner.RETRY_IO_ATTEMPTS + 1)

    def test_oom_frees_cuda_memory_and_retries_without_sleeping(self) -> None:
        oom = RuntimeError("CUDA out of memory")
        fn = mock.Mock(side_effect=[oom, oom, oom])
        with mock.patch.object(runner, "_free_cuda_memory") as free, self.assertRaises(RuntimeError):
            runner._with_retries("t", fn)
        self.assertEqual(fn.call_count, runner.RETRY_OOM_ATTEMPTS + 1)
        self.assertEqual(free.call_count, runner.RETRY_OOM_ATTEMPTS)
        self.assertEqual(self.waits, [])

    def test_permanent_error_is_not_retried(self) -> None:
        fn = mock.Mock(side_effect=ValueError("bad"))
        with self.assertRaises(ValueError):
            runner._with_retries("t", fn)
        self.assertEqual(fn.call_count, 1)

    def test_control_plane_error_is_left_to_the_caller(self) -> None:
        fn = mock.Mock(side_effect=_api_down("down"))
        with self.assertRaises(runner._ApiError):
            runner._with_retries("t", fn)
        self.assertEqual(fn.call_count, 1)



class RetryWaitTests(unittest.TestCase):
    def test_stop_during_backoff_raises_shutdown(self) -> None:
        runner._shutdown.set()
        self.addCleanup(runner._shutdown.clear)
        with self.assertRaises(runner._ShutdownInterrupt):
            runner._retry_wait(5)

    def test_waits_without_a_stop(self) -> None:
        runner._shutdown.clear()
        runner._retry_wait(0)  # returns normally


class FreeCudaMemoryTests(unittest.TestCase):
    def test_empties_the_cache_when_torch_is_loaded(self) -> None:
        torch = mock.MagicMock()
        torch.cuda.is_available.return_value = True
        with mock.patch.dict(sys.modules, {"torch": torch}):
            runner._free_cuda_memory()
        torch.cuda.empty_cache.assert_called_once()

    def test_noop_without_torch(self) -> None:
        with mock.patch.dict(sys.modules, {"torch": None}):
            runner._free_cuda_memory()  # must not raise or import torch


class FfmpegTimeoutTests(unittest.TestCase):
    def test_timeout_scales_with_audio_and_has_a_floor(self) -> None:
        floor = runner.FFMPEG_TIMEOUT_FLOOR_SECONDS
        self.assertEqual(runner._ffmpeg_timeout(None), floor)
        self.assertEqual(runner._ffmpeg_timeout(10.0), floor)
        self.assertEqual(runner._ffmpeg_timeout(3600.0), runner.FFMPEG_TIMEOUT_FACTOR * 3600.0)

    def test_cut_window_and_downmix_pass_a_timeout(self) -> None:
        with mock.patch.object(runner.subprocess, "run") as run, \
                mock.patch.object(runner.tempfile, "mkstemp", return_value=(99, "/tmp/x.wav")), \
                mock.patch.object(runner.os, "close"):
            runner._cut_window(Path("/fake/a.m4b"), 600.0, 615.0, 1)
            runner._to_mono_wav(Path("/fake/a.m4b"), audio_seconds=800.0)
        self.assertEqual(run.call_args_list[0].kwargs["timeout"], runner._ffmpeg_timeout(615.0))
        self.assertEqual(run.call_args_list[1].kwargs["timeout"], runner._ffmpeg_timeout(800.0))
        self.assertTrue(all(c.kwargs["check"] for c in run.call_args_list))

    def test_ffprobe_passes_a_timeout(self) -> None:
        fake = mock.Mock(stdout='{"format": {"duration": "1"}, "streams": [{}]}', stderr="")
        with mock.patch.object(runner.subprocess, "run", return_value=fake) as run:
            runner._audio_probe(Path("/fake/a.m4b"))
        self.assertEqual(run.call_args.kwargs["timeout"], runner._ffmpeg_timeout(None))

    def test_cut_window_timeout_cleans_up_and_is_transient(self) -> None:
        import subprocess as _sp

        with mock.patch.object(runner.subprocess, "run", side_effect=_sp.TimeoutExpired("ffmpeg", 1)), \
                mock.patch.object(runner.tempfile, "mkstemp", return_value=(99, "/tmp/x.wav")), \
                mock.patch.object(runner.os, "close"), \
                mock.patch.object(runner.os, "unlink") as unlink, \
                self.assertRaises(_sp.TimeoutExpired) as ctx:
            runner._cut_window(Path("/fake/a.m4b"), 0.0, 600.0, 0)
        unlink.assert_called_once_with("/tmp/x.wav")
        self.assertEqual(runner._classify_failure(ctx.exception), runner.TRANSIENT_TIMEOUT)


class _CheckpointDirMixin(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.dir = Path(self._tmp.name) / "ckpt"
        self.dir.mkdir()
        patcher = mock.patch.object(runner, "CHECKPOINT_DIR", self.dir)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.audio = Path(self._tmp.name) / "book.m4b"
        self.audio.write_bytes(b"x" * 100)

    def _ctx(self, job_id: str = "job-a", **kw: Any) -> Any:
        return runner._JobContext(job_id, "/books/A/book.m4b", **kw)


class CheckpointTests(_CheckpointDirMixin):
    def _open(self, ctx: Any) -> Any:
        with mock.patch.object(runner, "_active_job", ctx):
            return runner._open_checkpoint(self.audio)

    def test_save_load_roundtrip_is_atomic(self) -> None:
        ck = self._open(self._ctx())
        words = [{"word": "a", "start": 1.0, "end": 1.2}]
        segs = [{"segment": "a", "start": 1.0, "end": 1.2}]
        ck.save(600.0, 1, words, segs)
        self.assertEqual([p.name for p in self.dir.iterdir()], ["job-job-a.json"])  # no .tmp left
        self.assertEqual(self._open(self._ctx()).load(), (600.0, 1, words, segs))

    def test_fingerprint_change_invalidates(self) -> None:
        self._open(self._ctx()).save(600.0, 1, [], [])
        changes = {
            "ASR_MODEL_ID": "nvidia/other",
            "ASR_COMPUTE_TYPE": "float16",
            "CHUNK_WINDOW_SECONDS": 300.0,
            "CHUNK_OVERLAP_SECONDS": 5.0,
            "RUNNER_VERSION": "v9.9.9",
        }
        for name, value in changes.items():
            with self.subTest(changed=name), mock.patch.object(runner, name, value):
                self.assertIsNone(self._open(self._ctx()).load())
                self.assertFalse((self.dir / "job-job-a.json").exists(), "stale checkpoint deleted")
            self._open(self._ctx()).save(600.0, 1, [], [])
        with mock.patch.object(runner, "_asr_params", return_value={"biasing_alpha": 6.0}):
            self.assertIsNone(self._open(self._ctx()).load(), "asr_params are fingerprinted")
        self._open(self._ctx()).save(600.0, 1, [], [])
        self.assertIsNone(self._open(self._ctx(bias_terms=["Muad'Dib"])).load())
        self._open(self._ctx()).save(600.0, 1, [], [])
        self.audio.write_bytes(b"y" * 101)  # size (and mtime) of the source changed
        self.assertIsNone(self._open(self._ctx()).load())

    def test_corrupt_checkpoint_is_discarded(self) -> None:
        (self.dir / "job-job-a.json").write_text("{not json", encoding="utf-8")
        self.assertIsNone(self._open(self._ctx()).load())
        self.assertFalse((self.dir / "job-job-a.json").exists())

    def test_save_failure_disables_but_never_raises(self) -> None:
        ck = self._open(self._ctx())
        with mock.patch.object(runner.os, "replace", side_effect=OSError("disk full")):
            ck.save(600.0, 1, [], [])
        self.assertFalse(ck.enabled)
        self.assertEqual(list(self.dir.iterdir()), [], "temp file cleaned up")
        ck.save(1200.0, 2, [], [])  # disabled: a no-op

    def test_no_context_or_disabled_means_no_checkpoint(self) -> None:
        self.assertIsNone(self._open(None))
        with mock.patch.object(runner, "CHECKPOINT_DIR", None):
            self.assertIsNone(self._open(self._ctx()))

    def test_job_id_is_sanitised_into_the_file_name(self) -> None:
        self.assertEqual(runner._checkpoint_path("../x\\y").name, "job-.._x_y.json")

    def test_startup_prunes_checkpoints_older_than_seven_days(self) -> None:
        old, new = self.dir / "job-old.json", self.dir / "job-new.json"
        stray = self.dir / "job-old.json.abc.tmp"
        for p in (old, new, stray):
            p.write_text("{}", encoding="utf-8")
        now = 10_000_000.0
        eight_days = 8 * 24 * 3600
        os.utime(old, (now - eight_days, now - eight_days))
        os.utime(stray, (now - eight_days, now - eight_days))
        os.utime(new, (now - 3600, now - 3600))
        runner._init_checkpoint_dir(now=now)
        self.assertEqual(sorted(p.name for p in self.dir.iterdir()), ["job-new.json"])

    def test_uncreatable_dir_disables_resume(self) -> None:
        blocker = Path(self._tmp.name) / "file"
        blocker.write_text("", encoding="utf-8")
        with mock.patch.object(runner, "CHECKPOINT_DIR", blocker / "sub"):
            runner._init_checkpoint_dir()
            self.assertIsNone(runner.CHECKPOINT_DIR)

    def test_default_dir(self) -> None:
        with mock.patch.dict(os.environ, {"PROGRAMDATA": r"C:\ProgramData"}):
            self.assertEqual(
                str(runner._default_checkpoint_dir("nt")).replace("/", "\\"),
                r"C:\ProgramData\earmark-asr\checkpoints",
            )
        self.assertEqual(
            runner._default_checkpoint_dir("posix"), runner.RUNNER_TMP_DIR / "earmark-asr-checkpoints"
        )
        self.assertIsNone(runner._parse_checkpoint_dir("off"))


class _WindowModel:
    """Fake NeMo model: one word at window-relative 1 s per transcribe call,
    named after the clip's window index (the _cut_window stub encodes it)."""

    def __init__(self, fail_on: int | None = None) -> None:
        self.calls: list[int] = []
        self.fail_on = fail_on

    def transcribe(self, paths: list[str], **_kw: Any) -> list[Any]:
        idx = int(Path(paths[0]).stem.rsplit("-", 1)[1])
        self.calls.append(idx)
        if idx == self.fail_on:
            raise ValueError(f"model died on window {idx}")
        w = {"word": f"w{idx}", "start": 1.0, "end": 1.5}
        s = {"segment": f"w{idx}", "start": 1.0, "end": 1.5}
        return [runner._StitchedHypothesis(f"w{idx}", [w], [s])]


class ChunkedResumeAndYieldTests(_CheckpointDirMixin):
    """The per-window hook in _transcribe_chunked: checkpoint after every
    window, resume from it, and yield between windows when the gate closes."""

    DURATION = 2400.0  # four 600 s windows

    def _run(self, model: _WindowModel, ctx: Any) -> Any:
        def cut(_audio: Path, _off: float, _len: float, idx: int) -> Path:
            p = Path(self._tmp.name) / f"clip-{idx}.wav"
            p.write_bytes(b"")
            return p

        with mock.patch.object(runner, "_active_job", ctx), \
                mock.patch.object(runner, "_cut_window", side_effect=cut):
            hyps, n = runner._transcribe_chunked(model, self.audio, self.DURATION)
        return [w["word"] for w in hyps[0].timestamp["word"]], n

    def test_resume_skips_finished_windows_and_matches_a_full_run(self) -> None:
        full, _ = self._run(_WindowModel(), None)

        with self.assertRaises(ValueError):
            self._run(_WindowModel(fail_on=2), self._ctx())
        model = _WindowModel()
        words, n = self._run(model, self._ctx())
        self.assertEqual(model.calls, [2, 3], "windows 0-1 came from the checkpoint")
        self.assertEqual(words, full)
        self.assertEqual(n, 4)

    def test_checkpoint_is_written_after_every_window(self) -> None:
        saves: list[tuple[float, int]] = []
        real = runner._Checkpoint.save

        def spy(ck: Any, off: float, idx: int, w: Any, s: Any) -> None:
            saves.append((off, idx))
            real(ck, off, idx, w, s)

        with mock.patch.object(runner._Checkpoint, "save", spy):
            self._run(_WindowModel(), self._ctx())
        self.assertEqual(saves, [(600.0, 1), (1200.0, 2), (1800.0, 3), (2400.0, 4)])

    def test_yield_between_windows_after_the_checkpoint(self) -> None:
        asked: list[int] = []

        def should_yield() -> str | None:
            asked.append(1)
            return "phase=analyze" if len(asked) == 2 else None

        model = _WindowModel()
        with self.assertRaises(runner._YieldInterrupt):
            self._run(model, self._ctx(should_yield=should_yield))
        self.assertEqual(model.calls, [0, 1], "at most the in-flight window is lost")
        resumed = self._open_state()
        self.assertEqual(resumed[:2], (1200.0, 2))

        model2 = _WindowModel()
        self._run(model2, self._ctx(should_yield=lambda: None))
        self.assertEqual(model2.calls, [2, 3])

    def test_no_yield_check_after_the_last_window(self) -> None:
        asked: list[int] = []
        self._run(_WindowModel(), self._ctx(should_yield=lambda: asked.append(1)))
        self.assertEqual(len(asked), 3)

    def test_failing_yield_check_keeps_working(self) -> None:
        def boom() -> str:
            raise _api_down("conn dead")

        words, _ = self._run(_WindowModel(), self._ctx(should_yield=boom))
        self.assertEqual(len(words), 4)

    def test_window_oom_is_retried_in_place(self) -> None:
        model = _WindowModel()
        real = model.transcribe
        state = {"oom": True}

        def flaky(paths: list[str], **kw: Any) -> list[Any]:
            if state["oom"] and paths[0].endswith("clip-1.wav"):
                state["oom"] = False
                raise RuntimeError("CUDA out of memory")
            return real(paths, **kw)

        model.transcribe = flaky  # type: ignore[method-assign]
        with mock.patch.object(runner, "_free_cuda_memory") as free:
            words, _ = self._run(model, self._ctx())
        free.assert_called_once()
        self.assertEqual(words, ["w0", "w1", "w2", "w3"])

    def test_chunked_job_stops_at_the_next_window(self) -> None:
        ctx = self._ctx()
        ctx.claim_lost.set()
        model = _WindowModel()
        with self.assertRaises(runner._ClaimLost):
            self._run(model, ctx)
        self.assertEqual(model.calls, [0])
    def test_no_yield_without_a_checkpoint(self) -> None:
        with mock.patch.object(runner, "CHECKPOINT_DIR", None):
            words, _ = self._run(_WindowModel(), self._ctx(should_yield=lambda: "phase=analyze"))
        self.assertEqual(len(words), 4, "the job finishes instead of throwing windows away")

    def _open_state(self) -> Any:
        with mock.patch.object(runner, "_active_job", self._ctx()):
            return runner._open_checkpoint(self.audio).load()


class MidJobParkReasonTests(unittest.TestCase):
    def test_mid_job_park_reason(self) -> None:
        for control, want in (
            ({"paused": False, "phase": "analyze"}, "phase=analyze"),
            ({"paused": True, "phase": "idle"}, "paused"),
            ({"paused": False, "phase": "transcribe"}, None),
            # gpu-arbiter's retired yield flag no longer parks the runner.
            ({"paused": False, "phase": "idle", "arbiterYield": True}, None),
        ):
            with self.subTest(control=control):
                self.assertEqual(runner._mid_job_park_reason(StubConn(control=control)), want)

    def test_a_failed_control_read_keeps_going(self) -> None:
        conn = StubConn({("GET", "/control"): _api_down()})
        self.assertIsNone(runner._mid_job_park_reason(conn))


def _job_conn(**routes: Any) -> StubConn:
    """A StubConn for job-1's write routes: keyword `release_transient`,
    `release`, `fail`, `complete` → a reply, an exception or a list of them
    (consumed in order)."""
    conn = StubConn()
    for name, reply in routes.items():
        path = "/jobs/job-1/" + name.replace("_", "-")
        if isinstance(reply, list):
            replies = list(reply)

            def answer(_body: Any, replies: list[Any] = replies) -> Any:
                return replies.pop(0) if len(replies) > 1 else replies[0]

            conn.routes[("POST", path)] = answer
        else:
            conn.routes[("POST", path)] = reply
    return conn


class ReleaseTransientTests(unittest.TestCase):
    def test_sends_the_error_and_logs_the_new_status(self) -> None:
        conn = _job_conn(release_transient=(200, {"status": "failed"}))
        with self.assertLogs(runner.log, level="WARNING") as logs:
            runner._release_job_transient(conn, "job-1", "transient io error: share gone")
        # The server keeps the attempt (no refund) and fails the job at the cap.
        self.assertEqual(conn.bodies("POST", "/jobs/job-1/release-transient"),
                         [{"runner": "runner-under-test", "error": "transient io error: share gone"}])
        self.assertIn("now failed", "\n".join(logs.output))

    def test_retries_once_then_logs(self) -> None:
        conn = _job_conn(release_transient=[_api_down(), (200, {"status": "pending"})])
        runner._release_job_transient(conn, "job-1", "x")
        self.assertEqual(len(conn.bodies("POST", "/jobs/job-1/release-transient")), 2)
        both_fail = _job_conn(release_transient=_api_down())
        with self.assertLogs(runner.log, level="ERROR"):
            runner._release_job_transient(both_fail, "job-1", "x")  # never raises
        self.assertEqual(len(both_fail.bodies("POST", "/jobs/job-1/release-transient")), 2)


class MarkDoneRetryTests(unittest.TestCase):
    def setUp(self) -> None:
        p = mock.patch.object(runner, "_retry_wait", return_value=None)
        p.start()
        self.addCleanup(p.stop)
        self.result = {
            "language": "en", "duration_seconds": 1.0, "speaker_count": None,
            "segments": [], "raw_text": "",
        }

    def test_retries_a_control_plane_error(self) -> None:
        conn = _job_conn(complete=[_api_down(), (200, {"alreadyDone": False})])
        runner._mark_done_with_retry(conn, "job-1", "f", self.result)
        self.assertEqual(len(conn.bodies("POST", "/jobs/job-1/complete")), 2)

    def test_a_write_that_landed_is_success(self) -> None:
        """The first complete reached the server but its reply was lost: the
        retry answers alreadyDone, which is success, never a failed job."""
        conn = _job_conn(complete=[_api_down(), (200, {"alreadyDone": True})])
        with self.assertLogs(runner.log, level="INFO") as logs:
            runner._mark_done_with_retry(conn, "job-1", "f", self.result)
        self.assertIn("already done", "\n".join(logs.output))

    def test_budget_is_bounded_and_other_errors_are_not_retried(self) -> None:
        conn = _job_conn(complete=_api_down())
        with self.assertRaises(runner._ApiError):
            runner._mark_done_with_retry(conn, "job-1", "f", self.result)
        self.assertEqual(len(conn.bodies("POST", "/jobs/job-1/complete")),
                         runner.RETRY_DB_ATTEMPTS + 1)
        bad = _job_conn(complete=_api_bad_request())
        with self.assertRaises(runner._ApiError):
            runner._mark_done_with_retry(bad, "job-1", "f", self.result)
        self.assertEqual(len(bad.bodies("POST", "/jobs/job-1/complete")), 1)


class HeartbeatLoopTests(unittest.TestCase):
    def test_keeps_stamping_after_a_failed_stamp(self) -> None:
        stop = threading.Event()
        conn = StubConn()
        replies = [_api_down(), (204, None)]
        conn.routes[("POST", "/jobs/job-1/heartbeat")] = (
            lambda _b: replies.pop(0) if len(replies) > 1 else replies[0]
        )

        def stamped() -> bool:
            return len(conn.bodies("POST", "/jobs/job-1/heartbeat")) >= 3

        t = threading.Thread(target=runner._heartbeat_loop,
                             args=(stop, "job-1", 0.001, lambda: conn))
        t.start()
        for _ in range(2000):
            if stamped():
                break
            threading.Event().wait(0.001)
        stop.set()
        t.join(timeout=2)
        self.assertTrue(stamped(), "kept stamping after a failed stamp")
        self.assertFalse(t.is_alive())


class TransientFailureMainLoopTests(_MainLoopHarness):
    """End to end through main(): transient → released (attempt kept) + loop
    backoff; permanent → failed; mid-job yield → released with a refund."""

    claim_reply = (200, {"job": _JOB_1})

    def setUp(self) -> None:
        super().setUp()
        self.claims = 0
        real_claim = runner._claim_job

        def claim_once(conn: Any) -> Any:
            self.claims += 1
            if self.claims > 1:
                runner._shutdown.set()
                return None
            return real_claim(conn)

        for p in (
            mock.patch.object(runner, "_claim_job", side_effect=claim_once),
            mock.patch.object(runner, "_backoff_delay", return_value=0.0),
            mock.patch.object(runner, "_init_checkpoint_dir"),
            mock.patch.object(runner, "_books_share_reachable", return_value=True),
        ):
            p.start()
            self.addCleanup(p.stop)

    def _run(self, on_transcribe: Any) -> tuple[Any, Any, Any]:
        with mock.patch.object(runner, "_make_provider", return_value=_LoopProvider(on_transcribe)), \
                mock.patch.object(runner, "_resolve_audio_path") as resolve, \
                mock.patch.object(runner, "_mark_done") as mark_done, \
                mock.patch.object(runner, "_mark_failed") as mark_failed, \
                mock.patch.object(runner, "_delete_checkpoint") as delete:
            resolve.return_value.exists.return_value = True
            runner.main()
        return mark_done, mark_failed, delete

    def _raise(self, exc: BaseException) -> Any:
        def go() -> None:
            raise exc
        return go

    def test_transient_failure_releases_without_refund_and_backs_off(self) -> None:
        import subprocess as _sp

        mark_done, mark_failed, delete = self._run(self._raise(_sp.TimeoutExpired("ffmpeg", 1)))
        mark_failed.assert_not_called()
        mark_done.assert_not_called()
        delete.assert_not_called()  # the checkpoint is kept for the next claim
        # release-transient keeps the attempt; release (with a refund) is not used.
        self.assertEqual(len(self._calls("POST", "/jobs/job-1/release-transient")), 1)
        self.assertEqual(self._calls("POST", "/jobs/job-1/release"), [])
        runner._backoff_delay.assert_called_with(1, cap=runner.TRANSIENT_BACKOFF_MAX_SECONDS)

    def test_permanent_failure_marks_failed_and_drops_the_checkpoint(self) -> None:
        _done, mark_failed, delete = self._run(self._raise(ValueError("bad audio")))
        mark_failed.assert_called_once()
        self.assertEqual(mark_failed.call_args[0][1:], ("job-1", "bad audio"))
        delete.assert_called_once_with("job-1")
        runner._backoff_delay.assert_not_called()

    def test_mid_job_yield_releases_with_a_refund(self) -> None:
        _done, mark_failed, delete = self._run(self._raise(runner._YieldInterrupt("phase=analyze")))
        mark_failed.assert_not_called()
        delete.assert_not_called()
        self.assertEqual(len(self._calls("POST", "/jobs/job-1/release")), 1)
        self.assertIsNone(runner._active_job)

    def test_success_deletes_the_checkpoint(self) -> None:
        mark_done, mark_failed, delete = self._run(None)
        mark_done.assert_called_once()
        mark_failed.assert_not_called()
        delete.assert_called_once_with("job-1")

    def test_unreachable_share_holds_claims_after_an_io_release(self) -> None:
        import errno as _errno

        self.claims = 0
        runner._books_share_reachable.return_value = False  # type: ignore[attr-defined]
        waits = {"n": 0}

        def stop_after_three(delay: float) -> bool:
            waits["n"] += 1
            if waits["n"] >= 3:
                runner._shutdown.set()
            return runner._shutdown.is_set()

        with mock.patch.object(runner, "_retry_wait"), \
                mock.patch.object(runner._shutdown, "wait", side_effect=stop_after_three):
            self._run(self._raise(OSError(_errno.EHOSTUNREACH, "no route")))
        self.assertEqual(self.claims, 1, "no claim while the share stays down")
    def test_heartbeat_and_gpu_gate_run_while_claims_are_held(self) -> None:
        import errno as _errno

        runner._books_share_reachable.return_value = False  # type: ignore[attr-defined]
        waits = {"n": 0}

        def stop_after_four(_delay: float) -> bool:
            waits["n"] += 1
            if waits["n"] >= 4:
                runner._shutdown.set()
            return runner._shutdown.is_set()

        with mock.patch.object(runner, "_retry_wait"), \
                mock.patch.object(runner._shutdown, "wait", side_effect=stop_after_four):
            self._run(self._raise(OSError(_errno.EHOSTUNREACH, "no route")))
        self.assertEqual(self.claims, 1)
        stamps = self._calls("POST", "/heartbeat")
        self.assertGreaterEqual(len(stamps), 4, "a liveness stamp every held cycle")
        self.assertGreaterEqual(runner._gate_gpu.call_count, 4, "the GPU gate still runs (parks for a game)")

    def test_claims_resume_when_the_share_answers(self) -> None:
        import errno as _errno

        answers = iter([False, True])
        runner._books_share_reachable.side_effect = lambda: next(answers, True)  # type: ignore[attr-defined]
        with mock.patch.object(runner, "_retry_wait"):
            self._run(self._raise(OSError(_errno.EHOSTUNREACH, "no route")))
        self.assertEqual(self.claims, 2, "the second cycle claimed again")


class BooksShareReachableTests(unittest.TestCase):
    def test_needs_a_listable_non_empty_mount(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            empty = root / "mnt"  # a mountpoint left behind by a dropped mount
            empty.mkdir()
            with mock.patch.object(runner, "BOOKS_MOUNT", empty):
                self.assertFalse(runner._books_share_reachable())
            (empty / "Author").mkdir()
            with mock.patch.object(runner, "BOOKS_MOUNT", empty):
                self.assertTrue(runner._books_share_reachable())
            with mock.patch.object(runner, "BOOKS_MOUNT", root / "missing"):
                self.assertFalse(runner._books_share_reachable())


class JobWriteFallbackTests(unittest.TestCase):
    """The job-row writes (_mark_failed, _release_job, _release_job_transient)
    retry once and never raise."""

    def test_mark_failed_retries_once_when_the_write_fails(self) -> None:
        conn = _job_conn(fail=[_api_down(), (204, None)])
        runner._mark_failed(conn, "job-1", "x")
        self.assertEqual(conn.bodies("POST", "/jobs/job-1/fail"),
                         [{"runner": "runner-under-test", "error": "x"}] * 2)

    def test_both_tries_failing_is_logged_not_raised(self) -> None:
        conn = _job_conn(release=_api_down())
        with self.assertLogs(runner.log, level="ERROR"):
            runner._release_job(conn, "job-1")  # must not raise
        self.assertEqual(len(conn.bodies("POST", "/jobs/job-1/release")), 2)


class ShutdownDuringRetryTests(_MainLoopHarness):
    """A stop during _mark_done's retry backoff still releases the job."""

    claim_reply = (200, {"job": _JOB_1})

    def test_release_reaches_the_server(self) -> None:
        def stop_in_backoff(_delay: float) -> None:
            runner._shutdown.set()
            raise runner._ShutdownInterrupt(0)

        with mock.patch.object(runner, "_make_provider", return_value=_LoopProvider()), \
                mock.patch.object(runner, "_resolve_audio_path") as resolve, \
                mock.patch.object(runner, "_mark_done", side_effect=_api_down("gone")), \
                mock.patch.object(runner, "_retry_wait", side_effect=stop_in_backoff), \
                mock.patch.object(runner, "_init_checkpoint_dir"):
            resolve.return_value.exists.return_value = True
            runner.main()
        self.assertEqual(len(self._calls("POST", "/jobs/job-1/release")), 1, "released once")


class ClaimGuardTests(unittest.TestCase):
    result: ClassVar[dict[str, Any]] = {
        "language": "en", "duration_seconds": 1.0, "speaker_count": None,
        "segments": [], "raw_text": "",
    }

    def test_lost_claim_is_not_retried(self) -> None:
        with mock.patch.object(runner, "_mark_done", side_effect=runner._ClaimLost("gone")) as md, \
                self.assertRaises(runner._ClaimLost):
            runner._mark_done_with_retry(StubConn(), "j", "f", self.result)
        md.assert_called_once()


class ClaimLostMainLoopTests(_MainLoopHarness):

    def test_lost_claim_leaves_the_row_and_the_checkpoint(self) -> None:
        claims = [0]

        def claim_once(_conn: Any) -> Any:
            claims[0] += 1
            if claims[0] > 1:
                runner._shutdown.set()
                return None
            return {"id": "job-1", "file_path": "A/B/01.mp3", "checksum": "abc"}

        with mock.patch.object(runner, "_make_provider", return_value=_LoopProvider()), \
                mock.patch.object(runner, "_claim_job", side_effect=claim_once), \
                mock.patch.object(runner, "_resolve_audio_path") as resolve, \
                mock.patch.object(runner, "_mark_done", side_effect=runner._ClaimLost("taken over")), \
                mock.patch.object(runner, "_mark_failed") as mark_failed, \
                mock.patch.object(runner, "_release_job") as release, \
                mock.patch.object(runner, "_delete_checkpoint") as delete, \
                mock.patch.object(runner, "_init_checkpoint_dir"):
            resolve.return_value.exists.return_value = True
            runner.main()
        mark_failed.assert_not_called()
        release.assert_not_called()
        delete.assert_not_called()


class ShareProbeTimeoutTests(unittest.TestCase):
    def test_a_hung_listing_answers_unreachable_without_piling_up_threads(self) -> None:
        gate = threading.Event()
        self.addCleanup(gate.set)
        calls: list[int] = []

        def hang(_path: Any) -> Any:
            calls.append(1)
            gate.wait(5)
            raise OSError("late")

        with mock.patch.object(runner.os, "scandir", side_effect=hang), \
                mock.patch.object(runner, "SHARE_PROBE_TIMEOUT_SECONDS", 0.05), \
                mock.patch.object(runner, "_share_probe", None):
            self.assertFalse(runner._books_share_reachable())
            self.assertFalse(runner._books_share_reachable())
            self.assertEqual(len(calls), 1, "no second probe while the first is hung")
            gate.set()
            runner._share_probe.join(2)  # type: ignore[union-attr]



class ReviewRound3Tests(unittest.TestCase):
    """Checkpoint fingerprint, heartbeat claim loss."""

    def test_fingerprint_covers_checksum_and_model_weights(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            audio = Path(d) / "a.m4b"
            audio.write_bytes(b"x")
            ctx = runner._JobContext("j", "/books/a.m4b", checksum="aaa")
            fp = runner._checkpoint_fingerprint(ctx, audio)
            self.assertEqual(fp["checksum"], "aaa")
            with mock.patch.object(runner, "_ASR_MODEL_SHA256", "w2"):
                self.assertEqual(runner._checkpoint_fingerprint(ctx, audio)["model_sha256"], "w2")
            other = runner._JobContext("j", "/books/a.m4b", checksum="bbb")
            self.assertNotEqual(runner._checkpoint_fingerprint(other, audio), fp)

    def test_lost_claim_stops_the_heartbeat_and_flags_the_job(self) -> None:
        stop = threading.Event()
        ctx = runner._JobContext("job-1", "f")
        with mock.patch.object(runner, "_active_job", ctx), \
                mock.patch.object(runner, "_heartbeat", return_value=None) as hb:
            runner._heartbeat_loop(stop, "job-1", 0.001, StubConn)  # returns by itself
        self.assertEqual(hb.call_count, 1, "no further stamps after a lost claim")
        self.assertTrue(ctx.claim_lost.is_set())



# ── HTTP API transport (EARMARK_API_URL + EARMARK_RUNNER_TOKEN) ────────────────
_TOKEN = "test-runner-token"


class _FakeAPI:
    """A real HTTP server on 127.0.0.1:<random> that records every request and
    answers from `routes`: (method, path) → a list of (status, body) replies,
    consumed in order (the last one repeats). Unrouted → 404. A body is JSON,
    raw bytes (sent as text/html), or (bytes, {header: value}) for a non-JSON
    reply with extra response headers."""

    def __init__(self) -> None:
        self.requests: list[dict[str, Any]] = []
        self.routes: dict[tuple[str, str], list[tuple[int, Any]]] = {}
        api = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def _serve(self) -> None:
                length = int(self.headers.get("Content-Length") or 0)
                raw = self.rfile.read(length) if length else b""
                api.requests.append({
                    "method": self.command,
                    "path": self.path,
                    "headers": {k.lower(): v for k, v in self.headers.items()},
                    "raw": raw,
                    "body": json.loads(raw) if raw else None,
                })
                replies = api.routes.get((self.command, self.path))
                if not replies:
                    status, body = 404, {"error": "not found"}
                else:
                    status, body = replies.pop(0) if len(replies) > 1 else replies[0]
                extra: dict[str, str] = {}
                if isinstance(body, tuple):  # (raw bytes, extra response headers)
                    data, extra = body
                    ctype = "text/x-python"
                elif isinstance(body, bytes):
                    data, ctype = body, "text/html"
                elif body is None:
                    data, ctype = b"", "application/json"
                else:
                    data, ctype = json.dumps(body).encode(), "application/json"
                self.send_response(status)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(data)))
                if 300 <= status < 400:
                    self.send_header("Location", "https://elsewhere.invalid/")
                for name, value in extra.items():
                    self.send_header(name, value)
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_POST = do_PUT = _serve

            def log_message(self, *args: Any) -> None:  # keep test output quiet
                pass

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, args=(0.01,), daemon=True)
        self.thread.start()
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}/"

    def route(self, method: str, path: str, *replies: tuple[int, Any]) -> None:
        self.routes[(method, "/api/v1/asr" + path)] = list(replies)

    def conn(self) -> Any:
        return runner._ApiConn(self.url, _TOKEN, "runner-under-test")

    def last(self) -> dict[str, Any]:
        return self.requests[-1]

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


class _APITestCase(unittest.TestCase):
    def setUp(self) -> None:
        self.api = _FakeAPI()
        self.addCleanup(self.api.close)
        self.conn = self.api.conn()


class TransportConfigTests(unittest.TestCase):
    """Transport config: both → the API, neither → unset (main() refuses to
    start), exactly one or a malformed value → error at import."""

    def test_both_set_returns_the_pair_and_strips_the_trailing_slash(self) -> None:
        url, token = runner._transport_config(
            {"EARMARK_API_URL": " https://earmark.example/ ", "EARMARK_RUNNER_TOKEN": "t"}
        )
        self.assertEqual((url, token), ("https://earmark.example", "t"))

    def test_neither_set_is_unset_not_an_import_error(self) -> None:
        self.assertEqual(runner._transport_config({}), (None, None))
        self.assertEqual(
            runner._transport_config({"EARMARK_API_URL": " ", "EARMARK_RUNNER_TOKEN": ""}),
            (None, None),
        )

    def test_exactly_one_set_is_an_error_that_never_shows_the_token(self) -> None:
        with self.assertRaisesRegex(ValueError, "EARMARK_API_URL is set but EARMARK_RUNNER_TOKEN"):
            runner._transport_config({"EARMARK_API_URL": "https://e.example"})
        with self.assertRaises(ValueError) as cm:
            runner._transport_config({"EARMARK_RUNNER_TOKEN": "s3cret-value"})
        self.assertIn("EARMARK_RUNNER_TOKEN is set but EARMARK_API_URL", str(cm.exception))
        self.assertNotIn("s3cret-value", str(cm.exception))

    def test_userinfo_in_the_url_is_rejected_and_never_echoed(self) -> None:
        for bad in ("https://user:s3cret-pw@e.example", "https://s3cret-pw@e.example/",
                    "user:s3cret-pw@e.example"):
            with self.subTest(url=bad), self.assertRaises(ValueError) as cm:
                runner._transport_config({"EARMARK_API_URL": bad, "EARMARK_RUNNER_TOKEN": "t"})
            self.assertIn("credentials", str(cm.exception))
            self.assertNotIn("s3cret-pw", str(cm.exception))

    def test_non_http_urls_are_rejected(self) -> None:
        for bad in ("file:///etc/passwd", "earmark.example", "ftp://e.example", "https://"):
            with self.subTest(url=bad), self.assertRaisesRegex(ValueError, "EARMARK_API_URL"):
                runner._transport_config({"EARMARK_API_URL": bad, "EARMARK_RUNNER_TOKEN": "t"})

    def test_query_or_fragment_is_rejected_and_never_echoed(self) -> None:
        # base + "/api/v1/asr/claim" would land in the query or fragment: every
        # call a 404/405 (transient) forever, the runner silently never claims.
        for bad in ("https://e.example/?k=s3cret-q", "https://e.example?s3cret-q",
                    "https://e.example/#s3cret-q", "https://e.example/p?", "https://e.example#",
                    "http://e.example/?s3cret-q"):
            with self.subTest(url=bad), self.assertRaises(ValueError) as cm:
                runner._transport_config({"EARMARK_API_URL": bad, "EARMARK_RUNNER_TOKEN": "t",
                                          "EARMARK_API_ALLOW_HTTP": "1"})
            self.assertIn("query", str(cm.exception))
            self.assertNotIn("s3cret-q", str(cm.exception))
            self.assertNotIn("e.example/", str(cm.exception))

    def test_plain_http_needs_the_explicit_opt_in(self) -> None:
        env = {"EARMARK_API_URL": "http://e.example:8081/", "EARMARK_RUNNER_TOKEN": "t"}
        for allow in (None, "", "0", "true", "yes", "2"):
            with self.subTest(allow=allow), self.assertRaises(ValueError) as cm:
                extra = {} if allow is None else {"EARMARK_API_ALLOW_HTTP": allow}
                runner._transport_config({**env, **extra})
            self.assertIn("EARMARK_API_ALLOW_HTTP=1", str(cm.exception))
            self.assertNotIn("e.example", str(cm.exception))
        self.assertEqual(
            runner._transport_config({**env, "EARMARK_API_ALLOW_HTTP": " 1 "}),
            ("http://e.example:8081", "t"),
        )
        # https never needs it.
        self.assertEqual(
            runner._transport_config({"EARMARK_API_URL": "https://e.example", "EARMARK_RUNNER_TOKEN": "t"}),
            ("https://e.example", "t"),
        )

    def test_unsendable_token_is_rejected_and_never_echoed(self) -> None:
        for bad in ("s3cret tok", "s3cret\ttok", "s3cret\r\nX-Evil: 1", "s3cret\x00tok",
                    "s3cret\x7ftok", "s3cret-tök", "s3cret\u2028tok"):
            with self.subTest(token=bad), self.assertRaises(ValueError) as cm:
                runner._transport_config({"EARMARK_API_URL": "https://e.example",
                                          "EARMARK_RUNNER_TOKEN": bad})
            self.assertIn("EARMARK_RUNNER_TOKEN", str(cm.exception))
            self.assertNotIn("s3cret", str(cm.exception))
        # Surrounding whitespace is trimmed, every printable ASCII character kept.
        printable = "".join(chr(c) for c in range(0x21, 0x7F))
        self.assertEqual(
            runner._transport_config({"EARMARK_API_URL": "https://e.example",
                                      "EARMARK_RUNNER_TOKEN": f" {printable}\n"}),
            ("https://e.example", printable),
        )

    def test_module_imports_with_the_transport_unset(self) -> None:
        # The test process imported runner with neither variable set.
        self.assertIsNone(runner.EARMARK_API_URL)
        self.assertIsNone(runner.EARMARK_RUNNER_TOKEN)

    def test_connect_returns_an_api_conn(self) -> None:
        with mock.patch.object(runner, "EARMARK_API_URL", "https://e.example"), \
                mock.patch.object(runner, "EARMARK_RUNNER_TOKEN", _TOKEN):
            conn = runner._connect()
        self.assertIsInstance(conn, runner._ApiConn)
        self.assertEqual(conn.identity, runner.RUNNER_IDENTITY)
        self.assertNotIn(_TOKEN, repr(conn))

    def test_connect_refuses_an_unset_transport(self) -> None:
        for url, token in ((None, None), ("https://e.example", None), (None, _TOKEN)):
            with self.subTest(url=url, token=token), \
                    mock.patch.object(runner, "EARMARK_API_URL", url), \
                    mock.patch.object(runner, "EARMARK_RUNNER_TOKEN", token), \
                    self.assertRaises(SystemExit) as cm:
                runner._connect()
            self.assertIn("EARMARK_API_URL", str(cm.exception.code))
            self.assertIn("EARMARK_RUNNER_TOKEN", str(cm.exception.code))

    def test_main_fails_fast_without_the_transport(self) -> None:
        # Before anything else: no provider load, no log ring, no connection.
        with mock.patch.object(runner, "EARMARK_API_URL", None), \
                mock.patch.object(runner, "EARMARK_RUNNER_TOKEN", None), \
                mock.patch.object(runner, "_make_provider") as make, \
                mock.patch.object(runner, "_install_log_ring") as ring, \
                mock.patch.object(runner, "_connect") as connect, \
                self.assertRaises(SystemExit) as cm:
            runner.main()
        msg = str(cm.exception.code)
        self.assertIn("EARMARK_API_URL", msg)
        self.assertIn("EARMARK_RUNNER_TOKEN", msg)
        make.assert_not_called()
        ring.assert_not_called()
        connect.assert_not_called()

    def test_startup_import_and_self_check(self) -> None:
        import subprocess as _sp

        base = {k: v for k, v in os.environ.items()
                if k not in ("DATABASE_URL", "EARMARK_API_URL", "EARMARK_RUNNER_TOKEN",
                             "EARMARK_API_ALLOW_HTTP")}

        def run(args: list[str], **env: str) -> Any:
            return _sp.run(
                [sys.executable, *args], capture_output=True, text=True,
                env={**base, **env}, timeout=60, check=False,
            )

        def self_check(**env: str) -> Any:
            return run([str(_RUNNER_PATH), "--self-check"], **env)

        # A bare import needs neither variable, and no psycopg2 (nothing is
        # stubbed in the subprocess).
        imp = run(["-c", "import runner; print(runner.EARMARK_API_URL)"],
                  PYTHONPATH=str(_RUNNER_PATH.parent))
        self.assertEqual(imp.returncode, 0, imp.stderr)
        self.assertEqual(imp.stdout.strip(), "None")
        # Starting without the transport fails, naming both variables.
        neither = self_check()
        self.assertNotEqual(neither.returncode, 0)
        self.assertIn("EARMARK_API_URL", neither.stderr)
        self.assertIn("EARMARK_RUNNER_TOKEN", neither.stderr)
        # DATABASE_URL is not a substitute.
        self.assertNotEqual(self_check(DATABASE_URL="postgres://t@h/t").returncode, 0)
        one = self_check(EARMARK_API_URL="https://e.example")
        self.assertNotEqual(one.returncode, 0)
        self.assertIn("EARMARK_RUNNER_TOKEN", one.stderr)
        both = self_check(EARMARK_API_URL="https://e.example", EARMARK_RUNNER_TOKEN="t")
        self.assertEqual(both.returncode, 0, both.stderr)
        # http:// fails startup without the opt-in, never echoing the URL.
        plain = self_check(EARMARK_API_URL="http://e.example/s3cret-path", EARMARK_RUNNER_TOKEN="t")
        self.assertNotEqual(plain.returncode, 0)
        self.assertIn("EARMARK_API_ALLOW_HTTP", plain.stderr)
        self.assertNotIn("s3cret-path", plain.stderr)
        self.assertEqual(self_check(EARMARK_API_URL="http://e.example", EARMARK_RUNNER_TOKEN="t",
                                    EARMARK_API_ALLOW_HTTP="1").returncode, 0)
        bad_token = self_check(EARMARK_API_URL="https://e.example", EARMARK_RUNNER_TOKEN="s3cret tok")
        self.assertNotEqual(bad_token.returncode, 0)
        self.assertNotIn("s3cret", bad_token.stderr)


class ApiRequestTests(_APITestCase):
    def test_bearer_and_user_agent_are_sent(self) -> None:
        self.api.route("POST", "/heartbeat", (204, None))
        with mock.patch.object(runner, "_gpu_stats", return_value=None):
            runner._runner_heartbeat(self.conn)
        req = self.api.last()
        self.assertEqual(req["path"], "/api/v1/asr/heartbeat")
        self.assertEqual(req["headers"]["authorization"], f"Bearer {_TOKEN}")
        self.assertEqual(
            req["headers"]["user-agent"], f"earmark-asr-runner/{runner.RUNNER_VERSION}"
        )
        self.assertEqual(req["headers"]["content-type"], "application/json")
        # The version, plus the self-report (SelfReportHeartbeatTests).
        self.assertEqual(req["body"]["version"], runner.RUNNER_VERSION)
        self.assertEqual(req["body"]["runner"], runner.RUNNER_IDENTITY)

    def test_trailing_slash_base_url_builds_clean_paths(self) -> None:
        self.assertTrue(self.api.url.endswith("/"))
        self.api.route("PUT", "/gpu-parked", (204, None))
        runner._stamp_gpu_parked(self.conn, True)
        self.assertEqual(self.api.last()["path"], "/api/v1/asr/gpu-parked")
        self.assertEqual(self.api.last()["method"], "PUT")
        self.assertEqual(self.api.last()["body"], {"parked": True})

    def test_update_state_put(self) -> None:
        self.api.route("PUT", "/update-state", (204, None))
        runner._set_update_state(self.conn, runner.UPDATE_STATE_FAILED, "boom")
        self.assertEqual(self.api.last()["body"], {"state": "failed", "error": "boom"})

    def test_update_state_put_carries_the_target(self) -> None:
        # The optional additive `version` field scopes the write to the target
        # (a 204 either way); omitted when there is none, like older runners.
        self.api.route("PUT", "/update-state", (204, None))
        runner._set_update_state(
            self.conn, runner.UPDATE_STATE_UPDATING, None, "v1.0.0"
        )
        self.assertEqual(
            self.api.last()["body"],
            {"state": "updating", "error": None, "version": "v1.0.0"},
        )

    def test_status_errors_classify_by_code_not_body(self) -> None:
        # Permanent ONLY when the request itself is bad (400/413/422).
        # Everything else — a redirect (never followed), auth, a
        # missing/unsupported route mid-rollout, 5xx — is TRANSIENT_DB: the
        # control plane is unavailable, the job is not at fault.
        html = b"<html><body>Bad Gateway</body></html>"  # a reverse proxy's custom error page
        cases = [
            (502, html, runner.TRANSIENT_DB),
            (503, {"error": "runner API token not configured"}, runner.TRANSIENT_DB),
            (504, html, runner.TRANSIENT_DB),
            (500, {"error": "db"}, runner.TRANSIENT_DB),
            (429, None, runner.TRANSIENT_DB),
            (408, None, runner.TRANSIENT_DB),
            (401, {"error": "unauthorized"}, runner.TRANSIENT_DB),
            (403, html, runner.TRANSIENT_DB),
            (404, {"error": "not found"}, runner.TRANSIENT_DB),
            (405, None, runner.TRANSIENT_DB),
            (409, {"error": "conflict"}, runner.TRANSIENT_DB),
            (400, {"error": "bad"}, None),
            (413, html, None),
            (422, {"error": "invalid input syntax"}, None),
            (308, b"", runner.TRANSIENT_DB),  # a redirect is never followed
            (301, b"", runner.TRANSIENT_DB),
            (302, b"", runner.TRANSIENT_DB),
        ]
        for status, body, kind in cases:
            with self.subTest(status=status):
                self.api.route("GET", "/control", (status, body))
                with self.assertRaises(runner._ApiError) as cm:
                    self.conn.request("GET", "/control")
                self.assertEqual(cm.exception.status, status)
                self.assertIn(f"HTTP {status}", str(cm.exception))
                self.assertEqual(runner._classify_failure(cm.exception), kind)

    def test_auth_failures_name_both_token_variables(self) -> None:
        for status in (401, 503):
            with self.subTest(status=status):
                runner._api_hint_logged.clear()
                self.api.route("GET", "/jobs/j1", (status, {"error": "x"}))
                with self.assertLogs(runner.log, "WARNING") as logs, \
                        self.assertRaises(runner._ApiError) as cm:
                    self.conn.request("GET", "/jobs/j1")
                for text in (str(cm.exception), "\n".join(logs.output)):
                    self.assertIn("EARMARK_RUNNER_TOKEN", text)
                    self.assertIn("RUNNER_API_TOKEN", text)
                    self.assertNotIn(_TOKEN, text)

    def test_transport_failures_are_transient_db(self) -> None:
        with socket.socket() as s:  # a port nothing listens on
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        dead = runner._ApiConn(f"http://127.0.0.1:{port}", _TOKEN, "r")
        with self.assertRaises(runner._ApiError) as cm:
            dead.request("GET", "/jobs/j1")
        self.assertIsNone(cm.exception.status)
        self.assertTrue(cm.exception.transient)
        self.assertEqual(runner._classify_failure(cm.exception), runner.TRANSIENT_DB)
        # Wrapped further up (as the main loop sees it), still TRANSIENT_DB —
        # and never routed to the books-share probe for the inner URLError.
        try:
            try:
                raise cm.exception
            except runner._ApiError as inner:
                raise RuntimeError("mark done failed") from inner
        except RuntimeError as outer:
            with mock.patch.object(runner, "_books_share_reachable") as probe:
                self.assertEqual(runner._classify_failure(outer), runner.TRANSIENT_DB)
            probe.assert_not_called()

    def test_timeouts_are_transient_db(self) -> None:
        class _Slow(http.server.BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                threading.Event().wait(1.0)

            def log_message(self, *args: Any) -> None:
                pass

        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _Slow)
        threading.Thread(target=srv.serve_forever, args=(0.01,), daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        conn = runner._ApiConn(f"http://127.0.0.1:{srv.server_address[1]}", _TOKEN, "r")
        with self.assertRaises(runner._ApiError) as cm:
            conn.request("GET", "/control", timeout=0.2)
        self.assertEqual(runner._classify_failure(cm.exception), runner.TRANSIENT_DB)

    def test_unreadable_2xx_body_is_transient(self) -> None:
        self.api.route("GET", "/jobs/j1", (200, b"<html>truncated"))
        with self.assertRaises(runner._ApiError) as cm:
            self.conn.request("GET", "/jobs/j1")
        self.assertTrue(cm.exception.transient)

    def test_allowed_statuses_are_returned_not_raised(self) -> None:
        self.api.route("GET", "/jobs/j1", (200, {"id": "j1", "status": "done"}))
        self.assertEqual(self.conn.request("GET", "/jobs/j1"), (200, {"id": "j1", "status": "done"}))
        self.api.route("GET", "/jobs/j2", (404, {"error": "not found"}))
        self.assertEqual(self.conn.request("GET", "/jobs/j2", allow=(404,))[0], 404)

    def test_environment_proxies_are_ignored(self) -> None:
        # The bearer token must never travel through a proxy: with a (dead)
        # proxy in the environment, the request still goes straight to the API.
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            dead = f"http://127.0.0.1:{s.getsockname()[1]}"
        env = {"http_proxy": dead, "https_proxy": dead, "HTTP_PROXY": dead,
               "HTTPS_PROXY": dead, "no_proxy": "", "NO_PROXY": ""}
        self.api.route("GET", "/jobs/j1", (200, {"id": "j1", "status": "claimed"}))
        with mock.patch.dict(os.environ, env):
            conn = self.api.conn()  # proxies are read when the opener is built
            self.assertEqual(conn.request("GET", "/jobs/j1")[1]["status"], "claimed")
        self.assertEqual(len(self.api.requests), 1)

    def test_ssl_context_is_built_once_and_lazily(self) -> None:
        import ssl as _ssl

        with mock.patch.object(runner, "_api_ssl_context_cache", []), \
                mock.patch.object(runner.ssl, "create_default_context",
                                  wraps=_ssl.create_default_context) as cdc:
            for _ in range(3):
                runner._ApiConn("https://e.example", _TOKEN, "r")
            self.assertEqual(cdc.call_count, 1)

    def test_conn_has_no_db_cursor(self) -> None:
        self.assertFalse(hasattr(self.conn, "cursor"))


class ApiControlTests(_APITestCase):
    CONTROL: ClassVar[dict[str, Any]] = {
        "paused": True, "runLimit": 3, "phase": "analyze",
        "pendingWork": True, "desiredRunnerVersion": "v9.9.9", "runnerUpdateState": "requested",
        "gpuParked": None, "futureField": {"ignored": True},
    }

    def test_gate_inputs_come_from_one_control_read(self) -> None:
        self.api.route("GET", "/control", (200, self.CONTROL))
        self.assertEqual(runner._read_gate_inputs(self.conn), (True, 3, "analyze"))
        self.assertEqual(len(self.api.requests), 1)
        self.assertEqual(self.api.last()["method"], "GET")
        self.assertIsNone(self.api.last()["body"])
        self.assertTrue(runner._pending_work_exists(self.conn))

    def test_update_source_values(self) -> None:
        # desiredRunnerVersionSource (migration 00021) is informational: the
        # two owners pass through, anything else — absent (an older server),
        # null, an unknown token — is None.
        for value, want in (("follow", "follow"), ("operator", "operator"),
                            (None, None), ("someone", None), (7, None)):
            with self.subTest(value=value):
                self.assertEqual(runner._update_source(value), want)

    def test_null_phase_and_run_limit(self) -> None:
        self.api.route("GET", "/control", (200, {**self.CONTROL, "phase": None, "runLimit": None,
                                                 "paused": False}))
        self.assertEqual(runner._read_gate_inputs(self.conn), (False, None, "idle"))

    def test_retired_arbiter_yield_field_is_ignored(self) -> None:
        # An older server still sends arbiterYield; it no longer gates anything.
        self.api.route("GET", "/control", (200, {**self.CONTROL, "paused": False, "phase": "idle",
                                                 "arbiterYield": True}))
        self.assertEqual(runner._read_gate_inputs(self.conn), (False, 3, "idle"))

    def test_control_errors_degrade_to_safe_defaults(self) -> None:
        for status in (500, 401, 404):
            with self.subTest(status=status):
                self.api.route("GET", "/control", (status, {"error": "x"}))
                self.assertEqual(runner._read_gate_inputs(self.conn), (False, None, "idle"))
                # pending work re-raises, so keep-awake treats it as a failure.
                with self.assertRaises(runner._ApiError):
                    runner._pending_work_exists(self.conn)

    def test_best_effort_writes_swallow_errors(self) -> None:
        self.api.route("POST", "/heartbeat", (503, b"<html>"))
        self.api.route("PUT", "/gpu-parked", (500, None))
        self.api.route("PUT", "/update-state", (400, {"error": "bad state"}))
        runner._runner_heartbeat(self.conn)
        runner._stamp_gpu_parked(self.conn, False)
        runner._set_update_state(self.conn, runner.UPDATE_STATE_UPDATING, None)
        self.assertEqual(len(self.api.requests), 3)

    def test_strict_gate_read_raises_instead_of_degrading(self) -> None:
        for status, body in ((502, b"<html>"), (401, {"error": "x"}), (200, ["not", "an object"])):
            with self.subTest(status=status):
                self.api.route("GET", "/control", (status, body))
                with self.assertRaises(runner._ApiError) as cm:
                    runner._read_gate_inputs(self.conn, strict=True)
                self.assertEqual(runner._classify_failure(cm.exception), runner.TRANSIENT_DB)
        self.api.route("GET", "/control", (200, self.CONTROL))
        self.assertEqual(runner._read_gate_inputs(self.conn, strict=True), (True, 3, "analyze"))

    def test_keep_awake_releases_on_control_failure(self) -> None:
        self.api.route("GET", "/control", (502, b"<html>"))
        ka = mock.Mock(enabled=True)
        runner._evaluate_keep_awake(self.conn, False, False, None, "idle", keep_awake=ka)
        ka.release.assert_called_once()
        ka.update.assert_not_called()


class ApiSelfUpdateTests(_APITestCase):
    """_maybe_self_update takes desired version, state AND phase
    from ONE control document, and never treats a failed read — or a document
    without a phase — as 'idle' (that would re-exec and load the model onto a
    GPU the eval judge owns)."""

    REQUESTED: ClassVar[dict[str, Any]] = {
        "paused": False, "runLimit": None, "phase": "idle",
        "pendingWork": False, "desiredRunnerVersion": "v2.0.0", "runnerUpdateState": "requested",
    }

    def setUp(self) -> None:
        super().setUp()
        self.performed: list[str] = []
        for name, value in (
            ("RUNNER_SELF_UPDATE_ENABLED", True),
            ("RUNNER_VERSION", "v1.0.0"),
            ("_perform_self_update", lambda v, c: self.performed.append(v)),
            ("_reexec", mock.Mock(side_effect=_ReexecCalled())),
        ):
            patcher = mock.patch.object(runner, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        self.api.route("PUT", "/update-state", (204, None))

    def _controls(self) -> int:
        return sum(1 for r in self.api.requests if r["path"] == "/api/v1/asr/control")

    def _no_update(self) -> None:
        self.assertEqual(self.performed, [])
        runner._reexec.assert_not_called()
        self.assertFalse([r for r in self.api.requests if r["path"].endswith("/update-state")])

    def test_failed_control_read_never_updates(self) -> None:
        for status, body in ((502, b"<html>"), (500, {"error": "x"}), (401, {"error": "x"}),
                             (200, ["not", "an object"])):
            with self.subTest(status=status):
                self.api.requests.clear()
                self.api.route("GET", "/control", (status, body))
                self.assertFalse(runner._maybe_self_update(self.conn))
                self._no_update()

    def test_phase_comes_from_the_same_read(self) -> None:
        # The review's case: a good first read, then a failing one. With a single
        # read the analyze phase in that first document is what counts.
        self.api.route("GET", "/control", (200, {**self.REQUESTED, "phase": "analyze"}),
                       (502, b"<html>"))
        self.assertFalse(runner._maybe_self_update(self.conn))
        self._no_update()
        self.assertEqual(self._controls(), 1)

    def test_document_without_a_phase_defers(self) -> None:
        for phase in (None, "", 7):
            with self.subTest(phase=phase):
                self.api.requests.clear()
                doc = {k: v for k, v in self.REQUESTED.items() if k != "phase"}
                if phase is not None:
                    doc["phase"] = phase
                self.api.route("GET", "/control", (200, doc))
                self.assertFalse(runner._maybe_self_update(self.conn))
                self._no_update()

    def test_idle_phase_updates_after_one_read(self) -> None:
        self.api.route("GET", "/control", (200, self.REQUESTED), (502, b"<html>"))
        with self.assertRaises(_ReexecCalled):
            runner._maybe_self_update(self.conn)
        self.assertEqual(self.performed, ["v2.0.0"])
        self.assertEqual(self._controls(), 1)
        states = [r["body"]["state"] for r in self.api.requests if r["path"].endswith("/update-state")]
        self.assertEqual(states, ["updating"])

    def test_source_comes_from_the_same_read(self) -> None:
        # The "requested by" source is folded into the one control document:
        # no second /control read, even for the log line.
        self.api.route("GET", "/control", (200, {**self.REQUESTED, "desiredRunnerVersionSource": "follow"}),
                       (502, b"<html>"))
        with self.assertLogs(runner.log, level="INFO") as logs, self.assertRaises(_ReexecCalled):
            runner._maybe_self_update(self.conn)
        self.assertEqual(self._controls(), 1)
        self.assertTrue(any("v1.0.0 -> v2.0.0 (requested by: follow)" in m for m in logs.output),
                        logs.output)

    def test_stamps_carry_the_attempted_target(self) -> None:
        # Target-scoped stamps (CONTRACT §1.4 "Following the server version"):
        # every PUT /update-state names the version it belongs to.
        self.api.route("GET", "/control", (200, self.REQUESTED))
        with mock.patch.object(runner, "_perform_self_update", side_effect=RuntimeError("fetch exploded")):
            self.assertFalse(runner._maybe_self_update(self.conn))
        bodies = [r["body"] for r in self.api.requests if r["path"].endswith("/update-state")]
        self.assertEqual([(b["state"], b["version"]) for b in bodies],
                         [("updating", "v2.0.0"), ("failed", "v2.0.0")])

    def test_finalizes_success_without_needing_a_phase(self) -> None:
        doc = {k: v for k, v in self.REQUESTED.items() if k != "phase"}
        self.api.route("GET", "/control", (200, {**doc, "desiredRunnerVersion": "v1.0.0",
                                                 "runnerUpdateState": "updating"}))
        self.assertFalse(runner._maybe_self_update(self.conn))
        self.assertEqual(self.performed, [])
        bodies = [r["body"] for r in self.api.requests if r["path"].endswith("/update-state")]
        self.assertEqual([(b["state"], b["version"]) for b in bodies], [("success", "v1.0.0")])


class ApiRunnerSourceTests(_APITestCase):
    """Self-update fetches runner.py from the earmark server
    (GET /api/v1/asr/runner-source) with the runner token and checks it against
    the X-Runner-Source-SHA256 header; GitHub raw is a fallback for a 404 only."""

    PATH = "/runner-source?version=v2.0.0"

    def setUp(self) -> None:
        super().setUp()
        self.github: list[str] = []
        self.github_reply: Any = _GOOD_SOURCE

        test = self

        class _Resp:
            status = 200

            def __enter__(self) -> "_Resp":
                return self

            def __exit__(self, *exc: object) -> None:
                return None

            def read(self) -> bytes:
                return test.github_reply

        def _urlopen(req: Any, timeout: float = 0) -> _Resp:
            test.github.append(req.full_url)
            if isinstance(test.github_reply, BaseException):
                raise test.github_reply
            return _Resp()

        patcher = mock.patch.object(runner.urllib.request, "urlopen", _urlopen)
        patcher.start()
        self.addCleanup(patcher.stop)

    @staticmethod
    def _served(data: bytes, digest: str | None = None) -> tuple[int, Any]:
        sha = hashlib.sha256(data).hexdigest() if digest is None else digest
        return 200, (data, {runner.RUNNER_SOURCE_SHA256_HEADER: sha})

    def test_fetches_from_the_server_with_the_runner_token(self) -> None:
        self.api.route("GET", self.PATH, self._served(_GOOD_SOURCE))
        self.assertEqual(runner._fetch_runner_source("v2.0.0", self.conn), _GOOD_SOURCE)
        req = self.api.last()
        self.assertEqual(req["path"], "/api/v1/asr" + self.PATH)
        self.assertEqual(req["headers"]["authorization"], f"Bearer {_TOKEN}")
        self.assertEqual(self.github, [], "fetched from GitHub although the server served it")

    def test_header_digest_is_case_insensitive(self) -> None:
        self.api.route("GET", self.PATH,
                       self._served(_GOOD_SOURCE, hashlib.sha256(_GOOD_SOURCE).hexdigest().upper()))
        self.assertEqual(runner._fetch_runner_source("v2.0.0", self.conn), _GOOD_SOURCE)

    def test_sha_mismatch_is_rejected(self) -> None:
        self.api.route("GET", self.PATH,
                       self._served(_GOOD_SOURCE, hashlib.sha256(b"something else").hexdigest()))
        with self.assertRaises(RuntimeError) as ctx:
            runner._fetch_runner_source("v2.0.0", self.conn)
        self.assertIn("sha256 mismatch", str(ctx.exception))
        self.assertEqual(self.github, [])

    def test_missing_or_malformed_digest_is_rejected(self) -> None:
        for headers in ({}, {runner.RUNNER_SOURCE_SHA256_HEADER: "abc"}):
            with self.subTest(headers=headers):
                self.api.route("GET", self.PATH, (200, (_GOOD_SOURCE, headers)))
                with self.assertRaises(RuntimeError) as ctx:
                    runner._fetch_runner_source("v2.0.0", self.conn)
                self.assertIn(runner.RUNNER_SOURCE_SHA256_HEADER, str(ctx.exception))
        self.assertEqual(self.github, [])

    def test_404_falls_back_to_github(self) -> None:
        # A server older than the route, or one serving another build.
        self.api.route("GET", self.PATH, (404, {"error": "runner v2.0.0 is not served by this server"}))
        with self.assertLogs(runner.log, level="INFO") as logs:
            self.assertEqual(runner._fetch_runner_source("v2.0.0", self.conn), _GOOD_SOURCE)
        self.assertEqual(
            self.github,
            [f"https://raw.githubusercontent.com/{runner.RUNNER_SOURCE_REPO}/v2.0.0/runner/runner.py"])
        self.assertTrue(any("falling back to GitHub raw" in m for m in logs.output), logs.output)

    def test_404_and_a_failed_fallback_names_both(self) -> None:
        # The repository is private: GitHub raw answers 404 without a login.
        self.api.route("GET", self.PATH, (404, {"error": "not served"}))
        self.github_reply = runner.urllib.error.HTTPError(
            "https://raw.githubusercontent.com/x", 404, "Not Found", None, None)  # type: ignore[arg-type]
        with self.assertRaises(RuntimeError) as ctx:
            runner._fetch_runner_source("v2.0.0", self.conn)
        msg = str(ctx.exception)
        self.assertIn("answered 404", msg)
        self.assertIn("GitHub fallback failed", msg)

    def test_auth_and_server_errors_never_fall_back(self) -> None:
        for status in (401, 403, 500, 503):
            with self.subTest(status=status):
                self.github.clear()
                self.api.route("GET", self.PATH, (status, {"error": "x"}))
                with self.assertRaises(runner._ApiError) as ctx:
                    runner._fetch_runner_source("v2.0.0", self.conn)
                self.assertEqual(ctx.exception.status, status)
                self.assertNotIn(_TOKEN, str(ctx.exception))
                self.assertEqual(self.github, [], f"HTTP {status} fell back to GitHub")

    def test_transport_error_never_falls_back(self) -> None:
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            port = s.getsockname()[1]
        dead = runner._ApiConn(f"http://127.0.0.1:{port}", _TOKEN, "r")
        with self.assertRaises(runner._ApiError):
            runner._fetch_runner_source("v2.0.0", dead)
        self.assertEqual(self.github, [])

    def test_invalid_version_is_refused_before_any_request(self) -> None:
        for bad in ("../x", "v1/2", "v1 2", "", "a&b=c"):
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                runner._fetch_runner_source(bad, self.conn)
        self.assertEqual(self.api.requests, [])

    def test_perform_self_update_swaps_in_the_served_file(self) -> None:
        self.api.route("GET", self.PATH, self._served(_GOOD_SOURCE))
        with tempfile.TemporaryDirectory() as d:
            target = Path(d) / "runner.py"
            target.write_bytes(b"# OLD RUNNER\n")
            with mock.patch.object(runner, "RUNNER_INSTALL_PATH", target), \
                    mock.patch.object(runner, "RUNNER_VERSION_FILE", Path(d) / "VERSION"):
                runner._perform_self_update("v2.0.0", self.conn)
                self.assertEqual(target.read_bytes(), _GOOD_SOURCE)
                self.assertEqual(runner.RUNNER_VERSION_FILE.read_text().strip(), "v2.0.0")
        self.assertEqual(self.github, [])


class ApiMalformedTokenTests(_APITestCase):
    """A token http.client cannot put in a header (CR/LF, non-latin-1) makes it
    raise a ValueError QUOTING the value. The request must turn that into a
    transient _ApiError naming only the exception type, with no exception chain,
    so neither the message, a traceback nor a log line ever carries the token."""

    SECRET = "s3cret-token-value"

    def _formatted_logs(self, fn: Any) -> str:
        import logging

        records: list[str] = []
        fmt = logging.Formatter("%(levelname)s %(message)s")

        class _H(logging.Handler):
            def emit(self, record: logging.LogRecord) -> None:
                records.append(fmt.format(record))

        h = _H(level=logging.DEBUG)
        logger = logging.getLogger("asr-runner")
        old = logger.level
        logger.addHandler(h)
        logger.setLevel(logging.DEBUG)
        try:
            fn()
        finally:
            logger.removeHandler(h)
            logger.setLevel(old)
        return "\n".join(records)

    def test_unsendable_token_is_a_transient_error_without_the_value(self) -> None:
        import traceback

        self.api.route("POST", "/heartbeat", (204, None))
        for token in (f"{self.SECRET}\r\nX-Evil: 1", f"{self.SECRET}\n", f"{self.SECRET}-ő"):
            with self.subTest(token=token):
                conn = runner._ApiConn(self.api.url, token, "r")
                with self.assertRaises(runner._ApiError) as cm:
                    conn.request("POST", "/heartbeat", {"version": "v"})
                exc = cm.exception
                self.assertTrue(exc.transient)
                self.assertEqual(runner._classify_failure(exc), runner.TRANSIENT_DB)
                self.assertIsNone(exc.__cause__)
                self.assertIsNone(exc.__context__)
                text = "".join(traceback.format_exception(exc))
                self.assertNotIn(self.SECRET, text)
                self.assertRegex(str(exc), r"\((ValueError|UnicodeEncodeError)\)")

                # Nor in any log line: the best-effort heartbeat (logs the error)
                # and a caller logging it with its traceback.
                def run() -> None:
                    runner._runner_heartbeat(conn)
                    try:
                        conn.request("POST", "/heartbeat", {"version": "v"})
                    except runner._ApiError:
                        runner.log.exception("job write failed")

                logged = self._formatted_logs(run)
                self.assertIn("refused by the HTTP client", logged)
                self.assertNotIn(self.SECRET, logged)
        self.assertEqual(self.api.requests, [], "nothing may reach the server")


class ApiClaimTests(_APITestCase):
    def setUp(self) -> None:
        super().setUp()
        self._flag = tempfile.TemporaryDirectory()
        self.addCleanup(self._flag.cleanup)
        patcher = mock.patch.object(runner, "BUSY_FLAG_PATH", Path(self._flag.name) / "busy")
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_claim_returns_the_job_and_its_bias_terms(self) -> None:
        job = {"id": "11111111-1111-1111-1111-111111111111", "filePath": "/books/A/b.m4b",
               "checksum": "abc", "biasTerms": ["  Muad'Dib ", "", "  ", "Arrakis"]}
        self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}))
        got = runner._claim_job(self.conn)
        self.assertEqual(got, {"id": job["id"], "file_path": "/books/A/b.m4b", "checksum": "abc"})
        req = self.api.last()
        self.assertEqual((req["method"], req["path"]), ("POST", "/api/v1/asr/claim"))
        self.assertEqual(req["body"], {"runner": "runner-under-test"})
        # _fetch_bias_terms reads the claim's terms — no second request — with
        # today's strip/empty filtering.
        n = len(self.api.requests)
        self.assertEqual(runner._fetch_bias_terms(self.conn, "/books/A/b.m4b"),
                         ["Muad'Dib", "Arrakis"])
        self.assertEqual(len(self.api.requests), n)

    def test_claim_stashes_the_lexicon(self) -> None:
        job = {"id": "j", "filePath": "/books/A/b.m4b", "checksum": "c", "biasTerms": None,
               "lexicon": {"id": 12, "asrTerms": ["Muad'Dib"]}}
        self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}))
        runner._claim_job(self.conn)
        self.assertEqual(runner._fetch_lexicon(self.conn, "/books/A/b.m4b"), (12, ["Muad'Dib"]))
        # A claim without one (or from an older server) clears it for that file.
        job = {"id": "j", "filePath": "/books/A/b.m4b", "checksum": "c", "biasTerms": None}
        self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}))
        runner._claim_job(self.conn)
        self.assertIsNone(runner._fetch_lexicon(self.conn, "/books/A/b.m4b"))

    def test_claim_with_null_or_blank_bias_terms(self) -> None:
        for terms in (None, [], ["  "]):
            with self.subTest(terms=terms):
                job = {"id": "j", "filePath": "/books/A/b.m4b", "checksum": "c", "biasTerms": terms}
                self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}))
                runner._claim_job(self.conn)
                self.assertIsNone(runner._fetch_bias_terms(self.conn, "/books/A/b.m4b"))

    def test_resumed_claim_is_logged_and_run_like_any_claim(self) -> None:
        job = {"id": "55555555-5555-5555-5555-555555555555", "filePath": "/books/A/c.m4b",
               "checksum": "c", "biasTerms": None}
        self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed", "resumed": True}))
        with self.assertLogs("asr-runner", level="INFO") as cm:
            got = runner._claim_job(self.conn)
        self.assertEqual(got, {"id": job["id"], "file_path": "/books/A/c.m4b", "checksum": "c"})
        self.assertTrue(any("resumed claim" in m and job["id"] in m for m in cm.output), cm.output)
        # A new claim (or an older server without the field) logs nothing of the sort.
        for doc in ({"job": job, "reason": "claimed", "resumed": False}, {"job": job, "reason": "claimed"}):
            with self.subTest(doc=doc):
                self.api.route("POST", "/claim", (200, doc))
                with mock.patch.object(runner.log, "info") as info:
                    runner._claim_job(self.conn)
                self.assertFalse(any("resumed claim" in str(c.args[0]) for c in info.call_args_list))

    def test_claim_with_job_null(self) -> None:
        for reason in ("empty", "paused", "run_limit"):
            with self.subTest(reason=reason):
                self.api.route("POST", "/claim", (200, {"job": None, "reason": reason}))
                self.assertIsNone(runner._claim_job(self.conn))

    def test_claim_errors_raise_with_no_ungated_fallback(self) -> None:
        self.api.route("POST", "/claim", (503, b"<html>"))
        with self.assertRaises(runner._ApiError):
            runner._claim_job(self.conn)
        self.assertEqual([r["path"] for r in self.api.requests], ["/api/v1/asr/claim"])

    def test_malformed_claim_with_an_id_is_released_before_raising(self) -> None:
        job_id = "44444444-4444-4444-4444-444444444444"
        self.api.route("POST", "/claim", (200, {"job": {"id": job_id, "filePath": None},
                                                "reason": "claimed"}))
        self.api.route("POST", f"/jobs/{job_id}/release", (200, {"released": True}))
        with self.assertRaises(runner._ApiError) as cm:
            runner._claim_job(self.conn)
        self.assertIsNone(runner._classify_failure(cm.exception))
        self.assertEqual(
            [(r["method"], r["path"]) for r in self.api.requests],
            [("POST", "/api/v1/asr/claim"), ("POST", f"/api/v1/asr/jobs/{job_id}/release")],
        )
        self.assertEqual(self.api.last()["body"], {"runner": "runner-under-test"})

    def test_malformed_claim_without_an_id_releases_nothing(self) -> None:
        for job in ({"filePath": "/b/x.m4b"}, ["not", "a", "dict"]):
            with self.subTest(job=job):
                self.api.requests.clear()
                self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}))
                with self.assertRaises(runner._ApiError):
                    runner._claim_job(self.conn)
                self.assertEqual([r["path"] for r in self.api.requests], ["/api/v1/asr/claim"])

    def test_busy_flag_skips_the_request(self) -> None:
        runner.BUSY_FLAG_PATH.touch()
        self.assertIsNone(runner._claim_job(self.conn))
        self.assertEqual(self.api.requests, [])


class ApiJobWriteTests(_APITestCase):
    JOB = "22222222-2222-2222-2222-222222222222"

    def test_job_heartbeat_204_409_500(self) -> None:
        path = f"/jobs/{self.JOB}/heartbeat"
        self.api.route("POST", path, (204, None), (409, {"error": "claim lost"}), (500, None))
        self.assertIs(runner._heartbeat(self.conn, self.JOB), True)
        self.assertEqual(self.api.last()["body"], {"runner": "runner-under-test"})
        self.assertIsNone(runner._heartbeat(self.conn, self.JOB))
        self.assertIs(runner._heartbeat(self.conn, self.JOB), False)

    def test_heartbeat_loop_stops_on_a_lost_claim(self) -> None:
        self.api.route("POST", f"/jobs/{self.JOB}/heartbeat", (409, {"error": "claim lost"}))
        ctx = runner._JobContext(self.JOB, "f")
        stop = threading.Event()
        with mock.patch.object(runner, "_active_job", ctx):
            # In a thread with a deadline: a loop that missed the 409 would
            # otherwise stamp forever and hang the suite instead of failing it.
            t = threading.Thread(
                target=runner._heartbeat_loop, args=(stop, self.JOB, 0.001, self.api.conn),
                daemon=True,
            )
            t.start()
            t.join(timeout=5)
            stop.set()
            t.join(timeout=5)
        self.assertTrue(ctx.claim_lost.is_set(), "a 409 heartbeat flags the claim lost")

    def test_release_body_and_path(self) -> None:
        self.api.route("POST", f"/jobs/{self.JOB}/release", (200, {"released": True}))
        runner._release_job(self.conn, self.JOB)
        req = self.api.last()
        self.assertEqual(req["path"], f"/api/v1/asr/jobs/{self.JOB}/release")
        self.assertEqual(req["body"], {"runner": "runner-under-test"})

    def test_release_transient_body_and_path(self) -> None:
        self.api.route("POST", f"/jobs/{self.JOB}/release-transient", (200, {"status": "pending"}))
        with self.assertLogs(runner.log, "WARNING") as logs:
            runner._release_job_transient(self.conn, self.JOB, "x" * 5000)
        req = self.api.last()
        self.assertEqual(req["path"], f"/api/v1/asr/jobs/{self.JOB}/release-transient")
        self.assertEqual(req["body"], {"runner": "runner-under-test",
                                       "error": "x" * runner.MAX_ERROR_LEN})
        self.assertIn("now pending", "\n".join(logs.output))

    def test_fail_body_and_path(self) -> None:
        self.api.route("POST", f"/jobs/{self.JOB}/fail", (200, {"failed": True}))
        runner._mark_failed(self.conn, self.JOB, "bad audio")
        req = self.api.last()
        self.assertEqual(req["path"], f"/api/v1/asr/jobs/{self.JOB}/fail")
        self.assertEqual(req["body"], {"runner": "runner-under-test", "error": "bad audio"})

    def test_job_write_retries_once(self) -> None:
        self.api.route("POST", f"/jobs/{self.JOB}/fail", (502, b"<html>"), (200, {"failed": True}))
        runner._mark_failed(self.conn, self.JOB, "bad audio")
        self.assertEqual(len(self.api.requests), 2)


class ApiMarkDoneTests(_APITestCase):
    JOB = "33333333-3333-3333-3333-333333333333"

    def result(self, **over: Any) -> dict[str, Any]:
        res: dict[str, Any] = {
            "language": "en", "duration_seconds": 12.5, "speaker_count": None,
            "segments": [{"start": 0.0, "end": 1.5, "text": "héllo", "words": []}],
            "raw_text": "héllo", "embedded_asin": "B000000001",
            "transcribe_started_at": datetime(2026, 12, 1, 10, 0, 0, tzinfo=timezone.utc),
            "transcribe_finished_at": datetime(2026, 12, 1, 10, 5, 0),  # naive → UTC
            "chunked": False, "n_windows": 1, "char_count": 5, "word_count": 0,
            "segment_count": 1, "audio_channels": 2, "audio_sample_rate": 44100,
            "audio_codec": "aac", "audio_format": "mov,mp4", "audio_bytes": 1234,
            "asr_family": "nemo-parakeet", "asr_runtime": "nemo-cuda",
            "caps_applied": {"word_timestamps": True}, "caps_requested": {"word_timestamps": True},
            "caps_skipped_reason": None, "mean_word_confidence": float("nan"),
        }
        res.update(over)
        return res

    def path(self) -> str:
        return f"/jobs/{self.JOB}/complete"

    def done(self, **over: Any) -> tuple[int, Any]:
        return 200, {"status": "done", "alreadyDone": False, "metricsWritten": True, **over}

    def test_complete_payload_shape(self) -> None:
        self.api.route("POST", self.path(), self.done())
        with mock.patch.object(runner, "_ASR_MODEL_SHA256", "f" * 64), \
                mock.patch.object(runner, "RUNNER_VERSION", "v1.2.3"):
            runner._mark_done(self.conn, self.JOB, "/books/A/b.m4b", self.result())
        req = self.api.last()
        self.assertEqual(req["path"], "/api/v1/asr" + self.path())
        body = req["body"]
        self.assertEqual(set(body), {
            "runner", "language", "durationSeconds", "speakerCount", "segments", "rawText",
            "modelName", "embeddedAsin", "asrModelSha256", "asrRunnerVersion", "asrParams",
            "metrics", "lexiconId",
        })
        self.assertIsNone(body["lexiconId"], "no lexicon applied: null")
        self.api.route("POST", self.path(), self.done())
        runner._mark_done(self.conn, self.JOB, "/books/A/b.m4b", self.result(lexicon_id=12))
        self.assertEqual(self.api.last()["body"]["lexiconId"], 12)
        self.assertEqual(body["runner"], "runner-under-test")
        self.assertEqual(body["durationSeconds"], 12.5)
        self.assertIsNone(body["speakerCount"])
        self.assertEqual(body["segments"], self.result()["segments"])  # a JSON array
        self.assertEqual(body["rawText"], "héllo")
        self.assertEqual(body["modelName"], runner.ASR_MODEL_ID)
        self.assertEqual(body["embeddedAsin"], "B000000001")
        self.assertEqual(body["asrModelSha256"], "f" * 64)
        self.assertEqual(body["asrRunnerVersion"], "v1.2.3")
        self.assertEqual(body["asrParams"], runner._asr_params())
        m = body["metrics"]
        self.assertEqual(set(m), {
            "audioBytes", "audioChannels", "audioSampleRate", "audioCodec", "audioFormat",
            "transcribeStartedAt", "transcribeFinishedAt", "asrModel", "computeType",
            "runnerHost", "chunked", "nWindows", "charCount", "wordCount", "segmentCount",
            "asrFamily", "asrRuntime", "capsApplied", "capsRequested", "capsSkippedReason",
            "meanWordConfidence",
        })
        self.assertEqual(m["transcribeStartedAt"], "2026-12-01T10:00:00+00:00")
        self.assertEqual(m["transcribeFinishedAt"], "2026-12-01T10:05:00+00:00")
        for ts in (m["transcribeStartedAt"], m["transcribeFinishedAt"]):
            self.assertEqual(datetime.fromisoformat(ts).utcoffset().total_seconds(), 0)
        self.assertIsNone(m["meanWordConfidence"], "NaN metric → null")
        self.assertEqual(m["audioBytes"], 1234)
        self.assertEqual(m["capsApplied"], {"word_timestamps": True})
        self.assertEqual(m["asrModel"], runner.ASR_MODEL_ID)
        self.assertEqual(m["computeType"], runner.ASR_COMPUTE_TYPE)
        # No NaN/Infinity tokens anywhere on the wire, and UTF-8 encoded.
        self.assertNotIn(b"NaN", req["raw"])
        self.assertIn("héllo".encode(), req["raw"])

    def test_nan_in_segments_is_a_permanent_error(self) -> None:
        self.api.route("POST", self.path(), self.done())
        bad = self.result(segments=[{"start": float("nan"), "end": 1.0, "text": "x"}])
        with self.assertRaises(ValueError) as cm:
            runner._mark_done(self.conn, self.JOB, "f", bad)
        self.assertIsNone(runner._classify_failure(cm.exception))
        self.assertEqual(self.api.requests, [], "nothing sent")

    def test_complete_already_done_is_success(self) -> None:
        self.api.route("POST", self.path(), self.done(alreadyDone=True))
        with self.assertLogs(runner.log, "INFO") as logs:
            runner._mark_done(self.conn, self.JOB, "f", self.result())
        self.assertIn("already done", "\n".join(logs.output))

    def test_complete_409_is_claim_lost(self) -> None:
        self.api.route("POST", self.path(), (409, {"error": "claim lost"}))
        with self.assertRaises(runner._ClaimLost):
            runner._mark_done(self.conn, self.JOB, "f", self.result())

    def test_complete_503_then_200_is_retried_and_succeeds(self) -> None:
        self.api.route("POST", self.path(), (503, b"<html>Service Unavailable</html>"),
                       self.done())
        with mock.patch.object(runner, "_backoff_delay", return_value=0.0):
            runner._mark_done_with_retry(self.conn, self.JOB, "f", self.result())
        self.assertEqual(
            [(r["method"], r["path"].rsplit("/", 1)[-1]) for r in self.api.requests],
            [("POST", "complete"), ("POST", "complete")],
        )

    def test_complete_retry_after_a_landed_write_is_already_done(self) -> None:
        # The first write landed but its response was lost: the retry is
        # answered alreadyDone, which is success.
        self.api.route("POST", self.path(), (504, b"<html>"), self.done(alreadyDone=True))
        with mock.patch.object(runner, "_backoff_delay", return_value=0.0):
            runner._mark_done_with_retry(self.conn, self.JOB, "f", self.result())
        self.assertEqual([r["method"] for r in self.api.requests], ["POST", "POST"])

    def test_complete_400_is_permanent_and_not_retried(self) -> None:
        self.api.route("POST", self.path(), (400, {"error": "segments must be an array"}))
        with self.assertRaises(runner._ApiError) as cm:
            runner._mark_done_with_retry(self.conn, self.JOB, "f", self.result())
        self.assertIsNone(runner._classify_failure(cm.exception))
        self.assertEqual(len(self.api.requests), 1)

    def test_unserializable_metrics_are_dropped_not_the_transcript(self) -> None:
        self.api.route("POST", self.path(), self.done())
        runner._mark_done(self.conn, self.JOB, "f", self.result(caps_applied={"x": object()}))
        self.assertIsNone(self.api.last()["body"]["metrics"])


class _ParkedLoopProvider(_RecordingProvider):
    """A provider main() can drive (load/capabilities) that records park and
    unpark calls; it starts parked, as during an analyze phase."""

    def load(self) -> None:
        pass

    def capabilities(self) -> set[str]:
        return set()


class ApiMainLoopTests(unittest.TestCase):
    """main() against the fake server, for the behaviours that
    only show at the loop level (an outage must not unpark the GPU; an auth
    failure on complete must not throw a finished job away)."""

    JOB = "55555555-5555-5555-5555-555555555555"

    def setUp(self) -> None:
        runner._shutdown.clear()
        self.addCleanup(runner._shutdown.clear)
        self.api = _FakeAPI()
        self.addCleanup(self.api.close)
        self.keep_awake = mock.Mock(unsupported=False)
        self.waits = 0
        flag = tempfile.TemporaryDirectory()
        self.addCleanup(flag.cleanup)

        def wait_then_stop(_delay: float = 0) -> bool:
            self.waits += 1
            runner._shutdown.set()
            return True

        for p in (
            mock.patch.object(runner, "EARMARK_API_URL", self.api.url.rstrip("/")),
            mock.patch.object(runner, "EARMARK_RUNNER_TOKEN", _TOKEN),
            mock.patch.object(runner, "_connect", side_effect=lambda: self.api.conn()),
            mock.patch.object(runner, "_maybe_self_update", return_value=False),
            mock.patch.object(runner, "_init_checkpoint_dir"),
            mock.patch.object(runner, "_keep_awake", self.keep_awake),
            mock.patch.object(runner, "POLL_INTERVAL", 0),
            mock.patch.object(runner._shutdown, "wait", side_effect=wait_then_stop),
            mock.patch.object(runner, "_backoff_delay", return_value=0.0),
            mock.patch.object(runner, "_retry_wait"),
            mock.patch.object(runner, "BUSY_FLAG_PATH", Path(flag.name) / "busy"),
            mock.patch.object(runner, "_gpu_stats", return_value=None),
        ):
            p.start()
            self.addCleanup(p.stop)
        self.addCleanup(runner.log.removeHandler, runner._log_ring)
        self.addCleanup(_reset_self_report_state)

    def _paths(self, method: str | None = None) -> list[str]:
        return [r["path"] for r in self.api.requests if method in (None, r["method"])]

    def test_control_outage_neither_unparks_nor_claims(self) -> None:
        # The model is parked (analyze phase); then the control plane goes down.
        # A degraded read would say "not paused, idle" and unpark.
        self.api.route("GET", "/control", (502, b"<html>Bad Gateway</html>"))
        self.api.route("POST", "/heartbeat", (204, None))
        provider = _ParkedLoopProvider()
        with mock.patch.object(runner, "_make_provider", return_value=provider), \
                mock.patch.object(runner, "_claim_job", wraps=runner._claim_job) as claim, \
                mock.patch.object(runner, "_install_log_ring", wraps=runner._install_log_ring) as ring, \
                self.assertLogs(runner.log, "ERROR") as logs:
            runner.main()
        self.assertEqual(provider.unparked, 0, "an outage must never unpark the GPU")
        self.assertEqual(provider.parked, 0, "nor change the park state at all")
        claim.assert_not_called()
        self.assertNotIn("/api/v1/asr/claim", self._paths())
        self.assertNotIn("/api/v1/asr/gpu-parked", self._paths(), "no gpu-parked stamp")
        self.keep_awake.release.assert_called()
        self.assertEqual(self.waits, 1, "waited one poll")
        self.assertIn("API error during claim", "\n".join(logs.output))
        # The self-report: the ring is installed (assertLogs swapped
        # the handlers meanwhile) and the outage is the last error.
        ring.assert_called_once()
        last = runner._last_error_snapshot()
        assert last is not None
        self.assertEqual(last["kind"], "claim_loop")
        self.assertIn("HTTP 502", last["message"])

    def test_control_ok_still_gates_normally(self) -> None:
        # Control: the same loop with a healthy /control in analyze parks.
        self.api.route("GET", "/control", (200, {"paused": False, "runLimit": None,
                                                  "phase": "analyze"}))
        self.api.route("PUT", "/gpu-parked", (204, None))
        provider = _ParkedLoopProvider()
        with mock.patch.object(runner, "_make_provider", return_value=provider), \
                mock.patch.object(runner, "_evaluate_keep_awake"):
            runner.main()
        self.assertEqual((provider.parked, provider.unparked), (1, 0))
        self.assertNotIn("/api/v1/asr/claim", self._paths())

    def test_401_on_complete_keeps_the_checkpoint_and_releases_transiently(self) -> None:
        job = {"id": self.JOB, "filePath": "A/B/01.mp3", "checksum": "abc", "biasTerms": None}
        self.api.route("GET", "/control", (200, {"paused": False, "runLimit": None,
                                                  "phase": "idle"}))
        self.api.route("PUT", "/gpu-parked", (204, None))
        self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}),
                       (200, {"job": None, "reason": "empty"}))
        self.api.route("POST", f"/jobs/{self.JOB}/heartbeat", (204, None))
        self.api.route("POST", f"/jobs/{self.JOB}/complete", (401, {"error": "unauthorized"}))
        self.api.route("POST", f"/jobs/{self.JOB}/release-transient", (200, {"status": "pending"}))
        result = ApiMarkDoneTests.result(self)  # type: ignore[arg-type]
        runner._api_hint_logged.clear()
        with mock.patch.object(runner, "_make_provider", return_value=_ParkedLoopProvider()), \
                mock.patch.object(runner, "_require_audio", return_value=Path("/books/x.mp3")), \
                mock.patch.object(runner, "_transcribe_interruptibly", return_value=result), \
                mock.patch.object(runner, "_evaluate_keep_awake"), \
                mock.patch.object(runner, "_delete_checkpoint") as delete, \
                self.assertLogs(runner.log, "WARNING"):
            runner.main()
        posts = self._paths("POST")
        self.assertEqual(posts.count(f"/api/v1/asr/jobs/{self.JOB}/complete"),
                         runner.RETRY_DB_ATTEMPTS + 1, "retried within RETRY_DB_ATTEMPTS")
        self.assertIn(f"/api/v1/asr/jobs/{self.JOB}/release-transient", posts)
        self.assertNotIn(f"/api/v1/asr/jobs/{self.JOB}/fail", posts, "never marked failed")
        delete.assert_not_called()  # the finished transcript's checkpoint is kept


class _BiasingLoopProvider(_ParkedLoopProvider):
    """A provider that advertises biasing; main() never reaches transcribe()
    (_transcribe_interruptibly is patched)."""

    def capabilities(self) -> set[str]:
        return {"biasing"}


class LexiconMainLoopTests(unittest.TestCase):
    """main() boosts with the claim's lexicon and reports its id on complete
    only when boosting ran; with ASR_BIASING_ENABLED off nothing changes."""

    JOB = ApiMainLoopTests.JOB
    setUp = ApiMainLoopTests.setUp  # the fake server and main() patches, not its tests

    def _run(self, *, enabled: bool, applied: bool) -> tuple[Any, dict[str, Any]]:
        job = {"id": self.JOB, "filePath": "/b/Dune/01.m4b", "checksum": "abc",
               "biasTerms": ["Herbert"], "lexicon": {"id": 12, "asrTerms": ["Kwisatz Haderach"]}}
        self.api.route("GET", "/control", (200, {"paused": False, "runLimit": None, "phase": "idle"}))
        self.api.route("PUT", "/gpu-parked", (204, None))
        self.api.route("POST", "/claim", (200, {"job": job, "reason": "claimed"}),
                       (200, {"job": None, "reason": "empty"}))
        self.api.route("POST", f"/jobs/{self.JOB}/heartbeat", (204, None))
        self.api.route("POST", f"/jobs/{self.JOB}/complete",
                       (200, {"status": "done", "alreadyDone": False, "metricsWritten": True}))
        result = ApiMarkDoneTests.result(self)  # type: ignore[arg-type]
        result["caps_applied"] = {"word_timestamps": True, "context_biasing": applied}
        with mock.patch.object(runner, "ASR_BIASING_ENABLED", enabled), \
                mock.patch.object(runner, "_make_provider", return_value=_BiasingLoopProvider()), \
                mock.patch.object(runner, "_require_audio", return_value=Path("/books/x.mp3")), \
                mock.patch.object(runner, "_transcribe_interruptibly", return_value=result) as tr, \
                mock.patch.object(runner, "_evaluate_keep_awake"), \
                mock.patch.object(runner, "_delete_checkpoint"):
            runner.main()
        body = next(r["body"] for r in self.api.requests if r["path"].endswith("/complete"))
        return tr, body

    def test_boosts_with_the_lexicon_and_reports_it(self) -> None:
        tr, body = self._run(enabled=True, applied=True)
        self.assertEqual(tr.call_args.args[2], ["Kwisatz Haderach"], "the lexicon replaces the bias_terms")
        self.assertEqual(tr.call_args.args[3], runner.BIAS_SOURCE_LEXICON, "the source rides with the terms")
        self.assertEqual(body["lexiconId"], 12)

    def test_lexicon_not_reported_when_boosting_did_not_run(self) -> None:
        _, body = self._run(enabled=True, applied=False)
        self.assertIsNone(body["lexiconId"])

    def test_biasing_off_changes_nothing(self) -> None:
        tr, body = self._run(enabled=False, applied=False)
        self.assertIsNone(tr.call_args.args[2], "no terms with ASR_BIASING_ENABLED off")
        self.assertIsNone(body["lexiconId"])

    def test_unreadable_terms_never_fail_the_job(self) -> None:
        with mock.patch.object(runner, "_job_bias", side_effect=RuntimeError("boom")):
            tr, body = self._run(enabled=True, applied=False)
        self.assertIsNone(tr.call_args.args[2], "the job runs unbiased")
        self.assertIsNone(body["lexiconId"])
        self.assertFalse(any(r["path"].endswith("/fail") for r in self.api.requests))


class AsrWireContractGuardTests(_APITestCase):
    """Every JSON key the Python client sends to, or reads from, /api/v1/asr/*
    must be a json tag in the Go server's internal/mcp/asrapi.go — so a
    server-side rename breaks this test instead of silently dropping a field."""

    _ASRAPI_GO = _RUNNER_PATH.parent.parent / "internal" / "mcp" / "asrapi.go"
    JOB = "66666666-6666-6666-6666-666666666666"

    def setUp(self) -> None:
        if not self._ASRAPI_GO.is_file():
            self.skipTest(f"{self._ASRAPI_GO} not present (runner checked out alone)")
        import re

        text = self._ASRAPI_GO.read_text(encoding="utf-8")
        self.server_keys = {
            m.split(",")[0] for m in re.findall(r'json:"([^"]*)"', text)
        } - {"", "-"}
        super().setUp()

    def test_client_keys_are_server_json_tags(self) -> None:
        read: set[str] = set()

        class _Recording(dict):  # type: ignore[type-arg]
            def get(self, key: Any, default: Any = None) -> Any:
                read.add(key)
                return super().get(key, default)

            def __getitem__(self, key: Any) -> Any:
                read.add(key)
                return super().__getitem__(key)

        def wrap(doc: Any) -> Any:
            if isinstance(doc, dict):
                return _Recording({k: wrap(v) if k == "job" else v for k, v in doc.items()})
            return doc

        real_decode = runner._ApiConn._decode
        control = {"paused": False, "runLimit": None, "phase": "idle",
                   "pendingWork": True, "desiredRunnerVersion": None, "runnerUpdateState": None}
        job = {"id": self.JOB, "filePath": "/b/x.m4b", "checksum": "c", "biasTerms": ["x"]}
        for method, path, reply in (
            ("GET", "/info", {"apiVersion": 1, "serverVersion": "v", "schemaVersion": 1,
                              "features": []}),
            ("GET", "/control", control),
            ("POST", "/heartbeat", None),
            ("PUT", "/gpu-parked", None),
            ("PUT", "/update-state", None),
            ("POST", "/claim", {"job": job, "reason": "claimed"}),
            ("POST", f"/jobs/{self.JOB}/heartbeat", None),
            ("POST", f"/jobs/{self.JOB}/complete",
             {"status": "done", "alreadyDone": False, "metricsWritten": True}),
            ("POST", f"/jobs/{self.JOB}/release", {"released": True}),
            ("POST", f"/jobs/{self.JOB}/release-transient", {"status": "pending"}),
            ("POST", f"/jobs/{self.JOB}/fail", {"failed": True}),
        ):
            self.api.route(method, path, (200, reply) if reply is not None else (204, None))

        flag = tempfile.TemporaryDirectory()
        self.addCleanup(flag.cleanup)
        self.addCleanup(_reset_self_report_state)
        runner._record_last_error(runner.LAST_ERROR_JOB_FAILED, "boom")
        runner._log_ring.emit(runner.log.makeRecord(
            "asr-runner", runner.logging.WARNING, __file__, 1, "w", (), None))
        gpu = {"name": "g", "vramUsedMb": 1, "vramTotalMb": 2, "utilPercent": 3}
        with mock.patch.object(runner._ApiConn, "_decode",
                               lambda s, *a: wrap(real_decode(s, *a))), \
                mock.patch.object(runner, "BUSY_FLAG_PATH", Path(flag.name) / "busy"), \
                mock.patch.object(runner, "_gpu_stats", return_value=gpu), \
                self.assertLogs(runner.log, "DEBUG"):
            runner._api_info(self.conn)
            runner._read_gate_inputs(self.conn)
            runner._read_gate_inputs(self.conn, strict=True)
            runner._pending_work_exists(self.conn)
            runner._runner_heartbeat(self.conn)
            runner._stamp_gpu_parked(self.conn, True)
            runner._set_update_state(self.conn, runner.UPDATE_STATE_FAILED, "e")
            runner._claim_job(self.conn)
            runner._heartbeat(self.conn, self.JOB)
            runner._mark_done(self.conn, self.JOB, "f",
                              ApiMarkDoneTests.result(self))  # type: ignore[arg-type]
            runner._release_job(self.conn, self.JOB)
            runner._release_job_transient(self.conn, self.JOB, "e")
            runner._mark_failed(self.conn, self.JOB, "e")

        sent: set[str] = set()
        for req in self.api.requests:
            body = req["body"]
            if isinstance(body, dict):
                sent |= set(body)
                if isinstance(body.get("metrics"), dict):
                    sent |= set(body["metrics"])
                for nested in ("gpu", "lastError"):  # the heartbeat self-report
                    if isinstance(body.get(nested), dict):
                        sent |= set(body[nested])
                for entry in body.get("logTail") or []:
                    sent |= set(entry)
        self.assertGreater(len(sent), 30, "the complete body + metrics were exercised")
        self.assertTrue({"runner", "gpu", "vramUsedMb", "lastError", "kind", "logTail", "logger"} <= sent,
                        "the heartbeat self-report was exercised")
        self.assertTrue({"paused", "runLimit", "job", "filePath", "alreadyDone"} <= read)
        # The self-update keys come from the same control document.
        self.assertTrue({"desiredRunnerVersion", "runnerUpdateState"} <= set(control) & self.server_keys)
        self.assertEqual(sent - self.server_keys, set(), "sent keys the server does not declare")
        self.assertEqual(read - self.server_keys, set(), "read keys the server does not declare")



# ── Self-report on the runner heartbeat (CONTRACT §1.12) ─────────────────────────


def _reset_self_report_state() -> None:
    runner._last_error = None
    runner._log_ring._records.clear()
    runner._gpu_cache.update(at=None, value=None)


class _SelfReportCase(unittest.TestCase):
    def setUp(self) -> None:
        _reset_self_report_state()
        self.addCleanup(_reset_self_report_state)
        p = mock.patch.object(runner, "EARMARK_RUNNER_TOKEN", _TOKEN)
        p.start()
        self.addCleanup(p.stop)


class RedactTests(_SelfReportCase):
    def test_each_secret_form_is_masked(self) -> None:
        for raw, secret, kept in (
            (f"POST failed with token {_TOKEN} attached", _TOKEN, "POST failed with token *** attached"),
            ("Authorization: Bearer abc.def-123 rejected", "abc.def-123", "Authorization: Bearer *** rejected"),
            ("connect postgres://earmark:hunter2@10.0.0.5:5432/earmark failed", "hunter2",
             "connect postgres://earmark:***@10.0.0.5:5432/earmark failed"),
            ("dsn host=pg user=earmark password=hunter2 dbname=x", "hunter2",
             "dsn host=pg user=earmark password=*** dbname=x"),
            ("retry with token=abc123&x=1", "abc123", "retry with token=***&x=1"),
            ("env EARMARK_RUNNER_TOKEN=s3cr3t set", "s3cr3t", "env EARMARK_RUNNER_TOKEN=*** set"),
            ('{"api_key": "zz-top", "n": 1}', "zz-top", '{"api_key": ***, "n": 1}'),
            ("PGPASSWORD='p w' psql", "p w", "PGPASSWORD=*** psql"),
        ):
            with self.subTest(raw=raw):
                out = runner._redact(raw)
                self.assertNotIn(secret, out)
                self.assertEqual(out, kept)

    def test_ordinary_text_is_untouched(self) -> None:
        for text in ("max_tokens=8192 used", "GET http://host:8080/api/v1/asr/control",
                     "Job 1: transient io failure", "user@example.com wrote", "the tokens differ"):
            self.assertEqual(runner._redact(text), text)

    def test_cap_applies_after_redaction(self) -> None:
        out = runner._report_text("x" * 995 + _TOKEN)
        self.assertNotIn(_TOKEN[:5], out.replace("x", ""))
        self.assertLessEqual(len(out), runner.REPORT_MAX_MESSAGE)
        self.assertEqual(len(runner._report_text("y" * 5000)), runner.REPORT_MAX_MESSAGE)

    def test_wider_secret_keys_and_basic_auth_are_masked(self) -> None:
        cases = {
            "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI": "AWS_SECRET_ACCESS_KEY=***",
            "GET https://h/x?key=AKIAEXAMPLE&v=1": "GET https://h/x?key=***&v=1",
            "Authorization: Basic dXNlcjpwYXNz": "Authorization: Basic ***",
            "Authorization: Digest abc123": "Authorization: Digest ***",
            "url sig=deadbeef; cookie=sess1": "url sig=***; cookie=***",
            "x-auth: hunter2 session=zz pass=p1": "x-auth: *** session=*** pass=***",
        }
        for raw, want in cases.items():
            with self.subTest(raw=raw):
                self.assertEqual(runner._redact(raw), want)
        # Ordinary words that merely contain a key word are left alone.
        self.assertEqual(runner._redact("tests passed: 3 keyed in"), "tests passed: 3 keyed in")

    def test_escaped_quotes_do_not_end_a_quoted_secret(self) -> None:
        # The value runs to its closing quote, not the first (escaped) one.
        for raw, kept in (
            ('{"api_key": "prefix\\"leaked-suffix"}', '{"api_key": ***}'),
            ("{'password': 'ab\\'leaked-cd', 'n': 1}", "{'password': ***, 'n': 1}"),
            ('{"token": "ends-in-backslash\\\\", "n": 1}', '{"token": ***, "n": 1}'),
        ):
            with self.subTest(raw=raw):
                out = runner._redact(raw)
                self.assertNotIn("leaked", out)
                self.assertNotIn("backslash", out)
                self.assertEqual(out, kept)

    def test_unterminated_quoted_secret_is_masked_to_the_end(self) -> None:
        self.assertEqual(runner._redact('auth failed: {"password": "hunter2 trailing'),
                         'auth failed: {"password": ***')

    def test_secrets_running_across_the_pre_cut_are_masked(self) -> None:
        # The pre-cut (4 x limit) can remove a quoted secret's closing quote or
        # a URL password's "@"; the secret's start is still inside what is kept.
        limit = runner.REPORT_MAX_MESSAGE
        pad = "x" * 10
        secret = "S" * (5 * limit)
        for raw in (
            f'{pad} {{"password": "{secret}"}} tail',
            f"{pad} {{'secret': '{secret}'}} tail",
            f"{pad} connect postgres://earmark:{secret}@db:5432/x failed",
            f"{pad} password={secret} tail",
            f"{pad} Authorization: Bearer {secret} tail",
        ):
            with self.subTest(raw=raw[:40]):
                out = runner._report_text(raw)
                self.assertNotIn("SSS", out)
                self.assertLessEqual(len(out), limit)
                self.assertIn(runner._REDACTED, out)
        # The runner token is replaced before the cut, wherever it falls.
        out = runner._report_text("y" * (4 * limit - 3) + _TOKEN)
        self.assertNotIn(_TOKEN[:3], out.replace("y", ""))
        # An uncut message keeps an ordinary URL whole.
        self.assertEqual(runner._report_text("GET http://host:8080/api"), "GET http://host:8080/api")

    def test_lone_surrogates_are_replaced(self) -> None:
        out = runner._report_text("open /media/bad\udcffname.m4b failed")
        self.assertEqual(out, "open /media/bad?name.m4b failed")
        out.encode("utf-8")  # does not raise

    def test_huge_messages_stay_cheap(self) -> None:
        # A long word or a long run of URLs must not make the scan quadratic:
        # this runs on the logging path and on every heartbeat.
        import time as _time

        for blob in ("é" * 200_000, "ab://" * 40_000, "password" * 25_000):
            started = _time.perf_counter()
            out = runner._report_text(blob)
            self.assertLess(_time.perf_counter() - started, 0.5, blob[:10])
            self.assertLessEqual(len(out), runner.REPORT_MAX_MESSAGE)


class LogRingTests(_SelfReportCase):
    def setUp(self) -> None:
        super().setUp()
        self.ring = runner._LogRing(capacity=5)
        self.logger = runner.logging.getLogger("asr-runner.test-ring")
        self.logger.propagate = False
        self.logger.setLevel(runner.logging.DEBUG)
        self.logger.addHandler(self.ring)
        self.addCleanup(self.logger.removeHandler, self.ring)

    def test_only_warning_and_above_bounded_newest_kept(self) -> None:
        self.logger.info("info is not kept")
        for i in range(8):
            self.logger.warning("warn %d", i)
        self.logger.error("err")
        snap = self.ring.snapshot()
        self.assertEqual([r["message"] for r in snap], ["warn 4", "warn 5", "warn 6", "warn 7", "err"])
        self.assertEqual(snap[-1]["level"], "ERROR")
        self.assertEqual(snap[-1]["logger"], "asr-runner.test-ring")
        datetime.fromisoformat(snap[-1]["at"])  # RFC 3339

    def test_redacted_and_capped_before_it_enters_the_buffer(self) -> None:
        self.logger.warning("dsn postgres://u:hunter2@h/db token %s %s", _TOKEN, "z" * 3000)
        try:
            raise RuntimeError("Bearer leaked-bearer")
        except RuntimeError:
            self.logger.exception("failed")
        raw = list(self.ring._records)  # the buffer itself, not a snapshot
        blob = json.dumps(raw)
        for secret in ("hunter2", _TOKEN, "leaked-bearer"):
            self.assertNotIn(secret, blob)
        self.assertEqual(len(raw[0]["message"]), runner.REPORT_MAX_MESSAGE)
        self.assertIn("RuntimeError: Bearer ***", raw[1]["message"])

    def test_thread_safe_under_concurrent_logging(self) -> None:
        ring = runner._LogRing(capacity=50)
        logger = runner.logging.getLogger("asr-runner.test-ring-threads")
        logger.propagate = False
        logger.addHandler(ring)
        self.addCleanup(logger.removeHandler, ring)
        errors: list[BaseException] = []

        def spam(n: int) -> None:
            try:
                for i in range(300):
                    logger.warning("t%d %d", n, i)
                    if i % 50 == 0:
                        ring.snapshot()
            except BaseException as exc:  # noqa: BLE001
                errors.append(exc)

        threads = [threading.Thread(target=spam, args=(n,)) for n in range(6)]
        for t in threads:
            t.start()
        for t in threads:
            t.join()
        self.assertEqual(errors, [])
        self.assertEqual(len(ring.snapshot()), 50)

    def test_a_broken_record_never_raises(self) -> None:
        self.logger.warning("bad %d format", "not-a-number")  # getMessage raises
        self.assertEqual(self.ring.snapshot()[-1]["message"], "bad %d format")


class SelfReportHeartbeatTests(_SelfReportCase, _APITestCase):
    def setUp(self) -> None:
        _SelfReportCase.setUp(self)
        _APITestCase.setUp(self)
        self.api.route("POST", "/heartbeat", (204, None))
        runner._install_log_ring()
        self.addCleanup(runner.log.removeHandler, runner._log_ring)

    def body(self) -> dict[str, Any]:
        bodies = [r["body"] for r in self.api.requests if r["path"] == "/api/v1/asr/heartbeat"]
        self.assertEqual(len(bodies), 1)
        return bodies[0]

    def test_body_shape(self) -> None:
        gpu = {"name": "RTX 5090", "vramUsedMb": 5120, "vramTotalMb": 32607, "utilPercent": 87.0}
        runner._record_last_error(runner.LAST_ERROR_JOB_TRANSIENT, "job j: transient io")
        # No assertLogs here or below: it swaps the logger's handlers, ring included.
        with mock.patch.object(runner, "_gpu_stats", return_value=gpu):
            runner.log.warning("share slow")
            runner._runner_heartbeat(self.conn)
        b = self.body()
        self.assertEqual(set(b), {"version", "runner", "host", "pid", "startedAt", "gpu",
                                  "lastError", "logTail", "appliesLexicons"})
        self.assertIs(b["appliesLexicons"], runner.ASR_BIASING_ENABLED)
        self.assertEqual(b["version"], runner.RUNNER_VERSION)
        self.assertEqual(b["runner"], runner.RUNNER_IDENTITY)
        self.assertEqual(b["pid"], os.getpid())
        self.assertEqual(b["host"], socket.gethostname())
        self.assertEqual(b["startedAt"], runner.RUNNER_STARTED_AT)
        self.assertEqual(b["gpu"], gpu)
        self.assertEqual(set(b["lastError"]), {"message", "at", "kind"})
        self.assertEqual(b["lastError"]["kind"], "job_transient")
        self.assertEqual(b["logTail"][-1]["message"], "share slow")
        self.assertEqual(set(b["logTail"][-1]), {"at", "level", "logger", "message"})

    def test_gpu_failure_is_null(self) -> None:
        with mock.patch.object(runner, "_probe_gpu", side_effect=RuntimeError("nvml gone")):
            runner._runner_heartbeat(self.conn)
        self.assertIsNone(self.body()["gpu"])
        self.assertIsNone(self.body()["lastError"])

    def test_report_failure_still_sends_liveness(self) -> None:
        with mock.patch.object(runner, "_self_report", side_effect=RuntimeError("boom")), \
                self.assertLogs(runner.log, "DEBUG"):
            runner._runner_heartbeat(self.conn)
        self.assertEqual(self.body(), {"version": runner.RUNNER_VERSION})

    def test_caps_message_and_total_size(self) -> None:
        with mock.patch.object(runner, "_gpu_stats", return_value=None):
            for i in range(60):
                runner.log.warning("%02d %s", i, "é" * 5000)
            runner._record_last_error(runner.LAST_ERROR_CLAIM_LOOP, "q" * 9000)
            runner._runner_heartbeat(self.conn)
        raw = [r["raw"] for r in self.api.requests if r["path"] == "/api/v1/asr/heartbeat"][0]
        b = json.loads(raw)
        self.assertLessEqual(len(raw), runner.REPORT_MAX_BYTES + 200)  # + "version"
        tail = b["logTail"]
        self.assertTrue(0 < len(tail) <= runner.REPORT_MAX_LOG_RECORDS)
        self.assertTrue(all(len(e["message"]) <= runner.REPORT_MAX_MESSAGE for e in tail))
        self.assertEqual(tail[-1]["message"][:2], "59", "the newest records are kept")
        self.assertLess(int(tail[0]["message"][:2]), 59)
        self.assertEqual([int(e["message"][:2]) for e in tail],
                         list(range(60 - len(tail), 60)), "oldest dropped first, order kept")
        self.assertEqual(len(b["lastError"]["message"]), runner.REPORT_MAX_MESSAGE)
        report = runner._self_report()
        self.assertLessEqual(runner._report_size(report), runner.REPORT_MAX_BYTES)

    def test_nothing_secret_leaves_the_process(self) -> None:
        with mock.patch.object(runner, "_gpu_stats", return_value=None):
            runner.log.warning("db postgres://earmark:hunter2@pg/earmark down; token=%s", _TOKEN)
            runner.log.error("header Authorization: Bearer %s", "zzz-bearer")
            runner._record_last_error(runner.LAST_ERROR_JOB_FAILED, f"password=pw123 {_TOKEN}")
            runner._runner_heartbeat(self.conn)
        req = self.api.last()
        blob = req["raw"].decode("utf-8")
        for secret in ("hunter2", _TOKEN, "zzz-bearer", "pw123"):
            self.assertNotIn(secret, blob)
        self.assertIn("earmark:***@pg", blob)
        # …while the request itself still authenticates with the real token.
        self.assertEqual(req["headers"]["authorization"], f"Bearer {_TOKEN}")

    def test_a_lone_surrogate_does_not_drop_the_report(self) -> None:
        # A non-UTF-8 file name decoded with surrogateescape reaches a log line;
        # the report must still encode, gpu and the other records included.
        gpu = {"name": "RTX 5090", "vramUsedMb": 1.0, "vramTotalMb": 2.0, "utilPercent": 3.0}
        with mock.patch.object(runner, "_gpu_stats", return_value=gpu):
            runner.log.warning("before")
            runner.log.warning("cannot open %s", "/media/bad\udcffname.m4b")
            runner._record_last_error(runner.LAST_ERROR_JOB_FAILED, "job j: \udcff")
            runner.log.warning("after")
            runner._runner_heartbeat(self.conn)
        b = self.body()
        self.assertEqual(b["gpu"], gpu)
        self.assertEqual([e["message"] for e in b["logTail"]],
                         ["before", "cannot open /media/bad?name.m4b", "after"])
        self.assertEqual(b["lastError"]["message"], "job j: ?")

    def test_a_lone_surrogate_in_identity_or_gpu_name_does_not_drop_the_report(self) -> None:
        # RUNNER_IDENTITY and the GPU name come from the environment / driver;
        # a lone surrogate there must not make the report unserializable.
        with mock.patch.object(runner, "RUNNER_IDENTITY", "gpu-host\udcff"), \
                mock.patch.object(runner, "_gpu_from_torch",
                                  return_value={"name": "RTX\udcff", "vramUsedMb": 1.0,
                                                "vramTotalMb": 2.0, "utilPercent": 3.0}), \
                mock.patch.dict(runner._gpu_cache, {"at": None, "value": None}):
            runner.log.warning("still here")
            runner._runner_heartbeat(self.conn)
        b = self.body()
        self.assertEqual(b["runner"], "gpu-host?")
        self.assertEqual(b["gpu"]["name"], "RTX?")
        self.assertEqual(b["logTail"][-1]["message"], "still here")

    def test_a_warning_during_the_heartbeat_does_not_recurse(self) -> None:
        # A 401 makes _status_error log a WARNING (the auth hint) while the
        # heartbeat request is in flight; the ring records it, nothing re-sends.
        self.api.route("POST", "/heartbeat", (401, {"error": "unauthorized"}))
        runner._api_hint_logged.clear()
        with mock.patch.object(runner, "_gpu_stats", return_value=None):
            runner._runner_heartbeat(self.conn)
        self.assertEqual(len(self.api.requests), 1)
        self.assertIn("HTTP 401", runner._log_ring.snapshot()[-1]["message"])


class GpuProbeTests(_SelfReportCase):
    def _torch(self, *, fail: bool = False) -> Any:
        cuda = types.SimpleNamespace(
            is_available=lambda: True,
            current_device=lambda: 0,
            get_device_name=lambda dev: "NVIDIA GeForce RTX 5090",
            mem_get_info=(mock.Mock(side_effect=RuntimeError("cuda gone")) if fail
                          else (lambda dev: (28 * 2**30, 32 * 2**30))),
        )
        return types.SimpleNamespace(cuda=cuda)

    def _nvml(self) -> Any:
        return types.SimpleNamespace(
            nvmlInit=lambda: None, nvmlShutdown=lambda: None,
            nvmlDeviceGetHandleByIndex=lambda i: "h",
            nvmlDeviceGetUtilizationRates=lambda h: types.SimpleNamespace(gpu=87),
            nvmlDeviceGetMemoryInfo=lambda h: types.SimpleNamespace(used=2**30, total=2**31),
            nvmlDeviceGetName=lambda h: b"nvml-name",
        )

    def test_torch_plus_pynvml(self) -> None:
        with mock.patch.dict(sys.modules, {"torch": self._torch(), "pynvml": self._nvml()}), \
                mock.patch.object(runner.shutil, "which") as which:
            stats = runner._probe_gpu()
        self.assertEqual(stats, {"name": "NVIDIA GeForce RTX 5090", "vramUsedMb": 4096,
                                 "vramTotalMb": 32768, "utilPercent": 87.0})
        which.assert_not_called()  # pynvml answered: nvidia-smi is not spawned

    def test_nvidia_smi_fallback(self) -> None:
        done = subprocess.CompletedProcess([], 0, stdout="87, 5120, 32607, NVIDIA GeForce RTX 5090\n")
        with mock.patch.dict(sys.modules, {"torch": None, "pynvml": None}), \
                mock.patch.object(runner.shutil, "which", return_value="/usr/bin/nvidia-smi"), \
                mock.patch.object(runner.subprocess, "run", return_value=done) as run:
            stats = runner._probe_gpu()
        self.assertEqual(stats, {"name": "NVIDIA GeForce RTX 5090", "vramUsedMb": 5120.0,
                                 "vramTotalMb": 32607.0, "utilPercent": 87.0})
        args, kwargs = run.call_args
        self.assertIn("--query-gpu=utilization.gpu,memory.used,memory.total,name", args[0])
        self.assertEqual(kwargs["timeout"], runner.NVIDIA_SMI_TIMEOUT_SECONDS)

    def test_every_source_failing_is_none(self) -> None:
        with mock.patch.dict(sys.modules, {"torch": self._torch(fail=True), "pynvml": None}), \
                mock.patch.object(runner.shutil, "which", return_value="/usr/bin/nvidia-smi"), \
                mock.patch.object(runner.subprocess, "run",
                                  side_effect=subprocess.TimeoutExpired("nvidia-smi", 5)):
            self.assertIsNone(runner._probe_gpu())
        with mock.patch.dict(sys.modules, {"torch": None, "pynvml": None}), \
                mock.patch.object(runner.shutil, "which", return_value=None):
            self.assertIsNone(runner._probe_gpu())

    def test_rate_limited_and_cached(self) -> None:
        with mock.patch.object(runner, "_probe_gpu", return_value={"name": "g"}) as probe:
            self.assertEqual(runner._gpu_stats(now=1000.0), {"name": "g"})
            runner._gpu_stats(now=1030.0)
            self.assertEqual(probe.call_count, 1, "cached within the interval")
            runner._gpu_stats(now=1000.0 + runner.GPU_STATS_INTERVAL_SECONDS)
            self.assertEqual(probe.call_count, 2)
        with mock.patch.object(runner, "_probe_gpu", side_effect=RuntimeError("x")) as probe:
            self.assertIsNone(runner._gpu_stats(now=5000.0))
            self.assertIsNone(runner._gpu_stats(now=5001.0))
            self.assertEqual(probe.call_count, 1, "a failure is cached too")


# ── Nemotron pass + drop guard (CONTRACT §2.22) ───────────────────────────────
import urllib.error  # noqa: E402
import wave  # noqa: E402


def _synthetic_words(n: int = 400) -> list[list[Any]]:
    """n distinct letter-only words, 0.3 s each, 0.1 s apart, with a 0.5 s pause
    after every tenth word: [[word, start, end], ...]."""
    cons, vows = "bdfgklmnprstvz", "aeiou"
    vocab = [a + b + c + d + e for a in cons for b in vows for c in cons for d in vows for e in "nrs"]
    rows: list[list[Any]] = []
    t = 0.0
    for i in range(n):
        rows.append([vocab[i * 7], round(t, 3), round(t + 0.3, 3)])
        t += 0.4 + (0.5 if i % 10 == 9 else 0.0)
    return rows


def _text(rows: list[list[Any]]) -> str:
    return " ".join(r[0] for r in rows)


def _between(rows: list[list[Any]], a: float, b: float) -> list[list[Any]]:
    return [r for r in rows if a <= r[1] < b]


class NemotronConfigTests(unittest.TestCase):
    def test_off_by_default_and_unread(self) -> None:
        self.assertFalse(runner.ASR_NEMOTRON_ENABLED, "the test env leaves it off")
        cfg = runner._nemotron_config({"ASR_NEMOTRON_URL": "not a url",
                                       "ASR_NEMOTRON_CONCURRENCY": "lots"}, diarize=True)
        self.assertFalse(cfg["enabled"])
        self.assertEqual(cfg["url"], "http://127.0.0.1:8080", "off: other vars are not read")
        self.assertEqual(cfg["concurrency"], 4)

    def test_flag_forms(self) -> None:
        for raw, want in (("true", True), ("ON", True), ("1", True), ("yes", True),
                          ("false", False), ("0", False), ("", False), (None, False)):
            self.assertIs(runner._parse_flag("X", raw), want, raw)
        with self.assertRaises(ValueError):
            runner._parse_flag("ASR_NEMOTRON_ENABLED", "ture")

    def test_enabled_reads_and_validates(self) -> None:
        cfg = runner._nemotron_config({
            "ASR_NEMOTRON_ENABLED": "true", "ASR_NEMOTRON_URL": "http://127.0.0.1:9000/",
            "ASR_NEMOTRON_SERVER_CMD": '["nemo-speech", "serve", "--port", "9000"]',
            "ASR_NEMOTRON_MODEL_FILE": "/m/model.gguf", "ASR_NEMOTRON_CONCURRENCY": "2",
            "ASR_NEMOTRON_REQUEST_TIMEOUT_SECONDS": "45",
        }, diarize=False)
        self.assertEqual(cfg["url"], "http://127.0.0.1:9000")
        self.assertEqual(cfg["server_cmd"], ["nemo-speech", "serve", "--port", "9000"])
        self.assertEqual(cfg["model_file"], Path("/m/model.gguf"))
        self.assertEqual((cfg["concurrency"], cfg["request_timeout"]), (2, 45.0))
        self.assertEqual(cfg["window"], 300.0)
        self.assertEqual(cfg["request_attempts"], 3)
        for env in ({"ASR_NEMOTRON_URL": "ftp://x"}, {"ASR_NEMOTRON_URL": "http://u:p@h"},
                    {"ASR_NEMOTRON_URL": "http://h/?q"},
                    {"ASR_NEMOTRON_SERVER_CMD": "nemo-speech serve"},
                    {"ASR_NEMOTRON_SERVER_CMD": "[]"}, {"ASR_NEMOTRON_SERVER_CMD": '["", "x"]'},
                    {"ASR_NEMOTRON_CONCURRENCY": "0"}, {"ASR_NEMOTRON_REQUEST_ATTEMPTS": "1.5"},
                    {"ASR_NEMOTRON_WINDOW_SECONDS": "nan"}):
            with self.subTest(env=env), self.assertRaises(ValueError):
                runner._nemotron_config({"ASR_NEMOTRON_ENABLED": "1", **env}, diarize=False)

    def test_refused_with_diarization(self) -> None:
        with self.assertRaises(ValueError):
            runner._nemotron_config({"ASR_NEMOTRON_ENABLED": "true"}, diarize=True)


class GuardTextAndAlignTests(unittest.TestCase):
    def test_keys_ignore_case_punctuation_numbers_and_possessives(self) -> None:
        self.assertEqual(runner._tn_keys("Mr. Harker's 1897 diary, to-day!"),
                         ["mister", "harker", "eighteen", "ninety", "seven", "diary", "today"])
        self.assertEqual(runner._tn_keys("Chapter IV — Tiān"), ["chapter", "four", "tian"])

    def test_dropped_span_inside_the_anchored_range(self) -> None:
        ref = [r[0] for r in _synthetic_words(120)]
        hyp = ref[:50] + ref[62:]
        al = runner._al_align(ref, hyp)
        self.assertEqual(runner._al_dropped_spans(al, ref, hyp), [(50, 62)])

    def test_unanchored_tail_counts_as_dropped(self) -> None:
        ref = [r[0] for r in _synthetic_words(120)]
        hyp = ref[:100]
        al = runner._al_align(ref, hyp)
        self.assertEqual(runner._al_dropped_spans(al, ref, hyp), [(100, 120)])


class GuardTrackTests(unittest.TestCase):
    """The guard on synthetic tracks: alignment, retries, fills."""

    def setUp(self) -> None:
        self.ref = _synthetic_words(400)
        self.duration = self.ref[-1][2] + 1.0
        self.pauses = runner._reference_pauses(self.ref)

    def run_guard(self, text: str, transcribe: Any = None, meta: Any = None) -> tuple[Any, dict[str, Any]]:
        raw = {"windows": [[0.0, self.duration, text]], "window_meta": meta or [None]}
        return runner._guard_track(self.ref, raw, [], self.pauses, self.duration, transcribe)

    def test_clean_track_passes_untouched(self) -> None:
        final, rep = self.run_guard(_text(self.ref))
        self.assertEqual(rep["counts"]["flags"], 0)
        self.assertEqual(rep["filled_words"], 0)
        self.assertEqual([w.raw for w in final], [r[0] for r in self.ref])
        rows = runner._g_word_rows(final, runner._GRef.build(self.ref))
        self.assertEqual(rows, [[w, s, e] for w, s, e in self.ref], "times from the reference")

    def test_drop_is_filled_from_the_reference_and_marked(self) -> None:
        text = _text(self.ref[:100] + self.ref[130:])
        final, rep = self.run_guard(text)  # no retries
        self.assertEqual(rep["counts"]["flags_by_kind"], {"drop": 1})
        self.assertEqual(rep["flags"][0]["words"], 30)
        self.assertEqual(rep["clips"][0]["result"], "not_tried")
        self.assertEqual(rep["filled_words"], 30)
        self.assertEqual([w.raw for w in final], [r[0] for r in self.ref])
        rows = runner._g_word_rows(final, runner._GRef.build(self.ref))
        self.assertEqual([r[0] for r in rows if len(r) == 4], [r[0] for r in self.ref[100:130]])
        self.assertTrue(all(r[3] == "ref" for r in rows if len(r) == 4))
        self.assertEqual(rep["residual"]["longest_run"], 0)

    def test_short_miss_is_left_unresolved(self) -> None:
        final, rep = self.run_guard(_text(self.ref[:100] + self.ref[106:]))
        self.assertEqual(rep["counts"]["flags_by_kind"], {"drop": 1})
        self.assertEqual(rep["counts"]["unresolved"], 1)
        self.assertEqual(rep["filled_words"], 0)
        self.assertEqual(len(final), 394)

    def test_retry_on_a_short_clip_splices_the_clean_try(self) -> None:
        calls: list[tuple[float, float, int]] = []

        def transcribe(a: float, b: float, attempt: int) -> str:
            calls.append((a, b, attempt))
            return _text(_between(self.ref, a, b))

        final, rep = self.run_guard(_text(self.ref[:100] + self.ref[130:]), transcribe)
        self.assertEqual(len(calls), 1, "the first (greedy) try was clean")
        a, b, attempt = calls[0]
        self.assertEqual(attempt, 0)
        self.assertLessEqual(b - a, runner._GUARD_TH["retry_max"])
        self.assertLessEqual(a, self.ref[100][1])
        self.assertGreaterEqual(b, self.ref[129][2])
        self.assertIn(a, self.pauses + [0.0], "clips start at a reference pause")
        self.assertEqual(rep["counts"]["retry_ok"], 1)
        self.assertEqual(rep["filled_words"], 0, "nothing filled: Nemotron's own words")
        self.assertEqual([w.raw for w in final], [r[0] for r in self.ref])
        self.assertTrue(all(w.src == "n" for w in final))

    def test_failed_retries_then_fill(self) -> None:
        tries: list[int] = []

        def transcribe(a: float, b: float, attempt: int) -> str:
            tries.append(attempt)
            if attempt == 1:
                raise RuntimeError("nemo-speech: no reply in 2 attempt(s)")
            return _text(_between(self.ref, a, b)[:5])  # cut short again

        final, rep = self.run_guard(_text(self.ref[:100] + self.ref[130:]), transcribe)
        self.assertEqual(tries, [0, 1, 2], "greedy, then two sampled tries")
        clip = rep["clips"][0]
        self.assertEqual(clip["result"], "failed")
        self.assertIn("error RuntimeError", clip["tries"][1]["why"][0])
        self.assertEqual(rep["filled_words"], 30)
        self.assertEqual([w.raw for w in final], [r[0] for r in self.ref])

    def test_lost_claim_stops_the_retries(self) -> None:
        def transcribe(a: float, b: float, attempt: int) -> str:
            raise runner._ClaimLost("taken")

        with self.assertRaises(runner._ClaimLost):
            self.run_guard(_text(self.ref[:100] + self.ref[130:]), transcribe)

    def test_loop_and_invented_window_are_flagged_and_filled(self) -> None:
        loop = " ".join([_text(self.ref[200:208])] * 6)
        text = _text(self.ref[:200]) + " " + loop + " " + _text(self.ref[208:])
        final, rep = self.run_guard(text)
        self.assertIn("loop", rep["counts"]["flags_by_kind"])
        # A window flag fills its clip whole from the reference.
        self.assertEqual([w.raw for w in final], [r[0] for r in self.ref])

    def test_insert_is_kept_unverified(self) -> None:
        # 16 short words: an insert, but too few letters to fail the window's ratio.
        extra = " ".join(f"q{chr(97 + i)}{chr(97 + i)}" for i in range(16))
        text = _text(self.ref[:200]) + " " + extra + " " + _text(self.ref[200:])
        final, rep = self.run_guard(text)
        self.assertEqual(rep["counts"]["flags_by_kind"], {"insert": 1})
        self.assertEqual(rep["counts"]["unverified"], 1)
        self.assertEqual(len(final), 416, "kept: it may be speech parakeet missed")

    def seam_duplicate(self, shift: float) -> list[list[Any]]:
        """The reference with words 100-133 said again right after themselves,
        ``shift`` s earlier than the first time (worm-ouroboros-24 at 600 s:
        parakeet repeated a 34-word passage with identical timestamps)."""
        again = [[w, round(s - shift, 3), round(e - shift, 3)] for w, s, e in self.ref[100:134]]
        return self.ref[:134] + again + self.ref[134:]

    def test_reference_seam_duplicate_is_collapsed_not_a_drop(self) -> None:
        for shift in (0.0, 0.05):  # identical, then overlapping, timestamps
            with self.subTest(shift=shift):
                ref = self.seam_duplicate(shift)
                raw = {"windows": [[0.0, self.duration, _text(self.ref)]], "window_meta": [None]}
                final, rep = runner._guard_track(ref, raw, [], self.pauses, self.duration, None)
                self.assertEqual(rep["counts"]["flags"], 0, rep["flags"])
                self.assertEqual(rep["counts"]["ref_duplicates"], 34)
                self.assertEqual(rep["ref_words"], 400)
                self.assertEqual([w.raw for w in final], [r[0] for r in self.ref])
                rows = runner._g_word_rows(final, runner._GRef.build(ref))
                self.assertEqual(rows, [[w, s, e] for w, s, e in self.ref])

    def test_dedupe_keeps_words_the_book_repeats(self) -> None:
        rows = [["the", 0.0, 0.2], ["end", 0.3, 0.6], ["the", 0.7, 0.9], ["end", 1.0, 1.3],
                ["the", 1.3, 1.5]]
        self.assertEqual(runner._g_dedupe_ref(rows), (rows, 0), "touching is not overlapping")
        self.assertEqual(runner._g_dedupe_ref(rows + [["the", 0.7, 0.9], ["The", 1.2, 1.4]]),
                         (rows, 2))
        self.assertEqual(runner._g_dedupe_ref([["a", 1.0, 1.0], ["a", 1.0, 1.0]]),
                         ([["a", 1.0, 1.0]], 1), "zero-length words at one instant")

    def test_inverted_fill_span_is_skipped_and_counted(self) -> None:
        # The repeat sits 0.35 s earlier: no overlap, so it survives the dedupe
        # and the reference runs backwards. The missing run's next word starts
        # before its first, so there is no span to fill from.
        ref = self.seam_duplicate(0.35)
        raw = {"windows": [[0.0, self.duration, _text(self.ref)]], "window_meta": [None]}
        with self.assertLogs(runner.log, "WARNING") as logs:
            final, rep = runner._guard_track(ref, raw, [], self.pauses, self.duration, None)
        self.assertEqual(rep["counts"]["ref_duplicates"], 0)
        self.assertEqual(rep["counts"]["flags_by_kind"], {"drop": 1})
        self.assertEqual(rep["counts"]["skipped_invalid_span"], 1)
        self.assertEqual(rep["counts"]["fills"], 0)
        self.assertEqual([s["action"] for s in rep["spans"]], ["skipped_invalid_span"])
        self.assertEqual(rep["spans"][0]["ref_words"], 34)
        self.assertEqual(rep["filled_words"], 0)
        self.assertEqual(len(final), 400, "Nemotron's words untouched")
        self.assertIn("empty fill span", logs.output[0])

    def test_rate_rule_uses_the_median(self) -> None:
        wins = [[0.0, 50.0], [50.0, 100.0], [100.0, 150.0], [150.0, self.duration]]
        raw = {"windows": [[a, b, _text(_between(self.ref, a, b))] for a, b in wins],
               "window_meta": [{"usage": {"completion_tokens": n}} for n in (120, 120, 40, 120)]}
        _, rep = runner._guard_track(self.ref, raw, [], self.pauses, self.duration, None)
        self.assertEqual([f["window"] for f in rep["flags"] if f["kind"] == "rate"], [2])


class NemotronWindowTests(unittest.TestCase):
    def test_pauses_are_reference_gap_midpoints(self) -> None:
        rows = [["a", 0.0, 1.0], ["b", 1.1, 2.0], ["c", 2.5, 3.0]]
        self.assertEqual(runner._reference_pauses(rows), [2.25])

    def test_windows_cut_at_the_last_pause_past_half(self) -> None:
        self.assertEqual(runner._plan_windows(700.0, [100.0, 200.0, 290.0, 310.0, 560.0], 300.0),
                         [(0.0, 290.0), (290.0, 560.0), (560.0, 700.0)])
        self.assertEqual(runner._plan_windows(650.0, [10.0], 300.0),
                         [(0.0, 300.0), (300.0, 600.0), (600.0, 650.0)], "hard cut without a pause")

    def test_wav_slice(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / "a.wav"
            _write_wav(path, 3.0)
            data = runner._wav_slice(path, 1.0, 2.5)
        with wave.open(io.BytesIO(data)) as w:
            self.assertEqual((w.getframerate(), w.getnchannels(), w.getnframes()), (16000, 1, 24000))


def _write_wav(path: Path, seconds: float) -> None:
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(16000)
        w.writeframes(b"\x00\x00" * int(seconds * 16000))


class _NemotronStub:
    """A tiny nemo-speech stand-in on 127.0.0.1: GET /v1/models and POST
    /v1/chat/completions; `hang` makes the first N completions sleep."""

    def __init__(self, hang: int = 0, hang_seconds: float = 1.0, status: int = 200) -> None:
        stub = self
        self.bodies: list[dict[str, Any]] = []
        self.hang, self.hang_seconds, self.status = hang, hang_seconds, status

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *_a: Any) -> None:
                pass

            def _send(self, code: int, doc: Any) -> None:
                data = json.dumps(doc).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self) -> None:  # noqa: N802
                self._send(200, {"data": [{"id": "salm"}]})

            def do_POST(self) -> None:  # noqa: N802
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                stub.bodies.append(body)
                if stub.hang > 0:
                    stub.hang -= 1
                    import time as _t
                    _t.sleep(stub.hang_seconds)
                    return
                if stub.status != 200:
                    self._send(stub.status, {"error": "bad"})
                    return
                self._send(200, {"choices": [{"message": {"content": " Hello there. "},
                                              "finish_reason": "stop"}],
                                 "usage": {"completion_tokens": 3}})

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.daemon_threads = True
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


class NemotronClientTests(unittest.TestCase):
    def setUp(self) -> None:
        self.stub = _NemotronStub()
        self.addCleanup(self.stub.close)

    def test_deadline(self) -> None:
        self.assertEqual(runner._nemotron_deadline(300.0, 0), 60.0)
        self.assertEqual(runner._nemotron_deadline(1200.0, 0), 150.0)
        self.assertEqual(runner._nemotron_deadline(300.0, 45), 45.0)

    def test_request_carries_the_lexicon_whole_and_greedy(self) -> None:
        client = runner._NemotronClient(self.stub.url, "salm")
        text, meta = client.transcribe(b"RIFF", 10.0, ["Kwisatz Haderach", "Muad'Dib"])
        self.assertEqual(text, "Hello there.")
        self.assertEqual(meta, {"finish_reason": "stop", "usage": {"completion_tokens": 3}})
        body = self.stub.bodies[0]
        self.assertEqual(body["model"], "salm")
        self.assertEqual(body["language"], "en")
        self.assertEqual(body["timestamp_granularities"], ["word"])
        parts = body["messages"][0]["content"]
        self.assertEqual(parts[0], {"type": "text", "text":
                                    "Transcribe with punctuation and capitalization. "
                                    "Context terms: Kwisatz Haderach, Muad'Dib."})
        self.assertEqual(parts[1]["input_audio"]["format"], "wav")
        self.assertNotIn("temperature", body)
        self.assertNotIn("seed", body)
        client.transcribe(b"RIFF", 10.0, ["X"], temperature=0.2, seed=2)
        self.assertEqual((self.stub.bodies[1]["temperature"], self.stub.bodies[1]["seed"]), (0.2, 2))

    def test_hung_request_is_abandoned_and_sent_again(self) -> None:
        self.stub.hang = 1
        client = runner._NemotronClient(self.stub.url, "salm")
        with mock.patch.object(runner, "ASR_NEMOTRON_REQUEST_TIMEOUT", 0.3), \
                self.assertLogs(runner.log, "WARNING"):
            text, _ = client.transcribe(b"RIFF", 10.0, [])
        self.assertEqual(text, "Hello there.")
        self.assertEqual(len(self.stub.bodies), 2, "resent after the deadline")

    def test_gives_up_after_the_attempts(self) -> None:
        self.stub.hang = 5
        client = runner._NemotronClient(self.stub.url, "salm")
        with mock.patch.object(runner, "ASR_NEMOTRON_REQUEST_TIMEOUT", 0.2), \
                self.assertLogs(runner.log, "WARNING"), \
                self.assertRaisesRegex(RuntimeError, "no reply in 2 attempt"):
            client.transcribe(b"RIFF", 10.0, [], attempts=2)
        self.assertEqual(len(self.stub.bodies), 2)

    def test_http_error_is_not_resent(self) -> None:
        self.stub.status = 500
        client = runner._NemotronClient(self.stub.url, "salm")
        with self.assertRaisesRegex(RuntimeError, "HTTP 500"):
            client.transcribe(b"RIFF", 10.0, [])
        self.assertEqual(len(self.stub.bodies), 1)

    def test_model_id_and_answers(self) -> None:
        opener = runner._nemotron_opener()
        self.assertEqual(runner._nemotron_model_id(self.stub.url, opener, 5), "salm")
        self.assertTrue(runner._nemotron_answers(self.stub.url, opener))
        self.assertFalse(runner._nemotron_answers("http://127.0.0.1:9", opener))


class _FakeProc:
    def __init__(self, exit_code: int | None = None) -> None:
        self.exit_code = exit_code
        self.terminated = self.killed = False

    def poll(self) -> int | None:
        return self.exit_code

    def terminate(self) -> None:
        self.terminated = True
        self.exit_code = 0

    def kill(self) -> None:
        self.killed = True

    def wait(self, timeout: float | None = None) -> int:
        return 0


class NemotronServerTests(unittest.TestCase):
    def setUp(self) -> None:
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.log = Path(d.name) / "serve.log"
        self.events: list[str] = []

    def server(self, answers: list[bool], proc: _FakeProc) -> Any:
        def popen(cmd: list[str], **kw: Any) -> _FakeProc:
            self.events.append("start " + " ".join(cmd))
            return proc

        srv = runner._NemotronServer("http://127.0.0.1:1", ["nemo-speech", "serve"], 5.0,
                                     popen=popen, log_path=self.log, poll_seconds=0)
        seq = iter(answers)
        patches = (
            mock.patch.object(runner, "_nemotron_answers", side_effect=lambda *_: next(seq)),
            mock.patch.object(runner, "_nemotron_model_id", side_effect=lambda *_: "salm"),
        )
        for p in patches:
            p.start()
            self.addCleanup(p.stop)
        return srv

    def test_managed_session_parks_starts_stops_unparks(self) -> None:
        proc = _FakeProc()
        srv = self.server([False], proc)
        with srv.session(lambda: self.events.append("park"),
                         lambda: self.events.append("unpark")) as (model_id, start_sec):
            self.events.append("pass")
            self.assertEqual(model_id, "salm")
            self.assertIsInstance(start_sec, float)
            self.assertTrue(srv.running)
        self.assertEqual(self.events, ["park", "start nemo-speech serve", "pass", "unpark"])
        self.assertTrue(proc.terminated)
        self.assertFalse(srv.running)

    def test_refuses_when_something_already_answers(self) -> None:
        srv = self.server([True], _FakeProc())
        with self.assertRaisesRegex(RuntimeError, "already answers"):
            with srv.session(lambda: self.events.append("park"), lambda: self.events.append("unpark")):
                pass
        self.assertEqual(self.events, [], "nothing parked, nothing started")

    def test_server_exiting_while_loading_unparks(self) -> None:
        srv = self.server([False], _FakeProc(exit_code=3))
        with mock.patch.object(runner, "_nemotron_model_id", side_effect=OSError("refused")):
            with self.assertRaisesRegex(RuntimeError, "exited with code 3"):
                with srv.session(lambda: self.events.append("park"),
                                 lambda: self.events.append("unpark")):
                    self.fail("never reached")
        self.assertEqual(self.events[-1], "unpark")

    def test_unmanaged_only_asks_for_the_model(self) -> None:
        srv = runner._NemotronServer("http://127.0.0.1:1", None, 5.0)
        with mock.patch.object(runner, "_nemotron_model_id", return_value="salm"):
            with srv.session(lambda: self.fail("no park"), lambda: self.fail("no unpark")) as got:
                self.assertEqual(got, ("salm", None))


class _RefProvider(runner.ASRProvider):
    """The parakeet stand-in: returns a fixed result, records park/unpark."""

    def __init__(self, result: dict[str, Any]) -> None:
        self.result = result
        self.calls: list[tuple[Any, ...]] = []
        self.parks = self.unparks = 0

    def load(self) -> None:
        pass

    def transcribe(self, audio_path: Path, bias_terms: Any = None, bias_source: Any = None) -> dict[str, Any]:
        self.calls.append((audio_path, bias_terms, bias_source))
        return dict(self.result)

    def capabilities(self) -> set[str]:
        return {"word_timestamps"}

    def park(self) -> None:
        self.parks += 1

    def unpark(self) -> None:
        self.unparks += 1


class _FakeSession:
    def __init__(self) -> None:
        self.entered = 0
        self.managed = True
        self.stopped = 0

    def session(self, before_start: Any = None, after_stop: Any = None) -> Any:
        import contextlib as _cl

        @_cl.contextmanager
        def cm() -> Any:
            self.entered += 1
            before_start()
            try:
                yield "salm", 21.5
            finally:
                after_stop()
        return cm()

    def stop(self) -> None:
        self.stopped += 1


class _FakeClient:
    """Answers each window with the reference words it covers, minus `drop`."""

    def __init__(self, ref: list[list[Any]], drop: tuple[int, int] | None = None,
                 fail: Exception | None = None) -> None:
        self.ref, self.drop, self.fail = ref, drop, fail
        self.calls: list[tuple[float, list[str], Any]] = []

    def transcribe(self, wav: bytes, seconds: float, terms: list[str], **kw: Any) -> tuple[str, dict[str, Any]]:
        if self.fail is not None:
            raise self.fail
        with wave.open(io.BytesIO(wav)) as w:
            self.calls.append((w.getnframes() / 16000, terms, kw.get("temperature")))
        a, b = self.window
        rows = [r for i, r in enumerate(self.ref) if a <= r[1] < b
                and not (self.drop and self.drop[0] <= i < self.drop[1] and kw.get("temperature") is None
                         and not kw.get("attempts"))]
        return _text(rows), {"finish_reason": "stop", "usage": None}


class NemotronProviderTests(unittest.TestCase):
    def setUp(self) -> None:
        self.ref_rows = _synthetic_words(400)
        words = [{"word": w, "start": s, "end": e, "score": None, "speaker": None}
                 for w, s, e in self.ref_rows]
        segments = runner._words_to_segments(words, [None] * len(words))
        self.duration = self.ref_rows[-1][2] + 1.0
        self.reference = ApiMarkDoneTests.result(self)  # type: ignore[arg-type]
        self.reference.update(duration_seconds=self.duration, segments=segments,
                              raw_text=" ".join(s["text"] for s in segments))
        d = tempfile.TemporaryDirectory()
        self.addCleanup(d.cleanup)
        self.wav = Path(d.name) / "mono.wav"

        def to_mono(_path: Path, seconds: float) -> Path:
            _write_wav(self.wav, seconds)
            return self.wav

        p = mock.patch.object(runner, "_to_mono_wav", side_effect=to_mono)
        p.start()
        self.addCleanup(p.stop)

    def provider(self, client: _FakeClient) -> tuple[Any, _RefProvider, _FakeSession]:
        ref = _RefProvider(self.reference)
        session = _FakeSession()

        real_slice = runner._wav_slice

        def slicing(path: Path, a: float, b: float) -> bytes:
            client.window = (a, b)
            return real_slice(path, a, b)

        p = mock.patch.object(runner, "_wav_slice", side_effect=slicing)
        p.start()
        self.addCleanup(p.stop)
        p = mock.patch.object(runner, "ASR_NEMOTRON_CONCURRENCY", 1)  # the fake is not thread-safe
        p.start()
        self.addCleanup(p.stop)
        return runner.NemotronGuardProvider(ref, session, lambda model_id: client), ref, session

    def test_no_lexicon_keeps_parakeet_and_starts_nothing(self) -> None:
        prov, ref, session = self.provider(_FakeClient(self.ref_rows))
        for terms, source in ((None, None), (["Herbert"], runner.BIAS_SOURCE_BIAS_TERMS)):
            out = prov.transcribe(Path("/b/x.m4b"), terms, source)
            self.assertEqual({k: v for k, v in out.items() if k != "asr_guard"}, self.reference)
            self.assertEqual(out["asr_guard"], {"outcome": "fallback", "version": "drop_guard@v1",
                                                "reason": "no_lexicon"})
        self.assertEqual(session.entered, 0, "no server, no park")
        self.assertEqual(ref.parks, 0)
        self.assertEqual(ref.calls[1][1:], (["Herbert"], runner.BIAS_SOURCE_BIAS_TERMS),
                         "parakeet still gets its terms")

    def test_lexicon_runs_nemotron_with_the_guard(self) -> None:
        client = _FakeClient(self.ref_rows, drop=(100, 130))
        prov, ref, session = self.provider(client)
        terms = ["Kwisatz Haderach", "Muad'Dib"]
        with mock.patch.object(runner, "ASR_NEMOTRON_WINDOW_SECONDS", 60.0), \
                mock.patch.object(runner, "_NEMOTRON_MODEL_SHA256", "a" * 64):
            out = prov.transcribe(Path("/b/x.m4b"), terms, runner.BIAS_SOURCE_LEXICON)
        self.assertEqual((ref.parks, ref.unparks, session.entered), (1, 1, 1),
                         "parakeet parked around the pass")
        windows = [c for c in client.calls if c[2] is None and c[0] <= 60.0]
        self.assertGreater(len(windows), 3)
        self.assertTrue(all(c[1] == terms for c in client.calls), "lexicon terms on every request")
        self.assertEqual([w["word"] for s in out["segments"] for w in s["words"]],
                         [r[0] for r in self.ref_rows])
        guard = out["asr_guard"]
        self.assertEqual(guard["outcome"], "nemotron")
        self.assertEqual(guard["counts"]["flags_by_kind"], {"drop": 1})
        self.assertEqual(guard["counts"]["retry_ok"], 1, "the retry clip came back whole")
        self.assertEqual(guard["server_start_sec"], 21.5)
        self.assertEqual(out["model_name"], runner.ASR_NEMOTRON_MODEL)
        self.assertEqual(out["asr_model_sha256"], "a" * 64)
        self.assertEqual(out["asr_params"]["backend"], "nemotron-guard")
        self.assertEqual(out["asr_params"]["reference"], runner._asr_params())
        self.assertEqual(out["caps_applied"]["context_biasing"], True)
        self.assertEqual((out["asr_family"], out["asr_runtime"]), ("nemotron-transcribe", "nemo-speech.cpp"))
        self.assertIsNone(out["compute_type"])
        self.assertEqual(out["n_windows"], guard["windows"])
        self.assertEqual(out["transcribe_started_at"], self.reference["transcribe_started_at"])
        self.assertEqual(runner._applied_lexicon_id(out, 12), 12)
        self.assertFalse(self.wav.exists(), "the mono WAV is removed")

    def test_unrepaired_drop_is_filled_and_marked(self) -> None:
        client = _FakeClient(self.ref_rows, drop=(100, 130))
        client.transcribe_orig = client.transcribe  # type: ignore[attr-defined]

        def no_retry(wav: bytes, seconds: float, terms: list[str], **kw: Any) -> Any:
            if kw.get("attempts"):
                return "", {}
            return client.transcribe_orig(wav, seconds, terms, **kw)  # type: ignore[attr-defined]

        client.transcribe = no_retry  # type: ignore[method-assign]
        prov, _, _ = self.provider(client)
        out = prov.transcribe(Path("/b/x.m4b"), ["X"], runner.BIAS_SOURCE_LEXICON)
        words = [w for s in out["segments"] for w in s["words"]]
        self.assertEqual([w["word"] for w in words if w.get("src") == "ref"],
                         [r[0] for r in self.ref_rows[100:130]])
        self.assertEqual(out["asr_guard"]["filled_words"], 30)
        self.assertNotIn("src", words[0], "Nemotron's words carry no src")

    def test_errors_fall_back_to_parakeet(self) -> None:
        prov, ref, _ = self.provider(_FakeClient(self.ref_rows, fail=RuntimeError("no reply")))
        with self.assertLogs(runner.log, "WARNING") as logs:
            out = prov.transcribe(Path("/b/x.m4b"), ["X"], runner.BIAS_SOURCE_LEXICON)
        self.assertEqual({k: v for k, v in out.items() if k != "asr_guard"}, self.reference)
        self.assertEqual(out["asr_guard"]["reason"], "error")
        self.assertIn("no reply", out["asr_guard"]["error"])
        self.assertIn("Nemotron pass failed", "\n".join(logs.output))
        self.assertEqual(ref.unparks, 1, "parakeet restored after a failed pass")

    def test_lost_claim_and_yield_are_not_fallbacks(self) -> None:
        prov, _, _ = self.provider(_FakeClient(self.ref_rows, fail=runner._ClaimLost("gone")))
        with self.assertRaises(runner._ClaimLost):
            prov.transcribe(Path("/b/x.m4b"), ["X"], runner.BIAS_SOURCE_LEXICON)
        prov, ref, _ = self.provider(_FakeClient(self.ref_rows))
        with mock.patch.object(runner, "_maybe_yield_mid_job", side_effect=runner._YieldInterrupt("game")):
            with self.assertRaises(runner._YieldInterrupt):
                prov.transcribe(Path("/b/x.m4b"), ["X"], runner.BIAS_SOURCE_LEXICON)
        self.assertEqual(ref.unparks, 1)

    def test_park_stops_the_server_and_parks_parakeet(self) -> None:
        prov, ref, session = self.provider(_FakeClient(self.ref_rows))
        prov.park()
        prov.unpark()
        self.assertEqual((session.stopped, ref.parks, ref.unparks), (1, 1, 1))
        self.assertIn("biasing", prov.capabilities())


class NemotronFlagOffParityTests(ApiMarkDoneTests):
    """ASR_NEMOTRON_ENABLED off: the runner behaves byte for byte as before."""

    def test_make_provider_is_plain_parakeet(self) -> None:
        self.assertIs(type(runner._make_provider("nemo-parakeet")), runner.NeMoParakeetProvider)
        with mock.patch.object(runner, "ASR_NEMOTRON_ENABLED", True):
            wrapped = runner._make_provider("nemo-parakeet")
        self.assertIsInstance(wrapped, runner.NemotronGuardProvider)

    def test_complete_body_is_byte_identical(self) -> None:
        self.api.route("POST", self.path(), self.done())
        result = self.result(lexicon_id=None)
        with mock.patch.object(runner, "_ASR_MODEL_SHA256", "f" * 64), \
                mock.patch.object(runner, "RUNNER_VERSION", "v1.2.3"):
            runner._mark_done(self.conn, self.JOB, "/books/A/b.m4b", result)
            # The body as the runner built it before the Nemotron pass existed.
            expected = {
                "runner": "runner-under-test", "language": "en", "durationSeconds": 12.5,
                "speakerCount": None, "segments": result["segments"], "rawText": "héllo",
                "modelName": runner.ASR_MODEL_ID, "embeddedAsin": "B000000001",
                "asrModelSha256": "f" * 64, "asrRunnerVersion": "v1.2.3",
                "asrParams": runner._asr_params(),
                "metrics": {
                    "audioBytes": 1234, "audioChannels": 2, "audioSampleRate": 44100,
                    "audioCodec": "aac", "audioFormat": "mov,mp4",
                    "transcribeStartedAt": "2026-12-01T10:00:00+00:00",
                    "transcribeFinishedAt": "2026-12-01T10:05:00+00:00",
                    "asrModel": runner.ASR_MODEL_ID, "computeType": runner.ASR_COMPUTE_TYPE,
                    "runnerHost": runner._RUNNER_HOST, "chunked": False, "nWindows": 1,
                    "charCount": 5, "wordCount": 0, "segmentCount": 1,
                    "asrFamily": "nemo-parakeet", "asrRuntime": "nemo-cuda",
                    "capsApplied": {"word_timestamps": True},
                    "capsRequested": {"word_timestamps": True},
                    "capsSkippedReason": None, "meanWordConfidence": None,
                },
                "lexiconId": None,
            }
        self.assertEqual(self.api.last()["raw"], json.dumps(
            expected, ensure_ascii=False, separators=(",", ":"), allow_nan=False).encode("utf-8"),
            "same keys, same order, same values, same bytes")

    def test_self_report_and_lexicon_gate_unchanged(self) -> None:
        self.assertIs(runner._self_report()["appliesLexicons"], runner.ASR_BIASING_ENABLED)
        with mock.patch.object(runner, "ASR_NEMOTRON_ENABLED", True):
            self.assertIs(runner._self_report()["appliesLexicons"], True)

    def test_nemotron_result_names_its_own_provenance(self) -> None:
        self.api.route("POST", self.path(), self.done())
        guard = {"outcome": "nemotron", "version": "drop_guard@v1"}
        runner._mark_done(self.conn, self.JOB, "f", self.result(
            model_name="NVIDIA-Nemotron", asr_model="NVIDIA-Nemotron", asr_model_sha256=None,
            asr_params={"backend": "nemotron-guard"}, compute_type=None, asr_guard=guard))
        body = self.api.last()["body"]
        self.assertEqual((body["modelName"], body["asrModelSha256"], body["asrParams"]),
                         ("NVIDIA-Nemotron", None, {"backend": "nemotron-guard"}))
        m = body["metrics"]
        self.assertEqual((m["asrModel"], m["computeType"], m["asrGuard"]),
                         ("NVIDIA-Nemotron", None, guard))


class NemotronMainLoopTests(LexiconMainLoopTests):
    """With ASR_NEMOTRON_ENABLED (and boosting off) main() reads the claim's
    lexicon and reports it when the Nemotron transcript used it."""

    def _run(self, *, enabled: bool, applied: bool) -> tuple[Any, dict[str, Any]]:
        with mock.patch.object(runner, "ASR_NEMOTRON_ENABLED", True):
            return super()._run(enabled=False, applied=applied)

    def test_boosts_with_the_lexicon_and_reports_it(self) -> None:
        tr, body = self._run(enabled=False, applied=True)
        self.assertEqual(tr.call_args.args[2], ["Kwisatz Haderach"])
        self.assertEqual(tr.call_args.args[3], runner.BIAS_SOURCE_LEXICON)
        self.assertEqual(body["lexiconId"], 12)

    def test_biasing_off_changes_nothing(self) -> None:
        tr, body = self._run(enabled=False, applied=False)
        self.assertEqual(tr.call_args.args[2], ["Kwisatz Haderach"], "Nemotron reads the lexicon")
        self.assertIsNone(body["lexiconId"], "a fallback transcript reports no lexicon")
