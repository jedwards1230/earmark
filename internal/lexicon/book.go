package lexicon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/decide"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// BookStore is the read side the lexicon step needs (*db.DB implements it).
type BookStore interface {
	GetBookRecords(ctx context.Context, bookDirs []string) (map[string]db.BookRecord, error)
	BookDirsForASIN(ctx context.Context, asin string) ([]string, error)
}

// Store is BookStore plus the append of a generated lexicon.
type Store interface {
	BookStore
	InsertBookLexicon(ctx context.Context, r recipe.Recipe, w db.BookLexiconWrite) (db.BookLexicon, error)
}

var _ Store = (*db.DB)(nil)

var (
	// ErrBookNotFound: no book_metadata row for the book_dir / ASIN.
	ErrBookNotFound = errors.New("book not found")
	// ErrAmbiguousASIN: the ASIN names more than one book directory
	// (errors.As an *AmbiguousASINError for the candidates).
	ErrAmbiguousASIN = errors.New("asin matches more than one book")
)

// AmbiguousASINError lists the book directories an ASIN matched.
type AmbiguousASINError struct {
	ASIN string
	Dirs []string
}

func (e *AmbiguousASINError) Error() string {
	return fmt.Sprintf("asin %s matches %d books (%s): give a book_dir", e.ASIN, len(e.Dirs), strings.Join(e.Dirs, ", "))
}

func (e *AmbiguousASINError) Unwrap() error { return ErrAmbiguousASIN }

// LoadBook reads the catalogue record of one book, by its directory or, when
// bookDir is "", by ASIN. Exactly one must be set.
func LoadBook(ctx context.Context, s BookStore, bookDir, asin string) (db.BookRecord, error) {
	bookDir, asin = strings.TrimSpace(bookDir), strings.TrimSpace(asin)
	switch {
	case bookDir != "" && asin != "":
		return db.BookRecord{}, fmt.Errorf("%w: give a book_dir or an asin, not both", ErrInvalidRequest)
	case bookDir == "" && asin == "":
		return db.BookRecord{}, fmt.Errorf("%w: a book_dir or an asin is required", ErrInvalidRequest)
	case bookDir == "":
		var err error
		if bookDir, err = ResolveASIN(ctx, s, asin); err != nil {
			return db.BookRecord{}, err
		}
	}
	recs, err := s.GetBookRecords(ctx, []string{bookDir})
	if err != nil {
		return db.BookRecord{}, err
	}
	rec, ok := recs[bookDir]
	if !ok {
		return db.BookRecord{}, fmt.Errorf("%w: no book_metadata row for %s", ErrBookNotFound, bookDir)
	}
	return rec, nil
}

// ResolveASIN returns the one book directory whose book_metadata row carries
// asin: ErrBookNotFound when none does, an *AmbiguousASINError
// (ErrAmbiguousASIN) when several do. The lexicon API's POST and GET resolve
// an ASIN through it, so both refuse an ambiguous one the same way.
func ResolveASIN(ctx context.Context, s BookStore, asin string) (string, error) {
	dirs, err := s.BookDirsForASIN(ctx, asin)
	if err != nil {
		return "", err
	}
	switch len(dirs) {
	case 0:
		return "", fmt.Errorf("%w: no book has asin %s", ErrBookNotFound, asin)
	case 1:
		return dirs[0], nil
	}
	return "", &AmbiguousASINError{ASIN: asin, Dirs: dirs}
}

// RequestFromRecord builds a Request from a book's catalogue record: authors
// and narrators split at commas, the first series, the description with its
// HTML stripped (decide.StripHTML, the decide step's), and the chapter titles
// that carry words. hints are passed through.
func RequestFromRecord(rec db.BookRecord, hints []string) Request {
	req := Request{
		BookDir:     rec.BookDir,
		ASIN:        rec.ASIN,
		Title:       rec.Title,
		Authors:     splitPeople(rec.Author),
		Narrators:   splitPeople(rec.Narrator),
		Description: decide.StripHTML(rec.Description),
		Hints:       hints,
	}
	if len(rec.Series) > 0 {
		req.Series, req.SeriesPosition = rec.Series[0].Name, rec.Series[0].Sequence
	}
	for _, c := range rec.Chapters {
		t := c.Title
		if strings.TrimSpace(t) == "" {
			t = c.RawTitle
		}
		if !GenericChapterTitle(t) {
			req.Chapters = append(req.Chapters, t)
		}
	}
	return req
}

