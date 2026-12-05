package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/eval"
	"github.com/jedwards1230/earmark/internal/lexicon"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// fakeLexiconDB is a SimpleMockDB that also keeps book records and lexicons.
type fakeLexiconDB struct {
	*SimpleMockDB
	mu       sync.Mutex
	recs     map[string]db.BookRecord
	asins    map[string][]string
	rows     []db.BookLexicon
	recipes  []recipe.Recipe
	readErr  error
	asked    [][2]string
	writeErr error
	events   []db.PipelineEvent
	coverage *db.LexiconCoverage
	covErr   error
}

func (f *fakeLexiconDB) AppendEvent(_ context.Context, e db.PipelineEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
	return nil
}

func (f *fakeLexiconDB) LexiconCoverage(context.Context, string, int) (db.LexiconCoverage, error) {
	if f.covErr != nil {
		return db.LexiconCoverage{}, f.covErr
	}
	if f.coverage == nil {
		return db.LexiconCoverage{List: []db.LexiconBook{}}, nil
	}
	return *f.coverage, nil
}

var (
	_ lexiconStore         = (*fakeLexiconDB)(nil)
	_ lexiconCoverageStore = (*fakeLexiconDB)(nil)
	_ db.EventAppender     = (*fakeLexiconDB)(nil)
)

func newFakeLexiconDB() *fakeLexiconDB {
	return &fakeLexiconDB{
		SimpleMockDB: &SimpleMockDB{},
		recs: map[string]db.BookRecord{
			"/b/Worm": {BookDir: "/b/Worm", ASIN: "B1", Title: "The Worm Ouroboros", Author: "E. R. Eddison"},
		},
		asins: map[string][]string{"B1": {"/b/Worm"}, "B2": {"/b/A", "/b/B"}},
	}
}

func (f *fakeLexiconDB) GetBookRecords(_ context.Context, dirs []string) (map[string]db.BookRecord, error) {
	out := map[string]db.BookRecord{}
	for _, d := range dirs {
		if r, ok := f.recs[d]; ok {
			out[d] = r
		}
	}
	return out, nil
}

func (f *fakeLexiconDB) BookDirsForASIN(_ context.Context, asin string) ([]string, error) {
	return f.asins[asin], nil
}

func (f *fakeLexiconDB) InsertBookLexicon(_ context.Context, r recipe.Recipe, w db.BookLexiconWrite) (db.BookLexicon, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return db.BookLexicon{}, f.writeErr
	}
	id, _ := r.ID()
	row := db.BookLexicon{
		ID: int64(len(f.rows) + 1), BookDir: w.BookDir, ASIN: w.ASIN, RecipeID: id, Provider: w.Provider,
		ModelAlias: w.ModelAlias, ModelResolved: w.ModelResolved, WebSearch: w.WebSearch,
		PromptVersion: r.PromptVersion, PromptSHA256: r.PromptSHA256, Terms: w.Terms, TermCount: w.TermCount,
		CreatedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), CreatedBy: w.CreatedBy,
		DroppedTerms: w.DroppedTerms, DroppedVariants: w.DroppedVariants,
	}
	f.rows = append(f.rows, row)
	f.recipes = append(f.recipes, r)
	return row, nil
}

func (f *fakeLexiconDB) CurrentBookLexicon(_ context.Context, bookDir, asin string) (db.BookLexicon, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, [2]string{bookDir, asin})
	if f.readErr != nil {
		return db.BookLexicon{}, f.readErr
	}
	for i := len(f.rows) - 1; i >= 0; i-- {
		r := f.rows[i]
		if (bookDir != "" && r.BookDir == bookDir) || (asin != "" && r.ASIN == asin) {
			return r, nil
		}
	}
	return db.BookLexicon{}, db.ErrBookLexiconNotFound
}

// stubLexProvider answers with a fixed lexicon or error.
type stubLexProvider struct {
	lex     lexicon.Lexicon
	err     error
	block   chan struct{} // when set, Generate waits for it
	started chan struct{}
}

func (p *stubLexProvider) Generate(ctx context.Context, _ lexicon.Request) (lexicon.Lexicon, error) {
	if p.started != nil {
		close(p.started)
	}
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return lexicon.Lexicon{}, ctx.Err()
		}
	}
	return p.lex, p.err
}

