-- 00023_pilot_texts.sql — retire pilot_transcripts; keep only what decide
-- still reads (CONTRACT §1.11 "Second-ASR pilot (retired)").
--
-- The second-ASR pilot (17) is finished. Its 547 MB table — 415 MB of it word
-- segments that only `earmark asr-pilot vote` / `report` read, both removed
-- with this migration — is replaced by what the decide step still reads:
--
--   * pilot_texts — one row per pilot_transcripts row, same id: file_path,
--     production_transcript_id (still ON DELETE CASCADE: a requeue deletes the
--     production transcript, and pilot text measured against text that no
--     longer exists goes with it), model_id, model_revision, scope (same
--     CHECK), raw_text and created_at. Ids, text and timestamps are copied
--     verbatim, so the spelling pass's read (db.StreamPilotText: the newest
--     full-scope row per track and model, ordered by id) returns exactly what
--     it returned from pilot_transcripts. Segments, backend, timing and VRAM
--     columns are dropped; the full table is in the nas-1 dump below.
--   * finding_asr_votes.model_revision — the revision of the pilot row the vote
--     was cast against, so the audio-vote rung reads (model_id,
--     model_revision) from the vote itself. model_id is re-set from the pilot
--     row in the same UPDATE, so the pair is exactly what the rung's join
--     resolved. pilot_transcript_id keeps its values; its foreign key moves
--     from pilot_transcripts to pilot_texts (same ids, same ON DELETE CASCADE),
--     so a requeue still deletes a track's votes with its pilot text. The
--     unique (finding_id, pilot_transcript_id) and both indexes stay.
--   * pilot_transcripts is dropped, which returns its files to the volume
--     immediately (no VACUUM needed).
--
-- Backup. pilot_transcripts as of 2026-12-01 (8,190 rows) is on nas-1:
-- /mnt/tank-hdd/backups/earmark/pilot_transcripts-20261201.dump (pg_dump -Fc,
-- sha256 4fef137b3498d247dd3831f2ba4f14cad73248f902c724d54161cb57364facb5).
-- Restore it after a Down with `pg_restore --data-only -t pilot_transcripts`.
--
-- Locks. Dropping a table that has a foreign key removes the referenced
-- table's RI triggers, which takes ACCESS EXCLUSIVE on it: DROP TABLE
-- pilot_transcripts locks transcripts that way, and dropping the votes'
-- foreign key locks pilot_transcripts. So the migration takes ACCESS EXCLUSIVE
-- on transcripts, pilot_transcripts and finding_asr_votes up front, in that
-- order, under a 5s lock timeout. A requeue row-locks its transcripts first
-- (ROW SHARE), then writes transcript_findings, then deletes the transcripts,
-- cascading to the pilot rows and votes. With transcripts locked first, a
-- requeue under way only makes the migration wait at its first lock (and
-- time out, to be retried on the next boot) — it never holds a lock the
-- requeue needs while waiting for one the requeue holds, as taking
-- transcripts last would. transcript_findings is not touched. Readers of
-- transcripts wait for the copy (about 100 MB of text) and the vote UPDATE.

-- +goose Up
SET LOCAL lock_timeout = '5s';
LOCK TABLE transcripts, pilot_transcripts, finding_asr_votes IN ACCESS EXCLUSIVE MODE;

CREATE TABLE pilot_texts (
    id                       BIGINT      PRIMARY KEY,
    file_path                TEXT        NOT NULL,
    production_transcript_id UUID        NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE,
    model_id                 TEXT        NOT NULL,
    model_revision           TEXT        NOT NULL,
    scope                    TEXT        NOT NULL DEFAULT 'full'
                             CONSTRAINT pilot_texts_scope_valid CHECK (scope IN ('full', 'findings')),
    raw_text                 TEXT        NOT NULL,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pilot_texts_track_model_unique UNIQUE (file_path, model_id, model_revision, scope)
);
CREATE INDEX pilot_texts_production_idx ON pilot_texts (production_transcript_id);

INSERT INTO pilot_texts (id, file_path, production_transcript_id, model_id, model_revision, scope, raw_text, created_at)
SELECT id, file_path, production_transcript_id, model_id, model_revision, scope, raw_text, created_at
  FROM pilot_transcripts;

