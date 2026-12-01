package db

import (
	"context"
	"fmt"
)

// What is left of the second-ASR pilot (CONTRACT §1.11, migrations 17 and
// 23): pilot_texts, the pilot text the decide step's spelling pass reads
// (spelling.go), and finding_asr_votes, the votes its audio-vote rung reads
// (audiovote.go). Nothing writes either table any more; a requeue deletes a
// track's rows of both (they cascade from the production transcript).

var pilotRowsForJobsSQL = `
	SELECT count(DISTINCT p.id), count(v.id)
	  FROM transcripts t
	  JOIN pilot_texts p ON p.production_transcript_id = t.id
	  LEFT JOIN finding_asr_votes v ON v.pilot_transcript_id = p.id
	 WHERE t.job_id = ANY($1::uuid[])`

// PilotRowsForJobs counts the pilot texts and asr votes a requeue of these
// jobs would delete: they cascade from the production transcript and are not
// archived (CONTRACT §1.11). An aggregate.
func (db *DB) PilotRowsForJobs(ctx context.Context, jobIDs []string) (texts, votes int64, err error) {
	if len(jobIDs) == 0 {
		return 0, 0, nil
	}
	if err := db.pool.QueryRow(ctx, pilotRowsForJobsSQL, jobIDs).Scan(&texts, &votes); err != nil {
		return 0, 0, fmt.Errorf("pilot rows for jobs: %w", err)
	}
	return texts, votes, nil
}
