package db

// Postgres integration test for the decide write's deadlock retry
// (jedwards1230/earmark#260). Skipped unless EARMARK_TEST_DATABASE_URL is set
// (see migrate_integration_test.go).

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/patch"
)

// waitForLockWait waits until another session of this database is blocked on
// a lock while running a statement containing marker.
func waitForLockWait(t *testing.T, conn *pgx.Conn, marker string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := conn.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND pid <> pg_backend_pid()
			   AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'`, marker).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no session blocked on %q", marker)
}

// TestIntegrationApplyDecisionsRetriesDeadlock reproduces the deadlock of
// #260: another writer holds chunk 1 and then wants chunk 0, while a decide
// write holds chunk 0 FOR SHARE and waits for chunk 1. Postgres aborts the
// decide write (40P01); it is retried from Begin once the other writer
// commits and writes its batch exactly once.
func TestIntegrationApplyDecisionsRetriesDeadlock(t *testing.T) {
	ctx := context.Background()
	dbURL, d := migratedTestDB(t)
	conn := connect(t, dbURL)
	ids := seedFindingEvents(t, conn, 2) // ids[0] on chunk 0, ids[1] on chunk 1
	recipe := strings.Repeat("6e", 32)
	registerTestRecipe(t, conn, recipe, 1)
	waits := noRetryWait(t)

	holder := connect(t, dbURL)
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// This session never runs the deadlock check first, so the decide write
	// (deadlock_timeout 1s) is the victim.
	if _, err := tx.Exec(ctx, `SET LOCAL deadlock_timeout = '30s'`); err != nil {
		t.Fatal(err)
	}
	lockChunk := `SELECT 1 FROM transcript_chunks WHERE id = $1 FOR NO KEY UPDATE`
	if _, err := tx.Exec(ctx, lockChunk, feChunk1); err != nil {
		t.Fatal(err)
	}

	type result struct {
		res ApplyResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := d.ApplyDecisions(ctx, recipe, []DecisionEvent{
			{FindingID: ids[0], RecipeID: recipe, Outcome: OutcomeApply, Reason: "test", ChunkTextSHA256: patch.ChunkHash("ganema said")},
			{FindingID: ids[1], RecipeID: recipe, Outcome: OutcomeApply, Reason: "test", ChunkTextSHA256: patch.ChunkHash("and left")},
		})
		done <- result{res, err}
	}()
	waitForLockWait(t, conn, "FOR SHARE OF c") // holds chunk 0, waits for chunk 1
	if _, err := tx.Exec(ctx, lockChunk, feChunk0); err != nil {
		t.Fatalf("the other writer was the deadlock victim: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var r result
	select {
	case r = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("ApplyDecisions did not return")
	}
	if r.err != nil {
		t.Fatalf("ApplyDecisions: %v", r.err)
	}
	if len(*waits) != 1 {
		t.Errorf("retries = %d, want 1 (the deadlock must have happened and been retried)", len(*waits))
	}
	if want := sorted(ids...); !slices.Equal(r.res.Accepted, want) || len(r.res.Skipped) != 0 {
		t.Errorf("ApplyDecisions = %+v, want both accepted", r.res)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM finding_events WHERE kind = 'decision'`); n != 2 {
		t.Errorf("%d decision events, want 2 (the batch written once)", n)
	}
}
