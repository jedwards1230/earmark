package db

// Lexicon coverage (CONTRACT §2.21 "Coverage"; transcripts.lexicon_id is
// migration 26, its index 27, the failure events 25): which books were
// transcribed without their current lexicon and need a redo, which have none,
// and which had their newest generation fail. Aggregates only: the transcript
// side reads (file_path, lexicon_id) from transcripts_lexicon_coverage_idx
// (index-only; one book's read is a range on the raw path), the lexicon side
// one (book_dir, id, created_at) per row through book_lexicons_book_dir_idx,
// the failure side the partial pipeline_events_lexicon_idx. No transcript
// text, no terms, no event detail beyond its book_dir.
//
// A redo is only worth asking for while some runner applies lexicons
// (runner_reports.applies_lexicons, migration 28): until then the same books
// are not_applied, outside the redo counts and the worklist.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Per-book lexicon states (LexiconBook.Status), worst first.
const (
	// LexiconFailed: the book's newest generation failed (a failure event
	// newer than its current lexicon, or no lexicon at all).
	LexiconFailed = "failed"
	// LexiconMissing: the book has transcripts and no stored lexicon.
	LexiconMissing = "no_lexicon"
	// LexiconRedo: the book has a current lexicon and at least one transcript
	// made without it (lexicon_id NULL or another lexicon's id), and a runner
	// that applies lexicons is reporting: a requeue would use it.
	LexiconRedo = "redo"
	// LexiconNotApplied: as LexiconRedo, but no runner applies lexicons, so a
	// requeue would transcribe without it again. Not work.
	LexiconNotApplied = "not_applied"
	// LexiconOK: every transcript carries the current lexicon (or there are
	// none yet).
	LexiconOK = "ok"
)

// ClassifyLexiconBook is the per-book state: failed › no_lexicon › redo (or
// not_applied) › ok. stale counts the transcripts not made with the current
// lexicon (0 when the book has none); applied says a runner that applies
// lexicons is reporting (LexiconRunnerWindow).
func ClassifyLexiconBook(transcripts, stale int64, hasLexicon, failed, applied bool) string {
	switch {
	case failed:
		return LexiconFailed
	case !hasLexicon && transcripts > 0:
		return LexiconMissing
	case hasLexicon && stale > 0 && applied:
		return LexiconRedo
	case hasLexicon && stale > 0:
		return LexiconNotApplied
	}
	return LexiconOK
}

// LexiconRunnerWindow is how recent a runner's appliesLexicons report must be
// to turn the redo signal on: long enough that a GPU host asleep for a few
// days still counts as configured, short enough that a retired one stops.
const LexiconRunnerWindow = 7 * 24 * time.Hour

// lexiconRunnerSQL is the redo gate: a runner applying lexicons reported
// within $1 seconds. runner_reports holds at most RunnerReportsKeep rows.
const lexiconRunnerSQL = `
	SELECT EXISTS (SELECT 1 FROM runner_reports
	                WHERE applies_lexicons AND reported_at > now() - $1::float8 * interval '1 second')`

// MaxLexiconCoverageBooks caps the books LexiconCoverage lists.
const MaxLexiconCoverageBooks = 500

// lexiconCoverageTimeout is each coverage read's server-side statement_timeout.
const lexiconCoverageTimeout = 10 * time.Second

// LexiconBook is one book's lexicon state.
type LexiconBook struct {
	BookDir string `json:"book_dir"`
	Status  string `json:"status"`
	// Transcripts is the book's transcript count; Stale the ones not made
	// with its current lexicon.
	Transcripts int64 `json:"transcripts"`
	Stale       int64 `json:"stale_transcripts"`
	// LexiconID / LexiconAt are the current lexicon's; nil without one.
	LexiconID *int64     `json:"lexicon_id"`
	LexiconAt *time.Time `json:"lexicon_at"`
	// FailedAt / FailureClass are the newest failed generation's (whether or
	// not a lexicon was stored after it); nil / "" without one.
	FailedAt     *time.Time `json:"failed_at"`
	FailureClass string     `json:"failure_class,omitempty"`
}

