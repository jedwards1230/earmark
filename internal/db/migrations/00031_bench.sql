-- 00031_bench.sql — the quality bench's private query sets and its run history
-- (bench/quality, docs/QUALITY_BENCH.md).
--
-- The quality bench measures earmark's final transcript text and its search on
-- fixed query sets. The public-domain set ships in the repository
-- (bench/quality/queries/pd.jsonl). The in-copyright set quotes the books it is
-- about, so it is kept out of the (public) repository and lives here instead:
--
--   * bench_queries — one row per query, keyed by (query_set, id). book is a
--     short label for reports; book_dir is the book's directory (the
--     transcripts.file_path prefix) the answer is in. type is name, quote or
--     paraphrase; text_query is the form text search is run with (NULL: the
--     query is only searched semantically). anchor is a short verbatim
--     fragment of the book's transcript that pins the answer passage.
--     Written only by `bench/quality load-queries` (an upsert per set), read
--     by the bench.
--   * bench_runs — one row per scored run of one set (phase 2 of the bench
--     writes them from a scheduled job; `bench/quality record-run` by hand).
--     metrics is the run's aggregate scores as the bench reports them (no
--     text from any book), verdict its comparison with the set's baseline,
--     regressions the metrics that crossed a threshold. A run marked baseline
--     is the set's accepted reference; the newest such row is the one runs
--     are compared with. Rows are never updated: a new baseline is a new run.
--
-- Locks. New tables only: no ALTER, no foreign key, nothing backfilled, so no
-- existing table is locked. lock_timeout is set by convention.

-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE bench_queries (
    query_set  TEXT        NOT NULL
               CONSTRAINT bench_queries_query_set_valid CHECK (query_set ~ '^[a-z][a-z0-9_-]{0,31}$'),
    id         TEXT        NOT NULL
               CONSTRAINT bench_queries_id_valid CHECK (char_length(id) BETWEEN 1 AND 128),
    book       TEXT        NOT NULL
               CONSTRAINT bench_queries_book_valid CHECK (char_length(book) BETWEEN 1 AND 128),
    book_dir   TEXT        NOT NULL
               CONSTRAINT bench_queries_book_dir_valid CHECK (book_dir <> ''),
    type       TEXT        NOT NULL
               CONSTRAINT bench_queries_type_valid CHECK (type IN ('name', 'quote', 'paraphrase')),
    query      TEXT        NOT NULL
               CONSTRAINT bench_queries_query_valid CHECK (char_length(query) BETWEEN 1 AND 1000),
    text_query TEXT
               CONSTRAINT bench_queries_text_query_valid CHECK (char_length(text_query) BETWEEN 1 AND 1000),
    anchor     TEXT        NOT NULL
               CONSTRAINT bench_queries_anchor_valid CHECK (char_length(anchor) BETWEEN 1 AND 500),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (query_set, id)
);

CREATE TABLE bench_runs (
    id           BIGSERIAL   PRIMARY KEY,
    query_set    TEXT        NOT NULL
                 CONSTRAINT bench_runs_query_set_valid CHECK (query_set ~ '^[a-z][a-z0-9_-]{0,31}$'),
    started_at   TIMESTAMPTZ NOT NULL,
    finished_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    code_version TEXT        NOT NULL
                 CONSTRAINT bench_runs_code_version_valid CHECK (char_length(code_version) BETWEEN 1 AND 128),
    verdict      TEXT        NOT NULL
                 CONSTRAINT bench_runs_verdict_valid CHECK (verdict IN ('pass', 'regression', 'no_baseline')),
    baseline     BOOLEAN     NOT NULL DEFAULT false,
    metrics      JSONB       NOT NULL
                 CONSTRAINT bench_runs_metrics_object CHECK (jsonb_typeof(metrics) = 'object'),
    regressions  JSONB       NOT NULL DEFAULT '[]'
                 CONSTRAINT bench_runs_regressions_array CHECK (jsonb_typeof(regressions) = 'array'),
    note         TEXT
                 CONSTRAINT bench_runs_note_valid CHECK (char_length(note) BETWEEN 1 AND 1000)
);
CREATE INDEX bench_runs_query_set_idx ON bench_runs (query_set, id DESC);
CREATE INDEX bench_runs_baseline_idx ON bench_runs (query_set, id DESC) WHERE baseline;

-- +goose Down
-- The in-copyright queries exist only here (by design, not in the repository),
-- so dropping them loses them: Down REFUSES while either table has a row,
-- unless the session sets earmark.allow_data_loss = 'on' (14's guard). Export
-- the set first.
SET LOCAL lock_timeout = '5s';
-- +goose StatementBegin
DO $$
BEGIN
    IF coalesce(current_setting('earmark.allow_data_loss', true), '') <> 'on'
       AND (EXISTS (SELECT 1 FROM bench_queries) OR EXISTS (SELECT 1 FROM bench_runs)) THEN
        RAISE EXCEPTION 'bench_queries / bench_runs hold rows; set earmark.allow_data_loss = on to drop them';
    END IF;
END $$;
-- +goose StatementEnd
DROP TABLE IF EXISTS bench_runs;
DROP TABLE IF EXISTS bench_queries;
