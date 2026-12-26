// Package db provides PostgreSQL access for the earmark service.
//
// Schema (see CONTRACT.md):
//   - transcription_jobs  — job queue; producer: Go monitor, consumer: Python runner
//   - transcripts         — completed transcripts with JSONB segments
//   - transcript_chunks   — pgvector embeddings of chunked transcript text
package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	pgxvector "github.com/pgvector/pgvector-go/pgx"

	"github.com/jedwards1230/earmark/internal/asr"
	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/log"
	"github.com/jedwards1230/earmark/internal/metaprovider"
	"github.com/jedwards1230/earmark/internal/openai"
	"github.com/jedwards1230/earmark/internal/patch"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// ─── Deterministic chunk UUID ────────────────────────────────────────────────

// chunkUUIDNamespace is the fixed UUID namespace for deriving chunk IDs.
// It is UUIDv5(DNS, "earmark-chunk-v1") — a stable, well-known value that
// makes chunk IDs reproducible given the same (transcript_id, chunk_index)
// inputs. CONTRACT §1.5: required when EVAL_GATES_EMBED=true so the eval pass
// and the embed pass agree on which UUID a given chunk will have.
var chunkUUIDNamespace = uuid.NewSHA1(uuid.NameSpaceDNS, []byte("earmark-chunk-v1"))

// ChunkUUID derives a deterministic UUIDv5 for a chunk identified by its
// transcript ID and ordinal index within that transcript. Both passes (eval and
// embed) must call this function with the same inputs to produce the same ID.
// The format is "<transcript_id>/<chunk_index>".
func ChunkUUID(transcriptID string, chunkIndex int) string {
	key := fmt.Sprintf("%s/%d", transcriptID, chunkIndex)
	return uuid.NewSHA1(chunkUUIDNamespace, []byte(key)).String()
}

// ─── Domain types ────────────────────────────────────────────────────────────

// Job represents a row from transcription_jobs.
type Job struct {
	ID        string
	FilePath  string
	Checksum  string
	Status    string // pending | claimed | done | failed
	ClaimedBy *string
	ClaimedAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
	Error     *string
	Attempts  int
}

// Word is a single word token from a transcript segment (CONTRACT §1.2.1).
type Word struct {
	Word    string   `json:"word"`
	Start   float64  `json:"start"`
	End     float64  `json:"end"`
	Score   *float64 `json:"score"`
	Speaker *string  `json:"speaker"`
}

// Segment is one transcript segment (CONTRACT §1.2.1).
type Segment struct {
	ID      int     `json:"id"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Speaker *string `json:"speaker"`
	Words   []Word  `json:"words"`
}

// Transcript represents a completed transcript row.
type Transcript struct {
	ID              string
	JobID           string
	FilePath        string
	Checksum        string
	Language        string
	DurationSeconds float64
	SpeakerCount    *int
	Segments        []Segment
	RawText         string
	ModelName       string
	CreatedAt       time.Time
}

// Chunk is a row from transcript_chunks (after embedding).
//
// Text vs SourceText (CONTRACT §2.17): a chunk is a DERIVED PROJECTION of the
// immutable transcript, rebuilt from source on every embed. SourceText is the
// pristine regenerated text — the projection's input, and the only text the
// eval judge is ever shown. Text is that same text with the accepted-correction
// overlay replayed onto it, and is what gets embedded, searched, and displayed.
// They are equal until a correction applies. Legacy rows have SourceText empty
// (source_text IS NULL), which reads correctly as "no corrections applied".
type Chunk struct {
	ID           string
	TranscriptID string
	FilePath     string
	ChunkIndex   int
	StartSec     float64
	EndSec       float64
	Text         string
	SourceText   string
	Speaker      *string
	Embedding    []float32
	CreatedAt    time.Time
}

// SearchResult is a chunk match from a vector or FTS query.
type SearchResult struct {
	ChunkID      string
	TranscriptID string
	FilePath     string
	ChunkIndex   int
	StartSec     float64
	EndSec       float64
	Text         string
	Speaker      *string
	Similarity   float64
}

// HierarchicalEntry groups chunks by file for the browse-library tool.
type HierarchicalEntry struct {
	FilePath   string
	ChunkCount int
}

// SearchResultWithMetadata extends SearchResult with extra fields for the MCP
// layer so the existing MCP tool formatters keep working.
//
// StartSec/EndSec are TRACK-RELATIVE (offsets into the chunk's own audio file),
// while ChapterIndex/ChapterTitle come from the book-absolute provider chapter
// list — scanResults bridges the two time bases via
// metaprovider.ChapterForTrackSec (CONTRACT §2.2.1).
//
// Series is the parsed book_metadata.series value (a book can be in several
// series). It is omitted from JSON entirely for books with no series row — the
// majority of path-sourced books.
type SearchResultWithMetadata struct {
	ID         string  `json:"id"`
	Content    string  `json:"content"`
	FilePath   string  `json:"filePath"`
	ChunkIndex int     `json:"chunkIndex"`
	StartSec   float64 `json:"startSec"`
	EndSec     float64 `json:"endSec"`
	Speaker    *string `json:"speaker,omitempty"`
	Similarity float64 `json:"similarity"`
	// Legacy fields kept so the MCP formatter compiles unchanged.
	Author        string `json:"author"`
	Title         string `json:"title"`
	Chapter       string `json:"chapter"`
	ChapterIndex  int    `json:"chapterIndex"`
	ChapterTitle  string `json:"chapterTitle"`
	TotalChunks   int    `json:"totalChunks"`
	TotalChapters int    `json:"totalChapters"`
	ChunkID       string `json:"chunkID"`
	WordCount     int    `json:"wordCount"`
	FileChecksum  string `json:"fileChecksum"`
	ISBN          string `json:"isbn,omitempty"`
	ASIN          string `json:"asin,omitempty"`

	// Series memberships parsed from book_metadata.series (CONTRACT §1.6).
	Series []metaprovider.SeriesRef `json:"series,omitempty"`
}

// ─── DB ──────────────────────────────────────────────────────────────────────

// DB is the service's database handle.
// pool is a *pgxpool.Pool (goroutine-safe) replacing the former single *pgx.Conn.
type DB struct {
	pool *pgxpool.Pool
	e    *openai.Embeddings
	cfg  *config.Config
	log  log.Logger
	meta metaprovider.MetadataProvider
	// embedRecipe stamps every chunk InsertChunks writes (CONTRACT §1.9).
	embedRecipe recipe.Recipe
	// embedMu guards e, embedRecipe, embedCfg and embedKey, which
	// ApplyEmbedConfig swaps when a runtime embed setting changes (CONTRACT
	// §2.20). embedCfg nil = cfg.
	embedMu  sync.RWMutex
	embedCfg *config.Config
	embedKey string
	// embedErr is the last refused embed swap (EmbedSettingError).
	embedErr string
	// embedProbe checks a new embeddings model before ApplyEmbedConfig
	// swaps to it (vector dimension); nil skips the check (tests).
	embedProbe func(context.Context, *openai.Embeddings) error
}

// New opens a PostgreSQL connection pool and runs schema migrations.
func New(cfg *config.Config) (*DB, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}

	// Register pgvector types for every connection in the pool.
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return pgxvector.RegisterTypes(ctx, conn)
	}

	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		return nil, fmt.Errorf("connecting to database: %w", err)
	}

	logger := log.NewLogger("db")

	// Build the metadata provider from config (METADATA_PROVIDER env var).
	// The factory handles parse errors and missing ABS credentials internally,
	// falling back to PathProvider — labels are cosmetic, never a startup blocker.
	db := &DB{
		pool: pool,
		e:    openai.NewEmbeddings(cfg),
		cfg:  cfg,
		log:  logger,
		meta: metaprovider.New(cfg),
	}
	db.embedRecipe = db.EmbedRecipe()
	db.embedKey = embedConfigKey(cfg)
	db.embedProbe = probeEmbedDimension

	if err := db.initialize(context.Background()); err != nil {
		pool.Close()
		return nil, err
	}

	logger.Info("database initialized")
	return db, nil
}

// Close closes the underlying connection pool.
func (db *DB) Close() {
	db.pool.Close()
}

// Ping checks that the database connection pool is healthy.
// It is used by the /readyz health endpoint.
func (db *DB) Ping(ctx context.Context) error {
	return db.pool.Ping(ctx)
}

// initialize brings the schema up to date (CONTRACT §1.8): goose migrations
// from internal/db/migrations, run under the schema advisory lock on a
// dedicated connection. See migrate for the locking design and
// baselineMigration for how a pre-goose database is adopted without re-running
// its DDL.
//
// The whole run is bounded by migrateDeadline (CONTRACT §1.8): a migration that
// cannot finish fails startup with an error instead of hanging until the
// liveness probe kills the pod mid-transaction.
func (db *DB) initialize(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, migrateDeadline)
	defer cancel()
	return migrate(ctx, db.cfg.DatabaseURL, db.log)
}

// ─── Job queue ───────────────────────────────────────────────────────────────

// InsertJobIfAbsent inserts a pending job row unless one already exists for the
// same checksum OR the same file_path. Satisfies the transcribe.JobInserter
// interface.
//
// Dedup is enforced by two UNIQUE constraints (checksum, file_path); a plain
// INSERT that violates either raises 23505, which we treat as "already present"
// and resolve to the existing id. Catching the error (rather than ON CONFLICT
// on a single column) is what closes the race where a file copied over NFS is
// hashed mid-copy and again when complete: the two differing checksums share one
// file_path, so the file_path constraint blocks the duplicate regardless of
// caller timing.
//
// Returns (jobID, true, nil) on insert, or (existingID, false, nil) if present.
func (db *DB) InsertJobIfAbsent(ctx context.Context, filePath, checksum string) (string, bool, error) {
	id := uuid.New().String()
	_, err := db.pool.Exec(ctx, `
		INSERT INTO transcription_jobs (id, file_path, checksum)
		VALUES ($1, $2, $3)
	`, id, filePath, checksum)
	if err == nil {
		return id, true, nil
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation (checksum or file_path)
		var existingID string
		qerr := db.pool.QueryRow(ctx, `
			SELECT id FROM transcription_jobs
			WHERE file_path = $1 OR checksum = $2
			LIMIT 1
		`, filePath, checksum).Scan(&existingID)
		if qerr != nil {
			return "", false, fmt.Errorf("fetch existing job id: %w", qerr)
		}
		return existingID, false, nil
	}
	return "", false, fmt.Errorf("insert job: %w", err)
}

// IsPathQueued reports whether a transcription_jobs row already exists for the
// given file_path (in any status). The monitor uses it to skip re-hashing
// already-known files on startup, turning a full-library rescan into a
// metadata-only scan.
func (db *DB) IsPathQueued(ctx context.Context, filePath string) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM transcription_jobs WHERE file_path = $1)
	`, filePath).Scan(&exists)
	return exists, err
}

// GetCompletedTranscripts returns one page (at most limit rows, strictly after
// cursor) of transcripts that have been completed by the runner but not yet
// embedded (i.e. no rows in transcript_chunks for that transcript_id).
// This is the ungated embed-eligible selection (EVAL_GATES_EMBED=false, default).
// When the gate is enabled the worker uses GetUnevaluatedTranscripts (eval pass)
// and GetEvaluatedUnembeddedTranscripts (embed pass) instead.
//
// It is bounded like the gated selections (each row carries the transcript's
// segments JSONB, so an unbounded read OOM-kills the pod on a large backlog —
// e.g. a full re-embed) but keyset-paged rather than "first N": the worker walks
// every page within one cycle, so a run of transcripts that keep failing to
// embed can never starve the ones behind them. A non-positive limit is
// normalized to defaultSelectLimit.
func (db *DB) GetCompletedTranscripts(ctx context.Context, after TranscriptCursor, limit int) ([]*Transcript, error) {
	return getTranscriptPage(ctx, db.pool, completedTranscriptsSQL, after, limit, "completed transcripts")
}

// completedTranscriptsSQL is the ungated embed selection, keyset-paged on
// (created_at, id): $1/$2 = cursor (NULL = from the start), $3 = page size.
const completedTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		WHERE NOT EXISTS (
			SELECT 1 FROM transcript_chunks c WHERE c.transcript_id = t.id
		)
		  AND ` + transcriptKeysetPredicate + `
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $3
	`

// GetUnevaluatedTranscripts returns done transcripts that have not been eval'd
// or attempted (run_metrics has neither eval_finished_at nor eval_failed_at, or
// there is no run_metrics row) AND have no chunks yet (not yet embedded).
// Excluding recorded failures is what stops the pipeline re-judging a failing
// transcript every cycle; failures are retried by the operator-run backfill. This is the eval-pass selection for the
// EVAL_GATES_EMBED two-pass gated flow (CONTRACT §2.4, §1.5).
//
// The eval pass judges these transcripts and writes eval_finished_at so the
// embed pass can pick them up. We restrict to not-embedded so we don't
// re-judge transcripts that are already embedded (they are handled by
// earmark eval --backfill-unevaluated).
//
// limit bounds the rows loaded per call (each row carries the transcript's
// segments JSONB), so a large backlog never OOM-kills the pod — the worker
// drains it across cycles (CONTRACT §2.4, EMBED_BATCH_SIZE). A non-positive
// limit is normalized to defaultSelectLimit.
func (db *DB) GetUnevaluatedTranscripts(ctx context.Context, limit int) ([]*Transcript, error) {
	return db.getUnevaluatedTranscripts(ctx, db.pool, limit)
}

// unevaluatedTranscriptsSQL is the eval-pass selection: done jobs, NOT embedded
// (no transcript_chunks), NOT eval'd (no run_metrics row with eval_finished_at).
// The LIMIT is parameterized ($1) so the worker bounds each cycle's memory.
// Exported as a package var so the execution-level test can match it exactly.
const unevaluatedTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		JOIN transcription_jobs j ON j.id = t.job_id
		WHERE j.status = 'done'
		  AND NOT EXISTS (
		    SELECT 1 FROM transcript_chunks c WHERE c.transcript_id = t.id
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM run_metrics rm
		    WHERE rm.job_id = j.id
		      AND (rm.eval_finished_at IS NOT NULL OR rm.eval_failed_at IS NOT NULL)
		  )
		ORDER BY t.created_at ASC
		LIMIT $1
	`

func (db *DB) getUnevaluatedTranscripts(ctx context.Context, q rowQuerier, limit int) ([]*Transcript, error) {
	rows, err := q.Query(ctx, unevaluatedTranscriptsSQL, normalizeSelectLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("query unevaluated transcripts: %w", err)
	}
	return scanTranscriptRows(rows) // scanTranscriptRows closes rows
}

// GetEvaluatedUnembeddedTranscripts returns done transcripts that have been
// eval'd (run_metrics.eval_finished_at IS NOT NULL) — or whose judge attempt
// failed (eval_failed_at IS NOT NULL: the gate fails open) — AND have no chunks
// yet (not yet embedded). This is the embed-pass selection for the EVAL_GATES_EMBED
// two-pass gated flow (CONTRACT §2.4, §1.5).
//
// A transcript appearing here is guaranteed to have had a judge attempt; the
// caller embeds it and it becomes searchable. eval_finished_at (success) or
// eval_failed_at (failure) is the hand-off that separates the eval pass from
// the embed pass.
//
// limit bounds the rows loaded per call (each row carries the transcript's
// segments JSONB), so a large backlog never OOM-kills the pod — the worker
// drains it across cycles (CONTRACT §2.4, EMBED_BATCH_SIZE). A non-positive
// limit is normalized to defaultSelectLimit.
func (db *DB) GetEvaluatedUnembeddedTranscripts(ctx context.Context, limit int) ([]*Transcript, error) {
	return db.getEvaluatedUnembeddedTranscripts(ctx, db.pool, limit)
}

// evaluatedUnembeddedTranscriptsSQL is the embed-pass selection: done jobs that
// ARE eval'd or failed eval (eval_finished_at / eval_failed_at set) and NOT embedded (no
// transcript_chunks). The LIMIT is parameterized ($1) so the worker bounds each
// cycle's memory. Exported as a package const so the execution-level test can
// match it exactly.
const evaluatedUnembeddedTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		JOIN transcription_jobs j ON j.id = t.job_id
		JOIN run_metrics rm ON rm.job_id = j.id
		WHERE j.status = 'done'
		  AND (rm.eval_finished_at IS NOT NULL OR rm.eval_failed_at IS NOT NULL)
		  AND NOT EXISTS (
		    SELECT 1 FROM transcript_chunks c WHERE c.transcript_id = t.id
		  )
		ORDER BY t.created_at ASC
		LIMIT $1
	`

func (db *DB) getEvaluatedUnembeddedTranscripts(ctx context.Context, q rowQuerier, limit int) ([]*Transcript, error) {
	rows, err := q.Query(ctx, evaluatedUnembeddedTranscriptsSQL, normalizeSelectLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("query evaluated unembedded transcripts: %w", err)
	}
	return scanTranscriptRows(rows) // scanTranscriptRows closes rows
}

// GetTranscriptsWithStaleChunks returns transcripts that have at least one
// chunk flagged embedding_stale — the rebuild selection for the correction
// overlay (CONTRACT §2.17).
//
// This is the trigger that closes the accept → rebuild loop. The other three
// selections all gate on "has NO chunks yet", so once a transcript is embedded
// they never look at it again — and findings only exist for already-embedded
// transcripts. Without this selection an accepted correction would sit in the
// overlay forever and never reach the searchable text.
//
// The caller runs these back through the normal regenerate → replay → embed
// path. It is deliberately independent of the eval gate: a stale-driven
// re-embed does not require re-judging the job (§2.17).
//
// limit bounds the rows loaded per call (each carries the transcript's segments
// JSONB) exactly as the other selections do.
func (db *DB) GetTranscriptsWithStaleChunks(ctx context.Context, limit int) ([]*Transcript, error) {
	return db.getTranscriptsWithStaleChunks(ctx, db.pool, limit)
}

// staleChunkTranscriptsSQL is the rebuild selection. EXISTS (not NOT EXISTS) is
// the whole difference from the other three: this one wants transcripts that
// ARE embedded but whose projection is out of date. It rides the partial index
// transcript_chunks_embedding_stale_idx. Package const so the execution-level
// test can match it exactly.
const staleChunkTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		WHERE EXISTS (
		    SELECT 1 FROM transcript_chunks c
		    WHERE c.transcript_id = t.id AND c.embedding_stale
		  )
		ORDER BY t.created_at ASC
		LIMIT $1
	`

func (db *DB) getTranscriptsWithStaleChunks(ctx context.Context, q rowQuerier, limit int) ([]*Transcript, error) {
	rows, err := q.Query(ctx, staleChunkTranscriptsSQL, normalizeSelectLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("query transcripts with stale chunks: %w", err)
	}
	return scanTranscriptRows(rows) // scanTranscriptRows closes rows
}

// defaultSelectLimit bounds a gated-flow selection when the caller passes a
// non-positive limit (a misconfiguration). It mirrors config's EMBED_BATCH_SIZE
// default so a stray 0 still bounds memory rather than reverting to unbounded.
const defaultSelectLimit = 32

// normalizeSelectLimit clamps a non-positive limit to defaultSelectLimit so a
// caller can never accidentally issue an unbounded (or negative) LIMIT.
func normalizeSelectLimit(limit int) int {
	if limit <= 0 {
		return defaultSelectLimit
	}
	return limit
}

