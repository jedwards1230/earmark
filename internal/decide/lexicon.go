package decide

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/lexmatch"
)

// Book lexicon evidence (CONTRACT §2.19 "Book lexicon evidence").
//
// A pass over a run's items after the spelling pass and before
// resolveConflicts, in DryRun and Apply, only when the policy allows
// book_lexicon evidence. It applies a hold the model did not lean against
// when the book's current lexicon (book_lexicons, CONTRACT §2.21) supports
// the correction (lexmatch.Vocab.Check):
//
//	rung-0 pass, issue type a mishearing (misheard_proper_noun,
//	misheard_word, homophone), hold with a reason in LexiconLiftReasons,
//	p ≥ lexicon_apply_p, lexicon supports → apply lexicon_supported
//
// Everything else is untouched: rejects (a reject is final, and the model
// gave it), applies, duplicates, rung-0 outcomes, and holds the lexicon cannot
// settle (jev_unavailable — no p —, issue_type_capped). The spelling_* holds
// are liftable: the spelling pass guards against two spellings of one name,
// and a target the book's lexicon prints is a spelling the book uses. The
// lexicon is evidence, not a model input: the should_apply state is unchanged.

// ReasonLexiconSupported — a hold whose correction the book's lexicon
// supports, at p ≥ lexicon_apply_p: applied. A data contract: add, never
// rename.
const ReasonLexiconSupported = "lexicon_supported"

// LexiconLiftReasons are the hold reasons the lexicon pass may turn into an
// apply: the model's uncertainty band and its no-evidence holds, the
// spelling pass's holds, and a capitalised low-p hold (lifted only when
// lexicon_apply_p reaches down to it).
var LexiconLiftReasons = []string{
	ReasonUncertain, ReasonNoEvidence, ReasonEvidenceExcluded, ReasonCapitalised,
	ReasonSpellingConflict, ReasonSpellingOffEstablished,
}

// lexiconIssueTypes are the issue types lexicon evidence can speak for:
// substitutions of misheard words.
var lexiconIssueTypes = []string{IssueMisheardProperNoun, IssueMisheardWord, IssueHomophone}

// LexiconStore is the lexicon read of the pass (*db.DB implements it). A store
// without it runs without the pass.
type LexiconStore interface {
	CurrentBookLexicon(ctx context.Context, bookDir string) (db.BookLexicon, error)
}

var _ LexiconStore = (*db.DB)(nil)

// LexiconStats is what the pass saw over a run's own findings (not shadows),
// for the report.
type LexiconStats struct {
	// Books is the books with an eligible finding; WithLexicon those of them
	// with a stored lexicon.
	Books       int `json:"books"`
	WithLexicon int `json:"with_lexicon"`
	// Checked is the eligible findings in books with a lexicon; Supported
	// those the lexicon supports; Lifted those applied (by prior reason).
	Checked   int            `json:"checked"`
	Supported int            `json:"supported"`
	Lifted    map[string]int `json:"lifted,omitempty"`
	// BelowP is supported holds left held for p < lexicon_apply_p;
	// RejectedSupported supported findings the model rejected (never lifted).
	BelowP            int `json:"below_p"`
	RejectedSupported int `json:"rejected_supported"`
	// Verdicts counts lexmatch verdicts over the checked findings.
	Verdicts map[string]int `json:"verdicts,omitempty"`
}

// lexiconPass applies book-lexicon evidence, loading each book's current
// lexicon once per run (a snapshot at first use).
type lexiconPass struct {
	store LexiconStore
	minP  float64
	books map[string]*bookLexicon // nil value = the book has no lexicon
	stats LexiconStats
}

type bookLexicon struct {
	id    int64
	vocab *lexmatch.Vocab
}

// newLexiconPass is the pass over store under p; nil when the policy does not
// allow book_lexicon evidence or store cannot read lexicons.
func newLexiconPass(store any, p ShouldApplyParams) *lexiconPass {
	ls, ok := store.(LexiconStore)
	if !ok || !p.LexiconEnabled() {
		return nil
	}
	return &lexiconPass{store: ls, minP: p.LexiconApplyP, books: map[string]*bookLexicon{},
		stats: LexiconStats{Lifted: map[string]int{}, Verdicts: map[string]int{}}}
}

