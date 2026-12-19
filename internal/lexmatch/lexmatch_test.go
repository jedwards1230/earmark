package lexmatch

import (
	"slices"
	"testing"
)

// A lexicon shaped like the pilot books' (Ender's Game, The Fifth Season,
// Brisingr): names, aliases with title words, a multi-word term with common
// words in it.
func testVocab() *Vocab {
	return NewVocab([]Entry{
		{Term: "Ender", Aliases: []string{"Andrew Wiggin", "Ender Wiggin"}},
		{Term: "Orogene", Aliases: []string{"orogenes"}},
		{Term: "Sanze", Aliases: []string{"Old Sanze", "Sanzed Equatorial Affiliation"}},
		{Term: "Helgrind"},
		{Term: "Lord Juss", Aliases: []string{"the King"}},
		{Term: "Ar-Pharazôn"},
		{Term: "Islanzadí"},
		{Term: "Lethrblaka"},
		{Term: "Corinius"},
		{Term: "Corund"},
		{Term: "Trantor"},
		{Term: "Zimiamvia"},
		{Term: "Eragon"},
		{Term: "Húrin"},
	})
}

func TestCheck(t *testing.T) {
	v := testVocab()
	for _, tc := range []struct {
		name, orig, repl string
		want             string
		terms            []string
	}{
		{"invented name onto common words", "origins", "orogenes", Supported, []string{"Orogene"}},
		{"two words to one name", "hell grind", "Helgrind", Supported, []string{"Helgrind"}},
		{"two words to one name, possessive", "hell grind's", "Helgrind's", Supported, []string{"Helgrind"}},
		{"context words kept", "the leather blocker swooped", "the Lethrblaka swooped", Supported, []string{"Lethrblaka"}},
		{"diacritics as the lexicon spells them", "lanzadi", "Islanzadí", Supported, []string{"Islanzadí"}},
		{"hyphenated term word", "farazon", "Pharazôn", Supported, []string{"Ar-Pharazôn"}},
		{"function words to a name", "and her", "Ender", RemovedFunctionWord, []string{"Ender"}},
		{"contraction to a possessive name", "and there's", "Ender's", RemovedFunctionWord, []string{"Ender"}},
		{"added word not in the lexicon", "ender", "under", AddedNotLexicon, nil},
		{"removed word is a lexicon word", "sanze", "sanzed", RemovedLexicon, []string{"Sanze"}},
		{"common alias word alone", "hold", "old", AddedCommonOnly, []string{"Sanze"}},
		{"title word from an alias alone", "kink", "king", AddedCommonOnly, []string{"Lord Juss"}},
		// Known limitation (no closer-name guard, measured): the lexicon
		// vouches for the spelling, not for which of its names was said.
		{"another lexicon name sounds closer: still supported", "coroned", "Corinius", Supported, []string{"Corinius"}},
		{"case only", "ender", "Ender", NoHunk, nil},
		{"long rewrite", "oreis shouted from glayda's back", "Oromis shouted from Glaedr's back", NoHunk, nil},
		{"three-word hunk", "a b c", "orogene x y", NoHunk, nil},
		{"insertion", "the", "the orogene", NoHunk, nil},
		// v2: derived forms and kept words.
		{"removed demonym of the added name", "trantorian trader", "Trantor trader", RemovedDerived, nil},
		{"removed adjective of the added name", "zimiamvian caravel", "Zimiamvia caravel", RemovedDerived, nil},
		{"removed word longer by a plain letter", "helgrinds", "Helgrind", Supported, nil},
		{"kept misspelt name left in the span", "aragon protested but bromm was firm", "eragon protested but bromm was firm", KeptUnknownWord, nil},
		{"kept English words", "aragon protested but he was firm", "Eragon protested, but he was firm", Supported, []string{"Eragon"}},
		{"kept lexicon word, accents folded", "said hurin to the leather blocker", "said hurin to the Lethrblaka", Supported, nil},
		{"kept contraction", "we're watching the leather blocker", "we’re watching the Lethrblaka", Supported, nil},
		{"kept number", "the leather blocker at 1937", "the Lethrblaka at 1937", Supported, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := v.Check(tc.orig, tc.repl)
			if r.Reason != tc.want {
				t.Fatalf("%q → %q: reason %q (added %v removed %v), want %q", tc.orig, tc.repl, r.Reason, r.Added, r.Removed, tc.want)
			}
			if (r.Reason == KeptUnknownWord) != (len(r.Unknown) > 0) {
				t.Errorf("unknown %v with reason %q", r.Unknown, r.Reason)
			}
			if tc.terms != nil && !slices.Equal(r.Terms, tc.terms) {
				t.Errorf("terms %v, want %v", r.Terms, tc.terms)
			}
			if r.OK() != (tc.want == Supported) {
				t.Errorf("OK() = %v", r.OK())
			}
		})
	}
}

