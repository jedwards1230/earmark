-- 00026_lexicon_coverage.sql — which book lexicon a transcript was made with
-- (CONTRACT §2.21 "Coverage").
--
--   * transcripts.lexicon_id — the book_lexicons row the runner biased the
--     ASR with. NULL means "transcribed without a lexicon": every existing row,
--     and every row a runner writes until it consumes lexicons. A book whose
--     transcripts do not all carry its current lexicon's id needs a redo
--     (db.LexiconCoverage). ON DELETE SET NULL, though book_lexicons refuses
--     DELETE today (so no index on lexicon_id alone is needed for the FK).
--     The coverage read's index is 00027's, built in its own migration so
--     this one never scans transcripts under its lock.
--   * transcript_archive.lexicon_id — a requeue archives every transcripts
--     column (§1.4), this one too. No foreign key: the archive is history.
--
-- Locks. The ADD COLUMNs take ACCESS EXCLUSIVE on their tables and the foreign
-- key SHARE ROW EXCLUSIVE on book_lexicons, all taken up front under a 5s lock
-- timeout in the order their writers take them (a requeue locks transcripts,
-- then writes transcript_archive; a lexicon generation writes book_lexicons).
-- Both ADD COLUMNs are catalogue-only (nullable, no default), and Postgres
-- does not scan transcripts to validate a foreign key on a column it has just
-- added: measured 0.5 ms on a 200,000-row, 142 MB transcripts table. The
-- locks are held for milliseconds.

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcripts, transcript_archive IN ACCESS EXCLUSIVE MODE;
LOCK TABLE book_lexicons IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE transcripts
    ADD COLUMN lexicon_id BIGINT
        CONSTRAINT transcripts_lexicon_id_fkey REFERENCES book_lexicons (id) ON DELETE SET NULL;

ALTER TABLE transcript_archive ADD COLUMN lexicon_id BIGINT;

-- +goose Down
-- The lexicon ids on transcripts and in the archive are records nothing else
-- keeps. Down therefore REFUSES while any is set, unless the session sets
-- earmark.allow_data_loss = 'on' (14's guard).
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcripts, transcript_archive IN ACCESS EXCLUSIVE MODE;
LOCK TABLE book_lexicons IN SHARE ROW EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF (EXISTS (SELECT 1 FROM transcripts WHERE lexicon_id IS NOT NULL)
        OR EXISTS (SELECT 1 FROM transcript_archive WHERE lexicon_id IS NOT NULL))
       AND COALESCE(current_setting('earmark.allow_data_loss', true), '') <> 'on' THEN
        RAISE EXCEPTION 'refusing to roll back migration 26: % transcript(s) and % archived transcript(s) name a lexicon',
            (SELECT count(*) FROM transcripts WHERE lexicon_id IS NOT NULL),
            (SELECT count(*) FROM transcript_archive WHERE lexicon_id IS NOT NULL)
            USING HINT = 'back the rows up, then set earmark.allow_data_loss = ''on'' for the session running the rollback';
    END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE transcript_archive DROP COLUMN lexicon_id;
ALTER TABLE transcripts DROP COLUMN lexicon_id;
