package prunefncalls

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
)

type window struct{ lo, hi int64 }

// fakePruner prunes rowsPerWindow rows per window and records every call in
// order ("prune lo-hi", "vacuum").
type fakePruner struct {
	scope     db.FnCallPruneScope
	olderThan time.Duration
	perWindow int64
	windows   []window
	calls     []string
	failAt    int    // 1-based window that errors; 0 = never
	failErr   error  // the error it returns (default: a lock timeout)
	vacuumErr error  // every VacuumFnCalls returns it when set
	cancel    func() // called after the first window when set
}

func (f *fakePruner) MeasureFnCallPrune(_ context.Context, olderThan time.Duration) (db.FnCallPruneScope, error) {
	f.olderThan = olderThan
	return f.scope, nil
}

func (f *fakePruner) PruneFnCallBodies(_ context.Context, cutoff time.Time, lo, hi int64) (db.FnCallPruneBatch, error) {
	if !cutoff.Equal(f.scope.Cutoff) {
		return db.FnCallPruneBatch{}, errors.New("cutoff drifted from the scope's")
	}
	f.windows = append(f.windows, window{lo, hi})
	f.calls = append(f.calls, "prune")
	if f.failAt == len(f.windows) {
		if f.failErr != nil {
			return db.FnCallPruneBatch{}, f.failErr
		}
		return db.FnCallPruneBatch{}, errors.New("lock timeout")
	}
	if f.cancel != nil {
		f.cancel()
	}
	return db.FnCallPruneBatch{Rows: f.perWindow, BytesBefore: f.perWindow * 1000, BytesAfter: f.perWindow * 50}, nil
}

func (f *fakePruner) VacuumFnCalls(context.Context) error {
	f.calls = append(f.calls, "vacuum")
	return f.vacuumErr
}

func (f *fakePruner) FnCallsTableBytes(context.Context) (int64, error) { return 300e6, nil }

func newFake() *fakePruner {
	return &fakePruner{perWindow: 4, scope: db.FnCallPruneScope{
		Cutoff: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), CeilingID: 200, TableBytes: 321e6,
		ByFn: []db.FnCallPruneFn{
			{Fn: "judge_chunk", Rows: 3, InputBytes: 3000, OutputBytes: 300, MinID: 60, MaxID: 95},
			{Fn: "should_apply", Rows: 9, InputBytes: 9000, OutputBytes: 900, MinID: 51, MaxID: 120},
		},
	}}
}

func defaults() options {
	return options{olderThan: defaultOlderThan, batch: defaultBatch, vacuumEvery: defaultVacuumEvery}
}

func TestRun_DryRunNeverWrites(t *testing.T) {
	f := newFake()
	var out strings.Builder
	if err := run(context.Background(), &out, f, defaults()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("dry run wrote: %v", f.calls)
	}
	if f.olderThan != 24*time.Hour {
		t.Errorf("older-than = %s, want the 24h default", f.olderThan)
	}
	s := out.String()
	for _, want := range []string{"judge_chunk", "should_apply", "51–120", "2026-11-30T12:00:00Z",
		"(dry-run) nothing written", "12 cache-hit row(s) (0.0 MB)"} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
}

