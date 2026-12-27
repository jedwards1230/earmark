package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// firstChunkSQL and lastChunkSQL find the chunk at either end of one track.
// Both read a single row through the (transcript_id, chunk_index) index.
const (
	firstChunkSQL = `
	SELECT c.id
	FROM transcript_chunks c
	JOIN transcripts t ON t.id = c.transcript_id
	WHERE t.job_id = $1::uuid
	ORDER BY c.chunk_index
	LIMIT 1
`
	lastChunkSQL = `
	SELECT c.id
	FROM transcript_chunks c
	JOIN transcripts t ON t.id = c.transcript_id
	WHERE t.job_id = $1::uuid
	ORDER BY c.chunk_index DESC
	LIMIT 1
`
)

// EdgeChunkID returns the id of a track's first chunk, or of its last one, so a
// reader can carry on into the next or previous audio file. jobID is the track
// (transcription_jobs.id). It returns "" for a track without chunks: not
// transcribed yet, or not embedded yet.
func (db *DB) EdgeChunkID(ctx context.Context, jobID string, last bool) (string, error) {
	return edgeChunkID(ctx, db.pool, jobID, last)
}

func edgeChunkID(ctx context.Context, q rowScanner, jobID string, last bool) (string, error) {
	sql := firstChunkSQL
	if last {
		sql = lastChunkSQL
	}
	var id string
	err := q.QueryRow(ctx, sql, jobID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("edge chunk of track %s: %w", jobID, err)
	}
	return id, nil
}
