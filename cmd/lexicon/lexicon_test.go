package lexicon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	lex "github.com/jedwards1230/earmark/internal/lexicon"
	"github.com/jedwards1230/earmark/internal/recipe"
)

const fakeReply = `{"terms":[{"term":"Lord Juss","kind":"character","aliases":["Juss","Juss (the lord)"],"sounds_like":["lord just"],"confidence":0.95,"source":"knowledge"}]}`

// fakeLiteLLM serves /v1/chat/completions and records the last body and
// Authorization header.
func fakeLiteLLM(t *testing.T) (*httptest.Server, *map[string]any, *string) {
	t.Helper()
	var body map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "anthropic/claude-test-20261101",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": fakeReply}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 900, "completion_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &body, &auth
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func baseDraft(url string) draftFlags {
	return draftFlags{
		title: "The Worm Ouroboros", authors: []string{"E. R. Eddison"},
		endpointURL: url + "/v1", model: "anthropic/claude-test",
		searchContextSize: lex.DefaultSearchContextSize, maxTerms: lex.DefaultMaxTerms, maxTokens: lex.DefaultMaxTokens,
		timeout: 5 * time.Second, retries: 0,
	}
}

// draft needs no DATABASE_URL and no registry: flags + the key's env var.
func TestDraftNeedsNoDatabase(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("AI_ENDPOINTS", "")
	t.Setenv("AI_ROLES", "")
	t.Setenv("BENCH_LITELLM_KEY", "sk-bench")
	srv, body, auth := fakeLiteLLM(t)

	f := baseDraft(srv.URL)
	f.apiKeyEnv = "BENCH_LITELLM_KEY"
	f.series, f.seriesPosition, f.asin = "Zimiamvia", "0", "B000TEST"
	f.narrators = []string{"Reader One"}
	f.descriptionFile = writeFile(t, "desc.html", `<p>The lords of <b>Demonland</b> &amp; the king of Witchland.</p>`)
	f.chaptersFile = writeFile(t, "chapters.txt", "Opening Credits\nChapter 1\nThe Castle of Lord Juss\n\nChapter II\nThe Red Foliot\n")
	f.hints = []string{"Demonland is a country"}
	f.webSearch = true

	var out bytes.Buffer
	require.NoError(t, Draft(context.Background(), &out, strings.NewReader(""), f))

	assert.Equal(t, "Bearer sk-bench", *auth)
	b := *body
	assert.Equal(t, "anthropic/claude-test", b["model"])
	assert.Equal(t, map[string]any{"search_context_size": "medium"}, b["web_search_options"])
	user := b["messages"].([]any)[1].(map[string]any)["content"].(string)
	for _, want := range []string{
		"Book: The Worm Ouroboros\n", "Author: E. R. Eddison\n", "Narrator: Reader One\n", "Series: Zimiamvia, book 0\n",
		"ASIN: B000TEST\n", "The lords of Demonland & the king of Witchland.",
		"Chapter titles:\n- The Castle of Lord Juss\n- The Red Foliot\n", "- Demonland is a country\n", "Search the web",
	} {
		assert.Contains(t, user, want)
	}
	assert.NotContains(t, user, "Opening Credits")
	assert.NotContains(t, user, "<b>")

	var got map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, false, got["stored"])
	assert.Nil(t, got["id"])
	assert.Equal(t, "The Worm Ouroboros", got["title"])
	assert.Equal(t, "litellm", got["provider"])
	assert.Equal(t, "anthropic/claude-test-20261101", got["model_resolved"])
	assert.Equal(t, true, got["web_search"])
	assert.Len(t, got["recipe_id"], 64)
	terms := got["terms"].([]any)
	require.Len(t, terms, 1)
	assert.Equal(t, "Lord Juss", terms[0].(map[string]any)["term"])
	assert.Equal(t, map[string]any{"terms": float64(0), "variants": float64(1)}, got["dropped"], "the alias with parentheses is dropped")
	assert.Equal(t, []any{"Lord Juss", "Juss"}, got["asr_terms"])
}

