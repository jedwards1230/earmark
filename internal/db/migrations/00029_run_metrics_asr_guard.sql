-- 00029_run_metrics_asr_guard.sql — the Nemotron drop guard's per-job outcome
-- (CONTRACT §1.5, §2.22).
--
--   * run_metrics.asr_guard — the JSON object a runner with ASR_NEMOTRON_ENABLED
--     sends as metrics.asrGuard: outcome nemotron (the guard's flags, retries,
--     fills and residual) or fallback (no_lexicon / error). NULL for every
--     existing row and for every runner without the flag. A requeue archives
--     the whole run_metrics row (to_jsonb), this column with it.
--
-- Locks. The ADD COLUMN is catalogue-only (nullable, no default) and the CHECK
-- is added NOT VALID, so nothing scans run_metrics under its ACCESS EXCLUSIVE
-- lock, held for milliseconds under a 5s lock timeout. Every existing value is
-- NULL, which the CHECK accepts; new and updated rows are checked.

-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE run_metrics ADD COLUMN asr_guard JSONB;
ALTER TABLE run_metrics
    ADD CONSTRAINT run_metrics_asr_guard_object
        CHECK (asr_guard IS NULL OR jsonb_typeof(asr_guard) = 'object') NOT VALID;

-- +goose Down
-- The guard outcomes are records nothing else keeps. Down therefore REFUSES
-- while any row has one, unless the session sets
-- earmark.allow_data_loss = 'on' (14's guard).
SET LOCAL lock_timeout = '5s';
LOCK TABLE run_metrics IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM run_metrics WHERE asr_guard IS NOT NULL)
       AND COALESCE(current_setting('earmark.allow_data_loss', true), '') <> 'on' THEN
        RAISE EXCEPTION 'refusing to roll back migration 29: % run_metrics row(s) carry a drop guard outcome',
            (SELECT count(*) FROM run_metrics WHERE asr_guard IS NOT NULL)
            USING HINT = 'back the rows up, then set earmark.allow_data_loss = ''on'' for the session running the rollback';
    END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE run_metrics DROP COLUMN asr_guard;
