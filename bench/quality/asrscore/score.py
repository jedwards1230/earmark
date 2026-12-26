#!/usr/bin/env python3
"""Score ASR bench results against the public-domain reference texts (stdlib only).

    python bench/asr/score.py --manifest work/manifest.json --results work/results \
        --out work/report [--models prod,granite-4.1-2b,...]

For every clip, each model's hypothesis is aligned to its book's reference
(align.py). All models are then scored over the SAME reference range — the
intersection of the ranges every model aligned to — so a model is never
rewarded for dropping a hard passage at a clip edge.

Metrics (pooled over clips, then per book):

- WER / CER on normalised text (textnorm.py);
- name recall: reference proper nouns (textnorm.extract_names) the model got
  exactly right — case-insensitive, so a lowercase model is not penalised here;
- casing F1 for capitalised words, punctuation F1 for sentence ends and commas,
  both over words the model got right (ok pairs);
- RTFx and peak VRAM from the run files;
- coarse gaps: alignment gaps too large for exact DP, paired by position
  (per clip in report.json, listed in report.md; WER there is approximate).

Writes report.json, report.md and diff.html (side-by-side error regions).
"""

from __future__ import annotations

import argparse
import html
import json
import sys
from collections import Counter, defaultdict
from dataclasses import dataclass, field
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from align import DEL, INS, OK, SUB, Alignment, align, char_distance
from textnorm import Token, is_capitalised, name_key, punct_class, tokenize


@dataclass
class Counts:
    ref_words: int = 0
    sub: int = 0
    dele: int = 0
    ins: int = 0
    ref_chars: int = 0
    char_err: int = 0
    names: int = 0
    names_ok: int = 0
    cap_tp: int = 0
    cap_fp: int = 0
    cap_fn: int = 0
    end_tp: int = 0
    end_fp: int = 0
    end_fn: int = 0
    comma_tp: int = 0
    comma_fp: int = 0
    comma_fn: int = 0
    audio_sec: float = 0.0
    wall_sec: float = 0.0
    hyp_head: int = 0
    hyp_tail: int = 0
    coarse_gaps: int = 0
    name_misses: Counter = field(default_factory=Counter)

    def add(self, o: Counts) -> None:
        for k, v in vars(o).items():
            if isinstance(v, Counter):
                getattr(self, k).update(v)
            else:
                setattr(self, k, getattr(self, k) + v)

    def summary(self) -> dict:
        def f1(tp: int, fp: int, fn: int) -> float | None:
            return round(2 * tp / (2 * tp + fp + fn), 4) if tp + fp + fn else None

        errs = self.sub + self.dele + self.ins
        return {
            "ref_words": self.ref_words,
            "wer": round(errs / self.ref_words, 4) if self.ref_words else None,
            "sub": self.sub, "del": self.dele, "ins": self.ins,
            "cer": round(self.char_err / self.ref_chars, 4) if self.ref_chars else None,
            "names": self.names,
            "name_recall": round(self.names_ok / self.names, 4) if self.names else None,
            "casing_f1": f1(self.cap_tp, self.cap_fp, self.cap_fn),
            "sentence_end_f1": f1(self.end_tp, self.end_fp, self.end_fn),
            "comma_f1": f1(self.comma_tp, self.comma_fp, self.comma_fn),
            "rtfx": round(self.audio_sec / self.wall_sec, 1) if self.wall_sec else None,
            "audio_h": round(self.audio_sec / 3600, 2),
            "unaligned_hyp_words": self.hyp_head + self.hyp_tail,
            "coarse_gaps": self.coarse_gaps,
            "top_name_misses": [f"{r} → {h}" for (r, h), _ in self.name_misses.most_common(15)],
        }


def load_hyp(path: Path) -> tuple[list[Token], dict]:
    d = json.loads(path.read_text(encoding="utf-8"))
    return tokenize(d.get("text", "")), d


