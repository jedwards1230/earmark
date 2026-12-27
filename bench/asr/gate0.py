#!/usr/bin/env python3
"""Gate 0: score ASR candidates on in-copyright books with weak labels.

There is no reference text for these books, so the labels are what earmark
already knows:

* **fix sites** — every place the production transcript holds a spelling that an
  *applied* judge correction replaced (``ergon`` -> ``eragon``). A candidate
  passes a site when its words aligned to that spot contain the corrected words.
  ``strict`` sites lie inside the finding's own span; ``book`` sites are every
  other occurrence of the same misheard proper noun in the sampled tracks.
* **name consistency** — how often each corrected name is written the one way,
  against near-miss spellings of it (``eragon`` vs ``ergon``/``erugon``).
* **content** — the candidate aligned to production: words dropped in a run
  (skipped passages) and the word-count ratio.

    # 1. tracks + labels + production words (bounded: one row per query)
    python bench/asr/gate0.py fetch --tracks tracks.tsv --books gate0_books.toml \\
        --work g0/ --psql "kubectl -n earmark exec -i earmark-pg-1 -c postgres -- psql -U postgres -d earmark"
    # 1b. free name lists from the judge's applied name fixes (bounded: one row per book)
    python bench/asr/gate0.py names --tracks tracks.tsv --work g0/ --psql "..."
    # 2. 16 kHz WAVs + manifest for run.py
    python bench/asr/gate0.py prepare --work g0/ --books-mount /mnt/tank-hdd/media/books
    # 3. after run.py has written g0/results/<tag>/
    python bench/asr/gate0.py score --work g0/ --arms nemotron+lex,nemotron

``tracks.tsv`` is ``dir|file_path|n`` (the tracks to sample, from a bounded
aggregate query). ``dir`` and ``file_path`` are database paths, both under
``/books/``: ``names`` matches findings on ``dir``, so a relative ``dir`` would
match nothing. Lines whose fields lack the prefix are skipped. Stdlib only, like the rest of bench/asr.
"""

from __future__ import annotations

import argparse
import json
import shlex
import subprocess
import sys
import tomllib
from collections import Counter, defaultdict
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

from align import INS, align, char_distance, dropped_spans
from prepare import cut, silences
from textnorm import name_key, norm_words

DB_PREFIX = "/books/"
# Row caps keep every query bounded; hitting one is reported (warn_cap), never silent.
FINDINGS_CAP = 100
NAMES_CAP = 100
FINDINGS_SQL = (
    "SELECT coalesce(json_agg(json_build_object('id', id, 'start', start_sec, 'end', end_sec, "
    "'type', issue_type, 'orig', original_text, 'fix', suggested_correction)), '[]')::text "
    "FROM (SELECT * FROM transcript_findings WHERE file_path = :'fp' AND patch_state = 'applied' "
    f"ORDER BY start_sec LIMIT {FINDINGS_CAP}) f;\n")
WORDS_SQL = ("SELECT json_build_object('model', model_name, 'segments', segments)::text "
             "FROM transcripts WHERE file_path = :'fp' LIMIT 1;\n")
# Distinct applied name corrections of one book, most frequent first (bounded:
# one row, at most NAMES_CAP names). n_out leaves out the tracks Gate 0 scores.
NAMES_SQL = (
    "SELECT coalesce(json_agg(r), '[]')::text FROM (SELECT suggested_correction AS fix, "
    "count(*) AS n, count(*) FILTER (WHERE file_path <> ALL (ARRAY(SELECT "
    "jsonb_array_elements_text(:'ex'::jsonb)))) AS n_out FROM transcript_findings "
    "WHERE patch_state = 'applied' AND issue_type = 'misheard_proper_noun' "
    f"AND starts_with(file_path, :'dir' || '/') GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT {NAMES_CAP}) r;\n")
NAME_TYPES = {"misheard_proper_noun"}


def psql(cmd: str, sql: str, fp: str | None = None, **params: str) -> str:
    if fp is not None:
        params["fp"] = fp
    argv = shlex.split(cmd) + ["-At", "-v", "ON_ERROR_STOP=1"]
    for k, v in params.items():
        argv += ["-v", f"{k}={v}"]
    res = subprocess.run(argv, input=sql, capture_output=True, text=True, check=True)
    return res.stdout.strip()