func TestDraftDescriptionFromStdin(t *testing.T) {
	srv, body, _ := fakeLiteLLM(t)
	f := baseDraft(srv.URL)
	f.descriptionFile = "-"
	var out bytes.Buffer
	require.NoError(t, Draft(context.Background(), &out, strings.NewReader("A tale of <i>Mercury</i>."), f))
	user := (*body)["messages"].([]any)[1].(map[string]any)["content"].(string)
	assert.Contains(t, user, "A tale of Mercury .")
	assert.NotContains(t, (*body), "web_search_options", "off unless --web-search")
}

func TestDraftErrors(t *testing.T) {
	srv, _, _ := fakeLiteLLM(t)
	t.Setenv("EMPTY_KEY", "")
	for name, mod := range map[string]func(*draftFlags){
		"no author":        func(f *draftFlags) { f.authors = nil },
		"no title":         func(f *draftFlags) { f.title = " " },
		"unset key var":    func(f *draftFlags) { f.apiKeyEnv = "EMPTY_KEY" },
		"missing file":     func(f *draftFlags) { f.descriptionFile = "/nonexistent/desc.html" },
		"both on stdin":    func(f *draftFlags) { f.descriptionFile, f.chaptersFile = "-", "-" },
		"bad max terms":    func(f *draftFlags) { f.maxTerms = 0 },
		"bad context":      func(f *draftFlags) { f.webSearch, f.searchContextSize = true, "huge" },
		"bad scheme":       func(f *draftFlags) { f.endpointURL = "ftp://x" },
		"negative retries": func(f *draftFlags) { f.retries = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			f := baseDraft(srv.URL)
			mod(&f)
			var out bytes.Buffer
			require.Error(t, Draft(context.Background(), &out, strings.NewReader(""), f))
			assert.Empty(t, out.String(), "nothing printed on error")
		})
	}
}

func TestBookTarget(t *testing.T) {
	d, a := bookTarget(" /books/E.R. Eddison/The Worm Ouroboros ")
	assert.Equal(t, "/books/E.R. Eddison/The Worm Ouroboros", d)
	assert.Empty(t, a)
	d, a = bookTarget("B0029Z9OBM")
	assert.Empty(t, d)
	assert.Equal(t, "B0029Z9OBM", a)
}

// genStore is an in-memory lexicon.Store.
type genStore struct {
	inserted []db.BookLexiconWrite
}

func (s *genStore) GetBookRecords(_ context.Context, dirs []string) (map[string]db.BookRecord, error) {
	out := map[string]db.BookRecord{}
	for _, d := range dirs {
		if d == "/b/Worm" {
			out[d] = db.BookRecord{BookDir: d, ASIN: "B1", Title: "The Worm Ouroboros", Author: "E. R. Eddison"}
		}
	}
	return out, nil
}

func (s *genStore) BookDirsForASIN(_ context.Context, asin string) ([]string, error) {
	if asin == "B1" {
		return []string{"/b/Worm"}, nil
	}
	return nil, nil
}

func (s *genStore) InsertBookLexicon(_ context.Context, _ recipe.Recipe, w db.BookLexiconWrite) (db.BookLexicon, error) {
	s.inserted = append(s.inserted, w)
	return db.BookLexicon{ID: 7, BookDir: w.BookDir, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), CreatedBy: w.CreatedBy}, nil
}