def score_ops(al: Alignment, lo: int, hi: int, ref: list[Token], hyp: list[Token],
              names: set[str]) -> Counts:
    """Count errors for ops whose reference index falls in [lo, hi), plus
    insertions strictly inside that range."""
    c = Counts()
    last_ref = None
    run_ref: list[str] = []
    run_hyp: list[str] = []

    def flush() -> None:
        if run_ref or run_hyp:
            c.char_err += char_distance(" ".join(run_ref), " ".join(run_hyp))
            run_ref.clear()
            run_hyp.clear()

    for op in al.ops:
        if op.ref is not None:
            last_ref = op.ref
        in_range = (op.ref is not None and lo <= op.ref < hi) or (
            op.kind == INS and last_ref is not None and lo <= last_ref < hi - 1)
        if not in_range:
            continue
        if op.kind == OK:
            flush()
            r, h = ref[op.ref], hyp[op.hyp]
            c.ref_chars += len(r.norm) + 1
            if r.raw and h.raw:
                rc, hc = is_capitalised(r.raw), is_capitalised(h.raw)
                c.cap_tp += rc and hc
                c.cap_fp += hc and not rc
                c.cap_fn += rc and not hc
                rp, hp = punct_class(r.raw), punct_class(h.raw)
                for cls in ("end", "comma"):
                    tp = rp == cls and hp == cls
                    fp = hp == cls and rp != cls
                    fn = rp == cls and hp != cls
                    setattr(c, f"{cls}_tp", getattr(c, f"{cls}_tp") + tp)
                    setattr(c, f"{cls}_fp", getattr(c, f"{cls}_fp") + fp)
                    setattr(c, f"{cls}_fn", getattr(c, f"{cls}_fn") + fn)
        elif op.kind == SUB:
            c.sub += 1
            c.ref_chars += len(ref[op.ref].norm) + 1
            run_ref.append(ref[op.ref].norm)
            run_hyp.append(hyp[op.hyp].norm)
        elif op.kind == DEL:
            c.dele += 1
            c.ref_chars += len(ref[op.ref].norm) + 1
            run_ref.append(ref[op.ref].norm)
        else:
            c.ins += 1
            run_hyp.append(hyp[op.hyp].norm)
        if op.ref is not None:
            c.ref_words += 1
            if name_key(ref[op.ref].norm) in names:
                c.names += 1
                if op.kind == OK:
                    c.names_ok += 1
                else:
                    got = hyp[op.hyp].norm if op.kind == SUB else "∅"
                    c.name_misses[(ref[op.ref].norm, got)] += 1
    flush()
    return c


def ref_view(al: Alignment, hyp: list[Token]) -> tuple[dict[int, str], dict[int, str]]:
    """Per reference index: what the model wrote there, and any insertions before it."""
    at: dict[int, str] = {}
    before: dict[int, list[str]] = defaultdict(list)
    pending: list[str] = []
    for op in al.ops:
        if op.kind == INS:
            pending.append(hyp[op.hyp].raw or hyp[op.hyp].norm)
            continue
        if pending:
            before[op.ref] = pending
            pending = []
        if op.kind == OK:
            at[op.ref] = "="
        elif op.kind == SUB:
            at[op.ref] = hyp[op.hyp].raw or hyp[op.hyp].norm
        else:
            at[op.ref] = ""
    return at, {k: " ".join(v) for k, v in before.items()}


