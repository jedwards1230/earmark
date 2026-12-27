package db

import (
	"context"
	"testing"
)

// TestIntegrationEdgeChunkID runs both queries against Postgres: the first and
// last chunk of a track by chunk_index, whatever order they were inserted in,
// and nothing for a track without chunks. Skipped unless
// EARMARK_TEST_DATABASE_URL is set (see migrate_integration_test.go).
func TestIntegrationEdgeChunkID(t *testing.T) {
	_, d := migratedTestDB(t)
	ctx := context.Background()
	const path = "/b/Wilde/Dorian/01.m4b"
	transcript := seedBookTrack(t, d, path)
	empty := seedBookTrack(t, d, "/b/Wilde/Dorian/02.m4b")

	ids := map[int]string{}
	for _, index := range []int{1, 2, 0} {
		var id string
		if err := d.pool.QueryRow(ctx, `INSERT INTO transcript_chunks
			(transcript_id, file_path, chunk_index, start_sec, end_sec, text, embedding)
			VALUES ($1, $2, $3::int, $3::int, $3::int, 'text', array_fill(0.1, ARRAY[768])::vector) RETURNING id`,
			transcript, path, index).Scan(&id); err != nil {
			t.Fatalf("seed chunk %d: %v", index, err)
		}
		ids[index] = id
	}

	job := func(transcriptID string) string {
		t.Helper()
		var id string
		if err := d.pool.QueryRow(ctx, `SELECT job_id FROM transcripts WHERE id = $1`, transcriptID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, tc := range []struct {
		name, transcript string
		last             bool
		want             string
	}{
		{"first", transcript, false, ids[0]},
		{"last", transcript, true, ids[2]},
		{"no chunks", empty, false, ""},
	} {
		if got, err := d.EdgeChunkID(ctx, job(tc.transcript), tc.last); err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}
