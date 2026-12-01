package db

// The ASR runner's database protocol, served over HTTP (CONTRACT §2.12 "ASR
// runner API", §1.3, §1.4, §1.5).
//
// Every statement here is the Python runner's own SQL (runner/runner.py) moved
// server-side with the same semantics, so a runner in HTTP mode and a runner
// still on DATABASE_URL drive the same rows the same way and can be deployed
// in either order. The server's schema is always current (it migrates on
// start), so none of the runner's "column missing" fallbacks are carried over.
//
// The gpu-arbiter gate's resume transition (homelab-ansible
// roles/asr_runner_windows/templates/gpu_gate.py.j2) is ported the same way:
// ArbiterResume.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// RunnerMaxAttempts is the claim's hard retry cap (CONTRACT §1.3): the claim
// only picks rows with attempts < 3, and a transient release of the claim that
// used the last attempt fails the job. runner.py MAX_ATTEMPTS.
const RunnerMaxAttempts = 3

// RunnerMaxErrorLen bounds every error message the runner records, in
// characters (runner.py MAX_ERROR_LEN).
const RunnerMaxErrorLen = 2000

// runnerErrorText is how every runner-reported error message is stored (fail,
// transient release, self-update state): NUL bytes dropped — Postgres text
// rejects them (SQLSTATE 22021), and an error text quoting binary output must
// not turn a fail into a 422 that leaves the job claimed — then truncated to
// RunnerMaxErrorLen characters.
func runnerErrorText(s string) string {
	return truncateRunes(dropNUL(s), RunnerMaxErrorLen)
}

