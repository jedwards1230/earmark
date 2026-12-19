package decide

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/lexmatch"
)

// fakeLexicons is a LexiconStore over fixed per-book term arrays.
type fakeLexicons struct {
	terms map[string]string // dir → terms JSON
	loads map[string]int
	err   error
}

func (f *fakeLexicons) CurrentBookLexicon(_ context.Context, dir string) (db.BookLexicon, error) {
	if f.loads == nil {
		f.loads = map[string]int{}
	}
	f.loads[dir]++
	if f.err != nil {
		return db.BookLexicon{}, f.err
	}
	t, ok := f.terms[dir]
	if !ok {
		return db.BookLexicon{}, db.ErrBookLexiconNotFound
	}
	return db.BookLexicon{ID: 7, BookDir: dir, Terms: json.RawMessage(t)}, nil
}

const fifthSeasonTerms = `[{"term":"Orogene","kind":"term","aliases":["orogenes"],"sounds_like":["OR-oh-jeen"],"confidence":0.95,"source":"web"},
	{"term":"Ender","kind":"character","aliases":[],"sounds_like":[],"confidence":0.9,"source":"web"}]`

func lexParams(minP float64) ShouldApplyParams {
	p := DefaultShouldApplyParams()
	p.ApplyEvidence = []string{EvidenceASINVerbatim, EvidenceBookLexicon}
	p.LexiconApplyP = minP
	return p
}

func lexItem(id, issue, orig, repl, decision, reason string, p *float64) *item {
	return &item{
		finding: db.DecideFinding{ID: id, IssueType: issue, FilePath: "/b/Book/01.m4b", Original: orig, Replacement: repl},
		outcome: Outcome{FindingID: id, Decision: decision, Reason: reason, P: p, Rung0: Verdict{Pass: true}, Evidence: EvidenceNone},
	}
}

func pp(v float64) *float64 { return &v }

func TestLexiconPass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		it       *item
		minP     float64
		decision string
		reason   string
	}{
		{"uncertain hold the lexicon supports: applied",
			lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.5)), 0.4,
			DecisionApply, ReasonLexiconSupported},
		{"spelling_conflict hold supported: applied",
			lexItem("f1", IssueMisheardProperNoun, "origin", "Orogene", DecisionHold, ReasonSpellingConflict, pp(0.45)), 0.4,
			DecisionApply, ReasonLexiconSupported},
		{"no_evidence hold supported: applied",
			lexItem("f1", IssueMisheardProperNoun, "origin", "Orogene", DecisionHold, ReasonNoEvidence, pp(0.9)), 0.4,
			DecisionApply, ReasonLexiconSupported},
		{"below lexicon_apply_p: held",
			lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.3)), 0.4,
			DecisionHold, ReasonUncertain},
		{"function words to a name: held",
			lexItem("f1", IssueMisheardProperNoun, "and her", "Ender", DecisionHold, ReasonUncertain, pp(0.8)), 0.4,
			DecisionHold, ReasonUncertain},
		{"model reject is final",
			lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionReject, ReasonJevReject, pp(0.1)), 0,
			DecisionReject, ReasonJevReject},
		{"jev_unavailable has no p: untouched",
			lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonJevUnavailable, nil), 0,
			DecisionHold, ReasonJevUnavailable},
		{"capped issue type: untouched",
			lexItem("f1", IssueNumberArtifact, "origins", "orogenes", DecisionHold, ReasonTypeCapped, pp(0.9)), 0,
			DecisionHold, ReasonTypeCapped},
		{"overlap_pending is not liftable",
			lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonOverlapPending, pp(0.9)), 0,
			DecisionHold, ReasonOverlapPending},
		{"apply untouched",
			lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionApply, ReasonConfident, pp(0.9)), 0,
			DecisionApply, ReasonConfident},
		{"repeated_text is not a mishearing",
			lexItem("f1", IssueRepeatedText, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.9)), 0,
			DecisionHold, ReasonUncertain},
		{"capitalised hold lifts when lexicon_apply_p reaches it",
			lexItem("f1", IssueMisheardProperNoun, "origin", "Orogene", DecisionHold, ReasonCapitalised, pp(0.15)), 0.1,
			DecisionApply, ReasonLexiconSupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeLexicons{terms: map[string]string{"/b/Book": fifthSeasonTerms}}
			lp := newLexiconPass(store, lexParams(tc.minP))
			prior := tc.it.outcome.Reason
			if err := lp.run(context.Background(), []*item{tc.it}); err != nil {
				t.Fatal(err)
			}
			o := tc.it.outcome
			if o.Decision != tc.decision || o.Reason != tc.reason {
				t.Fatalf("got %s %s, want %s %s", o.Decision, o.Reason, tc.decision, tc.reason)
			}
			if o.Reason != ReasonLexiconSupported {
				return
			}
			if o.Retryable || o.Evidence != EvidenceNone {
				t.Errorf("lifted apply: retryable %v evidence %q, want false / none (the column's CHECK)", o.Retryable, o.Evidence)
			}
			var d lexiconDetail
			if err := json.Unmarshal(o.Detail, &d); err != nil {
				t.Fatal(err)
			}
			if d.Rung != lexmatch.DetailRung || d.Rule != lexmatch.RuleID || d.LexiconID != 7 || d.PriorReason != prior ||
				!slices.Equal(d.Terms, []string{"Orogene"}) {
				t.Errorf("detail %+v", d)
			}
		})
	}
}

