package patch

import "testing"

func TestRecase(t *testing.T) {
	// name is whether the finding is a misheard_proper_noun (IssueProperNoun).
	// It only matters when the word count differs.
	const name, word = true, false
	tests := []struct {
		desc       string
		span       string
		correction string
		name       bool
		want       string
	}{
		// The decide dry run's examples (2026-12-22, Nemotron transcripts).
		{"two title words", "Bene Jessarit", "bene gesserit", name, "Bene Gesserit"},
		{"one title word", "Dermstrang", "durmstrang", name, "Durmstrang"},
		{"two names, spelling changes", "Callie Callender", "keli carender", name, "Keli Carender"},
		{"apostrophe stays put", "Creature's", "kreacher's", name, "Kreacher's"},
		{"trailing possessive apostrophe", "Eld's", "elves'", word, "Elves'"},
		{"correction already capitalised is kept as written", "Creature's", "Kreacher's", name, "Kreacher's"},
		{"any capital in the correction keeps it verbatim", "Map versus Ohio", "mapp versus Ohio", name, "mapp versus Ohio"},
		{"all-lowercase original is left alone", "delio", "diehl", name, "diehl"},
		{"sentence-initial misheard word", "Their", "there", word, "There"},
		{"lowercase span word stays lowercase", "Map versus Ohio", "mapp versus ohio", name, "Mapp versus Ohio"},

		// ALL CAPS and single capitals.
		{"acronym stays all caps", "PAR receptors", "ppar receptors", word, "PPAR receptors"},
		{"single capital letter is a leading capital", "I", "eye", word, "Eye"},

		// Hyphens.
		{"hyphen parts line up", "Mary-Jane", "mary-jayne", name, "Mary-Jayne"},
		{"hyphen parts copy their own pattern", "Mary-jane", "mary-jayne", name, "Mary-jayne"},
		{"hyphen parts do not line up", "Dur-Grimst", "durgrimst", name, "Durgrimst"},
		{"lowercase prefix, capitalised name", "series-Registered", "ceres-registered", name, "ceres-Registered"},

		// A different number of words, a name: title case.
		{"name: every span word capitalised, title every word", "Dur-Grimst-Injitum", "durgrimst inge itum", name, "Durgrimst Inge Itum"},
		{"name: one capitalised word split in two", "Dermstrang", "durm strang", name, "Durm Strang"},
		{"name: minor words stay lowercase after the first", "Dermstrang", "durm of strang", name, "Durm of Strang"},
		{"name: particle stays lowercase", "Ludwig Vanbeethoven", "ludwig van beethoven", name, "Ludwig van Beethoven"},
		{"name: a minor word first is still capitalised", "Thereupon", "the reupon", name, "The Reupon"},
		{"name: minor word with attached punctuation", "Dermstrang", "durm of, strang", name, "Durm of, Strang"},
		{"name: only the first span word capitalised", "Morgan le", "morgana le fay", name, "Morgana le fay"},
		{"name: first span word lowercase, unchanged", "an Creature", "and kreacher came", name, "and kreacher came"},

		// A different number of words, not a name: a capitalised word is most
		// likely a sentence opener, so only the first word is capitalised.
		{"word: sentence opener split in two", "Their", "they are", word, "They are"},
		{"word: every span word capitalised, first word only", "Ice Cream", "i scream loud", word, "I scream loud"},
		{"word: two words joined", "Any Way", "anyway", word, "Anyway"},
		{"word: first span word lowercase, unchanged", "an Creature", "and kreacher came", word, "and kreacher came"},
		{"empty issue type is not a name", "Dermstrang", "durm strang", word, "Durm strang"},

		// Text around the words.
		{"separators survive verbatim", "Callie Callender", "keli  carender", name, "Keli  Carender"},
		{"leading punctuation is skipped", "'Tis", "'tis", word, "'Tis"},
		{"non-ASCII capital", "Ørstad", "ørsted", name, "Ørsted"},
		{"accented capital", "Émile", "emil", name, "Emil"},
		{"empty correction is returned unchanged", "Dermstrang", "", name, ""},
		{"whitespace-only correction is returned unchanged", "Dermstrang", "  ", name, "  "},
		{"no letters in the correction", "Dermstrang", "42", name, "42"},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if got := Recase(tt.span, tt.correction, tt.name); got != tt.want {
				t.Errorf("Recase(%q, %q, %v) = %q, want %q", tt.span, tt.correction, tt.name, got, tt.want)
			}
		})
	}
}

// TestReplayRecasesSpan: the overlay recases against the located pristine span,
// records the recased text as After (applied_after_text), and a second replay
// of the same pristine text and patches is byte-identical.
func TestReplayRecasesSpan(t *testing.T) {
	const chunk = "Then Creature's elf met Callie Callender at Dermstrang."
	hash := ChunkHash(chunk)
	patches := []Patch{
		{ID: "a", Anchor: Anchor{OriginalText: "Creature's", Offset: 5, Occurrence: 0}, Correction: "kreacher's", ChunkHash: hash},
		{ID: "b", Anchor: Anchor{OriginalText: "Callie Callender", Offset: 24, Occurrence: 0}, Correction: "keli carender", ChunkHash: hash},
		{ID: "c", Anchor: Anchor{OriginalText: "Dermstrang", Offset: 44, Occurrence: 0}, Correction: "durmstrang", ChunkHash: hash},
	}
	const want = "Then Kreacher's elf met Keli Carender at Durmstrang."

	res := Replay(chunk, patches)
	if res.Text != want {
		t.Fatalf("Replay text = %q, want %q", res.Text, want)
	}
	if len(res.Stale) != 0 {
		t.Fatalf("unexpected stale: %+v", res.Stale)
	}
	after := map[string]string{}
	for _, a := range res.Applied {
		after[a.ID] = a.After
	}
	for id, w := range map[string]string{"a": "Kreacher's", "b": "Keli Carender", "c": "Durmstrang"} {
		if after[id] != w {
			t.Errorf("applied %s After = %q, want %q", id, after[id], w)
		}
	}

	strict, err := ApplyCorrections(chunk, patches)
	if err != nil {
		t.Fatalf("ApplyCorrections: %v", err)
	}
	if strict != want {
		t.Errorf("ApplyCorrections = %q, want %q", strict, want)
	}
	if again := Replay(chunk, patches); again.Text != res.Text {
		t.Errorf("rebuild not byte-identical: %q vs %q", again.Text, res.Text)
	}
	// The input patches are never rewritten: suggested_correction stays as stored.
	if patches[0].Correction != "kreacher's" {
		t.Errorf("patch correction mutated to %q", patches[0].Correction)
	}
}

// TestReplayRecasesByIssueType: splice hands Recase the patch's issue type, so
// in one chunk a name that gains a word is title-cased and a sentence opener
// that gains one only keeps its first capital.
func TestReplayRecasesByIssueType(t *testing.T) {
	const chunk = "Their trained at Dermstrang."
	hash := ChunkHash(chunk)
	patches := []Patch{
		{ID: "w", Anchor: Anchor{OriginalText: "Their", Offset: 0, Occurrence: 0}, Correction: "they are", ChunkHash: hash, IssueType: "misheard_word"},
		{ID: "n", Anchor: Anchor{OriginalText: "Dermstrang", Offset: 17, Occurrence: 0}, Correction: "durm strang", ChunkHash: hash, IssueType: IssueProperNoun},
	}
	const want = "They are trained at Durm Strang."
	res := Replay(chunk, patches)
	if res.Text != want {
		t.Fatalf("Replay text = %q, want %q (stale %+v)", res.Text, want, res.Stale)
	}
}