// dropNUL removes every U+0000 from s. Postgres text cannot store one
// (SQLSTATE 22021).
func dropNUL(s string) string {
	if !strings.Contains(s, "\x00") {
		return s
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// dropNULPtr is dropNUL for a nullable column; nil stays nil.
func dropNULPtr(s *string) *string {
	if s == nil || !strings.Contains(*s, "\x00") {
		return s
	}
	t := dropNUL(*s)
	return &t
}

// jsonNULEscape is how a U+0000 appears inside a JSON string: JSON has no
// other spelling for it (a raw control character is invalid JSON).
var jsonNULEscape = []byte(`\u0000`)

// dropJSONNUL removes U+0000 from every string — values and object keys — of
// the JSON document b. Postgres jsonb cannot store one (SQLSTATE 22P05). The
// common case, no `\u0000` anywhere in b, returns b itself: no decode, no copy.
// Otherwise b is decoded with UseNumber, walked and re-marshalled, so numbers
// keep their exact text; jsonb normalises key order and whitespace anyway. A
// document that does not decode is returned unchanged for Postgres to judge.
func dropJSONNUL(b []byte) []byte {
	if !bytes.Contains(b, jsonNULEscape) {
		return b
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return b
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(dropNULValue(v)); err != nil {
		return b
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// dropNULValue is dropJSONNUL's walk over a decoded document, in place for
// arrays. Two keys that differ only by NULs collapse to one (the last wins, as
// a duplicate key does in jsonb).
func dropNULValue(v any) any {
	switch t := v.(type) {
	case string:
		return dropNUL(t)
	case []any:
		for i, e := range t {
			t[i] = dropNULValue(e)
		}
		return t
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[dropNUL(k)] = dropNULValue(e)
		}
		return out
	default: // json.Number, bool, nil
		return v
	}
}

// withoutNUL is r with U+0000 dropped from every text and JSON field
// (CONTRACT §2.12.3 "complete"): Postgres text and jsonb cannot store one, and
// a deterministic rejection would cost the whole transcript. The runner
// identity is left as sent — it is a key, not content. r's metrics are copied,
// never modified.
func (r TranscriptResult) withoutNUL() TranscriptResult {
	r.Language = dropNUL(r.Language)
	r.RawText = dropNUL(r.RawText)
	r.ModelName = dropNUL(r.ModelName)
	r.Segments = dropJSONNUL(r.Segments)
	r.EmbeddedASIN = dropNULPtr(r.EmbeddedASIN)
	r.ASRModelSHA256 = dropNULPtr(r.ASRModelSHA256)
	r.ASRRunnerVersion = dropNULPtr(r.ASRRunnerVersion)
	r.ASRParams = dropJSONNUL(r.ASRParams)
	if r.Metrics != nil {
		m := *r.Metrics
		m.AudioCodec = dropNULPtr(m.AudioCodec)
		m.AudioFormat = dropNULPtr(m.AudioFormat)
		m.TranscribeStartedAt = dropNULPtr(m.TranscribeStartedAt)
		m.TranscribeFinishedAt = dropNULPtr(m.TranscribeFinishedAt)
		m.ASRModel = dropNULPtr(m.ASRModel)
		m.ComputeType = dropNULPtr(m.ComputeType)
		m.RunnerHost = dropNULPtr(m.RunnerHost)
		m.ASRFamily = dropNULPtr(m.ASRFamily)
		m.ASRRuntime = dropNULPtr(m.ASRRuntime)
		m.CapsApplied = dropJSONNUL(m.CapsApplied)
		m.CapsRequested = dropJSONNUL(m.CapsRequested)
		m.CapsSkippedReason = dropJSONNUL(m.CapsSkippedReason)
		r.Metrics = &m
	}
	return r
}

// Claim outcomes (ClaimResult.Reason).
const (
	ClaimClaimed  = "claimed"
	ClaimPaused   = "paused"
	ClaimRunLimit = "run_limit"
	ClaimEmpty    = "empty"
)

var (
	// ErrClaimLost: the job is no longer claimed by the calling runner (the
	// stale sweep re-pended it, another claim took it over, or it was
	// requeued). The runner must leave the row alone.
	ErrClaimLost = errors.New("claim lost")
	// ErrJobNotFound: no transcription_jobs row has that id.
	ErrJobNotFound = errors.New("job not found")
	// ErrRunnerControlBusy: the runner_control row stayed locked past the
	// arbiter transition's lock/statement timeout. The caller retries.
	ErrRunnerControlBusy = errors.New("runner_control busy")
)

const (
	// pgLockNotAvailable is SQLSTATE 55P03, raised by lock_timeout.
	pgLockNotAvailable = "55P03"
)

// IsDataError reports whether err is a Postgres data exception (SQLSTATE class
// 22 — e.g. 22021 a NUL byte in text, 22P05 an unsupported \u0000 escape in
// jsonb, 22003 a numeric overflow) or an integrity constraint violation (class
// 23). Both are deterministic: the same request fails the same way every time,
// so the runner API answers them 422 (permanent) rather than 500, which the
// runner would retry. Returns the SQLSTATE alongside.
func IsDataError(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) != 5 {
		return "", false
	}
	switch pgErr.Code[:2] {
	case "22", "23":
		return pgErr.Code, true
	}
	return "", false
}

// RunnerControlState is one advisory (unlocked) read of the runner_control
// singleton plus whether claimable work exists. A missing row reads as the
// runner's defaults: not paused, unlimited, phase idle, no arbiter yield.
type RunnerControlState struct {
	Paused               bool
	RunLimit             *int
	Phase                string // "idle" for NULL/empty/missing
	ArbiterYield         bool
	ArbiterYieldAt       *time.Time
	DesiredRunnerVersion *string
	// DesiredRunnerVersionSource: "operator", "follow" or nil (migration 00021).
	DesiredRunnerVersionSource *string
	RunnerUpdateState          *string
	RunnerVersion              *string
	// GPUParked is runner_gpu_parked: nil = not stamped (treat as NOT parked).
	GPUParked *bool
	// HeartbeatAgeSeconds is now() - runner_heartbeat_at; nil = never stamped.
	HeartbeatAgeSeconds *float64
	// PendingWork: a job is pending with attempts < RunnerMaxAttempts.
	PendingWork bool
}

// RunnerControl reads the control row and the claimable-work flag in one
// statement, without a lock — the runner's advisory reads (_read_control_row,
// _read_phase, _pending_work_exists). The authoritative gate is ClaimJob.
func (db *DB) RunnerControl(ctx context.Context) (RunnerControlState, error) {
	var (
		st    RunnerControlState
		phase *string
	)
	err := db.pool.QueryRow(ctx, `
		SELECT COALESCE(rc.paused, false), rc.run_limit, rc.phase,
		       COALESCE(rc.arbiter_yield, false), rc.arbiter_yield_at,
		       rc.desired_runner_version, rc.desired_runner_version_source,
		       rc.runner_update_state, rc.runner_version,
		       rc.runner_gpu_parked,
		       EXTRACT(EPOCH FROM (now() - rc.runner_heartbeat_at))::float8,
		       EXISTS (SELECT 1 FROM transcription_jobs
		                WHERE status = 'pending' AND attempts < $1)
		  FROM (SELECT 1) AS one
		  LEFT JOIN runner_control rc ON rc.id = 1`, RunnerMaxAttempts).Scan(
		&st.Paused, &st.RunLimit, &phase,
		&st.ArbiterYield, &st.ArbiterYieldAt,
		&st.DesiredRunnerVersion, &st.DesiredRunnerVersionSource, &st.RunnerUpdateState, &st.RunnerVersion,
		&st.GPUParked, &st.HeartbeatAgeSeconds, &st.PendingWork)
	if err != nil {
		return RunnerControlState{}, fmt.Errorf("read runner control: %w", err)
	}
	st.Phase = PhaseIdle
	if phase != nil && *phase != "" {
		st.Phase = *phase
	}
	return st, nil
}

// RunnerHeartbeat stamps the runner's liveness heartbeat and, when version is
// non-empty, the version it runs (_runner_heartbeat). An empty version is the
// liveness-only form. Like the runner's statement it has no WHERE: the table is
// a CHECK (id = 1) singleton.
func (db *DB) RunnerHeartbeat(ctx context.Context, version string) error {
	var err error
	if version != "" {
		_, err = db.pool.Exec(ctx,
			`UPDATE runner_control SET runner_heartbeat_at = now(), runner_version = $1`, version)
	} else {
		_, err = db.pool.Exec(ctx, `UPDATE runner_control SET runner_heartbeat_at = now()`)
	}
	if err != nil {
		return fmt.Errorf("runner heartbeat: %w", err)
	}
	return nil
}

// SetRunnerGPUParked publishes whether the runner's model is off the GPU
// (_stamp_gpu_parked, CONTRACT §1.4 "Acknowledgement").
func (db *DB) SetRunnerGPUParked(ctx context.Context, parked bool) error {
	if _, err := db.pool.Exec(ctx,
		`UPDATE runner_control SET runner_gpu_parked = $1 WHERE id = 1`, parked); err != nil {
		return fmt.Errorf("stamp gpu parked: %w", err)
	}
	return nil
}

// RunnerReportedUpdateStates are the self-update states the RUNNER writes
// (CONTRACT §1.4). 'requested' and 'idle' belong to the control API.
var RunnerReportedUpdateStates = map[string]bool{"updating": true, "success": true, "failed": true}

// SetRunnerUpdateState records a self-update transition (_set_update_state).
// errMsg is stored as runnerErrorText; nil clears it.
//
// version is the target the transition belongs to (CONTRACT §1.4 "Following
// the server version"): when non-nil the write applies only while
// desired_runner_version IS NOT DISTINCT FROM it, so a runner finishing an
// attempt at a target that was replaced meanwhile (by the follower or an
// operator) cannot stamp the new target updating/success/failed. nil is the
// legacy unconditional write (runners that predate the field). Reports whether
// the row was written; a target mismatch (or a missing row) is not an error.
func (db *DB) SetRunnerUpdateState(ctx context.Context, state string, errMsg, version *string) (bool, error) {
	if !RunnerReportedUpdateStates[state] {
		return false, fmt.Errorf("invalid runner update state %q", state)
	}
	if errMsg != nil {
		t := runnerErrorText(*errMsg)
		errMsg = &t
	}
	// NUL-free like every runner-sent string; Postgres text rejects U+0000
	// (a real tag or SHA never carries one).
	version = dropNULPtr(version)
	ct, err := db.pool.Exec(ctx, `
		UPDATE runner_control SET runner_update_state = $1,
		       runner_update_error = $2, runner_update_at = now()
		 WHERE $3::text IS NULL OR desired_runner_version IS NOT DISTINCT FROM $3::text`,
		state, errMsg, version)
	if err != nil {
		return false, fmt.Errorf("set runner update state: %w", err)
	}
	return ct.RowsAffected() > 0, nil
}

// ClaimedJob is a job ClaimJob handed to the runner.
type ClaimedJob struct {
	ID       string
	FilePath string
	Checksum string
	// BiasTerms is book_metadata.bias_terms for the job's book directory, as
	// stored (the runner strips and filters). nil when there is no row, the
	// column is NULL, or the lookup failed.
	BiasTerms []string
}

// ClaimResult is ClaimJob's outcome: Job is set exactly when Reason is
// ClaimClaimed.
type ClaimResult struct {
	Job    *ClaimedJob
	Reason string
	// Resumed: Job is the caller's own orphaned claim handed back (see
	// ClaimJob), not a newly claimed pending job.
	Resumed bool
}

// ClaimOrphanFailedError is the error a job gets when its own runner asks for
// work again while still holding it on its last attempt (ClaimJob).
const ClaimOrphanFailedError = "max attempts reached (claim re-requested by its own runner)"

// claimSQL is runner.py _CLAIM_SQL (CONTRACT §1.3): the oldest pending job
// under the attempt cap, SKIP LOCKED so concurrent claimers never block.
const claimSQL = `
	UPDATE transcription_jobs
	SET    status     = 'claimed',
	       claimed_by = $1,
	       claimed_at = now(),
	       attempts   = attempts + 1
	WHERE  id = (
	    SELECT id
	    FROM   transcription_jobs
	    WHERE  status = 'pending'
	      AND  attempts < 3
	    ORDER  BY created_at ASC
	    FOR UPDATE SKIP LOCKED
	    LIMIT  1
	)
	RETURNING id::text, file_path, checksum`

// ClaimJob is the gated claim (_claim_job, CONTRACT §1.3 "Claim recovery",
// §1.4 "Gate"), in one transaction:
//
//  1. lock the control row; paused → ClaimPaused (nothing else happens);
//  2. recover the caller's own orphan: a job still 'claimed' by this runner.
//     A runner works one job at a time and only claims between jobs, so such a
//     row is a claim whose response was lost (or whose process restarted under
//     the same RUNNER_IDENTITY). Under the attempt cap it is handed back —
//     attempts + 1, claimed_at and updated_at stamped, Resumed — without
//     spending run_limit again (that was spent when it was first claimed), so a
//     lost claim response costs one attempt, not the job's budget and a stale
//     sweep. On its last attempt it is marked failed instead and the claim
//     continues;
//  3. the bounded run is spent → ClaimRunLimit;
//  4. claim one pending job and — only when a row was claimed and the run is
//     bounded — decrement run_limit.
//
// A missing control row is not paused and unlimited. The book's bias terms are
// read after the commit, best-effort.
func (db *DB) ClaimJob(ctx context.Context, runner string) (ClaimResult, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return ClaimResult{}, fmt.Errorf("claim: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful commit

	var (
		paused   bool
		runLimit *int
	)
	err = tx.QueryRow(ctx,
		`SELECT paused, run_limit FROM runner_control WHERE id = 1 FOR UPDATE`).Scan(&paused, &runLimit)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ClaimResult{}, fmt.Errorf("claim: read gate: %w", err)
	}
	if paused {
		if err := tx.Commit(ctx); err != nil { // releases the row lock
			return ClaimResult{}, fmt.Errorf("claim: commit gate: %w", err)
		}
		return ClaimResult{Reason: ClaimPaused}, nil
	}

	resumed, err := db.recoverOwnClaim(ctx, tx, runner)
	if err != nil {
		return ClaimResult{}, err
	}
	if resumed != nil {
		if err := tx.Commit(ctx); err != nil {
			return ClaimResult{}, fmt.Errorf("claim: commit resume: %w", err)
		}
		resumed.BiasTerms = db.bookBiasTerms(ctx, resumed.FilePath)
		return ClaimResult{Job: resumed, Reason: ClaimClaimed, Resumed: true}, nil
	}

	if runLimit != nil && *runLimit <= 0 {
		if err := tx.Commit(ctx); err != nil { // keeps an orphan's failure; releases the lock
			return ClaimResult{}, fmt.Errorf("claim: commit gate: %w", err)
		}
		return ClaimResult{Reason: ClaimRunLimit}, nil
	}

	var job ClaimedJob
	err = tx.QueryRow(ctx, claimSQL, runner).Scan(&job.ID, &job.FilePath, &job.Checksum)
	claimed := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ClaimResult{}, fmt.Errorf("claim: %w", err)
	}
	if claimed && runLimit != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE runner_control SET run_limit = run_limit - 1, updated_at = now() WHERE id = 1`); err != nil {
			return ClaimResult{}, fmt.Errorf("claim: decrement run limit: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ClaimResult{}, fmt.Errorf("claim: commit: %w", err)
	}
	if !claimed {
		return ClaimResult{Reason: ClaimEmpty}, nil
	}
	job.BiasTerms = db.bookBiasTerms(ctx, job.FilePath)
	return ClaimResult{Job: &job, Reason: ClaimClaimed}, nil
}

// recoverOwnClaim is ClaimJob's step 2, inside its transaction: the oldest job
// still 'claimed' by runner, locked. Under RunnerMaxAttempts it is resumed and
// returned; at the cap it is marked failed (ClaimOrphanFailedError) and nil is
// returned, as when there is no such job. The lock waits rather than skips: a
// complete for that very job still in flight commits first, and the row then
// no longer matches.
func (db *DB) recoverOwnClaim(ctx context.Context, tx pgx.Tx, runner string) (*ClaimedJob, error) {
	var (
		job      ClaimedJob
		attempts int
	)
	err := tx.QueryRow(ctx, `
		SELECT id::text, file_path, checksum, attempts
		  FROM transcription_jobs
		 WHERE status = 'claimed' AND claimed_by = $1
		 ORDER BY claimed_at ASC NULLS FIRST, id
		 LIMIT 1
		 FOR UPDATE`, runner).Scan(&job.ID, &job.FilePath, &job.Checksum, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claim: find own claim: %w", err)
	}
	if attempts < RunnerMaxAttempts {
		if _, err := tx.Exec(ctx, `
			UPDATE transcription_jobs
			   SET attempts = attempts + 1, claimed_at = now(), updated_at = now()
			 WHERE id = $1`, job.ID); err != nil {
			return nil, fmt.Errorf("claim: resume own claim: %w", err)
		}
		return &job, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE transcription_jobs
		   SET status = 'failed', error = $2, updated_at = now()
		 WHERE id = $1`, job.ID, ClaimOrphanFailedError); err != nil {
		return nil, fmt.Errorf("claim: fail own claim: %w", err)
	}
	db.log.Warn("runner re-requested work while holding its last attempt; job failed",
		"job_id", job.ID, "runner", runner, "attempts", attempts)
	return nil, nil
}

// bookBiasTerms is _fetch_bias_terms' read: book_metadata.bias_terms keyed by
// the track's parent directory, as stored. Best-effort: an error is logged and
// reads as no terms, so the job transcribes unbiased rather than not at all.
func (db *DB) bookBiasTerms(ctx context.Context, filePath string) []string {
	var terms []string
	err := db.pool.QueryRow(ctx,
		`SELECT bias_terms FROM book_metadata WHERE book_dir = $1`, path.Dir(filePath)).Scan(&terms)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			db.log.Warn("bias_terms lookup failed; job proceeds unbiased",
				"book_dir", path.Dir(filePath), "error", err)
		}
		return nil
	}
	return terms
}

