-- 00022_runner_reports.sql — the ASR runner's self-report (CONTRACT §1.12).
--
-- A runner in HTTP mode carries a self-report on its liveness heartbeat
-- (POST /api/v1/asr/heartbeat): host, pid, start time, the GPU it sees, its
-- latest failure and its last WARNING-and-above log lines. The server keeps
-- the latest copy per runner identity here and serves it read-only
-- (GET /api/v1/status runnerReports[], GET /api/v1/runner/report), so checking
-- the GPU host needs no remote shell. A runner in DB mode writes nothing here.
--
-- Written only by the heartbeat handler, best-effort and after the liveness
-- stamp (a failed upsert never fails the heartbeat); the same transaction
-- trims the table to the 20 most recently reported runners. The JSON columns
-- hold the server's own re-serialization of the capped, validated report.
--
-- Locks. A new table only: no ALTER, no foreign key, nothing backfilled, so no
-- existing table is locked. lock_timeout is set by convention. There is no
-- version 20 (goose allows gaps, as with 16); goose applies versions strictly
-- in order, so the merge order is jedwards1230/earmark#242 -> #243 (21) ->
-- #244 (this, 22) -> #245 (23).

-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE runner_reports (
    runner      TEXT        PRIMARY KEY CHECK (char_length(runner) BETWEEN 1 AND 200),
    version     TEXT,
    host        TEXT,
    pid         BIGINT,
    started_at  TIMESTAMPTZ,
    gpu         JSONB CHECK (gpu IS NULL OR jsonb_typeof(gpu) = 'object'),
    last_error  JSONB CHECK (last_error IS NULL OR jsonb_typeof(last_error) = 'object'),
    log_tail    JSONB       NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(log_tail) = 'array'),
    reported_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX runner_reports_reported_at_idx ON runner_reports (reported_at DESC);

-- +goose Down
-- Every row is re-sent by the runner's next heartbeat, so dropping it loses
-- nothing the next poll cycle does not restore: no allow_data_loss guard.
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS runner_reports;