// scanTranscriptRows and the four SELECTs feeding it read t.segments/t.raw_text
// as ORIGINAL text (CONTRACT §2.17 reader audit). That is what they want: they
// feed the chunker, which regenerates the projection from the immutable ASR
// record before the correction overlay is replayed onto it. NOTHING in Go ever
// writes segments or raw_text — they are provenance.
//
// scanTranscriptRows scans a pgx.Rows result into []*Transcript. Shared by
// GetCompletedTranscripts, GetUnevaluatedTranscripts, and
// GetEvaluatedUnembeddedTranscripts to keep scanning logic DRY.
func scanTranscriptRows(rows pgx.Rows) ([]*Transcript, error) {
	defer rows.Close()
	var results []*Transcript
	for rows.Next() {
		var t Transcript
		var segJSON []byte
		if err := rows.Scan(
			&t.ID, &t.JobID, &t.FilePath, &t.Checksum,
			&t.Language, &t.DurationSeconds, &t.SpeakerCount,
			&segJSON, &t.RawText, &t.ModelName, &t.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan transcript: %w", err)
		}
		if err := json.Unmarshal(segJSON, &t.Segments); err != nil {
			return nil, fmt.Errorf("unmarshal segments: %w", err)
		}
		results = append(results, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (transcripts): %w", err)
	}
	return results, nil
}

// RecoverStaleJobs resets jobs stuck in "claimed" state longer than the
// configured stale timeout. Jobs that have reached max attempts are marked
// failed. (CONTRACT §1.3 — stale-claim recovery.) Returns the number of jobs
// newly marked 'failed' (for the best-effort failed-jobs metric).
func (db *DB) RecoverStaleJobs(ctx context.Context, timeout time.Duration) (int, error) {
	// Use an integer-seconds interval to avoid PostgreSQL misreading Go duration
	// strings (e.g. "30m0s" where bare 'm' means months in Postgres).
	secs := int(timeout.Seconds())

	// Reset below-max-attempts jobs to pending. RETURNING the affected rows lets us
	// emit best-effort requeue audit events (CONTRACT §1.7) without a second query.
	reset, err := db.pool.Query(ctx, `
		UPDATE transcription_jobs
		SET    status     = 'pending',
		       claimed_by = NULL,
		       claimed_at = NULL
		WHERE  status     = 'claimed'
		  AND  updated_at < now() - ($1 * interval '1 second')
		  AND  attempts   < 3
		RETURNING id, file_path, attempts
	`, secs)
	if err != nil {
		return 0, fmt.Errorf("reset stale jobs: %w", err)
	}
	requeued, rerr := scanStaleRows(reset)
	if rerr != nil {
		return 0, fmt.Errorf("scan reset stale jobs: %w", rerr)
	}

	// Mark max-attempts jobs failed.
	failed, err := db.pool.Query(ctx, `
		UPDATE transcription_jobs
		SET    status = 'failed',
		       error  = 'max attempts reached'
		WHERE  status     = 'claimed'
		  AND  updated_at < now() - ($1 * interval '1 second')
		  AND  attempts   >= 3
		RETURNING id, file_path, attempts
	`, secs)
	if err != nil {
		return 0, fmt.Errorf("fail max-attempts jobs: %w", err)
	}
	failedRows, ferr := scanStaleRows(failed)
	if ferr != nil {
		return 0, fmt.Errorf("scan failed stale jobs: %w", ferr)
	}

	// Emit audit events for each recovered job (CONTRACT §1.7). Best-effort: a
	// stale-recovery row that became 'pending' is a requeue; one that hit the
	// attempt cap is a discarded failure. The reason+attempt distinguish them.
	for _, r := range requeued {
		db.emitEvent(ctx, PipelineEvent{
			JobID: r.id, FilePath: r.filePath, Stage: StageRequeue, Event: EventRetry,
			RunnerHost: HostGoWorker, Attempt: IntPtr(r.attempts),
			Reason: "stale claim recovered (heartbeat expired); retryable",
		})
	}
	for _, r := range failedRows {
		db.emitEvent(ctx, PipelineEvent{
			JobID: r.id, FilePath: r.filePath, Stage: StageFail, Event: EventError,
			RunnerHost: HostGoWorker, Attempt: IntPtr(r.attempts),
			Reason: "max attempts reached after stale-claim recovery; discarded",
		})
	}
	return len(failedRows), nil
}

// staleRow is a recovered job row from RecoverStaleJobs' RETURNING clauses.
type staleRow struct {
	id       string
	filePath string
	attempts int
}

// scanStaleRows drains a RETURNING(id, file_path, attempts) result set.
func scanStaleRows(rows pgx.Rows) ([]staleRow, error) {
	defer rows.Close()
	var out []staleRow
	for rows.Next() {
		var r staleRow
		if err := rows.Scan(&r.id, &r.filePath, &r.attempts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// emitEvent appends a pipeline event best-effort: a write failure is logged and
// swallowed (CONTRACT §1.7 — events never fail the pipeline operation).
func (db *DB) emitEvent(ctx context.Context, e PipelineEvent) {
	if err := db.AppendEvent(ctx, e); err != nil {
		db.log.Warn("pipeline event write failed (continuing)",
			"stage", e.Stage, "event", e.Event, "job_id", e.JobID, "error", err)
	}
}

// ─── Embedding pipeline ───────────────────────────────────────────────────────

// insertChunkSQL upserts one chunk row of a (re)built projection.
//
// id is supplied by the caller when chunks were pre-identified (e.g. the worker
// generates UUIDs so in-pipeline eval findings can reference the chunk before
// it is inserted). An empty id falls back to the column default —
// COALESCE(NULLIF(...)) keeps both callers working. On conflict the EXISTING
// id is kept: findings reference it (transcript_findings.chunk_id), and a
// rebuild must not orphan them.
//
// source_text carries the pristine regenerated text alongside the corrected
// surface (CONTRACT §2.17). NULLIF keeps it NULL for callers that don't
// populate it, matching the legacy-row reading.
//
// On conflict EVERY derived column is refreshed — text, source_text, embedding,
// AND the position columns (file_path, start_sec, end_sec, speaker). A
// re-chunk can shift a chunk's boundaries without changing its index; keeping
// the old timestamps would point search hits and get_chunk_context at audio
// the text no longer covers. recipe_id ($11) is refreshed too: a rebuilt
// chunk was made by this process's embed recipe (CONTRACT §1.9).
//
// embedding_stale is deliberately NOT touched on conflict. Clearing it here
// would be a lost update: a human accept that lands between the worker's
// overlay read and this insert sets the flag true, and an unconditional clear
// would drop that accept — it would never be replayed and never re-flagged.
// ClearEmbeddingStale runs afterwards instead, guarded by the watermark the
// overlay read returned. A brand-new row gets the column's `false` default.
var insertChunkSQL = `
	INSERT INTO transcript_chunks
	       (id, transcript_id, file_path, chunk_index, start_sec, end_sec,
	        text, source_text, speaker, embedding, recipe_id)
	VALUES (COALESCE(NULLIF($1, '')::uuid, gen_random_uuid()),
	        $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10, $11)
	ON CONFLICT (transcript_id, chunk_index) DO UPDATE
	SET text        = EXCLUDED.text,
	    source_text = EXCLUDED.source_text,
	    embedding   = EXCLUDED.embedding,
	    file_path   = EXCLUDED.file_path,
	    start_sec   = EXCLUDED.start_sec,
	    end_sec     = EXCLUDED.end_sec,
	    speaker     = EXCLUDED.speaker,
	    recipe_id   = EXCLUDED.recipe_id
`

// findingChunkAddressDoc — how a finding names its chunk, shared by every
// statement that resolves one (pruneChunksSQL, markChunkStaleForFindingSQL,
// listCorrectionsSQL):
//
// A finding is addressed by (transcript_id, chunk_index) whenever it recorded
// a chunk_index, and by chunk_id only when it did not. chunk_index is the
// address the replay uses (the overlay is keyed by it), so every other
// statement must resolve the SAME row. chunk_id is NOT reliable on its own:
// 25,442 of 32,337 live findings (2026-10-06) carry a UUIDv5 chunk_id while
// the row at their index has a random id from the ungated embed path, so a
// chunk_id-first lookup matches nothing for them. Wherever both resolve to a
// row they resolve to the same one (ids and indexes are paired by
// construction; verified live: 0 findings whose chunk_id names a row at a
// different index), so index-first addressing is a strict superset. The two
// arms are mutually exclusive, so a finding never matches two chunks.

// lockTailFindingsSQL row-locks the findings a prune to `keep` may retire,
// BEFORE any chunk row is touched. SetPatchState locks a finding and then its
// chunk; taking the finding locks first here gives the prune the same order,
// so an accept racing a rebuild waits instead of deadlocking. A decision that
// committed first is then retired by the prune (the state guard re-checks);
// one that waits sees `stale` afterwards and gets ErrPatchStateConflict.
var lockTailFindingsSQL = `
	SELECT f.id FROM transcript_findings f
	WHERE f.transcript_id = $1
	  AND (f.chunk_index >= $2
	       OR (f.chunk_index IS NULL AND f.chunk_id IN (
	           SELECT c.id FROM transcript_chunks c
	           WHERE c.transcript_id = $1 AND c.chunk_index >= $2)))
	ORDER BY f.id
	FOR UPDATE OF f
`

// pruneChunksSQL deletes a transcript's chunk rows at chunk_index >= $2 — the
// tail a re-chunk into FEWER chunks leaves behind — and, in the same statement,
// retires the findings addressed to that tail.
//
// Nothing has a foreign key to transcript_chunks (transcript_findings.chunk_id
// is a bare UUID, by design — CONTRACT §2.15), so the DELETE can never fail or
// cascade. Findings are NEVER deleted: those addressed to the tail in a state
// that may legally become `stale` ($4 = staleFromStates: proposed, accepted,
// applied) are moved to `stale` with reason $3 (chunk_changed) — exactly what
// the replay already does to an accepted/applied correction whose chunk_index
// no longer exists (applyOverlay's "orphaned" set). decided_at/decided_by are
// untouched, so the record of a human decision survives; rejected/reverted
// findings keep their state. Without the retire, accepting a proposed finding
// on a pruned chunk would flag no chunk for rebuild and sit `accepted`
// forever, invisible.
//
// "Addressed to the tail" follows the shared finding→chunk addressing (see
// findingChunkAddressDoc above): chunk_index >= $2, or — only for a
// finding with no chunk_index — a chunk_id naming a pruned row. Matching by
// chunk_id alone would miss every finding whose chunk_id never named a real
// row. A finding at chunk_index >= $2 is retired even when no row was pruned
// for it: the text it describes is not in the new projection either way.
var pruneChunksSQL = `
	WITH pruned AS (
	    DELETE FROM transcript_chunks
	    WHERE transcript_id = $1 AND chunk_index >= $2
	    RETURNING id
	), retired AS (
	    UPDATE transcript_findings f
	    SET patch_state  = 'stale',
	        stale_reason = $3
	    WHERE f.transcript_id = $1
	      AND f.patch_state = ANY($4)
	      AND (f.chunk_index >= $2
	           OR (f.chunk_index IS NULL AND f.chunk_id IN (SELECT id FROM pruned)))
	    RETURNING f.id
	)
	SELECT (SELECT count(*) FROM pruned), (SELECT count(*) FROM retired)
`

// PruneResult reports what one prune removed.
type PruneResult struct {
	Chunks   int // transcript_chunks rows deleted
	Findings int // findings retired to stale (never deleted)
}

// rowQueryer is the single-row query slice of pgx.Tx / pgxpool.Pool.
type rowQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// lockTailFindings takes the finding locks a prune to keep needs, before any
// chunk row is locked (see lockTailFindingsSQL).
func lockTailFindings(ctx context.Context, e execer, transcriptID string, keep int) error {
	if _, err := e.Exec(ctx, lockTailFindingsSQL, transcriptID, keep); err != nil {
		return fmt.Errorf("lock findings at chunk_index >= %d for transcript %s: %w", keep, transcriptID, err)
	}
	return nil
}

// pruneChunks runs pruneChunksSQL for one transcript, keeping chunk_index < keep.
// The caller must already hold the finding locks (lockTailFindings) in the
// same transaction.
func pruneChunks(ctx context.Context, q rowQueryer, transcriptID string, keep int) (PruneResult, error) {
	var r PruneResult
	if err := q.QueryRow(ctx, pruneChunksSQL, transcriptID, keep,
		patch.StaleReasonChunkChanged, staleFromStates).Scan(&r.Chunks, &r.Findings); err != nil {
		return PruneResult{}, fmt.Errorf("prune chunks >= %d for transcript %s: %w", keep, transcriptID, err)
	}
	return r, nil
}

// PruneChunks deletes the transcript's chunk rows at chunk_index >= keep and
// retires the findings addressed to them (see pruneChunksSQL), in one
// transaction that takes the finding locks first. It is the one-off cleanup
// behind `earmark prune-chunks --yes` for orphans written before InsertChunks
// pruned them itself. keep must be positive: a transcript is never pruned down
// to nothing.
func (db *DB) PruneChunks(ctx context.Context, transcriptID string, keep int) (PruneResult, error) {
	return db.pruneChunksTx(ctx, db.pool, transcriptID, keep)
}

func (db *DB) pruneChunksTx(ctx context.Context, b txBeginner, transcriptID string, keep int) (PruneResult, error) {
	if keep <= 0 {
		return PruneResult{}, fmt.Errorf("prune chunks for transcript %s: keep must be positive, got %d", transcriptID, keep)
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return PruneResult{}, fmt.Errorf("begin prune tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTailFindings(ctx, tx, transcriptID, keep); err != nil {
		return PruneResult{}, err
	}
	r, err := pruneChunks(ctx, tx, transcriptID, keep)
	if err != nil {
		return PruneResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PruneResult{}, fmt.Errorf("commit prune for transcript %s: %w", transcriptID, err)
	}
	return r, nil
}

// InsertChunks stores a transcript's freshly (re)built chunks with their
// embeddings, replacing the previous projection in ONE transaction.
//
// chunks must be the transcript's COMPLETE chunk set (indices 0..n-1), which is
// what every caller passes: the upsert refreshes rows 0..n-1, and the rows a
// previous chunking left at chunk_index >= n are pruned in the same
// transaction (pruneChunksSQL). Without the prune, a stale rebuild that
// re-chunks into fewer chunks leaves the old tail behind — orphans that still
// match searches and still carry findings. Chunks for several transcripts may
// be passed; each is pruned against its own highest index.
//
// Lock order: the findings the prune may retire are locked FIRST
// (lockTailFindingsSQL), then the chunk rows (upsert, prune). SetPatchState
// takes a finding and then its chunk, so both paths lock findings → chunks and
// an accept racing a rebuild waits rather than deadlocks. The embed recipe
// is registered first, in the same transaction: it touches only the recipes
// table, which no finding/chunk lock holder waits on, and every chunk written
// is stamped with it (CONTRACT §1.9) — including rows a rebuild refreshes.
func (db *DB) InsertChunks(ctx context.Context, chunks []Chunk) error {
	return db.insertChunks(ctx, db.pool, chunks)
}

func (db *DB) insertChunks(ctx context.Context, b txBeginner, chunks []Chunk) error {
	if len(chunks) == 0 {
		// Nothing to write — and nothing to prune against: never delete a
		// transcript's chunks on an empty rebuild.
		return nil
	}

	// keep[t] = highest chunk_index written for transcript t, plus one. Ordered
	// by first appearance so the lock and prune statements run deterministically.
	keep := map[string]int{}
	var order []string
	for _, c := range chunks {
		k, ok := keep[c.TranscriptID]
		if !ok {
			order = append(order, c.TranscriptID)
		}
		if c.ChunkIndex+1 > k {
			keep[c.TranscriptID] = c.ChunkIndex + 1
		}
	}

	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin chunk tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	recipeID, err := registerRecipe(ctx, tx, db.currentEmbedRecipe())
	if err != nil {
		return fmt.Errorf("chunk recipe: %w", err)
	}
	for _, tid := range order {
		if err := lockTailFindings(ctx, tx, tid, keep[tid]); err != nil {
			return err
		}
	}
	for _, c := range chunks {
		if _, err := tx.Exec(ctx, insertChunkSQL,
			c.ID, c.TranscriptID, c.FilePath, c.ChunkIndex, c.StartSec, c.EndSec,
			c.Text, c.SourceText, c.Speaker, pgvector.NewVector(c.Embedding), recipeID,
		); err != nil {
			return fmt.Errorf("insert chunk %d: %w", c.ChunkIndex, err)
		}
	}
	for _, tid := range order {
		r, err := pruneChunks(ctx, tx, tid, keep[tid])
		if err != nil {
			return err
		}
		if r.Chunks > 0 || r.Findings > 0 {
			db.log.Info("pruned orphan chunks left by a previous chunking",
				"transcript_id", tid, "kept", keep[tid],
				"pruned_chunks", r.Chunks, "retired_findings", r.Findings)
		}
	}
	return tx.Commit(ctx)
}

// chunkedTranscriptsSQL pages through every transcript that HAS chunk rows,
// in keyset order — the `earmark prune-chunks` walk. Read-only.
const chunkedTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		WHERE EXISTS (
			SELECT 1 FROM transcript_chunks c WHERE c.transcript_id = t.id
		)
		  AND ` + transcriptKeysetPredicate + `
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $3
	`

// GetChunkedTranscripts returns one keyset page (at most limit rows, after
// cursor) of transcripts that have at least one chunk row. Read-only.
func (db *DB) GetChunkedTranscripts(ctx context.Context, after TranscriptCursor, limit int) ([]*Transcript, error) {
	return getTranscriptPage(ctx, db.pool, chunkedTranscriptsSQL, after, limit, "chunked transcripts")
}

// StoredChunkHash is one stored chunk's index and the fingerprint of its
// PRISTINE text (patch.ChunkHash of COALESCE(source_text, text)).
type StoredChunkHash struct {
	ChunkIndex int
	SHA256     string
}

// storedChunkHashesSQL fingerprints a transcript's stored chunks server-side,
// so comparing a whole transcript against a re-chunk never ships its text.
// Legacy rows (source_text NULL) carry no corrections, so their text IS
// pristine. The hash matches patch.ChunkHash (hex SHA-256 of the UTF-8 bytes).
const storedChunkHashesSQL = `
	SELECT chunk_index,
	       encode(sha256(convert_to(COALESCE(source_text, text), 'UTF8')), 'hex')
	FROM transcript_chunks
	WHERE transcript_id = $1
	ORDER BY chunk_index
`

// GetStoredChunkHashes returns the transcript's stored chunks as (index,
// pristine-text hash), ordered by chunk_index. Read-only.
func (db *DB) GetStoredChunkHashes(ctx context.Context, transcriptID string) ([]StoredChunkHash, error) {
	return getStoredChunkHashes(ctx, db.pool, transcriptID)
}

func getStoredChunkHashes(ctx context.Context, q rowQuerier, transcriptID string) ([]StoredChunkHash, error) {
	rows, err := q.Query(ctx, storedChunkHashesSQL, transcriptID)
	if err != nil {
		return nil, fmt.Errorf("query stored chunk hashes for transcript %s: %w", transcriptID, err)
	}
	defer rows.Close()
	var out []StoredChunkHash
	for rows.Next() {
		var h StoredChunkHash
		if err := rows.Scan(&h.ChunkIndex, &h.SHA256); err != nil {
			return nil, fmt.Errorf("scan stored chunk hash: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (stored chunk hashes): %w", err)
	}
	return out, nil
}

// EmbedDocuments delegates to the openai.Embeddings client's DOCUMENT path —
// passages stored/indexed in transcript_chunks.embedding. For nomic-embed-text
// each input is prefixed with "search_document: ". Never use this for a search
// query (use EmbedQuery) — the two embedding sides must diverge.
func (db *DB) EmbedDocuments(texts []string) ([][]float32, error) {
	return db.embedder().EmbedDocuments(texts)
}

// EmbedDocumentsWithUsage is EmbedDocuments plus the provider-reported token
// usage (which Ollama may leave zeroed).
func (db *DB) EmbedDocumentsWithUsage(texts []string) ([][]float32, openai.EmbeddingUsage, error) {
	return db.embedder().EmbedDocumentsWithUsage(texts)
}

// EmbedQuery delegates to the openai.Embeddings client's QUERY path — a single
// search query embedded for semantic search. For nomic-embed-text the query is
// prefixed with "search_query: ". Never use this to embed a stored passage (use
// EmbedDocuments).
func (db *DB) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	return db.embedder().EmbedQuery(ctx, query)
}

// ─── Run metrics (per-run observability, CONTRACT §1.5) ──────────────────────

// EmbedMetrics is the embed worker's slice of run_metrics columns.
type EmbedMetrics struct {
	JobID        string
	StartedAt    time.Time
	FinishedAt   time.Time
	Model        string
	ChunkCount   int
	PromptTokens *int // provider-reported; nil when Ollama leaves usage zeroed
	TotalTokens  *int // authoritative local tokenizer count; nil (NULL) when unknown — a chunk failed to tokenize
}

// EvalMetrics is the LLM-judge's slice of run_metrics columns (CONTRACT §1.5).
// It is the fourth column-selective writer (after the monitor, runner, and embed
// worker). FinishedAt is the per-job eval-completion marker: a job has been
// judged iff run_metrics.eval_finished_at IS NOT NULL.
//
// One value describes ONE judge attempt, which either succeeded or failed:
//
//   - Success: FinishedAt is set (the latch) and FailedAt is zero. Written by
//     upsertEvalMetricsSQL, which also clears any earlier failure record.
//   - Failure: FinishedAt is ZERO (never latched) and FailedAt is set, with
//     FailedChunks / Error describing what went wrong. Written by
//     recordEvalFailureSQL, which touches only the eval_failed_* / eval_error
//     columns — so a failed re-judge of an already-latched job never erases the
//     earlier successful run's latch or counts.
type EvalMetrics struct {
	JobID      string
	StartedAt  time.Time
	FinishedAt time.Time // the latch; zero on a failed attempt
	Model      string    // judge model id (chat client's Model()) — the REQUESTED model
	// ResolvedModel is the model(s) the endpoint reported serving the run
	// (comma-joined if a router fell back mid-run); "" → NULL.
	ResolvedModel string
	Chunks        int // ChunksEvaluated
	Skipped       int // ChunksSkipped (transient per-chunk judge errors)
	Findings      int // FindingsFound

	// Failure record (zero on success).
	FailedAt     time.Time // when the failed attempt ended
	FailedChunks int       // chunks the judge could not evaluate
	Error        string    // short reason (first judge error / persist error)
}

// Failed reports whether m records a failed judge attempt (nothing latched).
func (m EvalMetrics) Failed() bool { return m.FinishedAt.IsZero() }

// UpsertAudioBytes records the audio file size for a job (the monitor's slice of
// run_metrics). Best-effort: callers should log-and-continue on error so a
// metrics write never fails enqueue. Only the audio_bytes column is touched, so
// it never clobbers the runner's or embed worker's columns on the same row.
func (db *DB) UpsertAudioBytes(ctx context.Context, jobID string, bytes int64) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO run_metrics (job_id, audio_bytes)
		VALUES ($1, $2)
		ON CONFLICT (job_id) DO UPDATE
		SET audio_bytes = EXCLUDED.audio_bytes,
		    updated_at  = now()
	`, jobID, bytes)
	if err != nil {
		return fmt.Errorf("upsert audio_bytes: %w", err)
	}
	return nil
}

// UpsertEmbedMetrics records embedding timing, model, chunk count, and token
// counts for a job (the embed worker's slice of run_metrics). Only the embed_*
// columns are written, so it never clobbers the monitor's audio_bytes or the
// runner's transcription columns on the same row.
//
// Token mapping (see CONTRACT §1.5): embed_total_tokens is the authoritative
// local tokenizer count summed across the embedded chunk texts — but NULL
// (m.TotalTokens == nil) when any chunk failed to tokenize, so a partial count is
// never stored as if it were complete; embed_prompt_tokens is the
// provider-reported usage, stored only when non-zero (Ollama frequently leaves it
// at 0), nullable otherwise.
func (db *DB) UpsertEmbedMetrics(ctx context.Context, m EmbedMetrics) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO run_metrics
		       (job_id, embed_started_at, embed_finished_at, embed_model,
		        embed_chunk_count, embed_prompt_tokens, embed_total_tokens)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (job_id) DO UPDATE
		SET embed_started_at    = EXCLUDED.embed_started_at,
		    embed_finished_at   = EXCLUDED.embed_finished_at,
		    embed_model         = EXCLUDED.embed_model,
		    embed_chunk_count   = EXCLUDED.embed_chunk_count,
		    embed_prompt_tokens = EXCLUDED.embed_prompt_tokens,
		    embed_total_tokens  = EXCLUDED.embed_total_tokens,
		    updated_at          = now()
	`, m.JobID, m.StartedAt, m.FinishedAt, m.Model,
		m.ChunkCount, m.PromptTokens, m.TotalTokens)
	if err != nil {
		return fmt.Errorf("upsert embed metrics: %w", err)
	}
	return nil
}

// upsertEvalMetricsSQL is the column-selective UPSERT for the eval slice of
// run_metrics, used for a SUCCESSFUL judge run. A package-level var (not a
// constant) so tests can assert its shape — that it touches ONLY the eval_*
// columns + updated_at, never clobbering the monitor's audio_bytes, the runner's
// transcription slice, or the embed worker's columns on the same job_id row. It
// also clears the failure record (eval_failed_at / eval_failed_chunks /
// eval_error) so a re-judged job drops out of the eval-error backfill.
//
// Parameter order: $1=job_id $2=eval_started_at $3=eval_finished_at $4=eval_model
//
//	$5=eval_chunks $6=eval_skipped $7=eval_findings $8=eval_resolved_model
var upsertEvalMetricsSQL = `
	INSERT INTO run_metrics
	       (job_id, eval_started_at, eval_finished_at, eval_model,
	        eval_chunks, eval_skipped, eval_findings, eval_resolved_model)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	ON CONFLICT (job_id) DO UPDATE
	SET eval_started_at    = EXCLUDED.eval_started_at,
	    eval_finished_at   = EXCLUDED.eval_finished_at,
	    eval_model         = EXCLUDED.eval_model,
	    eval_resolved_model = EXCLUDED.eval_resolved_model,
	    eval_chunks        = EXCLUDED.eval_chunks,
	    eval_skipped       = EXCLUDED.eval_skipped,
	    eval_findings      = EXCLUDED.eval_findings,
	    eval_failed_at     = NULL,
	    eval_failed_chunks = NULL,
	    eval_error         = NULL,
	    updated_at         = now()
`

// recordEvalFailureSQL records a FAILED judge attempt. It deliberately does not
// write eval_finished_at (the latch) — that is the whole point: a failure must
// stay re-judgeable — nor the success columns, so a failed re-judge of a job
// that was latched earlier leaves that run's record intact. Package var for the
// same shape test as upsertEvalMetricsSQL.
//
// Parameter order: $1=job_id $2=eval_failed_at $3=eval_failed_chunks $4=eval_error
var recordEvalFailureSQL = `
	INSERT INTO run_metrics (job_id, eval_failed_at, eval_failed_chunks, eval_error)
	VALUES ($1, $2, $3, $4)
	ON CONFLICT (job_id) DO UPDATE
	SET eval_failed_at     = EXCLUDED.eval_failed_at,
	    eval_failed_chunks = EXCLUDED.eval_failed_chunks,
	    eval_error         = EXCLUDED.eval_error,
	    updated_at         = now()
`

// maxEvalErrorLen bounds eval_error so a pathological upstream error body can't
// bloat run_metrics.
const maxEvalErrorLen = 500

// UpsertEvalMetrics records one judge attempt for a job (the eval layer's slice
// of run_metrics, CONTRACT §1.5). A successful attempt (m.FinishedAt set) writes
// the eval_* columns including the eval_finished_at latch and clears any prior
// failure; a failed attempt (m.Failed()) writes only the failure record and
// never the latch. Only eval columns are touched, so it never clobbers the
// monitor's, runner's, or embed worker's columns on the same row.
//
// Best-effort: callers should log-and-continue on error so a metrics write never
// fails the underlying eval/embed step.
func (db *DB) UpsertEvalMetrics(ctx context.Context, m EvalMetrics) error {
	return upsertEvalMetrics(ctx, db.pool, m)
}

func upsertEvalMetrics(ctx context.Context, ex execer, m EvalMetrics) error {
	if m.Failed() {
		failedAt := m.FailedAt
		if failedAt.IsZero() {
			failedAt = time.Now()
		}
		reason := m.Error
		if r := []rune(reason); len(r) > maxEvalErrorLen {
			reason = string(r[:maxEvalErrorLen])
		}
		if _, err := ex.Exec(ctx, recordEvalFailureSQL,
			m.JobID, failedAt, m.FailedChunks, nonEmpty(reason)); err != nil {
			return fmt.Errorf("record eval failure: %w", err)
		}
		return nil
	}
	if _, err := ex.Exec(ctx, upsertEvalMetricsSQL,
		m.JobID, m.StartedAt, m.FinishedAt, m.Model,
		m.Chunks, m.Skipped, m.Findings, nonEmpty(m.ResolvedModel)); err != nil {
		return fmt.Errorf("upsert eval metrics: %w", err)
	}
	return nil
}

// ─── Book metadata (CONTRACT §1.6) ───────────────────────────────────────────

// upsertBookMetadataSQL is the column-selective UPSERT for book_metadata.
// It is a package-level variable (not a constant) so tests can inspect the
// SQL shape to catch regressions — e.g. verifying that bias_terms is present
// and not accidentally COALESCE-guarded. A full round-trip test requires
// testcontainers (M-8).
//
// Parameter order: $1=book_dir $2=title $3=author $4=narrator $5=series
//
//	$6=asin $7=chapters(jsonb) $8=bias_terms $9=source
//	$10=description $11=genres(text[]) $12=isbn
//
// description/genres/isbn follow the ABS-enrichment rule: a non-NULL value from
// a re-lookup overwrites (refreshes) the stored one; NULL (a PathProvider call,
// or ABS returning nothing) keeps it.
// upsertBookMetadataSQL: catalogue columns are COALESCE-guarded (a sparser
// lookup never clears them) EXCEPT when the lookup resolved identity as a
// conflict: then they are cleared, because whatever an earlier match attached
// belongs to another book (CONTRACT §1.6). asin_source / identity_status are
// written as a pair whenever the provider resolved identity (status non-NULL);
// a lookup that resolved nothing (path-only, ABS down) keeps both.
var upsertBookMetadataSQL = `
	INSERT INTO book_metadata
	       (book_dir, title, author, narrator, series, asin, chapters, bias_terms, source,
	        description, genres, isbn, asin_source, identity_status, updated_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10, $11, $12, $13, $14, now())
	ON CONFLICT (book_dir) DO UPDATE
	SET title       = EXCLUDED.title,
	    author      = EXCLUDED.author,
	    narrator = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.narrator, book_metadata.narrator) END,
	    series = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.series, book_metadata.series) END,
	    asin = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.asin, book_metadata.asin) END,
	    chapters = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.chapters, book_metadata.chapters) END,
	    description = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.description, book_metadata.description) END,
	    genres = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.genres, book_metadata.genres) END,
	    isbn = CASE WHEN EXCLUDED.identity_status = 'conflict' THEN NULL ELSE COALESCE(EXCLUDED.isbn, book_metadata.isbn) END,
	    asin_source     = CASE WHEN EXCLUDED.identity_status IS NOT NULL THEN EXCLUDED.asin_source
	                           ELSE book_metadata.asin_source END,
	    identity_status = COALESCE(EXCLUDED.identity_status, book_metadata.identity_status),
	    bias_terms = EXCLUDED.bias_terms,
	    source      = EXCLUDED.source,
	    updated_at  = now()
