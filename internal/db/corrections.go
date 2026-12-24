package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jedwards1230/earmark/internal/patch"
)

// Correction overlay (CONTRACT §2.17).
//
// transcript_chunks is a DERIVED PROJECTION, not storage: the worker
// regenerates it from the immutable transcript source on every embed and
// upserts over the existing rows. A correction written into
// transcript_chunks.text is therefore destroyed by the next re-embed — which is
// why corrections live in transcript_findings and are REPLAYED onto the
// regenerated text:
//
//	regenerate from source → replay accepted corrections → embed
//
// This file is that overlay's read/write path. It writes transcript_findings
// (state + audit) and transcript_chunks.embedding_stale (invalidation). It
// NEVER writes transcripts.segments or transcripts.raw_text — those are
// immutable provenance, the record of what the recognizer actually produced.

var (
	// ErrIllegalTransition means the requested patch_state move is not in the
	// state machine (patch.CanTransition). The DB layer refuses rather than
	// letting a UI bug write a state a human never approved — notably
	// proposed → applied, which would skip the human gate entirely.
	ErrIllegalTransition = errors.New("illegal patch state transition")

	// ErrPatchStateConflict means the row was not in the expected `from` state
	// when the guarded UPDATE ran: someone else decided it first. The caller
	// must re-read rather than retry blindly.
	ErrPatchStateConflict = errors.New("patch is no longer in the expected state")
)

// txBeginner / execer are the narrow slices of the pool API this file needs.
// Both *pgxpool.Pool and pgxmock.PgxPoolIface satisfy them, which makes the
// correction writers execution-testable without a live Postgres.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// CorrectionRow is one accepted correction as stored in transcript_findings.
// It is the persisted form of a patch.Patch; BuildOverlay converts a set of
// them into the replayable overlay.
type CorrectionRow struct {
	ID                  string
	ChunkIndex          *int
	OriginalText        string
	SuggestedCorrection *string
	AnchorOffset        *int
	AnchorOccurrence    *int
	ChunkTextSHA256     *string
	// IssueType decides how replay recases an all-lowercase correction
	// (patch.Recase); the column is NOT NULL.
	IssueType string
}

// AppliedFinding is one correction that landed during a replay.
//
// Before/After are SPAN-level, not whole-chunk (see MarkFindingsApplied).
type AppliedFinding struct {
	ID     string
	Before string
	After  string
}

// overlayStates are the patch states whose corrections belong in the projection:
// `accepted` (approved, not yet reflected in a rebuild) and `applied` (approved
// and already reflected). Both must replay on every rebuild — the projection is
// regenerated from scratch each time, so "already applied" does not mean
// "already present in the new text".
var overlayStates = []string{patch.StateAccepted, patch.StateApplied}

// appliedFromStates are the states MarkFindingsApplied may promote from:
// whatever the state machine says can reach `applied` (i.e. `accepted`, the
// human gate), plus `applied` itself so a repeat rebuild refreshes the audit
// row instead of silently failing its guard.
var appliedFromStates = append(patch.StatesAllowing(patch.StateApplied), patch.StateApplied)

// staleFromStates are the states MarkFindingsStale may retire from, DERIVED
// from patch.CanTransition rather than restated in SQL — a second copy of the
// state machine would eventually disagree with the first. Notably it excludes
// `stale` (terminal) and `rejected`/`reverted` (a human's decision is not
// invalidated by a chunk rebuild).
var staleFromStates = patch.StatesAllowing(patch.StateStale)

// supersedeFromStates are the states an operator requeue archives from (see
// requeueSupersedeFindingsSQL): every state but superseded itself, DERIVED from
// patch.CanTransition like staleFromStates.
var supersedeFromStates = patch.StatesAllowing(patch.StateSuperseded)

