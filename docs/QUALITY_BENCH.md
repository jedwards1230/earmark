# Quality bench

The quality bench (`bench/quality`, setup in its
[README](../bench/quality/README.md)) guards the two things earmark is for: the
**final transcript text**, after the correction overlay is replayed, and
**search** over that text through the MCP tools' four search shapes. It runs
this checkout's own code (the worker's chunker and replay, the migrations, the
`db` search methods) on a snapshot of real transcripts and compares the result
with a baseline. Run it before merging a change to chunking, correction replay
or recasing, search SQL, migrations that touch search, or the embeddings model.

```bash
python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench   # exit 0 pass, 1 regression, 2 failed
```

## Query sets

| Set | Lives in | Why there |
|---|---|---|
| `pd` | `bench/quality/queries/pd.jsonl`, baseline `bench/quality/baseline-pd.json` | Four public-domain books (Gutenberg 84, 345, 174, 67090): the queries and the reference text can be public |
| `ic` | `bench_queries` rows (migration 31), baseline in `bench_runs` | Books still in copyright: the queries quote them, and this repository is public |

Each set is indexed into its own scratch database, so one set's books never
compete with the other's in search. Every `pd` query is a `name`, `quote` or
`paraphrase` query; 67 of the 104 also have a `text_query` and run through text
search too. A database set with no rows (or a database without migration 31)
is skipped with a message.

## Baseline (`pd`)

Measured 2026-12-24 at `4ac29cf` (`main` at `c3ab48b` plus this bench), after the 2026-12-23 decide run
(the library on Nemotron, the recasing fix of jedwards1230/earmark#272 applied).
These are the numbers in `baseline-pd.json`.

### Final text vs Project Gutenberg

| Book | Reference words | WER | CER | Name recall | Casing F1 | Sentence-end F1 |
|---|---|---|---|---|---|---|
| dorian-gray | 79,692 | 1.44% | 0.60% | 98.9% | 95.4% | 91.9% |
| dracula | 161,867 | 1.88% | 0.77% | 97.3% | 92.3% | 83.0% |
| frankenstein | 75,170 | 0.79% | 0.32% | 99.3% | 93.2% | 84.1% |
| worm-ouroboros | 168,825 | 3.46% | 1.06% | 81.9% | 81.3% | 82.6% |
| **all** | 485,554 | **2.19%** | **0.77%** | **89.2%** | **89.4%** | **85.3%** |

52 corrections replayed, none stale; they change 49 of the 1,275 chunks.

### Search

hit@1 / hit@5 / MRR@10, at the MCP defaults (limit 10, semantic threshold 0.3).

| Mode | all | name | quote | paraphrase |
|---|---|---|---|---|
| semantic | 36% / 61% / 0.46 (n=104) | 50% / 76% / 0.60 | 36% / 52% / 0.43 | 22% / 54% / 0.35 |
| semantic_book | 38% / 64% / 0.49 (n=104) | 53% / 79% / 0.63 | 39% / 58% / 0.49 | 22% / 57% / 0.36 |
| text | 63% / 82% / 0.70 (n=67) | 26% / 65% / 0.41 | 100% / 100% / 1.00 | — |
| text_book | 63% / 82% / 0.70 (n=67) | 26% / 65% / 0.41 | 100% / 100% / 1.00 | — |

What the numbers say: semantic search finds paraphrases poorly (about one in
five at rank 1), and text search finds every exact quote but only a quarter of
the name queries at rank 1, since a name occurs in many chunks and trigram
similarity does not prefer the one the query means.

### Against the first, out-of-repo measurement (2026-12-21)

The bench began as a one-off script run against a frozen copy of the search
SQL (v0.62.1). Moving it here and onto the current code:

- **Final text**: identical, to the reported digit, on every book.
- **Semantic search**: 36 / 61 / 0.46 against 35 / 59 / 0.45 then. The old run
  indexed eight books in one corpus, the in-copyright ones included; here the
  `pd` corpus is its four books.
- **Text search**: 63 / 82 / 0.70 against 42 / 61 / 0.49. Quotes went from 58%
  to 100% at rank 1: jedwards1230/earmark#270 (migration 30) made the substring
  match ignore case and punctuation, which the frozen SQL predated.

## Thresholds

`bench/quality/thresholds.json`: how far a metric may move the wrong way from
the baseline before the run exits 1. Absolute fractions.

| Metric | Limit | Checked on |
|---|---|---|
| WER, CER | +0.03 points | each book and all books |
| Name recall | −0.3 points | each book and all books |
| Casing F1, sentence-end F1 | −0.5 points | each book and all books |
| hit@1, hit@5, MRR@10 | −3 points | each search mode, all queries |

Why these values:

- **The bench is deterministic.** Two runs on one snapshot give the same
  numbers to the last digit (fixed embeddings, cached by text; exact SQL), so a
  limit does not have to absorb noise. It only has to sit below the smallest
  change worth catching.
- **Text limits are set by a known-bad change.** With correction replay
  switched off, the run exits 1: The Worm Ouroboros's name recall falls
  0.55 points (81.9% → 81.4%) and its WER rises 0.03 points. The text limits
  sit at or under those moves. 0.03 points of WER is about 145 words of the
  485,554.
- **Search limits are about three queries.** One query of 104 is 0.96 points
  of hit@1 (1.49 points of the 67 text queries), so −3 points passes up to
  three answers lost from rank 1 in a semantic mode (two in a text mode) and
  fails at the next: one passage that swaps rank with its neighbour is not
  flagged, a pattern is. The report lists every per-type move either way.

When a change is meant to move the numbers, rewrite the baseline in the same
PR (`--write-baseline`, README "After an intended change") and say why in the
PR.

## Database sets

`bench_queries` holds a set's queries; `bench_runs` holds its scored runs, the
newest with `baseline = true` being the reference (schema:
[DATABASE_SCHEMA.md](DATABASE_SCHEMA.md) §19, CONTRACT §1.13). The bench only
reads them; `load-queries` and `record-run` write them, each a dry run unless
`--yes`:

```bash
DATABASE_URL=… go run ./bench/quality load-queries --set ic --book-dirs books.tsv ic.jsonl [--yes]
EARMARK_BENCH_RESULTS_URL=… go run ./bench/quality record-run --work ~/.cache/earmark-quality-bench --set ic --baseline [--yes]
```

A set's numbers, like its queries, stay out of the repository.
