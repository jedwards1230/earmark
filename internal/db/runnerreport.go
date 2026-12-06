package db

// The ASR runner's self-report (CONTRACT §1.12, migration 22): the latest
// report per runner identity, carried on the HTTP liveness heartbeat and read
// back by GET /api/v1/status and GET /api/v1/runner/report. The caller
// (internal/mcp) validates, caps and re-serializes the report; this layer only
// stores and reads it.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// RunnerReportsKeep is how many runner_reports rows survive each upsert: the
// most recently reported ones. Trimmed by count, never by age, so the last
// report of a runner that died stays readable.
const RunnerReportsKeep = 20

// ErrRunnerReportNotFound: no runner_reports row matches.
var ErrRunnerReportNotFound = errors.New("runner report not found")

// RunnerReportWrite is one report to upsert. The JSON fields are already
// serialized: GPU and LastError a JSON object or nil (SQL NULL), LogTail a
// JSON array (nil → '[]').
type RunnerReportWrite struct {
	Runner    string
	Version   *string
	Host      *string
	PID       *int64
	StartedAt *time.Time
	GPU       []byte
	LastError []byte
	LogTail   []byte
	// AppliesLexicons is the runner's appliesLexicons capability (migration
	// 28): nil when it did not say (an older runner).
	AppliesLexicons *bool
}

// RunnerReport is one stored report. LogTail is set only by RunnerReport (the
// summaries leave it nil and carry LogTailCount).
type RunnerReport struct {
	Runner       string
	Version      *string
	Host         *string
	PID          *int64
	StartedAt    *time.Time
	GPU          []byte
	LastError    []byte
	LogTail      []byte
	LogTailCount int
	// AppliesLexicons: see RunnerReportWrite.
	AppliesLexicons *bool
	ReportedAt      time.Time
	AgeSeconds      float64
}

// UpsertRunnerReport replaces the runner's row (reported_at = now()) and, in
// the same transaction, keeps only the RunnerReportsKeep most recently
// reported rows.
func (db *DB) UpsertRunnerReport(ctx context.Context, r RunnerReportWrite) error {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("runner report: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful commit

	if _, err := tx.Exec(ctx, `
		INSERT INTO runner_reports
		    (runner, version, host, pid, started_at, gpu, last_error, log_tail, applies_lexicons, reported_at)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, COALESCE($8::jsonb, '[]'::jsonb), $9, now())
		ON CONFLICT (runner) DO UPDATE SET
		    version     = EXCLUDED.version,
		    host        = EXCLUDED.host,
		    pid         = EXCLUDED.pid,
		    started_at  = EXCLUDED.started_at,
		    gpu         = EXCLUDED.gpu,
		    last_error  = EXCLUDED.last_error,
		    log_tail    = EXCLUDED.log_tail,
		    applies_lexicons = EXCLUDED.applies_lexicons,
		    reported_at = EXCLUDED.reported_at`,
		r.Runner, r.Version, r.Host, r.PID, r.StartedAt, r.GPU, r.LastError, r.LogTail, r.AppliesLexicons); err != nil {
		return fmt.Errorf("runner report: upsert: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM runner_reports
		 WHERE runner NOT IN (SELECT runner FROM runner_reports
		                       ORDER BY reported_at DESC, runner LIMIT $1)`, RunnerReportsKeep); err != nil {
		return fmt.Errorf("runner report: trim: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("runner report: commit: %w", err)
	}
	return nil
}

// RunnerReports lists up to limit report summaries, newest first, without the
// log lines (LogTailCount instead).
func (db *DB) RunnerReports(ctx context.Context, limit int) ([]RunnerReport, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT runner, version, host, pid, started_at, gpu, last_error,
		       jsonb_array_length(log_tail), applies_lexicons, reported_at,
		       EXTRACT(EPOCH FROM (now() - reported_at))::float8
		  FROM runner_reports
		 ORDER BY reported_at DESC, runner
		 LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list runner reports: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (RunnerReport, error) {
		var r RunnerReport
		err := row.Scan(&r.Runner, &r.Version, &r.Host, &r.PID, &r.StartedAt, &r.GPU, &r.LastError,
			&r.LogTailCount, &r.AppliesLexicons, &r.ReportedAt, &r.AgeSeconds)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("list runner reports: %w", err)
	}
	return out, nil
}

// RunnerReport reads one full report, log tail included: the named runner's,
// or with runner "" the most recently reported one. ErrRunnerReportNotFound
// when there is none.
func (db *DB) RunnerReport(ctx context.Context, runner string) (RunnerReport, error) {
	var r RunnerReport
	err := db.pool.QueryRow(ctx, `
		SELECT runner, version, host, pid, started_at, gpu, last_error, log_tail,
		       jsonb_array_length(log_tail), applies_lexicons, reported_at,
		       EXTRACT(EPOCH FROM (now() - reported_at))::float8
		  FROM runner_reports
		 WHERE $1 = '' OR runner = $1
		 ORDER BY reported_at DESC, runner
		 LIMIT 1`, runner).Scan(&r.Runner, &r.Version, &r.Host, &r.PID, &r.StartedAt, &r.GPU,
		&r.LastError, &r.LogTail, &r.LogTailCount, &r.AppliesLexicons, &r.ReportedAt, &r.AgeSeconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return RunnerReport{}, ErrRunnerReportNotFound
	}
	if err != nil {
		return RunnerReport{}, fmt.Errorf("read runner report: %w", err)
	}
	return r, nil
}