func TestGenerate(t *testing.T) {
	srv, _, _ := fakeLiteLLM(t)
	p, err := lex.NewLiteLLM(lex.LiteLLMConfig{BaseURL: srv.URL + "/v1", Model: "m", Policy: lex.DefaultPolicy()})
	require.NoError(t, err)

	t.Run("dry run by default", func(t *testing.T) {
		s := &genStore{}
		var out bytes.Buffer
		require.NoError(t, Generate(context.Background(), &out, s, p, generateFlags{book: "B1"}, "cli:test", nil))
		assert.Empty(t, s.inserted)
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, false, got["stored"])
		assert.Equal(t, "/b/Worm", got["book_dir"])
	})
	t.Run("--yes stores", func(t *testing.T) {
		s := &genStore{}
		var out bytes.Buffer
		require.NoError(t, Generate(context.Background(), &out, s, p, generateFlags{book: "/b/Worm", yes: true}, "cli:test", nil))
		require.Len(t, s.inserted, 1)
		assert.Equal(t, "cli:test", s.inserted[0].CreatedBy)
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, true, got["stored"])
		assert.EqualValues(t, 7, got["id"])
		assert.Equal(t, "cli:test", got["created_by"])
	})
	t.Run("unknown book", func(t *testing.T) {
		err := Generate(context.Background(), &bytes.Buffer{}, &genStore{}, p, generateFlags{book: "/b/None", yes: true}, "cli:test", nil)
		require.ErrorIs(t, err, lex.ErrBookNotFound)
	})
}

func TestValidateGenerate(t *testing.T) {
	require.NoError(t, validateGenerate(generateFlags{book: "B1", retries: 2}))
	require.Error(t, validateGenerate(generateFlags{book: " "}))
	require.Error(t, validateGenerate(generateFlags{book: "B1", maxTerms: 501}))
	require.Error(t, validateGenerate(generateFlags{book: "B1", retries: -1}))
}

// settingsStub serves fixed model_settings rows.
type settingsStub []db.ModelSetting

func (s settingsStub) ListModelSettings(context.Context) ([]db.ModelSetting, error) { return s, nil }

// A per-run --model swaps the model, not the setting's request knobs.
func TestResolveGenerateStepKeepsRunParams(t *testing.T) {
	base := &config.Config{
		AIEndpoints: []config.AIEndpoint{
			{ID: "embed", Type: config.AIEndpointTypeEmbeddings, BaseURL: "http://e/v1", Model: "nomic"},
			{ID: "lex", Type: config.AIEndpointTypeChat, BaseURL: "http://litellm:4000/v1", Model: "m0"},
		},
		AIRoles: &config.AIRoles{Embeddings: "embed", Lexicon: "lex"},
		Models:  &config.ModelRegistry{Steps: map[string]config.ModelPin{}},
	}
	rows := settingsStub{{Step: recipe.StepLexicon, EndpointID: "lex", Model: "m1", ExpectedModel: "m1-2026",
		Params: map[string]any{"web_search": true, "web_search_context_size": "high", "max_terms": 40.0, "reasoning_effort": "low"}}}
	ctx := context.Background()

	t.Run("the setting alone", func(t *testing.T) {
		eff, err := resolveGenerateStep(ctx, rows, base, "", "")
		require.NoError(t, err)
		p, err := lex.FromConfig(eff, lex.RunOptions{})
		require.NoError(t, err)
		assert.Equal(t, "m1", p.Model())
		assert.True(t, p.WebSearch())
		assert.Equal(t, 40, p.MaxTerms())
	})
	t.Run("--model keeps web_search, its context size and max_terms", func(t *testing.T) {
		eff, err := resolveGenerateStep(ctx, rows, base, "", "m2")
		require.NoError(t, err)
		pin := eff.ModelPin(recipe.StepLexicon)
		assert.Equal(t, map[string]any{"web_search": true, "web_search_context_size": "high", "max_terms": 40.0}, pin.Params,
			"the model's own knobs (reasoning_effort) and pins do not carry to another model")
		assert.Empty(t, pin.ExpectedModel)
		p, err := lex.FromConfig(eff, lex.RunOptions{})
		require.NoError(t, err)
		assert.Equal(t, "m2", p.Model())
		assert.True(t, p.WebSearch())
		assert.Equal(t, 40, p.MaxTerms())
		assert.Equal(t, "high", p.Recipe().Params["web_search_options"].(map[string]any)["search_context_size"])
	})
	t.Run("run flags still outrank the carried knobs", func(t *testing.T) {
		eff, err := resolveGenerateStep(ctx, rows, base, "", "m2")
		require.NoError(t, err)
		off := false
		p, err := lex.FromConfig(eff, lex.RunOptions{WebSearch: &off, MaxTerms: 10})
		require.NoError(t, err)
		assert.False(t, p.WebSearch())
		assert.Equal(t, 10, p.MaxTerms())
	})
	t.Run("the same model keeps the whole pin", func(t *testing.T) {
		eff, err := resolveGenerateStep(ctx, rows, base, "", "m1")
		require.NoError(t, err)
		assert.Equal(t, "m1-2026", eff.ModelPin(recipe.StepLexicon).ExpectedModel)
		assert.Equal(t, "low", eff.ModelPin(recipe.StepLexicon).Params["reasoning_effort"])
	})
	t.Run("the base config is not modified", func(t *testing.T) {
		_, err := resolveGenerateStep(ctx, rows, base, "", "m2")
		require.NoError(t, err)
		assert.Empty(t, base.ModelPin(recipe.StepLexicon).Params)
	})
}

