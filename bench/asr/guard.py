#!/usr/bin/env python3
"""Drop guard: repair a Nemotron transcript against a parakeet reference.

Nemotron 3.5 Transcribe (a speech LLM) now and then skips a passage, loops, stops
early, writes its term list out as speech or invents a window. parakeet-tdt is
frame-synchronous and cannot do any of that, so its transcript of the same audio
(production's stored words) is the reference. Per track the guard:

1. **aligns** the Nemotron text to the reference on normalised keys, so casing,
   punctuation and name spellings never count, and **flags**
   * a *drop*: at least ``drop_min`` consecutive reference words missing
     (``align.dropped_spans``, unmatched head and tail included), or a run of
     ``diverge_min`` reference words with no exact match at all (invented text);
   * a *window*: its length outside ``ratio_lo``-``ratio_hi`` of the
     reference's in the same time span (in letters of the normalised words, so
     "Tianming" against parakeet's "tian ming" is not a difference), under ``anchor_min`` of its reference
     words matched, a repeated ``loop_n``-gram (a loop), completion tokens per
     reference word under ``rate_rel`` of the track's median (an invented or
     cut-short window; per second it would flag slow narration), or a term-list
     echo (most of its first ``echo_words`` words are context-term words that
     the reference does not have in the same span);
   * an *insert*: ``insert_min`` Nemotron words in a row with no reference words;
2. **retries** each flag on silence-cut clips of at most ``retry_max`` seconds
   (``retry_pad`` of context each side), up to ``attempts`` times (greedy, then
   temperature 0.2 with seeds 1, 2), and splices in the first try that aligns
   clean to the reference over the same span;
3. **fills** from the reference: a clip whose window failure survived every try
   is replaced by the reference words of its span, then any run of at least
   ``fill_min`` reference words still missing is inserted. Filled words are
   parakeet's, lowercase, and marked ``ref``. A shorter run is left as Nemotron
   wrote it (``unresolved``); an insert that survived its retries is kept
   (``unverified``: it may be speech parakeet missed under music).

Every word's times come from the reference alignment, never from Nemotron's own
CTC timestamps, which drift on long windows.

    # on the GPU host, with `nemo-speech serve` running and a raw run.py result:
    python guard.py --manifest g0/manifest.json --results g0/results \\
        --tag nemotron+lex@w300 --out-tag nemotron+lex@w300+guard --ref-dir g0/prod
    # anywhere, detection and fills only (no retries):
    python guard.py ... --offline

Writes ``<results>/<out-tag>/<clip>.json`` ({text, words, guard, ...}) and
``run.json`` with the totals. ``gate0.py score`` reports each result's fills.
Stdlib only, except numpy (through run.py) for retries.
"""

from __future__ import annotations

import argparse
import json
import math
import statistics
import sys
import time
from collections import Counter
from collections.abc import Callable, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from align import INS, OK, SUB, Op, align, dropped_spans, levenshtein_ops
from textnorm import name_key, tokenize

VERSION = "drop_guard@v1"
TH: dict[str, float] = {
    "drop_min": 5, "fill_min": 8, "diverge_min": 40, "insert_min": 15,
    "ratio_lo": 0.97, "ratio_hi": 1.03, "ratio_slack": 40, "min_ref_words": 40,
    "anchor_min": 0.5, "loop_n": 8, "loop_repeats": 3,
    "rate_rel": 0.75, "echo_words": 30, "echo_share": 0.5,
    "retry_pad": 10.0, "retry_max": 90.0, "snap": 20.0, "attempts": 3,
    "clip_ratio_lo": 0.9, "clip_ratio_hi": 1.1, "clip_ratio_slack": 25,
}
WINDOW_KINDS = {"ratio", "unanchored", "loop", "rate", "echo"}


# --------------------------------------------------------------------- tokens
@dataclass
class Word:
    """One written word: its raw form and its normalised keys (``1893`` has three)."""
    raw: str
    keys: list[str]
    t: float = math.nan       # reference-anchored time, the splice and sort key
    src: str = "n"            # n = Nemotron, ref = filled from the reference
    ref_i: int = -1           # a filled word's index in the reference words