func TestRun_NothingInScope(t *testing.T) {
	f := newFake()
	f.scope.ByFn = nil
	var out strings.Builder
	if err := run(context.Background(), &out, f, options{yes: true, batch: 10, vacuumEvery: 1}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(f.calls) != 0 || !strings.Contains(out.String(), "Nothing to prune.") {
		t.Errorf("calls %v, output:\n%s", f.calls, out.String())
	}
}

// TestRun_YesWalksWindowsAndVacuums: windows tile (MinID-1, MaxID] exactly,
// VACUUM runs every --vacuum-every updated rows and once at the end.
func TestRun_YesWalksWindowsAndVacuums(t *testing.T) {
	f := newFake()
	var out strings.Builder
	o := options{yes: true, batch: 20, vacuumEvery: 8}
	if err := run(context.Background(), &out, f, o); err != nil {
		t.Fatalf("run: %v", err)
	}
	want := []window{{50, 70}, {70, 90}, {90, 110}, {110, 120}}
	if len(f.windows) != len(want) {
		t.Fatalf("windows = %v, want %v", f.windows, want)
	}
	for i := range want {
		if f.windows[i] != want[i] {
			t.Errorf("window %d = %v, want %v", i, f.windows[i], want[i])
		}
	}
	// 4 rows per window: VACUUM after 8 and 16, none left over at the end.
	if got := strings.Join(f.calls, ","); got != "prune,prune,vacuum,prune,prune,vacuum" {
		t.Errorf("calls = %s", got)
	}
	s := out.String()
	for _, want := range []string{"Updated 16 row(s) in 4 window(s)", "2 VACUUM run(s)", "321.0 MB before, 300.0 MB after"} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
}

func TestRun_FinalVacuumAndNoVacuum(t *testing.T) {
	f := newFake()
	var out strings.Builder
	if err := run(context.Background(), &out, f, options{yes: true, batch: 100, vacuumEvery: 1000}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.calls, ","); got != "prune,vacuum" {
		t.Errorf("calls = %s, want one window then the final VACUUM", got)
	}

	f = newFake()
	if err := run(context.Background(), &out, f, options{yes: true, batch: 20, noVacuum: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.calls, ","), "vacuum") {
		t.Errorf("--no-vacuum still vacuumed: %v", f.calls)
	}
}

// TestRun_CancelStopsBetweenWindows: a cancelled context stops the walk before
// the next window and skips the VACUUM; the committed window is reported.
func TestRun_CancelStopsBetweenWindows(t *testing.T) {
	f := newFake()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cancel = cancel
	var out strings.Builder
	err := run(ctx, &out, f, options{yes: true, batch: 20, vacuumEvery: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := strings.Join(f.calls, ","); got != "prune" {
		t.Errorf("calls = %s, want the one window only", got)
	}
	for _, want := range []string{"Updated 4 row(s) in 1 window(s)", "Interrupted", "re-run"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

// TestRun_VacuumFailureKeepsWalking: a failed VACUUM is reported, never
// stops the prune, and is retried at the next cadence and at the end.
func TestRun_VacuumFailureKeepsWalking(t *testing.T) {
	f := newFake()
	f.vacuumErr = errors.New("canceling statement due to lock timeout")
	var out strings.Builder
	if err := run(context.Background(), &out, f, options{yes: true, batch: 20, vacuumEvery: 8}); err != nil {
		t.Fatalf("run = %v, want the prune to finish", err)
	}
	if got := strings.Join(f.calls, ","); got != "prune,prune,vacuum,prune,prune,vacuum" {
		t.Errorf("calls = %s, want every window plus both VACUUM attempts", got)
	}
	s := out.String()
	for _, want := range []string{"VACUUM (ANALYZE) fn_calls failed, continuing: canceling statement due to lock timeout",
		"Updated 16 row(s) in 4 window(s)", "0 VACUUM run(s)", "2 VACUUM run(s) failed"} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}
}

func TestRun_WindowErrorStops(t *testing.T) {
	f := newFake()
	f.failAt = 2
	var out strings.Builder
	err := run(context.Background(), &out, f, options{yes: true, batch: 20, vacuumEvery: 100})
	if err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("err = %v", err)
	}
	if got := strings.Join(f.calls, ","); got != "prune,prune" {
		t.Errorf("calls = %s, want a stop at the failing window and no VACUUM", got)
	}
	for _, want := range []string{"ids (70, 90]: not committed", "Updated 4 row(s) in 1 window(s)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "outcome unknown") {
		t.Errorf("a rolled-back window reported as unknown:\n%s", out.String())
	}
}

// TestRun_CommitErrorIsUnknown: only a failed COMMIT leaves a window's
// outcome unknown.
func TestRun_CommitErrorIsUnknown(t *testing.T) {
	f := newFake()
	f.failAt = 1
	f.failErr = fmt.Errorf("fn_calls prune: commit ids (50, 70]: %w: %w", db.ErrFnCallPruneCommitUnknown, errors.New("conn reset"))
	var out strings.Builder
	err := run(context.Background(), &out, f, options{yes: true, batch: 20, vacuumEvery: 100})
	if !errors.Is(err, db.ErrFnCallPruneCommitUnknown) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out.String(), "ids (50, 70]: outcome unknown (the commit failed") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestOptionsValidate(t *testing.T) {
	for name, tc := range map[string]struct {
		o       options
		wantErr string
	}{
		"defaults":                  {defaults(), ""},
		"older-than zero":           {options{batch: 1, vacuumEvery: 1}, ""},
		"negative older-than":       {options{olderThan: -time.Second, batch: 1, vacuumEvery: 1}, "--older-than"},
		"zero batch":                {options{batch: 0, vacuumEvery: 1}, "--batch"},
		"zero vacuum-every":         {options{batch: 1}, "--vacuum-every"},
		"no-vacuum ignores cadence": {options{batch: 1, noVacuum: true}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.o.validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validate = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validate = %v, want %q", err, tc.wantErr)
			}
			f := newFake()
			if rerr := run(context.Background(), &strings.Builder{}, f, tc.o); rerr == nil || len(f.calls) != 0 || f.olderThan != 0 {
				t.Errorf("run with bad flags = %v, calls %v", rerr, f.calls)
			}
		})
	}
}

// TestFlagDefaults pins the documented defaults on the cobra command.
func TestFlagDefaults(t *testing.T) {
	for name, want := range map[string]string{
		"yes": "false", "older-than": "24h0m0s", "batch": "5000", "vacuum-every": "20000", "no-vacuum": "false",
	} {
		fl := PruneFnCallsCmd.Flags().Lookup(name)
		if fl == nil {
			t.Errorf("flag --%s missing", name)
			continue
		}
		if fl.DefValue != want {
			t.Errorf("--%s default = %s, want %s", name, fl.DefValue, want)
		}
	}
}
