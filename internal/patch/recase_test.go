package patch

import "testing"

func TestRecase(t *testing.T) {
	tests := []struct {
		name       string
		span       string
		correction string
		want       string
	}{
		// The decide dry run's examples (2026-12-22, Nemotron transcripts).
		{"two title words", "Bene Jessarit", "bene gesserit", "Bene Gesserit"},
		{"one title word", "Dermstrang", "durmstrang", "Durmstrang"},
		{"two names, spelling changes", "Callie Callender", "keli carender", "Keli Carender"},
		{"apostrophe stays put", "Creature's", "kreacher's", "Kreacher's"},
		{"trailing possessive apostrophe", "Eld's", "elves'", "Elves'"},
		{"correction already capitalised is kept as written", "Creature's", "Kreacher's", "Kreacher's"},
		{"any capital in the correction keeps it verbatim", "Map versus Ohio", "mapp versus Ohio", "mapp versus Ohio"},
		{"all-lowercase original is left alone", "delio", "diehl", "diehl"},
		{"sentence-initial misheard word", "Their", "there", "There"},
		{"lowercase span word stays lowercase", "Map versus Ohio", "mapp versus ohio", "Mapp versus Ohio"},

		// ALL CAPS and single capitals.
		{"acronym stays all caps", "PAR receptors", "ppar receptors", "PPAR receptors"},
		{"single capital letter is a leading capital", "I", "eye", "Eye"},

		// Hyphens.
		{"hyphen parts line up", "Mary-Jane", "mary-jayne", "Mary-Jayne"},
		{"hyphen parts copy their own pattern", "Mary-jane", "mary-jayne", "Mary-jayne"},
		{"hyphen parts do not line up", "Dur-Grimst", "durgrimst", "Durgrimst"},
		{"lowercase prefix, capitalised name", "series-Registered", "ceres-registered", "ceres-Registered"},

		// A different number of words.
		{"every span word capitalised: title every word", "Dur-Grimst-Injitum", "durgrimst inge itum", "Durgrimst Inge Itum"},
		{"one capitalised span word, split in two", "Dermstrang", "durm strang", "Durm Strang"},
		{"minor words stay lowercase after the first", "Dermstrang", "durm of strang", "Durm of Strang"},
		{"name particle stays lowercase", "Ludwig Vanbeethoven", "ludwig van beethoven", "Ludwig van Beethoven"},
		{"a minor word first is still capitalised", "Thereupon", "the reupon", "The Reupon"},
		{"minor word with attached punctuation", "Dermstrang", "durm of, strang", "Durm of, Strang"},
		// A one-word span is all capitalised whether it is a name or a
		// sentence opener; the overlay cannot tell them apart, so a split
		// sentence-initial word title-cases its non-minor words. Intended: it
		// is right for names ("Durm Strang"), and decide applies far more
		// proper-noun splits than word splits.
		{"sentence-initial word split in two (intended)", "Their", "they are", "They Are"},
		{"only the first span word capitalised", "Morgan le", "morgana le fay", "Morgana le fay"},
		{"first span word lowercase: unchanged", "an Creature", "and kreacher came", "and kreacher came"},

		// Text around the words.
		{"separators survive verbatim", "Callie Callender", "keli  carender", "Keli  Carender"},
		{"leading punctuation is skipped", "'Tis", "'tis", "'Tis"},
		{"non-ASCII capital", "Ørstad", "ørsted", "Ørsted"},
		{"accented capital", "Émile", "emil", "Emil"},
		{"empty correction is returned unchanged", "Dermstrang", "", ""},
		{"whitespace-only correction is returned unchanged", "Dermstrang", "  ", "  "},
		{"no letters in the correction", "Dermstrang", "42", "42"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Recase(tt.span, tt.correction); got != tt.want {
				t.Errorf("Recase(%q, %q) = %q, want %q", tt.span, tt.correction, got, tt.want)
			}
		})
	}
}

// TestRecaseIsIdempotent: replaying an already-recased correction (it now has
// a capital) changes nothing, so a correction recorded from applied text can
// never drift on a later rebuild.
func TestRecaseIsIdempotent(t *testing.T) {
	for _, c := range [][2]string{
		{"Bene Jessarit", "bene gesserit"},
		{"PAR receptors", "ppar receptors"},
		{"Dur-Grimst-Injitum", "durgrimst inge itum"},
	} {
		once := Recase(c[0], c[1])
		if twice := Recase(c[0], once); twice != once {
			t.Errorf("Recase(%q, %q) = %q, then %q", c[0], once, once, twice)
		}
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
