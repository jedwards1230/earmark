-- 00027_transcripts_lexicon_coverage_idx.sql — the index the lexicon coverage
-- read uses (CONTRACT §2.21 "Coverage", db.LexiconCoverage).
--
-- transcripts_lexicon_coverage_idx (file_path COLLATE "C", lexicon_id):
--   * the whole-library aggregate reads (file_path, lexicon_id) from it with an
--     index-only scan, never the transcript text;
--   * one book's read is a range on the raw path, file_path >= '<book_dir>/'
--     AND file_path < '<book_dir>0' ('0' is the byte after '/'), which needs
--     byte order: hence COLLATE "C" on the column, whatever the database's
--     collation (en_US orders '/' and '0' by other rules).
--
-- Locks. Its own migration so the build never runs under 00026's ACCESS
-- EXCLUSIVE: CREATE INDEX holds SHARE on transcripts, so reads (search, the
-- dashboard, the coverage read itself) carry on and only writes (the runner's
-- complete INSERT, a requeue) wait for the build — measured ~0.1 s on a
-- 200,000-row, 142 MB transcripts table. Taken up front under a 5s lock
-- timeout like every migration here.

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcripts IN SHARE MODE;
CREATE INDEX transcripts_lexicon_coverage_idx ON transcripts (file_path COLLATE "C", lexicon_id);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP INDEX transcripts_lexicon_coverage_idx;
