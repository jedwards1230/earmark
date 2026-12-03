package lexicon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/metaprovider"
	"github.com/jedwards1230/earmark/internal/recipe"
)

func TestRequestNormalize(t *testing.T) {
	tests := []struct {
		name    string
		in      Request
		want    Request
		wantErr bool
	}{
		{
			name: "trims, collapses, dedupes",
			in: Request{
				BookDir: " /b/Worm ", Title: "  The  Worm\nOuroboros ",
				Authors: []string{" E. R. Eddison ", "", "e. r. eddison"},
				Series:  " Zimiamvia ", SeriesPosition: " 0 ",
				Chapters: []string{"The Vision", " the vision ", ""},
				Hints:    []string{"  Demonland is a place  "},
			},
			want: Request{
				BookDir: "/b/Worm", Title: "The Worm Ouroboros", Authors: []string{"E. R. Eddison"},
				Series: "Zimiamvia", SeriesPosition: "0", Chapters: []string{"The Vision"},
				Hints: []string{"Demonland is a place"},
			},
		},
		{
			name: "series position without a series is dropped",
			in:   Request{Title: "T", SeriesPosition: "3"},
			want: Request{Title: "T"},
		},
		{
			name: "description keeps lines, drops blanks",
			in:   Request{Title: "T", Description: "First  line.\n\n  Second\tline. "},
			want: Request{Title: "T", Description: "First line.\nSecond line."},
		},
		{name: "no title", in: Request{Title: "   ", Authors: []string{"A"}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.in.Normalize()
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidRequest)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRequestNormalizeCaps(t *testing.T) {
	var chapters, hints []string
	for i := range 300 {
		chapters = append(chapters, "Chapter title "+strings.Repeat("x", i%7)+string(rune('a'+i%26))+strings.Repeat("y", i))
		hints = append(hints, "hint "+strings.Repeat("h", i))
	}
	got, err := Request{
		Title: strings.Repeat("t", 1000), Description: strings.Repeat("word ", 2000),
		Chapters: chapters, Hints: hints,
	}.Normalize()
	require.NoError(t, err)
	assert.LessOrEqual(t, len([]rune(got.Title)), maxTitleRunes)
	assert.LessOrEqual(t, len([]rune(got.Description)), maxDescriptionRunes)
	assert.True(t, strings.HasSuffix(got.Description, "…"), "a cut is marked")
	assert.Len(t, got.Chapters, maxChapters)
	assert.Len(t, got.Hints, maxHints)
	for _, c := range got.Chapters {
		assert.LessOrEqual(t, len([]rune(c)), maxChapterRunes)
	}
}

func TestBuildPrompt(t *testing.T) {
	req := Request{
		Title: "The Worm Ouroboros", Authors: []string{"E. R. Eddison"}, Narrators: []string{"N One", "N Two"},
		Series: "Zimiamvia", SeriesPosition: "0", ASIN: "B000TEST", Description: "Lords of Demonland.",
		Chapters: []string{"The Castle of Lord Juss"}, Hints: []string{"Witchland is a country"},
	}
	t.Run("every section", func(t *testing.T) {
		system, user := BuildPrompt(req, 150, false)
		assert.Equal(t, systemPrompt, system)
		for _, want := range []string{
			"Book: The Worm Ouroboros\n", "Author: E. R. Eddison\n", "Narrator: N One, N Two\n",
			"Series: Zimiamvia, book 0\n", "ASIN: B000TEST\n",
			"\nPublisher's description:\nLords of Demonland.\n",
			"\nChapter titles:\n- The Castle of Lord Juss\n",
			"\nNotes from the person asking:\n- Witchland is a country\n",
			"\nList up to 150 terms.\n",
		} {
			assert.Contains(t, user, want)
		}
		assert.NotContains(t, user, "Search the web")
	})
	t.Run("web search adds the instruction", func(t *testing.T) {
		_, user := BuildPrompt(req, 40, true)
		assert.Contains(t, user, "List up to 40 terms.")
		assert.True(t, strings.HasSuffix(user, userWebSearch))
	})
	t.Run("empty sections are omitted", func(t *testing.T) {
		_, user := BuildPrompt(Request{Title: "T", Series: "S"}, 5, false)
		assert.Equal(t, "Book: T\nSeries: S\n\nList up to 5 terms.\n", user)
	})
}

func TestPromptSHA256(t *testing.T) {
	sha := PromptSHA256()
	assert.Len(t, sha, 64)
	assert.Equal(t, sha, PromptSHA256(), "deterministic")
	parts := append([]string{systemPrompt}, userLayout...)
	assert.NotEqual(t, recipe.PromptSHA256(parts...), sha, "the reply schema is part of the hash")
}

// The schema is strict-mode shaped: every property required, none extra.
func TestResponseSchemaStrictShape(t *testing.T) {
	s := ResponseSchema()
	assert.Equal(t, false, s["additionalProperties"])
	items := s["properties"].(map[string]any)["terms"].(map[string]any)["items"].(map[string]any)
	props := items["properties"].(map[string]any)
	required := items["required"].([]string)
	assert.Len(t, required, len(props))
	for _, r := range required {
		assert.Contains(t, props, r)
	}
	assert.Equal(t, false, items["additionalProperties"])
}

func termJSON(term string) string {
	return `{"term":` + jsonString(term) + `,"kind":"character","aliases":[],"sounds_like":[],"confidence":0.9,"source":"knowledge"}`
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestDecodeTerms(t *testing.T) {
	valid := `{"terms":[{"term":" Lord  Juss ","kind":"character","aliases":["Juss","juss","Lord Juss",""],"sounds_like":["lord just"],"confidence":0.95,"source":"knowledge"},` +
		`{"term":"Demonland","kind":"place","aliases":[],"sounds_like":["demon land"],"confidence":1,"source":"web"},` +
		`{"term":"lord juss","kind":"character","aliases":[],"sounds_like":[],"confidence":0.5,"source":"knowledge"}]}`
	tests := []struct {
		name     string
		content  string
		maxTerms int
		want     []Term
		wantErr  error
	}{
		{
			name: "valid: trimmed, deduped, the term itself dropped from aliases", content: valid, maxTerms: 150,
			want: []Term{
				{Term: "Lord Juss", Kind: "character", Aliases: []string{"Juss"}, SoundsLike: []string{"lord just"}, Confidence: 0.95, Source: "knowledge"},
				{Term: "Demonland", Kind: "place", Aliases: []string{}, SoundsLike: []string{"demon land"}, Confidence: 1, Source: "web"},
			},
		},
		{
			name: "cut to maxTerms in the model's order", content: valid, maxTerms: 1,
			want: []Term{{Term: "Lord Juss", Kind: "character", Aliases: []string{"Juss"}, SoundsLike: []string{"lord just"}, Confidence: 0.95, Source: "knowledge"}},
		},
		{name: "not JSON", content: "Here are the names: Juss, Spitfire", maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "truncated JSON", content: `{"terms":[` + termJSON("Juss"), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "trailing content", content: `{"terms":[` + termJSON("Juss") + `]} and more`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "two objects", content: `{"terms":[]}{"terms":[]}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "unknown top-level field", content: `{"terms":[],"note":"x"}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "unknown term field", content: `{"terms":[{"term":"A","kind":"place","aliases":[],"sounds_like":[],"confidence":1,"source":"web","why":"x"}]}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "no terms array", content: `{}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "terms not an array", content: `{"terms":"Juss"}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "missing field", content: `{"terms":[{"term":"A","kind":"place","aliases":[],"confidence":1,"source":"web"}]}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "unknown kind", content: strings.Replace(`{"terms":[`+termJSON("A")+`]}`, `"character"`, `"deity"`, 1), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "unknown source", content: strings.Replace(`{"terms":[`+termJSON("A")+`]}`, `"knowledge"`, `"guess"`, 1), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "confidence over 1", content: strings.Replace(`{"terms":[`+termJSON("A")+`]}`, `0.9`, `1.5`, 1), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "negative confidence", content: strings.Replace(`{"terms":[`+termJSON("A")+`]}`, `0.9`, `-0.1`, 1), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "empty term", content: `{"terms":[` + termJSON("   ") + `]}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "overlong term", content: `{"terms":[` + termJSON(strings.Repeat("x", 101)) + `]}`, maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "overlong alias", content: strings.Replace(`{"terms":[`+termJSON("A")+`]}`, `"aliases":[]`, `"aliases":[`+jsonString(strings.Repeat("y", 101))+`]`, 1), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "too many sounds_like", content: strings.Replace(`{"terms":[`+termJSON("A")+`]}`, `"sounds_like":[]`, `"sounds_like":["a","b","c","d","e","f"]`, 1), maxTerms: 10, wantErr: ErrInvalidReply},
		{name: "invalid term past the cap still fails", content: `{"terms":[` + termJSON("A") + `,` + termJSON("") + `]}`, maxTerms: 1, wantErr: ErrInvalidReply},
		{name: "no terms", content: `{"terms":[]}`, maxTerms: 10, wantErr: ErrEmptyLexicon},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeTerms(tc.content, tc.maxTerms)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, got, "fail closed: nothing partial")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestGenericChapterTitle(t *testing.T) {
	for title, want := range map[string]bool{
		"Chapter 12":                true,
		"Chapter Twelve":            true,
		"CHAPTER XII.":              true,
		"Part II":                   true,
		"Opening Credits":           true,
		"End Credits":               true,
		"12":                        true,
		"":                          true,
		"Prologue":                  true,
		"Chapter 1: The Vision":     false,
		"The Castle of Lord Juss":   false,
		"Civil War":                 false, // "civil" is not a valid Roman numeral
		"Mix":                       false, // a valid Roman numeral (1009), but not upper-case
		"Liv":                       false,
		"Chapter xii":               false,
		"Chapter 3 — Gorice XII":    false,
		"Kapitel Eins":              false,
		"Book One: The Fellowship":  false,
		"Part Two, Chapter Seventy": true,
	} {
		assert.Equal(t, want, GenericChapterTitle(title), title)
	}
}

func TestRequestFromRecord(t *testing.T) {
	rec := db.BookRecord{
		BookDir: "/b/Worm", ASIN: "B000TEST", Title: "The Worm Ouroboros",
		Author: "E. R. Eddison, A. N. Other", Narrator: "Reader One",
		Series:      []metaprovider.SeriesRef{{Name: "Zimiamvia", Sequence: "0"}, {Name: "Other", Sequence: "9"}},
		Description: `<p>The lords of <b>Demonland</b> &amp; Witchland.</p><script>x()</script>`,
		Chapters: []metaprovider.Chapter{
			{Title: "Opening Credits"}, {Title: "Chapter 1"}, {Title: "The Castle of Lord Juss"},
			{Title: "", RawTitle: "The Red Foliot"},
		},
	}
	got := RequestFromRecord(rec, []string{"hint"})
	assert.Equal(t, "/b/Worm", got.BookDir)
	assert.Equal(t, "B000TEST", got.ASIN)
	assert.Equal(t, []string{"E. R. Eddison", "A. N. Other"}, got.Authors)
	assert.Equal(t, []string{"Reader One"}, got.Narrators)
	assert.Equal(t, "Zimiamvia", got.Series)
	assert.Equal(t, "0", got.SeriesPosition)
	assert.Equal(t, []string{"The Castle of Lord Juss", "The Red Foliot"}, got.Chapters)
	assert.Equal(t, []string{"hint"}, got.Hints)
	norm, err := got.Normalize()
	require.NoError(t, err)
	assert.Equal(t, "The lords of Demonland & Witchland.", norm.Description, "HTML stripped, entities decoded, script dropped")
}

// fakeStore is an in-memory lexicon Store.
type fakeStore struct {
	recs     map[string]db.BookRecord
	asins    map[string][]string
	inserted []db.BookLexiconWrite
	recipes  []recipe.Recipe
	readErr  error
}

func (f *fakeStore) GetBookRecords(_ context.Context, dirs []string) (map[string]db.BookRecord, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := map[string]db.BookRecord{}
	for _, d := range dirs {
		if r, ok := f.recs[d]; ok {
			out[d] = r
		}
	}
	return out, nil
}

func (f *fakeStore) BookDirsForASIN(_ context.Context, asin string) ([]string, error) {
	return f.asins[asin], f.readErr
}

func (f *fakeStore) InsertBookLexicon(_ context.Context, r recipe.Recipe, w db.BookLexiconWrite) (db.BookLexicon, error) {
	f.inserted = append(f.inserted, w)
	f.recipes = append(f.recipes, r)
	return db.BookLexicon{ID: int64(len(f.inserted)), BookDir: w.BookDir, TermCount: w.TermCount, CreatedBy: w.CreatedBy}, nil
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		recs: map[string]db.BookRecord{
			"/b/Worm": {BookDir: "/b/Worm", ASIN: "B1", Title: "The Worm Ouroboros", Author: "E. R. Eddison"},
			"/b/Dup1": {BookDir: "/b/Dup1", ASIN: "B2", Title: "Dup"},
		},
		asins: map[string][]string{"B1": {"/b/Worm"}, "B2": {"/b/Dup1", "/b/Dup2"}},
	}
}

func TestLoadBook(t *testing.T) {
	s := newFakeStore()
	tests := []struct {
		name, dir, asin string
		wantDir         string
		wantErr         error
	}{
		{name: "by dir", dir: "/b/Worm", wantDir: "/b/Worm"},
		{name: "by asin", asin: "B1", wantDir: "/b/Worm"},
		{name: "unknown dir", dir: "/b/None", wantErr: ErrBookNotFound},
		{name: "unknown asin", asin: "B9", wantErr: ErrBookNotFound},
		{name: "ambiguous asin", asin: "B2", wantErr: ErrAmbiguousASIN},
		{name: "both", dir: "/b/Worm", asin: "B1", wantErr: ErrInvalidRequest},
		{name: "neither", wantErr: ErrInvalidRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := LoadBook(context.Background(), s, tc.dir, tc.asin)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantDir, rec.BookDir)
		})
	}
	var amb *AmbiguousASINError
	_, err := LoadBook(context.Background(), s, "", "B2")
	require.ErrorAs(t, err, &amb)
	assert.Equal(t, []string{"/b/Dup1", "/b/Dup2"}, amb.Dirs)
}

// stubProvider answers with a fixed lexicon or error and records the request.
type stubProvider struct {
	lex  Lexicon
	err  error
	got  []Request
	call int
}

func (p *stubProvider) Generate(_ context.Context, req Request) (Lexicon, error) {
	p.call++
	p.got = append(p.got, req)
	return p.lex, p.err
}

func stubLexicon() Lexicon {
	return Lexicon{
		Terms:    []Term{{Term: "Juss", Kind: KindCharacter, Aliases: []string{}, SoundsLike: []string{"just"}, Confidence: 0.9, Source: SourceKnowledge}},
		Provider: "stub", ModelAlias: "m", ModelResolved: "m-2026", PromptVersion: PromptVersion, PromptSHA256: PromptSHA256(),
		Recipe: recipe.Recipe{Step: recipe.StepLexicon, StepVersion: StepVersion, CodeVersion: "test", ModelAlias: "m"},
	}
}

func TestGenerateForBook(t *testing.T) {
	ctx := context.Background()
	t.Run("dry run stores nothing", func(t *testing.T) {
		s, p := newFakeStore(), &stubProvider{lex: stubLexicon()}
		res, err := GenerateForBook(ctx, s, p, GenerateOptions{ASIN: "B1", DryRun: true, CreatedBy: "cli:x"})
		require.NoError(t, err)
		assert.Nil(t, res.Stored)
		assert.Empty(t, s.inserted)
		assert.Len(t, res.RecipeID, 64)
		require.Len(t, p.got, 1)
		assert.Equal(t, "The Worm Ouroboros", p.got[0].Title)
		assert.Equal(t, []string{"E. R. Eddison"}, p.got[0].Authors)
	})
	t.Run("stores the lexicon with its recipe", func(t *testing.T) {
		s, p := newFakeStore(), &stubProvider{lex: stubLexicon()}
		res, err := GenerateForBook(ctx, s, p, GenerateOptions{BookDir: "/b/Worm", Hints: []string{"h"}, CreatedBy: "api"})
		require.NoError(t, err)
		require.NotNil(t, res.Stored)
		require.Len(t, s.inserted, 1)
		w := s.inserted[0]
		assert.Equal(t, "/b/Worm", w.BookDir)
		assert.Equal(t, "B1", w.ASIN)
		assert.Equal(t, "stub", w.Provider)
		assert.Equal(t, "m-2026", w.ModelResolved)
		assert.Equal(t, 1, w.TermCount)
		assert.Equal(t, "api", w.CreatedBy)
		assert.JSONEq(t, `[{"term":"Juss","kind":"character","aliases":[],"sounds_like":["just"],"confidence":0.9,"source":"knowledge"}]`, string(w.Terms))
		assert.Equal(t, recipe.StepLexicon, s.recipes[0].Step)
		assert.Equal(t, []string{"h"}, p.got[0].Hints)
	})
	t.Run("a provider failure stores nothing", func(t *testing.T) {
		s, p := newFakeStore(), &stubProvider{err: ErrInvalidReply}
		_, err := GenerateForBook(ctx, s, p, GenerateOptions{BookDir: "/b/Worm", CreatedBy: "api"})
		require.ErrorIs(t, err, ErrInvalidReply)
		assert.Empty(t, s.inserted)
	})
	t.Run("an unknown book never calls the provider", func(t *testing.T) {
		s, p := newFakeStore(), &stubProvider{lex: stubLexicon()}
		_, err := GenerateForBook(ctx, s, p, GenerateOptions{BookDir: "/b/None", CreatedBy: "api"})
		require.ErrorIs(t, err, ErrBookNotFound)
		assert.Zero(t, p.call)
	})
	t.Run("a read error is returned", func(t *testing.T) {
		s := newFakeStore()
		s.readErr = errors.New("db down")
		_, err := GenerateForBook(ctx, s, &stubProvider{}, GenerateOptions{BookDir: "/b/Worm", CreatedBy: "api"})
		require.ErrorContains(t, err, "db down")
	})
}
