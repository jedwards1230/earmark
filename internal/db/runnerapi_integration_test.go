package db

// Postgres proofs for the ASR runner API's SQL (runnerapi.go; CONTRACT §2.12
// "ASR runner API", §1.3, §1.4, §1.5): the gated claim, the claim guards, the
// one-transaction complete with its metrics savepoint, and the releases.
// Skipped unless EARMARK_TEST_DATABASE_URL is set (see
// migrate_integration_test.go).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// seedJob inserts a job with the given status/attempts/claimant and a
// created_at offset (older first), returning its id and path.
func seedJob(t *testing.T, d *DB, status string, attempts int, claimedBy *string, age time.Duration) (id, path string) {
	t.Helper()
	sum := "rj-" + uuid.NewString()
	path = "/books/Author/" + sum + "/01.m4b" // one book dir per job
	if err := d.pool.QueryRow(context.Background(), `
		INSERT INTO transcription_jobs (file_path, checksum, status, attempts, claimed_by, claimed_at, created_at)
		VALUES ($1, $2, $3, $4, $5, CASE WHEN $5::text IS NULL THEN NULL ELSE now() END, now() - $6 * interval '1 second')
		RETURNING id::text`, path, sum, status, attempts, claimedBy, age.Seconds()).Scan(&id); err != nil {
		t.Fatalf("seed job: %v", err)
	}
	return id, path
}

type jobRow struct {
	Status    string
	Attempts  int
	ClaimedBy *string
	Error     *string
	Completed bool
}

func readJob(t *testing.T, d *DB, id string) jobRow {
	t.Helper()
	var r jobRow
	if err := d.pool.QueryRow(context.Background(), `
		SELECT status, attempts, claimed_by, error, completed_at IS NOT NULL
		  FROM transcription_jobs WHERE id = $1`, id).Scan(&r.Status, &r.Attempts, &r.ClaimedBy, &r.Error, &r.Completed); err != nil {
		t.Fatalf("read job %s: %v", id, err)
	}
	return r
}

