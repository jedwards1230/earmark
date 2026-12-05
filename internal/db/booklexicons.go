package db

// Book lexicons (CONTRACT §2.21, migration 24): the per-book term lists the
// lexicon step generates for ASR biasing. Append-only; a book's current
// lexicon is its newest row. Every read is one indexed row (or a capped list
// of book dirs) — terms is bounded by its CHECK, never scanned across rows.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/recipe"
)

// MaxASINBookDirs caps the book directories BookDirsForASIN returns: enough to
// say an ASIN is ambiguous and name the candidates, never an unbounded list.
const MaxASINBookDirs = 10

// MaxBookLexiconTerms is the largest term_count the table accepts.
const MaxBookLexiconTerms = 500

// ErrBookLexiconNotFound: the book has no stored lexicon.
var ErrBookLexiconNotFound = errors.New("book lexicon not found")

// BookLexiconWrite is one lexicon to store. Terms is the JSON array of terms
// (internal/lexicon marshals it); TermCount must equal its length.
type BookLexiconWrite struct {
	BookDir       string
	ASIN          string // "" → NULL
	Provider      string
	ModelAlias    string
	ModelResolved string // "" → NULL
	WebSearch     bool
	Terms         json.RawMessage
	TermCount     int
	CreatedBy     string
	// DroppedTerms / DroppedVariants count the reply's entries the sanitiser
	// refused (CONTRACT §2.21 "Sanitising"; migration 25).
	DroppedTerms    int
	DroppedVariants int
}

// BookLexicon is one stored lexicon, with its recipe's prompt version and hash.
type BookLexicon struct {
	ID            int64
	BookDir       string
	ASIN          string
	RecipeID      string
	Provider      string
	ModelAlias    string
	ModelResolved string
	WebSearch     bool
	PromptVersion string
	PromptSHA256  string
	Terms         json.RawMessage
	TermCount     int
	CreatedAt     time.Time
	CreatedBy     string
	// DroppedTerms / DroppedVariants: see BookLexiconWrite. 0 on rows stored
	// before migration 25 (whose decoder refused a reply instead of dropping).
	DroppedTerms    int
	DroppedVariants int
}

const insertBookLexiconSQL = `
	INSERT INTO book_lexicons (book_dir, asin, recipe_id, provider, model_alias, model_resolved,
	                           web_search, terms, term_count, created_by, dropped_terms, dropped_variants)
	VALUES ($1, NULLIF($2, ''), $3, $4, $5, NULLIF($6, ''), $7, $8::jsonb, $9, $10, $11, $12)
	RETURNING id, created_at`