// correctionOverlaySQL selects a transcript's replayable corrections.
//
// Read-only. Ordered by (chunk_index, anchor_offset NULLS LAST, id) so the
// overlay is deterministic before replay even sorts it — the same rows always
// arrive in the same order, which keeps a rebuild reproducible end-to-end.
var correctionOverlaySQL = `
	SELECT id, chunk_index, original_text, suggested_correction,
	       anchor_offset, anchor_occurrence, chunk_text_sha256, issue_type
	FROM transcript_findings
	WHERE transcript_id = $1
	  AND patch_state = ANY($2)
	ORDER BY chunk_index, anchor_offset NULLS LAST, id
`

// overlayWatermarkSQL captures the server-side read time of an overlay load.
//
// It is taken INSIDE the same transaction as the overlay SELECT, so it is that
// read's snapshot timestamp (now() is transaction_timestamp — constant for the
// whole transaction). ClearEmbeddingStale later refuses to clear any chunk
// carrying a decision newer than this, which is what stops a rebuild from
// swallowing a human accept that landed mid-rebuild.
//
// The server's clock is used, never the Go process's: the worker and the
// reviewer's decision may be written by different pods.
var overlayWatermarkSQL = `SELECT now()`

// GetCorrectionOverlay returns the accepted/applied corrections for one
// transcript, in deterministic order, plus the watermark that read was taken
// at. Read-only.
//
// The watermark is returned even when there are ZERO corrections. That case is
// not "nothing to do": a revert removes the last correction from a chunk and
// leaves it flagged embedding_stale, so the rebuild still has to run and still
// has to clear the flag safely.
func (db *DB) GetCorrectionOverlay(ctx context.Context, transcriptID string) ([]CorrectionRow, time.Time, error) {
	return db.getCorrectionOverlay(ctx, db.pool, transcriptID)
}

// ReadCorrectionOverlay is GetCorrectionOverlay over a caller's connection
// (a *pgx.Conn, a pool) instead of a *DB: the same statement, states and scan.
// It exists for tools that read a database they must not open with New, which
// migrates it — the quality bench (bench/quality) reads production this way,
// on a read-only connection, so its "final" text replays exactly the findings
// the worker would.
func ReadCorrectionOverlay(ctx context.Context, b txBeginner, transcriptID string) ([]CorrectionRow, time.Time, error) {
	return (*DB)(nil).getCorrectionOverlay(ctx, b, transcriptID)
}

