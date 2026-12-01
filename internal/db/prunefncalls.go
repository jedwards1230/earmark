package db

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Cache-hit body prune (CONTRACT §1.9 "Pruning cache-hit bodies"). A cache-hit
// fn_calls row copies BOTH bodies — input and output — from the row it was
// served from (cached_from), so every hit stores its source's prompt and reply
// a second time. Nothing reads a hit row's bodies: the cache lookup serves only
// non-hit rows, and every aggregate and the audit endpoint read metadata only.
// `earmark prune-fn-calls` therefore overwrites a hit row's input and output
// with FnCallPrunedMarker; the row itself — its id, key, metadata and every
// foreign key pointing at it — stays. It is the one documented exception to
// "log rows are never updated".
//
// Source rows (NOT cache_hit) are NEVER touched: a NULL or marker output there
// would poison the cache slot (the lookup would miss, and ON CONFLICT DO
// NOTHING would then drop every future paid answer for the key). Nothing is
// ever deleted: four foreign keys point into fn_calls.

// FnCallPrunedMarker is the JSONB written over a pruned cache-hit row's input
// and output. Its presence is also what makes a re-run idempotent.
const FnCallPrunedMarker = `{"pruned": "cache_hit; body on cached_from row"}`

// fnCallPruneEligibleSQL is the eligibility predicate over fn_calls c, shared
// by the preview and the update so they can never disagree. $1 is the cutoff
// (created_at strictly before it), $2 the marker. A row is eligible only when:
//   - it is a successful cache hit with a cached_from (never a source row, never
//     an error row);
//   - it is older than the cutoff and not already pruned;
//   - its source row still holds the body: a successful non-hit row with an
//     output, not itself a marker;
//   - and holds THE SAME body: both of the hit's bodies are JSONB-equal to the
//     source's, so the marker's "body on cached_from row" is checked, not
//     assumed (the writers copy them, but nothing in the schema enforces it).
//
// A hit whose source cannot answer for it keeps its own copy.
const fnCallPruneEligibleSQL = `
	    c.cache_hit
	AND c.cached_from IS NOT NULL
	AND c.error_class IS NULL
	AND c.created_at < $1
	AND c.input <> $2::jsonb
	AND EXISTS (SELECT 1 FROM fn_calls s
	             WHERE s.id = c.cached_from
	               AND NOT s.cache_hit
	               AND s.error_class IS NULL
	               AND s.output IS NOT NULL
	               AND s.input <> $2::jsonb
	               AND s.input = c.input
	               AND s.output = c.output)`

// fnCallPruneHeadSQL pins a run: the database's clock (cutoff = now() minus
// $1 microseconds), the ceiling id the walk stops at, and the table's on-disk
// size including TOAST and indexes.
const fnCallPruneHeadSQL = `
	SELECT now() - ($1::bigint * interval '1 microsecond'),
	       COALESCE((SELECT max(id) FROM fn_calls), 0),
	       pg_total_relation_size('fn_calls')`

// fnCallPruneScopeSQL is the dry-run aggregate: eligible rows and their body
// bytes (pg_column_size: as stored, after compression) per fn, at or below
// the ceiling ($3). Reads sizes only, never a body.
const fnCallPruneScopeSQL = `
	SELECT c.fn, count(*),
	       COALESCE(sum(pg_column_size(c.input)), 0)::bigint,
	       COALESCE(sum(pg_column_size(c.output)), 0)::bigint,
	       min(c.id), max(c.id)
	  FROM fn_calls c
	 WHERE c.id <= $3 AND` + fnCallPruneEligibleSQL + `
	 GROUP BY c.fn
	 ORDER BY c.fn`

// pruneFnCallsSQL overwrites the eligible rows of one id window ($3 < id <=
// $4) with the marker. The self-join (prev) reads each row's pre-update body
// sizes for the report — PostgreSQL 16 has no RETURNING OLD. Only input and
// output are written.
const pruneFnCallsSQL = `
	WITH u AS (
	    UPDATE fn_calls c
	       SET input = $2::jsonb, output = $2::jsonb
	      FROM fn_calls prev
	     WHERE prev.id = c.id
	       AND c.id > $3 AND c.id <= $4
	       AND` + fnCallPruneEligibleSQL + `
	    RETURNING pg_column_size(prev.input) + COALESCE(pg_column_size(prev.output), 0) AS before_bytes,
	              pg_column_size(c.input) + pg_column_size(c.output) AS after_bytes
	)
	SELECT count(*), COALESCE(sum(before_bytes), 0)::bigint, COALESCE(sum(after_bytes), 0)::bigint FROM u`