`

// UpsertBookMetadata writes or refreshes the book_metadata row for a book
// directory. The UPSERT is column-selective: it always updates title, author,
// source, and bias_terms (every call re-derives bias_terms from the current
// meta so the list stays current when metadata improves), and additionally
// updates narrator, series, asin, chapters, description, genres, and isbn when
// the provider returned them (non-zero values only — a PathProvider result
// never clobbers ABS-sourced data because PathProvider sets none of those
// fields). A re-lookup that does return them overwrites the stored values.
//
// bias_terms is derived by calling metaprovider.DeriveBiasTerms(meta) and is
// always written — even when the derived list is empty (an empty array is
// stored as NULL to stay consistent with "not yet populated" for other
// nullable columns). The runner reads bias_terms to drive NeMo word-boosting
// (CONTRACT §1.6, PR 5).
//
// chapters is serialised as JSONB when non-empty; a nil or empty slice leaves
// the column NULL (not an empty array), consistent with the "not yet populated"
// sentinel used by chapter readers. genres follows the same rule.
//
// Best-effort: callers must log and continue on error so a metadata write
// never fails enqueue. A missing row in book_metadata is always a no-op for
// the rest of the pipeline.
func (db *DB) UpsertBookMetadata(ctx context.Context, bookDir string, meta metaprovider.BookMeta) error {
	return upsertBookMetadata(ctx, db.pool, bookDir, meta)
}

// upsertBookMetadata is UpsertBookMetadata against any execer, so the bound
// arguments are execution-testable with pgxmock.
func upsertBookMetadata(ctx context.Context, ex execer, bookDir string, meta metaprovider.BookMeta) error {
	// Serialise chapters to JSONB; nil when no chapters (leave column NULL).
	var chaptersJSON []byte
	if len(meta.Chapters) > 0 {
		var err error
		chaptersJSON, err = json.Marshal(meta.Chapters)
		if err != nil {
			return fmt.Errorf("marshal chapters: %w", err)
		}
	}

	// Derive ASR bias terms from the current metadata. An empty list is stored
	// as NULL (nil slice) rather than an empty array — consistent with the
	// "not yet populated" sentinel used by other nullable columns.
	biasTerms := metaprovider.DeriveBiasTerms(meta)
	var biasTermsArg any
	if len(biasTerms) > 0 {
		biasTermsArg = biasTerms
	}
	var genresArg any
	if len(meta.Genres) > 0 {
		genresArg = meta.Genres
	}

	// Optional enrichment columns: "" → NULL via a nil *string so the COALESCE
	// in the UPSERT keeps whatever a richer provider stored earlier.
	_, err := ex.Exec(ctx, upsertBookMetadataSQL,
		bookDir, meta.Title, meta.Author,
		nonEmpty(meta.Narrator), nonEmpty(meta.Series), nonEmpty(meta.ASIN),
		chaptersJSON, biasTermsArg, meta.Source,
		nonEmpty(meta.Description), genresArg, nonEmpty(meta.ISBN),
		nonEmpty(meta.ASINSource), nonEmpty(meta.IdentityStatus))
	if err != nil {
		return fmt.Errorf("upsert book_metadata: %w", err)
	}
	return nil
}

// nonEmpty maps "" to a nil *string (SQL NULL), else a pointer to s.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// GetBookChapters reads the chapters JSONB column from book_metadata for the
// given book directory. Returns nil (not an error) when no row exists or
// chapters is NULL — callers treat nil as "no chapter data yet".
func (db *DB) GetBookChapters(ctx context.Context, bookDir string) ([]metaprovider.Chapter, error) {
	var chaptersJSON []byte
	err := db.pool.QueryRow(ctx, `
		SELECT chapters FROM book_metadata WHERE book_dir = $1
	`, bookDir).Scan(&chaptersJSON)
	if errors.Is(err, pgx.ErrNoRows) || chaptersJSON == nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get book chapters: %w", err)
	}
	return decodeChapters(chaptersJSON)
}

// decodeChapters unmarshals a book_metadata.chapters JSONB value and cleans
// the titles on read (metaprovider.CleanChapterTitles). Rows written before
// ingest-time cleaning still hold filename-debris titles such as
// "12 - Project Hail Mary: Chapter 11"; cleaning here makes every reader see
// clean titles without rewriting the stored row (the stored original stays the
// source of truth, and a re-lookup — `earmark backfill-metadata --yes` — then
// stores the cleaned title plus RawTitle).
//
// Cleaning is not idempotent in general, so a list must be cleaned at most
// once: when any entry already carries RawTitle the row was cleaned at ingest
// and is returned exactly as stored. A row ingest left unchanged has no
// RawTitle, but re-cleaning an unchanged list is a no-op.
func decodeChapters(chaptersJSON []byte) ([]metaprovider.Chapter, error) {
	var chapters []metaprovider.Chapter
	if err := json.Unmarshal(chaptersJSON, &chapters); err != nil {
		return nil, fmt.Errorf("unmarshal chapters: %w", err)
	}
	for _, c := range chapters {
		if c.RawTitle != "" {
			return chapters, nil
		}
	}
	return metaprovider.CleanChapterTitles(chapters), nil
}

// ─── Search ──────────────────────────────────────────────────────────────────

// Search performs a vector-similarity search over transcript_chunks.
func (db *DB) Search(ctx context.Context, query string, limit int, threshold float64) ([]SearchResultWithMetadata, error) {
	vec, err := db.embedder().EmbedQuery(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	return db.findSimilar(ctx, vec, limit, threshold)
}

func (db *DB) findSimilar(ctx context.Context, vec []float32, limit int, threshold float64) ([]SearchResultWithMetadata, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT
			c.id,
			c.text,
			c.file_path,
			c.chunk_index,
			c.start_sec,
			c.end_sec,
			c.speaker,
			1 - (c.embedding <=> $1) AS similarity,
			(SELECT COUNT(*) FROM transcript_chunks WHERE transcript_id = c.transcript_id) AS total_chunks
		FROM transcript_chunks c
		WHERE ($3 = 0 OR 1 - (c.embedding <=> $1) >= $3)
		ORDER BY c.embedding <=> $1
		LIMIT $2
	`, pgvector.NewVector(vec), limit, threshold)
	if err != nil {
		return nil, fmt.Errorf("similarity query: %w", err)
	}
	defer rows.Close()

	return db.scanResults(ctx, db.pool, rows)
}

// searchInBookSQL is the book-scoped semantic search.
//
// CRITICAL — why this deliberately does NOT use the HNSW index: an HNSW ANN scan
// finds the global top-K nearest chunks first and *then* applies the WHERE
// filter, so a selective single-book filter (a few hundred chunks out of the
// whole library) under-returns — most of the ANN top-K belong to other books and
// get filtered away, leaving far fewer than `limit` hits (the well-known
// filtered-ANN recall problem). Instead we narrow to the book FIRST via the
// btree on file_path (`transcript_chunks_file_path_idx`, usable under C-collation
// for the `LIKE prefix || '%'` prefix), then do an EXACT distance scan + order
// over just that book's chunks. Exact ordering over a few-hundred-row set is both
// fast and recall-perfect — no ANN approximation. $1=vec, $2=limit, $3=dir
// prefix ("<dir>/%"), $4=threshold (0 disables).
var searchInBookSQL = `
	SELECT
		c.id,
		c.text,
		c.file_path,
		c.chunk_index,
		c.start_sec,
		c.end_sec,
		c.speaker,
		1 - (c.embedding <=> $1) AS similarity,
		(SELECT COUNT(*) FROM transcript_chunks WHERE transcript_id = c.transcript_id) AS total_chunks
	FROM transcript_chunks c
	WHERE c.file_path LIKE $3 ESCAPE '\'
	  AND ($4 = 0 OR 1 - (c.embedding <=> $1) >= $4)
	ORDER BY c.embedding <=> $1
	LIMIT $2
`