// LexiconCoverage is the library's lexicon state. Books is every book with a
// transcript, a stored lexicon or a recorded failure; the other counters are
// subsets of it and overlap (a failed book can also need a redo).
type LexiconCoverage struct {
	// RunnerApplies is the redo gate: a runner that applies lexicons reported
	// within LexiconRunnerWindow. While false, RedoBooks and RedoTranscripts
	// are 0 and the books they would count are NotAppliedBooks.
	RunnerApplies   bool  `json:"runner_applies_lexicons"`
	Books           int64 `json:"books"`
	WithLexicon     int64 `json:"with_lexicon"`
	NoLexicon       int64 `json:"no_lexicon"`
	RedoBooks       int64 `json:"redo_books"`
	RedoTranscripts int64 `json:"redo_transcripts"`
	NotAppliedBooks int64 `json:"not_applied_books"`
	FailedBooks     int64 `json:"failed_books"`
	// NeedingWork counts the books that need work (neither ok nor
	// not_applied): the length of the whole worklist, whatever limit cut List.
	NeedingWork int64 `json:"needing_work"`
	// List holds, worst first, the books that need work — or, for one book,
	// that book whatever its state — at most the requested limit.
	List []LexiconBook `json:"books_needing_work"`
}

// lexiconCoverageCTE classifies every book; $1 narrows it to one book_dir
// (” = all). One book's transcripts are first cut to the byte range of paths
// under "<book_dir>/" ('0' is the byte after '/'; COLLATE "C" so the range is
// byte order and transcripts_lexicon_coverage_idx serves it), then matched
// exactly on the derived directory, which drops sub-directories.
const lexiconCoverageCTE = `
	WITH cur AS (
	    SELECT DISTINCT ON (book_dir) book_dir, id, created_at
	      FROM book_lexicons
	     WHERE $1::text = '' OR book_dir = $1::text
	     ORDER BY book_dir, id DESC
	), fail AS (
	    SELECT DISTINCT ON (detail ->> 'book_dir') detail ->> 'book_dir' AS book_dir, created_at, reason
	      FROM pipeline_events
	     WHERE stage = 'lexicon' AND event = 'error' AND detail ->> 'book_dir' <> ''
	       AND ($1::text = '' OR detail ->> 'book_dir' = $1::text)
	     ORDER BY detail ->> 'book_dir', id DESC
	), tr AS (
	    SELECT t.book_dir, count(*) AS transcripts,
	           count(*) FILTER (WHERE c.id IS NOT NULL AND t.lexicon_id IS DISTINCT FROM c.id) AS stale
	      FROM (SELECT regexp_replace(file_path, '/[^/]+$', '') AS book_dir, lexicon_id
	              FROM transcripts
	             WHERE $1::text = ''
	                OR ((file_path COLLATE "C") >= ($1::text || '/') AND (file_path COLLATE "C") < ($1::text || '0'))) t
	      LEFT JOIN cur c USING (book_dir)
	     WHERE $1::text = '' OR t.book_dir = $1::text
	     GROUP BY t.book_dir
	), books AS (
	    SELECT b.book_dir, COALESCE(tr.transcripts, 0) AS transcripts, COALESCE(tr.stale, 0) AS stale,
	           c.id AS lexicon_id, c.created_at AS lexicon_at, f.created_at AS failed_at, f.reason AS failure,
	           (f.book_dir IS NOT NULL AND (c.id IS NULL OR f.created_at > c.created_at)) AS failed
	      FROM (SELECT book_dir FROM tr UNION SELECT book_dir FROM cur UNION SELECT book_dir FROM fail) b
	      LEFT JOIN tr USING (book_dir)
	      LEFT JOIN cur c USING (book_dir)
	      LEFT JOIN fail f USING (book_dir)
	)`

// lexiconNeedsWork is the SQL of a book that needs work (the
// ClassifyLexiconBook rule; $2 is the redo gate): the list's filter and the
// NeedingWork count. A not_applied book is not work.
const lexiconNeedsWork = `failed OR (lexicon_id IS NULL AND transcripts > 0) OR (stale > 0 AND $2::bool)`