func setControl(t *testing.T, d *DB, sql string, args ...any) {
	t.Helper()
	if _, err := d.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func runLimit(t *testing.T, d *DB) *int {
	t.Helper()
	var n *int
	if err := d.pool.QueryRow(context.Background(), `SELECT run_limit FROM runner_control WHERE id = 1`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIntegrationRunnerClaimGate(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	// Bounded run, empty queue: no claim, no decrement.
	setControl(t, d, `UPDATE runner_control SET run_limit = 2`)
	res, err := d.ClaimJob(ctx, "r1")
	if err != nil || res.Reason != ClaimEmpty || res.Job != nil {
		t.Fatalf("empty queue: %+v, %v", res, err)
	}
	if n := runLimit(t, d); n == nil || *n != 2 {
		t.Fatalf("an empty poll consumed budget: run_limit = %v", n)
	}

	// attempts < 3: a pending job at the cap is never claimed, even if oldest.
	capped, _ := seedJob(t, d, "pending", 3, nil, 3*time.Hour)
	older, olderPath := seedJob(t, d, "pending", 0, nil, 2*time.Hour)
	newer, _ := seedJob(t, d, "pending", 1, nil, time.Hour)

	// Paused: declined, nothing claimed, budget kept.
	setControl(t, d, `UPDATE runner_control SET paused = true`)
	if res, err := d.ClaimJob(ctx, "r1"); err != nil || res.Reason != ClaimPaused || res.Job != nil {
		t.Fatalf("paused: %+v, %v", res, err)
	}
	if readJob(t, d, older).Status != "pending" || *runLimit(t, d) != 2 {
		t.Fatal("a paused gate claimed or spent budget")
	}
	setControl(t, d, `UPDATE runner_control SET paused = false`)

	// Oldest claimable first; the decrement happens only on a claim.
	res, err = d.ClaimJob(ctx, "r1")
	if err != nil || res.Reason != ClaimClaimed || res.Job == nil || res.Job.ID != older || res.Job.FilePath != olderPath {
		t.Fatalf("claim: %+v, %v (want %s)", res, err, older)
	}
	if j := readJob(t, d, older); j.Status != "claimed" || j.Attempts != 1 || j.ClaimedBy == nil || *j.ClaimedBy != "r1" {
		t.Fatalf("claimed row: %+v", j)
	}
	if n := *runLimit(t, d); n != 1 {
		t.Fatalf("run_limit after a claim = %d, want 1", n)
	}
	// Each later claim here is another runner: r1 still holds `older`, so its
	// next claim would resume it (TestIntegrationRunnerClaimResume).
	if res, _ = d.ClaimJob(ctx, "r2"); res.Job == nil || res.Job.ID != newer {
		t.Fatalf("second claim: %+v, want %s", res, newer)
	}
	if n := *runLimit(t, d); n != 0 {
		t.Fatalf("run_limit = %d, want 0", n)
	}

	// Spent budget: declined.
	seedJob(t, d, "pending", 0, nil, 0)
	if res, err := d.ClaimJob(ctx, "r3"); err != nil || res.Reason != ClaimRunLimit || res.Job != nil {
		t.Fatalf("run_limit 0: %+v, %v", res, err)
	}

	// Unlimited: claims without touching run_limit.
	setControl(t, d, `UPDATE runner_control SET run_limit = NULL`)
	if res, err := d.ClaimJob(ctx, "r3"); err != nil || res.Job == nil {
		t.Fatalf("unlimited: %+v, %v", res, err)
	}
	if n := runLimit(t, d); n != nil {
		t.Fatalf("unlimited run_limit became %d", *n)
	}
	if j := readJob(t, d, capped); j.Status != "pending" || j.Attempts != 3 {
		t.Fatalf("the capped job was touched: %+v", j)
	}

	// A missing control row is not paused and unlimited.
	setControl(t, d, `DELETE FROM runner_control`)
	seedJob(t, d, "pending", 0, nil, 0)
	if res, err := d.ClaimJob(ctx, "r4"); err != nil || res.Reason != ClaimClaimed || res.Resumed {
		t.Fatalf("missing control row: %+v, %v", res, err)
	}
}

// TestIntegrationRunnerClaimSkipLocked: a claimer never blocks on, or takes, a
// row another transaction holds, and concurrent claimers get different jobs.
func TestIntegrationRunnerClaimSkipLocked(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	a, _ := seedJob(t, d, "pending", 0, nil, 2*time.Hour)
	b, _ := seedJob(t, d, "pending", 0, nil, time.Hour)

	// Another claimer holds the oldest row mid-claim (no control lock: an
	// ungated claim, as the runner's degrade path did).
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM transcription_jobs WHERE id = $1 FOR UPDATE`, a); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	res, err := d.ClaimJob(cctx, "r2")
	cancel()
	_ = tx.Rollback(ctx)
	if err != nil || res.Job == nil || res.Job.ID != b {
		t.Fatalf("with %s locked: %+v, %v (want %s, without blocking)", a, res, err, b)
	}

	// Concurrent claimers: every job once, never twice.
	for range 6 {
		seedJob(t, d, "pending", 0, nil, 0)
	}
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		ids = map[string]string{}
	)
	for i := range 8 {
		wg.Add(1)
		go func(runner string) {
			defer wg.Done()
			res, err := d.ClaimJob(ctx, runner)
			if err != nil {
				t.Errorf("claim %s: %v", runner, err)
				return
			}
			if res.Job == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if prev, dup := ids[res.Job.ID]; dup {
				t.Errorf("job %s claimed by %s and %s", res.Job.ID, prev, runner)
			}
			ids[res.Job.ID] = runner
		}(string(rune('a' + i)))
	}
	wg.Wait()
	if len(ids) != 7 { // a + the six new ones
		t.Fatalf("claimed %d distinct jobs, want 7: %v", len(ids), ids)
	}
}

// TestIntegrationRunnerClaimResume: a claim whose response was lost leaves
// the job claimed by the caller; the caller's next claim hands that same job
// back (attempts + 1, resumed) without spending run_limit again. On its last
// attempt it is failed instead and the claim moves on; paused leaves it
// alone; another runner's claim is never touched (CONTRACT §1.3 "Claim
// recovery").
func TestIntegrationRunnerClaimResume(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	setControl(t, d, `UPDATE runner_control SET run_limit = 2`)
	first, _ := seedJob(t, d, "pending", 0, nil, 3*time.Hour)
	second, _ := seedJob(t, d, "pending", 0, nil, 2*time.Hour)
	other, _ := seedJob(t, d, "claimed", 1, ptr("r2"), 4*time.Hour)

	// The first claim commits; pretend its response was lost.
	res, err := d.ClaimJob(ctx, "r1")
	if err != nil || res.Job == nil || res.Job.ID != first || res.Resumed {
		t.Fatalf("first claim: %+v, %v", res, err)
	}
	if n := *runLimit(t, d); n != 1 {
		t.Fatalf("run_limit after the first claim = %d, want 1", n)
	}

	// The retry: the same job, resumed, attempts 2, no second decrement.
	res, err = d.ClaimJob(ctx, "r1")
	if err != nil || res.Reason != ClaimClaimed || !res.Resumed || res.Job == nil || res.Job.ID != first {
		t.Fatalf("re-claim: %+v, %v (want %s resumed)", res, err, first)
	}
	if j := readJob(t, d, first); j.Status != "claimed" || j.Attempts != 2 || *j.ClaimedBy != "r1" {
		t.Fatalf("resumed row: %+v", j)
	}
	if n := *runLimit(t, d); n != 1 {
		t.Fatalf("a resume spent budget: run_limit = %d, want 1", n)
	}
	if j := readJob(t, d, second); j.Status != "pending" || j.Attempts != 0 {
		t.Fatalf("a resume also claimed another job: %+v", j)
	}

	// Paused: nothing handed out, the orphan left as it is.
	setControl(t, d, `UPDATE runner_control SET paused = true`)
	if res, err := d.ClaimJob(ctx, "r1"); err != nil || res.Reason != ClaimPaused || res.Job != nil {
		t.Fatalf("paused: %+v, %v", res, err)
	}
	if j := readJob(t, d, first); j.Status != "claimed" || j.Attempts != 2 {
		t.Fatalf("paused touched the orphan: %+v", j)
	}
	setControl(t, d, `UPDATE runner_control SET paused = false`)

	// A spent budget does not block a resume: its run was already paid for.
	setControl(t, d, `UPDATE runner_control SET run_limit = 0`)
	res, err = d.ClaimJob(ctx, "r1")
	if err != nil || !res.Resumed || res.Job == nil || res.Job.ID != first {
		t.Fatalf("resume at run_limit 0: %+v, %v", res, err)
	}
	if j := readJob(t, d, first); j.Attempts != 3 {
		t.Fatalf("attempts after the second resume = %d, want 3", j.Attempts)
	}
	setControl(t, d, `UPDATE runner_control SET run_limit = 1`)

	// At the cap: the orphan fails, and the claim moves on to the next job.
	res, err = d.ClaimJob(ctx, "r1")
	if err != nil || res.Resumed || res.Job == nil || res.Job.ID != second {
		t.Fatalf("claim past a capped orphan: %+v, %v (want %s)", res, err, second)
	}
	if j := readJob(t, d, first); j.Status != "failed" || j.Error == nil || *j.Error != ClaimOrphanFailedError {
		t.Fatalf("capped orphan: %+v", j)
	}
	if n := *runLimit(t, d); n != 0 {
		t.Fatalf("run_limit after the new claim = %d, want 0", n)
	}

	// Another runner's claim was never a candidate.
	if j := readJob(t, d, other); j.Status != "claimed" || j.Attempts != 1 || *j.ClaimedBy != "r2" {
		t.Fatalf("another runner's claim was touched: %+v", j)
	}

	// A capped orphan with the budget spent: failed, then run_limit.
	setControl(t, d, `UPDATE transcription_jobs SET attempts = 3 WHERE id = $1`, second)
	seedJob(t, d, "pending", 0, nil, 0)
	if res, err := d.ClaimJob(ctx, "r1"); err != nil || res.Reason != ClaimRunLimit || res.Job != nil {
		t.Fatalf("capped orphan, run_limit 0: %+v, %v", res, err)
	}
	if j := readJob(t, d, second); j.Status != "failed" {
		t.Fatalf("the capped orphan's failure was not committed: %+v", j)
	}
}

func TestIntegrationRunnerClaimBiasTerms(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	_, p := seedJob(t, d, "pending", 0, nil, time.Hour)
	dir := p[:strings.LastIndex(p, "/")]
	setControl(t, d, `INSERT INTO book_metadata (book_dir, bias_terms) VALUES ($1, $2)`,
		dir, []string{"Muad'Dib", " Chani ", ""})
	res, err := d.ClaimJob(ctx, "r1")
	if err != nil || res.Job == nil {
		t.Fatalf("claim: %+v, %v", res, err)
	}
	if got := res.Job.BiasTerms; len(got) != 3 || got[0] != "Muad'Dib" || got[1] != " Chani " || got[2] != "" {
		t.Fatalf("bias terms not as stored: %q", got)
	}

	// No row, and a NULL column: nil.
	seedJob(t, d, "pending", 0, nil, 0)
	if res, _ := d.ClaimJob(ctx, "r2"); res.Job == nil || res.Job.BiasTerms != nil {
		t.Fatalf("no book_metadata row: %+v", res.Job)
	}
	_, p3 := seedJob(t, d, "pending", 0, nil, -time.Hour)
	setControl(t, d, `INSERT INTO book_metadata (book_dir) VALUES ($1) ON CONFLICT DO NOTHING`, p3[:strings.LastIndex(p3, "/")])
	if res, _ := d.ClaimJob(ctx, "r3"); res.Job == nil || res.Job.BiasTerms != nil {
		t.Fatalf("NULL bias_terms: %+v", res.Job)
	}
}

// TestIntegrationRunnerClaimLexicon: the claim carries the book's current
// (newest) lexicon, its id and stored terms; none without one.
func TestIntegrationRunnerClaimLexicon(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	_, p := seedJob(t, d, "pending", 0, nil, time.Hour)
	dir := p[:strings.LastIndex(p, "/")]
	storeLexicon(t, d, dir, "m1")
	cur := storeLexicon(t, d, dir, "m2")
	res, err := d.ClaimJob(ctx, "r1")
	if err != nil || res.Job == nil {
		t.Fatalf("claim: %+v, %v", res, err)
	}
	if l := res.Job.Lexicon; l == nil || l.ID != cur || !strings.Contains(string(l.Terms), "Juss") {
		t.Fatalf("claim lexicon = %+v, want the current one (%d)", l, cur)
	}
	seedJob(t, d, "pending", 0, nil, 0)
	if res, _ := d.ClaimJob(ctx, "r2"); res.Job == nil || res.Job.Lexicon != nil {
		t.Fatalf("a book without a lexicon: %+v", res.Job)
	}
}

// TestIntegrationRunnerCompleteLexicon: lexicon_id is stored when it is the
// book's current lexicon, and NULL — never a refusal — when it is absent, an
// older lexicon, another book's or unknown.
func TestIntegrationRunnerCompleteLexicon(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	stored := func(id string) *int64 {
		t.Helper()
		var v *int64
		if err := d.pool.QueryRow(ctx, `SELECT lexicon_id FROM transcripts WHERE job_id = $1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	seed := func() (string, string) {
		t.Helper()
		id, p := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
		return id, p[:strings.LastIndex(p, "/")]
	}
	other := storeLexicon(t, d, "/books/Other", "m")

	// An older lexicon of the same book is kept (regenerated mid-job: the
	// transcript records the lexicon it was made with) and coverage still
	// counts it stale against the current one; anything else is NULL.
	for _, tc := range []struct {
		name  string
		pick  func(old, cur int64) *int64
		want  func(old, cur int64) *int64
		stale int64
	}{
		{"current", func(_, cur int64) *int64 { return &cur }, func(_, cur int64) *int64 { return &cur }, 0},
		{"absent", func(_, _ int64) *int64 { return nil }, func(_, _ int64) *int64 { return nil }, 1},
		{"an older lexicon", func(old, _ int64) *int64 { return &old }, func(old, _ int64) *int64 { return &old }, 1},
		{"another book's", func(_, _ int64) *int64 { return &other }, func(_, _ int64) *int64 { return nil }, 1},
		{"unknown", func(_, _ int64) *int64 { return ptr(int64(1 << 40)) }, func(_, _ int64) *int64 { return nil }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, dir := seed()
			old := storeLexicon(t, d, dir, "m1")
			cur := storeLexicon(t, d, dir, "m2")
			r := sampleResult("r1")
			r.LexiconID = tc.pick(old, cur)
			if _, err := d.CompleteJob(ctx, id, r); err != nil {
				t.Fatalf("complete: %v", err)
			}
			got, want := stored(id), tc.want(old, cur)
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Errorf("lexicon_id = %v, want %v", got, want)
			}
			cov, err := d.LexiconCoverage(ctx, dir, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(cov.List) != 1 || cov.List[0].Stale != tc.stale {
				t.Errorf("coverage %+v, want %d stale", cov.List, tc.stale)
			}
			if j := readJob(t, d, id); j.Status != "done" {
				t.Errorf("job %+v, want done", j)
			}
		})
	}
	// A book with no lexicon at all: NULL.
	id, _ := seed()
	r := sampleResult("r1")
	r.LexiconID = &other
	if _, err := d.CompleteJob(ctx, id, r); err != nil {
		t.Fatal(err)
	}
	if v := stored(id); v != nil {
		t.Errorf("a book without a lexicon stored lexicon_id %d", *v)
	}
}

func TestIntegrationRunnerJobHeartbeatGuard(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	setControl(t, d, `UPDATE transcription_jobs SET updated_at = now() - interval '1 hour' WHERE id = $1`, id)

	if ok, err := d.JobHeartbeat(ctx, id, "r1"); err != nil || !ok {
		t.Fatalf("own claim: %v, %v", ok, err)
	}
	var fresh bool
	_ = d.pool.QueryRow(ctx, `SELECT updated_at > now() - interval '1 minute' FROM transcription_jobs WHERE id = $1`, id).Scan(&fresh)
	if !fresh {
		t.Fatal("heartbeat did not stamp updated_at")
	}
	if ok, err := d.JobHeartbeat(ctx, id, "r2"); err != nil || ok {
		t.Fatalf("another runner's claim: %v, %v (want lost)", ok, err)
	}
	if ok, _ := d.ReleaseJob(ctx, id, "r1"); !ok {
		t.Fatal("release")
	}
	if ok, err := d.JobHeartbeat(ctx, id, "r1"); err != nil || ok {
		t.Fatalf("after release: %v, %v (want lost)", ok, err)
	}
}

func sampleResult(runner string) TranscriptResult {
	return TranscriptResult{
		Runner: runner, Language: "en", DurationSeconds: 61.5, SpeakerCount: ptr(2),
		Segments: []byte(`[{"id":0,"start":0,"end":1.5,"text":"hello","speaker":null,"words":[]}]`),
		RawText:  "hello", ModelName: "nvidia/parakeet-tdt-0.6b-v3",
		EmbeddedASIN: ptr("B0TEST"), ASRModelSHA256: ptr("abc"), ASRRunnerVersion: ptr("v1.0.0"),
		ASRParams: []byte(`{"beam":4}`),
		Metrics: &RunnerMetrics{
			AudioBytes: ptr(int64(1234)), AudioChannels: ptr(int64(2)), AudioCodec: ptr("aac"),
			TranscribeStartedAt:  ptr("2026-11-30T10:00:00Z"),
			TranscribeFinishedAt: ptr("2026-11-30T10:05:00+01:00"),
			ASRModel:             ptr("nvidia/parakeet-tdt-0.6b-v3"), RunnerHost: ptr("gpu-1"),
			Chunked: ptr(true), WordCount: ptr(int64(1)),
			CapsApplied: []byte(`{"word_timestamps":true}`), MeanWordConfidence: ptr(0.9),
		},
	}
}

func countTranscripts(t *testing.T, d *DB, jobID string) int {
	t.Helper()
	return countRowsPool(t, d, `SELECT count(*) FROM transcripts WHERE job_id = $1`, jobID)
}

func TestIntegrationRunnerComplete(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, path := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	setControl(t, d, `UPDATE transcription_jobs SET error = 'old' WHERE id = $1`, id)

	res, err := d.CompleteJob(ctx, id, sampleResult("r1"))
	if err != nil || res.AlreadyDone || !res.MetricsWritten {
		t.Fatalf("complete: %+v, %v", res, err)
	}
	if j := readJob(t, d, id); j.Status != "done" || j.Error != nil || !j.Completed {
		t.Fatalf("job after complete: %+v", j)
	}
	var (
		fp, sum, segs, params, asin string
		dur                         float64
		speakers                    int
	)
	if err := d.pool.QueryRow(ctx, `
		SELECT t.file_path, t.checksum, t.segments::text, t.asr_params::text, t.embedded_asin,
		       t.duration_seconds, t.speaker_count
		  FROM transcripts t WHERE t.job_id = $1`, id).Scan(&fp, &sum, &segs, &params, &asin, &dur, &speakers); err != nil {
		t.Fatal(err)
	}
	if fp != path || !strings.HasPrefix(sum, "rj-") || asin != "B0TEST" || dur != 61.5 || speakers != 2 ||
		!strings.Contains(segs, `"hello"`) || params != `{"beam": 4}` {
		t.Fatalf("transcript row: %s %s %s %s %s %v %d", fp, sum, segs, params, asin, dur, speakers)
	}
	var (
		bytes    int64
		host     string
		caps     string
		started  time.Time
		finished time.Time
	)
	if err := d.pool.QueryRow(ctx, `
		SELECT audio_bytes, runner_host, caps_applied::text, transcribe_started_at, transcribe_finished_at
		  FROM run_metrics WHERE job_id = $1`, id).Scan(&bytes, &host, &caps, &started, &finished); err != nil {
		t.Fatalf("run_metrics row: %v", err)
	}
	if bytes != 1234 || host != "gpu-1" || caps != `{"word_timestamps": true}` ||
		!started.Equal(time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)) ||
		!finished.Equal(time.Date(2026, 11, 30, 9, 5, 0, 0, time.UTC)) {
		t.Fatalf("run_metrics: %d %s %s %v %v", bytes, host, caps, started, finished)
	}

	// Replay after done: success, nothing re-written, metrics upserted again.
	again := sampleResult("r1")
	again.RawText = "different"
	again.Metrics.RunnerHost = ptr("gpu-1b")
	res, err = d.CompleteJob(ctx, id, again)
	if err != nil || !res.AlreadyDone || !res.MetricsWritten {
		t.Fatalf("replay: %+v, %v", res, err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM transcripts WHERE job_id = $1 AND raw_text = 'hello'`, id); n != 1 {
		t.Fatal("a replay rewrote the transcript")
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM run_metrics WHERE job_id = $1 AND runner_host = 'gpu-1b'`, id); n != 1 {
		t.Fatal("a replay did not upsert the metrics")
	}
}

func TestIntegrationRunnerCompleteClaimLost(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	for name, seed := range map[string]func() string{
		"claimed by another runner": func() string { id, _ := seedJob(t, d, "claimed", 1, ptr("r2"), 0); return id },
		"re-pended by the sweep":    func() string { id, _ := seedJob(t, d, "pending", 1, nil, 0); return id },
		"failed":                    func() string { id, _ := seedJob(t, d, "failed", 3, ptr("r1"), 0); return id },
		"done by another runner":    func() string { id, _ := seedJob(t, d, "done", 1, ptr("r2"), 0); return id },
		"done with no claimant":     func() string { id, _ := seedJob(t, d, "done", 1, nil, 0); return id },
		"unknown job":               func() string { return uuid.NewString() },
	} {
		t.Run(name, func(t *testing.T) {
			id := seed()
			_, err := d.CompleteJob(ctx, id, sampleResult("r1"))
			if !errors.Is(err, ErrClaimLost) {
				t.Fatalf("err = %v, want ErrClaimLost", err)
			}
			if n := countTranscripts(t, d, id); n != 0 {
				t.Fatalf("a lost claim wrote %d transcript rows", n)
			}
			if n := countRowsPool(t, d, `SELECT count(*) FROM run_metrics WHERE job_id::text = $1`, id); n != 0 {
				t.Fatal("a lost claim wrote run_metrics")
			}
		})
	}
}

// TestIntegrationRunnerCompleteDoneByAnother: a replay is alreadyDone only for
// the runner whose claim finished the job. A job another runner finished is a
// lost claim (409), and that runner's run_metrics are left alone.
func TestIntegrationRunnerCompleteDoneByAnother(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	if res, err := d.CompleteJob(ctx, id, sampleResult("r1")); err != nil || res.AlreadyDone {
		t.Fatalf("complete: %+v, %v", res, err)
	}

	other := sampleResult("r2")
	other.Metrics.RunnerHost = ptr("intruder")
	if _, err := d.CompleteJob(ctx, id, other); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("another runner's replay: err = %v, want ErrClaimLost", err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM run_metrics WHERE job_id = $1 AND runner_host = 'gpu-1'`, id); n != 1 {
		t.Fatal("another runner's replay overwrote the metrics")
	}

	// The finishing runner's own replay is still alreadyDone.
	if res, err := d.CompleteJob(ctx, id, sampleResult("r1")); err != nil || !res.AlreadyDone {
		t.Fatalf("own replay: %+v, %v", res, err)
	}
}

// TestIntegrationRunnerCompleteDataError: Postgres rejecting the request's own
// data (invalid UTF-8 in text: 22021; a lone surrogate escape in jsonb: 22P02)
// is a data error — the 422 the runner does not retry — and nothing is
// written: the job is still claimed by the caller, so a corrected request can
// complete it. (A NUL is no longer one: TestIntegrationRunnerCompleteNUL.)
func TestIntegrationRunnerCompleteDataError(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)

	utf := sampleResult("r1")
	utf.RawText = "hel\xfflo"
	sur := sampleResult("r1")
	sur.Segments = []byte(`[{"id":0,"start":0,"end":1,"text":"a\ud800b"}]`)
	for name, tc := range map[string]struct {
		r    TranscriptResult
		code string
	}{"invalid UTF-8 in raw_text": {utf, "22021"}, "lone surrogate in segments": {sur, "22P02"}} {
		_, err := d.CompleteJob(ctx, id, tc.r)
		if code, ok := IsDataError(err); !ok || code != tc.code {
			t.Fatalf("%s: err = %v (sqlstate %q), want a %s data error", name, err, code, tc.code)
		}
		if n := countTranscripts(t, d, id); n != 0 {
			t.Fatalf("%s: wrote %d transcript rows", name, n)
		}
		if j := readJob(t, d, id); j.Status != "claimed" || j.ClaimedBy == nil || *j.ClaimedBy != "r1" {
			t.Fatalf("%s: job after a rejected complete: %+v", name, j)
		}
	}
	if res, err := d.CompleteJob(ctx, id, sampleResult("r1")); err != nil || res.AlreadyDone {
		t.Fatalf("the corrected complete: %+v, %v", res, err)
	}
}

// TestIntegrationRunnerCompleteNUL: a NUL — a raw byte in rawText, a \u0000
// escape in a segment word, in a segment key, in asrParams and in the metrics —
// no longer costs the transcript: the complete lands with every NUL dropped
// and the rest stored as sent (numbers keep their text).
func TestIntegrationRunnerCompleteNUL(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)

	r := sampleResult("r1")
	r.RawText = "hel\x00lo world"
	r.Language = "e\x00n"
	r.Segments = []byte(`[{"id":0,"start":0.10,"end":1.5,"text":"hello world",` +
		`"words":[{"word":"hel\u0000lo","start":0.10,"end":0.5},{"wo\u0000rd":"world","start":0.6,"end":1.5}]}]`)
	r.ASRParams = []byte(`{"beam":4,"note":"\u0000"}`)
	r.Metrics.RunnerHost = ptr("gpu\x00-1")
	r.Metrics.CapsApplied = []byte(`{"word_timestamps\u0000":true}`)

	res, err := d.CompleteJob(ctx, id, r)
	if err != nil || res.AlreadyDone || !res.MetricsWritten {
		t.Fatalf("complete with NULs: %+v, %v", res, err)
	}
	if j := readJob(t, d, id); j.Status != "done" {
		t.Fatalf("job after complete: %+v", j)
	}
	var raw, lang, word0, word1Key, start, params, host, caps string
	if err := d.pool.QueryRow(ctx, `
		SELECT t.raw_text, t.language,
		       t.segments->0->'words'->0->>'word',
		       (SELECT string_agg(k, ',') FROM jsonb_object_keys(t.segments->0->'words'->1) k WHERE k LIKE 'wo%'),
		       t.segments->0->>'start', t.asr_params::text, m.runner_host, m.caps_applied::text
		  FROM transcripts t JOIN run_metrics m USING (job_id) WHERE t.job_id = $1`, id).Scan(
		&raw, &lang, &word0, &word1Key, &start, &params, &host, &caps); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ got, want string }{
		"raw_text": {raw, "hello world"}, "language": {lang, "en"}, "segment word": {word0, "hello"},
		"segment key": {word1Key, "word"}, "number text": {start, "0.10"},
		"asr_params": {params, `{"beam": 4, "note": ""}`}, "runner_host": {host, "gpu-1"},
		"caps_applied": {caps, `{"word_timestamps": true}`},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", name, tc.got, tc.want)
		}
	}
}

// TestIntegrationRunnerCompleteASRGuard: the drop guard's outcome (CONTRACT
// §2.22) lands in run_metrics.asr_guard; a value that is not an object fails
// only the metrics write (the column's CHECK), never the transcript.
func TestIntegrationRunnerCompleteASRGuard(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	r := sampleResult("r1")
	r.Metrics.ASRGuard = []byte(`{"outcome":"fallback","version":"drop_guard@v1","reason":"no_lexicon"}`)
	if res, err := d.CompleteJob(ctx, id, r); err != nil || !res.MetricsWritten {
		t.Fatalf("complete: %+v, %v", res, err)
	}
	var reason string
	if err := d.pool.QueryRow(ctx, `SELECT asr_guard->>'reason' FROM run_metrics WHERE job_id = $1`, id).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "no_lexicon" {
		t.Errorf("asr_guard reason = %q", reason)
	}

	id2, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	r = sampleResult("r1")
	r.Metrics.ASRGuard = []byte(`["not", "an", "object"]`)
	if res, err := d.CompleteJob(ctx, id2, r); err != nil || res.MetricsWritten || countTranscripts(t, d, id2) != 1 {
		t.Fatalf("array guard: %+v, %v (want done without metrics)", res, err)
	}

	id3, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	if res, err := d.CompleteJob(ctx, id3, sampleResult("r1")); err != nil || !res.MetricsWritten {
		t.Fatalf("no guard: %+v, %v", res, err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM run_metrics WHERE job_id = $1 AND asr_guard IS NULL`, id3); n != 1 {
		t.Fatal("a runner without the flag must store NULL")
	}
}

// TestIntegrationRunnerCompleteMetricsFailure: a metrics write that fails
// rolls back to its savepoint and never undoes the transcript.
func TestIntegrationRunnerCompleteMetricsFailure(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	r := sampleResult("r1")
	r.Metrics.TranscribeStartedAt = ptr("not-a-time")

	res, err := d.CompleteJob(ctx, id, r)
	if err != nil || res.MetricsWritten || res.AlreadyDone {
		t.Fatalf("complete: %+v, %v (want done without metrics)", res, err)
	}
	if j := readJob(t, d, id); j.Status != "done" {
		t.Fatalf("job: %+v", j)
	}
	if n := countTranscripts(t, d, id); n != 1 {
		t.Fatalf("transcript rows = %d, want 1", n)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM run_metrics WHERE job_id = $1`, id); n != 0 {
		t.Fatalf("a failed metrics write left %d rows", n)
	}

	// Out-of-range integer: same.
	id2, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	r = sampleResult("r1")
	r.Metrics.AudioChannels = ptr(int64(1) << 40)
	if res, err := d.CompleteJob(ctx, id2, r); err != nil || res.MetricsWritten || countTranscripts(t, d, id2) != 1 {
		t.Fatalf("overflow: %+v, %v", res, err)
	}

	// No metrics at all: done, nothing written.
	id3, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	r = sampleResult("r1")
	r.Metrics, r.ASRParams = nil, nil
	if res, err := d.CompleteJob(ctx, id3, r); err != nil || res.MetricsWritten {
		t.Fatalf("no metrics: %+v, %v", res, err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM transcripts WHERE job_id = $1 AND asr_params IS NULL`, id3); n != 1 {
		t.Fatal("nil asr_params must store NULL")
	}
}

func TestIntegrationRunnerReleases(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	// Release refunds the attempt.
	id, _ := seedJob(t, d, "claimed", 2, ptr("r1"), 0)
	if ok, err := d.ReleaseJob(ctx, id, "r2"); err != nil || ok {
		t.Fatalf("another runner's release: %v, %v", ok, err)
	}
	if ok, err := d.ReleaseJob(ctx, id, "r1"); err != nil || !ok {
		t.Fatalf("release: %v, %v", ok, err)
	}
	if j := readJob(t, d, id); j.Status != "pending" || j.Attempts != 1 || j.ClaimedBy != nil {
		t.Fatalf("released: %+v", j)
	}
	zero, _ := seedJob(t, d, "claimed", 0, ptr("r1"), 0)
	if _, err := d.ReleaseJob(ctx, zero, "r1"); err != nil || readJob(t, d, zero).Attempts != 0 {
		t.Fatal("refund must floor at 0")
	}

	// Transient release: pending with the attempt kept, failed at the cap.
	long := strings.Repeat("é", RunnerMaxErrorLen+50)
	below, _ := seedJob(t, d, "claimed", 2, ptr("r1"), 0)
	st, err := d.ReleaseJobTransient(ctx, below, "r1", long)
	if err != nil || st == nil || *st != "pending" {
		t.Fatalf("transient below cap: %v, %v", st, err)
	}
	if j := readJob(t, d, below); j.Attempts != 2 || j.ClaimedBy != nil || j.Error == nil ||
		len([]rune(*j.Error)) != RunnerMaxErrorLen {
		t.Fatalf("transient below cap row: %+v", j)
	}
	at, _ := seedJob(t, d, "claimed", 3, ptr("r1"), 0)
	st, err = d.ReleaseJobTransient(ctx, at, "r1", "smb timeout")
	if err != nil || st == nil || *st != "failed" {
		t.Fatalf("transient at cap: %v, %v", st, err)
	}
	if j := readJob(t, d, at); j.ClaimedBy == nil || *j.ClaimedBy != "r1" || j.Error == nil ||
		*j.Error != "max attempts reached; last transient error: smb timeout" {
		t.Fatalf("transient at cap row: %+v", j)
	}
	if st, err := d.ReleaseJobTransient(ctx, at, "r1", "again"); err != nil || st != nil {
		t.Fatalf("not claimed: %v, %v (want nil)", st, err)
	}

	// Fail.
	f, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	if ok, err := d.FailJob(ctx, f, "r2", "x"); err != nil || ok {
		t.Fatalf("another runner's fail: %v, %v", ok, err)
	}
	if ok, err := d.FailJob(ctx, f, "r1", long); err != nil || !ok {
		t.Fatalf("fail: %v, %v", ok, err)
	}
	if j := readJob(t, d, f); j.Status != "failed" || j.Error == nil || len([]rune(*j.Error)) != RunnerMaxErrorLen {
		t.Fatalf("failed row: %+v", j)
	}

	// Status.
	if s, err := d.JobStatus(ctx, f); err != nil || s != "failed" {
		t.Fatalf("status: %q, %v", s, err)
	}
	if _, err := d.JobStatus(ctx, uuid.NewString()); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("unknown job: %v", err)
	}
}

// TestIntegrationRunnerErrorTextNUL: an error text carrying a NUL byte —
// which Postgres text rejects (22021) — is stored with the NUL dropped by
// every runner error write, so a fail lands instead of leaving the job
// claimed behind a 422.
func TestIntegrationRunnerErrorTextNUL(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	const msg = "ffmpeg: bad\x00frame"

	f, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	if ok, err := d.FailJob(ctx, f, "r1", msg); err != nil || !ok {
		t.Fatalf("fail with a NUL: %v, %v", ok, err)
	}
	if j := readJob(t, d, f); j.Status != "failed" || j.Error == nil || *j.Error != "ffmpeg: badframe" {
		t.Fatalf("failed row: %+v", j)
	}

	tr, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	if st, err := d.ReleaseJobTransient(ctx, tr, "r1", msg); err != nil || st == nil || *st != "pending" {
		t.Fatalf("transient release with a NUL: %v, %v", st, err)
	}
	if j := readJob(t, d, tr); j.Error == nil || *j.Error != "ffmpeg: badframe" {
		t.Fatalf("transient row: %+v", j)
	}

	setControl(t, d, `INSERT INTO runner_control (id) VALUES (1) ON CONFLICT (id) DO NOTHING`)
	m := msg
	if _, err := d.SetRunnerUpdateState(ctx, "failed", &m, nil); err != nil {
		t.Fatalf("update state with a NUL: %v", err)
	}
	var stored *string
	if err := d.pool.QueryRow(ctx, `SELECT runner_update_error FROM runner_control WHERE id = 1`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == nil || *stored != "ffmpeg: badframe" {
		t.Fatalf("runner_update_error = %v", stored)
	}
}

// TestIntegrationRunnerCompleteReplayLocksJob: a replay's done-check and its
// metrics write hold the job row lock together, so a requeue committing in
// between cannot be followed by the replay recreating the requeued job's
// metrics. The test's transaction plays the requeue: it locks the done job,
// the replay blocks on that lock, the "requeue" re-pends the job and deletes
// its run_metrics, commits — and the replay then finds the claim gone (409),
// writing nothing.
func TestIntegrationRunnerCompleteReplayLocksJob(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	id, _ := seedJob(t, d, "claimed", 1, ptr("r1"), 0)
	if res, err := d.CompleteJob(ctx, id, sampleResult("r1")); err != nil || res.AlreadyDone {
		t.Fatalf("complete: %+v, %v", res, err)
	}

	requeue, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = requeue.Rollback(ctx) }()
	if _, err := requeue.Exec(ctx, `
		UPDATE transcription_jobs SET status = 'pending', claimed_by = NULL, claimed_at = NULL
		 WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		res CompleteResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		replay := sampleResult("r1")
		replay.Metrics.RunnerHost = ptr("stale-replay")
		res, err := d.CompleteJob(ctx, id, replay)
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		t.Fatalf("the replay did not wait for the job row lock: %+v, %v", o.res, o.err)
	case <-time.After(300 * time.Millisecond):
	}

	if _, err := requeue.Exec(ctx, `DELETE FROM run_metrics WHERE job_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := requeue.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var o outcome
	select {
	case o = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the replay never returned")
	}
	if !errors.Is(o.err, ErrClaimLost) {
		t.Fatalf("replay after a requeue: %+v, %v (want ErrClaimLost)", o.res, o.err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM run_metrics WHERE job_id = $1`, id); n != 0 {
		t.Fatalf("the replay recreated %d run_metrics rows for a requeued job", n)
	}
}

func TestIntegrationRunnerControlRead(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()

	st, err := d.RunnerControl(ctx)
	if err != nil || st.Paused || st.RunLimit != nil || st.Phase != PhaseIdle ||
		st.GPUParked != nil || st.HeartbeatAgeSeconds != nil || st.RunnerVersion != nil || st.PendingWork {
		t.Fatalf("fresh: %+v, %v", st, err)
	}

	if err := d.RunnerHeartbeat(ctx, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetRunnerGPUParked(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetRunnerUpdateState(ctx, "failed", ptr(strings.Repeat("x", 3000)), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetRunnerUpdateState(ctx, "requested", nil, nil); err == nil {
		t.Fatal("the runner must not write 'requested'")
	}
	setControl(t, d, `UPDATE runner_control SET paused = true, run_limit = 4, phase = 'analyze',
		desired_runner_version = 'v2'`)
	capped, _ := seedJob(t, d, "pending", 3, nil, 0)
	if st, _ = d.RunnerControl(ctx); st.PendingWork {
		t.Fatal("a pending job at the attempt cap is not claimable work")
	}
	_ = capped
	seedJob(t, d, "pending", 2, nil, 0)

	st, err = d.RunnerControl(ctx)
	if err != nil || !st.Paused || st.RunLimit == nil || *st.RunLimit != 4 || st.Phase != PhaseAnalyze ||
		st.GPUParked == nil || !*st.GPUParked ||
		st.RunnerVersion == nil || *st.RunnerVersion != "v1.2.3" || st.DesiredRunnerVersion == nil ||
		st.RunnerUpdateState == nil || *st.RunnerUpdateState != "failed" || !st.PendingWork ||
		st.HeartbeatAgeSeconds == nil || *st.HeartbeatAgeSeconds < 0 || *st.HeartbeatAgeSeconds > 60 {
		t.Fatalf("after writes: %+v, %v", st, err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM runner_control WHERE char_length(runner_update_error) = 2000`); n != 1 {
		t.Fatal("update error not truncated to 2000 characters")
	}

	// Liveness-only heartbeat keeps the version.
	if err := d.RunnerHeartbeat(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if st, _ = d.RunnerControl(ctx); st.RunnerVersion == nil || *st.RunnerVersion != "v1.2.3" {
		t.Fatalf("liveness-only heartbeat changed the version: %v", st.RunnerVersion)
	}

	if v, err := d.SchemaVersion(ctx); err != nil || v < 19 {
		t.Fatalf("schema version %d, %v", v, err)
	}

	// Missing row: the defaults, and pendingWork still read.
	setControl(t, d, `DELETE FROM runner_control`)
	st, err = d.RunnerControl(ctx)
	if err != nil || st.Paused || st.RunLimit != nil || st.Phase != PhaseIdle || !st.PendingWork {
		t.Fatalf("missing row: %+v, %v", st, err)
	}
}
