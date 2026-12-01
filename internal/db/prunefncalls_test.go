package db

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pashagolub/pgxmock/v5"
)

// TestPruneFnCallsSQL_Shape pins the prune's blast radius: one UPDATE of
// fn_calls that writes only input and output, never a DELETE, and the
// eligibility predicate — cache hits only, never source or error rows, and only
// while the source still holds a body — shared by the preview and the update.
func TestPruneFnCallsSQL_Shape(t *testing.T) {
	upper := strings.ToUpper(pruneFnCallsSQL)
	if strings.Count(upper, "UPDATE ") != 1 || !strings.Contains(upper, "UPDATE FN_CALLS C") {
		t.Errorf("pruneFnCallsSQL must UPDATE only fn_calls:\n%s", pruneFnCallsSQL)
	}
	if !strings.Contains(pruneFnCallsSQL, "SET input = $2::jsonb, output = $2::jsonb\n") {
		t.Errorf("pruneFnCallsSQL must set only input and output, to the bound marker:\n%s", pruneFnCallsSQL)
	}
	for _, banned := range []string{"DELETE ", "INSERT ", "TRUNCATE ", "DROP ", "CACHE_HIT =", "CACHED_FROM =", "ERROR_CLASS ="} {
		for name, sql := range map[string]string{"pruneFnCallsSQL": pruneFnCallsSQL, "fnCallPruneScopeSQL": fnCallPruneScopeSQL} {
			if strings.Contains(strings.ToUpper(sql), banned) {
				t.Errorf("%s must not contain %q:\n%s", name, banned, sql)
			}
		}
	}
	// One SET clause, on the target row c — never on the source s.
	if strings.Count(upper, " SET ") != 1 {
		t.Errorf("pruneFnCallsSQL must have exactly one SET clause:\n%s", pruneFnCallsSQL)
	}
	if !strings.Contains(pruneFnCallsSQL, "c.id > $3 AND c.id <= $4") {
		t.Errorf("pruneFnCallsSQL must be scoped to one id window:\n%s", pruneFnCallsSQL)
	}
	for _, must := range []string{
		"c.cache_hit\n",
		"c.cached_from IS NOT NULL",
		"c.error_class IS NULL",
		"c.created_at < $1",
		"c.input <> $2::jsonb",
		"s.id = c.cached_from",
		"NOT s.cache_hit",
		"s.error_class IS NULL",
		"s.output IS NOT NULL",
		"s.input <> $2::jsonb",
		// The marker's claim is checked: the source holds the same bodies.
		"s.input = c.input",
		"s.output = c.output",
	} {
		if !strings.Contains(fnCallPruneEligibleSQL, must) {
			t.Errorf("eligibility predicate lacks %q:\n%s", must, fnCallPruneEligibleSQL)
		}
	}
	for name, sql := range map[string]string{"pruneFnCallsSQL": pruneFnCallsSQL, "fnCallPruneScopeSQL": fnCallPruneScopeSQL} {
		if !strings.Contains(sql, fnCallPruneEligibleSQL) {
			t.Errorf("%s must use the shared eligibility predicate:\n%s", name, sql)
		}
	}
	// The preview reads sizes only — never a body.
	if strings.Contains(fnCallPruneScopeSQL, "SELECT c.input") || strings.Contains(fnCallPruneScopeSQL, "c.output,") {
		t.Errorf("fnCallPruneScopeSQL must not select a body:\n%s", fnCallPruneScopeSQL)
	}
}

// TestFnCallPrunedMarker_IsJSONObject: the marker goes into JSONB columns
// (input is NOT NULL) and must stay a valid object.
func TestFnCallPrunedMarker_IsJSONObject(t *testing.T) {
	var m map[string]string
	if err := json.Unmarshal([]byte(FnCallPrunedMarker), &m); err != nil || m["pruned"] == "" {
		t.Fatalf("marker %q is not a {\"pruned\": …} object: %v", FnCallPrunedMarker, err)
	}
}