ALTER TABLE finding_asr_votes ADD COLUMN model_revision TEXT;
UPDATE finding_asr_votes v
   SET model_id = p.model_id, model_revision = p.model_revision
  FROM pilot_transcripts p
 WHERE p.id = v.pilot_transcript_id;
ALTER TABLE finding_asr_votes ALTER COLUMN model_revision SET NOT NULL;
ALTER TABLE finding_asr_votes DROP CONSTRAINT finding_asr_votes_pilot_transcript_id_fkey;
ALTER TABLE finding_asr_votes ADD CONSTRAINT finding_asr_votes_pilot_text_fkey
    FOREIGN KEY (pilot_transcript_id) REFERENCES pilot_texts (id) ON DELETE CASCADE;

DROP TABLE pilot_transcripts;

-- +goose Down
-- Recreates pilot_transcripts EMPTY, exactly as 17 created it; its data
-- comes back only from the nas-1 dump (header). pilot_texts and the votes'
-- model_revision have no place in 17's schema, and 17's foreign key cannot
-- hold for a vote whose pilot row is gone, so the votes cannot stay either.
-- Down therefore REFUSES while pilot_texts or finding_asr_votes has rows,
-- unless the session sets earmark.allow_data_loss = 'on' (14's guard); then it
-- deletes the votes too. Back both tables up first.
SET LOCAL lock_timeout = '5s';
-- transcripts first, as in Up (DROP TABLE pilot_texts removes its RI
-- triggers); all locked before the count, so no row can land between the
-- check and the DROP.
LOCK TABLE transcripts, pilot_texts, finding_asr_votes IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF (EXISTS (SELECT 1 FROM pilot_texts) OR EXISTS (SELECT 1 FROM finding_asr_votes))
       AND COALESCE(current_setting('earmark.allow_data_loss', true), '') <> 'on' THEN
        RAISE EXCEPTION 'refusing to roll back migration 23: pilot_texts has % row(s), finding_asr_votes % row(s)',
            (SELECT count(*) FROM pilot_texts), (SELECT count(*) FROM finding_asr_votes)
            USING HINT = 'back both tables up, then set earmark.allow_data_loss = ''on'' for the session running the rollback';
    END IF;
END $$;
-- +goose StatementEnd

DELETE FROM finding_asr_votes;

CREATE TABLE pilot_transcripts (
    id                       BIGSERIAL   PRIMARY KEY,
    file_path                TEXT        NOT NULL,
    production_transcript_id UUID        NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE,
    backend                  TEXT        NOT NULL,
    model_id                 TEXT        NOT NULL,
    model_revision           TEXT        NOT NULL,
    scope                    TEXT        NOT NULL DEFAULT 'full'
                             CONSTRAINT pilot_transcripts_scope_valid CHECK (scope IN ('full', 'findings')),
    window_sec               DOUBLE PRECISION,
    has_word_times           BOOLEAN     NOT NULL,
    segments                 JSONB       NOT NULL
                             CONSTRAINT pilot_transcripts_segments_array CHECK (jsonb_typeof(segments) = 'array'),
    raw_text                 TEXT        NOT NULL,
    audio_sec                DOUBLE PRECISION,
    wall_sec                 DOUBLE PRECISION,
    rtfx                     DOUBLE PRECISION,
    peak_vram_mib            INTEGER,
    peak_reserved_mib        INTEGER,
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT pilot_transcripts_track_model_unique UNIQUE (file_path, model_id, model_revision, scope)
);
CREATE INDEX pilot_transcripts_production_idx ON pilot_transcripts (production_transcript_id);
CREATE INDEX pilot_transcripts_model_idx ON pilot_transcripts (model_id, model_revision);

ALTER TABLE finding_asr_votes DROP CONSTRAINT finding_asr_votes_pilot_text_fkey;
ALTER TABLE finding_asr_votes ADD CONSTRAINT finding_asr_votes_pilot_transcript_id_fkey
    FOREIGN KEY (pilot_transcript_id) REFERENCES pilot_transcripts (id) ON DELETE CASCADE;
ALTER TABLE finding_asr_votes DROP COLUMN model_revision;

DROP TABLE pilot_texts;