// SearchInBook performs a vector-similarity search scoped to one book directory.
// It embeds the query, then runs an exact (non-HNSW) distance scan over only that
// book's chunks — see searchInBookSQL for why HNSW is bypassed here. dir must be
// an exact book_dir as returned by GetBookSummaries.
func (db *DB) SearchInBook(ctx context.Context, query, dir string, limit int, threshold float64) ([]SearchResultWithMetadata, error) {
	vec, err := db.embedder().EmbedQuery(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	return db.searchInBook(ctx, db.pool, vec, dir, limit, threshold)
}

// searchInBook is the querier-parameterized core of SearchInBook, split out so
// the exact-scan query + scan path is testable against a mock pool. The dir
// prefix is LIKE-escaped so a book name containing %, _, or \ can't widen scope.
func (db *DB) searchInBook(ctx context.Context, q rowScanner, vec []float32, dir string, limit int, threshold float64) ([]SearchResultWithMetadata, error) {
	prefix := likePrefix(dir) + "/%"
	rows, err := q.Query(ctx, searchInBookSQL, pgvector.NewVector(vec), limit, prefix, threshold)
	if err != nil {
		return nil, fmt.Errorf("book similarity query: %w", err)
	}
	defer rows.Close()
	return db.scanResults(ctx, q, rows)
}

// textSearchSQL is the trigram-ranked full-text search query used by TextSearch.
// It is a package-level variable (not a constant) solely so that tests can
// inspect the SQL shape and catch regressions to the old ILIKE-only form.
//
// A chunk matches on either of two arms (CONTRACT §2.2.1 text_search_audiobooks):
//   - `text % $1` — pg_trgm similarity (transcript_chunks_text_trgm_idx). pg_trgm
//     already lowercases and splits words on non-alphanumerics, so this arm is
//     insensitive to case and punctuation without any folding;
//   - `search_fold(text) LIKE '%' || search_fold($1) || '%'` — the substring
//     fallback, with both sides in search_fold's normal form (migration 00030:
//     apostrophes deleted, lowercased, every run of non-alphanumerics one space,
//     trimmed), served by the expression index transcript_chunks_text_fold_trgm_idx.
//     A quote typed without its punctuation still matches a Nemotron chunk that
//     has a comma or full stop inside it, and the reverse. LIKE's own
//     metacharacters (% _ \) are punctuation to the fold, so in a query they
//     become word separators like any other punctuation (`bl__d` folds to `bl d`
//     and matches `bl-d` or `bl d`), never wildcards. A query that folds to
//     nothing (punctuation only) gets no fallback match. The fold is
//     locale-independent (ICU root collation), so non-ASCII letters fold the
//     same on any cluster.
//
// The arms are a UNION rather than one OR on purpose: GIN trigram matches are
// lossy, and for a short query the `%` arm's index scan returns most of the
// table for recheck. Under an OR every one of those rows would also have its
// text folded again during the recheck (~1.5x the query time measured on 44k
// chunks); as separate scans each arm rechecks only its own condition.
//
// Ranking is unchanged: `similarity(c.text, $1) DESC`, then chunk order. The
// returned text is the chunk text as stored; only matching sees the folded form.
var textSearchSQL = `
	WITH hits AS (
		SELECT id FROM transcript_chunks WHERE text % $1
		UNION
		SELECT id FROM transcript_chunks
		 WHERE search_fold($1) <> ''
		   AND search_fold(text) LIKE '%' || search_fold($1) || '%'
	)
	SELECT
		c.id,
		c.text,
		c.file_path,
		c.chunk_index,
		c.start_sec,
		c.end_sec,
		c.speaker,
		similarity(c.text, $1) AS similarity,
		(SELECT COUNT(*) FROM transcript_chunks WHERE transcript_id = c.transcript_id) AS total_chunks
	FROM transcript_chunks c
	JOIN hits h ON h.id = c.id
	ORDER BY similarity(c.text, $1) DESC, c.chunk_index ASC
	LIMIT $2
`

// rowQuerier is the narrow slice of the pgx pool API that TextSearch needs to
// run a query. Both *pgxpool.Pool and pgxmock.PgxPoolIface satisfy it, which
// lets TextSearch be exercised at execution level by a pure-Go mock pool in
// tests (no live Postgres required).
type rowQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// rowScanner extends rowQuerier with QueryRow, the slice needed by queries that
// fetch a single row plus a follow-up list (e.g. GetTrackDetail). Both
// *pgxpool.Pool and pgxmock.PgxPoolIface satisfy it, so the single-row + chunk
// path is execution-testable with a mock pool.
type rowScanner interface {
	rowQuerier
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// TextSearch performs a trigram full-text search over transcript_chunks: a
// chunk matches when it is trigram-similar to query (pg_trgm `%`) or contains it
// as a substring once both are folded by search_fold (case, punctuation and
// apostrophes ignored). Results are ranked by similarity(text, query)
// descending, best match first. See textSearchSQL for the query and the
// indexes each arm uses.
func (db *DB) TextSearch(ctx context.Context, query string, limit int) ([]SearchResultWithMetadata, error) {
	return db.textSearch(ctx, db.pool, query, limit)
}

// textSearch is the querier-parameterized core of TextSearch, split out so the
// query execution + scan path can be tested against a mock pool.
func (db *DB) textSearch(ctx context.Context, q rowScanner, query string, limit int) ([]SearchResultWithMetadata, error) {
	rows, err := q.Query(ctx, textSearchSQL, query, limit)
	if err != nil {
		return nil, fmt.Errorf("text search query: %w", err)
	}
	defer rows.Close()

	return db.scanResults(ctx, q, rows)
}

// textSearchInBookSQL is textSearchSQL scoped to one book directory: the same
// two-arm trigram search, with the chunk's file_path constrained to that book's
// tracks ($3 is the dir prefix, e.g. "<dir>/%") in both arms. Same SELECT/scan
// shape as textSearchSQL so scanResults is reused unchanged.
var textSearchInBookSQL = `
	WITH hits AS (
		SELECT id FROM transcript_chunks
		 WHERE file_path LIKE $3 ESCAPE '\'
		   AND text % $1
		UNION
		SELECT id FROM transcript_chunks
		 WHERE file_path LIKE $3 ESCAPE '\'
		   AND search_fold($1) <> ''
		   AND search_fold(text) LIKE '%' || search_fold($1) || '%'
	)
	SELECT
		c.id,
		c.text,
		c.file_path,
		c.chunk_index,
		c.start_sec,
		c.end_sec,
		c.speaker,
		similarity(c.text, $1) AS similarity,
		(SELECT COUNT(*) FROM transcript_chunks WHERE transcript_id = c.transcript_id) AS total_chunks
	FROM transcript_chunks c
	JOIN hits h ON h.id = c.id
	ORDER BY similarity(c.text, $1) DESC, c.chunk_index ASC
	LIMIT $2
`

// TextSearchInBook runs the trigram text search scoped to a single book
// directory (the per-book search box on the book-detail page). dir is an exact
// book_dir as returned by GetBookSummaries; matching is restricted to chunks
// whose file_path is under "<dir>/". Reuses the same SELECT/scan shape as
// TextSearch.
func (db *DB) TextSearchInBook(ctx context.Context, dir, query string, limit int) ([]SearchResultWithMetadata, error) {
	return db.textSearchInBook(ctx, db.pool, dir, query, limit)
}

// textSearchInBook is the querier-parameterized core of TextSearchInBook. The
// dir prefix is built with a LIKE-escape so a book whose name contains %, _, or
// \ can't widen the match.
func (db *DB) textSearchInBook(ctx context.Context, q rowScanner, dir, query string, limit int) ([]SearchResultWithMetadata, error) {
	prefix := likePrefix(dir) + "/%"
	rows, err := q.Query(ctx, textSearchInBookSQL, query, limit, prefix)
	if err != nil {
		return nil, fmt.Errorf("book text search query: %w", err)
	}
	defer rows.Close()
	return db.scanResults(ctx, q, rows)
}

// likePrefix escapes LIKE metacharacters (%, _, \) in a literal so it can be
// used as an exact prefix in a `... LIKE prefix || '%'` pattern. Postgres LIKE
// uses backslash as the default escape character.
func likePrefix(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// scanResults scans a result set from findSimilar, TextSearch, or
// GetChunkContext, populating Author/Title from the MetadataProvider plus the
// per-book fields (ChapterIndex/ChapterTitle, TotalChapters, Series,
// FileChecksum) and the per-chunk WordCount.
//
// Two phases, and the order is load-bearing: the result set is read to the end
// and CLOSED first (scanResultRows), and only then is it enriched. While rows
// is open it holds a pool connection, and the enrichment reads go through q —
// db.pool in production — which acquires a second one. Enriching inside the
// rows loop made every search hold two connections at once, so a burst of more
// concurrent searches than the pool has connections deadlocked it: each held
// one and waited forever for another (the 2026-11-01 earmark-mcp outage).
// TestScanResultsClosesRowsBeforeEnrichment pins the order.
//
// Chapter mapping: chunk start_sec is TRACK-relative (one ASR transcript per
// audio file) while book_metadata.chapters is BOOK-absolute across the
// concatenated tracks, so the chunk's track offset within the book must be added
// before the lookup — see metaprovider.ChapterForTrackSec. Both the chapter list
// and the book's track rows are loaded once per distinct book_dir
// (loadBookContext) and cached for the result set; two small reads per book are
// acceptable here because a search result set is ≤50 rows and touches 1–3 books,
// and it keeps the hot chunk SELECTs join-free (a JOIN on the vector path risks
// defeating the HNSW index).
//
// When the chapter list is empty, or the book offset cannot be established (an
// unknown/NULL preceding track duration), ChapterIndex/ChapterTitle stay zero and
// the MCP formatter suppresses the label (CONTRACT §2.2.1) — a missing label
// beats a plausible wrong one.
func (db *DB) scanResults(ctx context.Context, q rowScanner, rows pgx.Rows) ([]SearchResultWithMetadata, error) {
	results, err := scanResultRows(rows)
	if err != nil {
		return nil, err
	}

	// Cache per-book context (chapters + track rows) per book_dir to avoid
	// redundant DB reads within one result set.
	bookCache := make(map[string]bookContext)

	for i := range results {
		r := &results[i]

		// Derive Author/Title using the layout-aware provider so that both
		// 3-level (author/title/track) and 2-level (author/book.m4b) collections
		// return correct labels. Chapter is the audio filename (sans path), which
		// is meaningful for multi-track books and empty-ish for single-file ones.
		bookMeta, _ := db.meta.Lookup(ctx, r.FilePath, r.FilePath)
		r.Author, r.Title = bookMeta.Author, bookMeta.Title
		r.Chapter = filepath.Base(r.FilePath)

		// Word count of the full chunk text (the MCP citation line renders it
		// only when > 0).
		r.WordCount = len(strings.Fields(r.Content))

		bookDir := filepath.Dir(r.FilePath)
		bc, seen := bookCache[bookDir]
		if !seen {
			bc, err = db.loadBookContext(ctx, q, bookDir)
			if err != nil {
				db.log.Debug("book context lookup failed (continuing without chapter label)",
					"book_dir", bookDir, "error", err)
			}
			bookCache[bookDir] = bc // cache even on (partial) error
		}
		r.TotalChapters = len(bc.chapters)
		r.Series = bc.series

		// Chapter mapping: translate the track-relative start_sec into
		// book-absolute time using the chunk's track offset within the book.
		if ti := bc.trackIndex(r.FilePath); ti >= 0 {
			r.FileChecksum = bc.tracks[ti].checksum
			if idx, title, ok := metaprovider.ChapterForTrackSec(bc.chapters, bc.durations, ti, r.StartSec); ok {
				r.ChapterIndex = idx
				r.ChapterTitle = title
			}
		}
	}
	// Enrichment failures are nonfatal (a missing label beats a failed
	// search), but a cancelled or expired context is not an enrichment
	// failure: every read after it failed, so the results are missing their
	// enrichment for a reason the caller must see — an MCP tool call that ran
	// out of time has to report the timeout, not a quietly degraded result.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("enrich search results: %w", err)
	}
	return results, nil
}

// scanResultRows reads the 9 search-result columns of every row and closes
// rows before returning, on success and on error alike, so the connection
// behind it is back in the pool before scanResults issues any follow-up read.
// It issues no queries of its own.
func scanResultRows(rows pgx.Rows) ([]SearchResultWithMetadata, error) {
	defer rows.Close()

	var results []SearchResultWithMetadata
	for rows.Next() {
		var r SearchResultWithMetadata
		var speaker *string
		if err := rows.Scan(
			&r.ID, &r.Content, &r.FilePath,
			&r.ChunkIndex, &r.StartSec, &r.EndSec,
			&speaker, &r.Similarity, &r.TotalChunks,
		); err != nil {
			return nil, fmt.Errorf("scan result: %w", err)
		}
		r.Speaker = speaker
		r.ChunkID = r.ID
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (scan results): %w", err)
	}
	return results, nil
}

// getBookMetaQ reads the per-book enrichment columns search results need —
// `chapters` (JSONB) and `series` (TEXT) — from book_metadata in ONE round trip,
// using the supplied rowScanner so scanResults can be exercised against a mock
// pool in tests without hitting db.pool (which may be nil in test doubles).
//
// Both columns are nullable and a missing row is not an error: a book with no
// book_metadata row simply carries no chapter label and no series.
func (db *DB) getBookMetaQ(ctx context.Context, q rowScanner, bookDir string) ([]metaprovider.Chapter, []metaprovider.SeriesRef, error) {
	var (
		chaptersJSON []byte
		series       *string
	)
	err := q.QueryRow(ctx, `
		SELECT chapters, series FROM book_metadata WHERE book_dir = $1
	`, bookDir).Scan(&chaptersJSON, &series)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("get book metadata: %w", err)
	}

	var refs []metaprovider.SeriesRef
	if series != nil {
		refs = metaprovider.ParseSeries(*series)
	}
	if chaptersJSON == nil {
		return nil, refs, nil
	}
	chapters, err := decodeChapters(chaptersJSON)
	if err != nil {
		return nil, refs, err
	}
	return chapters, refs, nil
}

// ─── Per-book context for search results ─────────────────────────────────────

// bookTrack is one transcripts row of a book, trimmed to what search-result
// enrichment needs: the track's path (to locate the chunk's own track), its
// duration (to compute book offsets), and its checksum.
type bookTrack struct {
	filePath string
	duration float64 // 0 when the column is NULL / unknown
	checksum string
}

// bookContext is everything scanResults needs about one book_dir: the provider
// chapter list (book-absolute times), the book's parsed series memberships, plus
// the book's tracks in play order. durations mirrors tracks so the offset math
// needs no per-row allocation.
type bookContext struct {
	chapters  []metaprovider.Chapter
	series    []metaprovider.SeriesRef
	tracks    []bookTrack
	durations []float64
}

// trackIndex returns the position of filePath within the book's tracks, or -1
// when the track is unknown (no transcripts row, or the lookup failed).
func (bc bookContext) trackIndex(filePath string) int {
	for i, t := range bc.tracks {
		if t.filePath == filePath {
			return i
		}
	}
	return -1
}

// bookTracksDurationSQL lists a book's transcribed tracks in play order. The
// book_dir derivation (strip the trailing "/<file>") matches bookTracksSQL and
// the book_dir key written by the monitor. Ordering by file_path mirrors the
// zero-padded track naming used by the library layouts, which is the same order
// the provider's book-absolute chapter timeline assumes.
var bookTracksDurationSQL = `
		SELECT file_path, duration_seconds, checksum
		FROM transcripts
		WHERE regexp_replace(file_path, '/[^/]+$', '') = $1
		ORDER BY file_path
	`

// loadBookContext reads the book_metadata enrichment (chapters + series) and the
// track list for one book_dir through the supplied rowScanner (so scanResults
// stays testable against a mock pool). Both reads are best-effort and
// independent: a failure of one still returns whatever the other produced, with
// the errors joined so the caller can log them and continue with partial
// enrichment. Exactly two reads per book_dir, cached by the caller.
func (db *DB) loadBookContext(ctx context.Context, q rowScanner, bookDir string) (bookContext, error) {
	var (
		bc   bookContext
		errs []error
	)

	chapters, series, err := db.getBookMetaQ(ctx, q, bookDir)
	if err != nil {
		errs = append(errs, err)
	}
	bc.chapters = chapters
	bc.series = series

	tracks, err := db.getBookTrackRows(ctx, q, bookDir)
	if err != nil {
		errs = append(errs, err)
	}
	bc.tracks = tracks
	bc.durations = make([]float64, len(tracks))
	for i, t := range tracks {
		bc.durations[i] = t.duration
	}

	return bc, errors.Join(errs...)
}

// getBookTrackRows reads the transcripts rows for one book_dir in play order.
// duration_seconds is scanned as *float64 because the column can be NULL on rows
// written by older runners; a NULL becomes 0, which bookOffsetSec treats as an
// unknown offset (no chapter label) rather than a guess.
func (db *DB) getBookTrackRows(ctx context.Context, q rowQuerier, bookDir string) ([]bookTrack, error) {
	rows, err := q.Query(ctx, bookTracksDurationSQL, bookDir)
	if err != nil {
		return nil, fmt.Errorf("book track durations query: %w", err)
	}
	defer rows.Close()

	var tracks []bookTrack
	for rows.Next() {
		var (
			t   bookTrack
			dur *float64
		)
		if err := rows.Scan(&t.filePath, &dur, &t.checksum); err != nil {
			return nil, fmt.Errorf("scan book track duration: %w", err)
		}
		if dur != nil {
			t.duration = *dur
		}
		tracks = append(tracks, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (book track durations): %w", err)
	}
	return tracks, nil
}

// GetHierarchicalData returns a list of files with their chunk counts for the
// `earmark list` CLI command (a flat per-file chunk listing).
func (db *DB) GetHierarchicalData(ctx context.Context) ([]HierarchicalEntry, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT file_path, COUNT(*) AS chunk_count
		FROM transcript_chunks
		GROUP BY file_path
		ORDER BY file_path
	`)
	if err != nil {
		return nil, fmt.Errorf("hierarchical query: %w", err)
	}
	defer rows.Close()

	var entries []HierarchicalEntry
	for rows.Next() {
		var e HierarchicalEntry
		if err := rows.Scan(&e.FilePath, &e.ChunkCount); err != nil {
			return nil, fmt.Errorf("scan hierarchical: %w", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (hierarchical): %w", err)
	}
	return entries, nil
}

// GetChunkContext returns surrounding chunks for a given chunk ID string.
func (db *DB) GetChunkContext(ctx context.Context, chunkID string, contextWindow int) ([]SearchResultWithMetadata, error) {
	// Resolve the target chunk's transcript_id and chunk_index.
	var transcriptID string
	var chunkIndex int
	err := db.pool.QueryRow(ctx, `
		SELECT transcript_id, chunk_index FROM transcript_chunks WHERE id = $1
	`, chunkID).Scan(&transcriptID, &chunkIndex)
	if err != nil {
		return nil, fmt.Errorf("find chunk %q: %w", chunkID, err)
	}

	lo := chunkIndex - contextWindow
	if lo < 0 {
		lo = 0
	}
	hi := chunkIndex + contextWindow

	rows, err := db.pool.Query(ctx, `
		SELECT
			c.id,
			c.text,
			c.file_path,
			c.chunk_index,
			c.start_sec,
			c.end_sec,
			c.speaker,
			0.0 AS similarity,
			(SELECT COUNT(*) FROM transcript_chunks WHERE transcript_id = c.transcript_id) AS total_chunks
		FROM transcript_chunks c
		WHERE c.transcript_id = $1
		  AND c.chunk_index BETWEEN $2 AND $3
		ORDER BY c.chunk_index
	`, transcriptID, lo, hi)
	if err != nil {
		return nil, fmt.Errorf("context query: %w", err)
	}
	defer rows.Close()

	return db.scanResults(ctx, db.pool, rows)
}

// ─── Processing stats ────────────────────────────────────────────────────────

// Statistics holds aggregate counts for the monitor's startup log.
type Statistics struct {
	PendingJobs    int
	CompletedJobs  int
	EmbeddedChunks int
}

// GetProcessingStats returns aggregate counts.
func (db *DB) GetProcessingStats(ctx context.Context) (*Statistics, error) {
	s := &Statistics{}
	err := db.pool.QueryRow(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status IN ('pending','claimed')) AS pending,
			COUNT(*) FILTER (WHERE status = 'done')                AS done
		FROM transcription_jobs
	`).Scan(&s.PendingJobs, &s.CompletedJobs)
	if err != nil {
		return nil, err
	}
	err = db.pool.QueryRow(ctx, `SELECT COUNT(*) FROM transcript_chunks`).Scan(&s.EmbeddedChunks)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// ─── Dashboard stats ─────────────────────────────────────────────────────────

// QueueStats holds per-status job counts and related counters for the status
// dashboard.
type QueueStats struct {
	Pending     int
	Claimed     int
	Done        int
	Failed      int
	Transcripts int
	Chunks      int
	// EmbedBacklog counts completed transcripts that have no chunks yet — i.e.
	// the worker's "needs embedding" set. A healthy pipeline drains this to ~0
	// quickly; a large, non-draining value means embedding is stalling (Ollama
	// down or model missing), which is otherwise invisible because the job rows
	// stay 'done' and never flip to 'failed'.
	EmbedBacklog int

	// EvalBacklog counts done transcripts that have not been eval'd
	// (run_metrics.eval_finished_at IS NULL and no recorded eval_failed_at — a
	// failed judge run is not retried by the pipeline, so it is not backlog)
	// AND have no chunks yet. This is the eval-pass backlog when EVAL_GATES_EMBED=true — Phase B is complete only
	// when BOTH EvalBacklog==0 AND EmbedBacklog==0. Always 0 when the gate is
	// disabled (ungated deployments ignore it). CONTRACT §1.4, §1.5.
	EvalBacklog int
	// LastEmbedAt is the newest transcript_chunks.created_at — i.e. when the
	// worker last finished embedding a transcript. Paired with EmbedBacklog it
	// distinguishes a genuine stall (backlog high AND no embed in a while) from
	// normal catch-up (backlog high but embeds still landing). nil when nothing
	// has been embedded yet.
	LastEmbedAt *time.Time
	// TotalJobs is Pending+Claimed+Done+Failed — the full backlog denominator.
	TotalJobs int
	// DoneLastHour is the number of jobs whose row entered 'done' in the last
	// hour, a throughput proxy. It counts on COALESCE(completed_at, updated_at):
	// completed_at is the exact completion time (a BEFORE UPDATE trigger stamps it
	// on the transition into 'done', CONTRACT §1.1); updated_at is the fallback for
	// rows that became 'done' before completed_at existed.
	DoneLastHour int
	// Paused mirrors runner_control.paused — true means the runner is declining
	// to claim new work (set via the dashboard pause toggle).
	Paused bool
	// RunLimit mirrors runner_control.run_limit — nil means unlimited (normal
	// operation); a non-negative value is a bounded run with that many claims
	// remaining (e.g. 1 for a single-job smoke test). The runner decrements it.
	RunLimit *int
	// Runner fields — populated when at least one job has status='claimed'.
	RunnerActive  bool
	RunnerID      string     // claimed_by of the most-recently-updated claimed job
	LastHeartbeat *time.Time // updated_at of the most-recently-updated claimed job
	// LatestActivity is the newest of (most-recent claimed-job heartbeat,
	// most-recent completion). It is the broadest "the runner did something
	// recently" signal. nil only on a fresh install with no claims and no
	// completions.
	LatestActivity *time.Time
	// RunnerHeartbeatAt mirrors runner_control.runner_heartbeat_at — the liveness
	// stamp the runner writes on EVERY poll cycle (working, idle, or paused),
	// unlike LastHeartbeat/LatestActivity which only move while a job is claimed.
	// This is what distinguishes "alive but idle" from "down": a fresh value with
	// an empty queue is idle-done; a stale value is the runner actually gone. nil
	// until the runner has stamped at least once (column default NULL).
	RunnerHeartbeatAt *time.Time
	// Runner self-update (CONTRACT §1.4 + §2.12). RunnerVersion is the tag the
	// runner reports it is RUNNING (stamped on the heartbeat); DesiredRunnerVersion
	// is the tag the dashboard asked it to run; RunnerUpdateState is the state
	// machine token (idle|requested|updating|success|failed) and RunnerUpdateError
	// carries the failure detail. All nil/"" until the feature is exercised.
	// DesiredRunnerVersionSource says who set DesiredRunnerVersion: "operator",
	// "follow" (RUNNER_FOLLOW_SERVER_VERSION), or nil (none / a pre-00021 write).
	RunnerVersion              *string
	DesiredRunnerVersion       *string
	DesiredRunnerVersionSource *string
	RunnerUpdateState          *string
	RunnerUpdateError          *string
	RunnerUpdateAt             *time.Time

	// EvalCoverageDone is the number of done jobs whose run_metrics row has a
	// non-NULL eval_finished_at (i.e. has been judged). Paired with Done it gives
	// the eval coverage ratio (CONTRACT §1.5). 0 when nothing is judged yet.
	EvalCoverageDone int

	// RunnerAvailable / RunnerAvailableKnown reflect the latest
	// runner_availability event (CONTRACT §1.7): Available is true when the GPU
	// host is free for transcription (not gaming). Known is false until any
	// runner_availability event has been recorded (so a metric is only emitted
	// when there is a real signal).
	RunnerAvailable      bool
	RunnerAvailableKnown bool

	// Per-run aggregates (run_metrics). AvgProcessingSeconds is the mean
	// transcription wall-clock over jobs the runner has timed; TotalEmbedTokens
	// is the summed authoritative local token count over all embedded runs. Both
	// are nil when no run_metrics rows carry the underlying data yet.
	AvgProcessingSeconds *float64
	TotalEmbedTokens     *int64

	// Library-wide totals over indexed content (the overview "library" card).
	// TotalDurationSeconds sums transcripts.duration_seconds across every
	// transcript; TotalWords sums run_metrics.word_count; BooksFullyDone counts
	// book directories whose every track job is 'done'; BooksTotal is the total
	// distinct book directories (the denominator for BooksFullyDone). The first
	// two are nil when nothing is transcribed/metered yet.
	//
	// A "book" is a directory of track jobs — job/track counts (Pending/Done/…)
	// are per audio file, so BooksTotal/BooksFullyDone are the book-level rollup.
	TotalDurationSeconds *float64
	TotalWords           *int64
	BooksFullyDone       int
	BooksTotal           int

	// PipelineBuckets is the per-track furthest pipeline stage breakdown used by
	// the segmented progress bar. It is populated by a single FILTER-aggregate
	// query over transcription_jobs at the end of GetServiceStatus; individual
	// Pending/Claimed/Done/Failed counts above are already read by then so no
	// duplicate round-trip occurs.
	//
	// Denominator for the bar = NotStarted + Transcribing + TranscribedOnly +
	// EvaldOnly + EmbeddedReady (i.e. all non-failed tracks). Failed is excluded
	// from the bar fill (it is a side-exit, not a pipeline stage).
	PipelineBuckets PipelineBuckets
}

// PipelineBuckets holds per-track furthest-stage counts for the segmented
// pipeline bar. Each track falls into exactly one bucket:
//
//   - NotStarted     — status IN ('pending','claimed') with no chunks/eval yet.
//     Pending and Transcribing are the pending+claimed split surfaced separately
//     so the bar can show "transcribing" (Claimed) distinctly from "waiting".
//   - TranscribedOnly — status='done', no eval completion, no chunks.
//   - EvaldOnly       — status='done', eval finished, no chunks (rare today).
//   - EmbeddedReady   — status='done', has chunks (the goal state).
//   - Failed          — status='failed' (kept for the API; off the bar fill).
//
// Pending and Claimed are NOT separate bucket fields — they duplicate the
// top-level QueueStats.Pending/Claimed (which the DB already read) and are
// derived from them at render time: NotStarted = Pending + Claimed.
type PipelineBuckets struct {
	// NotStarted = Pending + Claimed (split below for the "transcribing" segment).
	// These duplicate QueueStats.Pending / .Claimed so bar logic can work from
	// one struct; they are filled by the same query that fills the other buckets.
	Pending int // status='pending'
	Claimed int // status='claimed' (in-flight transcription)
	// done tracks by embedding+eval state
	TranscribedOnly int // done, no eval, no chunks
	EvaldOnly       int // done, eval finished, no chunks
	EmbeddedReady   int // done, has chunks (terminal)
	Failed          int // status='failed' (off the bar; kept for API parity)
}

// GetServiceStatus returns a single aggregate snapshot used by the status
// dashboard. It issues two queries: one GROUP BY for job counts plus transcript
// and chunk totals, one for the active runner heartbeat.
func (db *DB) GetServiceStatus(ctx context.Context) (*QueueStats, error) {
	q := &QueueStats{}

	// Job counts by status in one pass.
	rows, err := db.pool.Query(ctx, `
		SELECT status, COUNT(*) AS n
		FROM transcription_jobs
		GROUP BY status
	`)
	if err != nil {
		return nil, fmt.Errorf("queue stats query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan queue stats: %w", err)
		}
		switch status {
		case "pending":
			q.Pending = n
		case "claimed":
			q.Claimed = n
		case "done":
			q.Done = n
		case "failed":
			q.Failed = n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (queue stats): %w", err)
	}

	// Transcript count.
	if err := db.pool.QueryRow(ctx, `SELECT COUNT(*) FROM transcripts`).Scan(&q.Transcripts); err != nil {
		return nil, fmt.Errorf("transcript count: %w", err)
	}

	// Chunk count + last embed time (newest chunk written). MAX(created_at) is
	// NULL on an empty table, scanned into the nilable LastEmbedAt.
	if err := db.pool.QueryRow(ctx, `SELECT COUNT(*), MAX(created_at) FROM transcript_chunks`).Scan(&q.Chunks, &q.LastEmbedAt); err != nil {
		return nil, fmt.Errorf("chunk count: %w", err)
	}

	// Embed backlog: completed transcripts with no chunks yet (mirrors the
	// worker's GetCompletedTranscripts selection). Surfaces a silent embedding
	// stall that never shows up in the job-status counts.
	if err := db.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM transcripts t
		WHERE NOT EXISTS (
			SELECT 1 FROM transcript_chunks c WHERE c.transcript_id = t.id
		)
	`).Scan(&q.EmbedBacklog); err != nil {
		return nil, fmt.Errorf("embed backlog count: %w", err)
	}

	// Eval backlog: done transcripts not yet eval'd AND not yet embedded.
	// This is the eval-pass backlog when EVAL_GATES_EMBED=true (CONTRACT §1.4).
	// Under the gate, Phase B is complete when BOTH EvalBacklog==0 AND
	// EmbedBacklog==0. Always 0 when no gate is in use (ungated deployments
	// ignore it; the value is still computed for the dashboard and control API).
	if err := db.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM transcripts t
		JOIN transcription_jobs j ON j.id = t.job_id
		WHERE j.status = 'done'
		  AND NOT EXISTS (
		    SELECT 1 FROM transcript_chunks c WHERE c.transcript_id = t.id
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM run_metrics rm
		    WHERE rm.job_id = j.id
		      AND (rm.eval_finished_at IS NOT NULL OR rm.eval_failed_at IS NOT NULL)
		  )
	`).Scan(&q.EvalBacklog); err != nil {
		return nil, fmt.Errorf("eval backlog count: %w", err)
	}

	// Backfill progress + throughput.
	q.TotalJobs = q.Pending + q.Claimed + q.Done + q.Failed
	// Throughput proxy: jobs completed in the last hour. Prefer the trigger-stamped
	// completed_at (CONTRACT §1.1); fall back to updated_at for rows that became
	// 'done' before the completed_at column existed (no backfill — COALESCE keeps
	// the count correct and back-compatible on those old rows).
	if err := db.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM transcription_jobs
		WHERE status = 'done'
		  AND COALESCE(completed_at, updated_at) > now() - interval '1 hour'
	`).Scan(&q.DoneLastHour); err != nil {
		return nil, fmt.Errorf("done-last-hour count: %w", err)
	}

	// Global control row (runner_control singleton): pause flag + bounded-run
	// counter. Tolerate a missing row by defaulting to not-paused/unlimited;
	// the init seed normally guarantees it exists.
	if err := db.pool.QueryRow(ctx,
		`SELECT paused, run_limit, runner_heartbeat_at,
		        runner_version, desired_runner_version, desired_runner_version_source,
		        runner_update_state, runner_update_error, runner_update_at
		 FROM runner_control WHERE id = 1`,
	).Scan(&q.Paused, &q.RunLimit, &q.RunnerHeartbeatAt,
		&q.RunnerVersion, &q.DesiredRunnerVersion, &q.DesiredRunnerVersionSource,
		&q.RunnerUpdateState, &q.RunnerUpdateError, &q.RunnerUpdateAt,
	); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("control row query: %w", err)
	}

	// Active runner: most-recently-updated claimed job.
	var claimedBy *string
	var updatedAt *time.Time
	err = db.pool.QueryRow(ctx, `
		SELECT claimed_by, updated_at
		FROM transcription_jobs
		WHERE status = 'claimed'
		ORDER BY updated_at DESC
		LIMIT 1
	`).Scan(&claimedBy, &updatedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("runner heartbeat query: %w", err)
	}
	if claimedBy != nil {
		q.RunnerActive = true
		q.RunnerID = *claimedBy
		q.LastHeartbeat = updatedAt
	}

	// LatestActivity: the newest of (last claimed-job heartbeat, last completion).
	// This is the broadest "the runner did something recently" signal and is what
	// the runner-liveness metric derives from. NULL on a fresh install (no claims,
	// no completions). NOTE: the runner only stamps updated_at while a job is
	// CLAIMED — there is no idle heartbeat — so a large age here means
	// claim-activity is old, NOT necessarily that the runner is down (CONTRACT §1.7).
	if err := db.pool.QueryRow(ctx, `
		SELECT GREATEST(
		  (SELECT MAX(updated_at)  FROM transcription_jobs WHERE status = 'claimed'),
		  (SELECT MAX(COALESCE(completed_at, updated_at)) FROM transcription_jobs WHERE status = 'done')
		)
	`).Scan(&q.LatestActivity); err != nil {
		return nil, fmt.Errorf("latest activity query: %w", err)
	}

	// Eval coverage: done jobs whose run_metrics row has a non-NULL
	// eval_finished_at (the per-job eval-completion marker, CONTRACT §1.5).
	if err := db.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM transcription_jobs j
		JOIN run_metrics m ON m.job_id = j.id
		WHERE j.status = 'done' AND m.eval_finished_at IS NOT NULL
	`).Scan(&q.EvalCoverageDone); err != nil {
		return nil, fmt.Errorf("eval coverage query: %w", err)
	}

	// Latest runner availability (CONTRACT §1.7): the most-recent
	// runner_availability event's reason; available iff reason='idle'. Known is
	// false until any such event exists (so the metric is only emitted on a real
	// signal). Tolerate no-rows.
	var availReason *string
	if err := db.pool.QueryRow(ctx, `
		SELECT COALESCE(detail->>'reason', reason)
		FROM pipeline_events
		WHERE stage = 'runner_availability'
		ORDER BY created_at DESC
		LIMIT 1
	`).Scan(&availReason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("runner availability query: %w", err)
	}
	if availReason != nil {
		q.RunnerAvailableKnown = true
		q.RunnerAvailable = *availReason == "idle"
	}

	// Per-run aggregates from run_metrics. NULL-safe: AVG/SUM over zero matching
	// rows return NULL, scanned into the nilable pointers (so the dashboard shows
	// an em dash until the runner/worker have populated metrics).
	if err := db.pool.QueryRow(ctx, `
		SELECT AVG(EXTRACT(EPOCH FROM (transcribe_finished_at - transcribe_started_at)))
		         FILTER (WHERE transcribe_started_at IS NOT NULL
		                   AND transcribe_finished_at IS NOT NULL),
		       SUM(embed_total_tokens)
		         FILTER (WHERE embed_finished_at IS NOT NULL)
		FROM run_metrics
	`).Scan(&q.AvgProcessingSeconds, &q.TotalEmbedTokens); err != nil {
		return nil, fmt.Errorf("run_metrics aggregates: %w", err)
	}

	// Library-wide indexed totals: duration + words over all transcripts, and the
	// count of book directories whose every track is 'done'. NULL-safe (nilable
	// pointers) so a fresh install shows an em dash, not 0-as-known.
	if err := db.pool.QueryRow(ctx, `
		SELECT
		  (SELECT SUM(duration_seconds) FROM transcripts),
		  (SELECT SUM(word_count) FROM run_metrics),
		  (SELECT COUNT(*) FROM (
		     SELECT regexp_replace(file_path, '/[^/]+$', '') AS book_dir
		     FROM transcription_jobs
		     GROUP BY book_dir
		     HAVING COUNT(*) FILTER (WHERE status <> 'done') = 0
		   ) fully_done),
		  (SELECT COUNT(DISTINCT regexp_replace(file_path, '/[^/]+$', ''))
		     FROM transcription_jobs)
	`).Scan(&q.TotalDurationSeconds, &q.TotalWords, &q.BooksFullyDone, &q.BooksTotal); err != nil {
		return nil, fmt.Errorf("library totals: %w", err)
	}

	// Pipeline stage buckets for the segmented bar. One FILTER-aggregate pass
	// over transcription_jobs; correlated EXISTS subqueries check eval and embed
	// completion without a JOIN (eval: run_metrics.eval_finished_at IS NOT NULL;
	// embed: any transcript_chunks row for the job via transcripts.job_id).
	// has_chunks is the terminal "embedded" signal; has_eval is advisory.
	// Pending and Claimed duplicate q.Pending/q.Claimed but are re-read here so
	// PipelineBuckets is self-contained for callers that use it independently.
	if err := db.pool.QueryRow(ctx, `
		SELECT
		  COUNT(*) FILTER (WHERE status = 'pending')  AS pending,
		  COUNT(*) FILTER (WHERE status = 'claimed')  AS claimed,
		  COUNT(*) FILTER (WHERE status = 'failed')   AS failed,
		  COUNT(*) FILTER (WHERE status = 'done'
		    AND NOT EXISTS (
		      SELECT 1 FROM run_metrics rm
		      WHERE rm.job_id = j.id AND rm.eval_finished_at IS NOT NULL
		    )
		    AND NOT EXISTS (
		      SELECT 1 FROM transcripts tr
		      JOIN transcript_chunks tc ON tc.transcript_id = tr.id
		      WHERE tr.job_id = j.id LIMIT 1
		    )
		  ) AS transcribed_only,
		  COUNT(*) FILTER (WHERE status = 'done'
		    AND EXISTS (
		      SELECT 1 FROM run_metrics rm
		      WHERE rm.job_id = j.id AND rm.eval_finished_at IS NOT NULL
		    )
		    AND NOT EXISTS (
		      SELECT 1 FROM transcripts tr
		      JOIN transcript_chunks tc ON tc.transcript_id = tr.id
		      WHERE tr.job_id = j.id LIMIT 1
		    )
		  ) AS evald_only,
		  COUNT(*) FILTER (WHERE status = 'done'
		    AND EXISTS (
		      SELECT 1 FROM transcripts tr
		      JOIN transcript_chunks tc ON tc.transcript_id = tr.id
		      WHERE tr.job_id = j.id LIMIT 1
		    )
		  ) AS embedded_ready
		FROM transcription_jobs j
	`).Scan(
		&q.PipelineBuckets.Pending,
		&q.PipelineBuckets.Claimed,
		&q.PipelineBuckets.Failed,
		&q.PipelineBuckets.TranscribedOnly,
		&q.PipelineBuckets.EvaldOnly,
		&q.PipelineBuckets.EmbeddedReady,
	); err != nil {
		return nil, fmt.Errorf("pipeline bucket counts: %w", err)
	}

	return q, nil
}

// ─── Server observation (Servers page) ───────────────────────────────────────

// ServerObservation is the raw, runner-reported activity the Servers page
// merges with the configured ASR_SERVERS list. It has two independent sources
// the DB cannot join — claimed_by is written on the job at claim time, while
// runner_host only appears in run_metrics after the transcript completes — so
// both are returned and attributed to a configured server by token match in the
// mcp layer. (There is no per-runner registry/heartbeat table; see CONTRACT
// §1.4. "Server" state is therefore inferred, never authoritative.)
type ServerObservation struct {
	// LiveRunners is one entry per distinct claimed_by that currently holds a
	// claimed job — the only live-presence signal available (a fresh heartbeat
	// means transcribing; a stale one means a crashed/wedged runner).
	LiveRunners []LiveRunner
	// Hosts is one entry per distinct run_metrics.runner_host — the historical
	// record of what model/mode each host has actually run, and how much.
	Hosts []HostMetrics
}

// LiveRunner is a runner currently holding claimed work, keyed by its free-form
// claimed_by identity string.
type LiveRunner struct {
	ClaimedBy     string
	ClaimedCount  int
	LastHeartbeat time.Time
	CurrentFile   string // most-recently-claimed file_path (the in-flight track)
}

