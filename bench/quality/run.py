#!/usr/bin/env python3
"""earmark quality bench: final transcript text and search, against a baseline.

    python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench [--sets pd,ic]
        [--skip-export] [--write-baseline]

Steps (docs/QUALITY_BENCH.md has the why; bench/quality/README.md the setup):

  1. build the Go half (bench/quality) from this checkout: it IS the code measured;
  2. export   the sets' books from the source database, read-only
              (EARMARK_BENCH_SOURCE_URL); --skip-export reuses the last snapshot,
              which isolates a code change from new data;
  3. build    chunk + replay corrections with the worker's own code;
  4. score    the public-domain books' raw and final text against Project
              Gutenberg (fetched once into the work dir) with the ASR bench's
              scorer: WER, CER, names, casing, sentence ends;
  5. resolve  every query's anchor to (track, time range);
  6. search   index the final chunks into a scratch Postgres (EARMARK_BENCH_PG_URL,
              this build's migrations) and run each query through the four MCP
              search shapes (LITELLM_API_KEY for the embeddings);
  7. compare  with the baseline under thresholds.json and write report-<set>.md/.json.

Sets: `pd` is the repository's (queries/pd.jsonl, baseline-pd.json); any other
set lives in the source database's bench_queries, with its baseline in
bench_runs. A database set with no rows is skipped, and says so.

Exit status: 0 no regression, 1 a metric crossed its threshold, 2 the run failed.
Stdlib only.
"""

from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import json
import os
import subprocess
import sys
import urllib.request
from collections import defaultdict
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
sys.path.insert(0, str(HERE / "asrscore"))

from align import DEL, INS, align
from textnorm import extract_names, name_forms, strip_gutenberg, tokenize

TYPES = ("name", "quote", "paraphrase")
MODES = ("semantic", "semantic_book", "text", "text_book")
TEXT_METRICS = ("wer", "cer", "name_recall", "casing_f1", "sentence_end_f1")
SEARCH_METRICS = ("hit1", "hit5", "mrr")
IC_MAX_ANCHOR_WORDS = 12  # a database set quotes in-copyright books: keep anchors short
# gutenberg.org goes down for maintenance; the PGLAF mirror serves the same cache (as bench/asr).
MIRRORS = ("https://www.gutenberg.org/cache/epub/{id}/pg{id}.txt",
           "https://gutenberg.pglaf.org/cache/epub/{id}/pg{id}.txt")


class BenchError(Exception):
    """A run that cannot produce a verdict (exit 2)."""


def log(*a: object) -> None:
    print(*a, file=sys.stderr, flush=True)


def run(cmd: list[str], **kw) -> None:
    log("+", " ".join(cmd))
    subprocess.run(cmd, check=True, **kw)


def read_jsonl(path: Path) -> list[dict]:
    out = []
    for n, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        if line.strip():
            try:
                out.append(json.loads(line))
            except json.JSONDecodeError as e:
                raise BenchError(f"{path}:{n}: {e}") from e
    return out


def write_json(path: Path, v: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(v, indent=1, ensure_ascii=False) + "\n", encoding="utf-8")


# ─── References ────────────────────────────────────────────────────────────────

def fetch_gutenberg(book_id: int, dest: Path) -> str:
    if dest.exists():
        return dest.read_text(encoding="utf-8")
    last = None
    for url in MIRRORS:
        try:
            with urllib.request.urlopen(url.format(id=book_id), timeout=60) as r:
                body = r.read().decode("utf-8-sig")
            if "*** START OF" in body:
                text = strip_gutenberg(body)
                dest.parent.mkdir(parents=True, exist_ok=True)
                dest.write_text(text, encoding="utf-8")
                return text
            last = f"{url}: no Gutenberg START marker (maintenance page?)"
        except OSError as e:  # urllib errors subclass OSError
            last = f"{url}: {e}"
    raise BenchError(f"could not fetch Gutenberg #{book_id}: {last}")


def pd_manifest(work: Path, books: dict, tracks: list[dict]) -> Path:
    """The scorer's manifest: each book's reference and proper nouns, every track."""
    man: dict = {"set": "pd", "books": {}, "clips": []}
    for key, b in sorted(books.items()):
        text = fetch_gutenberg(b["gutenberg"], work / "refs" / f"{key}.txt")
        toks = tokenize(text)
        names = extract_names(toks, 3)
        man["books"][key] = {"gutenberg": b["gutenberg"], "ref": f"refs/{key}.txt",
                             "names": sorted(names, key=lambda n: -names[n]), "name_forms": name_forms(toks, names)}
    man["clips"] = [{"id": t["clip"], "book": t["book"], "file": t["file_path"]} for t in tracks]
    path = work / "manifest-pd.json"
    write_json(path, man)
    return path