def diff_html(clip_id: str, ref: list[Token], lo: int, hi: int,
              views: dict[str, tuple[dict[int, str], dict[int, str]]], context: int = 4,
              max_regions: int = 120) -> str:
    bad = set()
    for at, before in views.values():
        for i in range(lo, hi):
            if at.get(i, "") != "=" or i in before:
                bad.add(i)
    regions: list[tuple[int, int]] = []
    for i in sorted(bad):
        a, b = max(lo, i - context), min(hi, i + context + 1)
        if regions and a <= regions[-1][1]:
            regions[-1] = (regions[-1][0], max(b, regions[-1][1]))
        else:
            regions.append((a, b))
    models = list(views)
    rows = []
    for a, b in regions[:max_regions]:
        cells = [" ".join(html.escape(ref[i].raw or ref[i].norm) for i in range(a, b))]
        for m in models:
            at, before = views[m]
            parts = []
            for i in range(a, b):
                if i in before:
                    parts.append(f"<ins>{html.escape(before[i])}</ins>")
                w = at.get(i)
                if w == "=":
                    parts.append(html.escape(ref[i].norm))
                elif w is None:
                    parts.append('<span class="na">·</span>')
                elif w == "":
                    parts.append(f"<del>{html.escape(ref[i].norm)}</del>")
                else:
                    parts.append(f"<mark>{html.escape(w)}</mark>")
            cells.append(" ".join(parts))
        rows.append("<tr>" + "".join(f"<td>{c}</td>" for c in cells) + "</tr>")
    head = "".join(f"<th>{html.escape(m)}</th>" for m in ["reference"] + models)
    more = f"<p>{len(regions) - max_regions} more regions not shown.</p>" if len(regions) > max_regions else ""
    return (f'<h2 id="{html.escape(clip_id)}">{html.escape(clip_id)}</h2>'
            f"<table><tr>{head}</tr>{''.join(rows)}</table>{more}")