func goodLexicon() lexicon.Lexicon {
	return lexicon.Lexicon{
		Terms: []lexicon.Term{{Term: "Lord Juss", Kind: "character", Aliases: []string{"Juss"}, SoundsLike: []string{"lord just"},
			Confidence: 0.95, Source: "knowledge"}},
		Dropped:  lexicon.Dropped{Terms: 1, Variants: 2},
		Provider: "litellm", ModelAlias: "anthropic/x", ModelResolved: "anthropic/x-2026", WebSearch: true,
		PromptVersion: lexicon.PromptVersion, PromptSHA256: lexicon.PromptSHA256(),
		Recipe: recipe.Recipe{Step: recipe.StepLexicon, StepVersion: lexicon.StepVersion, CodeVersion: "test", ModelAlias: "anthropic/x",
			PromptVersion: lexicon.PromptVersion, PromptSHA256: lexicon.PromptSHA256()},
	}
}

// lexiconServer is a server with a control token whose provider builder is
// build (recording the web-search override it was given).
func lexiconServer(store DBInterface, token string, build lexiconProviderFunc) *MCPServer {
	s := NewMCPServer(store, &config.Config{ControlAPIToken: token})
	s.lexicon.provider = build
	return s
}

func fixedProvider(p lexicon.Provider, gotWeb **bool) lexiconProviderFunc {
	return func(_ context.Context, ws *bool) (lexicon.Provider, error) {
		if gotWeb != nil {
			*gotWeb = ws
		}
		return p, nil
	}
}

func doLexicon(t *testing.T, h http.Handler, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestAPILexiconPostAuth(t *testing.T) {
	store := newFakeLexiconDB()
	p := &stubLexProvider{lex: goodLexicon()}
	t.Run("fails closed without a configured token", func(t *testing.T) {
		h := lexiconServer(store, "", fixedProvider(p, nil)).buildMux()
		w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", "anything", `{"book_dir":"/b/Worm"}`)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})
	t.Run("wrong token", func(t *testing.T) {
		h := lexiconServer(store, testToken, fixedProvider(p, nil)).buildMux()
		w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", "nope", `{"book_dir":"/b/Worm"}`)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		w = doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", "", `{"book_dir":"/b/Worm"}`)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
	assert.Empty(t, store.rows, "no generation without auth")
}

func TestAPILexiconPost(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		provider   lexicon.Provider
		buildErr   error
		wantCode   int
		wantStored int
		wantErr    string
	}{
		{name: "dry run stores nothing", body: `{"book_dir":"/b/Worm","dry_run":true}`, provider: &stubLexProvider{lex: goodLexicon()}, wantCode: 200},
		{name: "stores by book_dir", body: `{"book_dir":"/b/Worm"}`, provider: &stubLexProvider{lex: goodLexicon()}, wantCode: 201, wantStored: 1},
		{name: "stores by asin", body: `{"asin":"B1","web_search":true,"hints":["h"]}`, provider: &stubLexProvider{lex: goodLexicon()}, wantCode: 201, wantStored: 1},
		{name: "neither", body: `{"dry_run":true}`, wantCode: 400, wantErr: "exactly one"},
		{name: "both", body: `{"book_dir":"/b/Worm","asin":"B1"}`, wantCode: 400, wantErr: "exactly one"},
		{name: "unknown field", body: `{"book_dir":"/b/Worm","model":"x"}`, wantCode: 400},
		{name: "malformed", body: `{"book_dir":`, wantCode: 400},
		{name: "unknown book", body: `{"book_dir":"/b/None"}`, provider: &stubLexProvider{lex: goodLexicon()}, wantCode: 404},
		{name: "ambiguous asin", body: `{"asin":"B2"}`, provider: &stubLexProvider{lex: goodLexicon()}, wantCode: 409, wantErr: "/b/A, /b/B"},
		{name: "not configured", body: `{"book_dir":"/b/Worm"}`, buildErr: lexicon.ErrNotConfigured, wantCode: 503, wantErr: "AI_ROLES.lexicon"},
		{name: "invalid reply", body: `{"book_dir":"/b/Worm"}`, provider: &stubLexProvider{err: lexicon.ErrInvalidReply}, wantCode: 502, wantErr: "invalid_reply"},
		{name: "empty", body: `{"book_dir":"/b/Worm"}`, provider: &stubLexProvider{err: lexicon.ErrEmptyLexicon}, wantCode: 502},
		{name: "truncated", body: `{"book_dir":"/b/Worm"}`, provider: &stubLexProvider{err: eval.ErrTruncatedResponse}, wantCode: 502, wantErr: "max_tokens"},
		{name: "upstream status, body not echoed", body: `{"book_dir":"/b/Worm"}`, provider: &stubLexProvider{err: &eval.StatusError{Code: 401, Body: "secret echo"}}, wantCode: 502, wantErr: "answered 401"},
		{name: "timeout", body: `{"book_dir":"/b/Worm"}`, provider: &stubLexProvider{err: context.DeadlineExceeded}, wantCode: 504},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeLexiconDB()
			var gotWeb *bool
			build := fixedProvider(tc.provider, &gotWeb)
			if tc.buildErr != nil {
				build = func(context.Context, *bool) (lexicon.Provider, error) { return nil, tc.buildErr }
			}
			h := lexiconServer(store, testToken, build).buildMux()
			w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, tc.body)
			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			assert.Len(t, store.rows, tc.wantStored)
			if tc.wantErr != "" {
				assert.Contains(t, w.Body.String(), tc.wantErr)
			}
			assert.NotContains(t, w.Body.String(), "secret echo")
			if w.Code >= 300 {
				return
			}
			var got apiLexicon
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, "/b/Worm", got.BookDir)
			require.NotNil(t, got.ASIN)
			assert.Equal(t, "B1", *got.ASIN)
			assert.Equal(t, 1, got.TermCount)
			assert.Equal(t, "Lord Juss", got.Terms[0].Term)
			assert.Equal(t, []string{"lord just"}, got.Terms[0].SoundsLike)
			assert.Len(t, got.RecipeID, 64)
			assert.Equal(t, lexicon.PromptVersion, got.PromptVersion)
			assert.Equal(t, apiLexiconDropped{Terms: 1, Variants: 2}, got.Dropped)
			assert.Equal(t, []string{"Lord Juss", "Juss"}, got.ASRTerms)
			assert.Empty(t, store.events, "a success records no failure")
			if tc.wantStored == 0 {
				assert.False(t, got.Stored)
				assert.Nil(t, got.ID)
				assert.Nil(t, got.CreatedAt)
				return
			}
			assert.True(t, got.Stored)
			require.NotNil(t, got.ID)
			require.NotNil(t, got.CreatedBy)
			assert.Equal(t, "api", *got.CreatedBy)
			assert.Equal(t, "api", store.rows[0].CreatedBy)
			assert.Equal(t, got.RecipeID, store.rows[0].RecipeID)
			if strings.Contains(tc.body, `"web_search":true`) {
				require.NotNil(t, gotWeb)
				assert.True(t, *gotWeb, "the body's web_search reaches the provider builder")
			} else {
				assert.Nil(t, gotWeb, "no override when the body omits web_search")
			}
		})
	}
}