// lexiconCoverageCountsSQL is the summary row; $2 is the redo gate.
const lexiconCoverageCountsSQL = lexiconCoverageCTE + `
	SELECT count(*),
	       count(*) FILTER (WHERE lexicon_id IS NOT NULL),
	       count(*) FILTER (WHERE lexicon_id IS NULL AND transcripts > 0),
	       count(*) FILTER (WHERE lexicon_id IS NOT NULL AND stale > 0 AND $2::bool),
	       COALESCE(sum(stale) FILTER (WHERE lexicon_id IS NOT NULL AND $2::bool), 0)::bigint,
	       count(*) FILTER (WHERE lexicon_id IS NOT NULL AND stale > 0 AND NOT $2::bool),
	       count(*) FILTER (WHERE failed),
	       count(*) FILTER (WHERE ` + lexiconNeedsWork + `)
	  FROM books`

// lexiconCoverageListSQL lists the books that need work (every book's row
// when $1 names one), worst first, at most $3; $2 is the redo gate.
const lexiconCoverageListSQL = lexiconCoverageCTE + `
	SELECT book_dir, transcripts, stale, lexicon_id, lexicon_at, failed_at, COALESCE(failure, ''), failed
	  FROM books
	 WHERE $1::text <> '' OR ` + lexiconNeedsWork + `
	 ORDER BY failed DESC, (lexicon_id IS NULL) DESC, stale DESC, book_dir
	 LIMIT $3`

// ErrInvalidBookDir: a LexiconCoverage bookDir that is not an absolute book
// directory (relative, or the root).
var ErrInvalidBookDir = errors.New("book_dir must be an absolute book directory")

// CleanBookDir is the book_dir LexiconCoverage reads: trimmed and
// path.Clean'ed, so "/b/Ok/" and "/b//Ok" name /b/Ok (the directory
// transcripts and book_lexicons store) rather than building a byte range that
// matches nothing. "" (the whole library) stays "". A relative path or "/" is
// ErrInvalidBookDir.
func CleanBookDir(bookDir string) (string, error) {
	bookDir = strings.TrimSpace(bookDir)
	if bookDir == "" {
		return "", nil
	}
	clean := path.Clean(bookDir)
	if !strings.HasPrefix(clean, "/") || clean == "/" {
		return "", fmt.Errorf("%w: %q", ErrInvalidBookDir, bookDir)
	}
	return clean, nil
}

// LexiconCoverage classifies the library's books (or the one book bookDir
// names) and lists, worst first, up to limit of those that need work (0: the
// counts only; over MaxLexiconCoverageBooks: that). The redo gate and both
// reads run in one read-only snapshot, so the list agrees with the counts.
// bookDir goes through CleanBookDir.
func (db *DB) LexiconCoverage(ctx context.Context, bookDir string, limit int) (LexiconCoverage, error) {
	bookDir, err := CleanBookDir(bookDir)
	if err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: %w", err)
	}
	limit = min(max(limit, 0), MaxLexiconCoverageBooks)
	tx, err := db.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only: nothing to commit
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", lexiconCoverageTimeout.Milliseconds())); err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: statement_timeout: %w", err)
	}
	var c LexiconCoverage
	if err := tx.QueryRow(ctx, lexiconRunnerSQL, LexiconRunnerWindow.Seconds()).Scan(&c.RunnerApplies); err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: runner gate: %w", err)
	}
	if err := tx.QueryRow(ctx, lexiconCoverageCountsSQL, bookDir, c.RunnerApplies).Scan(
		&c.Books, &c.WithLexicon, &c.NoLexicon, &c.RedoBooks, &c.RedoTranscripts, &c.NotAppliedBooks,
		&c.FailedBooks, &c.NeedingWork); err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: counts: %w", err)
	}
	c.List = []LexiconBook{}
	if limit == 0 {
		return c, nil
	}
	rows, err := tx.Query(ctx, lexiconCoverageListSQL, bookDir, c.RunnerApplies, limit)
	if err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: list: %w", err)
	}
	c.List, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (LexiconBook, error) {
		var b LexiconBook
		var failed bool
		err := r.Scan(&b.BookDir, &b.Transcripts, &b.Stale, &b.LexiconID, &b.LexiconAt, &b.FailedAt, &b.FailureClass, &failed)
		b.Status = ClassifyLexiconBook(b.Transcripts, b.Stale, b.LexiconID != nil, failed, c.RunnerApplies)
		return b, err
	})
	if err != nil {
		return LexiconCoverage{}, fmt.Errorf("lexicon coverage: list: %w", err)
	}
	return c, nil
}