def words_of(text: str) -> list[Word]:
    out: list[Word] = []
    for tok in tokenize(text):
        if tok.raw or not out:
            out.append(Word(tok.raw or tok.norm, []))
        out[-1].keys.append(name_key(tok.norm))
    return out


@dataclass
class Ref:
    """Production's words flattened to keys, each key with its word's times."""
    words: list[list[Any]]
    keys: list[str] = field(default_factory=list)
    s: list[float] = field(default_factory=list)
    e: list[float] = field(default_factory=list)
    word_of: list[int] = field(default_factory=list)

    @classmethod
    def build(cls, words: list[list[Any]]) -> Ref:
        r = cls(words)
        for i, (w, s, e) in enumerate(words):
            for k in (name_key(t.norm) for t in tokenize(str(w))):
                r.keys.append(k)
                r.s.append(float(s))
                r.e.append(float(e))
                r.word_of.append(i)
        return r

    def between(self, a: float, b: float) -> list[int]:
        """Key indices whose word starts in [a, b)."""
        return [i for i, s in enumerate(self.s) if a <= s < b]

    def fill_words(self, a: float, b: float) -> list[Word]:
        seen: list[Word] = []
        for i, (w, s, _) in enumerate(self.words):
            if a <= float(s) < b:
                seen.append(Word(str(w), [name_key(t.norm) for t in tokenize(str(w))],
                                 float(s), "ref", i))
        return [w for w in seen if w.keys]


def flat(words: Sequence[Word]) -> tuple[list[str], list[int]]:
    keys, owner = [], []
    for i, w in enumerate(words):
        keys.extend(w.keys)
        owner.extend([i] * len(w.keys))
    return keys, owner


def full_ops(ref: Sequence[str], hyp: Sequence[str]) -> list[Op]:
    """``align`` plus word-by-word alignment of the unanchored head and tail."""
    al = align(ref, hyp)
    if not al.ops:
        return levenshtein_ops(ref, hyp)
    h_end = len(hyp) - al.hyp_tail
    return (levenshtein_ops(ref[:al.ref_start], hyp[:al.hyp_head]) + al.ops
            + levenshtein_ops(ref[al.ref_end:], hyp[h_end:], al.ref_end, h_end))


def anchor_times(ops: Sequence[Op], ref: Ref, n_hyp: int) -> list[float]:
    """A time per hypothesis key: its reference word's start for a match or a
    substitution; an insertion takes the previous matched time (the next one
    before any match)."""
    t: list[float] = [math.nan] * n_hyp
    last = math.nan
    for op in ops:
        if op.kind in (OK, SUB):
            last = ref.s[op.ref]
            t[op.hyp] = last
        elif op.kind == INS:
            t[op.hyp] = last
    nxt = math.nan
    for i in range(n_hyp - 1, -1, -1):
        if math.isnan(t[i]):
            t[i] = nxt
        else:
            nxt = t[i]
    return t


def stamp(words: list[Word], ref: Ref, fallback: float = 0.0) -> list[Op]:
    """Align ``words`` to ``ref`` and set each word's time from its first key."""
    keys, owner = flat(words)
    ops = full_ops(ref.keys, keys)
    times = anchor_times(ops, ref, len(keys))
    for w in words:
        w.t = math.nan
    for k, i in enumerate(owner):
        if math.isnan(words[i].t):
            words[i].t = times[k]
    for w in words:
        if math.isnan(w.t):
            w.t = fallback
    return ops


# ------------------------------------------------------------------ detection
@dataclass
class Flag:
    kind: str                 # drop | diverge | insert | ratio | unanchored | loop | rate | echo
    t0: float
    t1: float
    words: int = 0            # reference words involved (drop/diverge) or Nemotron words (insert)
    window: int | None = None
    detail: str = ""
    r0: int = -1              # reference key range of a drop/diverge flag
    r1: int = -1

    def as_dict(self) -> dict[str, Any]:
        return {"kind": self.kind, "t0": round(self.t0, 2), "t1": round(self.t1, 2),
                "words": self.words, "window": self.window, "detail": self.detail}


