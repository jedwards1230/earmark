#!/usr/bin/env python3
"""Run one ASR model over the bench clips (GPU host).

    python run.py --manifest work/manifest.json --out work/results \
        --backend nemo --model nvidia/parakeet-tdt-0.6b-v2 --tag parakeet-tdt-0.6b-v2 \
        [--window 300] [--batch 4] [--bias none|names] [--bias-top 60]

Writes ``<out>/<tag>/<clip>.json`` ({text, audio_sec, wall_sec, windows}) and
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

--bias names uses the reference's own proper nouns (the manifest's top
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


def write_wav(path: Path, audio: Any) -> None:
    import wave

    import numpy as np

    pcm = (np.clip(audio, -1.0, 1.0) * 32767.0).astype("<i2").tobytes()
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(SAMPLE_RATE)
        w.writeframes(pcm)


class Backend:
    name = ""

    def __init__(self, args: argparse.Namespace) -> None:
        self.args = args
        import torch

        self.torch = torch

    def load(self) -> None:
        raise NotImplementedError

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
            with self.torch.inference_mode():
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
        text = self.base_prompt + (f" Keywords: {', '.join(terms)}" if terms else "")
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
        kw: dict[str, Any] = {}
        if terms:
            kw["context"] = ", ".join(terms)  # unverified kwarg name: fails loudly if wrong
        res = self.model.transcribe(audio=[(a, SAMPLE_RATE) for a in audios],
                                    language="English", **kw)
        return [r.text for r in res]


BACKENDS = {b.name: b for b in (NeMoBackend, SALMBackend, GraniteBackend, Qwen3Backend)}
DEFAULT_WINDOW = {"nemo": 300.0, "salm": 38.0, "granite": 60.0, "qwen3": 300.0}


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
    ap.add_argument("--bias", choices=("none", "names"), default="none")
    ap.add_argument("--bias-top", type=int, default=60)
    ap.add_argument("--bias-alpha", type=float, default=2.5, help="nemo boosting weight")
    ap.add_argument("--bf16", action=argparse.BooleanOptionalAction, default=True, help="nemo dtype")
    ap.add_argument("--clips", help="comma list of clip ids (default: all)")
    args = ap.parse_args(argv)

    man = json.loads(args.manifest.read_text(encoding="utf-8"))
    base = args.manifest.parent
    window = args.window or DEFAULT_WINDOW[args.backend]
    out = args.out / args.tag
    out.mkdir(parents=True, exist_ok=True)
    wanted = set(args.clips.split(",")) if args.clips else None

    backend = BACKENDS[args.backend](args)
    torch = backend.torch
    t0 = time.perf_counter()
    backend.load()
    load_sec = time.perf_counter() - t0
    torch.cuda.reset_peak_memory_stats()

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
        names = man["books"][clip["book"]].get("name_forms") or man["books"][clip["book"]]["names"]
        terms = names[: args.bias_top] if args.bias == "names" else []
        torch.cuda.synchronize()
        t = time.perf_counter()
        texts: list[str] = []
        for i in range(0, len(chunks), args.batch):
            texts.extend(backend.transcribe(chunks[i:i + args.batch], terms))
        torch.cuda.synchronize()
        wall = time.perf_counter() - t
        dst.write_text(json.dumps({
            "clip": clip["id"], "text": " ".join(texts), "audio_sec": round(dur, 3),
            "wall_sec": round(wall, 3), "windows": [[a, b, tx] for (a, b), tx in zip(wins, texts)],
        }), encoding="utf-8")
        print(f"{clip['id']}: {dur / 60:.1f} min in {wall:.1f} s ({dur / wall:.0f}x), "
              f"{len(wins)} windows", flush=True)

    mib = 1024 * 1024
    (out / "run.json").write_text(json.dumps({
        "model": args.model, "revision": args.revision, "backend": args.backend,
        "params": {"window": window, "batch": args.batch, "bias": args.bias,
                   "bias_top": args.bias_top if args.bias != "none" else None,
                   "bias_alpha": args.bias_alpha if args.backend == "nemo" and args.bias != "none" else None},
        "load_sec": round(load_sec, 1),
        "peak_allocated_mib": int(torch.cuda.max_memory_allocated() // mib),
        "peak_reserved_mib": int(torch.cuda.max_memory_reserved() // mib),
        "device": torch.cuda.get_device_name(0), "torch": torch.__version__,
        "cuda": torch.version.cuda, "python": sys.version.split()[0], "os": platform.platform(),
    }, indent=1), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