// splitPeople splits a comma-joined credit ("A, B") into names.
func splitPeople(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// genericChapterWords are the words a chapter title may consist of and still
// say nothing about the book ("Chapter Twelve", "Part II", "Opening Credits").
var genericChapterWords = func() map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(`chapter chapters ch part book track disc section volume vol
		opening closing end credits prologue epilogue introduction intro foreword afterword the and of
		one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen
		sixteen seventeen eighteen nineteen twenty thirty forty fifty sixty seventy eighty ninety
		hundred first second third fourth fifth sixth seventh eighth ninth tenth`) {
		m[w] = true
	}
	return m
}()

// numberToken matches a numeral or a valid UPPER-CASE Roman numeral: case
// tells "XII" from a name that happens to spell one ("Liv", "Mix", "Vi").
var numberToken = regexp.MustCompile(`^([0-9]+|M{0,3}(CM|CD|D?C{0,3})(XC|XL|L?X{0,3})(IX|IV|V?I{0,3}))$`)

// GenericChapterTitle reports whether a chapter title is only numbering and
// stock words, so it tells the model nothing.
func GenericChapterTitle(title string) bool {
	words := strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, w := range words {
		if !genericChapterWords[strings.ToLower(w)] && !numberToken.MatchString(w) {
			return false
		}
	}
	return true
}

// Result is one generation for a stored book.
type Result struct {
	// Request is what the provider was given.
	Request Request
	// Lexicon is its answer.
	Lexicon Lexicon
	// RecipeID is the lexicon recipe's id (computed on a dry run too).
	RecipeID string
	// Stored is the appended row; nil on a dry run.
	Stored *db.BookLexicon
}

// GenerateOptions are one generation's inputs besides the book.
type GenerateOptions struct {
	BookDir string
	ASIN    string
	Hints   []string
	// DryRun generates and returns the lexicon without storing anything (not
	// even the recipe).
	DryRun bool
	// CreatedBy is the actor stored with the row ("api", "cli:<login>").
	CreatedBy string
	// Events, when set, records a failed generation that would have been
	// stored (not a dry run's) as a pipeline_events row (FailureEvent).
	// Best-effort.
	Events db.EventAppender
}

// storeTimeout bounds the insert of a generated lexicon. It runs on a context
// detached from the caller's cancellation: the lexicon is a paid answer, and a
// client that gives up after the model replied must not lose it.
const storeTimeout = 10 * time.Second

// GenerateForBook loads the book, asks p for its lexicon and, unless
// o.DryRun, appends it to book_lexicons with its recipe (the insert detached
// from ctx's cancellation, under storeTimeout).
func GenerateForBook(ctx context.Context, s Store, p *LiteLLM, o GenerateOptions) (Result, error) {
	rec, err := LoadBook(ctx, s, o.BookDir, o.ASIN)
	if err != nil {
		return Result{}, err
	}
	req, err := RequestFromRecord(rec, o.Hints).Normalize()
	if err != nil {
		return Result{}, err
	}
	start := time.Now()
	lex, err := p.Generate(ctx, req)
	if err != nil {
		if !o.DryRun {
			err = recordFailure(ctx, o.Events, req, p.Model(), o.CreatedBy, time.Since(start), err)
		}
		return Result{}, err
	}
	res := Result{Request: req, Lexicon: lex}
	if res.RecipeID, err = lex.Recipe.ID(); err != nil {
		return Result{}, fmt.Errorf("lexicon recipe: %w", err)
	}
	if o.DryRun {
		return res, nil
	}
	w, err := ToWrite(lex, req, o.CreatedBy)
	if err != nil {
		return Result{}, err
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	stored, err := s.InsertBookLexicon(sctx, lex.Recipe, w)
	if err != nil {
		return Result{}, fmt.Errorf("store lexicon: %w", err)
	}
	res.Stored = &stored
	return res, nil
}

// ToWrite is the book_lexicons row of a lexicon generated for req.
func ToWrite(lex Lexicon, req Request, createdBy string) (db.BookLexiconWrite, error) {
	terms, err := json.Marshal(lex.Terms)
	if err != nil {
		return db.BookLexiconWrite{}, fmt.Errorf("marshal terms: %w", err)
	}
	return db.BookLexiconWrite{
		BookDir: req.BookDir, ASIN: req.ASIN, Provider: lex.Provider,
		ModelAlias: lex.ModelAlias, ModelResolved: lex.ModelResolved, WebSearch: lex.WebSearch,
		Terms: terms, TermCount: len(lex.Terms), CreatedBy: createdBy,
		DroppedTerms: lex.Dropped.Terms, DroppedVariants: lex.Dropped.Variants,
	}, nil
}
