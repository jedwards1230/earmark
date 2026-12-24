#!/usr/bin/env python3
"""Run one ASR model over the bench clips (GPU host).

    python run.py --manifest work/manifest.json --out work/results \
        --backend nemo --model nvidia/parakeet-tdt-0.6b-v2 --tag parakeet-tdt-0.6b-v2 \
        [--window 300] [--batch 4] [--bias none|names] [--bias-top 60]

Writes ``<out>/<tag>/<clip>.json`` ({text, audio_sec, wall_sec, windows}; nemotron adds
``words`` and ``window_meta``, one {finish_reason, usage} per window; a nemotron request
that outlasts --request-timeout is abandoned and sent again) and
``<out>/<tag>/run.json`` (model, revision, params, torch/CUDA, peak VRAM). A clip
whose result already exists is skipped, so an interrupted run resumes.

Every model gets the SAME window cuts: the silence midpoints prepare.py stored
in the manifest, greedily packed up to --window seconds. So differences come
from the model, not from where the audio was cut.

Backends (one per runtime; each needs only its own stack in the venv):

  nemo     NeMo ASRModel: parakeet-tdt-*, parakeet-ctc-*, canary-1b-v2.
           --bias names: GPU-PB boosting tree, the recipe production's
           runner uses (key-phrases FILE, depth_scaling 2.0, alpha --bias-alpha).
  salm     NeMo SALM: canary-qwen-2.5b. --bias names adds the terms to the prompt.
  granite  transformers: granite-speech-4.1-2b / 5.0-2b. --bias names appends
           "Keywords: a, b, ..." (the model card's keyword-biasing prompt).
  qwen3    qwen-asr package: Qwen3-ASR-1.7B. --bias names passes context=.
  nemotron Nemotron 3.5 Transcribe 30B-A4B via a running `nemo-speech serve`
           (NeMo-Speech.cpp, NVFP4 GGUF). --bias names adds "Context terms: ...".

--bias lexicon reads a per-book list (earmark's `lexicon draft` JSON) from --lexicon-dir:
the realistic arm (add --lexicon-aliases to send exactly what production sends: terms
and aliases, cleaned, with --bias-top counting every string). --bias names uses the reference's own proper nouns (the manifest's top
--bias-top names per book). That is an ORACLE: it measures the most a good
per-book name list could buy, not what earmark's metadata-derived bias_terms
(author/narrator/title tokens) give today.

Hold the GPU for the run (desktop-2: gpu-arbiter, POST /units/earmark-asr/stop,
then /start when done). This script never touches the arbiter.
"""

from __future__ import annotations

import argparse
import json
import os
import platform
import sys
import tempfile
import time
from collections.abc import Sequence
from pathlib import Path
from typing import Any

SAMPLE_RATE = 16000


def plan_windows(duration: float, silences: Sequence[float], window: float) -> list[tuple[float, float]]:
    """Cut [0, duration] at silence midpoints into windows of at most ``window`` s.

    Takes the last silence before the limit, as long as it is past half the
    window; otherwise cuts hard at the limit (a long unbroken stretch).
    """
    cuts: list[tuple[float, float]] = []
    start = 0.0
    sil = sorted(silences)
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


def load_audio(path: Path) -> Any:
    """16 kHz mono 16-bit WAV (prepare.py's output) as float32, via stdlib ``wave``
    so no backend venv needs an audio library."""
    import wave

    import numpy as np

    with wave.open(str(path), "rb") as w:
        if (w.getframerate(), w.getnchannels(), w.getsampwidth()) != (SAMPLE_RATE, 1, 2):
            raise SystemExit(f"{path}: not 16 kHz mono s16 (re-run prepare.py)")
        pcm = w.readframes(w.getnframes())
    return np.frombuffer(pcm, dtype="<i2").astype(np.float32) / 32768.0