// Each window is one short transaction: it gives up rather than queue behind
// a lock (a migration, a VACUUM FULL) and never runs long.
const (
	pruneFnCallsLockTimeoutSQL      = `SET LOCAL lock_timeout = '5s'`
	pruneFnCallsStatementTimeoutSQL = `SET LOCAL statement_timeout = '30s'`
)

// vacuumFnCallsSQL makes the overwritten rows' space reusable and refreshes
// the planner statistics. It cannot run in a transaction, and it does not
// shrink the file (that is VACUUM FULL: CONTRACT §1.9).
const vacuumFnCallsSQL = `VACUUM (ANALYZE) fn_calls`

// The VACUUM's lock_timeout is session-level (no transaction to scope it).
const (
	vacuumLockTimeoutSQL      = `SET lock_timeout = '5s'`
	vacuumResetLockTimeoutSQL = `RESET lock_timeout`
)

// ErrFnCallPruneCommitUnknown marks a window whose COMMIT failed: it may have
// landed with only the reply lost, so the window's outcome is unknown. Any
// earlier failure (begin, SET LOCAL, the UPDATE) rolls back and commits nothing.
var ErrFnCallPruneCommitUnknown = errors.New("commit outcome unknown")

// FnCallPruneFn is one fn's share of the eligible rows.
type FnCallPruneFn struct {
	Fn          string
	Rows        int64
	InputBytes  int64 // sum of pg_column_size(input), as stored
	OutputBytes int64 // sum of pg_column_size(output), as stored
	MinID       int64
	MaxID       int64
}

// FnCallPruneScope is what a prune run would touch, measured once at its start.
type FnCallPruneScope struct {
	Cutoff     time.Time // rows created strictly before it are eligible (database clock)
	CeilingID  int64     // max(fn_calls.id) at the start; the walk never goes above it
	TableBytes int64     // pg_total_relation_size('fn_calls') at the start
	ByFn       []FnCallPruneFn
}

// Rows is the total eligible row count.
func (s FnCallPruneScope) Rows() int64 {
	var n int64
	for _, f := range s.ByFn {
		n += f.Rows
	}
	return n
}

// Bytes is the total eligible body bytes (input + output, as stored).
func (s FnCallPruneScope) Bytes() int64 {
	var n int64
	for _, f := range s.ByFn {
		n += f.InputBytes + f.OutputBytes
	}
	return n
}

// MinID is the lowest eligible id (0 when nothing is eligible).
func (s FnCallPruneScope) MinID() int64 {
	var lo int64
	for _, f := range s.ByFn {
		if lo == 0 || f.MinID < lo {
			lo = f.MinID
		}
	}
	return lo
}

// MaxID is the highest eligible id (0 when nothing is eligible).
func (s FnCallPruneScope) MaxID() int64 {
	var hi int64
	for _, f := range s.ByFn {
		hi = max(hi, f.MaxID)
	}
	return hi
}

// FnCallPruneBatch is what one id window's update did.
type FnCallPruneBatch struct {
	Rows        int64
	BytesBefore int64 // body bytes the rows held, as stored
	BytesAfter  int64 // body bytes of the markers that replaced them
}

// MeasureFnCallPrune measures the prune of cache-hit rows older than olderThan:
// the cutoff on the database clock, the ceiling id, the table size, and the
// eligible rows and body bytes per fn. Read-only.
func (db *DB) MeasureFnCallPrune(ctx context.Context, olderThan time.Duration) (FnCallPruneScope, error) {
	return fnCallPruneScope(ctx, db.pool, olderThan)
}

