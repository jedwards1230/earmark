package db

// Postgres proofs for the quality bench's tables (bench.go, migration 31):
// the per-set upsert (insert / update / unchanged / replace, dry run rolled
// back), the keyset-paged read, the run log and its newest baseline, the
// CHECKs, and the guarded Down. Skipped unless EARMARK_TEST_DATABASE_URL is
// set.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func benchQ(set, id, typ string) BenchQuery {
	tq := "text " + id
	return BenchQuery{Set: set, ID: id, Book: "book-a", BookDir: "/books/A/Book A", Type: typ,
		Query: "query " + id, TextQuery: &tq, Anchor: "anchor " + id}
}

func TestIntegrationBenchQueriesLoadAndList(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	// 150 queries: more than one page of the keyset read.
	var qs []BenchQuery
	for i := range 150 {
		qs = append(qs, benchQ("ic", fmt.Sprintf("q%03d", i), BenchQueryTypes[i%3]))
	}
	qs[2].TextQuery = nil

	// A dry run counts but writes nothing.
	res, err := UpsertBenchQueries(ctx, d.pool, "ic", qs, false, false)
	if err != nil || res.Inserted != 150 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if got, err := ListBenchQueries(ctx, d.pool, "ic"); err != nil || len(got) != 0 {
		t.Fatalf("after dry run: %d rows, %v", len(got), err)
	}

	if res, err = UpsertBenchQueries(ctx, d.pool, "ic", qs, false, true); err != nil || res.Inserted != 150 {
		t.Fatalf("load: %+v %v", res, err)
	}
	got, err := ListBenchQueries(ctx, d.pool, "ic")
	if err != nil || len(got) != 150 {
		t.Fatalf("list: %d rows, %v", len(got), err)
	}
	if got[0].ID != "q000" || got[149].ID != "q149" || got[2].TextQuery != nil ||
		got[1].TextQuery == nil || *got[1].TextQuery != "text q001" || got[1].Type != "quote" ||
		got[0].BookDir != "/books/A/Book A" || got[0].Anchor != "anchor q000" {
		t.Errorf("read back %+v / %+v / %+v", got[0], got[1], got[2])
	}
	if other, err := ListBenchQueries(ctx, d.pool, "pd"); err != nil || len(other) != 0 {
		t.Errorf("another set: %d rows, %v", len(other), err)
	}

	// Reload: one changed, one dropped with replace, the rest unchanged.
	re := append([]BenchQuery(nil), qs[:149]...)
	re[5].Query = "reworded"
	res, err = UpsertBenchQueries(ctx, d.pool, "ic", re, true, true)
	if err != nil || res != (BenchLoadResult{Updated: 1, Unchanged: 148, Deleted: 1}) {
		t.Fatalf("reload: %+v %v", res, err)
	}
	got, _ = ListBenchQueries(ctx, d.pool, "ic")
	if len(got) != 149 || got[5].Query != "reworded" {
		t.Errorf("after reload: %d rows, q005 %q", len(got), got[5].Query)
	}

	// Validation runs before any write.
	bad := []BenchQuery{benchQ("ic", "z1", "summary")}
	if _, err := UpsertBenchQueries(ctx, d.pool, "ic", bad, false, true); err == nil || !strings.Contains(err.Error(), "type") {
		t.Errorf("bad type: %v", err)
	}
	dup := []BenchQuery{benchQ("ic", "z1", "name"), benchQ("ic", "z1", "name")}
	if _, err := UpsertBenchQueries(ctx, d.pool, "ic", dup, false, true); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate id: %v", err)
	}
	if _, err := UpsertBenchQueries(ctx, d.pool, "pd", []BenchQuery{benchQ("ic", "z2", "name")}, false, true); err == nil {
		t.Error("a query of another set was accepted")
	}

	// The CHECKs back the Go validation.
	if _, err := d.pool.Exec(ctx, `INSERT INTO bench_queries (query_set, id, book, book_dir, type, query, anchor)
		VALUES ('ic', 'x', 'b', '/d', 'summary', 'q', 'a')`); err == nil {
		t.Error("CHECK admitted type 'summary'")
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO bench_queries (query_set, id, book, book_dir, type, query, anchor)
		VALUES ('IC', 'x', 'b', '/d', 'name', 'q', 'a')`); err == nil {
		t.Error("CHECK admitted query_set 'IC'")
	}
}

func TestIntegrationBenchRunsBaseline(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	if b, err := LatestBenchBaseline(ctx, d.pool, "ic"); err != nil || b != nil {
		t.Fatalf("empty: %+v %v", b, err)
	}
	start := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	run := func(verdict string, baseline bool, wer float64) int64 {
		t.Helper()
		id, err := InsertBenchRun(ctx, d.pool, BenchRun{Set: "ic", StartedAt: start, CodeVersion: "v0.62.3",
			Verdict: verdict, Baseline: baseline, Metrics: json.RawMessage(fmt.Sprintf(`{"wer": %v}`, wer))})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	run(BenchVerdictNoBaseline, true, 0.03)
	second := run(BenchVerdictPass, true, 0.02)
	run(BenchVerdictRegression, false, 0.05)

	b, err := LatestBenchBaseline(ctx, d.pool, "ic")
	if err != nil || b == nil {
		t.Fatalf("latest baseline: %+v %v", b, err)
	}
	var m map[string]float64
	if b.ID != second || !b.Baseline || b.Verdict != "pass" || !b.StartedAt.Equal(start) ||
		json.Unmarshal(b.Metrics, &m) != nil || m["wer"] != 0.02 || string(b.Regressions) != "[]" {
		t.Errorf("latest baseline %+v (%s)", b, b.Metrics)
	}
	if b, err := LatestBenchBaseline(ctx, d.pool, "pd"); err != nil || b != nil {
		t.Errorf("other set: %+v %v", b, err)
	}
	if _, err := InsertBenchRun(ctx, d.pool, BenchRun{Set: "ic", StartedAt: start, CodeVersion: "v",
		Verdict: "maybe", Metrics: json.RawMessage(`{}`)}); err == nil {
		t.Error("CHECK admitted verdict 'maybe'")
	}
	if _, err := InsertBenchRun(ctx, d.pool, BenchRun{Set: "ic", StartedAt: start, CodeVersion: "v",
		Verdict: "pass", Metrics: json.RawMessage(`[1]`)}); err == nil {
		t.Error("CHECK admitted array metrics")
	}
}

// TestIntegrationBenchDownGuard: migration 31's Down refuses while either
// table has a row, and drops both once earmark.allow_data_loss is on.
func TestIntegrationBenchDownGuard(t *testing.T) {
	dbURL := newTestDatabase(t)
	d := integrationDB(t, dbURL)
	ctx := context.Background()
	if _, err := UpsertBenchQueries(ctx, d.pool, "ic", []BenchQuery{benchQ("ic", "a", "name")}, false, true); err != nil {
		t.Fatal(err)
	}
	b, err := migrationFiles.ReadFile("migrations/00031_bench.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, down, _ := strings.Cut(string(b), "-- +goose Down")
	down = strings.NewReplacer("-- +goose StatementBegin", "", "-- +goose StatementEnd", "").Replace(down)
	conn := connect(t, dbURL)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "allow_data_loss") {
		t.Errorf("Down with a row: %v, want the guard", err)
	}
	_ = tx.Rollback(ctx)

	tx, err = conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL earmark.allow_data_loss = 'on';"+down); err != nil {
		t.Fatalf("Down with allow_data_loss: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename LIKE 'bench_%'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("tables left after Down: %d (%v)", n, err)
	}
}
