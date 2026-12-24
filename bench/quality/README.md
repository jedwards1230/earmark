# bench/quality — final text and search, against a baseline

A regression check for what a listener and an MCP client actually get: the
**final** transcript text (after the correction overlay is replayed) and
**search** over it. It runs this checkout's own code against a snapshot of real
transcripts and exits non-zero when a metric moves past its threshold.
[`docs/QUALITY_BENCH.md`](../../docs/QUALITY_BENCH.md) has the baseline, the
thresholds and why they are what they are.

It is a dev tool: it is not in the image, and it never writes to the source
database (its connection is read-only). The only database writes are
`load-queries` and `record-run`, both dry runs unless `--yes`.

## What it measures

| Set | Queries | Books | Text scored | Baseline |
|---|---|---|---|---|
| `pd` | [`queries/pd.jsonl`](queries/pd.jsonl) (in git) | the four public-domain books in [`books.json`](books.json) | yes, against Project Gutenberg | [`baseline-pd.json`](baseline-pd.json) (in git) |
| `ic`, any other name | `bench_queries` rows of that set (migration 31) | the books the queries name | no (no public reference text) | newest `bench_runs` row with `baseline` |

- **Text** (pd only): WER, CER, name recall, casing F1 and sentence-end F1 of
  the final text, per book and over all books, scored by the ASR bench's scorer
  ([`asrscore/`](asrscore/README.md)). The raw text is scored too, for context.
- **Search**: each query runs through the four shapes the MCP tools use —
  `semantic` (`db.Search`), `semantic_book` (`db.SearchInBook`), `text`
  (`db.TextSearch`) and `text_book` (`db.TextSearchInBook`) — at the MCP
  defaults (limit 10, threshold 0.3). A hit is a result on the answer's track
  that overlaps the answer's time range. Reported as hit@1, hit@5 and MRR@10,
  per mode and per query type (`name`, `quote`, `paraphrase`). Only queries
  with a `text_query` run through the text modes.

Each set is its own corpus: the pd run indexes only the pd books, the ic run
only the ic books, so the two sets' numbers never shift each other.

## How it tests the current code

`bench/quality` is a `package main` inside the earmark module. It calls the
worker's chunker (`worker.PristineChunks`) and correction replay
(`worker.ReplayCorrections`), the overlay read (`db.ReadCorrectionOverlay`), the
migrations (`db.New` on the scratch database) and the four search methods
directly. Nothing is copied, so a change to any of them is what the next run
measures. `run.py` rebuilds the Go half from the checkout on every run.

## Setup

- Go (the module's version) and Python 3.11+ (stdlib only; `pytest` for the tests).
- A scratch Postgres with pgvector, which the bench owns (it drops and creates
  `earmark_quality_<set>` databases in it):

  ```bash
  docker run -d --name earmark-quality-pg -e POSTGRES_PASSWORD=bench \
    -p 55432:5432 pgvector/pgvector:pg16
  ```

- Network access to Project Gutenberg (the pd texts are fetched once into the
  work dir) and to an OpenAI-compatible embeddings endpoint serving the model
  earmark indexes with.

| Variable | Used by | What |
|---|---|---|
| `EARMARK_BENCH_SOURCE_URL` | export | earmark's database, opened read-only (every statement times out after 60 s) |
| `EARMARK_BENCH_QUERIES_URL` | export | optional: read `bench_queries` / `bench_runs` from another database (e.g. a local one, before migration 31 is deployed) |
| `EARMARK_BENCH_PG_URL` | search | the scratch Postgres, as a superuser (`postgres://postgres:bench@127.0.0.1:55432/postgres?sslmode=disable`) |
| `EMBEDDINGS_BASE_URL` | search | the embeddings endpoint (`--embeddings-url` overrides) |
| `EMBEDDINGS_MODEL` | search | default `nomic-embed-text` |
| `LITELLM_API_KEY` | search | the endpoint's key |
| `DATABASE_URL` | load-queries | the database to load a query set into |
| `EARMARK_BENCH_RESULTS_URL` | record-run | the database whose `bench_runs` to append to |

## Run

```bash
python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench            # pd and ic
python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench --sets pd  # pd only
python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench --skip-export
```

`--skip-export` reuses the last snapshot, which isolates a code change from new
data: run once without it, change the code, run again with it. A run takes 2–3
minutes on a warm work dir; embeddings are cached by text, so only chunks a
change touched are embedded again.

The export reads one transcript per query and stays out of minutes :15–:25
past the hour (earmark's eval backfill), waiting if it has to.

Exit status: **0** no regression, **1** a metric crossed its threshold,
**2** the run failed. A set with no queries (no `bench_queries` rows, or no
table yet) is skipped with a message, not failed.

Output in the work dir: `report-<set>.md` (the tables, baseline in brackets)
and `report-<set>.json` (what `record-run` stores).

## After an intended change

When a change is meant to move the numbers (a better model, a new search
rule), check the report, then make the new numbers the baseline:

```bash
python3 -I bench/quality/run.py --work ~/.cache/earmark-quality-bench --sets pd --skip-export --write-baseline
git add bench/quality/baseline-pd.json   # with the change, in the same PR
```

For a database set, record its run as the baseline:

```bash
EARMARK_BENCH_RESULTS_URL=… go run ./bench/quality record-run --work ~/.cache/earmark-quality-bench \
  --set ic --baseline --note "why" [--yes]
```

## Database query sets

A set's queries are JSONL, one object per line, the same shape as
`queries/pd.jsonl` plus `book_dir`:

```json
{"id": "book-q01", "book": "book", "book_dir": "/books/Author/Title", "type": "quote",
 "query": "…", "text_query": "…", "anchor": "…"}
```

`anchor` is a verbatim fragment (at most 12 words) of the book's transcript; it
must occur exactly once in the book, and it pins the answer's track and time
range. `book_dir` can come from a `--book-dirs` TSV (`<book>\t<book dir>`)
instead. Load with:

```bash
DATABASE_URL=… go run ./bench/quality load-queries --set ic --book-dirs books.tsv ic.jsonl        # dry run
DATABASE_URL=… go run ./bench/quality load-queries --set ic --book-dirs books.tsv ic.jsonl --yes  # commit
```

It upserts by `(set, id)` in one transaction and reports inserted, updated and
unchanged rows; `--replace` also deletes the set's rows missing from the file.
It connects without migrating, so the target must already be at migration 31.
Keep the file itself out of the repository: the queries quote the books.

## Files

| File | What |
|---|---|
| `run.py` | the driver: build, export, build chunks, score, resolve, search, compare, report |
| `main.go`, `export.go`, `build.go`, `search.go`, `embed.go`, `dbcmds.go`, `files.go` | the Go half (`go run ./bench/quality <export\|build\|search\|load-queries\|record-run>`) |
| `books.json` | the pd books: Gutenberg id and library directory |
| `queries/pd.jsonl` | the pd queries (104; 67 also run through text search) |
| `baseline-pd.json` | the pd baseline: aggregate numbers only |
| `thresholds.json` | how far each metric may move the wrong way |
| `asrscore/` | the ASR bench's scorer, vendored (see its README) |
| `test_quality.py` | `python -m pytest bench/quality/test_quality.py` |

Nothing from a book goes into git beyond the pd queries: transcripts, chunks,
the ic queries and every report stay in the work dir.