# Capitalised words that name nothing on their own: boosting them pulls them into
# ordinary speech ("Pall Mall Gazette" boosts "mall"; "Mrs Westenra" boosts "mrs").
_NOT_NAME_WORDS = {
    "the", "of", "and", "a", "an", "in", "on", "at", "to", "for", "de", "la", "le", "von", "van",
    "mr", "mrs", "miss", "sir", "lord", "lady", "king", "queen", "prince", "princess", "count",
    "duke", "doctor", "dr", "captain", "sister", "brother", "father", "mother", "saint", "st",
    "castle", "tower", "room", "hall", "house", "street", "road", "pass", "river", "lake",
    "mount", "isle", "isles", "island", "sea", "city", "gazette", "knife", "host", "sacred",
    "iron", "great", "old", "new", "north", "south", "east", "west", "alliance", "lords",
    "duchess", "madame", "madam", "blue", "gate", "fields", "leaf", "green", "white",
}


MAX_ENTRY_RUNES = 48  # earmark internal/lexicon MaxEntryRunes


def clean_entry(s: str) -> str | None:
    """Mirror of earmark's lexicon.CleanEntry: name-like characters only.

    Letters, marks, digits, spaces and ' \u2019 - . ; at least one letter; at most
    MAX_ENTRY_RUNES runes after collapsing whitespace. Anything else is dropped.
    """
    import unicodedata

    s = " ".join(s.split())
    if not s or len(s) > MAX_ENTRY_RUNES:
        return None
    for ch in s:
        cat = unicodedata.category(ch)
        if not (cat[0] in "LMN" or ch in " '\u2019-."):
            return None
    return s if any(unicodedata.category(ch)[0] == "L" for ch in s) else None


def asr_terms(data: dict, cap: int) -> list[str]:
    """Mirror of earmark's lexicon.ASRTerms: what production sends to ASR.

    Terms in rank order, each followed by its aliases; cleaned (a term that fails
    takes its aliases with it); deduplicated
    case-insensitively (a duplicate is skipped, not counted); EVERY emitted string
    counts toward ``cap`` and nothing is emitted past it, so a term can go out
    with only some of its aliases.
    """
    out: list[str] = []
    seen: set[str] = set()
    for t in data.get("terms", []):
        if not isinstance(t, dict):
            t = {"term": str(t)}
        if clean_entry(str(t.get("term") or "")) is None:
            continue  # a term that fails cleaning takes its aliases with it
        for raw in [t.get("term") or "", *(t.get("aliases") or [])]:
            s = clean_entry(str(raw))
            if s is None or s.casefold() in seen:
                continue
            if len(out) >= cap:
                return out
            seen.add(s.casefold())
            out.append(s)
    return out


def lexicon_terms(path: Path, top: int, words: bool = False, aliases: bool = False) -> list[str]:
    """Canonical terms of an earmark lexicon (most important first), deduplicated.

    With ``words``, multi-word terms are split into their capitalised words and
    generic ones (titles, "Castle", "Gazette", ...) are dropped: single-word
    names, the shape of the oracle list that did not hurt WER. With ``aliases``,
    the list is exactly what production sends (``asr_terms``, cap ``top``
    counting aliases too).
    """
    import re

    data = json.loads(path.read_text(encoding="utf-8"))
    if aliases:
        return asr_terms(data, top)
    seen: list[str] = []
    for t in data.get("terms", []):
        term = (t.get("term") if isinstance(t, dict) else str(t)).strip()
        parts = [term]
        if words:
            parts = [w for w in re.findall(r"[^\W\d_][\w'\u2019-]*", term)
                     if len(w) >= 3 and w[:1].isupper()
                     and w.lower().strip("'\u2019") not in _NOT_NAME_WORDS]
        for part in parts:
            if part and part not in seen:
                seen.append(part)
    return seen[:top]


def write_wav(path: Path, audio: Any) -> None:
    import wave

    import numpy as np

    pcm = (np.clip(audio, -1.0, 1.0) * 32767.0).astype("<i2").tobytes()
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(SAMPLE_RATE)
        w.writeframes(pcm)


