package db

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v5"

	"github.com/jedwards1230/earmark/internal/patch"
)

var (
	errDeadlock      = &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	errSerialization = &pgconn.PgError{Code: "40001", Message: "could not serialize access"}
	errUniqueViolate = &pgconn.PgError{Code: "23505", Message: "duplicate key value"}
)

// noRetryWait makes retryTx's backoff instant for the test and counts the
// waits it asked for.
func noRetryWait(t *testing.T) *[]int {
	t.Helper()
	var waits []int
	prev := txRetryWait
	txRetryWait = func(n int) time.Duration { waits = append(waits, n); return 0 }
	t.Cleanup(func() { txRetryWait = prev })
	return &waits
}

func TestRetryTx(t *testing.T) {
	cases := []struct {
		name      string
		errs      []error // fn's error per call; past the end, success
		wantCalls int
		wantCode  string // "" = success
	}{
		{"success first time", nil, 1, ""},
		{"deadlock then success", []error{errDeadlock}, 2, ""},
		{"serialization failure then success", []error{errSerialization}, 2, ""},
		{"wrapped deadlock is retried", []error{fmt.Errorf("lock decided chunks: %w", errDeadlock)}, 2, ""},
		{"two conflicts then success", []error{errDeadlock, errSerialization}, 3, ""},
		{"three deadlocks surface the error", []error{errDeadlock, errDeadlock, errDeadlock, nil}, 3, "40P01"},
		{"other Postgres error is not retried", []error{errUniqueViolate}, 1, "23505"},
		{"plain error is not retried", []error{errors.New("boom")}, 1, "plain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			waits := noRetryWait(t)
			calls := 0
			got, err := retryTx(context.Background(), "op", func() (int, error) {
				calls++
				if calls <= len(tc.errs) && tc.errs[calls-1] != nil {
					return -1, tc.errs[calls-1]
				}
				return calls, nil
			})
			if calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tc.wantCalls)
			}
			if len(*waits) != calls-1 {
				t.Errorf("waits = %v, want one before each retry", *waits)
			}
			switch tc.wantCode {
			case "":
				if err != nil || got != calls {
					t.Errorf("got %d, %v; want the last attempt's result %d", got, err, calls)
				}
			case "plain":
				if err == nil || err.Error() != "boom" {
					t.Errorf("err = %v, want the error unchanged", err)
				}
			default:
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != tc.wantCode {
					t.Errorf("err = %v, want SQLSTATE %s", err, tc.wantCode)
				}
			}
		})
	}
}

// A cancelled context stops the retry during its wait, keeping the conflict
// in the error.
func TestRetryTx_StopsOnCancel(t *testing.T) {
	prev := txRetryWait
	txRetryWait = func(int) time.Duration { return time.Hour }
	t.Cleanup(func() { txRetryWait = prev })
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err := retryTx(ctx, "op", func() (int, error) {
		calls++
		cancel()
		return 0, errDeadlock
	})
	if calls != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, errDeadlock) {
		t.Errorf("calls = %d, err = %v; want one call, cancelled, deadlock kept", calls, err)
	}
}

func TestRetryWaitIsJitteredAndGrows(t *testing.T) {
	for n := 1; n <= txRetryAttempts; n++ {
		d := txRetryBase << (n - 1)
		for range 50 {
			if w := txRetryWait(n); w < d/2 || w >= d {
				t.Fatalf("wait %d = %v, want in [%v, %v)", n, w, d/2, d)
			}
		}
	}
}

// expectApplyAttemptDeadlocks is one ApplyDecisions attempt that locks the
// finding and then deadlocks taking its chunk — the failure of
// jedwards1230/earmark#260 — and rolls back.
func expectApplyAttemptDeadlocks(mock pgxmock.PgxPoolIface, id string, lockErr error) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE SKIP LOCKED")).WithArgs([]string{id}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "patch_state"}).AddRow(id, patch.StateProposed))
	mock.ExpectQuery(regexp.QuoteMeta("FOR SHARE OF c")).WithArgs([]string{id}).WillReturnError(lockErr)
	mock.ExpectRollback()
}