def is_ref_repeat(keys: Sequence[str], a: int, b: int) -> bool:
    """A reference run that repeats the words just before it (parakeet stutter)."""
    n = b - a
    return a - n >= 0 and list(keys[a - n:a]) == list(keys[a:b])


def miss_spans(ops: Sequence[Op], ref: Ref, hyp: Sequence[str], th: dict) -> list[Flag]:
    """Drop flags: deleted runs (and unmatched edges), and long runs of reference
    words with no exact match (invented text aligned as substitutions)."""
    flags: list[Flag] = []
    al = align(ref.keys, hyp)
    for a, b in dropped_spans(al, ref.keys, hyp):
        if b - a >= th["drop_min"] and not is_ref_repeat(ref.keys, a, b):
            flags.append(Flag("drop", ref.s[a], ref.e[b - 1], b - a, r0=a, r1=b))
    start = -1
    run = 0
    covered = [(f.t0, f.t1) for f in flags]

    def close(end: int) -> None:
        if run >= th["diverge_min"]:
            t0, t1 = ref.s[start], ref.e[end - 1]
            if not any(c0 <= t0 and t1 <= c1 for c0, c1 in covered):
                flags.append(Flag("diverge", t0, t1, run, r0=start, r1=end))

    for op in ops:
        if op.kind == INS:
            continue
        if op.kind == OK:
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


def insert_spans(ops: Sequence[Op], ref: Ref, th: dict) -> list[Flag]:
    flags: list[Flag] = []
    run, t0 = 0, math.nan
    last = ref.s[0] if ref.s else 0.0
    for op in ops:
        if op.kind == INS:
            if not run:
                t0 = last
            run += 1
            continue
        if run >= th["insert_min"]:
            flags.append(Flag("insert", t0, ref.s[op.ref], run))
        run = 0
        last = ref.e[op.ref]
    if run >= th["insert_min"]:
        flags.append(Flag("insert", t0, ref.e[-1] if ref.e else t0, run))
    return flags


def has_loop(keys: Sequence[str], ref_keys: Sequence[str], n: int, repeats: int) -> str:
    """An ``n``-gram written at least ``repeats`` times, more often than the
    reference says it in the same span (a refrain the book repeats is not a loop)."""
    grams = Counter(tuple(keys[i:i + n]) for i in range(len(keys) - n + 1))
    if not grams:
        return ""
    g, c = grams.most_common(1)[0]
    if c < repeats:
        return ""
    in_ref = sum(tuple(ref_keys[i:i + n]) == g for i in range(len(ref_keys) - n + 1))
    return " ".join(g) if c > in_ref + 1 else ""


def term_keys(terms: Sequence[str]) -> set[str]:
    return {name_key(t.norm) for term in terms for t in tokenize(term)}


def letters(keys: Sequence[str]) -> int:
    return sum(len(k) for k in keys)


def off_ratio(hyp: Sequence[str], ref: Sequence[str], lo: float, hi: float, slack: float) -> bool:
    """Hypothesis length outside lo-hi of the reference's, by at least ``slack`` letters."""
    h, r = letters(hyp), letters(ref)
    return (h < lo * r or h > hi * r) and abs(h - r) >= slack


def is_echo(head: Sequence[str], ref_keys: Sequence[str], tk: set[str], share: float) -> bool:
    """Most of ``head`` is context-term words the reference does not say here."""
    if not tk or len(head) < 10:
        return False
    said = set(ref_keys)
    return sum(k in tk and k not in said for k in head) >= share * len(head)


def completion_rate(meta: dict | None, ref_words: int) -> float | None:
    """Completion tokens per reference word (about 1.2-1.3 for a clean window)."""
    usage = (meta or {}).get("usage") or {}
    n = usage.get("completion_tokens")
    return n / ref_words if n is not None and ref_words > 0 else None