// InsertBookLexicon registers the lexicon's recipe and appends the lexicon, in
// one transaction, and returns the stored row.
func (db *DB) InsertBookLexicon(ctx context.Context, r recipe.Recipe, w BookLexiconWrite) (BookLexicon, error) {
	if r.Step != recipe.StepLexicon {
		return BookLexicon{}, fmt.Errorf("book lexicon: recipe step %q, want %q", r.Step, recipe.StepLexicon)
	}
	if strings.TrimSpace(w.BookDir) == "" || strings.TrimSpace(w.CreatedBy) == "" {
		return BookLexicon{}, errors.New("book lexicon: book_dir and created_by are required")
	}
	if w.TermCount < 1 || w.TermCount > MaxBookLexiconTerms {
		return BookLexicon{}, fmt.Errorf("book lexicon: %d terms, want 1..%d", w.TermCount, MaxBookLexiconTerms)
	}
	if w.DroppedTerms < 0 || w.DroppedVariants < 0 {
		return BookLexicon{}, errors.New("book lexicon: dropped counts must be >= 0")
	}
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return BookLexicon{}, fmt.Errorf("book lexicon: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful commit

	id, err := registerRecipe(ctx, tx, r)
	if err != nil {
		return BookLexicon{}, err
	}
	out := BookLexicon{
		BookDir: w.BookDir, ASIN: w.ASIN, RecipeID: id, Provider: w.Provider,
		ModelAlias: w.ModelAlias, ModelResolved: w.ModelResolved, WebSearch: w.WebSearch,
		PromptVersion: r.PromptVersion, PromptSHA256: r.PromptSHA256,
		Terms: w.Terms, TermCount: w.TermCount, CreatedBy: w.CreatedBy,
		DroppedTerms: w.DroppedTerms, DroppedVariants: w.DroppedVariants,
	}
	if err := tx.QueryRow(ctx, insertBookLexiconSQL, w.BookDir, w.ASIN, id, w.Provider, w.ModelAlias,
		w.ModelResolved, w.WebSearch, string(w.Terms), w.TermCount, w.CreatedBy,
		w.DroppedTerms, w.DroppedVariants).Scan(&out.ID, &out.CreatedAt); err != nil {
		return BookLexicon{}, fmt.Errorf("book lexicon: insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return BookLexicon{}, fmt.Errorf("book lexicon: commit: %w", err)
	}
	return out, nil
}

const selectBookLexiconSQL = `
	SELECT l.id, l.book_dir, COALESCE(l.asin, ''), l.recipe_id, l.provider, l.model_alias,
	       COALESCE(l.model_resolved, ''), l.web_search, COALESCE(r.prompt_version, ''),
	       COALESCE(r.prompt_sha256, ''), l.terms, l.term_count, l.created_at, l.created_by,
	       l.dropped_terms, l.dropped_variants
	FROM book_lexicons l
	JOIN recipes r ON r.recipe_id = l.recipe_id`

// The two current-lexicon reads: one row each, by index
// (book_lexicons_book_dir_idx / book_lexicons_asin_idx).
const (
	currentBookLexiconByDirSQL  = selectBookLexiconSQL + ` WHERE l.book_dir = $1 ORDER BY l.id DESC LIMIT 1`
	currentBookLexiconByASINSQL = selectBookLexiconSQL + ` WHERE l.asin = $1 ORDER BY l.id DESC LIMIT 1`
)

// CurrentBookLexicon returns a book's newest lexicon, by book directory or,
// when bookDir is "", by ASIN (the newest row stored under that ASIN, whatever
// its directory). Exactly one of the two must be set. ErrBookLexiconNotFound
// when there is none.
func (db *DB) CurrentBookLexicon(ctx context.Context, bookDir, asin string) (BookLexicon, error) {
	query, arg := currentBookLexiconByDirSQL, bookDir
	switch {
	case bookDir != "" && asin != "":
		return BookLexicon{}, errors.New("book lexicon: give a book_dir or an asin, not both")
	case bookDir == "" && asin == "":
		return BookLexicon{}, errors.New("book lexicon: a book_dir or an asin is required")
	case bookDir == "":
		query, arg = currentBookLexiconByASINSQL, asin
	}
	var l BookLexicon
	var terms []byte
	err := db.pool.QueryRow(ctx, query, arg).Scan(
		&l.ID, &l.BookDir, &l.ASIN, &l.RecipeID, &l.Provider, &l.ModelAlias, &l.ModelResolved,
		&l.WebSearch, &l.PromptVersion, &l.PromptSHA256, &terms, &l.TermCount, &l.CreatedAt, &l.CreatedBy,
		&l.DroppedTerms, &l.DroppedVariants)
	if errors.Is(err, pgx.ErrNoRows) {
		return BookLexicon{}, ErrBookLexiconNotFound
	}
	if err != nil {
		return BookLexicon{}, fmt.Errorf("book lexicon: read: %w", err)
	}
	l.Terms = terms
	return l, nil
}

// BookDirsForASIN returns the book directories whose book_metadata row carries
// asin, sorted, at most MaxASINBookDirs. One directory is the usual answer;
// more means the ASIN is ambiguous and the caller should ask for a book_dir.
func (db *DB) BookDirsForASIN(ctx context.Context, asin string) ([]string, error) {
	rows, err := db.pool.Query(ctx,
		`SELECT book_dir FROM book_metadata WHERE asin = $1 ORDER BY book_dir LIMIT $2`, asin, MaxASINBookDirs)
	if err != nil {
		return nil, fmt.Errorf("book dirs for asin: %w", err)
	}
	dirs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("book dirs for asin: %w", err)
	}
	return dirs, nil
}