# ─── Answers ───────────────────────────────────────────────────────────────────

def track_words(work: Path, set_: str, clip: str) -> list[tuple[str, float, float]]:
    """Normalised words of a track's transcript with their times."""
    d = json.loads((work / "source" / set_ / f"{clip}.json").read_text(encoding="utf-8"))
    out = []
    for seg in d.get("segments") or []:
        for w in seg.get("words") or []:
            for t in tokenize(w["word"]):
                out.append((t.norm, float(w["start"]), float(w["end"])))
    return out


def find_all(seq: list[str], phrase: list[str]) -> list[int]:
    """Start indexes of phrase in seq (token lists)."""
    if not phrase:
        return []
    n, first = len(phrase), phrase[0]
    return [i for i in range(len(seq) - n + 1) if seq[i] == first and seq[i:i + n] == phrase]


class Resolver:
    """Maps a query's anchor to the answer's (track, time range).

    Public-domain books: the anchor is a fragment of the Gutenberg text; the
    reference is aligned to each track's transcript (align.py) and the answer is
    the track holding most of the anchor's words, timed by the words aligned to
    them. Other books: the anchor is a fragment of the transcript itself and
    must occur exactly once in the book."""

    def __init__(self, work: Path, set_: str, tracks: list[dict], refs: dict[str, list[str]]):
        self.work, self.set, self.refs = work, set_, refs
        self.tracks: dict[str, list[dict]] = defaultdict(list)
        for t in tracks:
            self.tracks[t["book"]].append(t)
        self._words: dict[str, list] = {}
        self._align: dict[str, dict[int, tuple[float, float]]] = {}

    def words(self, clip: str) -> list:
        if clip not in self._words:
            self._words[clip] = track_words(self.work, self.set, clip)
        return self._words[clip]

    def ref_times(self, book: str, clip: str) -> dict[int, tuple[float, float]]:
        """Reference index -> (start, end) of the transcript word aligned to it, cached
        under the work dir by the reference and the words."""
        if clip in self._align:
            return self._align[clip]
        w = self.words(clip)
        h = hashlib.sha256(json.dumps([self.refs[book][:50], len(self.refs[book]), w]).encode()).hexdigest()[:16]
        cp = self.work / "cache" / f"align-{clip}-{h}.json"
        if cp.exists():
            m = {int(k): tuple(v) for k, v in json.loads(cp.read_text()).items()}
        else:
            al = align(self.refs[book], [x[0] for x in w])
            m = {op.ref: (w[op.hyp][1], w[op.hyp][2]) for op in al.ops if op.kind not in (DEL, INS)}
            cp.parent.mkdir(parents=True, exist_ok=True)
            cp.write_text(json.dumps(m))
        self._align[clip] = m
        return m

    def resolve(self, q: dict) -> dict:
        anchor = [t.norm for t in tokenize(q["anchor"])]
        if not anchor:
            raise ValueError("empty anchor")
        if q["book"] not in self.tracks:
            raise ValueError(f"book {q['book']} has no tracks in this set")
        return self._resolve_ref(q, anchor) if q["book"] in self.refs else self._resolve_transcript(q, anchor)

    def _resolve_ref(self, q: dict, anchor: list[str]) -> dict:
        hits = find_all(self.refs[q["book"]], anchor)
        if len(hits) != 1:
            raise ValueError(f"anchor occurs {len(hits)} times in the Gutenberg text")
        i, j = hits[0], hits[0] + len(anchor)
        best = None
        for t in self.tracks[q["book"]]:
            m = self.ref_times(q["book"], t["clip"])
            ts = [m[k] for k in range(i, j) if k in m]
            if len(ts) * 2 >= j - i and (best is None or len(ts) > best[1]):
                best = (t, len(ts), min(x[0] for x in ts), max(x[1] for x in ts))
        if best is None:
            raise ValueError("anchor not found in any transcript (passage not narrated, or misaligned)")
        return {"clip": best[0]["clip"], "file_path": best[0]["file_path"], "range": [best[2], best[3]]}

    def _resolve_transcript(self, q: dict, anchor: list[str]) -> dict:
        if len(anchor) > IC_MAX_ANCHOR_WORDS:
            raise ValueError(f"anchor is {len(anchor)} words (max {IC_MAX_ANCHOR_WORDS})")
        found = []
        for t in self.tracks[q["book"]]:
            w = self.words(t["clip"])
            found += [(t, i) for i in find_all([x[0] for x in w], anchor)]
        if len(found) != 1:
            raise ValueError(f"anchor occurs {len(found)} times in the book's transcript")
        t, i = found[0]
        ws = self.words(t["clip"])[i:i + len(anchor)]
        return {"clip": t["clip"], "file_path": t["file_path"], "range": [min(x[1] for x in ws), max(x[2] for x in ws)]}