func TestVocab(t *testing.T) {
	v := testVocab()
	for _, w := range []string{"ender", "wiggin", "orogenes", "sanzed", "affiliation", "pharazôn", "juss"} {
		if !v.Has(w) {
			t.Errorf("vocab lacks %q", w)
		}
	}
	// Function words and words under MinWordRunes are never lexicon words.
	for _, w := range []string{"the", "ar", "of", ""} {
		if v.Has(w) {
			t.Errorf("vocab has %q", w)
		}
	}
	var nilV *Vocab
	if nilV.Has("ender") || nilV.Len() != 0 {
		t.Error("nil vocab must be empty")
	}
}

func TestHunk(t *testing.T) {
	for _, tc := range []struct {
		orig, repl     string
		removed, added []string
		ok             bool
	}{
		{"said ergon quietly", "said Eragon quietly", []string{"ergon"}, []string{"eragon"}, true},
		{"ever gone", "eragon", []string{"ever", "gone"}, []string{"eragon"}, true},
		{"glayda's", "Glaedr’s", []string{"glayda"}, []string{"glaedr"}, true},
		{"same", "Same", nil, nil, false},
		{"one two three", "four five six", nil, nil, false},
	} {
		r, a, ok := Hunk(tc.orig, tc.repl)
		if ok != tc.ok || !slices.Equal(r, tc.removed) || !slices.Equal(a, tc.added) {
			t.Errorf("Hunk(%q, %q) = %v %v %v, want %v %v %v", tc.orig, tc.repl, r, a, ok, tc.removed, tc.added, tc.ok)
		}
	}
}

func TestCommonWords(t *testing.T) {
	if n := CommonWords(); n < 10000 || n > 12000 {
		t.Errorf("common words: %d, want the ~11k SCOWL level-10/20 list", n)
	}
	for _, w := range []string{"and", "her", "origin", "dragon", "king", "old", "doesn't"} {
		if !IsCommon(w) {
			t.Errorf("%q should be common", w)
		}
	}
	// Level 35 and rarer words, and invented names, are not common.
	for _, w := range []string{"mortar", "orogene", "eragon", "helgrind", "#"} {
		if IsCommon(w) {
			t.Errorf("%q should not be common", w)
		}
	}
	// Tokens drop a possessive 's ("there's" reads "there"); other
	// apostrophes are removed before the lookup.
	for _, w := range []string{"there", "THE", "don’t", "i'll"} {
		if !IsFunctionWord(w) {
			t.Errorf("%q should be a function word", w)
		}
	}
}

func TestDecodeEntries(t *testing.T) {
	es, err := DecodeEntries([]byte(`[{"term":"Juss","kind":"character","aliases":["Lord Juss"],"sounds_like":["Jus"],"confidence":0.9,"source":"web"}]`))
	if err != nil || len(es) != 1 || es[0].Term != "Juss" || !slices.Equal(es[0].Aliases, []string{"Lord Juss"}) {
		t.Fatalf("DecodeEntries = %+v, %v", es, err)
	}
	if _, err := DecodeEntries([]byte(`{"term":"x"}`)); err == nil {
		t.Error("an object is not a terms array")
	}
}

func TestUnknownKept(t *testing.T) {
	r := testVocab().Check("aragon protested but bromm was firm", "eragon protested but bromm was firm")
	if !slices.Equal(r.Unknown, []string{"bromm"}) {
		t.Errorf("unknown %v, want [bromm]", r.Unknown)
	}
}

func TestEnglishWords(t *testing.T) {
	if n := EnglishWords(); n < 60000 || n > 75000 {
		t.Errorf("%d English words beyond the common list; the embedded file is not the expected one", n)
	}
	for _, w := range []string{"and", "protested", "slouched", "raiment", "don't", "we're", "Coolly"} {
		if !IsEnglish(w) {
			t.Errorf("%q is not English", w)
		}
	}
	for _, w := range []string{"bromm", "wenus", "eragon", "orogene", "caravelx"} {
		if IsEnglish(w) {
			t.Errorf("%q is English", w)
		}
	}
}

func TestFold(t *testing.T) {
	for in, want := range map[string]string{"húrin": "hurin", "islanzadí": "islanzadi", "pharazôn": "pharazon", "fëanor": "feanor", "plain": "plain"} {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}