// JobHeartbeat keeps a claimed job fresh against the stale sweep (_heartbeat,
// CONTRACT §1.3 "Heartbeat"), guarded on the caller's claim. false = the row
// is no longer claimed by runner (claim lost).
func (db *DB) JobHeartbeat(ctx context.Context, jobID, runner string) (bool, error) {
	tag, err := db.pool.Exec(ctx, `
		UPDATE transcription_jobs
		SET    updated_at = now()
		WHERE  id = $1 AND status = 'claimed' AND claimed_by = $2`, jobID, runner)
	if err != nil {
		return false, fmt.Errorf("job heartbeat: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// TranscriptResult is a finished transcription, as the runner reports it to
// CompleteJob. file_path and checksum are not part of it: they come from the
// job row.
type TranscriptResult struct {
	Runner          string
	Language        string
	DurationSeconds float64
	SpeakerCount    *int
	// Segments is the JSON array stored verbatim in transcripts.segments.
	Segments  []byte
	RawText   string
	ModelName string
	// Provenance (CONTRACT §1.2, migration 00006). ASRParams is a JSON object,
	// nil for SQL NULL.
	EmbeddedASIN     *string
	ASRModelSHA256   *string
	ASRRunnerVersion *string
	ASRParams        []byte
	// Metrics is the runner's run_metrics slice (CONTRACT §1.5); nil writes
	// nothing.
	Metrics *RunnerMetrics
}

// RunnerMetrics is the runner-owned slice of run_metrics (CONTRACT §1.5
// "Column ownership"; runner.py _METRICS_UPSERT_SQL). Every field is nullable.
// The timestamps are RFC 3339 text cast by the database, so a malformed one
// fails only the metrics write. The caps_* values are JSON (nil = NULL).
type RunnerMetrics struct {
	AudioBytes           *int64
	AudioChannels        *int64
	AudioSampleRate      *int64
	AudioCodec           *string
	AudioFormat          *string
	TranscribeStartedAt  *string
	TranscribeFinishedAt *string
	ASRModel             *string
	ComputeType          *string
	RunnerHost           *string
	Chunked              *bool
	NWindows             *int64
	CharCount            *int64
	WordCount            *int64
	SegmentCount         *int64
	ASRFamily            *string
	ASRRuntime           *string
	CapsApplied          []byte
	CapsRequested        []byte
	CapsSkippedReason    []byte
	MeanWordConfidence   *float64
}

// CompleteResult is CompleteJob's outcome.
type CompleteResult struct {
	// AlreadyDone: the job was already 'done' under the caller's claim (an
	// earlier commit of this very write landed before the caller saw the
	// answer). Nothing was written but the metrics.
	AlreadyDone bool
	// MetricsWritten: the run_metrics upsert succeeded. A failure never undoes
	// the transcript.
	MetricsWritten bool
}

// runnerMetricsUpsertSQL is runner.py _METRICS_UPSERT_SQL.
const runnerMetricsUpsertSQL = `
	INSERT INTO run_metrics (
	    job_id, audio_bytes, audio_channels, audio_sample_rate, audio_codec,
	    audio_format, transcribe_started_at, transcribe_finished_at, asr_model,
	    compute_type, runner_host, chunked, n_windows, char_count, word_count,
	    segment_count,
	    asr_family, asr_runtime, caps_applied, caps_requested,
	    caps_skipped_reason, mean_word_confidence
	) VALUES (
	    $1, $2, $3, $4, $5,
	    $6, $7::text::timestamptz, $8::text::timestamptz, $9,
	    $10, $11, $12, $13, $14, $15,
	    $16,
	    $17, $18, $19::jsonb, $20::jsonb,
	    $21::jsonb, $22
	)
	ON CONFLICT (job_id) DO UPDATE SET
	    audio_bytes            = EXCLUDED.audio_bytes,
	    audio_channels         = EXCLUDED.audio_channels,
	    audio_sample_rate      = EXCLUDED.audio_sample_rate,
	    audio_codec            = EXCLUDED.audio_codec,
	    audio_format           = EXCLUDED.audio_format,
	    transcribe_started_at  = EXCLUDED.transcribe_started_at,
	    transcribe_finished_at = EXCLUDED.transcribe_finished_at,
	    asr_model              = EXCLUDED.asr_model,
	    compute_type           = EXCLUDED.compute_type,
	    runner_host            = EXCLUDED.runner_host,
	    chunked                = EXCLUDED.chunked,
	    n_windows              = EXCLUDED.n_windows,
	    char_count             = EXCLUDED.char_count,
	    word_count             = EXCLUDED.word_count,
	    segment_count          = EXCLUDED.segment_count,
	    asr_family             = EXCLUDED.asr_family,
	    asr_runtime            = EXCLUDED.asr_runtime,
	    caps_applied           = EXCLUDED.caps_applied,
	    caps_requested         = EXCLUDED.caps_requested,
	    caps_skipped_reason    = EXCLUDED.caps_skipped_reason,
	    mean_word_confidence   = EXCLUDED.mean_word_confidence,
	    updated_at             = now()`

func upsertRunnerMetrics(ctx context.Context, ex execer, jobID string, m *RunnerMetrics) error {
	_, err := ex.Exec(ctx, runnerMetricsUpsertSQL,
		jobID, m.AudioBytes, m.AudioChannels, m.AudioSampleRate, m.AudioCodec,
		m.AudioFormat, m.TranscribeStartedAt, m.TranscribeFinishedAt, m.ASRModel,
		m.ComputeType, m.RunnerHost, m.Chunked, m.NWindows, m.CharCount, m.WordCount,
		m.SegmentCount,
		m.ASRFamily, m.ASRRuntime, m.CapsApplied, m.CapsRequested,
		m.CapsSkippedReason, m.MeanWordConfidence)
	return err
}

// CompleteJob is _mark_done + _write_run_metrics in ONE transaction (CONTRACT
// §1.3 "Mark done", §1.5). U+0000 is first dropped from every text and JSON
// field (withoutNUL): Postgres cannot store it, and rejecting the request would
// lose a finished transcript to a byte the search index never needed.
//
//  1. lock the job row, guarded on the caller's claim;
//  2. INSERT the transcript (ON CONFLICT (job_id) DO NOTHING);
//  3. mark the job done (same guard);
//  4. upsert run_metrics under a SAVEPOINT — a failure rolls back to it, so it
//     can never undo the transcript (MetricsWritten false);
//  5. commit.
//
// No claim: nothing is written, and a job that is already 'done' with
// claimed_by = the caller is success (AlreadyDone; the metrics, being an
// idempotent upsert, are still written best-effort) while anything else — a
// job another runner finished included — is ErrClaimLost. The replay check
// and its metrics write share this transaction and the job row lock (see
// completeReplay).
//
// Locking the row first (the runner inserted first) changes no outcome: the
// only triggers on these tables are transcription_jobs' BEFORE UPDATE stamps
// (updated_at, completed_at), and the lock just makes the claim check and the
// writes atomic against the stale sweep.
func (db *DB) CompleteJob(ctx context.Context, jobID string, r TranscriptResult) (CompleteResult, error) {
	r = r.withoutNUL()
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return CompleteResult{}, fmt.Errorf("complete: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful commit

	var filePath, checksum string
	err = tx.QueryRow(ctx, `
		SELECT file_path, checksum FROM transcription_jobs
		 WHERE id = $1 AND status = 'claimed' AND claimed_by = $2
		 FOR UPDATE`, jobID, r.Runner).Scan(&filePath, &checksum)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.completeReplay(ctx, tx, jobID, r.Runner, r.Metrics)
	}
	if err != nil {
		return CompleteResult{}, fmt.Errorf("complete: lock job: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO transcripts
		    (job_id, file_path, checksum, language, duration_seconds,
		     speaker_count, segments, raw_text, model_name,
		     embedded_asin, asr_model_sha256, asr_runner_version, asr_params)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11, $12, $13::jsonb)
		ON CONFLICT (job_id) DO NOTHING`,
		jobID, filePath, checksum, r.Language, r.DurationSeconds,
		r.SpeakerCount, r.Segments, r.RawText, r.ModelName,
		r.EmbeddedASIN, r.ASRModelSHA256, r.ASRRunnerVersion, r.ASRParams); err != nil {
		return CompleteResult{}, fmt.Errorf("complete: insert transcript: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE transcription_jobs
		SET    status = 'done',
		       error  = NULL
		WHERE  id = $1 AND status = 'claimed' AND claimed_by = $2`, jobID, r.Runner)
	if err != nil {
		return CompleteResult{}, fmt.Errorf("complete: mark done: %w", err)
	}
	if tag.RowsAffected() == 0 { // unreachable under the row lock; never commit a half write
		return CompleteResult{}, ErrClaimLost
	}

	var res CompleteResult
	if r.Metrics != nil {
		res.MetricsWritten = db.upsertMetricsSavepoint(ctx, tx, jobID, r.Metrics)
	}
	if err := tx.Commit(ctx); err != nil {
		return CompleteResult{}, fmt.Errorf("complete: commit: %w", err)
	}
	return res, nil
}

// upsertMetricsSavepoint runs the metrics upsert inside a savepoint of tx and
// rolls back to it on failure, leaving tx usable. Reports success.
func (db *DB) upsertMetricsSavepoint(ctx context.Context, tx pgx.Tx, jobID string, m *RunnerMetrics) bool {
	sp, err := tx.Begin(ctx) // SAVEPOINT
	if err != nil {
		db.log.Warn("run_metrics savepoint failed (non-fatal)", "job_id", jobID, "error", err)
		return false
	}
	if err := upsertRunnerMetrics(ctx, sp, jobID, m); err != nil {
		db.log.Warn("run_metrics write failed (non-fatal)", "job_id", jobID, "error", err)
		_ = sp.Rollback(ctx) // ROLLBACK TO SAVEPOINT
		return false
	}
	if err := sp.Commit(ctx); err != nil { // RELEASE SAVEPOINT
		db.log.Warn("run_metrics release savepoint failed (non-fatal)", "job_id", jobID, "error", err)
		return false
	}
	return true
}

// completeReplay answers, inside CompleteJob's transaction tx, a complete whose
// claim check found no row: success for a replay — the job is done AND was done
// under this runner's claim (claimed_by is kept on done) — and ErrClaimLost
// otherwise, including a job another runner finished: its metrics are not this
// runner's to overwrite.
//
// The check locks the job row (FOR UPDATE, guarded on status = 'done' AND
// claimed_by = runner) and holds it through the metrics upsert, which runs
// under the same savepoint as the normal path. A concurrent requeue — which
// resets the job row, then deletes its run_metrics, in one transaction — is
// therefore ordered entirely before the replay (the guard no longer matches:
// ErrClaimLost, nothing written) or entirely after it (the requeue deletes the
// metrics the replay wrote). Separate autocommit statements would let the
// replay recreate the metrics of a job that is pending again.
func (db *DB) completeReplay(ctx context.Context, tx pgx.Tx, jobID, runner string, m *RunnerMetrics) (CompleteResult, error) {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1 FROM transcription_jobs
		 WHERE id = $1 AND status = 'done' AND claimed_by = $2
		 FOR UPDATE`, jobID, runner).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return CompleteResult{}, ErrClaimLost
	}
	if err != nil {
		return CompleteResult{}, fmt.Errorf("complete: lock done job: %w", err)
	}
	res := CompleteResult{AlreadyDone: true}
	if m != nil {
		res.MetricsWritten = db.upsertMetricsSavepoint(ctx, tx, jobID, m)
	}
	if err := tx.Commit(ctx); err != nil {
		// The job was verified done under this runner's claim; only the
		// best-effort metrics are lost.
		db.log.Warn("run_metrics replay commit failed (non-fatal)", "job_id", jobID, "error", err)
		res.MetricsWritten = false
	}
	return res, nil
}

// ReleaseJob hands a claimed job back to the queue with its attempt refunded
// (_release_job: graceful stop or mid-job GPU yield). false = not claimed by
// runner (nothing changed).
func (db *DB) ReleaseJob(ctx context.Context, jobID, runner string) (bool, error) {
	tag, err := db.pool.Exec(ctx, `
		UPDATE transcription_jobs
		SET    status     = 'pending',
		       claimed_by = NULL,
		       claimed_at = NULL,
		       attempts   = GREATEST(attempts - 1, 0),
		       updated_at = now()
		WHERE  id = $1 AND status = 'claimed' AND claimed_by = $2`, jobID, runner)
	if err != nil {
		return false, fmt.Errorf("release job: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// releaseTransientSQL is runner.py _RELEASE_TRANSIENT_SQL (CONTRACT §1.3
// "Transient vs permanent failures"): back to pending with the attempt kept
// and the error recorded, or failed when that was the last attempt.
var releaseTransientSQL = fmt.Sprintf(`
	UPDATE transcription_jobs
	SET    status     = CASE WHEN attempts >= %[1]d THEN 'failed' ELSE 'pending' END,
	       claimed_by = CASE WHEN attempts >= %[1]d THEN claimed_by END,
	       claimed_at = CASE WHEN attempts >= %[1]d THEN claimed_at END,
	       error      = CASE WHEN attempts >= %[1]d
	                         THEN 'max attempts reached; last transient error: ' || $1
	                         ELSE $1 END,
	       updated_at = now()
	WHERE  id = $2 AND status = 'claimed' AND claimed_by = $3
	RETURNING status`, RunnerMaxAttempts)

// ReleaseJobTransient releases a job whose transient retries ran out. Returns
// the job's new status ("pending" | "failed"), or nil when the job is not
// claimed by runner. errMsg is stored as runnerErrorText.
func (db *DB) ReleaseJobTransient(ctx context.Context, jobID, runner, errMsg string) (*string, error) {
	var status string
	err := db.pool.QueryRow(ctx, releaseTransientSQL,
		runnerErrorText(errMsg), jobID, runner).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("transient release: %w", err)
	}
	return &status, nil
}

// FailJob marks a claimed job permanently failed (_mark_failed, CONTRACT §1.3
// "Mark failed"). errMsg is stored as runnerErrorText. false = not claimed by
// runner.
func (db *DB) FailJob(ctx context.Context, jobID, runner, errMsg string) (bool, error) {
	tag, err := db.pool.Exec(ctx, `
		UPDATE transcription_jobs
		SET    status = 'failed',
		       error  = $1
		WHERE  id = $2 AND status = 'claimed' AND claimed_by = $3`,
		runnerErrorText(errMsg), jobID, runner)
	if err != nil {
		return false, fmt.Errorf("fail job: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// JobStatus is a job's current status (_job_status); ErrJobNotFound when there
// is no such job.
func (db *DB) JobStatus(ctx context.Context, jobID string) (string, error) {
	var status string
	err := db.pool.QueryRow(ctx,
		`SELECT status FROM transcription_jobs WHERE id = $1`, jobID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrJobNotFound
	}
	if err != nil {
		return "", fmt.Errorf("job status: %w", err)
	}
	return status, nil
}

// SchemaVersion is the database's goose version (CONTRACT §1.8).
func (db *DB) SchemaVersion(ctx context.Context) (int64, error) {
	var v int64
	if err := db.pool.QueryRow(ctx,
		`SELECT COALESCE(max(version_id), 0) FROM goose_db_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("schema version: %w", err)
	}
	return v, nil
}

// Arbiter gate constants, as in gpu_gate.py.j2.
const (
	// ArbiterOwnerPrefix is the legacy (pre-00018) gate's ownership marker in
	// runner_control.updated_by; its suffix is the phase the yield displaced.
	ArbiterOwnerPrefix = "gpu-arbiter:yield:"
	// ArbiterResumeActor is what a legacy release stamps into updated_by.
	ArbiterResumeActor = "gpu-arbiter:resume"

	// The gate's bounds: the arbiter kills a hook after 10 s. The locking
	// SELECT gets arbiterStatementTimeout (covering the lock wait, which
	// arbiterLockTimeout bounds first); every statement after it touches a row
	// this transaction holds and gets arbiterPostLockTimeout.
	arbiterLockTimeout      = "2000ms"
	arbiterStatementTimeout = "2500ms"
	arbiterPostLockTimeout  = "750ms"
)

// ArbiterResumeResult reports what ArbiterResume changed.
type ArbiterResumeResult struct {
	// RowMissing: there is no control row, so the runner reads the defaults and
	// never parks — nothing to resume (a no-op success).
	RowMissing bool
	// YieldCleared: arbiter_yield was true and is now false.
	YieldCleared bool
	// LegacyReleased: a pre-00018 gate's phase hold was undone.
	LegacyReleased bool
}

// ArbiterResume is gpu-arbiter's resume transition (gpu_gate.py.j2
// decide("resume") + _transition; CONTRACT §1.4 "gpu-arbiter yield"), in one
// transaction around SELECT … FOR UPDATE:
//
//   - arbiter_yield true → false, stamping arbiter_yield_at;
//   - a legacy hold — phase 'analyze' with updated_by
//     'gpu-arbiter:yield:<prior>' — restores <prior> ('transcribe', else NULL
//     = idle) and stamps updated_at/updated_by 'gpu-arbiter:resume'.
//
// It writes updated_by on the legacy path only. A lock (or statement) timeout
// is ErrRunnerControlBusy, which the arbiter retries.
func (db *DB) ArbiterResume(ctx context.Context) (ArbiterResumeResult, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return ArbiterResumeResult{}, arbiterError("begin", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful commit

	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '`+arbiterLockTimeout+`'`); err != nil {
		return ArbiterResumeResult{}, arbiterError("set lock_timeout", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '`+arbiterStatementTimeout+`'`); err != nil {
		return ArbiterResumeResult{}, arbiterError("set statement_timeout", err)
	}
	var (
		yield     bool
		phase     *string
		updatedBy *string
	)
	err = tx.QueryRow(ctx,
		`SELECT arbiter_yield, phase, updated_by FROM runner_control WHERE id = 1 FOR UPDATE`).
		Scan(&yield, &phase, &updatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return ArbiterResumeResult{RowMissing: true}, nil
	}
	if err != nil {
		return ArbiterResumeResult{}, arbiterError("lock control row", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '`+arbiterPostLockTimeout+`'`); err != nil {
		return ArbiterResumeResult{}, arbiterError("set statement_timeout", err)
	}

	var res ArbiterResumeResult
	if yield {
		if _, err := tx.Exec(ctx,
			`UPDATE runner_control SET arbiter_yield = false, arbiter_yield_at = now() WHERE id = 1`); err != nil {
			return ArbiterResumeResult{}, arbiterError("clear yield", err)
		}
		res.YieldCleared = true
	}
	if restore, ok := legacyArbiterRelease(phase, updatedBy); ok {
		if _, err := tx.Exec(ctx, `
			UPDATE runner_control
			   SET phase = $1, updated_at = now(), updated_by = $2
			 WHERE id = 1`, restore, ArbiterResumeActor); err != nil {
			return ArbiterResumeResult{}, arbiterError("release legacy hold", err)
		}
		res.LegacyReleased = true
	}
	if err := tx.Commit(ctx); err != nil {
		return ArbiterResumeResult{}, arbiterError("commit", err)
	}
	return res, nil
}

// legacyArbiterRelease is gpu_gate.py.j2 _legacy_release: act only while the
// normalised phase is 'analyze' AND updated_by carries the old gate's marker.
// Returns the phase to restore — 'transcribe' verbatim, anything else NULL
// (idle, as SetPipelinePhase stores it).
func legacyArbiterRelease(phase, updatedBy *string) (restore *string, ok bool) {
	if phase == nil || *phase != PhaseAnalyze || updatedBy == nil ||
		!strings.HasPrefix(*updatedBy, ArbiterOwnerPrefix) {
		return nil, false
	}
	if strings.TrimPrefix(*updatedBy, ArbiterOwnerPrefix) == PhaseTranscribe {
		p := PhaseTranscribe
		return &p, true
	}
	return nil, true
}

// arbiterError wraps a failure of ArbiterResume. Every way the transition can
// run out of time — lock_timeout, statement_timeout, the handler's deadline
// expiring mid-statement or while waiting for a pooled connection — is
// ErrRunnerControlBusy (a 503 the arbiter retries), not an internal error.
func arbiterError(stage string, err error) error {
	var pgErr *pgconn.PgError
	if (errors.As(err, &pgErr) && (pgErr.Code == pgLockNotAvailable || pgErr.Code == pgQueryCanceled)) ||
		errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return fmt.Errorf("arbiter resume: %s: %w (%v)", stage, ErrRunnerControlBusy, err)
	}
	return fmt.Errorf("arbiter resume: %s: %w", stage, err)
}