def window_flags(ref: Ref, wins: Sequence[Sequence[Any]], win_words: Sequence[list[Word]],
                 ops: Sequence[Op], owner: Sequence[int], word_win: Sequence[int],
                 meta: Sequence[dict | None], terms: Sequence[str], th: dict,
                 drops: Sequence[Flag] = ()) -> list[Flag]:
    """Window failures. The length ratio counts the reference words of ``drops``
    as present: a skip already flagged on its own is retried on its own span, and
    need not send the whole window back."""
    flags: list[Flag] = []
    dropped = {j for f in drops if f.r0 >= 0 for j in range(f.r0, f.r1)}
    ok_per_win = Counter(word_win[owner[op.hyp]] for op in ops if op.kind == OK)
    tk = term_keys(terms)
    n_refs = [len(ref.between(a, b)) for a, b, *_ in wins]
    rates = [completion_rate(m, n) for n, m in zip(n_refs, meta)]
    big = [n >= th["min_ref_words"] for n in n_refs]
    usable = [r for r, ok in zip(rates, big) if ok and r is not None]
    median = statistics.median(usable) if usable else None
    for i, ((a, b, *_), ws) in enumerate(zip(wins, win_words)):
        n_ref = n_refs[i]
        hk = [k for w in ws for k in w.keys]
        why: list[tuple[str, str]] = []
        if big[i]:
            rk = [ref.keys[j] for j in ref.between(a, b)]
            known = [ref.keys[j] for j in ref.between(a, b) if j in dropped]
            if off_ratio(hk + known, rk, th["ratio_lo"], th["ratio_hi"], th["ratio_slack"]):
                why.append(("ratio", f"{len(hk)}/{n_ref} words, {letters(hk)}/{letters(rk)} letters"))
            if ok_per_win[i] < th["anchor_min"] * n_ref:
                why.append(("unanchored", f"{ok_per_win[i]}/{n_ref} matched"))
            r = rates[i]
            if r is not None and median and r < th["rate_rel"] * median:
                why.append(("rate", f"{r:.2f} tokens/word (median {median:.2f})"))
        loop = has_loop(hk, [ref.keys[j] for j in ref.between(a, b)], int(th["loop_n"]),
                        int(th["loop_repeats"]))
        if loop:
            why.append(("loop", loop))
        head = hk[:int(th["echo_words"])]
        if is_echo(head, [ref.keys[j] for j in ref.between(a, b)], tk, th["echo_share"]):
            why.append(("echo", " ".join(head[:12])))
        for kind, detail in why:
            flags.append(Flag(kind, a, b, n_ref, i, detail))
    return flags


# ------------------------------------------------------------------- retries
def plan_clips(spans: Sequence[tuple[float, float]], silences: Sequence[float], duration: float,
               th: dict) -> list[tuple[float, float]]:
    """Silence-cut clips of at most ``retry_max`` s covering every span plus ``retry_pad``.

    A clip starts at the last silence up to ``snap`` s before the padded span and
    ends at the first silence up to ``snap`` s after it; a span too long for one
    clip is cut at the last silence past half of each clip. Clips never overlap.
    """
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


def check_clip(ref: Ref, a: float, b: float, text: str, terms: Sequence[str],
               th: dict) -> tuple[bool, list[Word], list[str]]:
    """Whether a retry of [a, b) is clean against the reference over the same span."""
    idx = ref.between(a, b)
    sub = Ref(ref.words, [ref.keys[i] for i in idx], [ref.s[i] for i in idx],
              [ref.e[i] for i in idx], [ref.word_of[i] for i in idx])
    words = words_of(text)
    keys, _ = flat(words)
    ops = stamp(words, sub, a)
    why: list[str] = []
    n = len(sub.keys)
    for f in miss_spans(ops, sub, keys, th):
        # The cut sits in a silence, but a reference word can straddle it: allow a
        # short miss at the very edge of the clip.
        at_edge = f.r0 <= 1 or f.r1 >= n - 1
        if f.words >= th["fill_min"] or not at_edge:
            why.append(f"{f.kind} {f.words}")
    if n and off_ratio(keys, sub.keys, th["clip_ratio_lo"], th["clip_ratio_hi"], th["clip_ratio_slack"]):
        why.append(f"ratio {len(keys)}/{n}")
    if not n and len(keys) >= th["insert_min"]:
        why.append(f"insert {len(keys)}")
    if has_loop(keys, sub.keys, int(th["loop_n"]), int(th["loop_repeats"])):
        why.append("loop")
    if is_echo(keys[:int(th["echo_words"])], sub.keys, term_keys(terms), th["echo_share"]):
        why.append("echo")
    return not why, words, why