// HostMetrics aggregates run_metrics for one runner_host: its most-recent model
// and compute mode, jobs transcribed, last completion, and mean wall-clock.
//
// The ASR backend-descriptor fields (Family/Runtime/CapsApplied/
// CapsSkippedReason/MeanWordConfidence, CONTRACT §1.5 / §2.13) surface what the
// host's most-recent run actually reported. They are runner-written and
// best-effort, so all are nil/empty until a runner that populates them has run
// on this host — the Phase-2 dashboard renders nil as "unknown", never an error.
type HostMetrics struct {
	Host                 string
	ASRModel             *string
	ComputeType          *string
	JobsDone             int
	LastFinished         *time.Time
	AvgProcessingSeconds *float64

	// ASRFamily / ASRRuntime are the most-recent non-null family/runtime ids
	// reported by a run on this host (free-form strings; see asr.KnownFamily).
	ASRFamily  *string
	ASRRuntime *string
	// CapsApplied / CapsSkippedReason are the capability maps from the host's
	// most-recent run that reported them. CapsApplied is key→bool (what ran);
	// CapsSkippedReason is key→reason (why a requested cap was declined). Nil
	// when no run on this host has reported them.
	CapsApplied       asr.Capabilities
	CapsSkippedReason map[string]string
	// MeanWordConfidence is the most-recent non-null mean per-word confidence
	// (0–1) reported for this host; nil when the model emits no scores.
	MeanWordConfidence *float64
}

// GetServerObservation returns the live claimed-runner set and the per-host
// run_metrics aggregates. Both lists are empty (not nil-erroring) on a fresh
// install. Callers attribute these to configured servers by substring match.
func (db *DB) GetServerObservation(ctx context.Context) (*ServerObservation, error) {
	obs := &ServerObservation{}

	// Live runners: one row per claimed_by currently holding claimed work, with
	// its freshest heartbeat (max updated_at), how many jobs it holds, and the
	// most-recently-claimed file (the in-flight track).
	liveRows, err := db.pool.Query(ctx, `
		SELECT claimed_by,
		       COUNT(*)        AS claimed_count,
		       MAX(updated_at) AS last_heartbeat,
		       (ARRAY_AGG(file_path ORDER BY updated_at DESC))[1] AS current_file
		FROM transcription_jobs
		WHERE status = 'claimed' AND claimed_by IS NOT NULL AND claimed_by <> ''
		GROUP BY claimed_by
		ORDER BY last_heartbeat DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("live runners query: %w", err)
	}
	defer liveRows.Close()
	for liveRows.Next() {
		var lr LiveRunner
		if err := liveRows.Scan(&lr.ClaimedBy, &lr.ClaimedCount, &lr.LastHeartbeat, &lr.CurrentFile); err != nil {
			return nil, fmt.Errorf("scan live runner: %w", err)
		}
		obs.LiveRunners = append(obs.LiveRunners, lr)
	}
	if err := liveRows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (live runners): %w", err)
	}

	// Per-host metrics: latest non-null model/compute mode (by TRANSCRIPTION
	// recency), jobs transcribed, last completion, mean transcription
	// wall-clock, plus the most-recent non-null ASR backend descriptor
	// (family/runtime/applied caps/skipped reasons/mean confidence — CONTRACT
	// §1.5 / §2.13). The caps_* JSONB columns use the same "latest non-null"
	// recency pick as model/compute so a run that didn't report them never
	// blanks an earlier run that did.
	//
	// Recency is transcribe_finished_at, never updated_at: the eval and embed
	// stages upsert their own run_metrics columns and bump updated_at on rows a
	// host transcribed months ago, which would make a retired host look fresh.
	// The query is unbounded on purpose — a configured server keeps its full
	// history; the dashboard hides stale UNconfigured hosts (runnerHistoryWindow,
	// internal/mcp).
	hostRows, err := db.pool.Query(ctx, `
		SELECT runner_host,
		       (ARRAY_AGG(asr_model    ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE asr_model    IS NOT NULL))[1] AS asr_model,
		       (ARRAY_AGG(compute_type ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE compute_type IS NOT NULL))[1] AS compute_type,
		       COUNT(*) AS jobs_done,
		       MAX(transcribe_finished_at) AS last_finished,
		       AVG(EXTRACT(EPOCH FROM (transcribe_finished_at - transcribe_started_at)))
		         FILTER (WHERE transcribe_started_at IS NOT NULL
		                   AND transcribe_finished_at IS NOT NULL) AS avg_proc,
		       (ARRAY_AGG(asr_family  ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE asr_family  IS NOT NULL))[1] AS asr_family,
		       (ARRAY_AGG(asr_runtime ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE asr_runtime IS NOT NULL))[1] AS asr_runtime,
		       (ARRAY_AGG(caps_applied        ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE caps_applied        IS NOT NULL))[1] AS caps_applied,
		       (ARRAY_AGG(caps_skipped_reason ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE caps_skipped_reason IS NOT NULL))[1] AS caps_skipped_reason,
		       (ARRAY_AGG(mean_word_confidence ORDER BY transcribe_finished_at DESC NULLS LAST, updated_at DESC) FILTER (WHERE mean_word_confidence IS NOT NULL))[1] AS mean_word_confidence
		FROM run_metrics
		WHERE runner_host IS NOT NULL AND runner_host <> ''
		GROUP BY runner_host
		ORDER BY last_finished DESC NULLS LAST, runner_host
	`)
	if err != nil {
		return nil, fmt.Errorf("host metrics query: %w", err)
	}
	defer hostRows.Close()
	for hostRows.Next() {
		var (
			hm                    HostMetrics
			capsAppliedJSON       []byte
			capsSkippedReasonJSON []byte
		)
		if err := hostRows.Scan(&hm.Host, &hm.ASRModel, &hm.ComputeType, &hm.JobsDone,
			&hm.LastFinished, &hm.AvgProcessingSeconds,
			&hm.ASRFamily, &hm.ASRRuntime,
			&capsAppliedJSON, &capsSkippedReasonJSON, &hm.MeanWordConfidence); err != nil {
			return nil, fmt.Errorf("scan host metrics: %w", err)
		}
		// caps_* are best-effort runner telemetry: a malformed/legacy value is
		// dropped (logged) rather than failing the whole observation query.
		if len(capsAppliedJSON) > 0 {
			var raw map[string]bool
			if err := json.Unmarshal(capsAppliedJSON, &raw); err != nil {
				db.log.Warn("dropping malformed run_metrics.caps_applied", "host", hm.Host, "error", err)
			} else {
				hm.CapsApplied = asr.ParseCapabilities(raw, "run_metrics.caps_applied")
			}
		}
		if len(capsSkippedReasonJSON) > 0 {
			var reasons map[string]string
			if err := json.Unmarshal(capsSkippedReasonJSON, &reasons); err != nil {
				db.log.Warn("dropping malformed run_metrics.caps_skipped_reason", "host", hm.Host, "error", err)
			} else {
				hm.CapsSkippedReason = filterKnownCapReasons(reasons)
			}
		}
		obs.Hosts = append(obs.Hosts, hm)
	}
	if err := hostRows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (host metrics): %w", err)
	}

	return obs, nil
}

// filterKnownCapReasons keeps only skipped-reason entries whose key is a known
// capability (CONTRACT §2.13 closed enum), dropping the rest for forward-compat
// — the same drop-unknown-keys policy asr.ParseCapabilities applies to bool
// maps. Returns nil when nothing remains.
func filterKnownCapReasons(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if asr.IsKnownCapability(k) {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RecentJob is a lightweight view of a transcription_jobs row for the recent-
// activity table on the status dashboard. The Metrics-* fields are populated by
// a LEFT JOIN on run_metrics and are nil when no metrics row exists yet (or for
// callers that don't join, e.g. GetBookTracks).
type RecentJob struct {
	ID        string
	FilePath  string
	Status    string
	UpdatedAt time.Time
	Error     *string

	// Per-run metrics (run_metrics LEFT JOIN; all nullable).
	ProcessingSeconds *float64 // transcribe_finished_at - transcribe_started_at
	Chunked           *bool
	NWindows          *int
	CharCount         *int
	EmbedTotalTokens  *int

	// Per-track detail (transcripts + run_metrics LEFT JOINs; all nullable).
	// Populated by GetBookTracks for the surfaced book-detail columns; nil on the
	// recent-activity path (GetRecentJobs doesn't select them).
	DurationSeconds *float64 // transcripts.duration_seconds
	WordCount       *int     // run_metrics.word_count
	AudioCodec      *string  // run_metrics.audio_codec (e.g. "aac")
	AudioChannels   *int     // run_metrics.audio_channels (e.g. 2 → "stereo")
	EmbedChunkCount *int     // run_metrics.embed_chunk_count
}

// GetRecentJobs returns the most-recently-updated jobs, newest first. It
// LEFT JOINs run_metrics to surface per-run observability (processing time,
// chunked flag, window/char counts, embed tokens) — all nil when no metrics
// row exists yet.
func (db *DB) GetRecentJobs(ctx context.Context, limit int) ([]RecentJob, error) {
	if limit <= 0 {
		limit = 15
	}
	rows, err := db.pool.Query(ctx, `
		SELECT j.id, j.file_path, j.status, j.updated_at, j.error,
		       EXTRACT(EPOCH FROM (m.transcribe_finished_at - m.transcribe_started_at)) AS processing_seconds,
		       m.chunked, m.n_windows, m.char_count, m.embed_total_tokens
		FROM transcription_jobs j
		LEFT JOIN run_metrics m ON m.job_id = j.id
		ORDER BY j.updated_at DESC
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("recent jobs query: %w", err)
	}
	defer rows.Close()

	var jobs []RecentJob
	for rows.Next() {
		var j RecentJob
		if err := rows.Scan(&j.ID, &j.FilePath, &j.Status, &j.UpdatedAt, &j.Error,
			&j.ProcessingSeconds, &j.Chunked, &j.NWindows, &j.CharCount, &j.EmbedTotalTokens,
		); err != nil {
			return nil, fmt.Errorf("scan recent job: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (recent jobs): %w", err)
	}
	return jobs, nil
}

// ─── Pause control ───────────────────────────────────────────────────────────

// GetPaused returns the global pause flag from runner_control. A missing row
// (which init normally seeds) is treated as not-paused.
func (db *DB) GetPaused(ctx context.Context) (bool, error) {
	var paused bool
	err := db.pool.QueryRow(ctx, `SELECT paused FROM runner_control WHERE id = 1`).Scan(&paused)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get paused: %w", err)
	}
	return paused, nil
}

// SetPaused writes the global pause flag. by records who toggled it (e.g.
// "dashboard") for the audit column. Upserts the singleton row so it works even
// if the seed insert was somehow skipped.
func (db *DB) SetPaused(ctx context.Context, paused bool, by string) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO runner_control (id, paused, updated_at, updated_by)
		VALUES (1, $1, now(), $2)
		ON CONFLICT (id) DO UPDATE
			SET paused = EXCLUDED.paused,
			    updated_at = EXCLUDED.updated_at,
			    updated_by = EXCLUDED.updated_by
	`, paused, by)
	if err != nil {
		return fmt.Errorf("set paused: %w", err)
	}
	return nil
}

// SetDesiredRunnerVersion records the operator's update intent (CONTRACT §2.12):
// the dashboard/control-API writes the target tag and flips the state machine to
// 'requested'. The runner reads desired_runner_version each cycle and, when it
// differs from the version it is running, self-updates (CONTRACT §1.4). by
// records who requested it. Upserts the singleton so it works even if the seed
// insert was skipped. The request is the operator's (desired_runner_version_source
// 'operator', migration 00021): it wins over RUNNER_FOLLOW_SERVER_VERSION until
// ClearRunnerUpdate (CONTRACT §1.4 "Following the server version").
func (db *DB) SetDesiredRunnerVersion(ctx context.Context, version, by string) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO runner_control (id, desired_runner_version, desired_runner_version_source, runner_update_state, runner_update_error, runner_update_at, updated_at, updated_by)
		VALUES (1, $1, 'operator', 'requested', NULL, now(), now(), $2)
		ON CONFLICT (id) DO UPDATE
			SET desired_runner_version = EXCLUDED.desired_runner_version,
			    desired_runner_version_source = 'operator',
			    runner_update_state = 'requested',
			    runner_update_error = NULL,
			    runner_update_at = now(),
			    updated_at = now(),
			    updated_by = EXCLUDED.updated_by
	`, version, by)
	if err != nil {
		return fmt.Errorf("set desired runner version: %w", err)
	}
	return nil
}

// ClearRunnerUpdate cancels/acknowledges an update request: clears the desired
// version and resets the state machine to 'idle'. Used by the dashboard's
// clear/abort affordance after a success or to dismiss a failure. Clearing also
// drops the ownership marker, so a server following its own release tag
// (RUNNER_FOLLOW_SERVER_VERSION) requests that tag again on its next tick.
//
// A clear cannot stop an attempt the runner has already started, so while one
// is in flight (an 'updating' stamp younger than RunnerUpdateInFlightBound) the
// clear keeps that stamp — runner_update_state and runner_update_at — and only
// empties the request: the follower's in-flight guard still holds, so it does
// not request a new target mid-swap; it re-requests once the attempt ages past
// the bound (CONTRACT §1.4 "Following the server version").
func (db *DB) ClearRunnerUpdate(ctx context.Context, by string) error {
	_, err := db.pool.Exec(ctx, clearRunnerUpdateSQL, by, RunnerUpdateInFlightBound.Seconds())
	if err != nil {
		return fmt.Errorf("clear runner update: %w", err)
	}
	return nil
}

// GetControl returns the full runner_control state: the pause flag and the
// bounded-run counter (nil = unlimited). A missing row is treated as
// not-paused/unlimited so callers degrade safely.
func (db *DB) GetControl(ctx context.Context) (paused bool, runLimit *int, err error) {
	err = db.pool.QueryRow(ctx,
		`SELECT paused, run_limit FROM runner_control WHERE id = 1`,
	).Scan(&paused, &runLimit)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("get control: %w", err)
	}
	return paused, runLimit, nil
}