def warn_cap(n: int, cap: int, what: str) -> None:
    """A capped query that returned exactly ``cap`` rows was probably truncated."""
    if n >= cap:
        print(f"warning: {what}: {n} rows = the LIMIT {cap} cap, the rest were dropped",
              file=sys.stderr)


def duplicate_ids(clips: list[dict]) -> dict[str, list[str]]:
    """Clip ids shared by more than one track (multi-disc books number per disc)."""
    files: dict[str, list[str]] = defaultdict(list)
    for c in clips:
        files[c["id"]].append(c["file"])
    return {cid: fs for cid, fs in files.items() if len(fs) > 1}


def clip_id(key: str, file_path: str) -> str:
    import re
    import zlib

    m = re.search(r" - (\d+) - ", file_path)
    return f"{key}-{m.group(1) if m else zlib.crc32(file_path.encode()) % 10_000}"


# --------------------------------------------------------------------------- fetch
def cmd_fetch(args: argparse.Namespace) -> int:
    books = tomllib.loads(args.books.read_text(encoding="utf-8"))["books"]
    work = args.work
    for sub in ("prod", "findings"):
        (work / sub).mkdir(parents=True, exist_ok=True)
    clips = []
    for line in args.tracks.read_text(encoding="utf-8").splitlines():
        parts = line.split("|")
        if len(parts) < 3 or not (parts[0].startswith(DB_PREFIX) and parts[1].startswith(DB_PREFIX)):
            continue
        book_dir, fp = parts[0], parts[1]
        key = next((k for k, b in books.items() if b["match"] in book_dir), None)
        if key is None:
            print(f"skip (no book entry): {book_dir}")
            continue
        clips.append({"id": clip_id(key, fp), "book": key, "file": fp})
    # The caches below are keyed by clip id: a shared id would serve one track's
    # findings and words for another. Refuse before any cache is read.
    dups = duplicate_ids(clips)
    if dups:
        for cid, fs in sorted(dups.items()):
            print(f"error: clip id {cid} is shared by: {' | '.join(fs)}", file=sys.stderr)
        return 2
    for c in clips:
        cid, fp = c["id"], c["file"]
        fdst, pdst = work / "findings" / f"{cid}.json", work / "prod" / f"{cid}.json"
        if not fdst.exists():
            fdst.write_text(psql(args.psql, FINDINGS_SQL, fp), encoding="utf-8")
        if not pdst.exists():
            row = json.loads(psql(args.psql, WORDS_SQL, fp))
            words = [[w["word"], w["start"], w["end"]]
                     for seg in row["segments"] for w in (seg.get("words") or [])]
            pdst.write_text(json.dumps({"clip": cid, "model": row["model"],
                                        "text": " ".join(w for w, _, _ in words), "words": words}),
                            encoding="utf-8")
        n = len(json.loads(fdst.read_text()))
        warn_cap(n, FINDINGS_CAP, f"{cid} applied findings")
        print(f"{cid}: {n} applied findings")
    (work / "clips.json").write_text(json.dumps({"books": books, "clips": clips}, indent=1),
                                     encoding="utf-8")
    return 0


# --------------------------------------------------------------------------- names
def judge_term(fix: str) -> str | None:
    """A judge correction as a lexicon term: trimmed, possessive dropped, name-sized."""
    import re

    t = " ".join(fix.split()).strip(" ,.;:!?\"()[]")
    t = re.sub(r"['\u2019]s$", "", t)
    if not t or len(t) > 48 or len(t.split()) > 4 or not any(ch.isalpha() for ch in t):
        return None
    # Production transcripts are lowercase, and so are most fixes: a name list in
    # lowercase would teach a casing model to write names that way.
    return " ".join(w[:1].upper() + w[1:] for w in t.split()) if t.islower() else t