Transcriber = Callable[[float, float, int], str]


@dataclass
class Result:
    words: list[Word]
    report: dict[str, Any]


def guard_track(ref_words: list[list[Any]], raw: dict, terms: Sequence[str],
                silences: Sequence[float], duration: float,
                transcribe: Transcriber | None, th: dict | None = None) -> Result:
    """Run the whole guard on one track. ``transcribe(a, b, attempt)`` returns the
    text of audio [a, b) for retry ``attempt`` (0-based); ``None`` = no retries."""
    th = {**TH, **(th or {})}
    ref = Ref.build(ref_words)
    wins = raw.get("windows") or [[0.0, duration, raw.get("text", "")]]
    meta = raw.get("window_meta") or [None] * len(wins)
    win_words = [words_of(w[2]) for w in wins]
    words: list[Word] = []
    word_win: list[int] = []
    for i, ws in enumerate(win_words):
        words.extend(ws)
        word_win.extend([i] * len(ws))
    keys, owner = flat(words)
    ops = stamp(words, ref)
    drops = miss_spans(ops, ref, keys, th)
    flags = (drops + insert_spans(ops, ref, th)
             + window_flags(ref, wins, win_words, ops, owner, word_win, meta, terms, th, drops))
    flags.sort(key=lambda f: (f.t0, f.kind))

    # 1. retry every flagged span on short clips
    clips = plan_clips([(f.t0, f.t1) for f in flags], silences, duration, th)
    clip_rows: list[dict[str, Any]] = []
    accepted: list[tuple[float, float, list[Word]]] = []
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
                    ok, new, why = check_clip(ref, a, b, text, terms, th)
                except Exception as e:  # noqa: BLE001 - a failed request is a failed try, not a failed track
                    ok, new, why = False, [], [f"error {type(e).__name__}: {e}"[:200]]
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
        final = replace(final, a, b, new)

    # 2. fill: failed window clips whole, then every remaining long missing run
    spans: list[dict[str, Any]] = []
    for row in clip_rows:
        if row["result"] == "retry_ok":
            spans.append({"t0": row["a"], "t1": row["b"], "kinds": row["causes"], "action": "retry_ok"})
        elif (WINDOW_KINDS | {"diverge"}) & set(row["causes"]):
            fill = ref.fill_words(row["a"], row["b"])
            final = replace(final, row["a"], row["b"], fill)
            spans.append({"t0": row["a"], "t1": row["b"], "kinds": row["causes"], "action": "filled",
                          "ref_words": len(fill)})
        elif "insert" in row["causes"]:
            spans.append({"t0": row["a"], "t1": row["b"], "kinds": row["causes"], "action": "unverified"})
    _restamp(final, ref)
    fkeys, _ = flat(final)
    fops = full_ops(ref.keys, fkeys)
    for f in miss_spans(fops, ref, fkeys, th):
        if f.words >= th["fill_min"]:
            a = ref.s[f.r0]
            b = ref.s[f.r1] if f.r1 < len(ref.s) else math.inf
            fill = ref.fill_words(a, b)
            final = replace(final, a, b, fill)
            spans.append({"t0": round(a, 2), "t1": round(f.t1, 2), "kinds": [f.kind], "action": "filled",
                          "ref_words": len(fill)})
        else:
            spans.append({"t0": round(f.t0, 2), "t1": round(f.t1, 2), "kinds": [f.kind],
                          "action": "unresolved", "ref_words": f.words})

    # 3. the residual check against the reference
    fkeys, _ = flat(final)
    residual = [b - a for a, b in dropped_spans(align(ref.keys, fkeys), ref.keys, fkeys)]
    # A splice can only leave text twice if old words were anchored outside their clip.
    inserts = insert_spans(full_ops(ref.keys, fkeys), ref, th)
    filled = sum(1 for w in final if w.src == "ref")
    tried = [r for r in clip_rows if r["tries"]]
    report = {
        "version": VERSION, "thresholds": th,
        "flags": [f.as_dict() for f in flags],
        "clips": clip_rows,
        "spans": spans,
        "counts": {
            "flags": len(flags), "flags_by_kind": dict(Counter(f.kind for f in flags)),
            "clips": len(clip_rows), "tries": sum(len(r["tries"]) for r in clip_rows),
            "retry_ok": sum(r["result"] == "retry_ok" for r in clip_rows),
            "retry_failed": sum(r["result"] == "failed" for r in clip_rows),
            "first_try_ok": sum(bool(r["tries"]) and r["tries"][0]["ok"] for r in clip_rows),
            "fills": sum(s["action"] == "filled" for s in spans),
            "unresolved": sum(s["action"] == "unresolved" for s in spans),
            "unverified": sum(s["action"] == "unverified" for s in spans),
        },
        "filled_words": filled, "words": len(final), "ref_words": len(ref.words),
        "retry_wall_sec": round(retry_wall, 2), "retried_audio_sec": round(sum(r["b"] - r["a"] for r in tried), 1),
        "residual": {"longest_run": max(residual, default=0), "runs_ge8": sum(n >= 8 for n in residual),
                     "insert_runs": len(inserts), "longest_insert": max((f.words for f in inserts), default=0)},
    }
    return Result(final, report)