// SetRunLimit writes the bounded-run counter without touching the pause flag.
// A nil limit clears the bound (back to unlimited); a non-negative value starts
// a bounded run of that many claims. The runner — not this method — performs the
// per-claim decrement, so the counter and the claim stay atomic on the runner
// side; here we only set the target. by records who set it for the audit column.
func (db *DB) SetRunLimit(ctx context.Context, limit *int, by string) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO runner_control (id, paused, run_limit, updated_at, updated_by)
		VALUES (1, false, $1, now(), $2)
		ON CONFLICT (id) DO UPDATE
			SET run_limit = EXCLUDED.run_limit,
			    updated_at = EXCLUDED.updated_at,
			    updated_by = EXCLUDED.updated_by
	`, limit, by)
	if err != nil {
		return fmt.Errorf("set run limit: %w", err)
	}
	return nil
}

// SwapRunLimit atomically sets run_limit to limit and returns the value it
// replaced (nil = unlimited, also for a missing row). The read takes the same
// `FOR UPDATE` row lock as the runner's claim transaction, so no claim can
// decrement the counter between the read and the write — the returned value is
// exactly the budget that was left. Used by `earmark batch` to capture the
// operator's budget and park the runner in one step.
func (db *DB) SwapRunLimit(ctx context.Context, limit *int, by string) (prev *int, err error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("swap run limit: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful commit

	err = tx.QueryRow(ctx, swapRunLimitSelectSQL).Scan(&prev)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("swap run limit: read: %w", err)
	}
	if _, err := tx.Exec(ctx, swapRunLimitWriteSQL, limit, by); err != nil {
		return nil, fmt.Errorf("swap run limit: write: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("swap run limit: commit: %w", err)
	}
	return prev, nil
}

// swapRunLimitSelectSQL / swapRunLimitWriteSQL are package vars so a test can
// pin the row lock that makes SwapRunLimit atomic against the runner's claim.
var (
	swapRunLimitSelectSQL = `SELECT run_limit FROM runner_control WHERE id = 1 FOR UPDATE`
	swapRunLimitWriteSQL  = `
		INSERT INTO runner_control (id, paused, run_limit, updated_at, updated_by)
		VALUES (1, false, $1, now(), $2)
		ON CONFLICT (id) DO UPDATE
			SET run_limit = EXCLUDED.run_limit,
			    updated_at = EXCLUDED.updated_at,
			    updated_by = EXCLUDED.updated_by
	`
)

// PipelinePhase values gate the batched two-phase pipeline (CONTRACT §1.4).
// PhaseIdle is the default (both ASR runner and embed worker run freely);
// PhaseTranscribe is the ASR-only phase (embed worker idles); PhaseAnalyze is
// the embed-only phase (ASR runner paused/off-GPU).
const (
	PhaseIdle       = "idle"
	PhaseTranscribe = "transcribe"
	PhaseAnalyze    = "analyze"
)

// validPhases is the closed set of explicit phase names SetPipelinePhase
// validates against. NOTE: the empty string "" is intentionally NOT a member,
// yet SetPipelinePhase still accepts it — it special-cases "" *before* the map
// lookup as an alias for "idle" (both store NULL). So the set of values
// SetPipelinePhase accepts is {"", "idle", "transcribe", "analyze"}; this map
// only covers the three non-empty ones. Don't read the map's omission of "" as
// "" being rejected.
var validPhases = map[string]bool{
	PhaseIdle:       true,
	PhaseTranscribe: true,
	PhaseAnalyze:    true,
}

// GetPipelinePhase returns the pipeline phase from runner_control, normalizing a
// NULL column (the default) to PhaseIdle. A missing row (the Go service not yet
// initialized) is likewise treated as PhaseIdle so callers degrade to today's
// run-both behavior. Returns one of "idle", "transcribe", or "analyze".
func (db *DB) GetPipelinePhase(ctx context.Context) (string, error) {
	var phase *string
	err := db.pool.QueryRow(ctx, `SELECT phase FROM runner_control WHERE id = 1`).Scan(&phase)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhaseIdle, nil
	}
	if err != nil {
		return PhaseIdle, fmt.Errorf("get pipeline phase: %w", err)
	}
	if phase == nil || *phase == "" {
		return PhaseIdle, nil
	}
	return *phase, nil
}

// SetPipelinePhase writes the pipeline phase, validating it against the closed
// set {"idle","transcribe","analyze"}. The empty string and "idle" both store
// NULL (normal operation, the default). by records who set it for the audit
// column. This is an UPDATE of the phase column only — it touches neither
// paused nor run_limit (the three are independent axes; CONTRACT §1.4) — so it
// can never clobber pause/run-budget intent. The singleton row is seeded at
// init (`initialize`), so the UPDATE always matches; a missing row (which would
// only happen pre-init) is a no-op, consistent with GetPipelinePhase treating
// it as idle.
func (db *DB) SetPipelinePhase(ctx context.Context, phase, by string) error {
	if phase != "" && !validPhases[phase] {
		return fmt.Errorf("invalid pipeline phase %q (want one of idle, transcribe, analyze)", phase)
	}
	// "idle"/"" → NULL so the default and the explicit idle phase are stored
	// identically (both mean "run both freely").
	var arg *string
	if phase != "" && phase != PhaseIdle {
		arg = &phase
	}
	_, err := db.pool.Exec(ctx, `
		UPDATE runner_control
		SET phase = $1,
		    updated_at = now(),
		    updated_by = $2
		WHERE id = 1
	`, arg, by)
	if err != nil {
		return fmt.Errorf("set pipeline phase: %w", err)
	}
	return nil
}

// ─── Library (book-grouped jobs) ─────────────────────────────────────────────

// BookSummary aggregates all track jobs that share a book directory (the parent
// directory of the audio file). Author/Title are NOT derived here — the caller
// applies a MetadataProvider (config-driven) to Dir + SamplePath, since the
// right author/title split depends on each collection's directory shape.
type BookSummary struct {
	Dir         string // book directory (group key): dirname(file_path)
	SamplePath  string // one file_path within the book (for filename-based title parsing)
	Author      string // populated by the caller via MetadataProvider
	Title       string // populated by the caller via MetadataProvider
	Total       int
	Pending     int
	Claimed     int
	Done        int
	Failed      int
	LastUpdated time.Time

	// Series is the RAW book_metadata.series column (LEFT JOINed on book_dir),
	// nil for a book with no metadata row or no series. It is deliberately left
	// unparsed here — this layer mirrors the column, and the MCP layer parses it
	// with metaprovider.ParseSeries when building its own DTO.
	Series *string

	// Per-book aggregates over the book's done tracks (transcripts + run_metrics
	// LEFT JOINs). All nullable — a book with no transcribed track, or whose
	// transcripts predate run_metrics, sums to NULL → nil here (rendered as an em
	// dash / 0 by the caller). DurationSeconds sums transcripts.duration_seconds;
	// WordCount and EmbedChunkCount sum the matching run_metrics columns.
	DurationSeconds *float64
	WordCount       *int
	EmbedChunkCount *int
}

// BookFilter narrows and paginates GetBookSummaries.
type BookFilter struct {
	// Status filters to books that have at least one track in the given status.
	// Valid values: "", "pending", "claimed", "done", "failed", "queued".
	// "queued" matches books with at least one pending OR claimed track (remaining work).
	Status string
	Query  string // case-insensitive substring match on file_path (author/title/track)
	// Series is a case-insensitive substring match on book_metadata.series, so
	// "Dune" matches both "Dune #2" and "The Dune Sequence #13" — the useful
	// behaviour for a conversational caller. Empty = no series filter (books
	// without a metadata row are then included).
	Series string
	Limit  int // page size (defaulted if ≤ 0)
	Offset int // page offset
	// Sort controls the ORDER BY: "" or "default" uses the standard transcribed-first
	// order (done-ratio desc, done count desc, last_updated desc, book_dir).
	// "activity" orders by most-recently-updated first (last_updated DESC, book_dir)
	// so the activity feed surfaces the books that changed most recently.
	// "queue" orders by active-first: (claimed>0) DESC, claimed DESC, pending DESC,
	// last_updated ASC, book_dir — putting actively-transcribing books at the top.
	Sort string
}

// GetBookSummaries returns one row per book directory, aggregating track-job
// counts, plus the total number of matching books (for pagination). Books are
// ordered transcribed-first (by done-ratio, then done count) so completed books
// lead the list; ties break on most-recently-updated then book_dir.
func (db *DB) GetBookSummaries(ctx context.Context, f BookFilter) ([]BookSummary, int, error) {
	return db.getBookSummaries(ctx, db.pool, f)
}

// getBookSummaries is the querier-parameterized core of GetBookSummaries, split
// out so the dynamic query + scan path can be tested against a mock pool.
func (db *DB) getBookSummaries(ctx context.Context, qr rowQuerier, f BookFilter) ([]BookSummary, int, error) {
	if f.Limit <= 0 {
		f.Limit = 20
	}
	// status is validated against an allow-list so it can be interpolated into
	// the HAVING filter safely; everything else is a bound parameter.
	statusHaving := ""
	switch f.Status {
	case "":
		// no status filter
	case "pending", "claimed", "done", "failed":
		statusHaving = fmt.Sprintf(
			"HAVING COUNT(*) FILTER (WHERE j.status = '%s') > 0", f.Status)
	case "queued":
		// Books with remaining work: at least one track that is pending or claimed.
		statusHaving = "HAVING COUNT(*) FILTER (WHERE j.status IN ('pending','claimed')) > 0"
	default:
		return nil, 0, fmt.Errorf("invalid status filter: %q", f.Status)
	}

	// COUNT(*) OVER() yields the total matching-book count alongside the page so
	// pagination needs only one round-trip. $1=query, $2=limit, $3=offset,
	// $4=series.
	// The per-book LEFT JOINs to transcripts/run_metrics let us SUM the stored
	// duration / word / embed-chunk totals across each book's tracks. A track with
	// no transcript (pending) or no run_metrics row contributes NULL to its SUM;
	// SUM ignores NULLs, and a book with zero contributing rows sums to NULL →
	// nilable pointer here (em dash in the UI). The join multiplies job rows only
	// by 0-or-1 (transcripts.job_id and run_metrics.job_id are both unique per
	// job), so the status COUNTs are unaffected.
	//
	// Sort is validated against an allow-list and mapped to a fixed ORDER BY
	// literal — same validate-then-map pattern as statusHaving above, so no
	// caller-supplied value is ever interpolated into the SQL. "activity" orders
	// most-recently-updated first (the pipeline activity feed); the default
	// keeps the library's transcribed-first order. An unknown value fails loudly
	// rather than silently defaulting.
	//
	// book_dir is qualified as b.book_dir throughout the outer query: the
	// book_metadata LEFT JOIN brings its own book_dir column into scope, so an
	// unqualified reference would be ambiguous.
	var orderBy string
	switch f.Sort {
	case "", "default":
		orderBy = `ORDER BY (done::float8 / NULLIF(total, 0)) DESC NULLS LAST,
		         done DESC,
		         last_updated DESC,
		         b.book_dir`
	case "activity":
		orderBy = `ORDER BY last_updated DESC, b.book_dir`
	case "queue":
		// Active books (claimed > 0) first, then most-claimed, then most-pending,
		// then longest-waiting (oldest last_updated first), then stable book_dir.
		// This puts actively-transcribing books at the top of the queue view.
		orderBy = `ORDER BY (claimed > 0) DESC, claimed DESC, pending DESC, last_updated ASC, b.book_dir`
	default:
		return nil, 0, fmt.Errorf("invalid sort filter: %q", f.Sort)
	}
	// The book_metadata LEFT JOIN sits OUTSIDE the CTE — the CTE groups jobs, and
	// joining per-book enrichment there would multiply the grouped rows. Outside
	// it, the join is 1:1 on the already-grouped book_dir, so both the selected
	// `series` column and the $4 series filter are exact. COUNT(*) OVER() is
	// evaluated after the WHERE, so the reported total is the FILTERED book count.
	query := fmt.Sprintf(`
		WITH books AS (
			SELECT
				regexp_replace(j.file_path, '/[^/]+$', '')        AS book_dir,
				MIN(j.file_path)                                    AS sample_path,
				COUNT(*)                                            AS total,
				COUNT(*) FILTER (WHERE j.status = 'pending')        AS pending,
				COUNT(*) FILTER (WHERE j.status = 'claimed')        AS claimed,
				COUNT(*) FILTER (WHERE j.status = 'done')           AS done,
				COUNT(*) FILTER (WHERE j.status = 'failed')         AS failed,
				MAX(j.updated_at)                                   AS last_updated,
				SUM(t.duration_seconds)                             AS duration_seconds,
				SUM(m.word_count)                                   AS word_count,
				SUM(m.embed_chunk_count)                            AS embed_chunk_count
			FROM transcription_jobs j
			LEFT JOIN transcripts t ON t.job_id = j.id
			LEFT JOIN run_metrics m ON m.job_id = j.id
			WHERE ($1 = '' OR j.file_path ILIKE '%%' || $1 || '%%')
			GROUP BY book_dir
			%s
		)
		SELECT b.book_dir, b.sample_path, b.total, b.pending, b.claimed, b.done, b.failed,
		       b.last_updated, b.duration_seconds, b.word_count, b.embed_chunk_count,
		       bm.series,
		       COUNT(*) OVER() AS total_books
		FROM books b
		LEFT JOIN book_metadata bm ON bm.book_dir = b.book_dir
		WHERE ($4 = '' OR bm.series ILIKE '%%' || $4 || '%%')
		%s
		LIMIT $2 OFFSET $3
	`, statusHaving, orderBy)

	rows, err := qr.Query(ctx, query, f.Query, f.Limit, f.Offset, f.Series)
	if err != nil {
		return nil, 0, fmt.Errorf("book summaries query: %w", err)
	}
	defer rows.Close()

	var (
		out   []BookSummary
		total int
	)
	for rows.Next() {
		var b BookSummary
		if err := rows.Scan(&b.Dir, &b.SamplePath, &b.Total, &b.Pending, &b.Claimed, &b.Done,
			&b.Failed, &b.LastUpdated, &b.DurationSeconds, &b.WordCount, &b.EmbedChunkCount,
			&b.Series, &total); err != nil {
			return nil, 0, fmt.Errorf("scan book summary: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("rows error (book summaries): %w", err)
	}
	return out, total, nil
}

// LibraryTotals are library-wide book counts for the list_books summary line.
// These are TRUE totals across the whole library, independent of the current
// page or any author filter — so a single page can report the real library shape.
type LibraryTotals struct {
	TotalBooks       int // distinct book directories
	FullyTranscribed int // books whose every track is 'done'
	WithPending      int // books with ≥1 track not yet 'done' (pending/claimed/failed)
}

// GetLibraryTotals returns whole-library book counts (total, fully-transcribed,
// with-pending) for the list_books summary line. It groups transcription_jobs by
// book directory once. Pass query to scope the totals to the same author filter
// list_books uses (empty = whole library) so the summary matches the filtered view.
func (db *DB) GetLibraryTotals(ctx context.Context, query string) (LibraryTotals, error) {
	return db.getLibraryTotals(ctx, db.pool, query)
}

// getLibraryTotals is the querier-parameterized core of GetLibraryTotals, split
// out so the count query + scan can be tested against a mock pool.
func (db *DB) getLibraryTotals(ctx context.Context, qr rowScanner, query string) (LibraryTotals, error) {
	var t LibraryTotals
	// One pass: group jobs by book_dir, then count books overall vs. those with
	// no non-done track (fully transcribed). $1 mirrors the list_books ILIKE filter.
	err := qr.QueryRow(ctx, `
		WITH books AS (
			SELECT regexp_replace(file_path, '/[^/]+$', '') AS book_dir,
			       COUNT(*) FILTER (WHERE status <> 'done') AS not_done
			FROM transcription_jobs
			WHERE ($1 = '' OR file_path ILIKE '%' || $1 || '%')
			GROUP BY book_dir
		)
		SELECT COUNT(*),
		       COUNT(*) FILTER (WHERE not_done = 0),
		       COUNT(*) FILTER (WHERE not_done > 0)
		FROM books
	`, query).Scan(&t.TotalBooks, &t.FullyTranscribed, &t.WithPending)
	if err != nil {
		return LibraryTotals{}, fmt.Errorf("library totals query: %w", err)
	}
	return t, nil
}

// GetBookTracks returns the individual track jobs for one book directory,
// ordered by file path, for the expand-to-tracks view. dir must be an exact
// book_dir as returned by GetBookSummaries.
//
// It LEFT JOINs transcripts and run_metrics to surface per-track detail
// (duration, word count, processing time, codec/channels, embed chunk count).
// Most transcripts have no run_metrics row yet — and a pending track has no
// transcript row at all — so every joined column is nullable and the caller
// renders an em dash when nil. The em-dash rendering lives in the templates.
func (db *DB) GetBookTracks(ctx context.Context, dir string) ([]RecentJob, error) {
	return db.getBookTracks(ctx, db.pool, dir)
}

// bookTracksSQL is the per-track detail query, a package-level variable so tests
// can assert its shape (the LEFT JOINs that make every metric nullable).
var bookTracksSQL = `
		SELECT j.id, j.file_path, j.status, j.updated_at, j.error,
		       t.duration_seconds,
		       EXTRACT(EPOCH FROM (m.transcribe_finished_at - m.transcribe_started_at)) AS processing_seconds,
		       m.word_count, m.audio_codec, m.audio_channels, m.embed_chunk_count
		FROM transcription_jobs j
		LEFT JOIN transcripts  t ON t.job_id = j.id
		LEFT JOIN run_metrics  m ON m.job_id = j.id
		WHERE regexp_replace(j.file_path, '/[^/]+$', '') = $1
		ORDER BY j.file_path
	`

// getBookTracks is the querier-parameterized core of GetBookTracks, split out so
// the query execution + scan path can be tested against a mock pool.
func (db *DB) getBookTracks(ctx context.Context, q rowQuerier, dir string) ([]RecentJob, error) {
	rows, err := q.Query(ctx, bookTracksSQL, dir)
	if err != nil {
		return nil, fmt.Errorf("book tracks query: %w", err)
	}
	defer rows.Close()

	var jobs []RecentJob
	for rows.Next() {
		var j RecentJob
		if err := rows.Scan(&j.ID, &j.FilePath, &j.Status, &j.UpdatedAt, &j.Error,
			&j.DurationSeconds, &j.ProcessingSeconds,
			&j.WordCount, &j.AudioCodec, &j.AudioChannels, &j.EmbedChunkCount,
		); err != nil {
			return nil, fmt.Errorf("scan book track: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (book tracks): %w", err)
	}
	return jobs, nil
}

// ─── Track detail (single-track page) ────────────────────────────────────────

// ChunkRow is one transcript_chunks row, trimmed to what the track-detail chunk
// list renders: ordinal, time range, and the text length (not the full text).
type ChunkRow struct {
	ChunkIndex int
	StartSec   float64
	EndSec     float64
	CharCount  int     // len([]rune(text)) — characters, not bytes
	Speaker    *string // dominant speaker, or nil
}

// TrackDetail is the full per-track view for the /track page: the job row plus
// its (optional) transcript and (optional) run_metrics, the transcript's
// segments (the timestamped reader), and its chunk list. HasTranscript is false
// for a pending/claimed/failed track that has no transcripts row yet — the page
// renders a "not transcribed yet" state in that case. Every transcript/metric
// field is nullable because most rows have no run_metrics and pending tracks
// have no transcript at all.
type TrackDetail struct {
	// Job (always present).
	ID        string
	FilePath  string
	Status    string
	UpdatedAt time.Time
	Error     *string
	Attempts  int
	ClaimedBy *string

	// Transcript (present only when HasTranscript).
	HasTranscript   bool
	Language        string
	DurationSeconds float64
	SpeakerCount    *int
	ModelName       string
	TranscriptAt    time.Time
	Segments        []Segment

	// run_metrics (all nullable — most rows have none).
	AudioBytes        *int64
	AudioChannels     *int
	AudioSampleRate   *int
	AudioCodec        *string
	AudioFormat       *string
	ProcessingSeconds *float64
	ASRModel          *string
	ComputeType       *string
	RunnerHost        *string
	Chunked           *bool
	NWindows          *int
	CharCount         *int
	WordCount         *int
	SegmentCount      *int
	EmbedModel        *string
	EmbedChunkCount   *int
	EmbedPromptTokens *int
	EmbedTotalTokens  *int

	// Embedded chunks (empty until the worker embeds the transcript).
	Chunks []ChunkRow
}

// trackDetailSQL fetches the job row plus its optional transcript and optional
// run_metrics in one LEFT-JOINed row. `t.id IS NOT NULL` (aliased
// has_transcript) tells the caller whether a transcript exists at all.
var trackDetailSQL = `
		SELECT j.id, j.file_path, j.status, j.updated_at, j.error, j.attempts, j.claimed_by,
		       (t.id IS NOT NULL)         AS has_transcript,
		       t.language, t.duration_seconds, t.speaker_count, t.model_name, t.created_at, t.segments,
		       m.audio_bytes, m.audio_channels, m.audio_sample_rate, m.audio_codec, m.audio_format,
		       EXTRACT(EPOCH FROM (m.transcribe_finished_at - m.transcribe_started_at)) AS processing_seconds,
		       m.asr_model, m.compute_type, m.runner_host, m.chunked, m.n_windows,
		       m.char_count, m.word_count, m.segment_count,
		       m.embed_model, m.embed_chunk_count, m.embed_prompt_tokens, m.embed_total_tokens
		FROM transcription_jobs j
		LEFT JOIN transcripts  t ON t.job_id = j.id
		LEFT JOIN run_metrics  m ON m.job_id = j.id
		WHERE j.id = $1::uuid
	`

// GetTrackDetail returns the full per-track view for one job UUID: the job, its
// optional transcript (with segments for the timestamped reader), its optional
// run_metrics, and its embedded chunk list. Returns pgx.ErrNoRows if no job has
// that id, which the handler maps to a 404.
//
// The segments returned here are transcripts.segments: immutable ASR
// provenance that carries no corrections and must never be rewritten (CONTRACT
// §2.17 reader audit). A reader that wants CORRECTED text reads the chunk
// projection instead — the MCP get_transcript tool does, through
// GetCorrectedTranscriptPage. The web transcript reader still renders these
// segments (KNOWN GAP): corrections are anchored to chunks, and projecting them
// onto segment/word timing is a later task.
func (db *DB) GetTrackDetail(ctx context.Context, jobID string) (*TrackDetail, error) {
	return db.getTrackDetail(ctx, db.pool, jobID)
}

// getTrackDetail is the querier-parameterized core of GetTrackDetail, split out
// so the single-row + chunk-list path can be tested against a mock pool.
func (db *DB) getTrackDetail(ctx context.Context, q rowScanner, jobID string) (*TrackDetail, error) {
	var d TrackDetail
	var (
		hasTranscript   bool
		language        *string
		durationSeconds *float64
		modelName       *string
		transcriptAt    *time.Time
		segJSON         []byte
	)
	err := q.QueryRow(ctx, trackDetailSQL, jobID).Scan(
		&d.ID, &d.FilePath, &d.Status, &d.UpdatedAt, &d.Error, &d.Attempts, &d.ClaimedBy,
		&hasTranscript,
		&language, &durationSeconds, &d.SpeakerCount, &modelName, &transcriptAt, &segJSON,
		&d.AudioBytes, &d.AudioChannels, &d.AudioSampleRate, &d.AudioCodec, &d.AudioFormat,
		&d.ProcessingSeconds,
		&d.ASRModel, &d.ComputeType, &d.RunnerHost, &d.Chunked, &d.NWindows,
		&d.CharCount, &d.WordCount, &d.SegmentCount,
		&d.EmbedModel, &d.EmbedChunkCount, &d.EmbedPromptTokens, &d.EmbedTotalTokens,
	)
	if err != nil {
		return nil, fmt.Errorf("track detail query: %w", err)
	}

	d.HasTranscript = hasTranscript
	if hasTranscript {
		if language != nil {
			d.Language = *language
		}
		if durationSeconds != nil {
			d.DurationSeconds = *durationSeconds
		}
		if modelName != nil {
			d.ModelName = *modelName
		}
		if transcriptAt != nil {
			d.TranscriptAt = *transcriptAt
		}
		if len(segJSON) > 0 {
			if err := json.Unmarshal(segJSON, &d.Segments); err != nil {
				return nil, fmt.Errorf("unmarshal segments: %w", err)
			}
		}
	}

	// Chunk list (empty until embedded). Keyed on the job's transcript; a missing
	// transcript yields no rows.
	chunks, err := db.getTrackChunks(ctx, q, jobID)
	if err != nil {
		return nil, fmt.Errorf("get track chunks for %s: %w", jobID, err)
	}
	d.Chunks = chunks
	return &d, nil
}

// trackChunksSQL fetches a job's embedded chunks, trimmed to the ordinal /
// time-range / char-length / speaker the chunk list shows.
var trackChunksSQL = `
		SELECT c.chunk_index, c.start_sec, c.end_sec,
		       char_length(c.text) AS char_count, c.speaker
		FROM transcript_chunks c
		JOIN transcripts t ON t.id = c.transcript_id
		WHERE t.job_id = $1::uuid
		ORDER BY c.chunk_index
	`

// getTrackChunks returns the embedded chunks for a job's transcript.
func (db *DB) getTrackChunks(ctx context.Context, q rowQuerier, jobID string) ([]ChunkRow, error) {
	rows, err := q.Query(ctx, trackChunksSQL, jobID)
	if err != nil {
		return nil, fmt.Errorf("track chunks query: %w", err)
	}
	defer rows.Close()

	var out []ChunkRow
	for rows.Next() {
		var c ChunkRow
		if err := rows.Scan(&c.ChunkIndex, &c.StartSec, &c.EndSec, &c.CharCount, &c.Speaker); err != nil {
			return nil, fmt.Errorf("scan track chunk: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (track chunks): %w", err)
	}
	return out, nil
}

// ─── Eval layer (read-only LLM judge, CONTRACT §2.15) ────────────────────────
//
// The methods in this section are the eval layer's ONLY contact with the
// database. They fall into exactly two kinds:
//   - READ a chunk (with its transcript + run ids) to feed the judge.
//   - INSERT a finding row.
// There is intentionally NO UpdateFinding/DeleteFinding and NO method here that
// writes to transcripts/segments/transcript_chunks — the read-only contract is
// enforced structurally by the absence of such methods, not just by convention.

// EvalChunk is one unit of work for the judge: a chunk's text plus the
// addressing it needs to attribute a finding (transcript, run, ordinal, span).
type EvalChunk struct {
	ChunkID            string
	TranscriptID       string
	TranscriptionRunID string // transcription_jobs.id — the run/backend that produced the transcript
	FilePath           string
	ChunkIndex         int
	StartSec           float64
	EndSec             float64
	Text               string
}

// evalChunkSelectSQL is the shared SELECT/JOIN shape used to pull eval chunks.
// It joins each chunk back to its transcript's originating job so a finding can
// carry transcription_run_id (per-backend attribution). It is a package var so
// tests can assert it never contains a write verb against the transcript tables.
//
// It selects COALESCE(c.source_text, c.text) — the PRISTINE chunk text, never
// the corrected surface (CONTRACT §2.17). The judge records rune anchors and
// chunk_text_sha256 against whatever it is shown, and the correction overlay is
// always replayed from pristine; show the judge corrected text and every new
// finding would be born stale (its hash would never match the projection's
// input). Legacy rows have source_text NULL and fall back to c.text, which is
// correct because they carry no corrections.
var evalChunkSelectSQL = `
	SELECT c.id, c.transcript_id, t.job_id, c.file_path,
	       c.chunk_index, c.start_sec, c.end_sec,
	       COALESCE(c.source_text, c.text) AS text
	FROM transcript_chunks c
	JOIN transcripts t ON t.id = c.transcript_id
`

// TranscriptCursor is a keyset position over transcripts ordered by
// (created_at, id). The zero value means "from the beginning". Keyset paging
// (rather than OFFSET or "re-select until empty") is what lets a backfill walk a
// selection in bounded pages even when a page's rows do NOT drop out of the
// selection — a dry run, or a transcript whose judge run failed again.
type TranscriptCursor struct {
	CreatedAt time.Time
	ID        string
}

// CursorAfter returns the cursor positioned just past t.
func CursorAfter(t *Transcript) TranscriptCursor {
	return TranscriptCursor{CreatedAt: t.CreatedAt, ID: t.ID}
}

// keysetArgs maps a cursor to the ($1, $2) pair the keyset predicate expects:
// both NULL for the zero cursor (start of the selection).
func (c TranscriptCursor) keysetArgs() (any, any) {
	if c.ID == "" {
		return nil, nil
	}
	return c.CreatedAt, c.ID
}

// transcriptKeysetPredicate is the shared "strictly after the cursor" clause.
// $1/$2 are the cursor's created_at/id (both NULL = from the start).
const transcriptKeysetPredicate = `($1::timestamptz IS NULL OR (t.created_at, t.id) > ($1::timestamptz, $2::uuid))`

// unevaluatedJobTranscriptsSQL is the --backfill-unevaluated selection: done
// jobs with no eval_finished_at latch, REGARDLESS of embed state, one keyset
// page at a time ($3 = page size). Unlike the gated eval pass it also includes
// jobs whose last judge attempt FAILED (eval_failed_at set, no latch) — that is
// how a failure recorded by the pipeline gets retried.
const unevaluatedJobTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		JOIN transcription_jobs j ON j.id = t.job_id
		WHERE j.status = 'done'
		  AND NOT EXISTS (
		    SELECT 1 FROM run_metrics rm
		    WHERE rm.job_id = j.id AND rm.eval_finished_at IS NOT NULL
		  )
		  AND ` + transcriptKeysetPredicate + `
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $3
	`

// GetUnevaluatedJobTranscripts returns one page (at most limit rows, after
// cursor) of done transcripts whose run_metrics row has eval_finished_at IS NULL
// (or has no run_metrics row at all), regardless of whether the transcript has
// already been embedded. This is the backfill selection for
// `earmark eval --backfill-unevaluated` (CONTRACT §2.15, §1.5): it judges any
// done transcript that slipped through before EVAL_GATES_EMBED was enabled,
// that was embedded with EVAL_IN_PIPELINE=false (eval decoupled from embed), or
// whose last judge attempt failed (latch-only-on-success).
//
// Unlike GetUnevaluatedTranscripts (which restricts to not-yet-embedded), this
// method returns ALL done+not-eval'd transcripts, including already-embedded
// ones. It is paged so the sweep never loads every transcript's segments JSONB
// at once; a non-positive limit is normalized to defaultSelectLimit.
func (db *DB) GetUnevaluatedJobTranscripts(ctx context.Context, after TranscriptCursor, limit int) ([]*Transcript, error) {
	return getTranscriptPage(ctx, db.pool, unevaluatedJobTranscriptsSQL, after, limit, "unevaluated job transcripts")
}

// evalErrorTranscriptsSQL is the --backfill-eval-errors selection: done jobs
// whose judging is known to have gone wrong, one keyset page at a time:
//
//  1. eval_failed_at IS NOT NULL — a failure recorded under latch-only-on-success.
//  2. LEGACY: latched (eval_finished_at set) although chunks were skipped
//     (eval_skipped > 0) — the pre-fix pipeline latched partial runs.
//  3. LEGACY: latched, but a per-job eval error event — or an eval finish event
//     reporting skipped chunks — was logged at/after that run's eval_started_at.
//     The pre-fix gated pass latched every judge failure (and zeroed
//     eval_skipped), so the event log is the only surviving record. The
//     detail->'skipped' cast is guarded by jsonb_typeof so a non-numeric value
//     can never fail the whole query.
//  4. LEGACY: latched with eval_resolved_model IS NULL, but fewer chunks were
//     judged than the transcript has stored (eval_chunks < count of
//     transcript_chunks), and no chunk was added since the run's
//     eval_started_at (eval_finished_at when unset). The pre-fix CLI backfill
//     aborted on the first client timeout and still latched with
//     eval_skipped = 0, the chunks judged so far, and no event — this is the
//     only trace it leaves. A NULL resolved model covers every pre-0a run plus
//     post-0a runs whose endpoint reported no model (or the no-judge latch);
//     post-0a runs latch only on full success, so they cannot have a short
//     eval_chunks against the set they judged. The chunk-age guard matters
//     because a later re-embed (ReembedJobs deletes, the worker re-inserts) or
//     a re-chunk that adds rows changes the count without the judge having
//     seen it; an in-place stale rebuild keeps created_at but not the count.
//     (The gated pipeline judged before embedding, so its chunks are always
//     newer than its run; its failures are 2-3's business.) eval_started_at is
//     host time while created_at is the DB's now(), so clock skew matters only
//     for chunks written within the skew of the run: a lagging host clock can
//     only hide a match, a leading one can add a re-judge. Known gap: a legacy
//     aborted run whose chunks were added to or replaced after it is
//     undetectable here — the set it judged is gone from the count.
//
// A successful re-judge writes a new eval_started_at (after those events),
// eval_skipped = 0, eval_chunks = every stored chunk, and clears eval_failed_at,
// so the job drops out of all four.
const evalErrorTranscriptsSQL = `
		SELECT t.id, t.job_id, t.file_path, t.checksum,
		       t.language, t.duration_seconds, t.speaker_count,
		       t.segments, t.raw_text, t.model_name, t.created_at
		FROM transcripts t
		JOIN transcription_jobs j ON j.id = t.job_id
		JOIN run_metrics rm ON rm.job_id = j.id
		WHERE j.status = 'done'
		  AND (
		    rm.eval_failed_at IS NOT NULL
		    OR (rm.eval_finished_at IS NOT NULL AND (
		      COALESCE(rm.eval_skipped, 0) > 0
		      OR EXISTS (
		        SELECT 1 FROM pipeline_events pe
		        WHERE pe.job_id = j.id
		          AND pe.stage = 'eval'
		          AND (pe.event = 'error'
		               OR (pe.event = 'finish'
		                   AND CASE WHEN jsonb_typeof(pe.detail->'skipped') = 'number'
		                            THEN (pe.detail->>'skipped')::numeric > 0
		                            ELSE false END))
		          AND pe.created_at >= COALESCE(rm.eval_started_at, '-infinity'::timestamptz)
		      )
		      OR (rm.eval_resolved_model IS NULL
		          AND COALESCE(rm.eval_chunks, 0) < (
		            SELECT count(*) FROM transcript_chunks c WHERE c.transcript_id = t.id
		          )
		          AND NOT EXISTS (
		            SELECT 1 FROM transcript_chunks c
		            WHERE c.transcript_id = t.id
		              AND c.created_at > COALESCE(rm.eval_started_at, rm.eval_finished_at)
		          ))
		    ))
		  )
		  AND ` + transcriptKeysetPredicate + `
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT $3
	`

// GetEvalErrorTranscripts returns one page (at most limit rows, after cursor) of
// done transcripts whose judging failed — including legacy ones the pre-fix
// pipeline latched as done anyway (see evalErrorTranscriptsSQL). This is the
// selection for `earmark eval --backfill-eval-errors`. Read-only.
func (db *DB) GetEvalErrorTranscripts(ctx context.Context, after TranscriptCursor, limit int) ([]*Transcript, error) {
	return getTranscriptPage(ctx, db.pool, evalErrorTranscriptsSQL, after, limit, "eval-error transcripts")
}

// getTranscriptPage runs one keyset-paged transcript selection.
func getTranscriptPage(ctx context.Context, q rowQuerier, sql string, after TranscriptCursor, limit int, what string) ([]*Transcript, error) {
	c1, c2 := after.keysetArgs()
	rows, err := q.Query(ctx, sql, c1, c2, normalizeSelectLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", what, err)
	}
	return scanTranscriptRows(rows) // scanTranscriptRows closes rows
}

// FindingKey identifies a finding for de-duplication on re-judge: the same
// chunk, span, issue type and correction.
type FindingKey struct {
	ChunkID             string
	OriginalText        string
	IssueType           string
	SuggestedCorrection string
}

// KeyOf returns f's de-duplication key.
func KeyOf(f Finding) FindingKey {
	k := FindingKey{OriginalText: f.OriginalText, IssueType: f.IssueType}
	if f.ChunkID != nil {
		k.ChunkID = *f.ChunkID
	}
	if f.SuggestedCorrection != nil {
		k.SuggestedCorrection = *f.SuggestedCorrection
	}
	return k
}