def parse_reply(reply: dict, counter: Any = None) -> tuple[str, list[list[Any]], dict[str, Any]]:
    """A nemo-speech chat.completion -> (text, window-relative words, window meta).

    The meta is what tells a clean stop from a cut-off or looping decode:
    ``finish_reason`` and ``usage`` (prompt, audio and completion tokens), as the
    server sent them. ``usage`` is absent when no decode ran (near-silent audio).
    """
    choice = reply["choices"][0]
    words = [[w["word"], w["start"], w["end"]]
             for w in reply.get("transcription", {}).get("words") or []
             if "start" in w and "end" in w]
    if words and counter is not None:
        counter.word_times += 1  # native CTC word timestamps came back
    meta = {"finish_reason": choice.get("finish_reason"), "usage": reply.get("usage")}
    return choice["message"]["content"].strip(), words, meta


def request_deadline(audio_sec: float, timeout: float | None = None) -> float:
    """Seconds one nemo-speech request may take before it is abandoned and sent again.

    ``timeout`` > 0 overrides. The default is about ten times the measured latency
    (2026-12-19, desktop-2, 4 concurrent requests: 1.3 s for a 120 s window, 3.4 s
    for 300 s, 14 s for 1,200 s) plus 30 s of slack for a busy server.
    """
    if timeout and timeout > 0:
        return float(timeout)
    return 30.0 + 0.1 * audio_sec