// The demo and plain mocks keep no lexicons: 503, not a panic.
func TestAPILexiconNoStore(t *testing.T) {
	h := lexiconServer(&SimpleMockDB{}, testToken, fixedProvider(&stubLexProvider{lex: goodLexicon()}, nil)).buildMux()
	w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/Worm", "", "")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// One generation at a time: a second POST while one runs is a 429.
func TestAPILexiconOneAtATime(t *testing.T) {
	store := newFakeLexiconDB()
	p := &stubLexProvider{lex: goodLexicon(), block: make(chan struct{}), started: make(chan struct{})}
	h := lexiconServer(store, testToken, fixedProvider(p, nil)).buildMux()

	done := make(chan int)
	go func() {
		w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
		done <- w.Code
	}()
	<-p.started
	w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm","dry_run":true}`)
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
	close(p.block)
	assert.Equal(t, http.StatusCreated, <-done)

	// The slot is free again.
	p2 := &stubLexProvider{lex: goodLexicon()}
	s := lexiconServer(store, testToken, fixedProvider(p2, nil))
	w = doLexicon(t, s.buildMux(), http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm","dry_run":true}`)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestAPILexiconGet(t *testing.T) {
	store := newFakeLexiconDB()
	h := lexiconServer(store, testToken, fixedProvider(&stubLexProvider{lex: goodLexicon()}, nil)).buildMux()

	w := doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/Worm", "", "")
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Store two; the newest is current.
	for range 2 {
		w = doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
		require.Equal(t, http.StatusCreated, w.Code)
	}
	for _, target := range []string{"/api/v1/books/lexicon?book_dir=/b/Worm", "/api/v1/books/lexicon?asin=B1"} {
		w = doLexicon(t, h, http.MethodGet, target, "", "") // reads need no token
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got apiLexicon
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NotNil(t, got.ID)
		assert.Equal(t, int64(2), *got.ID, "newest row")
		assert.True(t, got.Stored)
		assert.Equal(t, "Lord Juss", got.Terms[0].Term)
		assert.Equal(t, "2026-12-01T12:00:00Z", *got.CreatedAt)
		assert.Equal(t, apiLexiconDropped{Terms: 1, Variants: 2}, got.Dropped, "the stored drop counts")
		assert.Equal(t, []string{"Lord Juss", "Juss"}, got.ASRTerms)
	}
	assert.Equal(t, [][2]string{{"/b/Worm", ""}, {"/b/Worm", ""}, {"", "B1"}}, store.asked)

	for _, target := range []string{
		"/api/v1/books/lexicon",
		"/api/v1/books/lexicon?book_dir=/b/Worm&asin=B1",
		"/api/v1/books/lexicon?book=/b/Worm",
		"/api/v1/books/lexicon?book_dir=",
		"/api/v1/books/lexicon?book_dir=a&book_dir=b",
	} {
		w = doLexicon(t, h, http.MethodGet, target, "", "")
		assert.Equal(t, http.StatusBadRequest, w.Code, target)
	}
}

// End to end through the real LiteLLM driver against a fake endpoint: the
// stored row is what the fake answered.
func TestAPILexiconPostLiteLLM(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		content := `{"terms":[{"term":"Brandoch Daha","kind":"character","aliases":[],"sounds_like":["brandock dah ha"],"confidence":0.9,"source":"web"}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "anthropic/claude-test-20261101",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()
	cfg := &config.Config{
		ControlAPIToken: testToken,
		AIEndpoints: []config.AIEndpoint{
			{ID: "e", Type: config.AIEndpointTypeEmbeddings, BaseURL: "http://e/v1", Model: "nomic"},
			{ID: "lex", Type: config.AIEndpointTypeChat, BaseURL: srv.URL + "/v1", Model: "anthropic/claude-test"},
		},
		AIRoles: &config.AIRoles{Embeddings: "e", Lexicon: "lex"},
		Models:  &config.ModelRegistry{Steps: map[string]config.ModelPin{}},
	}
	store := newFakeLexiconDB()
	h := NewMCPServer(store, cfg).buildMux() // the default provider builder
	w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm","web_search":true}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Len(t, store.rows, 1)
	row := store.rows[0]
	assert.Equal(t, "litellm", row.Provider)
	assert.Equal(t, "anthropic/claude-test-20261101", row.ModelResolved)
	assert.True(t, row.WebSearch)
	assert.JSONEq(t, `[{"term":"Brandoch Daha","kind":"character","aliases":[],"sounds_like":["brandock dah ha"],"confidence":0.9,"source":"web"}]`, string(row.Terms))
	assert.Equal(t, map[string]any{"search_context_size": "medium"}, body["web_search_options"])
	assert.Equal(t, recipe.StepLexicon, store.recipes[0].Step)

	// Unbound role → 503.
	cfg2 := *cfg
	cfg2.AIRoles = &config.AIRoles{Embeddings: "e"}
	w = doLexicon(t, NewMCPServer(store, &cfg2).buildMux(), http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "AI_ROLES.lexicon")
}

// A failed generation that would have been stored is a pipeline event naming
// the book (counted failed by GET /api/v1/status); a dry run's is not.
func TestAPILexiconPostRecordsFailure(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		err        error
		wantEvents int
		wantClass  string
	}{
		{name: "invalid reply", body: `{"book_dir":"/b/Worm"}`, err: lexicon.ErrInvalidReply, wantEvents: 1, wantClass: "invalid_reply"},
		{name: "provider status", body: `{"asin":"B1"}`, err: &eval.StatusError{Code: 503}, wantEvents: 1, wantClass: "http_503"},
		{name: "timeout", body: `{"book_dir":"/b/Worm"}`, err: context.DeadlineExceeded, wantEvents: 1, wantClass: "timeout"},
		{name: "dry run", body: `{"book_dir":"/b/Worm","dry_run":true}`, err: lexicon.ErrEmptyLexicon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeLexiconDB()
			h := lexiconServer(store, testToken, fixedProvider(&stubLexProvider{err: tc.err}, nil)).buildMux()
			w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, tc.body)
			require.GreaterOrEqual(t, w.Code, 500, w.Body.String())
			require.Len(t, store.events, tc.wantEvents)
			if tc.wantEvents == 0 {
				return
			}
			e := store.events[0]
			assert.Equal(t, db.StageLexicon, e.Stage)
			assert.Equal(t, db.EventError, e.Event)
			assert.Equal(t, tc.wantClass, e.Reason)
			assert.Equal(t, "api", e.RunnerHost)
			assert.Equal(t, "/b/Worm", e.Detail["book_dir"])
		})
	}
}

// statusLexiconsBlock reads GET /api/v1/status's lexicons block.
func statusLexiconsBlock(t *testing.T, s *MCPServer) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.buildMux().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	raw, ok := body["lexicons"]
	require.True(t, ok, "the lexicons block is always present")
	var block map[string]any
	require.NoError(t, json.Unmarshal(raw, &block))
	return block
}

func TestStatusLexicons(t *testing.T) {
	cov := &db.LexiconCoverage{Books: 6, WithLexicon: 2, NoLexicon: 3, RedoBooks: 2, RedoTranscripts: 23, FailedBooks: 1}
	enabledCfg := func() *config.Config {
		return &config.Config{
			AIEndpoints: []config.AIEndpoint{{ID: "lex", Type: config.AIEndpointTypeChat, Backend: config.AIBackendOpenAI,
				BaseURL: "http://127.0.0.1:1/v1", Model: "m"}},
			AIRoles: &config.AIRoles{Lexicon: "lex"},
		}
	}
	t.Run("enabled, with counts", func(t *testing.T) {
		store := newFakeLexiconDB()
		store.coverage = cov
		got := statusLexiconsBlock(t, NewMCPServer(store, enabledCfg()))
		assert.Equal(t, map[string]any{"enabled": true, "books": 6.0, "withLexicon": 2.0, "noLexicon": 3.0,
			"redoBooks": 2.0, "redoTranscripts": 23.0, "failedBooks": 1.0}, got)
	})
	t.Run("disabled still shows, with counts", func(t *testing.T) {
		store := newFakeLexiconDB()
		store.coverage = cov
		got := statusLexiconsBlock(t, NewMCPServer(store, &config.Config{}))
		assert.Equal(t, false, got["enabled"])
		assert.Equal(t, 3.0, got["noLexicon"], "books transcribed without a lexicon are counted when the step is off too")
	})
	t.Run("a read error leaves the counts null", func(t *testing.T) {
		store := newFakeLexiconDB()
		store.covErr = errors.New("db down")
		got := statusLexiconsBlock(t, NewMCPServer(store, enabledCfg()))
		assert.Equal(t, true, got["enabled"])
		for _, k := range []string{"books", "withLexicon", "noLexicon", "redoBooks", "redoTranscripts", "failedBooks"} {
			v, ok := got[k]
			assert.True(t, ok, k)
			assert.Nil(t, v, k)
		}
	})
	t.Run("a store without lexicons: disabled, null counts", func(t *testing.T) {
		got := statusLexiconsBlock(t, NewMCPServer(&SimpleMockDB{}, &config.Config{}))
		assert.Equal(t, false, got["enabled"])
		assert.Nil(t, got["books"])
	})
}

// The demo renders the block from its library: enabled with counts, and the
// empty scenario disabled with zeros.
func TestStatusLexiconsDemo(t *testing.T) {
	got := statusLexiconsBlock(t, newDemoServer(":0", "failed"))
	assert.Equal(t, map[string]any{"enabled": true, "books": 4.0, "withLexicon": 2.0, "noLexicon": 2.0,
		"redoBooks": 1.0, "redoTranscripts": 22.0, "failedBooks": 1.0}, got)
	got = statusLexiconsBlock(t, newDemoServer(":0", "active"))
	assert.Equal(t, 0.0, got["failedBooks"])
	got = statusLexiconsBlock(t, newDemoServer(":0", "empty"))
	assert.Equal(t, map[string]any{"enabled": false, "books": 0.0, "withLexicon": 0.0, "noLexicon": 0.0,
		"redoBooks": 0.0, "redoTranscripts": 0.0, "failedBooks": 0.0}, got)

	c, err := demoDB{scenario: "failed"}.LexiconCoverage(context.Background(), "", 10)
	require.NoError(t, err)
	require.Len(t, c.List, 3, "ok books are not listed")
	assert.Equal(t, []string{db.LexiconFailed, db.LexiconMissing, db.LexiconRedo},
		[]string{c.List[0].Status, c.List[1].Status, c.List[2].Status}, "worst first")
}