// findingKeysSQL reads the dedupe keys of a transcript's live findings.
// Superseded rows are not keys: a cleared finding (db.ClearFindings) keeps its
// transcript_id, and a re-judge after a clear must propose it again.
const findingKeysSQL = `
	SELECT COALESCE(chunk_id::text, ''), original_text, issue_type,
	       COALESCE(suggested_correction, '')
	FROM transcript_findings
	WHERE transcript_id = $1
	  AND patch_state <> 'superseded'
`

// GetFindingKeys returns the de-duplication keys of every live finding already
// recorded for a transcript (any patch_state but superseded). Read-only. A
// re-judge of a transcript whose earlier judge run partially succeeded uses it
// to skip the findings that run already recorded, so retrying never doubles
// them up; findings an operator cleared are archived as superseded and do not
// block re-proposing.
func (db *DB) GetFindingKeys(ctx context.Context, transcriptID string) (map[FindingKey]bool, error) {
	return getFindingKeys(ctx, db.pool, transcriptID)
}

func getFindingKeys(ctx context.Context, q rowQuerier, transcriptID string) (map[FindingKey]bool, error) {
	rows, err := q.Query(ctx, findingKeysSQL, transcriptID)
	if err != nil {
		return nil, fmt.Errorf("query finding keys: %w", err)
	}
	defer rows.Close()
	keys := map[FindingKey]bool{}
	for rows.Next() {
		var k FindingKey
		if err := rows.Scan(&k.ChunkID, &k.OriginalText, &k.IssueType, &k.SuggestedCorrection); err != nil {
			return nil, fmt.Errorf("scan finding key: %w", err)
		}
		keys[k] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate finding keys: %w", err)
	}
	return keys, nil
}

// GetEvalChunksForBook returns the chunks whose file_path contains substr
// (case-insensitive), in path/chunk order, capped at limit (≤0 → a sane
// default). Read-only. The substring match mirrors `requeue` ergonomics so the
// operator can pass a title fragment (e.g. "Project Hail Mary").
func (db *DB) GetEvalChunksForBook(ctx context.Context, substr string, limit int) ([]EvalChunk, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := db.pool.Query(ctx, evalChunkSelectSQL+`
		WHERE c.file_path ILIKE $1
		ORDER BY c.file_path, c.chunk_index
		LIMIT $2
	`, likePattern(substr), limit)
	if err != nil {
		return nil, fmt.Errorf("eval chunks for book query: %w", err)
	}
	defer rows.Close()
	return scanEvalChunks(rows)
}

// GetEvalChunksForTranscript returns a transcript's STORED chunk rows (their
// real IDs and pristine text), in chunk order. Read-only. Used by the eval
// backfill for transcripts that were already embedded: those rows may carry
// random IDs (the ungated worker path), so findings must reference the stored
// IDs rather than regenerated UUIDv5 ones. Empty when not yet embedded.
func (db *DB) GetEvalChunksForTranscript(ctx context.Context, transcriptID string) ([]EvalChunk, error) {
	rows, err := db.pool.Query(ctx, evalChunkSelectSQL+`
		WHERE c.transcript_id = $1
		ORDER BY c.chunk_index
	`, transcriptID)
	if err != nil {
		return nil, fmt.Errorf("eval chunks for transcript query: %w", err)
	}
	defer rows.Close()
	return scanEvalChunks(rows)
}