def post_json(url: str, body: dict, deadline: float, attempts: int = 3, counter: Any = None) -> dict:
    """POST ``body`` and return the JSON reply, abandoning a request after ``deadline``
    seconds and sending it again, ``attempts`` times in all (2026-12-19: one 120 s
    window hung until the old one-hour timeout). An HTTP error is not retried."""
    import urllib.error
    import urllib.request

    data = json.dumps(body).encode()
    attempts = max(1, attempts or 1)
    for attempt in range(1, attempts + 1):
        req = urllib.request.Request(url, data=data, method="POST",
                                     headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(req, timeout=deadline) as r:
                return json.loads(r.read())
        except urllib.error.HTTPError as e:
            raise RuntimeError(f"nemo-speech {e.code}: {e.read()[:500]!r}") from e
        except (TimeoutError, urllib.error.URLError, ConnectionError) as e:
            if counter is not None:
                counter.timeouts = getattr(counter, "timeouts", 0) + 1
            print(f"nemo-speech request failed ({e!r}), deadline {deadline:.0f} s, "
                  f"attempt {attempt}/{attempts}", file=sys.stderr, flush=True)
            if attempt == attempts:
                raise RuntimeError(f"nemo-speech: no reply in {attempts} attempts") from e
    raise AssertionError("unreachable")


class Backend:
    name = ""

    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        import torch

        self.torch = torch

    def load(self) -> None:
        raise NotImplementedError

    # Device hooks: torch's view of this process. NemotronBackend overrides them,
    # because its model lives in another process.
    def sync(self) -> None:
        self.torch.cuda.synchronize()

    def reset_peak(self) -> None:
        self.torch.cuda.reset_peak_memory_stats()

    def device_info(self) -> dict[str, Any]:
        torch, mib = self.torch, 1024 * 1024
        return {
            "peak_allocated_mib": int(torch.cuda.max_memory_allocated() // mib),
            "peak_reserved_mib": int(torch.cuda.max_memory_reserved() // mib),
            "device": torch.cuda.get_device_name(0), "torch": torch.__version__,
            "cuda": torch.version.cuda,
        }

    def transcribe(self, audios: list[Any], terms: list[str]) -> list[str]:
        raise NotImplementedError

    def max_new(self, audios: list[Any], per_sec: float, minimum: int) -> int:
        longest = max(len(a) for a in audios) / SAMPLE_RATE
        return max(minimum, int(per_sec * longest * 1.25))


class NeMoBackend(Backend):
    name = "nemo"

    def load(self) -> None:
        from nemo.collections.asr.models import ASRModel

        src = self.args.model
        self.model = (ASRModel.restore_from(src) if src.endswith(".nemo")
                      else ASRModel.from_pretrained(src))
        self.model = self.model.to(self.torch.bfloat16 if self.args.bf16 else self.torch.float32)
        self.model.eval().cuda()
        self._bias_key: tuple[str, ...] | None = None

    def _set_bias(self, terms: list[str]) -> None:
        key = tuple(terms)
        if key == self._bias_key:
            return
        from omegaconf import open_dict

        cfg = self.model.cfg.decoding
        if terms and cfg.get("strategy") == "greedy":
            # NeMo: "tdt with strategy `greedy` does not support ... boosting tree".
            # Boosting needs the batched greedy decoder (same output otherwise).
            with open_dict(cfg):
                cfg.strategy = "greedy_batch"
        with open_dict(cfg.greedy):
            if terms:
                from nemo.collections.asr.parts.context_biasing.boosting_graph_batched import (
                    BoostingTreeModelConfig,
                )

                fd, path = tempfile.mkstemp(suffix=".txt", text=True)
                with os.fdopen(fd, "w", encoding="utf-8") as f:
                    f.write("\n".join(terms) + "\n")
                cfg.greedy.boosting_tree = BoostingTreeModelConfig(
                    key_phrases_file=path, context_score=1.0, depth_scaling=2.0, use_triton=False)
                cfg.greedy.boosting_tree_alpha = self.args.bias_alpha
            else:
                cfg.greedy.pop("boosting_tree", None)
                cfg.greedy.pop("boosting_tree_alpha", None)
        self.model.change_decoding_strategy(cfg)
        self._bias_key = key

    def transcribe(self, audios: list[Any], terms: list[str]) -> list[str]:
        self._set_bias(terms)
        # File paths, as the production runner passes them: the most-trodden NeMo path.
        with tempfile.TemporaryDirectory(dir=os.environ.get("BENCH_TMP")) as d:
            paths = []
            for i, a in enumerate(audios):
                paths.append(str(Path(d) / f"w{i}.wav"))
                write_wav(Path(paths[-1]), a)
            # No torch.inference_mode() here: NeMo's GPU-PB boosting tree updates
            # tensors that inference mode freezes ("Inference tensors do not track
            # version counter"). transcribe() runs under no_grad by itself.
            out = self.model.transcribe(paths, batch_size=self.args.batch, timestamps=True,
                                        verbose=False)
        if isinstance(out, tuple):  # RNNT/TDT can return (best, all)
            out = out[0]
        return [getattr(h, "text", h) for h in out]


class SALMBackend(Backend):
    name = "salm"

    def load(self) -> None:
        from nemo.collections.speechlm2.models import SALM

        self.model = SALM.from_pretrained(self.args.model).cuda().eval()

    def transcribe(self, audios: list[Any], terms: list[str]) -> list[str]:
        torch = self.torch
        lens = [len(a) for a in audios]
        width = max(lens)
        batch = torch.stack([torch.nn.functional.pad(torch.from_numpy(a), (0, width - len(a)))
                             for a in audios]).cuda()
        prompt = f"Transcribe the following: {self.model.audio_locator_tag}"
        if terms:
            prompt = f"Names that may occur: {', '.join(terms)}.\n" + prompt
        with torch.inference_mode(), torch.autocast("cuda", dtype=torch.bfloat16):
            ids = self.model.generate(
                prompts=[[{"role": "user", "content": prompt}]] * len(audios),
                audios=batch, audio_lens=torch.tensor(lens, device="cuda"),
                max_new_tokens=self.max_new(audios, 8, 128))
        return [self.model.tokenizer.ids_to_text(r.tolist()).strip() for r in ids.cpu()]


class GraniteBackend(Backend):
    name = "granite"
    base_prompt = "<|audio|>transcribe the speech with proper punctuation and capitalization."

    def load(self) -> None:
        from transformers import AutoModelForSpeechSeq2Seq, AutoProcessor

        self.processor = AutoProcessor.from_pretrained(self.args.model)
        self.tok = self.processor.tokenizer
        self.tok.padding_side = "left"
        self.model = AutoModelForSpeechSeq2Seq.from_pretrained(
            self.args.model, device_map="cuda", dtype=self.torch.bfloat16).eval()

    def transcribe(self, audios: list[Any], terms: list[str]) -> list[str]:
        torch = self.torch
        text = self.base_prompt
        if terms and self.args.bias_place == "before":
            text = f"Keywords: {', '.join(terms)}\n" + text
        elif terms:
            # The model card's keyword-biasing form. With the base model it can drop
            # casing and punctuation (Phase 1, 2026-12-01): compare --bias-place before.
            text += f" Keywords: {', '.join(terms)}"
        prompt = self.tok.apply_chat_template([{"role": "user", "content": text}],
                                              tokenize=False, add_generation_prompt=True)
        inputs = self.processor([prompt] * len(audios), [torch.from_numpy(a) for a in audios],
                                device="cuda", return_tensors="pt", padding=True).to("cuda")
        n = inputs["input_ids"].shape[-1]
        with torch.inference_mode():
            out = self.model.generate(**inputs, max_new_tokens=self.max_new(audios, 5, 64),
                                      do_sample=False, num_beams=1)
        return [t.strip() for t in self.tok.batch_decode(out[:, n:], skip_special_tokens=True)]


class Qwen3Backend(Backend):
    name = "qwen3"

    def load(self) -> None:
        from qwen_asr import Qwen3ASRModel

        self.model = Qwen3ASRModel.from_pretrained(
            self.args.model, dtype=self.torch.bfloat16, device_map="cuda:0",
            max_inference_batch_size=self.args.batch, max_new_tokens=4096)

    def transcribe(self, audios: list[Any], terms: list[str]) -> list[str]:
        # qwen-asr 0.0.6: transcribe(audio, context="", language=None,
        # return_time_stamps=False). context is sent as the system message, one
        # string for every item. language="English" forces text-only output.
        res = self.model.transcribe(audio=[(a, SAMPLE_RATE) for a in audios],
                                    context=", ".join(terms), language="English")
        return [r.text for r in res]


class NemotronBackend(Backend):
    """Nemotron 3.5 Transcribe through a running ``nemo-speech serve`` (NeMo-Speech.cpp).

    Start the server first (it loads the ~23 GB NVFP4 GGUF once):
        nemo-speech serve --asr-model <dir>/NVIDIA-Nemotron-3.5-Transcribe-30B-A4B-NVFP4.gguf
                          --host 127.0.0.1 --port 8080
    Each window is one POST /v1/chat/completions with the instruction as a text part
    and the audio as an ``input_audio`` part; --batch requests run concurrently (the
    server batches up to its max_sequences). The model is in another process, so
    VRAM is sampled from nvidia-smi (whole card, including other tenants).
    """

    name = "nemotron"
    instruction = "Transcribe with punctuation and capitalization."

    def __init__(self, args: argparse.Namespace) -> None:  # no torch in this process
        self.args = args
        self._peak = 0
        self._stop = False
        self.word_times = 0  # counters parse_reply/post_json bump; set here, not in load(),
        self.timeouts = 0    # because guard.py's retries call _one without load()

    def _vram_mib(self) -> int:
        import subprocess

        out = subprocess.run(["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
                             capture_output=True, text=True, check=True)
        return int(out.stdout.split()[0])

    def load(self) -> None:
        import threading
        import urllib.request

        with urllib.request.urlopen(self.args.server.rstrip("/") + "/v1/models", timeout=30) as r:
            # `model` is a required request field: the id the server lists.
            self.model_id = json.loads(r.read())["data"][0]["id"]

        def sample() -> None:
            while not self._stop:
                try:
                    self._peak = max(self._peak, self._vram_mib())
                except (OSError, ValueError, IndexError):
                    pass
                time.sleep(1)

        threading.Thread(target=sample, daemon=True).start()

    def _one(self, audio: Any, terms: list[str]) -> tuple[str, list[list[Any]], dict[str, Any]]:
        import base64
        import io
        import wave

        import numpy as np

        buf = io.BytesIO()
        with wave.open(buf, "wb") as w:
            w.setnchannels(1)
            w.setsampwidth(2)
            w.setframerate(SAMPLE_RATE)
            w.writeframes((np.clip(audio, -1.0, 1.0) * 32767.0).astype("<i2").tobytes())
        instruction = self.args.instruction or self.instruction
        text = instruction + (f" Context terms: {', '.join(terms)}." if terms else "")
        body: dict[str, Any] = {
            "model": self.model_id, "language": "en", "timestamp_granularities": ["word"],
            "messages": [{"role": "user", "content": [
                {"type": "text", "text": text},
                {"type": "input_audio", "input_audio": {
                    "data": base64.b64encode(buf.getvalue()).decode("ascii"), "format": "wav"}}]}]}
        if self.args.temperature is not None:
            body["temperature"] = self.args.temperature
        if self.args.seed is not None:
            body["seed"] = self.args.seed
        deadline = request_deadline(len(audio) / SAMPLE_RATE, getattr(self.args, "request_timeout", None))
        reply = post_json(self.args.server.rstrip("/") + "/v1/chat/completions", body, deadline,
                          getattr(self.args, "request_attempts", 3), self)
        return parse_reply(reply, self)

    def transcribe(self, audios: list[Any], terms: list[str]) -> list[str]:
        from concurrent.futures import ThreadPoolExecutor

        with ThreadPoolExecutor(max_workers=len(audios)) as pool:
            got = list(pool.map(lambda a: self._one(a, terms), audios))
        self.last_words = [w for _, w, _ in got]  # window-relative [word, start, end]
        self.last_meta = [m for _, _, m in got]
        return [t for t, _, _ in got]

    def sync(self) -> None:
        pass

    def reset_peak(self) -> None:
        self._peak = 0

    def device_info(self) -> dict[str, Any]:
        self._stop = True
        return {"peak_card_used_mib": self._peak, "server": self.args.server,
                "server_model_id": getattr(self, "model_id", None),
                "windows_with_word_times": getattr(self, "word_times", 0),
                "request_timeouts": getattr(self, "timeouts", 0),
                "note": "VRAM is nvidia-smi memory.used for the whole card"}


BACKENDS = {b.name: b for b in (NeMoBackend, SALMBackend, GraniteBackend, Qwen3Backend,
                                NemotronBackend)}
DEFAULT_WINDOW = {"nemo": 300.0, "salm": 38.0, "granite": 60.0, "qwen3": 300.0,
                  "nemotron": 1200.0}


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifest", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--backend", choices=sorted(BACKENDS), required=True)
    ap.add_argument("--model", required=True, help="HF repo id, local snapshot dir or .nemo file")
    ap.add_argument("--revision", default="", help="recorded in run.json (pin it when loading)")
    ap.add_argument("--tag", required=True, help="result dir name, e.g. parakeet-tdt-0.6b-v2")
    ap.add_argument("--window", type=float, help="max window seconds (default per backend)")
    ap.add_argument("--batch", type=int, default=4)
    ap.add_argument("--bias", choices=("none", "names", "lexicon"), default="none",
                    help="names = oracle list from the reference; lexicon = --lexicon-dir/<book>.json")
    ap.add_argument("--lexicon-words", action="store_true",
                    help="split lexicon terms into single capitalised name words (drops generic words)")
    ap.add_argument("--lexicon-aliases", action="store_true",
                    help="send what production sends: terms + aliases, cleaned, --bias-top counting every string")
    ap.add_argument("--lexicon-dir", type=Path,
                    help="dir of <book>.json lexicons (earmark `lexicon draft` output: {terms:[{term,...}]})")
    ap.add_argument("--bias-top", type=int, default=60)
    ap.add_argument("--bias-alpha", type=float, default=2.5, help="nemo boosting weight")
    ap.add_argument("--bias-place", choices=("after", "before"), default="after",
                    help="granite: keyword list after (model card) or before the instruction")
    ap.add_argument("--bf16", action=argparse.BooleanOptionalAction, default=True, help="nemo dtype")
    ap.add_argument("--clips", help="comma list of clip ids (default: all)")
    ap.add_argument("--server", default="http://127.0.0.1:8080", help="nemotron: nemo-speech serve URL")
    ap.add_argument("--instruction", help=f"nemotron: instruction text (default {NemotronBackend.instruction!r})")
    ap.add_argument("--temperature", type=float, help="nemotron: sampling temperature (default: greedy)")
    ap.add_argument("--seed", type=int, help="nemotron: sampling seed")
    ap.add_argument("--request-timeout", type=float, default=0.0,
                    help="nemotron: seconds before a request is abandoned and resent "
                         "(default 30 + 0.1 x window seconds)")
    ap.add_argument("--request-attempts", type=int, default=3,
                    help="nemotron: tries per window before the run fails")
    args = ap.parse_args(argv)

    man = json.loads(args.manifest.read_text(encoding="utf-8"))
    base = args.manifest.parent
    window = args.window or DEFAULT_WINDOW[args.backend]
    out = args.out / args.tag
    out.mkdir(parents=True, exist_ok=True)
    wanted = set(args.clips.split(",")) if args.clips else None

    backend = BACKENDS[args.backend](args)
    t0 = time.perf_counter()
    backend.load()
    load_sec = time.perf_counter() - t0
    backend.reset_peak()

    for clip in man["clips"]:
        if wanted and clip["id"] not in wanted:
            continue
        dst = out / f"{clip['id']}.json"
        if dst.exists():
            continue
        audio = load_audio(base / clip["audio"])
        dur = len(audio) / SAMPLE_RATE
        wins = plan_windows(dur, clip.get("silences", []), window)
        chunks = [audio[int(a * SAMPLE_RATE):int(b * SAMPLE_RATE)] for a, b in wins]
        if args.bias == "names":
            names = man["books"][clip["book"]].get("name_forms") or man["books"][clip["book"]]["names"]
            terms = names[: args.bias_top]
        elif args.bias == "lexicon":
            terms = lexicon_terms(args.lexicon_dir / f"{clip['book']}.json", args.bias_top,
                                  words=args.lexicon_words, aliases=args.lexicon_aliases)
        else:
            terms = []
        backend.sync()
        t = time.perf_counter()
        texts: list[str] = []
        words: list[list[Any]] = []  # [word, start, end] in clip time, when the backend has them
        meta: list[dict[str, Any]] = []  # per window, when the backend reports it (nemotron)
        for i in range(0, len(chunks), args.batch):
            texts.extend(backend.transcribe(chunks[i:i + args.batch], terms))
            for (a, _), ws in zip(wins[i:i + args.batch], getattr(backend, "last_words", [])):
                words.extend([w, round(a + s, 3), round(a + e, 3)] for w, s, e in ws)
            meta.extend(getattr(backend, "last_meta", []))
        backend.sync()
        wall = time.perf_counter() - t
        dst.write_text(json.dumps({
            "clip": clip["id"], "text": " ".join(texts), "audio_sec": round(dur, 3),
            "wall_sec": round(wall, 3), "windows": [[a, b, tx] for (a, b), tx in zip(wins, texts)],
            **({"words": words} if words else {}),
            **({"window_meta": meta} if meta else {}),
        }), encoding="utf-8")
        print(f"{clip['id']}: {dur / 60:.1f} min in {wall:.1f} s ({dur / wall:.0f}x), "
              f"{len(wins)} windows", flush=True)

    (out / "run.json").write_text(json.dumps({
        "model": args.model, "revision": args.revision, "backend": args.backend,
        "params": {"window": window, "batch": args.batch, "bias": args.bias,
                   "bias_place": args.bias_place if args.backend == "granite" and args.bias != "none" else None,
                   "bias_top": args.bias_top if args.bias != "none" else None,
                   "lexicon_dir": str(args.lexicon_dir) if args.bias == "lexicon" else None,
                   "lexicon_words": args.lexicon_words if args.bias == "lexicon" else None,
                   "lexicon_aliases": args.lexicon_aliases if args.bias == "lexicon" else None,
                   "bias_alpha": args.bias_alpha if args.backend == "nemo" and args.bias != "none" else None,
                   **({"instruction": args.instruction, "temperature": args.temperature, "seed": args.seed,
                       "request_timeout": args.request_timeout, "request_attempts": args.request_attempts}
                      if args.backend == "nemotron" else {})},
        "load_sec": round(load_sec, 1), **backend.device_info(),
        "python": sys.version.split()[0], "os": platform.platform(),
    }, indent=1), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