_CSS = """body{font:14px/1.4 system-ui,sans-serif;margin:1.5rem}table{border-collapse:collapse;
width:100%;margin-bottom:2rem}td,th{border:1px solid #8884;padding:.3rem .5rem;vertical-align:top}
th{position:sticky;top:0;background:Canvas}mark{background:#f5c2c2;color:inherit}
del{background:#f0d9a8;color:inherit}ins{background:#bfe3c4;text-decoration:none}.na{opacity:.4}
@media(prefers-color-scheme:dark){mark{background:#7a3030}del{background:#6b5520}ins{background:#2f5e37}}"""


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifest", type=Path, required=True)
    ap.add_argument("--results", type=Path, required=True, help="dir with one subdir per model")
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--models", help="comma list of model dirs (default: all)")
    ap.add_argument("--no-diff", action="store_true")
    args = ap.parse_args(argv)

    man = json.loads(args.manifest.read_text(encoding="utf-8"))
    base = args.manifest.parent
    models = args.models.split(",") if args.models else sorted(
        p.name for p in args.results.iterdir() if p.is_dir())
    runs = {}
    for m in models:
        rp = args.results / m / "run.json"
        runs[m] = json.loads(rp.read_text(encoding="utf-8")) if rp.exists() else {}

    refs: dict[str, list[Token]] = {}
    names: dict[str, set[str]] = {}
    for book, b in man["books"].items():
        refs[book] = tokenize((base / b["ref"]).read_text(encoding="utf-8"))
        names[book] = set(b["names"])

    totals = {m: Counts() for m in models}
    per_book = {m: defaultdict(Counts) for m in models}
    clip_rows = []
    diffs = []
    for clip in man["clips"]:
        book = clip["book"]
        ref = refs[book]
        aligned: dict[str, tuple[Alignment, list[Token], dict]] = {}
        for m in models:
            hp = args.results / m / f"{clip['id']}.json"
            if not hp.exists():
                continue
            hyp, meta = load_hyp(hp)
            aligned[m] = (align([t.norm for t in ref], [t.norm for t in hyp]), hyp, meta)
        missing = [m for m in models if m not in aligned]
        if missing:
            print(f"warn: {clip['id']}: no result for {','.join(missing)} — clip skipped", file=sys.stderr)
            continue
        lo = max(a.ref_start for a, _, _ in aligned.values())
        hi = min(a.ref_end for a, _, _ in aligned.values())
        if hi - lo < 50:
            print(f"warn: {clip['id']}: common reference range too short ({hi - lo} words) — skipped",
                  file=sys.stderr)
            continue
        row = {"clip": clip["id"], "book": book, "ref_range": [lo, hi]}
        views = {}
        for m, (al, hyp, meta) in aligned.items():
            c = score_ops(al, lo, hi, ref, hyp, names[book])
            c.audio_sec = float(meta.get("audio_sec") or 0)
            c.wall_sec = float(meta.get("wall_sec") or 0)
            c.hyp_head, c.hyp_tail = al.hyp_head, al.hyp_tail
            c.coarse_gaps = al.coarse_gaps
            totals[m].add(c)
            per_book[m][book].add(c)
            s = c.summary()
            row[m] = {k: s[k] for k in ("wer", "cer", "name_recall", "coarse_gaps")}
            views[m] = ref_view(al, hyp)
        clip_rows.append(row)
        if not args.no_diff:
            diffs.append(diff_html(clip["id"], ref, lo, hi, views))

    report = {
        "models": {m: {**totals[m].summary(),
                       # torch backends report their own process; nemotron the whole card.
                       "peak_vram_mib": runs[m].get("peak_reserved_mib") or runs[m].get("peak_card_used_mib"),
                       "model": runs[m].get("model"), "params": runs[m].get("params")}
                   for m in models},
        "per_book": {m: {b: c.summary() for b, c in per_book[m].items()} for m in models},
        "clips": clip_rows,
    }
    args.out.mkdir(parents=True, exist_ok=True)
    (args.out / "report.json").write_text(json.dumps(report, indent=2), encoding="utf-8")

    def pct(v: float | None) -> str:
        return "—" if v is None else f"{100 * v:.1f}%"

    lines = ["# ASR bench report", "",
             (f"{len(clip_rows)} clips scored. WER/CER on normalised text; names = reference "
              "proper nouns spelled right (case-insensitive); casing and punctuation F1 over "
              "correctly recognised words."), "",
             "| model | WER | CER | names | casing F1 | sentence-end F1 | comma F1 | RTFx | peak VRAM |",
             "|---|---|---|---|---|---|---|---|---|"]
    for m in sorted(models, key=lambda m: report["models"][m]["wer"] or 9):
        s = report["models"][m]
        vram = f"{s['peak_vram_mib'] / 1024:.1f} GB" if s["peak_vram_mib"] else "—"
        lines.append(f"| {m} | {pct(s['wer'])} | {pct(s['cer'])} | {pct(s['name_recall'])} "
                     f"({s['names']}) | {pct(s['casing_f1'])} | {pct(s['sentence_end_f1'])} | "
                     f"{pct(s['comma_f1'])} | {s['rtfx'] or '—'} | {vram} |")
    lines += ["", "## Per book (WER / names)", "", "| model | " + " | ".join(man["books"]) + " |",
              "|---|" + "---|" * len(man["books"])]
    for m in models:
        cells = []
        for b in man["books"]:
            s = report["per_book"][m].get(b)
            cells.append(f"{pct(s['wer'])} / {pct(s['name_recall'])}" if s else "—")
        lines.append(f"| {m} | " + " | ".join(cells) + " |")
    coarse = [f"{r['clip']} {m} ({r[m]['coarse_gaps']})" for r in clip_rows for m in models
              if r.get(m, {}).get("coarse_gaps")]
    lines += ["", "## Coarse gaps", "",
              ("Gaps between anchors too large for exact alignment, paired word by word "
               "instead (WER there is approximate): " + ("; ".join(coarse) if coarse else "none") + ".")]
    lines += ["", "## Most frequent name misses", ""]
    for m in models:
        lines.append(f"- **{m}**: " + ("; ".join(report["models"][m]["top_name_misses"][:10]) or "none"))
    (args.out / "report.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    if diffs:
        (args.out / "diff.html").write_text(
            f"<!doctype html><meta charset=utf-8><title>ASR bench diffs</title><style>{_CSS}</style>"
            "<p>Per clip, every region where any model differs from the reference. "
            "<mark>substituted</mark> <del>deleted</del> <ins>inserted</ins>; plain = correct.</p>"
            + "".join(diffs), encoding="utf-8")
    print((args.out / "report.md").read_text(encoding="utf-8"))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
