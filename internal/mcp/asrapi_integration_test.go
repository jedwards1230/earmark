package mcp

// Postgres proof of the ASR runner API's status mapping (CONTRACT §2.12.3):
// a request Postgres rejects for its own data is a 422 (permanent — the runner
// must not retry it) that writes nothing, and a complete for a job another
// runner finished is a 409. Skipped unless EARMARK_TEST_DATABASE_URL.

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedASRJob inserts a job with the given status and claimant.
func seedASRJob(t *testing.T, conn *pgx.Conn, sum, status string, claimedBy *string) string {
	t.Helper()
	var id string
	require.NoError(t, conn.QueryRow(context.Background(), `
		INSERT INTO transcription_jobs (file_path, checksum, status, attempts, claimed_by, claimed_at)
		VALUES ('/books/A/' || $1 || '/01.m4b', $1, $2, 1, $3::text,
		        CASE WHEN $3::text IS NULL THEN NULL ELSE now() END)
		RETURNING id::text`, sum, status, claimedBy).Scan(&id))
	return id
}

func countASR(t *testing.T, conn *pgx.Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, conn.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func TestIntegrationASRDataErrors(t *testing.T) {
	d, conn := modelsIntegrationDB(t)
	_, h := asrServer(d)
	r1 := "r1"
	id := seedASRJob(t, conn, "it-nul", "claimed", &r1)
	complete := "/api/v1/asr/jobs/" + id + "/complete"

	// Data Postgres rejects — a lone surrogate escape in segments or asrParams
	// (22P02): 422, nothing written, the claim intact.
	for name, body := range map[string]string{
		"lone surrogate in segments": `{"runner":"r1","language":"en","modelName":"m","durationSeconds":1,
			"segments":[{"text":"a\ud800b"}],"rawText":"ab","metrics":{"runnerHost":"desktop-2"}}`,
		"lone surrogate in asrParams": `{"runner":"r1","language":"en","modelName":"m","durationSeconds":1,
			"segments":[],"rawText":"ab","asrParams":{"k":"\udfff"}}`,
	} {
		w := asrDo(t, h, http.MethodPost, complete, testRunnerToken, body)
		require.Equal(t, http.StatusUnprocessableEntity, w.Code, "%s: %s", name, w.Body)
		assert.Zero(t, countASR(t, conn, `SELECT count(*) FROM transcripts WHERE job_id = $1`, id), name)
		assert.Zero(t, countASR(t, conn, `SELECT count(*) FROM run_metrics WHERE job_id = $1`, id), name)
		assert.Equal(t, 1, countASR(t, conn,
			`SELECT count(*) FROM transcription_jobs WHERE id = $1 AND status = 'claimed' AND claimed_by = 'r1'`, id), name)
	}

	// A NUL in the runner identity on claim: 422, the claim rolled back.
	pending := seedASRJob(t, conn, "it-claim", "pending", nil)
	w := asrDo(t, h, http.MethodPost, "/api/v1/asr/claim", testRunnerToken, `{"runner":"r\u00001"}`)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, 1, countASR(t, conn,
		`SELECT count(*) FROM transcription_jobs WHERE id = $1 AND status = 'pending' AND attempts = 1`, pending))

	// The corrected complete still lands.
	w = asrDo(t, h, http.MethodPost, complete, testRunnerToken,
		`{"runner":"r1","language":"en","modelName":"m","durationSeconds":1,"segments":[],"rawText":"hello"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, countASR(t, conn, `SELECT count(*) FROM transcripts WHERE job_id = $1`, id))
}

// TestIntegrationASRCompleteNUL: a \u0000 in rawText and in a segment word —
// which Postgres text/jsonb cannot store — no longer costs the transcript: 200,
// stored with the NULs dropped.
func TestIntegrationASRCompleteNUL(t *testing.T) {
	d, conn := modelsIntegrationDB(t)
	_, h := asrServer(d)
	r1 := "r1"
	id := seedASRJob(t, conn, "it-nul-ok", "claimed", &r1)
	w := asrDo(t, h, http.MethodPost, "/api/v1/asr/jobs/"+id+"/complete", testRunnerToken,
		`{"runner":"r1","language":"en","modelName":"m","durationSeconds":1,
		  "segments":[{"text":"hello","words":[{"word":"hel\u0000lo","start":0.10}]}],
		  "rawText":"hel\u0000lo","metrics":{"runnerHost":"desktop-2"}}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, decodeBody[asrCompleteResponse](t, w).MetricsWritten)
	var raw, word, start string
	require.NoError(t, conn.QueryRow(context.Background(), `
		SELECT raw_text, segments->0->'words'->0->>'word', segments->0->'words'->0->>'start'
		  FROM transcripts WHERE job_id = $1`, id).Scan(&raw, &word, &start))
	assert.Equal(t, "hello", raw)
	assert.Equal(t, "hello", word)
	assert.Equal(t, "0.10", start)
	assert.Equal(t, 1, countASR(t, conn,
		`SELECT count(*) FROM transcription_jobs WHERE id = $1 AND status = 'done'`, id))
}

