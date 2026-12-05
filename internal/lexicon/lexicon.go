// Package lexicon generates a per-book term list — the proper nouns and
// invented words a listener hears in one book — for biasing the ASR toward
// their spellings (CONTRACT §2.21 "Book lexicon").
//
// The package is the provider seam and its first driver. A Provider turns
// what earmark knows about a book (Request) into a Lexicon; LiteLLM is the
// driver that asks a chat model through the AI endpoint registry
// (AI_ROLES.lexicon), reusing the judge's chat client (internal/eval) for the
// request rules, retries and fail-closed reply checks. Another driver (a
// webhook to an asynchronous agent, CONTRACT §2.21 "Planned: webhook driver")
// implements the same interface.
//
// Nothing here touches the database: callers load the book through the
// BookStore seam and store the result themselves (GenerateForBook).
package lexicon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jedwards1230/earmark/internal/recipe"
)

// Provider generates a book's lexicon. Implementations fail closed: an
// unusable answer is an error, never an empty or partial Lexicon.
type Provider interface {
	Generate(ctx context.Context, req Request) (Lexicon, error)
}

// Term kinds (Term.Kind), a closed set.
const (
	KindCharacter    = "character"
	KindPlace        = "place"
	KindOrganization = "organization"
	KindThing        = "thing"
	KindTerm         = "term"
	KindOther        = "other"
)

// Kinds is every term kind, in schema order.
var Kinds = []string{KindCharacter, KindPlace, KindOrganization, KindThing, KindTerm, KindOther}

// Term sources (Term.Source): where the model says the term came from.
const (
	SourceKnowledge = "knowledge"
	SourceWeb       = "web"
)

// Sources is every term source, in schema order.
var Sources = []string{SourceKnowledge, SourceWeb}

// Term is one entry of a lexicon.
type Term struct {
	// Term is the canonical spelling, as printed in the book.
	Term string `json:"term"`
	// Kind is one of Kinds.
	Kind string `json:"kind"`
	// Aliases are other written forms the book uses; never nil.
	Aliases []string `json:"aliases"`
	// SoundsLike are plain-word renderings of how a listener might mishear
	// the term; never nil.
	SoundsLike []string `json:"sounds_like"`
	// Confidence is the model's confidence the term occurs in the book with
	// this spelling, in [0, 1].
	Confidence float64 `json:"confidence"`
	// Source is SourceKnowledge or SourceWeb.
	Source string `json:"source"`
}

// Usage is a call's token accounting and cost, when the endpoint reports them.
type Usage struct {
	InputTokens  int      `json:"input_tokens"`
	OutputTokens int      `json:"output_tokens"`
	CostUSD      *float64 `json:"cost_usd,omitempty"`
}

// Lexicon is a provider's answer for one book, with its provenance.
type Lexicon struct {
	// Terms, most important first; at least one.
	Terms []Term `json:"terms"`
	// Dropped counts the entries of the reply the sanitiser refused
	// (CleanEntry): they are not in Terms.
	Dropped Dropped `json:"dropped"`
	// Provider names the driver ("litellm").
	Provider string `json:"provider"`
	// ModelAlias is the model id requested; ModelResolved the one the
	// endpoint reported serving the request ("" when it reported none).
	ModelAlias    string `json:"model_alias"`
	ModelResolved string `json:"model_resolved"`
	// WebSearch is whether the request asked the provider to search the web.
	WebSearch bool `json:"web_search"`
	// PromptVersion / PromptSHA256 identify the prompt (lexicon@v1).
	PromptVersion string `json:"prompt_version"`
	PromptSHA256  string `json:"prompt_sha256"`
	// Usage is nil when the endpoint reported none.
	Usage *Usage `json:"usage,omitempty"`
	// Recipe is the provenance recipe the answer was made under (CONTRACT
	// §1.9, step lexicon). Not serialized: its id is.
	Recipe recipe.Recipe `json:"-"`
}