// SampleEvalChunks returns up to limit randomly-sampled chunks across the whole
// library (read-only). Used by `earmark eval --sample N` to bound cost to N
// judge calls regardless of library size while staying representative.
func (db *DB) SampleEvalChunks(ctx context.Context, limit int) ([]EvalChunk, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.pool.Query(ctx, evalChunkSelectSQL+`
		ORDER BY random()
		LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("sample eval chunks query: %w", err)
	}
	defer rows.Close()
	return scanEvalChunks(rows)
}

func scanEvalChunks(rows pgx.Rows) ([]EvalChunk, error) {
	var out []EvalChunk
	for rows.Next() {
		var c EvalChunk
		if err := rows.Scan(&c.ChunkID, &c.TranscriptID, &c.TranscriptionRunID,
			&c.FilePath, &c.ChunkIndex, &c.StartSec, &c.EndSec, &c.Text); err != nil {
			return nil, fmt.Errorf("scan eval chunk: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (eval chunks): %w", err)
	}
	return out, nil
}

// Finding is one suspected-error row to INSERT into transcript_findings.
//
// A finding is a PROPOSED patch (§2.16): the judge that writes it is still
// read-only and never applies suggested_correction itself. A human accepts the
// patch through internal/patch, and only that accepted decision rewrites the
// chunk. The anchor trio below is what makes the proposal precisely applicable
// later — see internal/patch.Locate.
type Finding struct {
	TranscriptID        string
	FilePath            string
	ChunkID             *string
	ChunkIndex          *int
	StartSec            float64
	EndSec              float64
	OriginalText        string
	IssueType           string
	SuggestedCorrection *string
	Confidence          float64
	// Model is the judge model REQUESTED; ResolvedModel is the one the endpoint
	// reported serving the chunk (NULL when it did not say).
	Model              string
	ResolvedModel      *string
	TranscriptionRunID *string
	// AnchorOffset / AnchorOccurrence pin which span of the chunk this refers
	// to. NULL when the model did not report a usable position.
	AnchorOffset     *int
	AnchorOccurrence *int
	// ChunkTextSHA256 fingerprints the chunk as the judge saw it, so the apply
	// path can refuse to edit a revision the model never reviewed.
	ChunkTextSHA256 *string
	// Recipe is how the finding was made (CONTRACT §1.9): InsertFindings
	// registers it and stamps its ID into recipe_id. nil → recipe_id NULL.
	Recipe *recipe.Recipe
	// FnCallID is the fn_calls row of the judge call that proposed it
	// (CONTRACT §2.15 "Judge calls"); nil → NULL.
	FnCallID *int64
	// JudgePassID is the judge_passes row it was proposed in. Set by
	// CommitJudgePass; nil → NULL.
	JudgePassID *int64
}

// insertFindingSQL is the INSERT for one finding. Package var so a test can
// assert it is an INSERT into transcript_findings and touches no other table —
// the read-only-over-transcripts guard at the SQL level.
var insertFindingSQL = `
	INSERT INTO transcript_findings
	       (transcript_id, file_path, chunk_id, chunk_index, start_sec, end_sec,
	        original_text, issue_type, suggested_correction, confidence, model,
	        transcription_run_id, anchor_offset, anchor_occurrence,
	        chunk_text_sha256, resolved_model, recipe_id, fn_call_id, judge_pass_id)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
`

// InsertFindings stores judge findings in one transaction. Insert-only: it never
// updates or deletes any row, and writes to no table other than
// transcript_findings — and recipes, where it registers (insert-if-absent) each
// finding's recipe before stamping its ID, so a recipe first seen mid-run (a
// fallback model answering) is recorded on the fly. A nil/empty slice is a
// no-op.
func (db *DB) InsertFindings(ctx context.Context, findings []Finding) error {
	if len(findings) == 0 {
		return nil
	}
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin findings tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ids, err := registerFindingRecipes(ctx, tx, findings)
	if err != nil {
		return err
	}
	if err := insertFindingRows(ctx, tx, findings, ids); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// registerFindingRecipes registers (insert-if-absent) each finding's recipe
// once and returns its id per finding (nil for a nil recipe).
func registerFindingRecipes(ctx context.Context, ex execer, findings []Finding) ([]*string, error) {
	registered := map[*recipe.Recipe]*string{}
	out := make([]*string, len(findings))
	for i, f := range findings {
		recipeID, ok := registered[f.Recipe]
		if !ok && f.Recipe != nil {
			id, err := registerRecipe(ctx, ex, *f.Recipe)
			if err != nil {
				return nil, fmt.Errorf("finding %d: %w", i, err)
			}
			recipeID = &id
			registered[f.Recipe] = recipeID
		}
		out[i] = recipeID
	}
	return out, nil
}

// insertFindingRows inserts findings, recipeIDs[i] stamping finding i.
func insertFindingRows(ctx context.Context, ex execer, findings []Finding, recipeIDs []*string) error {
	for i, f := range findings {
		if _, err := ex.Exec(ctx, insertFindingSQL,
			f.TranscriptID, f.FilePath, f.ChunkID, f.ChunkIndex, f.StartSec, f.EndSec,
			f.OriginalText, f.IssueType, f.SuggestedCorrection, f.Confidence, f.Model,
			f.TranscriptionRunID, f.AnchorOffset, f.AnchorOccurrence, f.ChunkTextSHA256,
			f.ResolvedModel, recipeIDs[i], f.FnCallID, f.JudgePassID,
		); err != nil {
			return fmt.Errorf("insert finding %d: %w", i, err)
		}
	}
	return nil
}

// clearFindingsSQL archives findings: a clear is a supersede, never a DELETE,
// so the decisions and their finding_events history survive (CONTRACT §2.15
// "Clearing", §2.17). Package vars so a test can assert their shape.
//
// One statement. Lock order: the findings in scope (tgt, in id order), then
// their chunks (flag). Every writer that locks several findings takes them in
// id order and before any chunk — requeue too, after its transcript locks
// (transcripts → findings in id order → chunks via the delete cascade) — so a
// clear racing a requeue, a decide, a review or ClearEmbeddingStale queues
// instead of deadlocking:
//   - tgt locks the findings in scope that may still move ($1, every state but
//     superseded, derived from patch.CanTransition like requeue's), in id
//     order;
//   - upd moves them to superseded, stamping superseded_at (a parked
//     finding's unanchorable_reason is cleared: the schema allows it only on
//     unanchorable rows), and returns each one's PREVIOUS state;
//   - flag marks the chunk of every finding that was in the overlay ($2,
//     accepted/applied) embedding_stale, addressed like
//     markChunkStaleForFindingSQL, so the next rebuild replays the transcript
//     without the cleared correction — the served and embedded text stay what
//     the audit log says they are.
//
// It returns the number of findings moved and the ids of those that were in
// the overlay (re-flagged again after commit, see ClearFindings). Unlike a
// requeue's archive, a cleared finding keeps its transcript_id: the transcript
// still exists. The scoped form ($3 = likePrefix(dir) + "/%", $4 = dir)
// matches the book directory and everything beneath it, with LIKE wildcards in
// the directory name escaped.
const clearFindingsCTE = `
	upd AS (
	    UPDATE transcript_findings f
	       SET patch_state = 'superseded', superseded_at = now(), unanchorable_reason = NULL
	      FROM tgt
	     WHERE f.id = tgt.id
	    RETURNING f.id, f.transcript_id, f.chunk_index, f.chunk_id, tgt.patch_state AS was
	), flag AS (
	    UPDATE transcript_chunks c
	       SET embedding_stale = true
	      FROM upd f
	     WHERE f.was = ANY($2)
	       AND ((f.chunk_index IS NOT NULL
	             AND c.transcript_id = f.transcript_id
	             AND c.chunk_index = f.chunk_index)
	            OR (f.chunk_index IS NULL AND c.id = f.chunk_id))
	    RETURNING c.id
	)
	SELECT (SELECT count(*) FROM upd),
	       ARRAY(SELECT id::text FROM upd WHERE was = ANY($2) ORDER BY id),
	       (SELECT count(*) FROM flag)`

var (
	clearFindingsAllSQL = `
	WITH tgt AS (
	    SELECT id, patch_state FROM transcript_findings
	     WHERE patch_state = ANY($1)
	     ORDER BY id
	       FOR UPDATE
	), ` + clearFindingsCTE
	clearFindingsDirSQL = `
	WITH tgt AS (
	    SELECT id, patch_state FROM transcript_findings
	     WHERE patch_state = ANY($1)
	       AND (file_path LIKE $3 ESCAPE '\' OR file_path = $4)
	     ORDER BY id
	       FOR UPDATE
	), ` + clearFindingsCTE
)

// setLocalLockTimeoutSQL bounds every lock wait of the transaction it runs in
// (Postgres lock_timeout, transaction-local). ClearFindings and
// ClearEmbeddingStale run it first: both lock findings a rebuild, a decide run
// or a requeue may hold, and neither caller's context carries a deadline (the
// worker's never does). A timeout aborts the transaction with SQLSTATE 55P03:
// nothing is half-written, a clear can be retried, and a chunk whose flag was
// not cleared stays flagged and is rebuilt again next cycle.
const setLocalLockTimeoutSQL = `SET LOCAL lock_timeout = '5s'`

// clearFindingsReason is the finding_events reason of a clear's transitions.
const clearFindingsReason = "cleared"

// ClearFindings archives recorded findings as superseded and returns the
// number of rows moved. actor attributes the transitions in finding_events
// (the caller's attribution, e.g. "mcp:dashboard"; required). It writes
// transcript_findings (and, through the transition trigger, finding_events —
// one 'transition' per finding, reason 'cleared') and the embedding_stale flag
// of the chunks whose accepted/applied correction it withdrew. It never
// touches transcripts, segments, or the text of transcript_chunks. The
// archived rows stay readable for audit (list_transcript_corrections
// state=superseded) and no longer count as eval dedupe keys, so re-running
// eval proposes them afresh. When dir is non-empty the clear is scoped to that
// book directory (prefix match); empty dir clears all findings.
//
// A rebuild that read the overlay before the clear cannot clear the flag
// afterwards: ClearEmbeddingStale takes the ids it replayed, locks them, and
// keeps any chunk flagged whose replayed correction has since left the
// overlay. After the commit the withdrawn corrections' chunks are flagged once
// more, as RevertDecisions does — defence in depth for a rebuild still running
// a build without that guard during a rollout. That pass runs detached from
// the caller's cancellation with a short timeout; a failure is logged at
// Error, not returned — the clear itself committed.
func (db *DB) ClearFindings(ctx context.Context, dir, actor string) (int64, error) {
	if strings.TrimSpace(actor) == "" {
		return 0, errors.New("clear findings: actor is required")
	}
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin clear findings tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, err := clearFindingsTx(ctx, tx, dir, actor)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit clear findings tx: %w", err)
	}
	if len(res.withdrawn) > 0 {
		// The clear has committed: finish this even if the caller (an htmx
		// request) has gone away, but never hang on it.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), clearReflagTimeout)
		defer cancel()
		if _, err := db.pool.Exec(rctx, reflagChunksSQL, res.withdrawn); err != nil {
			db.log.Error("re-flag of cleared corrections' chunks failed after commit: a rebuild "+
				"running a build without the replayed-set guard can clear the flag and keep the "+
				"withdrawn correction embedded until that chunk is next rebuilt",
				"findings", len(res.withdrawn), "error", err)
		}
	}
	return res.moved, nil
}

// clearReflagTimeout bounds ClearFindings' post-commit re-flag.
const clearReflagTimeout = 10 * time.Second

// clearResult is what one clear did: findings moved, the ids of those that
// were in the overlay, and the chunks flagged for rebuild in the transaction.
type clearResult struct {
	moved     int64
	withdrawn []string
	flagged   int64
}

// clearTx is the slice of pgx.Tx the clear needs.
type clearTx interface {
	execer
	rowQueryer
}

// clearFindingsTx is ClearFindings' transaction body, split out so its
// statement sequence is testable against a pgxmock transaction.
func clearFindingsTx(ctx context.Context, tx clearTx, dir, actor string) (clearResult, error) {
	var res clearResult
	if _, err := tx.Exec(ctx, setLocalLockTimeoutSQL); err != nil {
		return res, fmt.Errorf("clear findings: set lock_timeout: %w", err)
	}
	if err := SetEventContext(ctx, tx, EventContext{Actor: actor, Reason: clearFindingsReason}); err != nil {
		return res, err
	}
	dir = strings.TrimRight(strings.TrimSpace(dir), "/")
	var row pgx.Row
	if dir == "" {
		row = tx.QueryRow(ctx, clearFindingsAllSQL, supersedeFromStates, overlayStates)
	} else {
		row = tx.QueryRow(ctx, clearFindingsDirSQL, supersedeFromStates, overlayStates,
			likePrefix(dir)+"/%", dir)
	}
	if err := row.Scan(&res.moved, &res.withdrawn, &res.flagged); err != nil {
		return clearResult{}, fmt.Errorf("clear findings: %w", err)
	}
	return res, nil
}

// FindingsSummary is the dashboard's per-book + library findings rollup.
type FindingsSummary struct {
	TotalFindings    int
	MeanConfidence   *float64 // nil when no findings yet
	HighConfidence   int      // confidence >= 0.8
	MediumConfidence int      // 0.4 <= confidence < 0.8
	LowConfidence    int      // confidence < 0.4
	ByIssueType      []IssueTypeCount
	ByBook           []BookFindings
}

// IssueTypeCount is one issue-type tally for the library-wide breakdown.
type IssueTypeCount struct {
	IssueType string
	Count     int
}

// BookFindings is one book's findings rollup for the dashboard's per-book table.
type BookFindings struct {
	FilePath       string // a representative track path within the book
	BookDir        string
	Count          int
	MeanConfidence float64
	TopIssueType   string
}

// The /findings dashboard queries count LIVE findings only. Superseded rows
// (archived by a requeue, CONTRACT §1.4, or a clear, §2.15) describe a
// replaced transcript or a withdrawn judge run, so counting them next to the
// re-judged findings would double a book. Duplicate rows (§2.17) agree with a
// representative that is already counted, so counting them would count one
// fix twice. Both stay readable through list_transcript_corrections
// state=superseded / state=duplicate.
const liveFindingsSQL = `patch_state NOT IN ('superseded', 'duplicate')`

var (
	findingsTotalsSQL = `
		SELECT COUNT(*),
		       AVG(confidence),
		       COUNT(*) FILTER (WHERE confidence >= 0.8),
		       COUNT(*) FILTER (WHERE confidence >= 0.4 AND confidence < 0.8),
		       COUNT(*) FILTER (WHERE confidence < 0.4)
		FROM transcript_findings
		WHERE ` + liveFindingsSQL
	findingsByIssueTypeSQL = `
		SELECT issue_type, COUNT(*) AS n
		FROM transcript_findings
		WHERE ` + liveFindingsSQL + `
		GROUP BY issue_type
		ORDER BY n DESC, issue_type`
	findingsByBookSQL = `
		WITH per_book AS (
			SELECT regexp_replace(file_path, '/[^/]+$', '') AS book_dir,
			       MIN(file_path)        AS sample_path,
			       COUNT(*)              AS n,
			       AVG(confidence)       AS mean_conf,
			       mode() WITHIN GROUP (ORDER BY issue_type) AS top_issue
			FROM transcript_findings
			WHERE ` + liveFindingsSQL + `
			GROUP BY book_dir
		)
		SELECT book_dir, sample_path, n, mean_conf, top_issue
		FROM per_book
		ORDER BY n DESC, book_dir`
)

// GetFindingsSummary returns the library-wide findings rollup (read-only) used by
// the dashboard /findings page: totals, confidence buckets, an issue-type tally,
// and a per-book breakdown. Empty (not nil-erroring) on a fresh install.
func (db *DB) GetFindingsSummary(ctx context.Context) (*FindingsSummary, error) {
	s := &FindingsSummary{}

	// Totals + confidence buckets in one pass. MeanConfidence is nil when there
	// are zero findings (AVG over no rows is NULL → nilable pointer).
	if err := db.pool.QueryRow(ctx, findingsTotalsSQL).Scan(&s.TotalFindings, &s.MeanConfidence,
		&s.HighConfidence, &s.MediumConfidence, &s.LowConfidence); err != nil {
		return nil, fmt.Errorf("findings totals query: %w", err)
	}

	// Issue-type tally, most common first.
	typeRows, err := db.pool.Query(ctx, findingsByIssueTypeSQL)
	if err != nil {
		return nil, fmt.Errorf("findings issue-type query: %w", err)
	}
	defer typeRows.Close()
	for typeRows.Next() {
		var it IssueTypeCount
		if err := typeRows.Scan(&it.IssueType, &it.Count); err != nil {
			return nil, fmt.Errorf("scan issue-type count: %w", err)
		}
		s.ByIssueType = append(s.ByIssueType, it)
	}
	if err := typeRows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (issue-type): %w", err)
	}

	// Per-book rollup: group by book directory (dirname of file_path).
	bookRows, err := db.pool.Query(ctx, findingsByBookSQL)
	if err != nil {
		return nil, fmt.Errorf("findings per-book query: %w", err)
	}
	defer bookRows.Close()
	for bookRows.Next() {
		var b BookFindings
		if err := bookRows.Scan(&b.BookDir, &b.FilePath, &b.Count, &b.MeanConfidence, &b.TopIssueType); err != nil {
			return nil, fmt.Errorf("scan book findings: %w", err)
		}
		s.ByBook = append(s.ByBook, b)
	}
	if err := bookRows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (per-book findings): %w", err)
	}

	return s, nil
}

// FindingRow is one individual finding for the triage worklist (global + per-book).
// It is the row-level companion to FindingsSummary's roll-up: the /findings page
// and per-book Book section render these so the operator can read each suspected
// error (not just per-book counts) and jump to the book it belongs to. JobID is
// the transcription_jobs.id of the track this finding's file_path belongs to,
// carried now so a later PR can deep-link to the track reader without a schema or
// query change; it scans to nil when no job row matches (LEFT JOIN).
type FindingRow struct {
	ID                  string
	FilePath            string // track path
	BookDir             string // regexp_replace(file_path,'/[^/]+$','')
	JobID               *string
	ChunkIndex          *int
	StartSec            float64
	EndSec              float64
	OriginalText        string
	IssueType           string
	SuggestedCorrection *string
	Confidence          float64
}

// listFindingsSQL / listFindingsInBookSQL are the worklist queries, package-level
// vars so a test can assert their shape (SELECT-only, scoped vs global). The
// scoped form adds a single `file_path LIKE $2 ESCAPE '\'` clause; the prefix is
// built with likePrefix(dir) + "/%" EXACTLY as textSearchInBookSQL and the
// scoped clear (clearFindingsDirSQL) build theirs, so "show this book's
// findings" selects the same book set "search this book" and "clear this
// book's findings" do — a '_' or '%' in the directory name is a literal, never
// a wildcard. (The clear additionally matches file_path = dir exactly, so it
// can be scoped to one track.) The LEFT JOIN to transcription_jobs lets a
// finding still surface (with JobID nil) if its job row is gone.
var (
	listFindingsSQL = `
		SELECT tf.id, tf.file_path,
		       regexp_replace(tf.file_path, '/[^/]+$', '') AS book_dir,
		       j.id AS job_id,
		       tf.chunk_index, tf.start_sec, tf.end_sec, tf.original_text,
		       tf.issue_type, tf.suggested_correction, tf.confidence
		FROM transcript_findings tf
		LEFT JOIN transcription_jobs j ON j.file_path = tf.file_path
		WHERE tf.` + liveFindingsSQL + `
		ORDER BY tf.confidence DESC, tf.file_path, tf.start_sec
		LIMIT $1
	`
	listFindingsInBookSQL = `
		SELECT tf.id, tf.file_path,
		       regexp_replace(tf.file_path, '/[^/]+$', '') AS book_dir,
		       j.id AS job_id,
		       tf.chunk_index, tf.start_sec, tf.end_sec, tf.original_text,
		       tf.issue_type, tf.suggested_correction, tf.confidence
		FROM transcript_findings tf
		LEFT JOIN transcription_jobs j ON j.file_path = tf.file_path
		WHERE tf.file_path LIKE $2 ESCAPE '\'
		  AND tf.` + liveFindingsSQL + `
		ORDER BY tf.confidence DESC, tf.file_path, tf.start_sec
		LIMIT $1
	`
)

// defaultFindingsListLimit caps a worklist query when the caller passes limit <= 0.
const defaultFindingsListLimit = 200

// ListFindings returns individual finding rows sorted by confidence DESC (highest
// first — the triage order). dir == "" returns the whole-library worklist; a
// non-empty dir scopes to one book (file_path under "<dir>/"). limit caps the rows
// (<= 0 → defaultFindingsListLimit). Read-only: it never touches any table other
// than transcript_findings (joined read-only to transcription_jobs for the JobID).
func (db *DB) ListFindings(ctx context.Context, dir string, limit int) ([]FindingRow, error) {
	return db.listFindings(ctx, db.pool, dir, limit)
}

// listFindings is the querier-parameterized core of ListFindings, split out so the
// query execution + scan path is testable against a mock pool (mirrors
// getBookTracks / textSearchInBook).
func (db *DB) listFindings(ctx context.Context, q rowQuerier, dir string, limit int) ([]FindingRow, error) {
	if limit <= 0 {
		limit = defaultFindingsListLimit
	}
	dir = strings.TrimRight(strings.TrimSpace(dir), "/")

	var rows pgx.Rows
	var err error
	if dir == "" {
		rows, err = q.Query(ctx, listFindingsSQL, limit)
	} else {
		prefix := likePrefix(dir) + "/%"
		rows, err = q.Query(ctx, listFindingsInBookSQL, limit, prefix)
	}
	if err != nil {
		return nil, fmt.Errorf("list findings query: %w", err)
	}
	defer rows.Close()

	var out []FindingRow
	for rows.Next() {
		var f FindingRow
		if err := rows.Scan(&f.ID, &f.FilePath, &f.BookDir, &f.JobID,
			&f.ChunkIndex, &f.StartSec, &f.EndSec, &f.OriginalText,
			&f.IssueType, &f.SuggestedCorrection, &f.Confidence,
		); err != nil {
			return nil, fmt.Errorf("scan finding row: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (list findings): %w", err)
	}
	return out, nil
}

// findingsCountByBookSQL is the whole-library findings-count aggregate, keyed by
// book directory exactly as GetFindingsSummary's per_book CTE — one GROUP BY over
// transcript_findings rather than one query per book row (the library list is
// paged, so a per-row count would be N+1). Package-level so a test can assert the
// SQL shape, mirroring listFindingsSQL.
var findingsCountByBookSQL = `
	SELECT regexp_replace(file_path, '/[^/]+$', '') AS book_dir, COUNT(*)
	FROM transcript_findings
	WHERE ` + liveFindingsSQL + `
	GROUP BY book_dir
`

// GetFindingsCountByBook returns the number of recorded findings keyed by book
// directory (dirname of file_path), for the ⚑ findings-count column on the
// library list. It runs ONE aggregate query for the whole library so the paged
// list can look up each row's count by its Dir without an N+1. Read-only: it
// touches only transcript_findings. The map is empty (not nil-erroring) on a
// fresh install.
func (db *DB) GetFindingsCountByBook(ctx context.Context) (map[string]int, error) {
	return db.getFindingsCountByBook(ctx, db.pool)
}

// getFindingsCountByBook is the querier-parameterized core of
// GetFindingsCountByBook, split out so the query + scan path is testable against
// a mock pool (mirrors listFindings / getBookTracks).
func (db *DB) getFindingsCountByBook(ctx context.Context, q rowQuerier) (map[string]int, error) {
	rows, err := q.Query(ctx, findingsCountByBookSQL)
	if err != nil {
		return nil, fmt.Errorf("findings count by book query: %w", err)
	}
	defer rows.Close()

	out := make(map[string]int)
	for rows.Next() {
		var dir string
		var n int
		if err := rows.Scan(&dir, &n); err != nil {
			return nil, fmt.Errorf("scan findings count: %w", err)
		}
		out[dir] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (findings count by book): %w", err)
	}
	return out, nil
}

// ─── Checksum helper ─────────────────────────────────────────────────────────

// ComputeFileChecksum returns the SHA-256 hex digest of a file.
func (db *DB) ComputeFileChecksum(filePath string) (string, error) {
	// #nosec G304 — path validated by caller
	f, err := os.Open(filepath.Clean(filePath))
	if err != nil {
		return "", fmt.Errorf("open: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// IsJobQueued returns true if a transcription_jobs row already exists for the
// given checksum (in any status).
func (db *DB) IsJobQueued(ctx context.Context, checksum string) (bool, error) {
	var exists bool
	err := db.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM transcription_jobs WHERE checksum = $1)
	`, checksum).Scan(&exists)
	return exists, err
}

// PruneAppleDoubleJobs deletes any jobs whose filename is a macOS AppleDouble
// sidecar (basename begins with "._"). These are metadata files that were
// enqueued before the monitor learned to skip them; their transcripts and
// chunks cascade-delete. Returns the number of rows removed. Idempotent.
func (db *DB) PruneAppleDoubleJobs(ctx context.Context) (int, error) {
	tag, err := db.pool.Exec(ctx, `
		DELETE FROM transcription_jobs
		WHERE file_path ~ '(^|/)\._[^/]*$'
	`)
	if err != nil {
		return 0, fmt.Errorf("prune appledouble jobs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// ─── Requeue / redo operations ─────────────────────────────────────────────────

// JobMatch is a lightweight view of a job used for requeue previews.
type JobMatch struct {
	ID       string
	FilePath string
	Status   string
}

// likePattern wraps a user substring for a case-insensitive ILIKE match. It
// escapes the LIKE metacharacters (%, _, \) in the user input via likePrefix
// before adding the surrounding % wildcards, so a substring containing % or _
// matches those characters literally instead of widening the match. This keeps
// the match a true substring (preserving the title-fragment ergonomics) while
// closing the unbounded-wildcard hole that would otherwise let `eval`/`requeue`
// scope explode. The escaping assumes the default Postgres LIKE escape char (\),
// which the bare `ILIKE $1` call sites all use.
func likePattern(substr string) string { return "%" + likePrefix(substr) + "%" }

// FindJobs returns jobs whose file_path contains substr (case-insensitive),
// for previewing a requeue before it runs.
func (db *DB) FindJobs(ctx context.Context, substr string) ([]JobMatch, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT id, file_path, status
		FROM   transcription_jobs
		WHERE  file_path ILIKE $1
		ORDER BY file_path
	`, likePattern(substr))
	if err != nil {
		return nil, fmt.Errorf("find jobs: %w", err)
	}
	defer rows.Close()
	return scanJobMatches(rows)
}

// FindFailedJobs returns all jobs currently in the 'failed' state.
func (db *DB) FindFailedJobs(ctx context.Context) ([]JobMatch, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT id, file_path, status
		FROM   transcription_jobs
		WHERE  status = 'failed'
		ORDER BY file_path
	`)
	if err != nil {
		return nil, fmt.Errorf("find failed jobs: %w", err)
	}
	defer rows.Close()
	return scanJobMatches(rows)
}

// FailedJob is a rich view of a failed job for the dashboard failures view —
// includes the full error, retry count, and which runner last claimed it.
type FailedJob struct {
	ID        string
	FilePath  string
	Error     *string
	Attempts  int
	ClaimedBy *string
	UpdatedAt time.Time
}

// GetFailedJobs returns every job in the 'failed' state with full triage detail,
// newest failure first.
func (db *DB) GetFailedJobs(ctx context.Context) ([]FailedJob, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT id, file_path, error, attempts, claimed_by, updated_at
		FROM   transcription_jobs
		WHERE  status = 'failed'
		ORDER BY updated_at DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("get failed jobs: %w", err)
	}
	defer rows.Close()

	var out []FailedJob
	for rows.Next() {
		var f FailedJob
		if err := rows.Scan(&f.ID, &f.FilePath, &f.Error, &f.Attempts, &f.ClaimedBy, &f.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan failed job: %w", err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (failed jobs): %w", err)
	}
	return out, nil
}

func scanJobMatches(rows pgx.Rows) ([]JobMatch, error) {
	var matches []JobMatch
	for rows.Next() {
		var m JobMatch
		if err := rows.Scan(&m.ID, &m.FilePath, &m.Status); err != nil {
			return nil, fmt.Errorf("scan job match: %w", err)
		}
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error (job matches): %w", err)
	}
	return matches, nil
}

// RequeueJobs re-runs the full pipeline for jobs whose file_path contains substr:
// it archives their findings as superseded, deletes their transcripts
// (cascading to chunks) and resets the jobs to 'pending' with attempts cleared.
// Returns the file paths that were reset.
func (db *DB) RequeueJobs(ctx context.Context, substr string) ([]string, error) {
	return db.requeue(ctx, requeueByPath, likePattern(substr))
}

// RequeueFailed re-runs the pipeline for every job in the 'failed' state.
// Returns the file paths that were reset.
func (db *DB) RequeueFailed(ctx context.Context) ([]string, error) {
	return db.requeue(ctx, requeueFailed)
}

// RequeueByID re-runs the pipeline for a single job, identified by its UUID
// (used by the dashboard's per-row requeue button). Returns the job's file path,
// or an error if no job has that id.
func (db *DB) RequeueByID(ctx context.Context, id string) (string, error) {
	paths, err := db.requeue(ctx, requeueByID, id)
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("no job with id %s", id)
	}
	return paths[0], nil
}

// RequeueByDir re-runs the full pipeline for every track in one book directory
// (exact dirname match). Returns the file paths that were reset.
func (db *DB) RequeueByDir(ctx context.Context, dir string) ([]string, error) {
	return db.requeue(ctx, requeueByDir, dir)
}

// requeueSelector is the one selector-specific statement of a requeue: reset
// the selected jobs to pending, RETURNING (id, file_path). Every later step of
// the transaction is keyed on the returned job ids, so the four entry points
// (by path, failed, by id, by dir) cannot disagree about which transcripts they
// archive and delete. The statements are package constants — nothing is
// concatenated at runtime, so the only dynamic input is the bound $1 parameter
// (when present).
type requeueSelector struct {
	resetJobs string
}

var (
	// requeueByPath selects jobs by a case-insensitive file_path match ($1).
	requeueByPath = requeueSelector{
		resetJobs: `UPDATE transcription_jobs
			SET    status = 'pending', attempts = 0, error = NULL,
			       claimed_by = NULL, claimed_at = NULL, updated_at = now()
			WHERE  file_path ILIKE $1
			RETURNING id, file_path`,
	}
	// requeueFailed selects every job in the 'failed' state (no parameters).
	requeueFailed = requeueSelector{
		resetJobs: `UPDATE transcription_jobs
			SET    status = 'pending', attempts = 0, error = NULL,
			       claimed_by = NULL, claimed_at = NULL, updated_at = now()
			WHERE  status = 'failed'
			RETURNING id, file_path`,
	}
	// requeueByID selects a single job by its UUID ($1, cast for safety).
	requeueByID = requeueSelector{
		resetJobs: `UPDATE transcription_jobs
			SET    status = 'pending', attempts = 0, error = NULL,
			       claimed_by = NULL, claimed_at = NULL, updated_at = now()
			WHERE  id = $1::uuid
			RETURNING id, file_path`,
	}
	// requeueByDir selects every track job in one book directory: an exact match
	// on dirname(file_path) ($1). Used by the per-book "requeue book" action.
	requeueByDir = requeueSelector{
		resetJobs: `UPDATE transcription_jobs
			SET    status = 'pending', attempts = 0, error = NULL,
			       claimed_by = NULL, claimed_at = NULL, updated_at = now()
			WHERE  regexp_replace(file_path, '/[^/]+$', '') = $1
			RETURNING id, file_path`,
	}
)

// requeueLockTranscriptsSQL locks the requeued jobs' transcript rows before
// their findings are archived. FOR UPDATE conflicts with the FOR KEY SHARE lock
// the foreign-key check takes on every finding INSERT (a judge run, a human
// direct edit): an insert already in flight commits first and is then seen by
// the supersede below, and a later one blocks until the requeue commits and
// then fails with a foreign-key violation. Without it, a finding committed
// between the supersede and the delete would survive as a live-looking
// 'proposed'/'accepted' row with a NULL transcript_id — which the
// transcript_findings_null_transcript_superseded CHECK now refuses, aborting
// the requeue. $1 is the requeued job-id array.
const requeueLockTranscriptsSQL = `SELECT 1 FROM transcripts WHERE job_id = ANY($1) FOR UPDATE`

// requeueArchiveTranscriptsSQL copies the requeued jobs' transcripts into
// transcript_archive before they are deleted (CONTRACT §1.4): every transcripts
// column — metadata, raw_text, segments, the asr recipe and provenance — plus
// the job's whole run_metrics row as jsonb (NULL when it has none), so the ASR
// pass a requeue replaces is kept. It runs after the FOR UPDATE lock, so the
// copy is of exactly the rows the delete removes. archived_by is the
// transaction's earmark.actor, which requeueTx always sets. $1 is the
// requeued job-id array.
const requeueArchiveTranscriptsSQL = `INSERT INTO transcript_archive
	       (transcript_id, job_id, file_path, checksum, language, duration_seconds,
	        speaker_count, segments, raw_text, model_name, recipe_id, embedded_asin,
	        asr_model_sha256, asr_runner_version, asr_params, lexicon_id, run_metrics, created_at,
	        archived_reason, archived_by)
	SELECT t.id, t.job_id, t.file_path, t.checksum, t.language, t.duration_seconds,
	       t.speaker_count, t.segments, t.raw_text, t.model_name, t.recipe_id, t.embedded_asin,
	       t.asr_model_sha256, t.asr_runner_version, t.asr_params, t.lexicon_id,
	       CASE WHEN m.job_id IS NULL THEN NULL ELSE to_jsonb(m) END, t.created_at,
	       'requeue', NULLIF(current_setting('earmark.actor', true), '')
	FROM   transcripts t
	LEFT JOIN run_metrics m ON m.job_id = t.job_id
	WHERE  t.job_id = ANY($1)
	ORDER BY t.id`

// requeueReason is the finding_events reason of a requeue's supersede
// transitions.
const requeueReason = "requeue"

// requeueDefaultActor attributes a requeue whose caller attached no actor
// (WithActor): the archive's archived_by and the transitions' actor are never
// NULL.
const requeueDefaultActor = "system"

// requeueSupersedeFindingsSQL archives the findings of the transcripts a
// requeue is about to delete (CONTRACT §1.4, §2.17): they move to
// 'superseded' and are stamped superseded_at. Human decisions (accepted,
// applied, rejected, reverted, and origin='human' corrections) are archived the
// same way — never deleted. It must run BEFORE the delete: the foreign key's ON
// DELETE SET NULL clears transcript_id, after which the findings can no longer
// be found by transcript. $1 is the requeued job-id array; $2 the states that
// may move to superseded, derived from patch.CanTransition — unanchorable
// included: a parked finding describes the replaced text as much as any other.
// Its unanchorable_reason is cleared because the database requires it to be
// set exactly when patch_state = 'unanchorable'
// (transcript_findings_unanchorable_reason_iff_state, migration 4).
//
// The findings are locked first, in id order (lk), then updated: every writer
// that locks several findings takes them in id order (ClearFindings,
// SetPatchStateBulk, ApplyDecisions, ClearEmbeddingStale), so a requeue racing
// one of them over the same findings queues instead of deadlocking (40P01).
// lk locks EVERY finding of the requeued transcripts, whatever its state:
// ClearEmbeddingStale locks a rebuild's replayed ids FOR SHARE even when one
// is already superseded, so a lock set narrowed by state would let the two
// interleave out of id order. The state filter ($2) is on the UPDATE only. A requeue's full lock
// order is transcripts (requeueLockTranscriptsSQL) → findings in id order →
// chunks (the transcript delete's cascade).
const requeueSupersedeFindingsSQL = `WITH lk AS (
	    SELECT id FROM transcript_findings
	     WHERE transcript_id IN (SELECT id FROM transcripts WHERE job_id = ANY($1))
	     ORDER BY id
	       FOR UPDATE
	)
	UPDATE transcript_findings f
	   SET patch_state = 'superseded', superseded_at = now(), unanchorable_reason = NULL
	  FROM lk
	 WHERE f.id = lk.id
	   AND f.patch_state = ANY($2)`

// requeueDeleteTranscriptsSQL deletes the requeued jobs' transcripts. Chunks
// cascade; findings keep their row and get transcript_id = NULL (ON DELETE SET
// NULL). $1 is the requeued job-id array.
const requeueDeleteTranscriptsSQL = `DELETE FROM transcripts WHERE job_id = ANY($1)`

// requeueDeleteMetricsSQL drops the run_metrics rows for the requeued jobs in the
// same transaction. run_metrics references transcription_jobs (not transcripts),
// so deleting the transcript does NOT cascade to it — and requeue UPDATEs the job
// row rather than deleting it, so the ON DELETE CASCADE never fires either. Left
// untouched, the run_metrics row describes a now-deleted transcript (orphaned
// telemetry that mis-reports the new run) and keeps its eval_finished_at latch,
// so the new transcript would never be judged. $1 is the requeued job-id array.
const requeueDeleteMetricsSQL = `DELETE FROM run_metrics WHERE job_id = ANY($1)`

// txQuerier is the slice of pgx.Tx used by the requeue core. Both pgx.Tx and
// pgxmock's transaction handle satisfy it, so requeueTx is execution-testable
// against a mock pool (ExpectBegin/ExpectExec/ExpectQuery/ExpectCommit).
type txQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// requeue runs a requeue in one transaction: reset the selected jobs to pending,
// copy their transcripts into transcript_archive, archive their transcripts'
// findings as superseded (finding_events reason 'requeue'), delete the transcripts
// (chunks cascade), and clear the now-stale run_metrics rows. args are the bound
// parameters for the selector's $N placeholders (one for by-path/by-id/by-dir,
// none for failed).
func (db *DB) requeue(ctx context.Context, sel requeueSelector, args ...any) ([]string, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin requeue tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	ids, paths, err := requeueTx(ctx, tx, sel, args...)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit requeue tx: %w", err)
	}

	// Audit events for the operator requeue (CONTRACT §1.7). Emitted AFTER commit
	// (the requeue is the source of truth; an event-write failure must not roll it
	// back) and best-effort. The job moves back to 'pending', so this is a requeue.
	for i, id := range ids {
		var fp string
		if i < len(paths) {
			fp = paths[i]
		}
		db.emitEvent(ctx, PipelineEvent{
			JobID: id, FilePath: fp, Stage: StageRequeue, Event: EventRetry,
			RunnerHost: HostGoMonitor, Reason: "operator requeue (re-transcribe)",
		})
	}
	return paths, nil
}

// requeueTx is the transaction-body core of requeue, split out so the
// reset-jobs → lock-transcripts → event-context → archive-transcripts →
// supersede-findings → delete-transcripts → clear-metrics sequence is testable against a pgxmock transaction. It does NOT begin/commit — the
// caller owns the tx lifecycle. Returns the reset jobs' ids and file paths
// (parallel slices).
//
// Resetting first is safe: nothing outside the transaction sees the job as
// pending until it commits, by which time its transcript is gone too.
func requeueTx(ctx context.Context, tx txQuerier, sel requeueSelector, args ...any) (ids, paths []string, err error) {
	rows, err := tx.Query(ctx, sel.resetJobs, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("reset jobs: %w", err)
	}
	ids, paths, err = scanIDPaths(rows)
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}

	if _, err := tx.Exec(ctx, requeueLockTranscriptsSQL, ids); err != nil {
		return nil, nil, fmt.Errorf("lock transcripts: %w", err)
	}
	// Set once, before anything is written: the archive reads earmark.actor
	// for archived_by, and the supersede's transitions read both.
	if err := SetEventContext(ctx, tx, EventContext{
		Actor: actorFrom(ctx, requeueDefaultActor), Reason: requeueReason,
	}); err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, requeueArchiveTranscriptsSQL, ids); err != nil {
		return nil, nil, fmt.Errorf("archive transcripts: %w", err)
	}
	if _, err := tx.Exec(ctx, requeueSupersedeFindingsSQL, ids, supersedeFromStates); err != nil {
		return nil, nil, fmt.Errorf("supersede findings: %w", err)
	}
	if _, err := tx.Exec(ctx, requeueDeleteTranscriptsSQL, ids); err != nil {
		return nil, nil, fmt.Errorf("delete transcripts: %w", err)
	}
	// Clear the orphaned run_metrics for the requeued jobs so the next run's
	// telemetry starts clean and its eval latch is clear.
	if _, err := tx.Exec(ctx, requeueDeleteMetricsSQL, ids); err != nil {
		return nil, nil, fmt.Errorf("delete run_metrics: %w", err)
	}
	return ids, paths, nil
}

// ReembedJobs deletes the embedded chunks for transcripts whose file_path
// contains substr, so the worker re-embeds them on its next poll (the transcript
// and job are left untouched — no re-transcription). Use this after changing the
// embedding model or chunk size. Returns the transcript file paths affected.
func (db *DB) ReembedJobs(ctx context.Context, substr string) ([]string, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin reembed tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `SELECT id, file_path FROM transcripts WHERE file_path ILIKE $1`, likePattern(substr))
	if err != nil {
		return nil, fmt.Errorf("find transcripts: %w", err)
	}
	var ids, paths []string
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan transcript: %w", err)
		}
		ids = append(ids, id)
		paths = append(paths, path)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return nil, fmt.Errorf("rows error (transcripts): %w", rerr)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	if _, err := tx.Exec(ctx, `DELETE FROM transcript_chunks WHERE transcript_id = ANY($1)`, ids); err != nil {
		return nil, fmt.Errorf("delete chunks: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit reembed tx: %w", err)
	}
	return paths, nil
}

// scanIDPaths scans the (id, file_path) pairs RETURNING'd by a requeue reset, so
// the caller has both the job ids (for the run_metrics cleanup) and the paths
// (for the operator-facing report).
func scanIDPaths(rows pgx.Rows) (ids, paths []string, err error) {
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			return nil, nil, fmt.Errorf("scan id/path: %w", err)
		}
		ids = append(ids, id)
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("rows error (id/paths): %w", err)
	}
	return ids, paths, nil
}

// resetSQL drops every object the migrations create, plus goose's version
// table, so the re-migration that follows rebuilds the schema from version 1
// exactly as on an empty database. Dropping only some tables (as the pre-goose
// Reset did) no longer works: goose would see the recorded version and recreate
// nothing. Every table a new migration adds MUST be listed here —
// TestResetRebuildsFreshSchema (integration) fails if one survives.
var resetSQL = `
	DROP VIEW     IF EXISTS stale_work;
	DROP VIEW     IF EXISTS decide_scorecard;
	DROP VIEW     IF EXISTS recipe_scorecard;
	DROP VIEW     IF EXISTS finding_label_current;
	DROP TABLE    IF EXISTS bench_runs          CASCADE;
	DROP TABLE    IF EXISTS bench_queries       CASCADE;
	DROP TABLE    IF EXISTS book_lexicons       CASCADE;
	DROP TABLE    IF EXISTS runner_reports      CASCADE;
	DROP TABLE    IF EXISTS finding_asr_votes   CASCADE;
	DROP TABLE    IF EXISTS pilot_texts         CASCADE;
	DROP TABLE    IF EXISTS pilot_transcripts   CASCADE;
	DROP TABLE    IF EXISTS finding_labels      CASCADE;
	DROP TABLE    IF EXISTS model_setting_events CASCADE;
	DROP TABLE    IF EXISTS model_settings      CASCADE;
	DROP TABLE    IF EXISTS step_runs           CASCADE;
	DROP TABLE    IF EXISTS judge_passes        CASCADE;
	DROP TABLE    IF EXISTS transcript_archive  CASCADE;
	DROP TABLE    IF EXISTS recipe_builds       CASCADE;
	DROP TABLE    IF EXISTS chunk_scan          CASCADE;
	DROP TABLE    IF EXISTS finding_events      CASCADE;
	DROP TABLE    IF EXISTS fn_calls            CASCADE;
	DROP TABLE    IF EXISTS current_recipes     CASCADE;
	DROP TABLE    IF EXISTS transcript_findings CASCADE;
	DROP TABLE    IF EXISTS transcript_chunks   CASCADE;
	DROP TABLE    IF EXISTS transcripts         CASCADE;
	DROP TABLE    IF EXISTS run_metrics         CASCADE;
	DROP TABLE    IF EXISTS pipeline_events     CASCADE;
	DROP TABLE    IF EXISTS transcription_jobs  CASCADE;
	DROP TABLE    IF EXISTS book_metadata       CASCADE;
	DROP TABLE    IF EXISTS runner_control      CASCADE;
	DROP TABLE    IF EXISTS recipes             CASCADE;
	DROP FUNCTION IF EXISTS transcription_jobs_set_updated_at()   CASCADE;
	DROP FUNCTION IF EXISTS transcription_jobs_set_completed_at() CASCADE;
	DROP FUNCTION IF EXISTS finding_events_record_transition()    CASCADE;
	DROP FUNCTION IF EXISTS finding_events_append_only()          CASCADE;
	DROP FUNCTION IF EXISTS finding_events_record_reanchor()      CASCADE;
	DROP FUNCTION IF EXISTS transcript_findings_keep_origin()     CASCADE;
	DROP FUNCTION IF EXISTS model_setting_events_append_only()    CASCADE;
	DROP FUNCTION IF EXISTS finding_labels_append_only()          CASCADE;
	DROP FUNCTION IF EXISTS book_lexicons_append_only()           CASCADE;
	DROP FUNCTION IF EXISTS finding_correction_key(TEXT, TEXT, TEXT) CASCADE;
	DROP FUNCTION IF EXISTS search_fold(TEXT)                     CASCADE;
	DROP TABLE    IF EXISTS goose_db_version;
`

// Reset drops all tables and re-initialises the schema (DEBUG_DB_RESET only).
// A second confirmation env var DEBUG_DB_RESET_CONFIRM=yes-delete-everything
// is required to prevent accidental data destruction.
func (db *DB) Reset(ctx context.Context) error {
	confirm := os.Getenv("DEBUG_DB_RESET_CONFIRM")
	if confirm != "yes-delete-everything" {
		db.log.Error("Reset() refused: set DEBUG_DB_RESET_CONFIRM=yes-delete-everything to confirm")
		return fmt.Errorf("reset refused: DEBUG_DB_RESET_CONFIRM not set to 'yes-delete-everything'")
	}
	return resetSchema(ctx, db.pool, db.cfg.DatabaseURL, db.log)
}

// resetSchema is Reset after its confirmation guard: drop everything, then
// migrate from scratch.
func resetSchema(ctx context.Context, ex execer, databaseURL string, logger log.Logger) error {
	logger.Warn("performing complete database reset")
	if _, err := ex.Exec(ctx, resetSQL); err != nil {
		return fmt.Errorf("drop schema: %w", err)
	}
	return migrate(ctx, databaseURL, logger)
}
