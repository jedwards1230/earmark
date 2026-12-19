package db

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jedwards1230/earmark/internal/log"
)

// txRetryAttempts is how many times retryTx runs a transaction that Postgres
// aborted as a deadlock victim or a serialization failure.
const txRetryAttempts = 3

// txRetryBase is the backoff before the second attempt; it doubles per
// attempt and each wait is jittered (see txRetryWait).
const txRetryBase = 50 * time.Millisecond

// txRetryWait is the pause before attempt n+1 (n >= 1): a uniformly random
// duration in [base·2^(n-1)/2, base·2^(n-1)), so two writers that deadlocked
// on each other do not collide again in lockstep. A var so a test can make
// it instant.
var txRetryWait = func(n int) time.Duration {
	d := txRetryBase << (n - 1)
	return d/2 + rand.N(d/2) // #nosec G404 -- jitter, not a secret
}

// txRetryLog reports a retried transaction (the free functions retryTx wraps
// have no *DB to log through).
var txRetryLog = log.NewLogger("db")

// isTxConflict reports whether err is Postgres aborting the transaction to
// break a conflict — 40P01 deadlock_detected or 40001 serialization_failure.
// Either one rolled the whole transaction back, so running it again from
// Begin is safe and may well succeed.
func isTxConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001")
}

// retryTx runs fn — one whole transaction, Begin to Commit — up to
// txRetryAttempts times while it fails with isTxConflict, waiting
// txRetryWait between attempts. Any other error, or ctx ending, returns at
// once. fn must open its own transaction each call and keep no state across
// calls: an attempt that failed rolled back, so only the attempt that
// commits is ever written, and its result is the one returned.
func retryTx[T any](ctx context.Context, op string, fn func() (T, error)) (T, error) {
	var zero T
	for n := 1; ; n++ {
		v, err := fn()
		if err == nil || !isTxConflict(err) {
			return v, err
		}
		if n == txRetryAttempts {
			return zero, fmt.Errorf("%s: gave up after %d attempts: %w", op, n, err)
		}
		wait := txRetryWait(n)
		txRetryLog.Warn("transaction aborted by a lock conflict, retrying",
			"op", op, "attempt", n, "of", txRetryAttempts, "wait", wait, "error", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return zero, fmt.Errorf("%s: %w (retry cancelled: %w)", op, err, ctx.Err())
		case <-t.C:
		}
	}
}
