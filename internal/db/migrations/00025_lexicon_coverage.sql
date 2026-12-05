-- 00025_lexicon_coverage.sql — which lexicon a transcript was made with, what
-- the lexicon sanitiser dropped, and failed generations (CONTRACT §2.21
-- "Sanitising", "Coverage").
--
--   * transcripts.lexicon_id — the book_lexicons row the runner biased the
--     ASR with. NULL means "transcribed without a lexicon": every existing row,
--     and every row a runner writes until it consumes lexicons. A book whose
--     transcripts do not all carry its current lexicon's id needs a redo
--     (db.LexiconCoverage). ON DELETE SET NULL, though book_lexicons refuses
--     DELETE today. transcripts_lexicon_id_idx (lexicon_id, file_path) serves
--     the foreign key and lets the coverage aggregate read both columns from
--     the index, never the transcript text.
--   * transcript_archive.lexicon_id — a requeue archives every transcripts
--     column (§1.4), this one too. No foreign key: the archive is history.
--   * book_lexicons.dropped_terms / dropped_variants — how many terms, and how
--     many aliases / sounds_like entries, the sanitiser dropped from the reply
--     (lexicon step_version 2). 0 on older rows: their decoder refused a reply
--     with a bad entry rather than dropping it.
--   * pipeline_events.stage admits 'lexicon': a failed generation that would
--     have been stored appends stage lexicon / event error, the error class as
--     reason and the book in detail.book_dir. pipeline_events_lexicon_idx is a
--     partial index over those rows only, so the newest failure per book is an
--     index read whatever the size of the event log.
--
-- Locks. Every ALTER takes ACCESS EXCLUSIVE on its table. They are taken up
-- front, under a 5s lock timeout, in the order their writers take them: a
-- requeue locks transcripts, then writes transcript_archive, then events; a
-- lexicon generation writes book_lexicons. A concurrent writer only makes the
-- migration wait and time out (retried on the next boot). The ADD COLUMNs are
-- catalogue-only (nullable, or a constant default); the foreign key and the
-- re-added stage CHECK each scan their table once (transcripts: a NULL column;
-- pipeline_events: one short text column per row).

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcripts, transcript_archive, book_lexicons, pipeline_events IN ACCESS EXCLUSIVE MODE;

ALTER TABLE transcripts
    ADD COLUMN lexicon_id BIGINT
        CONSTRAINT transcripts_lexicon_id_fkey REFERENCES book_lexicons (id) ON DELETE SET NULL;
CREATE INDEX transcripts_lexicon_id_idx ON transcripts (lexicon_id, file_path);

ALTER TABLE transcript_archive ADD COLUMN lexicon_id BIGINT;

ALTER TABLE book_lexicons
    ADD COLUMN dropped_terms INTEGER NOT NULL DEFAULT 0
        CONSTRAINT book_lexicons_dropped_terms_valid CHECK (dropped_terms >= 0),
    ADD COLUMN dropped_variants INTEGER NOT NULL DEFAULT 0
        CONSTRAINT book_lexicons_dropped_variants_valid CHECK (dropped_variants >= 0);

ALTER TABLE pipeline_events
    DROP CONSTRAINT pipeline_events_stage_check,
    ADD CONSTRAINT pipeline_events_stage_check CHECK (stage IN
        ('discover','enqueue','claim','transcribe','chunk','embed','eval',
         'done','fail','requeue','heartbeat','runner_availability','lexicon'));
CREATE INDEX pipeline_events_lexicon_idx ON pipeline_events ((detail ->> 'book_dir'), id DESC)
    WHERE stage = 'lexicon';

-- +goose Down
-- The lexicon ids on transcripts and in the archive, the dropped counts and
-- the lexicon failure events are records nothing else keeps, and the narrowed
-- stage CHECK cannot hold while a 'lexicon' event exists. Down therefore
-- REFUSES while any of them is set, unless the session sets
-- earmark.allow_data_loss = 'on' (14's guard); then it deletes the events.
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcripts, transcript_archive, book_lexicons, pipeline_events IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF (EXISTS (SELECT 1 FROM transcripts WHERE lexicon_id IS NOT NULL)
        OR EXISTS (SELECT 1 FROM transcript_archive WHERE lexicon_id IS NOT NULL)
        OR EXISTS (SELECT 1 FROM book_lexicons WHERE dropped_terms > 0 OR dropped_variants > 0)
        OR EXISTS (SELECT 1 FROM pipeline_events WHERE stage = 'lexicon'))
       AND COALESCE(current_setting('earmark.allow_data_loss', true), '') <> 'on' THEN
        RAISE EXCEPTION 'refusing to roll back migration 25: % transcript(s) and % archived transcript(s) name a lexicon; % lexicon(s) record dropped entries; % lexicon failure event(s)',
            (SELECT count(*) FROM transcripts WHERE lexicon_id IS NOT NULL),
            (SELECT count(*) FROM transcript_archive WHERE lexicon_id IS NOT NULL),
            (SELECT count(*) FROM book_lexicons WHERE dropped_terms > 0 OR dropped_variants > 0),
            (SELECT count(*) FROM pipeline_events WHERE stage = 'lexicon')
            USING HINT = 'back the rows up, then set earmark.allow_data_loss = ''on'' for the session running the rollback';
    END IF;
END $$;
-- +goose StatementEnd

DROP INDEX pipeline_events_lexicon_idx;
DELETE FROM pipeline_events WHERE stage = 'lexicon';
ALTER TABLE pipeline_events
    DROP CONSTRAINT pipeline_events_stage_check,
    ADD CONSTRAINT pipeline_events_stage_check CHECK (stage IN
        ('discover','enqueue','claim','transcribe','chunk','embed','eval',
         'done','fail','requeue','heartbeat','runner_availability'));

ALTER TABLE book_lexicons DROP COLUMN dropped_terms, DROP COLUMN dropped_variants;
ALTER TABLE transcript_archive DROP COLUMN lexicon_id;
DROP INDEX transcripts_lexicon_id_idx;
ALTER TABLE transcripts DROP COLUMN lexicon_id;