func fnCallPruneScope(ctx context.Context, q rowScanner, olderThan time.Duration) (FnCallPruneScope, error) {
	if olderThan < 0 {
		return FnCallPruneScope{}, fmt.Errorf("fn_calls prune: older-than must not be negative, got %s", olderThan)
	}
	var s FnCallPruneScope
	if err := q.QueryRow(ctx, fnCallPruneHeadSQL, olderThan.Microseconds()).
		Scan(&s.Cutoff, &s.CeilingID, &s.TableBytes); err != nil {
		return FnCallPruneScope{}, fmt.Errorf("fn_calls prune: read cutoff and ceiling: %w", err)
	}
	rows, err := q.Query(ctx, fnCallPruneScopeSQL, s.Cutoff, FnCallPrunedMarker, s.CeilingID)
	if err != nil {
		return FnCallPruneScope{}, fmt.Errorf("fn_calls prune: measure scope: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var f FnCallPruneFn
		if err := rows.Scan(&f.Fn, &f.Rows, &f.InputBytes, &f.OutputBytes, &f.MinID, &f.MaxID); err != nil {
			return FnCallPruneScope{}, fmt.Errorf("fn_calls prune: scan scope: %w", err)
		}
		s.ByFn = append(s.ByFn, f)
	}
	if err := rows.Err(); err != nil {
		return FnCallPruneScope{}, fmt.Errorf("fn_calls prune: measure scope: %w", err)
	}
	return s, nil
}

// PruneFnCallBodies overwrites, in one short transaction, the input and output
// of the eligible cache-hit rows with afterID < id <= throughID and created
// before cutoff (see fnCallPruneEligibleSQL). A row already pruned is not
// eligible, so a re-run updates nothing.
func (db *DB) PruneFnCallBodies(ctx context.Context, cutoff time.Time, afterID, throughID int64) (FnCallPruneBatch, error) {
	return pruneFnCallBodies(ctx, db.pool, cutoff, afterID, throughID)
}

func pruneFnCallBodies(ctx context.Context, b txBeginner, cutoff time.Time, afterID, throughID int64) (FnCallPruneBatch, error) {
	if cutoff.IsZero() {
		return FnCallPruneBatch{}, errors.New("fn_calls prune: cutoff is unset")
	}
	if throughID <= afterID {
		return FnCallPruneBatch{}, fmt.Errorf("fn_calls prune: empty id window (%d, %d]", afterID, throughID)
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return FnCallPruneBatch{}, fmt.Errorf("fn_calls prune: begin: %w", err)
	}
	// Roll back on a bounded context of its own: after Ctrl-C the caller's ctx
	// is already cancelled, and the rollback must still be sent.
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), batchCloseTimeout)
		defer cancel()
		_ = tx.Rollback(rctx)
	}()
	for _, set := range []string{pruneFnCallsLockTimeoutSQL, pruneFnCallsStatementTimeoutSQL} {
		if _, err := tx.Exec(ctx, set); err != nil {
			return FnCallPruneBatch{}, fmt.Errorf("fn_calls prune: %s: %w", set, err)
		}
	}
	var r FnCallPruneBatch
	if err := tx.QueryRow(ctx, pruneFnCallsSQL, cutoff, FnCallPrunedMarker, afterID, throughID).
		Scan(&r.Rows, &r.BytesBefore, &r.BytesAfter); err != nil {
		return FnCallPruneBatch{}, fmt.Errorf("fn_calls prune: ids (%d, %d]: %w", afterID, throughID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return FnCallPruneBatch{}, fmt.Errorf("fn_calls prune: commit ids (%d, %d]: %w: %w",
			afterID, throughID, ErrFnCallPruneCommitUnknown, err)
	}
	return r, nil
}

// VacuumFnCalls runs VACUUM (ANALYZE) on fn_calls, outside any transaction,
// so the space of the rows a prune overwrote becomes reusable. It takes a
// SHARE UPDATE EXCLUSIVE lock: reads and writes go on; only DDL and another
// VACUUM wait — and it gives up after the same 5 s lock_timeout as a window
// rather than queue behind them. VACUUM cannot run in a transaction, so the
// timeout is set on one pinned pooled session and RESET before that session
// goes back to the pool; a session that cannot be reset is closed instead.
func (db *DB) VacuumFnCalls(ctx context.Context) error {
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("vacuum fn_calls: acquire a connection: %w", err)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), batchCloseTimeout)
		defer cancel()
		if _, err := conn.Exec(rctx, vacuumResetLockTimeoutSQL); err != nil {
			_ = closeConn(conn)
			return
		}
		conn.Release()
	}()
	if _, err := conn.Exec(ctx, vacuumLockTimeoutSQL); err != nil {
		return fmt.Errorf("vacuum fn_calls: %s: %w", vacuumLockTimeoutSQL, err)
	}
	if _, err := conn.Exec(ctx, vacuumFnCallsSQL); err != nil {
		return fmt.Errorf("vacuum fn_calls: %w", err)
	}
	return nil
}

// FnCallsTableBytes is pg_total_relation_size('fn_calls'): heap, TOAST and
// indexes, as allocated on disk.
func (db *DB) FnCallsTableBytes(ctx context.Context) (int64, error) {
	var n int64
	if err := db.pool.QueryRow(ctx, `SELECT pg_total_relation_size('fn_calls')`).Scan(&n); err != nil {
		return 0, fmt.Errorf("fn_calls size: %w", err)
	}
	return n, nil
}
