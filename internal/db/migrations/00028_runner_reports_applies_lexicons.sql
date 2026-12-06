-- 00028_runner_reports_applies_lexicons.sql — whether a runner applies book
-- lexicons (CONTRACT §1.12, §2.21 "Coverage").
--
--   * runner_reports.applies_lexicons — the runner's self-reported capability
--     (appliesLexicons on its heartbeat): true when it boosts with a book's
--     lexicon terms (ASR_BIASING_ENABLED on). NULL for a runner too old to
--     say, which reads as false. db.LexiconCoverage derives its gate from it:
--     a book whose transcripts predate its lexicon counts as a redo only while
--     a runner that applies lexicons reported within the last 7 days; until
--     then it is not_applied, and nothing invites a requeue that cannot help.
--
-- Locks. runner_reports holds at most 20 rows and is written only by the
-- heartbeat handler, best-effort. The ADD COLUMN is catalogue-only (nullable,
-- no default) under ACCESS EXCLUSIVE for milliseconds; a heartbeat that waits
-- on it only delays its report upsert, never the liveness stamp.

-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE runner_reports ADD COLUMN applies_lexicons BOOLEAN;

-- +goose Down
-- Every row is re-sent by the runner's next heartbeat (22's reasoning): no
-- allow_data_loss guard.
SET LOCAL lock_timeout = '5s';
ALTER TABLE runner_reports DROP COLUMN applies_lexicons;
