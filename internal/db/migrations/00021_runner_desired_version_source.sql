-- 00021_runner_desired_version_source.sql — who set the runner's desired
-- version (CONTRACT §1.4 "Following the server version").
--
-- desired_runner_version had one writer, the operator (POST
-- /api/v1/runner/update, the dashboard). RUNNER_FOLLOW_SERVER_VERSION adds a
-- second: `earmark mcp` writes its own release tag there. The two must not
-- overwrite each other blindly — an operator's explicit request (a branch
-- SHA to test, an older tag to roll back to) wins until it is cleared — so
-- the row records which writer owns the current value:
--
--   desired_runner_version_source  'operator' — an operator request
--                                  'follow'   — the server's own release tag
--                                  NULL       — no request, or one written by
--                                               a server that predates this
--                                               column (treated as operator)
--
-- updated_by is NOT the marker: the batch coordinator, gpu-arbiter and the
-- pause controls stamp it for their own writes, and gpu-arbiter's legacy
-- resume reads it, so the follow writer never touches it.
--
-- Additive and nullable: no default, no rewrite, no backfill. A runner reads
-- only desired_runner_version / runner_update_state and never sees it. ACCESS
-- EXCLUSIVE on the one-row runner_control for a moment; the runner's claim
-- holds that row FOR UPDATE for milliseconds, so fail fast (the next boot
-- retries).

-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS desired_runner_version_source TEXT
    CONSTRAINT runner_control_desired_runner_version_source_check
    CHECK (desired_runner_version_source IS NULL
           OR desired_runner_version_source IN ('operator', 'follow'));

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE runner_control DROP COLUMN IF EXISTS desired_runner_version_source;