def judge_lexicon(rows: list[dict], key: str) -> dict:
    """earmark-lexicon-shaped JSON from (fix, n) rows; case variants merged, rank by n."""
    best: dict[str, tuple[int, str, int]] = {}
    for r in rows:
        t = judge_term(r["fix"])
        n = int(r[key])
        if t is None or n <= 0:
            continue
        k = t.casefold()
        tot, form, fn = best.get(k, (0, t, 0))
        best[k] = (tot + n, t if n > fn else form, max(fn, n))
    ranked = sorted(best.values(), key=lambda v: (-v[0], v[1]))
    return {"source": f"judge applied misheard_proper_noun corrections ({key})",
            "terms": [{"term": form, "kind": "name", "aliases": [], "source": "judge", "count": tot}
                      for tot, form, _ in ranked]}


def cmd_names(args: argparse.Namespace) -> int:
    """Free name lists from the judge's applied name fixes, one per book.

    ``judge-names``: every applied fix in the book, as production would have it
    before a re-transcription. Circular for Gate 0: the strict sites ARE some of
    these fixes, so its P1 is an upper bound. ``judge-names-heldout``: only fixes
    outside the scored tracks, the honest estimate.
    """
    clips = json.loads((args.work / "clips.json").read_text(encoding="utf-8"))
    dirs: dict[str, str] = {}
    scored: dict[str, list[str]] = defaultdict(list)
    for line in args.tracks.read_text(encoding="utf-8").splitlines():
        parts = line.split("|")
        if len(parts) < 3 or not parts[0].startswith(DB_PREFIX):
            continue
        key = next((k for k, b in clips["books"].items() if b["match"] in parts[0]), None)
        if key is not None:
            dirs[key] = parts[0]
    for c in clips["clips"]:
        scored[c["book"]].append(c["file"])
    for tag in ("judge-names", "judge-names-heldout"):
        (args.work / "lex" / tag).mkdir(parents=True, exist_ok=True)
    for key, d in sorted(dirs.items()):
        raw = args.work / "lex" / "judge-names" / f"{key}.rows.json"
        if not raw.exists():
            raw.write_text(psql(args.psql, NAMES_SQL, dir=d, ex=json.dumps(scored[key])),
                           encoding="utf-8")
        rows = json.loads(raw.read_text(encoding="utf-8"))
        warn_cap(len(rows), NAMES_CAP, f"{key} applied name fixes")
        if not rows:
            print(f"warning: no applied name fixes under {d}/ for {key}", file=sys.stderr)
        for tag, col in (("judge-names", "n"), ("judge-names-heldout", "n_out")):
            lex = judge_lexicon(rows, col)
            (args.work / "lex" / tag / f"{key}.json").write_text(json.dumps(lex, indent=1),
                                                                 encoding="utf-8")
            print(f"{tag}/{key}: {len(lex['terms'])} names")
    return 0


# ------------------------------------------------------------------------- prepare
def cmd_prepare(args: argparse.Namespace) -> int:
    work = args.work
    spec = json.loads((work / "clips.json").read_text(encoding="utf-8"))
    (work / "audio").mkdir(exist_ok=True)
    man: dict = {"set": "gate0", "books": {k: {"title": b["title"], "names": [], "name_forms": []}
                                           for k, b in spec["books"].items()}, "clips": []}
    for c in spec["clips"]:
        src = args.books_mount / c["file"].removeprefix(DB_PREFIX)
        wav = work / "audio" / f"{c['id']}.wav"
        if not wav.exists():
            cut(src, wav)
        import wave

        with wave.open(str(wav)) as w:
            dur = w.getnframes() / w.getframerate()
        man["clips"].append({**c, "duration": round(dur, 3), "audio": f"audio/{c['id']}.wav",
                             "silences": silences(wav)})
        print(f"{c['id']}: {dur / 60:.1f} min")
    (work / "manifest.json").write_text(json.dumps(man), encoding="utf-8")
    hours = sum(c["duration"] for c in man["clips"]) / 3600
    print(f"{len(man['clips'])} clips, {hours:.2f} h")
    return 0


# --------------------------------------------------------------------------- score
def keys(text: str) -> list[str]:
    return [name_key(w) for w in norm_words(text)]


def timed_tokens(words: list[list]) -> tuple[list[str], list[float]]:
    """Production words -> normalised tokens, each with its word's start time."""
    toks, times = [], []
    for w, s, _ in words:
        for k in keys(w):
            toks.append(k)
            times.append(float(s))
    return toks, times