// lexiconEligible: a rung-0 pass of a mishearing type whose outcome has a p —
// a hold the pass may lift, or a reject it only counts.
func lexiconEligible(it *item) bool {
	o := it.outcome
	if !o.Rung0.Pass || o.P == nil || !slices.Contains(lexiconIssueTypes, it.finding.IssueType) {
		return false
	}
	switch o.Decision {
	case DecisionHold:
		return slices.Contains(LexiconLiftReasons, o.Reason)
	case DecisionReject:
		return o.Reason == ReasonJevReject
	}
	return false
}

// run applies the pass to items. A lexicon read error fails the run (no
// decision is made on a partial view); a book with no lexicon is skipped.
func (lp *lexiconPass) run(ctx context.Context, items []*item) error {
	if lp == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, it := range items {
		if !lexiconEligible(it) {
			continue
		}
		dir := filepath.Dir(it.finding.FilePath)
		bl, err := lp.book(ctx, dir)
		if err != nil {
			return err
		}
		if !it.shadow && !seen[dir] {
			seen[dir] = true
			lp.stats.Books++
			if bl != nil {
				lp.stats.WithLexicon++
			}
		}
		if bl == nil {
			continue
		}
		lp.apply(bl, it)
	}
	return nil
}

// book is dir's current lexicon, loading it on first use.
func (lp *lexiconPass) book(ctx context.Context, dir string) (*bookLexicon, error) {
	if bl, ok := lp.books[dir]; ok {
		return bl, nil
	}
	l, err := lp.store.CurrentBookLexicon(ctx, dir)
	if errors.Is(err, db.ErrBookLexiconNotFound) {
		lp.books[dir] = nil
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lexicon of %s: %w", dir, err)
	}
	es, err := lexmatch.DecodeEntries(l.Terms)
	if err != nil {
		return nil, fmt.Errorf("lexicon %d of %s: %w", l.ID, dir, err)
	}
	bl := &bookLexicon{id: l.ID, vocab: lexmatch.NewVocab(es)}
	lp.books[dir] = bl
	return bl, nil
}

// lexiconDetail is finding_events.detail on an apply the pass lifted.
type lexiconDetail struct {
	Rung        string   `json:"rung"`
	Rule        string   `json:"rule"`
	LexiconID   int64    `json:"lexicon_id"`
	Added       []string `json:"added"`
	Removed     []string `json:"removed"`
	Terms       []string `json:"terms"`
	PriorReason string   `json:"prior_reason"`
	// Spelling is the spelling pass's detail when it had held the finding.
	Spelling json.RawMessage `json:"spelling,omitempty"`
}

// apply checks one eligible item against its book's lexicon and lifts it when
// supported at p ≥ minP.
func (lp *lexiconPass) apply(bl *bookLexicon, it *item) {
	o := &it.outcome
	r := bl.vocab.Check(it.finding.Original, it.finding.Replacement)
	count := !it.shadow
	if count {
		lp.stats.Checked++
		lp.stats.Verdicts[r.Reason]++
	}
	if !r.OK() {
		return
	}
	if count {
		lp.stats.Supported++
	}
	switch {
	case o.Decision == DecisionReject:
		if count {
			lp.stats.RejectedSupported++
		}
		return
	case *o.P < lp.minP:
		if count {
			lp.stats.BelowP++
		}
		return
	}
	d := lexiconDetail{
		Rung: lexmatch.DetailRung, Rule: lexmatch.RuleID, LexiconID: bl.id,
		Added: r.Added, Removed: r.Removed, Terms: r.Terms, PriorReason: o.Reason,
	}
	if len(o.Detail) > 0 {
		d.Spelling = o.Detail
	}
	raw, err := json.Marshal(d)
	if err != nil {
		// Plain strings and ints cannot fail to marshal; if it ever did, the
		// hold stands rather than an apply without its audit record.
		return
	}
	if count {
		lp.stats.Lifted[o.Reason]++
	}
	o.Decision, o.Reason, o.Retryable, o.Detail = DecisionApply, ReasonLexiconSupported, false, raw
}

// statsOrNil is the report's view: nil when the pass did not run.
func (lp *lexiconPass) statsOrNil() *LexiconStats {
	if lp == nil {
		return nil
	}
	s := lp.stats
	return &s
}