// TestPruneFnCallBodies_ShortTransaction: each window is its own transaction
// with lock_timeout and statement_timeout set before the UPDATE.
func TestPruneFnCallBodies_ShortTransaction(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("new mock pool: %v", err)
	}
	defer mock.Close()
	cutoff := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectExec(`SET LOCAL lock_timeout = '5s'`).WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectExec(`SET LOCAL statement_timeout = '30s'`).WillReturnResult(pgxmock.NewResult("SET", 0))
	mock.ExpectQuery("WITH u AS").
		WithArgs(cutoff, FnCallPrunedMarker, int64(100), int64(5100)).
		WillReturnRows(pgxmock.NewRows([]string{"count", "before", "after"}).AddRow(int64(7), int64(7000), int64(700)))
	mock.ExpectCommit()
	got, err := pruneFnCallBodies(context.Background(), mock, cutoff, 100, 5100)
	if err != nil || got != (FnCallPruneBatch{Rows: 7, BytesBefore: 7000, BytesAfter: 700}) {
		t.Fatalf("pruneFnCallBodies = %+v, %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

// TestPruneFnCallBodies_Failures: a failed UPDATE rolls back (nothing
// committed); a failed COMMIT is reported as ErrFnCallPruneCommitUnknown.
func TestPruneFnCallBodies_Failures(t *testing.T) {
	cutoff := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	expectWindow := func(mock pgxmock.PgxPoolIface) *pgxmock.ExpectedQuery {
		mock.ExpectBegin()
		mock.ExpectExec(`SET LOCAL lock_timeout = '5s'`).WillReturnResult(pgxmock.NewResult("SET", 0))
		mock.ExpectExec(`SET LOCAL statement_timeout = '30s'`).WillReturnResult(pgxmock.NewResult("SET", 0))
		return mock.ExpectQuery("WITH u AS").WithArgs(cutoff, FnCallPrunedMarker, int64(0), int64(10))
	}
	t.Run("update fails", func(t *testing.T) {
		mock, err := pgxmock.NewPool()
		if err != nil {
			t.Fatal(err)
		}
		defer mock.Close()
		expectWindow(mock).WillReturnError(errors.New("canceling statement due to lock timeout"))
		mock.ExpectRollback()
		_, err = pruneFnCallBodies(context.Background(), mock, cutoff, 0, 10)
		if err == nil || errors.Is(err, ErrFnCallPruneCommitUnknown) || !strings.Contains(err.Error(), "ids (0, 10]") {
			t.Fatalf("err = %v, want a plain window error", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("unmet expectations: %v", err)
		}
	})
	t.Run("commit fails", func(t *testing.T) {
		mock, err := pgxmock.NewPool()
		if err != nil {
			t.Fatal(err)
		}
		defer mock.Close()
		expectWindow(mock).WillReturnRows(pgxmock.NewRows([]string{"count", "before", "after"}).AddRow(int64(1), int64(10), int64(5)))
		mock.ExpectCommit().WillReturnError(errors.New("connection reset"))
		mock.ExpectRollback()
		_, err = pruneFnCallBodies(context.Background(), mock, cutoff, 0, 10)
		if !errors.Is(err, ErrFnCallPruneCommitUnknown) || !strings.Contains(err.Error(), "commit ids (0, 10]") {
			t.Fatalf("err = %v, want ErrFnCallPruneCommitUnknown", err)
		}
	})
}

func TestPruneFnCallBodies_RejectsBadInput(t *testing.T) {
	cutoff := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		cutoff  time.Time
		lo, hi  int64
		wantErr string
	}{
		"zero cutoff":  {time.Time{}, 0, 10, "cutoff is unset"},
		"empty window": {cutoff, 10, 10, "empty id window"},
		"inverted":     {cutoff, 10, 5, "empty id window"},
	} {
		t.Run(name, func(t *testing.T) {
			mock, err := pgxmock.NewPool()
			if err != nil {
				t.Fatal(err)
			}
			defer mock.Close()
			_, err = pruneFnCallBodies(context.Background(), mock, tc.cutoff, tc.lo, tc.hi)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("no statement may run: %v", err)
			}
		})
	}
}

func TestFnCallPruneScope_Totals(t *testing.T) {
	s := FnCallPruneScope{ByFn: []FnCallPruneFn{
		{Fn: "judge_chunk", Rows: 3, InputBytes: 30, OutputBytes: 3, MinID: 50, MaxID: 90},
		{Fn: "should_apply", Rows: 5, InputBytes: 50, OutputBytes: 5, MinID: 10, MaxID: 70},
	}}
	if s.Rows() != 8 || s.Bytes() != 88 || s.MinID() != 10 || s.MaxID() != 90 {
		t.Errorf("totals = rows %d bytes %d ids %d–%d", s.Rows(), s.Bytes(), s.MinID(), s.MaxID())
	}
	var empty FnCallPruneScope
	if empty.Rows() != 0 || empty.MinID() != 0 || empty.MaxID() != 0 {
		t.Errorf("empty scope totals not zero")
	}
}

func TestMeasureFnCallPrune_RejectsNegative(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatal(err)
	}
	defer mock.Close()
	if _, err := fnCallPruneScope(context.Background(), mock, -time.Hour); err == nil {
		t.Fatal("want error for a negative older-than")
	}
}
