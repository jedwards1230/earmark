"""Unit tests for the quality bench's driver (run.py): no database, no network.

    python -m pytest bench/quality/test_quality.py -v
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import run


def test_rank_metrics():
    assert run.rank_metrics([]) == {"n": 0}
    m = run.rank_metrics([1, 2, 0, 6])
    assert m == {"n": 4, "hit1": 0.25, "hit5": 0.5, "mrr": round((1 + 0.5 + 1 / 6) / 4, 4)}


def test_search_metrics_counts_unresolved_as_misses():
    queries = [
        {"id": "a", "type": "name", "text_query": "x"},
        {"id": "b", "type": "quote", "text_query": "y"},
        {"id": "c", "type": "paraphrase"},
    ]
    results = [{"id": "a", "mode": m, "rank": 1} for m in run.MODES]
    results += [{"id": "c", "mode": m, "rank": 2} for m in ("semantic", "semantic_book")]
    out = run.search_metrics(queries, results, unresolved={"b"})
    assert out["semantic"]["all"]["n"] == 3
    assert out["semantic"]["all"]["hit1"] == round(1 / 3, 4)
    assert out["semantic"]["quote"]["hit5"] == 0.0
    # Text modes skip queries with no text form; b still counts, as a miss.
    assert out["text"]["all"]["n"] == 2 and out["text"]["all"]["hit1"] == 0.5
    assert "paraphrase" not in out["text"]
    with pytest.raises(run.BenchError):
        run.search_metrics(queries, results[:1], unresolved=set())


THRESHOLDS = json.loads((HERE / "thresholds.json").read_text())


def _metrics(wer=0.02, names=0.9, hit1=0.5):
    return {"text": {"book": {"wer": wer, "cer": 0.01, "name_recall": names, "casing_f1": 0.9,
                              "sentence_end_f1": 0.8}},
            "search": {"semantic": {"all": {"n": 100, "hit1": hit1, "hit5": 0.7, "mrr": 0.6}}}}


def test_compare():
    base = _metrics()
    assert run.compare(_metrics(), None, THRESHOLDS) == ("no_baseline", [])
    assert run.compare(_metrics(), base, THRESHOLDS) == ("pass", [])
    # Within the thresholds, and improvements, pass.
    assert run.compare(_metrics(wer=0.0202, names=0.898, hit1=0.48), base, THRESHOLDS)[0] == "pass"
    assert run.compare(_metrics(wer=0.01, names=1.0, hit1=0.9), base, THRESHOLDS)[0] == "pass"
    verdict, regs = run.compare(_metrics(wer=0.0204, names=0.896, hit1=0.46), base, THRESHOLDS)
    assert verdict == "regression"
    assert {(r["where"], r["metric"]) for r in regs} == {
        ("text/book", "wer"), ("text/book", "name_recall"), ("search/semantic", "hit1")}
    # A metric the baseline lacks is not compared.
    cur = _metrics()
    cur["text"]["new-book"] = {"wer": 0.5}
    assert run.compare(cur, base, THRESHOLDS)[0] == "pass"


def test_committed_baseline_has_every_gated_metric():
    b = json.loads((HERE / "baseline-pd.json").read_text())["metrics"]
    for book in ("frankenstein", "dracula", "dorian-gray", "worm-ouroboros", "all"):
        for m in THRESHOLDS["text"]:
            assert isinstance(b["text"][book][m], float), (book, m)
    for mode in run.MODES:
        for m in THRESHOLDS["search"]:
            assert isinstance(b["search"][mode]["all"][m], float), (mode, m)
    # Aggregates only: nothing in the committed baseline is text from a book.
    assert set(b) == {"text", "search", "queries"}


def test_pd_queries_are_valid():
    books = json.loads((HERE / "books.json").read_text())["books"]
    qs = run.read_jsonl(HERE / "queries" / "pd.jsonl")
    assert len({q["id"] for q in qs}) == len(qs)
    for q in qs:
        assert q["book"] in books and q["type"] in run.TYPES and q["query"] and q["anchor"], q["id"]
        assert q["type"] != "paraphrase" or "text_query" not in q, q["id"]


def _source(tmp_path: Path, clip: str, words: list[tuple[str, float, float]]) -> None:
    d = tmp_path / "source" / "s"
    d.mkdir(parents=True, exist_ok=True)
    seg = {"words": [{"word": w, "start": s, "end": e} for w, s, e in words]}
    (d / f"{clip}.json").write_text(json.dumps({"segments": [seg]}))


def test_resolver_transcript_anchor(tmp_path):
    _source(tmp_path, "b-01", [("the", 0, 1), ("red", 1, 2), ("door", 2, 3), ("opened", 3, 4)])
    _source(tmp_path, "b-02", [("a", 10, 11), ("red", 11, 12), ("door", 12, 13), ("again", 13, 14)])
    tracks = [{"book": "b", "clip": "b-01", "file_path": "/b/01"}, {"book": "b", "clip": "b-02", "file_path": "/b/02"}]
    r = run.Resolver(tmp_path, "s", tracks, refs={})
    assert r.resolve({"book": "b", "anchor": "Red door, opened"}) == {
        "clip": "b-01", "file_path": "/b/01", "range": [1.0, 4.0]}
    with pytest.raises(ValueError, match="2 times"):
        r.resolve({"book": "b", "anchor": "red door"})
    with pytest.raises(ValueError, match="max"):
        r.resolve({"book": "b", "anchor": " ".join(["word"] * 13)})
    with pytest.raises(ValueError, match="no tracks"):
        r.resolve({"book": "other", "anchor": "red"})


def test_resolver_reference_anchor(tmp_path):
    ref = ["it", "was", "a", "dark", "and", "stormy", "night", "and", "the", "rain", "fell", "in", "torrents", "except", "at", "occasional", "intervals", "when", "it", "was", "checked", "by", "a", "violent", "gust", "of", "wind", "which", "swept", "up", "the", "streets"]
    # The track narrates the whole passage with one word misheard.
    hyp = [w if w != "torrents" else "torrance" for w in ref]
    _source(tmp_path, "b-01", [(w, float(i), i + 0.5) for i, w in enumerate(hyp)])
    tracks = [{"book": "b", "clip": "b-01", "file_path": "/b/01"}]
    r = run.Resolver(tmp_path, "s", tracks, refs={"b": ref})
    ans = r.resolve({"book": "b", "anchor": "the rain fell in torrents"})
    assert ans["clip"] == "b-01" and ans["range"] == [8.0, 12.5]
    with pytest.raises(ValueError, match="Gutenberg"):
        r.resolve({"book": "b", "anchor": "it was"})


def test_vendored_scorer_matches_asr_bench():
    asr = HERE.parent / "asr"
    if not asr.is_dir():
        pytest.skip("bench/asr not in this checkout yet (jedwards1230/earmark#240)")
    for f in ("textnorm.py", "align.py", "score.py"):
        assert (HERE / "asrscore" / f).read_bytes() == (asr / f).read_bytes(), f