def replace(cur: list[Word], a: float, b: float, new: list[Word]) -> list[Word]:
    """``cur`` with every word anchored in [a, b) swapped for ``new`` (anchored in
    [a, b) too). The sort is stable, so words sharing a time keep their order."""
    keep = [w for w in cur if not a <= w.t < b]
    return sorted(keep + new, key=lambda w: w.t)


def _restamp(final: list[Word], ref: Ref) -> None:
    """Re-anchor Nemotron words after splicing; filled words keep their own times."""
    keep = {id(w): w.t for w in final if w.src == "ref"}
    stamp(final, ref)
    for w in final:
        if id(w) in keep:
            w.t = keep[id(w)]
    final.sort(key=lambda w: w.t)


def word_rows(final: list[Word], ref: Ref) -> list[list[Any]]:
    """[word, start, end] (plus ``"ref"`` for filled words), times from the reference:
    a matched or substituted word takes its reference word's start and end, an
    inserted word sits between its neighbours."""
    keys, owner = flat(final)
    ops = full_ops(ref.keys, keys)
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
    for i in range(len(se)):
        if math.isnan(se[i][0]):
            nxt = next((se[j][0] for j in range(i + 1, len(se)) if not math.isnan(se[j][0])), prev_end)
            se[i] = [prev_end, max(prev_end, nxt)]
        prev_end = se[i][1]
    return [[w.raw, round(s, 3), round(e, 3), *(["ref"] if w.src == "ref" else [])]
            for w, (s, e) in zip(final, se)]