func TestIntegrationASRCompleteDoneByAnother(t *testing.T) {
	d, conn := modelsIntegrationDB(t)
	_, h := asrServer(d)
	r1 := "r1"
	id := seedASRJob(t, conn, "it-other", "claimed", &r1)
	complete := "/api/v1/asr/jobs/" + id + "/complete"
	body := func(runner, host string) string {
		return `{"runner":"` + runner + `","language":"en","modelName":"m","durationSeconds":1,
			"segments":[],"rawText":"x","metrics":{"runnerHost":"` + host + `"}}`
	}

	w := asrDo(t, h, http.MethodPost, complete, testRunnerToken, body("r1", "desktop-2"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// Another runner's complete for the finished job: 409, metrics untouched.
	w = asrDo(t, h, http.MethodPost, complete, testRunnerToken, body("r2", "intruder"))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, 1, countASR(t, conn,
		`SELECT count(*) FROM run_metrics WHERE job_id = $1 AND runner_host = 'desktop-2'`, id))

	// The finishing runner's replay: 200 alreadyDone.
	w = asrDo(t, h, http.MethodPost, complete, testRunnerToken, body("r1", "desktop-2"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, decodeBody[asrCompleteResponse](t, w).AlreadyDone)
}

// TestIntegrationASRErrorTextNUL: an error text with a NUL byte (a \u0000
// escape in the JSON) is stored with the NUL dropped, so fail and
// release-transient land (200) instead of a 422 that would leave the job
// claimed until the stale sweep.
func TestIntegrationASRErrorTextNUL(t *testing.T) {
	d, conn := modelsIntegrationDB(t)
	_, h := asrServer(d)
	r1 := "r1"
	const body = `{"runner":"r1","error":"ffmpeg: bad\u0000frame"}`

	failed := seedASRJob(t, conn, "it-fail-nul", "claimed", &r1)
	w := asrDo(t, h, http.MethodPost, "/api/v1/asr/jobs/"+failed+"/fail", testRunnerToken, body)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, decodeBody[asrFailResponse](t, w).Failed)
	assert.Equal(t, 1, countASR(t, conn,
		`SELECT count(*) FROM transcription_jobs WHERE id = $1 AND status = 'failed' AND error = 'ffmpeg: badframe'`, failed))

	released := seedASRJob(t, conn, "it-transient-nul", "claimed", &r1)
	w = asrDo(t, h, http.MethodPost, "/api/v1/asr/jobs/"+released+"/release-transient", testRunnerToken, body)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	st := decodeBody[asrReleaseTransientResponse](t, w).Status
	require.NotNil(t, st)
	assert.Equal(t, "pending", *st)
	assert.Equal(t, 1, countASR(t, conn,
		`SELECT count(*) FROM transcription_jobs WHERE id = $1 AND error = 'ffmpeg: badframe'`, released))
}
