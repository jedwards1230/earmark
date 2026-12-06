package db

// Postgres proofs for the runner self-report store (runnerreport.go; CONTRACT
// §1.12, migration 22): the upsert replaces a runner's row, the table keeps
// only the RunnerReportsKeep newest rows, the reads, and the CHECKs. Skipped
// unless EARMARK_TEST_DATABASE_URL is set.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestIntegrationRunnerReportUpsertAndRead(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	if _, err := d.RunnerReport(ctx, ""); !errors.Is(err, ErrRunnerReportNotFound) {
		t.Fatalf("empty table: %v, want ErrRunnerReportNotFound", err)
	}
	v1, host, pid := "v1", "gpu-host", int64(4242)
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	first := RunnerReportWrite{
		Runner: "gpu-1", Version: &v1, Host: &host, PID: &pid, StartedAt: &started,
		GPU:             []byte(`{"name":"RTX 5090","vramUsedMb":5120,"vramTotalMb":32607,"utilPercent":null}`),
		LastError:       []byte(`{"message":"boom","at":"t","kind":"job_failed"}`),
		LogTail:         []byte(`[{"at":"a","level":"WARNING","logger":"asr-runner","message":"w1"},{"at":"b","level":"ERROR","logger":"asr-runner","message":"e1"}]`),
		AppliesLexicons: ptr(true),
	}
	if err := d.UpsertRunnerReport(ctx, first); err != nil {
		t.Fatal(err)
	}
	r, err := d.RunnerReport(ctx, "gpu-1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Runner != "gpu-1" || *r.Version != "v1" || *r.Host != "gpu-host" || *r.PID != 4242 ||
		!r.StartedAt.Equal(started) || r.LogTailCount != 2 || r.AgeSeconds < 0 || r.AgeSeconds > 60 ||
		r.AppliesLexicons == nil || !*r.AppliesLexicons {
		t.Errorf("read back %+v", r)
	}
	var logs []map[string]string
	if err := json.Unmarshal(r.LogTail, &logs); err != nil || len(logs) != 2 || logs[1]["message"] != "e1" {
		t.Errorf("log tail %s (%v)", r.LogTail, err)
	}
	var gpu map[string]any
	if err := json.Unmarshal(r.GPU, &gpu); err != nil || gpu["name"] != "RTX 5090" || gpu["utilPercent"] != nil {
		t.Errorf("gpu %s (%v)", r.GPU, err)
	}

	// A second report replaces the row: NULLs clear, a nil log tail is [].
	v2 := "v2"
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "gpu-1", Version: &v2}); err != nil {
		t.Fatal(err)
	}
	r2, err := d.RunnerReport(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if *r2.Version != "v2" || r2.Host != nil || r2.GPU != nil || r2.LastError != nil || r2.AppliesLexicons != nil ||
		string(r2.LogTail) != "[]" || r2.LogTailCount != 0 || r2.ReportedAt.Before(r.ReportedAt) {
		t.Errorf("replaced row %+v (log %s)", r2, r2.LogTail)
	}

	// Summaries: newest first, no log lines.
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "other"}); err != nil {
		t.Fatal(err)
	}
	list, err := d.RunnerReports(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Runner != "other" || list[1].Runner != "gpu-1" || list[0].LogTail != nil {
		t.Errorf("summaries %+v", list)
	}
	if one, _ := d.RunnerReports(ctx, 1); len(one) != 1 {
		t.Errorf("limit 1 returned %d", len(one))
	}
	if _, err := d.RunnerReport(ctx, "nobody"); !errors.Is(err, ErrRunnerReportNotFound) {
		t.Errorf("unknown runner: %v", err)
	}
}

// TestIntegrationRunnerReportTrim: each upsert keeps the RunnerReportsKeep most
// recently reported rows, the just-written one always among them.
func TestIntegrationRunnerReportTrim(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	for i := range RunnerReportsKeep + 5 {
		if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: fmt.Sprintf("r%02d", i)}); err != nil {
			t.Fatal(err)
		}
		// Distinct reported_at (now() is the transaction start).
		if _, err := d.pool.Exec(ctx, `UPDATE runner_reports SET reported_at = reported_at - interval '1 hour' * $1`, 1); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM runner_reports`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != RunnerReportsKeep {
		t.Fatalf("rows = %d, want %d", n, RunnerReportsKeep)
	}
	list, err := d.RunnerReports(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if list[0].Runner != fmt.Sprintf("r%02d", RunnerReportsKeep+4) || list[len(list)-1].Runner != "r05" {
		t.Errorf("kept %s … %s, want the newest %d", list[0].Runner, list[len(list)-1].Runner, RunnerReportsKeep)
	}
	// An old runner reporting again comes back (and evicts the oldest).
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "r00"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RunnerReport(ctx, "r00"); err != nil {
		t.Errorf("re-reported runner: %v", err)
	}
	if _, err := d.RunnerReport(ctx, "r05"); !errors.Is(err, ErrRunnerReportNotFound) {
		t.Errorf("oldest row survived: %v", err)
	}
}

// TestIntegrationRunnerReportChecks: the table's CHECKs refuse shapes the
// server never writes.
func TestIntegrationRunnerReportChecks(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	for name, w := range map[string]RunnerReportWrite{
		"empty runner":     {Runner: ""},
		"gpu not object":   {Runner: "r", GPU: []byte(`[1]`)},
		"error not object": {Runner: "r", LastError: []byte(`"x"`)},
		"log not array":    {Runner: "r", LogTail: []byte(`{}`)},
	} {
		err := d.UpsertRunnerReport(ctx, w)
		if code, ok := IsDataError(err); !ok || code != "23514" {
			t.Errorf("%s: %v, want a check violation", name, err)
		}
	}
}