// The spelling pass's detail survives inside the lexicon detail when the
// lexicon lifts a spelling hold.
func TestLexiconPassKeepsSpellingDetail(t *testing.T) {
	it := lexItem("f1", IssueMisheardProperNoun, "origin", "Orogene", DecisionHold, ReasonSpellingConflict, pp(0.5))
	it.outcome.Detail = json.RawMessage(`{"rung":"spelling","action":"held_conflict"}`)
	lp := newLexiconPass(&fakeLexicons{terms: map[string]string{"/b/Book": fifthSeasonTerms}}, lexParams(0.4))
	if err := lp.run(context.Background(), []*item{it}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(it.outcome.Detail), `"spelling":{"rung":"spelling","action":"held_conflict"}`) {
		t.Errorf("detail %s", it.outcome.Detail)
	}
}

func TestLexiconPassStatsAndLoads(t *testing.T) {
	store := &fakeLexicons{terms: map[string]string{"/b/Book": fifthSeasonTerms}}
	lp := newLexiconPass(store, lexParams(0.4))
	other := lexItem("g1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.6))
	other.finding.FilePath = "/b/NoLex/01.m4b"
	shadow := lexItem("s1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.6))
	shadow.shadow = true
	items := []*item{
		lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.6)),
		lexItem("f2", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.2)),
		lexItem("f3", IssueMisheardWord, "origins", "orogenes", DecisionReject, ReasonJevReject, pp(0.05)),
		lexItem("f4", IssueMisheardWord, "and her", "Ender", DecisionHold, ReasonUncertain, pp(0.6)),
		other, shadow,
	}
	if err := lp.run(context.Background(), items); err != nil {
		t.Fatal(err)
	}
	s := lp.statsOrNil()
	want := LexiconStats{Books: 2, WithLexicon: 1, Checked: 4, Supported: 3, BelowP: 1, RejectedSupported: 1,
		Lifted:   map[string]int{ReasonUncertain: 1},
		Verdicts: map[string]int{lexmatch.Supported: 3, lexmatch.RemovedFunctionWord: 1}}
	got, _ := json.Marshal(s)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Errorf("stats %s, want %s", got, exp)
	}
	if shadow.outcome.Reason != ReasonLexiconSupported {
		t.Error("a shadow is lifted too, so conflict ranking sees its run outcome")
	}
	if store.loads["/b/Book"] != 1 || store.loads["/b/NoLex"] != 1 {
		t.Errorf("each book's lexicon is read once per run: %v", store.loads)
	}
}

func TestLexiconPassOff(t *testing.T) {
	if newLexiconPass(&fakeLexicons{}, DefaultShouldApplyParams()) != nil {
		t.Error("the default policy has no book_lexicon: no pass")
	}
	if newLexiconPass(struct{}{}, lexParams(0.4)) != nil {
		t.Error("a store without lexicons: no pass")
	}
	var lp *lexiconPass
	if err := lp.run(context.Background(), []*item{lexItem("f1", IssueMisheardWord, "a", "b", DecisionHold, ReasonUncertain, pp(1))}); err != nil {
		t.Fatal(err)
	}
	if lp.statsOrNil() != nil {
		t.Error("no pass, no stats")
	}
}

func TestLexiconPassReadError(t *testing.T) {
	boom := errors.New("boom")
	lp := newLexiconPass(&fakeLexicons{err: boom}, lexParams(0.4))
	err := lp.run(context.Background(), []*item{lexItem("f1", IssueMisheardWord, "origins", "orogenes", DecisionHold, ReasonUncertain, pp(0.6))})
	if !errors.Is(err, boom) {
		t.Fatalf("err %v, want the read error (no decision on a partial view)", err)
	}
}