def resolve_answers(resolver: Resolver, queries: list[dict], book_dirs: dict[str, str]) -> tuple[list[dict], dict]:
    """Answer lines for the search step, and the queries whose anchor did not resolve."""
    out, failed = [], {}
    for q in queries:
        try:
            ans = resolver.resolve(q)
        except ValueError as e:
            failed[q["id"]] = str(e)
            continue
        out.append({**q, "book_dir": q.get("book_dir") or book_dirs[q["book"]], "answer": ans})
    return out, failed


# ─── Metrics ───────────────────────────────────────────────────────────────────

def rank_metrics(ranks: list[int]) -> dict:
    n = len(ranks)
    if not n:
        return {"n": 0}
    return {"n": n,
            "hit1": round(sum(r == 1 for r in ranks) / n, 4),
            "hit5": round(sum(1 <= r <= 5 for r in ranks) / n, 4),
            "mrr": round(sum(1 / r for r in ranks if r > 0) / n, 4)}


def search_metrics(queries: list[dict], results: list[dict], unresolved: set[str]) -> dict:
    """Per mode, overall and per query type. Every query counts: one whose anchor
    did not resolve is a miss (rank 0) in every mode it would run in, so a lost
    passage lowers the score instead of shrinking the denominator."""
    by = {(r["id"], r["mode"]): r["rank"] for r in results}
    out: dict = {}
    for mode in MODES:
        groups: dict[str, list[int]] = defaultdict(list)
        for q in queries:
            if mode.startswith("text") and not q.get("text_query"):
                continue
            if q["id"] in unresolved:
                rank = 0
            elif (q["id"], mode) in by:
                rank = by[(q["id"], mode)]
            else:
                raise BenchError(f"no {mode} result for {q['id']}")
            groups["all"].append(rank)
            groups[q["type"]].append(rank)
        out[mode] = {g: rank_metrics(groups[g]) for g in ("all", *TYPES) if groups[g]}
    return out


def text_metrics(score_report: dict, version: str) -> dict:
    keep = ("ref_words", "wer", "cer", "names", "name_recall", "casing_f1", "sentence_end_f1")
    per = {b: {k: s[k] for k in keep} for b, s in sorted(score_report["per_book"][version].items())}
    per["all"] = {k: score_report["models"][version][k] for k in keep}
    return per


# ─── Comparison ────────────────────────────────────────────────────────────────

def compare(metrics: dict, baseline: dict | None, thresholds: dict) -> tuple[str, list[dict]]:
    """Verdict and regressions. A metric regresses when it moves the wrong way by
    more than its threshold; metrics missing from either side are not compared.

    thresholds: {"text": {metric: {"max_increase"|"max_decrease": x}},
                 "search": {metric: {...}}}. Text is compared per book and over
    all books (final text only); search per mode, over all of a mode's queries."""
    if not baseline:
        return "no_baseline", []
    regs = []

    def check(where: str, metric: str, cur: float | None, base: float | None, rule: dict) -> None:
        if cur is None or base is None:
            return
        delta = cur - base
        if "max_increase" in rule and delta > rule["max_increase"] + 1e-9:
            regs.append({"where": where, "metric": metric, "baseline": base, "current": cur,
                         "delta": round(delta, 6), "limit": f"+{rule['max_increase']}"})
        if "max_decrease" in rule and -delta > rule["max_decrease"] + 1e-9:
            regs.append({"where": where, "metric": metric, "baseline": base, "current": cur,
                         "delta": round(delta, 6), "limit": f"-{rule['max_decrease']}"})

    for book, cur in metrics.get("text", {}).items():
        base = baseline.get("text", {}).get(book)
        if base:
            for m, rule in thresholds.get("text", {}).items():
                check(f"text/{book}", m, cur.get(m), base.get(m), rule)
    for mode, groups in metrics.get("search", {}).items():
        base = baseline.get("search", {}).get(mode, {}).get("all")
        if base and "all" in groups:
            for m, rule in thresholds.get("search", {}).items():
                check(f"search/{mode}", m, groups["all"].get(m), base.get(m), rule)
    return ("regression" if regs else "pass"), regs