// getCorrectionOverlay is the pool-parameterized core of GetCorrectionOverlay
// so the query + scan path is testable against a mock pool. It reads nothing
// from db (ReadCorrectionOverlay calls it on a nil *DB).
//
// It runs in a transaction purely to make the watermark and the rows come from
// one snapshot; it writes nothing and is rolled back rather than committed.
func (db *DB) getCorrectionOverlay(ctx context.Context, b txBeginner, transcriptID string) ([]CorrectionRow, time.Time, error) {
	var readAt time.Time

	tx, err := b.Begin(ctx)
	if err != nil {
		return nil, readAt, fmt.Errorf("begin correction overlay tx: %w", err)
	}
	// Read-only: always rolled back, never committed.
	defer func() { _ = tx.Rollback(ctx) }()

	if err := tx.QueryRow(ctx, overlayWatermarkSQL).Scan(&readAt); err != nil {
		return nil, readAt, fmt.Errorf("read correction overlay watermark: %w", err)
	}

	rows, err := tx.Query(ctx, correctionOverlaySQL, transcriptID, overlayStates)
	if err != nil {
		return nil, readAt, fmt.Errorf("correction overlay query for transcript %s: %w", transcriptID, err)
	}
	defer rows.Close()

	var out []CorrectionRow
	for rows.Next() {
		var c CorrectionRow
		if err := rows.Scan(&c.ID, &c.ChunkIndex, &c.OriginalText, &c.SuggestedCorrection,
			&c.AnchorOffset, &c.AnchorOccurrence, &c.ChunkTextSHA256, &c.IssueType); err != nil {
			return nil, readAt, fmt.Errorf("scan correction row: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, readAt, fmt.Errorf("rows error (correction overlay): %w", err)
	}
	return out, readAt, nil
}

// clearEmbeddingStaleSQL clears the rebuild flag for a transcript's chunks —
// but ONLY for chunks whose decisions are all older than the rebuild's overlay
// read.
//
// This is the lost-update guard. The unsafe version is an unconditional clear
// inside InsertChunks: a human accept committing between the overlay read and
// the insert sets embedding_stale = true, the clear wipes it, and that accept
// is never replayed and never re-flagged — silently dropped, forever.
//
// Three conditions block the clear, and all are needed:
//
//   - decided_at > $2 — a decision recorded after the watermark. Catches an
//     accept or a revert that raced this rebuild.
//
//   - patch_state = $3 ('accepted') — a correction still waiting to be
//     replayed, whatever its timestamp. This also makes a failed (best-effort)
//     MarkFindingsApplied self-healing: the finding stays `accepted`, the flag
//     stays set, and the next rebuild pass retries.
//
//   - f.id = ANY($4) AND patch_state <> ALL($5) — a correction this rebuild
//     REPLAYED into the text ($4, the ids it applied) that has since left the
//     overlay states ($5: accepted/applied) — cleared, reverted, rejected,
//     superseded by a requeue. Its chunk still carries the withdrawn text, so
//     it must stay flagged. Timestamps cannot express this exactly: a clear
//     whose statement time is before the watermark can commit after the
//     overlay read, and a clear stamps no decided_at. Comparing the replayed
//     set against the current states can.
//
// The replayed findings are locked FOR SHARE (in id order) before the UPDATE,
// in its own transaction, which waits at most 5 s for any lock
// (setLocalLockTimeoutSQL; the worker's context has no deadline). On a
// timeout the transaction aborts, the chunk stays flagged and the worker logs
// it and moves on — the next rebuild clears it: a clear, revert or review holding one of them is
// waited for, and the UPDATE — a new statement under READ COMMITTED — then
// sees its committed state; one that comes later waits for this transaction
// and re-flags the chunk itself. Findings are locked before chunks, like every
// other writer, and the flagged chunks are then locked in chunk-id order
// (lockStaleChunksSQL) before the UPDATE — the order the decide write takes
// them FOR SHARE in — so the two queue instead of deadlocking (40P01).
//
// A blocked chunk is simply rebuilt again next cycle, so the failure mode is
// one redundant re-embed rather than a lost correction.
var clearEmbeddingStaleSQL = `
	UPDATE transcript_chunks c
	SET embedding_stale = false
	WHERE c.transcript_id = $1
	  AND c.embedding_stale
	  AND NOT EXISTS (
	      SELECT 1 FROM transcript_findings f
	      WHERE f.transcript_id = c.transcript_id
	        AND f.chunk_index = c.chunk_index
	        AND (f.decided_at > $2 OR f.patch_state = $3
	             OR (f.id = ANY($4::uuid[]) AND f.patch_state <> ALL($5)))
	  )
`

// lockReplayedFindingsSQL locks the findings a rebuild replayed, in id order,
// before ClearEmbeddingStale's guarded UPDATE (see clearEmbeddingStaleSQL).
var lockReplayedFindingsSQL = `
	SELECT id FROM transcript_findings
	 WHERE id = ANY($1::uuid[])
	 ORDER BY id
	   FOR SHARE
`

// lockStaleChunksSQL locks a transcript's flagged chunks in id order — the
// order applyDecisionsChunksSQL takes them FOR SHARE in — before
// ClearEmbeddingStale's UPDATE, whose own scan would lock them in whatever
// order the plan reads them (chunk ids are random UUIDs, unrelated to
// chunk_index) and so could deadlock against a decide write over the same
// chunks (jedwards1230/earmark#260). FOR NO KEY UPDATE is the lock the UPDATE
// of a non-key column takes anyway. Taken after the findings, like every
// writer's chunk locks.
var lockStaleChunksSQL = `
	SELECT id FROM transcript_chunks
	 WHERE transcript_id = $1 AND embedding_stale
	 ORDER BY id
	   FOR NO KEY UPDATE
`

// ClearEmbeddingStale clears the rebuild flag for the chunks of one transcript
// that the rebuild is known to have brought up to date. Call it only AFTER the
// rebuilt chunks have been successfully inserted — the flag is the only record
// that a rebuild is owed. replayed is the ids of the corrections the rebuild
// actually applied to the text it embedded (not the ones it quarantined); a
// chunk whose replayed correction has left the overlay since stays flagged.
func (db *DB) ClearEmbeddingStale(ctx context.Context, transcriptID string, watermark time.Time, replayed []string) error {
	return db.clearEmbeddingStale(ctx, db.pool, transcriptID, watermark, replayed)
}

func (db *DB) clearEmbeddingStale(ctx context.Context, b txBeginner, transcriptID string, watermark time.Time, replayed []string) error {
	if replayed == nil {
		replayed = []string{}
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin clear embedding_stale tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, setLocalLockTimeoutSQL); err != nil {
		return fmt.Errorf("clear embedding_stale: set lock_timeout: %w", err)
	}
	if len(replayed) > 0 {
		if _, err := tx.Exec(ctx, lockReplayedFindingsSQL, replayed); err != nil {
			return fmt.Errorf("lock replayed findings for transcript %s: %w", transcriptID, err)
		}
	}
	if _, err := tx.Exec(ctx, lockStaleChunksSQL, transcriptID); err != nil {
		return fmt.Errorf("lock stale chunks for transcript %s: %w", transcriptID, err)
	}
	if _, err := tx.Exec(ctx, clearEmbeddingStaleSQL,
		transcriptID, watermark, patch.StateAccepted, replayed, overlayStates); err != nil {
		return fmt.Errorf("clear embedding_stale for transcript %s: %w", transcriptID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit clear embedding_stale for transcript %s: %w", transcriptID, err)
	}
	return nil
}

// BuildOverlay converts persisted correction rows into the replayable overlay,
// keyed by chunk index. Pure.
//
// It also returns the IDs of rows that CANNOT be placed at all — a finding with
// a NULL chunk_index has no chunk to replay onto. Those are returned rather than
// dropped so the caller can retire them explicitly; a silently discarded
// correction would sit in `accepted` forever while never appearing in the text.
//
// A NULL/empty suggested_correction is deliberately NOT filtered here: it is
// carried into the overlay so Replay quarantines it with an explicit
// empty_correction reason instead of it vanishing.
func BuildOverlay(rows []CorrectionRow) (patch.Overlay, []string) {
	if len(rows) == 0 {
		return nil, nil
	}
	overlay := make(patch.Overlay)
	var unplaceable []string
	for _, r := range rows {
		if r.ChunkIndex == nil {
			unplaceable = append(unplaceable, r.ID)
			continue
		}
		p := patch.Patch{
			ID: r.ID,
			Anchor: patch.Anchor{
				OriginalText: r.OriginalText,
				Offset:       intOrUnknown(r.AnchorOffset),
				Occurrence:   intOrUnknown(r.AnchorOccurrence),
			},
			Correction: strOrEmpty(r.SuggestedCorrection),
			ChunkHash:  strOrEmpty(r.ChunkTextSHA256),
			IssueType:  r.IssueType,
		}
		overlay[*r.ChunkIndex] = append(overlay[*r.ChunkIndex], p)
	}
	return overlay, unplaceable
}

// intOrUnknown maps a NULL anchor column to patch's "unknown" sentinel (-1),
// which is what makes Locate fall back down its resolution ladder instead of
// trusting a zero it was never given.
func intOrUnknown(v *int) int {
	if v == nil {
		return -1
	}
	return *v
}

func strOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// markFindingsAppliedSQL records that one correction landed in the projection.
//
// The guard (`patch_state = ANY($4)`) is what keeps the human gate honest: a
// `proposed` finding can never reach `applied` through this path, only an
// `accepted` one (or an `applied` one being refreshed by a later rebuild).
var markFindingsAppliedSQL = `
	UPDATE transcript_findings
	SET patch_state         = 'applied',
	    applied_at          = now(),
	    applied_before_text = $2,
	    applied_after_text  = $3
	WHERE id = $1 AND patch_state = ANY($4)
`

// MarkFindingsApplied records the corrections that landed during a rebuild.
//
// SEMANTIC NARROWING (CONTRACT §2.17): applied_before_text / applied_after_text
// now hold the SPAN-level before/after, not the whole chunk. Whole-chunk
// before/after became ill-defined once a chunk can carry several corrections —
// there is no single "before" that attributes a difference to one finding. The
// columns are an audit trail, not a revert mechanism: revert is now "flip
// patch_state and rebuild the projection", so nothing needs the old whole-text
// swap.
//
// Idempotent by construction: every rebuild replays the whole overlay, so a
// still-correct patch is re-marked `applied` with identical span text.
func (db *DB) MarkFindingsApplied(ctx context.Context, recs []AppliedFinding) error {
	return db.markFindingsApplied(ctx, db.pool, recs)
}

func (db *DB) markFindingsApplied(ctx context.Context, b txBeginner, recs []AppliedFinding) error {
	if len(recs) == 0 {
		return nil
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin applied-findings tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, r := range recs {
		if _, err := tx.Exec(ctx, markFindingsAppliedSQL,
			r.ID, r.Before, r.After, appliedFromStates); err != nil {
			return fmt.Errorf("mark finding %s applied: %w", r.ID, err)
		}
	}
	return tx.Commit(ctx)
}

// markFindingsStaleSQL retires corrections that can no longer be replayed.
//
// Stale findings STAY VISIBLE — this is an UPDATE, never a DELETE. The row is
// the audit trail of a divergence the judge spotted; losing it would hide that
// a correction silently stopped being applied.
var markFindingsStaleSQL = `
	UPDATE transcript_findings
	SET patch_state  = 'stale',
	    stale_reason = $2
	WHERE id = ANY($1) AND patch_state = ANY($3)
`

// MarkFindingsStale retires findings whose corrections could not be replayed,
// recording why (one of the patch.StaleReason* constants). Findings already in
// a state that may not transition to `stale` (including `stale` itself, which is
// terminal) are left untouched by the guard.
func (db *DB) MarkFindingsStale(ctx context.Context, ids []string, reason string) error {
	return db.markFindingsStale(ctx, db.pool, ids, reason)
}

func (db *DB) markFindingsStale(ctx context.Context, e execer, ids []string, reason string) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := e.Exec(ctx, markFindingsStaleSQL, ids, reason, staleFromStates); err != nil {
		return fmt.Errorf("mark %d finding(s) stale (%s): %w", len(ids), reason, err)
	}
	return nil
}

// setPatchStateSQL / setPatchStateDecidedSQL are the guarded state transition.
//
// `WHERE id = $1 AND patch_state = $2` is a compare-and-swap: if another
// reviewer decided the finding first, the UPDATE matches zero rows and the
// caller gets ErrPatchStateConflict instead of clobbering that decision.
//
// The decided_* variant is used for the HUMAN decisions (accept, reject,
// revert) — the machine-driven transitions (applied/stale, written by the embed
// worker) must not overwrite the record of who approved the patch.
//
// Revert stamps decided_at too, and that is load-bearing rather than
// cosmetic: decided_at is what ClearEmbeddingStale's watermark compares
// against, so a revert that did not stamp it would be invisible to the
// lost-update guard and could be swallowed by a concurrent rebuild.
var (
	setPatchStateSQL = `
		UPDATE transcript_findings
		SET patch_state = $3
		WHERE id = $1 AND patch_state = $2
	`
	setPatchStateDecidedSQL = `
		UPDATE transcript_findings
		SET patch_state = $3,
		    decided_at  = now(),
		    decided_by  = NULLIF($4, '')
		WHERE id = $1 AND patch_state = $2
	`
)

// markChunkStaleForFindingSQL flags the ONE chunk a finding belongs to as
// needing a re-embed.
//
// Invalidation is exactly one chunk, and that is a property of the schema
// rather than luck: chunks store their text denormalized and carry no absolute
// offsets into the transcript, so a correction in one chunk never shifts
// another's anchors.
//
// The chunk is addressed by (transcript_id, chunk_index) — the address the
// replay rewrites — and by chunk_id only for a finding with no chunk_index
// (findingChunkAddressDoc in db.go). Addressing by chunk_id first flagged
// nothing for a finding whose chunk_id never named a real row (most live
// judge findings), so an accept of one was never replayed. It writes ONLY
// transcript_chunks.embedding_stale — never the chunk text, and never
// transcripts.
var markChunkStaleForFindingSQL = `
	UPDATE transcript_chunks c
	SET embedding_stale = true
	FROM transcript_findings f
	WHERE f.id = $1
	  AND ((f.chunk_index IS NOT NULL
	        AND c.transcript_id = f.transcript_id
	        AND c.chunk_index = f.chunk_index)
	       OR (f.chunk_index IS NULL AND c.id = f.chunk_id))
`

// isHumanDecision reports whether a target state is reached by a decider (a
// reviewer here; a decide recipe through SetPatchStateBulk) rather than by the
// embed worker. Only these stamp decided_at/decided_by — and only these are
// visible to ClearEmbeddingStale's watermark.
func isHumanDecision(to string) bool {
	switch to {
	case patch.StateAccepted, patch.StateRejected, patch.StateReverted:
		return true
	default:
		return false
	}
}

// SetPatchState moves one finding through the patch state machine. This is the
// reviewer's gate (CONTRACT §2.17): the judge proposes, a decider disposes, and
// no text changes without an explicit recorded decision on a specific finding.
// A decide recipe uses SetPatchStateBulk instead; both are recorded in
// finding_events by the patch_state trigger.
//
// The transition is validated against patch.CanTransition BEFORE any SQL runs,
// so an illegal move (notably proposed → applied, which would skip the human
// accept) never reaches the database. decidedBy is recorded for every human
// decision (accept, reject, revert).
//
// Accepting or reverting also flags the affected chunk `embedding_stale`: the
// projection for that chunk no longer reflects the overlay, so it must be
// rebuilt and re-embedded. Both happen in ONE transaction — a decision that was
// recorded without its invalidation would leave the corpus permanently showing
// text that disagrees with its own findings.
func (db *DB) SetPatchState(ctx context.Context, id, from, to, decidedBy string) error {
	return db.setPatchState(ctx, db.pool, id, from, to, decidedBy)
}

func (db *DB) setPatchState(ctx context.Context, b txBeginner, id, from, to, decidedBy string) error {
	// Maintenance moves are legal in the state machine but never a decision:
	// proposed <-> unanchorable belongs to `earmark reanchor`, which knows
	// whether the span can be placed, and any -> superseded to a requeue, which
	// archives every finding of a transcript in the transaction that deletes it.
	if !patch.CanTransition(from, to) || patch.IsMachineTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s (finding %s)", ErrIllegalTransition, from, to, id)
	}

	tx, err := b.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin patch-state tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var tag pgconn.CommandTag
	if isHumanDecision(to) {
		tag, err = tx.Exec(ctx, setPatchStateDecidedSQL, id, from, to, decidedBy)
	} else {
		// A reconsider stamps no decision, so the version-history trigger
		// would attribute it to 'system'; name the reviewer instead.
		if decidedBy != "" {
			if err := SetEventContext(ctx, tx, EventContext{Actor: decidedBy}); err != nil {
				return err
			}
		}
		tag, err = tx.Exec(ctx, setPatchStateSQL, id, from, to)
	}
	if err != nil {
		return fmt.Errorf("set patch state %s -> %s (finding %s): %w", from, to, id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: finding %s is not in state %q", ErrPatchStateConflict, id, from)
	}

	// The projection for this chunk is now out of date: an accept adds a
	// correction to the overlay, a revert removes one.
	if to == patch.StateAccepted || to == patch.StateReverted {
		if _, err := tx.Exec(ctx, markChunkStaleForFindingSQL, id); err != nil {
			return fmt.Errorf("flag chunk stale for finding %s: %w", id, err)
		}
	}

	return tx.Commit(ctx)
}