// Errors.
var (
	// ErrNotConfigured: no lexicon endpoint is configured (AI_ROLES.lexicon
	// unbound and no model setting).
	ErrNotConfigured = errors.New("lexicon endpoint not configured: bind AI_ROLES.lexicon to a chat AI_ENDPOINTS entry, or `earmark models set lexicon --endpoint <id>`")
	// ErrInvalidReply: the reply is not a valid lexicon (not JSON, the wrong
	// shape, a term outside its bounds). Never retried, never stored.
	ErrInvalidReply = errors.New("lexicon reply is not a valid term list")
	// ErrEmptyLexicon: the reply was well-formed but listed no terms. Not
	// stored: an empty lexicon would replace a book's useful one.
	ErrEmptyLexicon = errors.New("lexicon reply listed no terms")
	// ErrInvalidRequest: the request lacks what a prompt needs (a title).
	ErrInvalidRequest = errors.New("invalid lexicon request")
)

// Request is what earmark knows about a book, the input of every provider.
type Request struct {
	BookDir string `json:"book_dir,omitempty"`
	ASIN    string `json:"asin,omitempty"`
	Title   string `json:"title"`
	// Authors / Narrators are the people credited, in catalogue order.
	Authors   []string `json:"authors,omitempty"`
	Narrators []string `json:"narrators,omitempty"`
	// Series / SeriesPosition are the book's (first) series and its
	// position in it ("1", "2.5").
	Series         string `json:"series,omitempty"`
	SeriesPosition string `json:"series_position,omitempty"`
	// Description is the catalogue description as plain text (HTML
	// stripped).
	Description string `json:"description,omitempty"`
	// Chapters are the chapter titles that carry words, in order ("Chapter
	// 12" alone is dropped).
	Chapters []string `json:"chapters,omitempty"`
	// Hints are free-form notes for the model ("the Witches are a people,
	// not magic users").
	Hints []string `json:"hints,omitempty"`
}

// Request caps, in runes or entries. A value over a cap is cut, never
// refused: the request is what earmark knows, and the prompt stays bounded.
const (
	maxTitleRunes       = 300
	maxPersonRunes      = 200
	maxPeople           = 10
	maxSeriesRunes      = 200
	maxDescriptionRunes = 4000
	maxChapterRunes     = 120
	maxChapters         = 200
	maxHintRunes        = 300
	maxHints            = 20
)

// Normalize returns the request with every field trimmed, whitespace
// collapsed, empty entries dropped, duplicates removed and caps applied. A
// request with no title is ErrInvalidRequest.
func (r Request) Normalize() (Request, error) {
	out := Request{
		BookDir:        strings.TrimSpace(r.BookDir),
		ASIN:           strings.TrimSpace(r.ASIN),
		Title:          clip(oneLine(r.Title), maxTitleRunes),
		Authors:        cleanList(r.Authors, maxPeople, maxPersonRunes),
		Narrators:      cleanList(r.Narrators, maxPeople, maxPersonRunes),
		Series:         clip(oneLine(r.Series), maxSeriesRunes),
		SeriesPosition: clip(oneLine(r.SeriesPosition), 20),
		Description:    clip(paragraphs(r.Description), maxDescriptionRunes),
		Chapters:       cleanList(r.Chapters, maxChapters, maxChapterRunes),
		Hints:          cleanList(r.Hints, maxHints, maxHintRunes),
	}
	if out.Title == "" {
		return Request{}, fmt.Errorf("%w: a title is required", ErrInvalidRequest)
	}
	if out.Series == "" {
		out.SeriesPosition = ""
	}
	return out, nil
}

// oneLine collapses all whitespace, newlines included, to single spaces.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// paragraphs collapses whitespace within each line and drops blank lines.
func paragraphs(s string) string {
	var lines []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = oneLine(l); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

// clip cuts s to at most n runes, at a word boundary when one is near, and
// marks the cut with "…".
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)[:n-1]
	cut := string(r)
	if i := strings.LastIndexAny(cut, " \n"); i > len(cut)*3/4 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut) + "…"
}

// cleanList trims and one-lines each entry, drops empty ones and
// case-insensitive duplicates, clips each to runes and keeps at most n.
func cleanList(in []string, n, runes int) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = clip(oneLine(s), runes)
		k := strings.ToLower(s)
		if s == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
		if len(out) == n {
			break
		}
	}
	return out
}