# ─── Report ────────────────────────────────────────────────────────────────────

def pct(x: float | None, d: int = 2) -> str:
    return "—" if x is None else f"{100 * x:.{d}f}%"


def render(report: dict, baseline: dict | None) -> str:
    m = report["metrics"]
    L = [f"# Quality bench: set {report['set']}", "",
         (f"Code `{report['code_version']}`, started {report['started_at']}. "
          f"Verdict: **{report['verdict']}**."), ""]
    if report["regressions"]:
        L += ["## Regressions", "", "| where | metric | baseline | current | Δ | limit |", "|---|---|---|---|---|---|"]
        for r in report["regressions"]:
            L.append(f"| {r['where']} | {r['metric']} | {r['baseline']} | {r['current']} | {r['delta']:+} | {r['limit']} |")
        L.append("")
    if "text" in m:
        L += ["## Final text vs Project Gutenberg", "",
              "| book | WER | CER | names | casing F1 | sentence-end F1 | raw WER | raw names |",
              "|---|---|---|---|---|---|---|---|"]
        for b, s in m["text"].items():
            r = m.get("text_raw", {}).get(b, {})
            L.append(f"| {b} | {pct(s['wer'])} | {pct(s['cer'])} | {pct(s['name_recall'], 1)} | "
                     f"{pct(s['casing_f1'], 1)} | {pct(s['sentence_end_f1'], 1)} | {pct(r.get('wer'))} | "
                     f"{pct(r.get('name_recall'), 1)} |")
        L.append("")
    L += ["## Search", "", "Cells are hit@1 / hit@5 / MRR@10 (baseline in brackets).", "",
          "| mode | " + " | ".join(("all", *TYPES)) + " |", "|---|" + "---|" * (1 + len(TYPES))]
    for mode, groups in m["search"].items():
        cells = []
        for g in ("all", *TYPES):
            s = groups.get(g)
            if not s:
                cells.append("—")
                continue
            cell = f"{100 * s['hit1']:.0f} / {100 * s['hit5']:.0f} / {s['mrr']:.2f}"
            b = (baseline or {}).get("search", {}).get(mode, {}).get(g)
            if b:
                cell += f" ({100 * b['hit1']:.0f} / {100 * b['hit5']:.0f} / {b['mrr']:.2f})"
            cells.append(cell + f" n={s['n']}")
        L.append(f"| {mode} | " + " | ".join(cells) + " |")
    q = m["queries"]
    L += ["", f"Queries: {q['total']}, unresolved {len(q['unresolved'])}"
          + (": " + ", ".join(f"{k} ({v})" for k, v in q["unresolved"].items()) if q["unresolved"] else "") + "."]
    c = m.get("corrections")
    if c:
        L += ["", (f"Corrections: {c['applied']} of {c['corrections']} replayed ({c['stale']} stale), "
                   f"{c['chunks_corrected']} of {c['chunks']} chunks changed.")]
    return "\n".join(L) + "\n"


# ─── Driver ────────────────────────────────────────────────────────────────────

def code_version() -> str:
    """The checkout's commit, -dirty with uncommitted changes. (Release tags sit on
    chart-bump commits off main, so git describe cannot name a release here.)"""
    try:
        return subprocess.run(["git", "describe", "--always", "--abbrev=12", "--dirty", "--exclude", "*"],
                              cwd=REPO, capture_output=True, text=True, check=True).stdout.strip()
    except (OSError, subprocess.CalledProcessError):
        return "unknown"