// TestApplyDecisions_RetriesDeadlock: a write batch whose first transaction
// is a deadlock victim (40P01) or a serialization failure (40001) is run
// again from Begin and written exactly once — one INSERT of its events, one
// state move, one commit — and reports that attempt's result; three
// failures surface the error; any other error is not retried.
func TestApplyDecisions_RetriesDeadlock(t *testing.T) {
	const id = "00000000-0000-0000-0000-0000000000a1"
	ev := DecisionEvent{FindingID: id, RecipeID: testRecipe, Outcome: OutcomeApply, Reason: "evidence", ChunkTextSHA256: "h"}
	cases := []struct {
		name      string
		fails     []error // attempts that fail at the chunk lock
		succeeds  bool    // a final attempt writes the batch
		wantCode  string  // "" = success
		wantWaits int
	}{
		{"deadlock then written once", []error{errDeadlock}, true, "", 1},
		{"serialization failure then written once", []error{errSerialization}, true, "", 1},
		{"two deadlocks then written once", []error{errDeadlock, errDeadlock}, true, "", 2},
		{"three deadlocks fail the batch", []error{errDeadlock, errDeadlock, errDeadlock}, false, "40P01", 2},
		{"lock timeout is not retried", []error{&pgconn.PgError{Code: "55P03"}}, false, "55P03", 0},
		{"unique violation is not retried", []error{errUniqueViolate}, false, "23505", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			waits := noRetryWait(t)
			mock := newMockPool(t)
			for _, e := range tc.fails {
				expectApplyAttemptDeadlocks(mock, id, e)
			}
			if tc.succeeds {
				mock.ExpectBegin()
				mock.ExpectQuery(regexp.QuoteMeta("FOR UPDATE SKIP LOCKED")).WithArgs([]string{id}).
					WillReturnRows(pgxmock.NewRows([]string{"id", "patch_state"}).AddRow(id, patch.StateProposed))
				mock.ExpectQuery(regexp.QuoteMeta("FOR SHARE OF c")).WithArgs([]string{id}).
					WillReturnRows(pgxmock.NewRows([]string{"id", "sha"}).AddRow(id, "h"))
				any10 := make([]any, 10)
				for i := range any10 {
					any10[i] = pgxmock.AnyArg()
				}
				mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO finding_events")).WithArgs(any10...).
					WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)))
				mock.ExpectQuery(regexp.QuoteMeta("UPDATE transcript_findings f")).
					WithArgs([]string{id}, patch.StateProposed, patch.StateAccepted, jevDecider, true).
					WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(id))
				mock.ExpectCommit()
			}

			res, err := applyDecisions(context.Background(), mock, testRecipe, []DecisionEvent{ev})
			if tc.wantCode == "" {
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(res.Accepted, []string{id}) || len(res.Skipped) != 0 {
					t.Errorf("result %+v, want the one accept", res)
				}
			} else {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != tc.wantCode {
					t.Errorf("err = %v, want SQLSTATE %s", err, tc.wantCode)
				}
				if len(res.Accepted) != 0 {
					t.Errorf("a failed batch reported accepts: %+v", res)
				}
			}
			if len(*waits) != tc.wantWaits {
				t.Errorf("waits = %v, want %d", *waits, tc.wantWaits)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// The re-check write is retried the same way.
func TestApplyRecheckDecisions_RetriesDeadlock(t *testing.T) {
	const id = "00000000-0000-0000-0000-0000000000b1"
	noRetryWait(t)
	mock := newMockPool(t)
	lock := regexp.QuoteMeta("decided_by ~ '^jev:[0-9a-f]{64}$'")
	mock.ExpectBegin()
	mock.ExpectQuery(lock).WithArgs([]string{id}, jevDecider).WillReturnError(errDeadlock)
	mock.ExpectRollback()
	mock.ExpectBegin()
	mock.ExpectQuery(lock).WithArgs([]string{id}, jevDecider).
		WillReturnRows(pgxmock.NewRows([]string{"id", "patch_state"}).AddRow(id, patch.StateAccepted))
	mock.ExpectQuery(regexp.QuoteMeta("FOR SHARE OF c")).WithArgs([]string{id}).
		WillReturnRows(pgxmock.NewRows([]string{"id", "sha"}).AddRow(id, "h"))
	any10 := make([]any, 10)
	for i := range any10 {
		any10[i] = pgxmock.AnyArg()
	}
	mock.ExpectQuery(regexp.QuoteMeta("INSERT INTO finding_events")).WithArgs(any10...).
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow(int64(1)))
	mock.ExpectCommit()
	res, err := applyRecheckDecisions(context.Background(), mock, testRecipe, []DecisionEvent{
		{FindingID: id, RecipeID: testRecipe, Outcome: OutcomeHold, Reason: "uncertain", ChunkTextSHA256: "h"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Kept, []string{id}) {
		t.Errorf("result %+v, want the one kept", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}
