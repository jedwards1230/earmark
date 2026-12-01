package db

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestIsDataError: SQLSTATE classes 22 (data exception) and 23 (integrity
// violation) are the runner API's permanent 422s, found through any wrapping;
// everything else — other classes, non-Postgres errors — is not.
func TestIsDataError(t *testing.T) {
	wrap := func(code string) error {
		return fmt.Errorf("complete: insert transcript: %w", &pgconn.PgError{Code: code})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{wrap("22021"), "22021"}, // NUL byte in text
		{wrap("22P05"), "22P05"}, // \u0000 in jsonb
		{wrap("22003"), "22003"}, // numeric out of range
		{wrap("23505"), "23505"}, // unique violation
		{wrap("23503"), "23503"}, // foreign key violation
		{wrap("40001"), ""},      // serialization failure: transient
		{wrap("57014"), ""},      // statement timeout
		{wrap("55P03"), ""},      // lock timeout
		{wrap("08006"), ""},      // connection failure
		{wrap("2"), ""},          // malformed code
		{errors.New("22021"), ""},
		{context.DeadlineExceeded, ""},
		{nil, ""},
	} {
		code, ok := IsDataError(tc.err)
		if ok != (tc.want != "") || code != tc.want {
			t.Errorf("IsDataError(%v) = %q, %v; want %q", tc.err, code, ok, tc.want)
		}
	}
}

// TestArbiterErrorBusy: every way the resume transition runs out of time —
// lock_timeout, statement_timeout, the handler deadline mid-statement or while
// waiting for a pooled connection — is ErrRunnerControlBusy (503, retried);
// anything else is not.
func TestArbiterErrorBusy(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		busy bool
	}{
		"lock timeout":       {&pgconn.PgError{Code: pgLockNotAvailable}, true},
		"statement timeout":  {&pgconn.PgError{Code: pgQueryCanceled}, true},
		"deadline exceeded":  {context.DeadlineExceeded, true},
		"wrapped deadline":   {fmt.Errorf("acquire: %w", context.DeadlineExceeded), true},
		"other sqlstate":     {&pgconn.PgError{Code: "42P01"}, false},
		"client went away":   {context.Canceled, false},
		"plain driver error": {errors.New("conn closed"), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := errors.Is(arbiterError("stage", tc.err), ErrRunnerControlBusy); got != tc.busy {
				t.Errorf("busy = %v, want %v", got, tc.busy)
			}
		})
	}
}