# ------------------------------------------------------------------------ CLI
def server_transcriber(args: argparse.Namespace, audio: Any, terms: list[str]) -> Transcriber:
    """Retries through run.py's NemotronBackend: greedy first, then temperature 0.2
    with seeds 1, 2 (2026-12-19, R5: all three equally good on <= 90 s clips)."""
    from run import SAMPLE_RATE, NemotronBackend

    def go(a: float, b: float, attempt: int) -> str:
        rargs = argparse.Namespace(server=args.server, instruction=args.instruction,
                                   temperature=None if attempt == 0 else 0.2,
                                   seed=None if attempt == 0 else attempt,
                                   request_timeout=args.request_timeout, request_attempts=2)
        be = NemotronBackend(rargs)
        be.model_id = args.model_id
        text, _, _ = be._one(audio[int(a * SAMPLE_RATE):int(b * SAMPLE_RATE)], terms)
        return text

    return go


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifest", type=Path, required=True)
    ap.add_argument("--results", type=Path, required=True, help="results dir holding <tag>/")
    ap.add_argument("--tag", required=True, help="raw nemotron run.py result to guard")
    ap.add_argument("--out-tag", help="default <tag>+guard")
    ap.add_argument("--ref-dir", type=Path, required=True,
                    help="production words per clip: <clip>.json with words [[w, start, end]] (gate0.py fetch)")
    ap.add_argument("--lexicon-dir", type=Path, help="override run.json's lexicon_dir")
    ap.add_argument("--offline", action="store_true", help="no retries: detect and fill only")
    ap.add_argument("--server", default="http://127.0.0.1:8080")
    ap.add_argument("--instruction", help="as run.py (default: run.json's)")
    ap.add_argument("--request-timeout", type=float, default=0.0)
    ap.add_argument("--clips", help="comma list of clip ids (default: all)")
    args = ap.parse_args(argv)

    from run import lexicon_terms

    man = json.loads(args.manifest.read_text(encoding="utf-8"))
    src = args.results / args.tag
    run_info = json.loads((src / "run.json").read_text(encoding="utf-8"))
    params = run_info.get("params", {})
    if args.instruction is None:
        args.instruction = params.get("instruction")
    out = args.results / (args.out_tag or f"{args.tag}+guard")
    out.mkdir(parents=True, exist_ok=True)
    wanted = set(args.clips.split(",")) if args.clips else None
    if not args.offline:
        import urllib.request

        with urllib.request.urlopen(args.server.rstrip("/") + "/v1/models", timeout=30) as r:
            args.model_id = json.loads(r.read())["data"][0]["id"]
    totals: Counter = Counter()
    for clip in man["clips"]:
        if wanted and clip["id"] not in wanted:
            continue
        dst, rp = out / f"{clip['id']}.json", src / f"{clip['id']}.json"
        if dst.exists() or not rp.exists():
            continue
        raw = json.loads(rp.read_text(encoding="utf-8"))
        ref = json.loads((args.ref_dir / f"{clip['id']}.json").read_text(encoding="utf-8"))
        terms: list[str] = []
        if params.get("bias") == "lexicon":
            lex = args.lexicon_dir or Path(params["lexicon_dir"])
            terms = lexicon_terms(lex / f"{clip['book']}.json", params.get("bias_top") or 60,
                                  words=bool(params.get("lexicon_words")),
                                  aliases=bool(params.get("lexicon_aliases")))
        transcribe = None
        if not args.offline:
            from run import load_audio

            audio = load_audio(args.manifest.parent / clip["audio"])
            transcribe = server_transcriber(args, audio, terms)
        res = guard_track(ref["words"], raw, terms, clip.get("silences", []), clip["duration"], transcribe)
        rows = word_rows(res.words, Ref.build(ref["words"]))
        rep = res.report
        rep["reference"] = {"model": ref.get("model"), "source": str(args.ref_dir)}
        dst.write_text(json.dumps({
            "clip": clip["id"], "text": " ".join(w.raw for w in res.words), "audio_sec": raw.get("audio_sec"),
            "wall_sec": round((raw.get("wall_sec") or 0) + rep["retry_wall_sec"], 3), "raw_tag": args.tag,
            "raw_wall_sec": raw.get("wall_sec"), "words": rows, "guard": rep,
        }), encoding="utf-8")
        c = rep["counts"]
        totals.update({k: v for k, v in c.items() if isinstance(v, int)})
        totals.update({"filled_words": rep["filled_words"], "words": rep["words"], "tracks": 1})
        totals["retry_wall_ms"] += int(rep["retry_wall_sec"] * 1000)
        print(f"{clip['id']}: {c['flags']} flags, {c['clips']} clips, {c['retry_ok']} retried ok, "
              f"{c['fills']} fills ({rep['filled_words']} words), residual longest "
              f"{rep['residual']['longest_run']}", flush=True)
    (out / "run.json").write_text(json.dumps({
        **run_info, "guard": {"version": VERSION, "raw_tag": args.tag, "offline": args.offline,
                              "thresholds": TH, "totals": dict(totals)}}, indent=1), encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