def find_seq(toks: list[str], seq: list[str], lo: int = 0, hi: int | None = None) -> list[int]:
    hi = len(toks) if hi is None else hi
    n = len(seq)
    return [i for i in range(lo, max(lo, hi - n + 1)) if toks[i:i + n] == seq]


def fix_rules(findings: list[dict]) -> list[dict]:
    """Each applied finding as (orig tokens -> fix tokens, introduced / removed tokens)."""
    rules = []
    for f in findings:
        o, x = keys(f["orig"] or ""), keys(f["fix"] or "")
        if not o or not x or o == x:
            continue
        intro = list((Counter(x) - Counter(o)).elements())
        gone = list((Counter(o) - Counter(x)).elements())
        if not intro:
            continue
        rules.append({**f, "o": o, "x": x, "intro": intro, "gone": gone})
    return rules


def ref_to_hyp(ops) -> tuple[dict[int, int], dict[int, list[int]]]:
    """Map each aligned production index to its candidate index, plus insertions after it."""
    r2h: dict[int, int] = {}
    ins_after: dict[int, list[int]] = defaultdict(list)
    last_ref = -1
    for op in ops:
        if op.kind == INS:
            ins_after[last_ref].append(op.hyp)
            continue
        if op.hyp is not None:
            r2h[op.ref] = op.hyp
        last_ref = op.ref
    return r2h, ins_after


def hyp_window(i: int, j: int, r2h: dict[int, int], ins_after: dict[int, list[int]],
               pad: int = 1) -> list[int] | None:
    """Candidate token indices covering production tokens [i, j), widened by ``pad``."""
    idx: set[int] = set()
    for r in range(i - pad, j + pad):
        if r in r2h:
            idx.add(r2h[r])
        idx.update(ins_after.get(r, []))
    if not any(r in r2h for r in range(i - pad - 3, j + pad + 3)):
        return None  # outside the aligned run
    if idx:
        lo, hi = min(idx), max(idx)
        return list(range(lo, hi + 1))
    return []


def dropped_runs(al, ref: list[str], hyp: list[str]) -> list[int]:
    """Lengths of every run of production words the candidate is missing
    (``align.dropped_spans``: deletions inside the anchors, unmatched words at
    the unanchored edges)."""
    return [e - s for s, e in dropped_spans(al, ref, hyp)]