def run_set(args: argparse.Namespace, gobin: str, set_: str, started: str, books: dict) -> str | None:
    work: Path = args.work
    tracks_path = work / "source" / set_ / "tracks.json"
    if set_ != "pd" and not (work / "queries" / f"{set_}.jsonl").exists():
        log(f"set {set_}: no queries (bench_queries has none for it); skipped")
        return None
    if not tracks_path.exists():
        raise BenchError(f"set {set_}: not exported (run without --skip-export)")
    tracks = json.loads(tracks_path.read_text(encoding="utf-8"))
    summary = json.loads((work / "built" / set_ / "summary.json").read_text(encoding="utf-8"))
    metrics: dict = {"corrections": summary}

    refs: dict[str, list[str]] = {}
    if set_ == "pd":
        queries = read_jsonl(HERE / "queries" / "pd.jsonl")
        book_dirs = {k: f"{args.books_root.rstrip('/')}/{b['dir']}" for k, b in books.items()}
        man = pd_manifest(work, books, tracks)
        run([sys.executable, "-I", str(HERE / "asrscore" / "score.py"), "--manifest", str(man),
             "--results", str(work / "results" / "pd"), "--out", str(work / "score-pd"),
             "--models", "raw,final", "--no-diff"], stdout=subprocess.DEVNULL)
        sc = json.loads((work / "score-pd" / "report.json").read_text(encoding="utf-8"))
        metrics["text"] = text_metrics(sc, "final")
        metrics["text_raw"] = text_metrics(sc, "raw")
        for k in books:
            refs[k] = [t.norm for t in tokenize((work / "refs" / f"{k}.txt").read_text(encoding="utf-8"))]
    else:
        queries = read_jsonl(work / "queries" / f"{set_}.jsonl")
        book_dirs = {q["book"]: q["book_dir"] for q in queries}

    answers, failed = resolve_answers(Resolver(work, set_, tracks, refs), queries, book_dirs)
    for k, v in failed.items():
        log(f"set {set_}: {k} unresolved: {v}")
    ans_path = work / "answers" / f"{set_}.jsonl"
    ans_path.parent.mkdir(parents=True, exist_ok=True)
    ans_path.write_text("".join(json.dumps(a, ensure_ascii=False) + "\n" for a in answers), encoding="utf-8")
    metrics["queries"] = {"total": len(queries), "unresolved": failed}

    run([gobin, "search", "--work", str(work), "--set", set_])
    results = read_jsonl(work / "search" / f"{set_}.jsonl")
    metrics["search"] = search_metrics(queries, results, set(failed))

    if set_ == "pd":
        bl_path = HERE / "baseline-pd.json"
    else:
        bl_path = work / f"baseline-{set_}.json"
    baseline = json.loads(bl_path.read_text(encoding="utf-8"))["metrics"] if bl_path.exists() else None
    thresholds = json.loads((HERE / "thresholds.json").read_text(encoding="utf-8"))
    verdict, regs = compare(metrics, baseline, thresholds)
    report = {"set": set_, "started_at": started, "code_version": code_version(), "verdict": verdict,
              "regressions": regs, "metrics": metrics}
    write_json(work / f"report-{set_}.json", report)
    md = render(report, baseline)
    (work / f"report-{set_}.md").write_text(md, encoding="utf-8")
    print(md)
    if args.write_baseline and set_ == "pd":
        write_json(HERE / "baseline-pd.json", {
            "measured": started, "code_version": report["code_version"],
            "note": "public-domain set; aggregates only (no text). Rewrite with run.py --write-baseline.",
            "metrics": {k: metrics[k] for k in ("text", "search", "queries")}})
        log(f"wrote {HERE / 'baseline-pd.json'}")
    return verdict


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--work", type=Path, default=Path.home() / ".cache" / "earmark-quality-bench",
                    help="work dir: snapshot, caches, reports (never in git)")
    ap.add_argument("--sets", default="pd,ic", help="pd and/or database query sets")
    ap.add_argument("--books-root", default="/books", help="BOOKS_DIR prefix of transcripts.file_path")
    ap.add_argument("--skip-export", action="store_true", help="reuse the last snapshot (isolates code changes)")
    ap.add_argument("--write-baseline", action="store_true",
                    help="after an intended change: rewrite baseline-pd.json from this run")
    args = ap.parse_args(argv)
    args.work = args.work.expanduser().resolve()
    sets = [s for s in args.sets.split(",") if s]
    started = dt.datetime.now(dt.UTC).isoformat(timespec="seconds")
    books = json.loads((HERE / "books.json").read_text(encoding="utf-8"))["books"]
    try:
        gobin = str(args.work / "bin" / "quality")
        run(["go", "build", "-o", gobin, "./bench/quality"], cwd=REPO)
        if not args.skip_export:
            if not os.environ.get("EARMARK_BENCH_SOURCE_URL"):
                raise BenchError("EARMARK_BENCH_SOURCE_URL is unset (or pass --skip-export to reuse the snapshot)")
            run([gobin, "export", "--work", str(args.work), "--books", str(HERE / "books.json"),
                 "--books-root", args.books_root, "--sets", ",".join(sets)])
        run([gobin, "build", "--work", str(args.work), "--sets", ",".join(sets)])
        verdicts = {s: run_set(args, gobin, s, started, books) for s in sets}
    except (BenchError, subprocess.CalledProcessError, OSError) as e:
        log(f"quality bench failed: {e}")
        return 2
    log("verdicts: " + ", ".join(f"{s}={v or 'skipped'}" for s, v in verdicts.items()))
    return 1 if "regression" in verdicts.values() else 0


if __name__ == "__main__":
    raise SystemExit(main())
