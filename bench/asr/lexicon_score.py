#!/usr/bin/env python3
"""How good is a generated lexicon, before any ASR runs? (stdlib only)

    python bench/asr/lexicon_score.py --manifest work/manifest.json --lexicon-dir work/lexicons

Per book, against the reference's own proper nouns (manifest `names`, weighted by
how often each occurs):
- coverage: share of the reference's name *occurrences* whose name the lexicon
  spells exactly (what boosting can fix);
- names found / reference names;
- off-book terms: lexicon words never written in the reference at all
  (distractors that boosting may insert where they were not spoken).
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from textnorm import extract_names, name_key, tokenize


def lexicon_words(path: Path) -> list[str]:
    data = json.loads(path.read_text(encoding="utf-8"))
    words: list[str] = []
    for t in data.get("terms", []):
        term = t.get("term", "") if isinstance(t, dict) else str(t)
        words.extend(name_key(tok.norm) for tok in tokenize(term))
    return words


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifest", type=Path, required=True)
    ap.add_argument("--lexicon-dir", type=Path, required=True)
    args = ap.parse_args(argv)
    man = json.loads(args.manifest.read_text(encoding="utf-8"))
    base = args.manifest.parent
    print("| book | terms | names found | name coverage (by occurrence) | off-book words |")
    print("|---|---|---|---|---|")
    for book, b in man["books"].items():
        lp = args.lexicon_dir / f"{book}.json"
        if not lp.exists():
            continue
        tokens = tokenize((base / b["ref"]).read_text(encoding="utf-8"))
        counts = extract_names(tokens)
        vocab = {name_key(t.norm) for t in tokens}
        words = set(lexicon_words(lp))
        n_terms = len(json.loads(lp.read_text(encoding="utf-8")).get("terms", []))
        found = [n for n in counts if n in words]
        cov = sum(counts[n] for n in found) / max(1, sum(counts.values()))
        off = sorted(w for w in words if w not in vocab and len(w) > 2)
        print(f"| {book} | {n_terms} | {len(found)}/{len(counts)} | {cov:.0%} | {len(off)}: {', '.join(off[:8])} |")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