// coverageStub serves a fixed coverage and records the read.
type coverageStub struct {
	c        db.LexiconCoverage
	err      error
	gotBook  string
	gotLimit int
}

func (s *coverageStub) LexiconCoverage(_ context.Context, bookDir string, limit int) (db.LexiconCoverage, error) {
	s.gotBook, s.gotLimit = bookDir, limit
	return s.c, s.err
}

func TestStatus(t *testing.T) {
	id := int64(4)
	failedAt := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	cov := db.LexiconCoverage{
		RunnerApplies: true,
		Books:         5, WithLexicon: 2, NoLexicon: 2, RedoBooks: 1, RedoTranscripts: 22, FailedBooks: 1, NeedingWork: 3,
		List: []db.LexiconBook{
			{BookDir: "/b/Noise", Status: db.LexiconFailed, Transcripts: 1, FailedAt: &failedAt, FailureClass: "invalid_reply"},
			{BookDir: "/b/Three-Body", Status: db.LexiconMissing, Transcripts: 14},
			{BookDir: "/b/Dune", Status: db.LexiconRedo, Transcripts: 22, Stale: 22, LexiconID: &id},
		},
	}
	t.Run("text lists the books needing work with their reason", func(t *testing.T) {
		s := &coverageStub{c: cov}
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, s, true, "lexicon: litellm-judge", statusFlags{limit: 50}))
		assert.Equal(t, "", s.gotBook)
		assert.Equal(t, 50, s.gotLimit)
		txt := out.String()
		for _, want := range []string{
			"lexicon step: enabled (lexicon: litellm-judge)",
			"books 5 · with a lexicon 2 · no lexicon 2 · redo 1 books (22 transcripts) · newest generation failed 1",
			"newest generation failed (invalid_reply) 2026-12-02T10:00:00Z",
			"transcribed without a lexicon; none stored",
			"22 of 22 transcripts not made with lexicon #4",
			"/b/Dune",
			"asr runner: applies lexicons",
		} {
			assert.Contains(t, txt, want)
		}
		assert.NotContains(t, txt, "--limit for more")
	})
	t.Run("no runner applies lexicons: not applied, never invited to requeue", func(t *testing.T) {
		gated := db.LexiconCoverage{Books: 2, WithLexicon: 1, NoLexicon: 1, NotAppliedBooks: 1, NeedingWork: 1,
			List: []db.LexiconBook{{BookDir: "/b/Three-Body", Status: db.LexiconMissing, Transcripts: 14}}}
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: gated}, true, "x", statusFlags{limit: 50}))
		txt := out.String()
		assert.Contains(t, txt, "redo 0 books (0 transcripts)")
		assert.Contains(t, txt, "asr runner: none applies lexicons (ASR_BIASING_ENABLED off) · not applied 1 books")
		assert.NotContains(t, txt, "/b/Dune")

		dune := db.LexiconCoverage{Books: 1, WithLexicon: 1, NotAppliedBooks: 1,
			List: []db.LexiconBook{{BookDir: "/b/Dune", Status: db.LexiconNotApplied, Transcripts: 22, Stale: 22, LexiconID: &id}}}
		out.Reset()
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: dune}, true, "x", statusFlags{book: "/b/Dune", limit: 50}))
		assert.Contains(t, out.String(), "not_applied")
		assert.Contains(t, out.String(), "22 of 22 transcripts not made with lexicon #4; no runner applies lexicons yet")
	})
	t.Run("disabled shows, not vanishes", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: db.LexiconCoverage{List: []db.LexiconBook{}}}, false, "off: no lexicon endpoint", statusFlags{limit: 50}))
		assert.Contains(t, out.String(), "lexicon step: DISABLED (off: no lexicon endpoint)")
	})
	t.Run("json", func(t *testing.T) {
		s := &coverageStub{c: cov}
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, s, false, "off", statusFlags{book: " /b/Dune ", json: true, limit: 3}))
		assert.Equal(t, "/b/Dune", s.gotBook)
		var got map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &got))
		assert.Equal(t, false, got["enabled"])
		assert.EqualValues(t, 22, got["redo_transcripts"])
		assert.EqualValues(t, 1, got["failed_books"])
		books := got["books_needing_work"].([]any)
		require.Len(t, books, 3)
		assert.Equal(t, "redo", books[2].(map[string]any)["status"])
		assert.EqualValues(t, 4, books[2].(map[string]any)["lexicon_id"])
	})
	t.Run("a full page that is the whole worklist says nothing more", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: cov}, true, "x", statusFlags{limit: 3}))
		assert.NotContains(t, out.String(), "--limit for more", "3 listed of 3 needing work: nothing was cut")
	})
	t.Run("a cut list says so, with the total", func(t *testing.T) {
		cut := cov
		cut.NeedingWork = 9
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: cut}, true, "x", statusFlags{limit: 3}))
		assert.Contains(t, out.String(), "(the first 3 of 9 books needing work listed; --limit for more)")
	})
	t.Run("--book with --limit 0: the counts, not 'nothing for this book'", func(t *testing.T) {
		one := db.LexiconCoverage{Books: 1, WithLexicon: 1, RedoBooks: 1, RedoTranscripts: 22, NeedingWork: 1, List: []db.LexiconBook{}}
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: one}, true, "x", statusFlags{book: "/b/Dune", limit: 0}))
		assert.Contains(t, out.String(), "books 1 · with a lexicon 1")
		assert.NotContains(t, out.String(), "no transcripts, lexicon or failure")
		assert.NotContains(t, out.String(), "--limit for more")
	})
	t.Run("--book naming nothing says so", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: db.LexiconCoverage{List: []db.LexiconBook{}}}, true, "x", statusFlags{book: "/b/None", limit: 50}))
		assert.Contains(t, out.String(), "no transcripts, lexicon or failure for this book")
	})
	t.Run("--limit 0 on the library prints the counts only", func(t *testing.T) {
		all := cov
		all.List = []db.LexiconBook{}
		var out bytes.Buffer
		require.NoError(t, Status(context.Background(), &out, &coverageStub{c: all}, true, "x", statusFlags{limit: 0}))
		assert.NotContains(t, out.String(), "--limit for more", "never 'the first 0 of N'")
		assert.NotContains(t, out.String(), "STATUS")
	})
	t.Run("a read error is returned", func(t *testing.T) {
		err := Status(context.Background(), &bytes.Buffer{}, &coverageStub{err: errors.New("db down")}, true, "x", statusFlags{limit: 1})
		require.ErrorContains(t, err, "db down")
	})
	require.Error(t, validateStatus(statusFlags{limit: -1, timeout: time.Second}))
	require.Error(t, validateStatus(statusFlags{limit: db.MaxLexiconCoverageBooks + 1, timeout: time.Second}))
	require.Error(t, validateStatus(statusFlags{limit: 1}))
	require.NoError(t, validateStatus(statusFlags{limit: 0, timeout: time.Second}))
}
