-- 00024_drop_runner_arbiter_yield.sql — drop runner_control.arbiter_yield and
-- arbiter_yield_at (added by 00018).
--
-- gpu-arbiter 0.14 retired the gate's `yield` hook, so nothing writes
-- arbiter_yield any more: the server's resume route is a no-op, the runner no
-- longer reads the column, and the status read model no longer reports it.
-- runner_control.phase stays (written by `earmark batch` and operators).
--
-- Locks. DROP COLUMN only marks the column dropped (no rewrite), but takes
-- ACCESS EXCLUSIVE on the one-row runner_control briefly; the runner's claim
-- holds that row FOR UPDATE for milliseconds, so fail fast rather than queue
-- behind it (the next boot retries). Idempotent: IF EXISTS / IF NOT EXISTS on
-- every statement.
--
-- Down re-adds both columns exactly as 00018 Up did: arbiter_yield is false
-- on the existing row, arbiter_yield_at NULL. Values held before the Up are
-- not restored.

-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE runner_control DROP COLUMN IF EXISTS arbiter_yield_at;
ALTER TABLE runner_control DROP COLUMN IF EXISTS arbiter_yield;

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS arbiter_yield BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS arbiter_yield_at TIMESTAMPTZ;