def near(a: str, b: str) -> bool:
    return a != b and a[:1] == b[:1] and char_distance(a, b) <= max(1, len(b) // 4)


def score_arm(work: Path, arm: str | None, spec: dict) -> dict:
    """Score one arm (``None`` = production itself)."""
    sites: dict[str, dict] = {}            # dedupe by clip + production index
    per_book: dict[str, Counter] = defaultdict(Counter)
    name_counts: dict[str, Counter] = defaultdict(Counter)  # book:name -> exact/near counts
    content = {"tracks": 0, "prod_words": 0, "hyp_words": 0, "longest_del_run": 0,
               "del_runs_ge20": 0, "del_runs_ge20_at": [], "ratio_out_of_band": [], "unaligned_frac": [],
               "coarse_gaps": []}
    # Drop guard (guard.py): what the pass leans on. Filled words are production's own,
    # so a guarded arm's P3 says little without them.
    guard = {"tracks": 0, "words": 0, "filled_words": 0, "fills": 0, "flags": 0, "clips": 0,
             "retry_ok": 0, "tries": 0, "unresolved": 0, "unverified": 0, "filled_at": []}
    missing: list[str] = []            # manifest clips with no result file for this arm
    misses: list[dict] = []
    book_rules: dict[str, list[dict]] = defaultdict(list)
    clip_rules: dict[str, list[dict]] = {}
    for c in spec["clips"]:
        rules = fix_rules(json.loads((work / "findings" / f"{c['id']}.json").read_text()))
        clip_rules[c["id"]] = rules
        book_rules[c["book"]].extend(r for r in rules if r["type"] in NAME_TYPES and len(r["o"]) <= 3)

    for c in spec["clips"]:
        prod = json.loads((work / "prod" / f"{c['id']}.json").read_text())
        ptoks, ptimes = timed_tokens(prod["words"])
        if arm is None:
            htoks = ptoks
        else:
            hp = work / "results" / arm / f"{c['id']}.json"
            if not hp.exists():
                missing.append(c["id"])
                continue
            res = json.loads(hp.read_text())
            htoks = keys(res["text"])
            g = res.get("guard")
            if g:
                guard["tracks"] += 1
                guard["words"] += g["words"]
                guard["filled_words"] += g["filled_words"]
                for k in ("fills", "flags", "clips", "retry_ok", "tries", "unresolved", "unverified"):
                    guard[k] += g["counts"][k]
                if g["filled_words"]:
                    guard["filled_at"].append([c["id"], g["filled_words"]])
        al = align(ptoks, htoks)
        r2h, ins_after = ref_to_hyp(al.ops)

        # content: dropped runs and length ratio
        content["tracks"] += 1
        content["prod_words"] += len(ptoks)
        content["hyp_words"] += len(htoks)
        for n in dropped_runs(al, ptoks, htoks):
            if n >= 20:
                content["del_runs_ge20"] += 1
                content["del_runs_ge20_at"].append(c["id"])
            content["longest_del_run"] = max(content["longest_del_run"], n)
        ratio = len(htoks) / max(1, len(ptoks))
        if not 0.95 <= ratio <= 1.05:
            content["ratio_out_of_band"].append([c["id"], round(ratio, 3)])
        cov = sum(1 for op in al.ops if op.ref is not None) / max(1, len(ptoks))
        content["unaligned_frac"].append([c["id"], round(1 - cov, 3)])
        if al.coarse_gaps:
            content["coarse_gaps"].append([c["id"], al.coarse_gaps])

        # fix sites
        def add_site(i: int, rule: dict, kind: str, c: dict = c, r2h: dict = r2h,
                     ins_after: dict = ins_after, htoks: list = htoks) -> None:
            key = f"{c['id']}:{i}"
            if key in sites and sites[key]["kind"] == "strict":
                return
            win = hyp_window(i, i + len(rule["o"]), r2h, ins_after)
            if win is None:
                verdict, got = "unaligned", []
            else:
                got = [htoks[h] for h in win]
                bag = Counter(got)
                if not Counter(rule["intro"]) - bag:
                    verdict = "fixed"
                elif rule["gone"] and not Counter(rule["gone"]) - bag:
                    verdict = "same_error"
                elif any(near(g, t) for t in rule["intro"] for g in got):
                    verdict = "near_miss"
                else:
                    verdict = "other"
            sites[key] = {"kind": kind, "book": c["book"], "clip": c["id"], "verdict": verdict,
                          "name": rule["type"] in NAME_TYPES, "orig": rule["orig"],
                          "fix": rule["fix"], "got": " ".join(got)}

        for rule in clip_rules[c["id"]]:
            lo = next((k for k, t in enumerate(ptimes) if t >= rule["start"] - 1), len(ptimes))
            hi = next((k for k, t in enumerate(ptimes) if t > rule["end"] + 1), len(ptimes))
            for i in find_seq(ptoks, rule["o"], lo, hi):
                add_site(i, rule, "strict")
        for rule in book_rules[c["book"]]:
            for i in find_seq(ptoks, rule["o"]):
                add_site(i, rule, "book")

        # name consistency over the corrected names of this book
        targets = {t for r in book_rules[c["book"]] for t in r["intro"] if len(t) >= 4}
        for tok in htoks:
            for t in targets:
                if tok == t:
                    name_counts[f"{c['book']}:{t}"]["exact"] += 1
                elif near(tok, t):
                    name_counts[f"{c['book']}:{t}"]["near"] += 1

    for s in sites.values():
        b = per_book[s["book"]]
        b[f"{s['kind']}_n"] += 1
        b[f"{s['kind']}_{s['verdict']}"] += 1
        if s["name"]:
            b[f"{s['kind']}_name_n"] += 1
            b[f"{s['kind']}_name_{s['verdict']}"] += 1
        if s["verdict"] != "fixed" and len(misses) < 400:
            misses.append(s)

    def rate(c: Counter, kind: str, name: bool = False) -> float | None:
        p = f"{kind}_name" if name else kind
        return round(c[f"{p}_fixed"] / c[f"{p}_n"], 4) if c[f"{p}_n"] else None

    total = Counter()
    for b in per_book.values():
        total.update(b)
    cons = {}
    for k, c in name_counts.items():
        n = c["exact"] + c["near"]
        if n >= 3:
            cons[k] = {"exact": c["exact"], "near": c["near"], "consistency": round(c["exact"] / n, 4)}
    tot_exact = sum(v["exact"] for v in cons.values())
    tot_all = sum(v["exact"] + v["near"] for v in cons.values())
    return {
        "arm": arm or "production",
        "sites": {kind: {"n": total[f"{kind}_n"], "fixed": rate(total, kind),
                         "name_n": total[f"{kind}_name_n"], "name_fixed": rate(total, kind, True),
                         "verdicts": {v: total[f"{kind}_{v}"] for v in
                                      ("fixed", "same_error", "near_miss", "other", "unaligned")}}
                  for kind in ("strict", "book")},
        "per_book": {k: {"strict_n": b["strict_n"], "strict_fixed": rate(b, "strict"),
                         "book_n": b["book_n"], "book_fixed": rate(b, "book")}
                     for k, b in sorted(per_book.items())},
        "consistency": {"pooled": round(tot_exact / tot_all, 4) if tot_all else None,
                        "names": dict(sorted(cons.items()))},
        "content": content,
        "guard": guard if guard["tracks"] else None,
        "missing_clips": missing,
        "misses": misses,
    }


CRITERIA = """Gate 0 pass criteria (fixed before the run):
  P1  strict fix sites fixed >= 80% pooled, and >= 60% in every book with >= 5 strict sites
  P2  corrected-name consistency >= 90% pooled, and >= production's
  P3  no skipped passages: no run of >= 20 production words missing, word-count ratio 0.95-1.05 per track"""


def verdict(arm: dict, prod: dict) -> dict:
    s = arm["sites"]["strict"]
    books_ok = [k for k, b in arm["per_book"].items()
                if b["strict_n"] >= 5 and (b["strict_fixed"] or 0) < 0.60]
    p1 = (s["fixed"] or 0) >= 0.80 and not books_ok
    pc, pp = arm["consistency"]["pooled"] or 0, prod["consistency"]["pooled"] or 0
    p2 = pc >= 0.90 and pc >= pp
    c = arm["content"]
    p3 = c["del_runs_ge20"] == 0 and not c["ratio_out_of_band"]
    # Scoring a subset (a crashed run, a misspelled tag) proves nothing: fail it.
    complete = not arm["missing_clips"]
    return {"P1": p1, "P1_books_below_60": books_ok, "P2": p2, "P3": p3,
            "complete": complete, "pass": complete and p1 and p2 and p3}


def verdict_text(v: dict | None, missing: list[str]) -> str:
    if v is None:
        return "-"
    if v["pass"]:
        return "PASS"
    failed = [k for k in ("P1", "P2", "P3") if not v[k]]
    if missing:
        failed.append(f"INCOMPLETE ({len(missing)} missing)")
    return "FAIL " + " ".join(failed)


def fills_text(g: dict | None) -> str:
    if not g:
        return "-"
    return f"{g['filled_words']} ({100 * g['filled_words'] / max(1, g['words']):.2f}%, {g['fills']} spans)"


def cmd_score(args: argparse.Namespace) -> int:
    work = args.work
    spec = json.loads((work / "manifest.json").read_text(encoding="utf-8"))
    dups = duplicate_ids(spec["clips"])
    if dups:
        print(f"error: duplicate clip ids in the manifest: {', '.join(sorted(dups))}", file=sys.stderr)
        return 2
    out = work / "report"
    out.mkdir(exist_ok=True)
    prod = score_arm(work, None, spec)
    arms = [score_arm(work, a, spec) for a in args.arms.split(",") if a]
    for a in arms:
        a["verdict"] = verdict(a, prod)
        if a["missing_clips"]:
            print(f"error: {a['arm']}: no result for {len(a['missing_clips'])} of "
                  f"{len(spec['clips'])} clips: {', '.join(a['missing_clips'])}", file=sys.stderr)
    (out / "gate0.json").write_text(json.dumps({"criteria": CRITERIA, "production": prod,
                                                "arms": arms}, indent=1), encoding="utf-8")

    def pct(v: float | None) -> str:
        return "-" if v is None else f"{100 * v:.1f}%"

    lines = ["# Gate 0 — weak-label fantasy check", "", "```", CRITERIA, "```", "",
             ("| Arm | Strict sites fixed | Name sites | Book-wide sites fixed | Name consistency "
              "| Longest dropped run | Words vs prod | Filled from prod | Verdict |"),
             "|---|---|---|---|---|---|---|---|---|"]
    for a in [prod, *arms]:
        s, b, c = a["sites"]["strict"], a["sites"]["book"], a["content"]
        v = a.get("verdict")
        lines.append(
            f"| {a['arm']} | {pct(s['fixed'])} of {s['n']} | {pct(s['name_fixed'])} of {s['name_n']} "
            f"| {pct(b['fixed'])} of {b['n']} | {pct(a['consistency']['pooled'])} "
            f"| {c['longest_del_run']} | {c['hyp_words'] / max(1, c['prod_words']):.3f} "
            f"| {fills_text(a.get('guard'))} | {verdict_text(v, a['missing_clips'])} |")
    if any(a.get("guard") for a in arms):
        lines += ["", ("Filled from prod: words the drop guard (guard.py) copied from production "
                       "where Nemotron's retries failed, and the spans filled. Those words are "
                       "production's by construction, so read a guarded arm's P3 next to them.")]
    if any("judge-names" in a["arm"] and "heldout" not in a["arm"] for a in arms):
        lines += ["", ("judge-names arms are biased with the very fixes the strict sites come "
                  "from: their P1 is an upper bound. Read judge-names-heldout for the estimate.")]
    for a in arms:
        lines += ["", f"## {a['arm']} by book", "",
                  "| Book | Strict fixed | Book-wide fixed | Production strict |", "|---|---|---|---|"]
        for k, b in a["per_book"].items():
            pb = prod["per_book"].get(k, {})
            lines.append(f"| {k} | {pct(b['strict_fixed'])} of {b['strict_n']} "
                         f"| {pct(b['book_fixed'])} of {b['book_n']} | {pct(pb.get('strict_fixed'))} |")
        lines += ["", "Verdicts (strict): " + json.dumps(a["sites"]["strict"]["verdicts"])]
        if a["missing_clips"]:
            lines += ["", f"Missing results ({len(a['missing_clips'])} of {len(spec['clips'])} "
                          "clips, scored without them): " + ", ".join(a["missing_clips"])]
        g = a.get("guard")
        if g:
            lines += ["", (f"Drop guard: {g['flags']} flags, {g['clips']} retry clips, {g['retry_ok']} "
                           f"fixed by a retry ({g['tries']} tries), {g['fills']} fills "
                           f"({g['filled_words']} words), {g['unresolved']} unresolved, "
                           f"{g['unverified']} unverified inserts. Filled tracks: "
                           + (", ".join(f"{cid} ({n})" for cid, n in g["filled_at"]) or "none"))]
        if a["content"]["coarse_gaps"]:
            lines += ["", "Coarse alignment gaps (paired by position, approximate): "
                      + ", ".join(f"{cid} ({n})" for cid, n in a["content"]["coarse_gaps"])]
    (out / "gate0.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    print("\n".join(lines))
    return 0


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    f = sub.add_parser("fetch")
    f.add_argument("--tracks", type=Path, required=True)
    f.add_argument("--books", type=Path, default=HERE / "gate0_books.toml")
    f.add_argument("--work", type=Path, required=True)
    f.add_argument("--psql", required=True)
    p = sub.add_parser("prepare")
    p.add_argument("--work", type=Path, required=True)
    p.add_argument("--books-mount", type=Path, required=True)
    n = sub.add_parser("names", help="judge-names lexicons from applied name fixes")
    n.add_argument("--tracks", type=Path, required=True)
    n.add_argument("--work", type=Path, required=True)
    n.add_argument("--psql", required=True)
    s = sub.add_parser("score")
    s.add_argument("--work", type=Path, required=True)
    s.add_argument("--arms", required=True, help="comma list of results/<tag> dirs")
    args = ap.parse_args(argv)
    return {"fetch": cmd_fetch, "names": cmd_names, "prepare": cmd_prepare,
            "score": cmd_score}[args.cmd](args)


if __name__ == "__main__":
    raise SystemExit(main())
