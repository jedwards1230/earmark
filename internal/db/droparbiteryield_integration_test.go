package db

// Postgres proof for migration 00024: runner_control.arbiter_yield(_at) are
// gone on a current schema, the status and runner control reads work without
// them, and Down/Up round-trips (Down re-adds them as 00018 did). Skipped
// unless EARMARK_TEST_DATABASE_URL is set (see migrate_integration_test.go).

import (
	"context"
	"testing"
)

func TestIntegrationDropArbiterYieldColumns(t *testing.T) {
	ctx := context.Background()
	dbURL, d := migratedTestDB(t)
	conn := connect(t, dbURL)

	const cols = `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'runner_control' AND column_name IN ('arbiter_yield', 'arbiter_yield_at')`
	if n := countRows(t, conn, cols); n != 0 {
		t.Fatalf("current schema still has %d arbiter columns", n)
	}
	if _, err := d.GetServiceStatus(ctx); err != nil {
		t.Fatalf("GetServiceStatus: %v", err)
	}
	if _, err := d.RunnerControl(ctx); err != nil {
		t.Fatalf("RunnerControl: %v", err)
	}

	provider := providerFor(t, dbURL)
	if _, err := provider.DownTo(ctx, 23); err != nil {
		t.Fatalf("Down 00024: %v", err)
	}
	if n := countRows(t, conn, cols); n != 2 {
		t.Fatalf("Down: %d arbiter columns, want 2", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM runner_control WHERE id = 1 AND NOT arbiter_yield AND arbiter_yield_at IS NULL`); n != 1 {
		t.Fatal("re-added arbiter_yield must default to false (and arbiter_yield_at NULL) on the existing row")
	}
	if _, err := provider.UpTo(ctx, 24); err != nil {
		t.Fatalf("Up 00024 again: %v", err)
	}
	if n := countRows(t, conn, cols); n != 0 {
		t.Fatalf("Up: %d arbiter columns left, want 0", n)
	}
}
