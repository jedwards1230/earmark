package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	asked    []string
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

func (f *fakeLexiconDB) CurrentBookLexicon(_ context.Context, bookDir string) (db.BookLexicon, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, bookDir)
	if f.readErr != nil {
		return db.BookLexicon{}, f.readErr
	}
	for i := len(f.rows) - 1; i >= 0; i-- {
		if r := f.rows[i]; r.BookDir == bookDir {
			return r, nil
		}
	}
	return db.BookLexicon{}, db.ErrBookLexiconNotFound
}

// goodReply is a lexicon reply the sanitiser trims: one term kept with one
// alias and one sounds_like (a bad alias and a bad sounds_like dropped alone),
// and one bad term dropped — Dropped{Terms: 1, Variants: 2}.
const goodReply = `{"terms":[{"term":"Lord Juss","kind":"character","aliases":["Juss","Bad!"],` +
	`"sounds_like":["lord just","x<y"],"confidence":0.95,"source":"knowledge"},` +
	`{"term":"Brisingr!","kind":"thing","aliases":[],"sounds_like":[],"confidence":0.5,"source":"web"}]}`

// fakeEndpoint is an OpenAI-compatible chat endpoint for the lexicon driver.
// The zero value answers goodReply.
type fakeEndpoint struct {
	status  int           // non-zero: that status, body "secret echo"
	content string        // the reply content ("" → goodReply)
	finish  string        // finish_reason ("" → stop)
	raw     string        // when set, the whole 200 body (a garbled answer)
	delay   time.Duration // hold the reply back (until the request is cancelled)
	timeout time.Duration // the driver's call timeout (0 → 5s)
	block   chan struct{} // when set, the reply waits for it
	started chan struct{} // when set, closed on the first request

	mu    sync.Mutex
	once  sync.Once
	calls int
}

func (f *fakeEndpoint) handle(w http.ResponseWriter, r *http.Request) {
	// Read the body first: only then does the server watch the connection
	// and cancel r.Context() when the client gives up.
	_, _ = io.Copy(io.Discard, r.Body)
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.started != nil {
		f.once.Do(func() { close(f.started) })
	}
	var wait <-chan time.Time
	if f.delay > 0 {
		wait = time.After(f.delay)
	}
	if f.block != nil || wait != nil {
		select {
		case <-f.block:
		case <-wait:
		case <-r.Context().Done():
			return
		}
	}
	switch {
	case f.raw != "":
		_, _ = io.WriteString(w, f.raw)
		return
	case f.status != 0:
		http.Error(w, "secret echo", f.status)
		return
	}
	content, finish := f.content, f.finish
	if content == "" {
		content = goodReply
	}
	if finish == "" {
		finish = "stop"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model":   "anthropic/x-2026",
		"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": finish}},
	})
}

// driver serves f and returns a driver builder on it (no retries) that
// records the web-search override it is given in gotWeb (when non-nil).
func (f *fakeEndpoint) driver(t *testing.T, gotWeb **bool) lexiconDriverFunc {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	timeout := f.timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	return func(_ context.Context, ws *bool) (*lexicon.LiteLLM, error) {
		if gotWeb != nil {
			*gotWeb = ws
		}
		return lexicon.NewLiteLLM(lexicon.LiteLLMConfig{
			BaseURL: srv.URL + "/v1", Model: "anthropic/x", WebSearch: ws != nil && *ws,
			Policy: eval.CallPolicy{Timeout: timeout},
		})
	}
}

// lexiconServer is a server with a control token whose driver builder is
// build.
func lexiconServer(store DBInterface, token string, build lexiconDriverFunc) *MCPServer {
	s := NewMCPServer(store, &config.Config{ControlAPIToken: token})
	s.lexicon.driver = build
	return s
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
	f := &fakeEndpoint{}
	t.Run("fails closed without a configured token", func(t *testing.T) {
		h := lexiconServer(store, "", f.driver(t, nil)).buildMux()
		w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", "anything", `{"book_dir":"/b/Worm"}`)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})
	t.Run("wrong token", func(t *testing.T) {
		h := lexiconServer(store, testToken, f.driver(t, nil)).buildMux()
		w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", "nope", `{"book_dir":"/b/Worm"}`)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		w = doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", "", `{"book_dir":"/b/Worm"}`)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
	assert.Empty(t, store.rows, "no generation without auth")
	assert.Zero(t, f.calls, "no model call without auth")
}

func TestAPILexiconPost(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		endpoint   *fakeEndpoint // nil: the request never reaches the model
		buildErr   error
		wantCode   int
		wantStored int
		wantErr    string
	}{
		{name: "dry run stores nothing", body: `{"book_dir":"/b/Worm","dry_run":true}`, endpoint: &fakeEndpoint{}, wantCode: 200},
		{name: "stores by book_dir", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{}, wantCode: 201, wantStored: 1},
		{name: "stores by asin", body: `{"asin":"B1","web_search":true,"hints":["h"]}`, endpoint: &fakeEndpoint{}, wantCode: 201, wantStored: 1},
		{name: "neither", body: `{"dry_run":true}`, wantCode: 400, wantErr: "exactly one"},
		{name: "both", body: `{"book_dir":"/b/Worm","asin":"B1"}`, wantCode: 400, wantErr: "exactly one"},
		{name: "unknown field", body: `{"book_dir":"/b/Worm","model":"x"}`, wantCode: 400},
		{name: "malformed", body: `{"book_dir":`, wantCode: 400},
		{name: "unknown book", body: `{"book_dir":"/b/None"}`, endpoint: &fakeEndpoint{}, wantCode: 404},
		{name: "ambiguous asin", body: `{"asin":"B2"}`, endpoint: &fakeEndpoint{}, wantCode: 409, wantErr: "/b/A, /b/B"},
		{name: "not configured", body: `{"book_dir":"/b/Worm"}`, buildErr: lexicon.ErrNotConfigured, wantCode: 503, wantErr: "AI_ROLES.lexicon"},
		{name: "invalid reply", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{content: "Juss, Spitfire"}, wantCode: 502, wantErr: "invalid_reply"},
		{name: "empty", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{content: `{"terms":[]}`}, wantCode: 502},
		{name: "truncated", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{content: `{"terms":[`, finish: "length"}, wantCode: 502, wantErr: "max_tokens"},
		{name: "upstream status, body not echoed", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{status: 401}, wantCode: 502, wantErr: "answered 401"},
		{name: "garbled answer", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{raw: "<html>secret echo</html>"}, wantCode: 502, wantErr: "malformed_response"},
		{name: "timeout", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{delay: time.Minute, timeout: 50 * time.Millisecond}, wantCode: 504},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeLexiconDB()
			var gotWeb *bool
			ep := tc.endpoint
			if ep == nil {
				ep = &fakeEndpoint{}
			}
			build := ep.driver(t, &gotWeb)
			if tc.buildErr != nil {
				build = func(context.Context, *bool) (*lexicon.LiteLLM, error) { return nil, tc.buildErr }
			}
			h := lexiconServer(store, testToken, build).buildMux()
			w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, tc.body)
			require.Equal(t, tc.wantCode, w.Code, w.Body.String())
			assert.Len(t, store.rows, tc.wantStored)
			if tc.wantErr != "" {
				assert.Contains(t, w.Body.String(), tc.wantErr)
			}
			assert.NotContains(t, w.Body.String(), "secret echo")
			if tc.endpoint == nil {
				assert.Zero(t, ep.calls, "refused before any model call")
			}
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
			require.NotNil(t, got.ModelResolved)
			assert.Equal(t, "anthropic/x-2026", *got.ModelResolved)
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
				assert.True(t, *gotWeb, "the body's web_search reaches the driver builder")
				assert.True(t, got.WebSearch)
			} else {
				assert.Nil(t, gotWeb, "no override when the body omits web_search")
			}
		})
	}
}

// The demo and plain mocks keep no lexicons: 503, not a panic.
func TestAPILexiconNoStore(t *testing.T) {
	h := lexiconServer(&SimpleMockDB{}, testToken, (&fakeEndpoint{}).driver(t, nil)).buildMux()
	w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/Worm", "", "")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// One generation at a time: a second POST while one runs is a 429.
// A client that gives up after the provider was called (disconnect, proxy
// timeout) does not lose the billed reply: the generation is detached from the
// request and the lexicon is stored when the model answers.
func TestAPILexiconPostSurvivesClientCancel(t *testing.T) {
	store := newFakeLexiconDB()
	f := &fakeEndpoint{block: make(chan struct{}), started: make(chan struct{})}
	h := lexiconServer(store, testToken, f.driver(t, nil)).buildMux()

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/api/v1/books/lexicon", strings.NewReader(`{"book_dir":"/b/Worm"}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testToken)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-f.started // the provider has the (billed) call
	cancel()    // the client gives up
	close(f.block)
	<-done
	require.Len(t, store.rows, 1, "the reply that arrived after the client left is stored")
	assert.Empty(t, store.events, "not recorded as a failure")
}

func TestAPILexiconOneAtATime(t *testing.T) {
	store := newFakeLexiconDB()
	f := &fakeEndpoint{block: make(chan struct{}), started: make(chan struct{})}
	h := lexiconServer(store, testToken, f.driver(t, nil)).buildMux()

	done := make(chan int)
	go func() {
		w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
		done <- w.Code
	}()
	<-f.started
	w := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm","dry_run":true}`)
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
	close(f.block)
	assert.Equal(t, http.StatusCreated, <-done)

	// The slot is free again.
	w = doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm","dry_run":true}`)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestAPILexiconGet(t *testing.T) {
	store := newFakeLexiconDB()
	h := lexiconServer(store, testToken, (&fakeEndpoint{}).driver(t, nil)).buildMux()

	w := doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/Worm", "", "")
	assert.Equal(t, http.StatusNotFound, w.Code)

	// Store two; the newest is current.
	for range 2 {
		w = doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"book_dir":"/b/Worm"}`)
		require.Equal(t, http.StatusCreated, w.Code)
	}
	for _, target := range []string{"/api/v1/books/lexicon?book_dir=/b/Worm", "/api/v1/books/lexicon?asin=B1"} {
		t.Run("open: terms only "+target, func(t *testing.T) {
			w := doLexicon(t, h, http.MethodGet, target, "", "") // reads need no token
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var raw map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
			keys := make([]string, 0, len(raw))
			for k := range raw {
				keys = append(keys, k)
			}
			assert.ElementsMatch(t, []string{"id", "asin", "term_count", "terms", "asr_terms", "created_at"}, keys,
				"no book_dir (a server path), model, provider, recipe or actor without the token")
			var got apiPublicLexicon
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, int64(2), got.ID, "newest row")
			assert.Equal(t, "Lord Juss", got.Terms[0].Term)
			assert.Equal(t, "2026-12-01T12:00:00Z", got.CreatedAt)
			assert.Equal(t, []string{"Lord Juss", "Juss"}, got.ASRTerms)
			assert.NotContains(t, w.Body.String(), "/b/Worm")
		})
		t.Run("control token: the full row "+target, func(t *testing.T) {
			w := doLexicon(t, h, http.MethodGet, target, testToken, "")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var got apiLexicon
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			require.NotNil(t, got.ID)
			assert.Equal(t, int64(2), *got.ID)
			assert.True(t, got.Stored)
			assert.Equal(t, "/b/Worm", got.BookDir)
			assert.Equal(t, "anthropic/x", got.ModelAlias)
			assert.Equal(t, apiLexiconDropped{Terms: 1, Variants: 2}, got.Dropped, "the stored drop counts")
			assert.Equal(t, []string{"Lord Juss", "Juss"}, got.ASRTerms)
		})
	}
	assert.Equal(t, []string{"/b/Worm", "/b/Worm", "/b/Worm", "/b/Worm", "/b/Worm"}, store.asked, "an ASIN reads by its one directory")

	t.Run("a wrong token is refused, not downgraded", func(t *testing.T) {
		w := doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/Worm", "nope", "")
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Equal(t, "Bearer", w.Header().Get("WWW-Authenticate"))
		unset := lexiconServer(store, "", nil).buildMux()
		w = doLexicon(t, unset, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/Worm", "anything", "")
		assert.Equal(t, http.StatusUnauthorized, w.Code, "no token configured: a bearer can never match")
	})
	t.Run("an ambiguous ASIN is a 409, as on the POST", func(t *testing.T) {
		before := len(store.asked)
		w := doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?asin=B2", "", "")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Contains(t, w.Body.String(), "asin B2 matches more than one book: give a book_dir")
		assert.NotContains(t, w.Body.String(), "/b/", "the open GET never names a book directory")
		post := doLexicon(t, h, http.MethodPost, "/api/v1/books/lexicon", testToken, `{"asin":"B2","dry_run":true}`)
		assert.Equal(t, http.StatusConflict, post.Code)
		full := doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?asin=B2", testToken, "")
		assert.Equal(t, http.StatusConflict, full.Code)
		assert.JSONEq(t, post.Body.String(), full.Body.String(), "with the token: the POST's body, directories named")
		assert.Contains(t, full.Body.String(), "/b/A, /b/B")
		assert.Len(t, store.asked, before, "no lexicon read for an ambiguous ASIN")
		w = doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?book_dir=/b/A", "", "")
		assert.Equal(t, http.StatusNotFound, w.Code, "a book_dir is never ambiguous")
	})
	t.Run("an unknown ASIN is a 404", func(t *testing.T) {
		w := doLexicon(t, h, http.MethodGet, "/api/v1/books/lexicon?asin=B9", "", "")
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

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
		endpoint   *fakeEndpoint
		wantEvents int
		wantClass  string
	}{
		{name: "invalid reply", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{content: "no"}, wantEvents: 1, wantClass: "invalid_reply"},
		{name: "provider status", body: `{"asin":"B1"}`, endpoint: &fakeEndpoint{status: 503}, wantEvents: 1, wantClass: "http_503"},
		{name: "garbled answer", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{raw: "<html>"}, wantEvents: 1, wantClass: "malformed_response"},
		{name: "timeout", body: `{"book_dir":"/b/Worm"}`, endpoint: &fakeEndpoint{delay: time.Minute, timeout: 50 * time.Millisecond}, wantEvents: 1, wantClass: "timeout"},
		{name: "dry run", body: `{"book_dir":"/b/Worm","dry_run":true}`, endpoint: &fakeEndpoint{content: `{"terms":[]}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeLexiconDB()
			h := lexiconServer(store, testToken, tc.endpoint.driver(t, nil)).buildMux()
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
			assert.Equal(t, "anthropic/x", e.Model)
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
	cov := &db.LexiconCoverage{RunnerApplies: true, Books: 6, WithLexicon: 2, NoLexicon: 3, RedoBooks: 2, RedoTranscripts: 23, FailedBooks: 1}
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
		assert.Equal(t, map[string]any{"enabled": true, "runnerAppliesLexicons": true, "books": 6.0, "withLexicon": 2.0,
			"noLexicon": 3.0, "redoBooks": 2.0, "redoTranscripts": 23.0, "notAppliedBooks": 0.0, "failedBooks": 1.0}, got)
	})
	t.Run("no runner applies lexicons: not applied, no redo", func(t *testing.T) {
		store := newFakeLexiconDB()
		store.coverage = &db.LexiconCoverage{Books: 6, WithLexicon: 2, NoLexicon: 3, NotAppliedBooks: 2, FailedBooks: 1}
		got := statusLexiconsBlock(t, NewMCPServer(store, enabledCfg()))
		assert.Equal(t, false, got["runnerAppliesLexicons"])
		assert.Equal(t, 0.0, got["redoBooks"])
		assert.Equal(t, 2.0, got["notAppliedBooks"])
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
		for _, k := range []string{"runnerAppliesLexicons", "books", "withLexicon", "noLexicon", "redoBooks", "redoTranscripts",
			"notAppliedBooks", "failedBooks"} {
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

// The demo renders the block from its library: enabled with counts (a redo
// while a runner applies lexicons, not_applied in the failed scenario, where
// none does), and the empty scenario disabled with zeros.
func TestStatusLexiconsDemo(t *testing.T) {
	got := statusLexiconsBlock(t, newDemoServer(":0", "failed"))
	assert.Equal(t, map[string]any{"enabled": true, "runnerAppliesLexicons": false, "books": 4.0, "withLexicon": 2.0,
		"noLexicon": 2.0, "redoBooks": 0.0, "redoTranscripts": 0.0, "notAppliedBooks": 1.0, "failedBooks": 1.0}, got)
	got = statusLexiconsBlock(t, newDemoServer(":0", "active"))
	assert.Equal(t, map[string]any{"enabled": true, "runnerAppliesLexicons": true, "books": 4.0, "withLexicon": 2.0,
		"noLexicon": 2.0, "redoBooks": 1.0, "redoTranscripts": 22.0, "notAppliedBooks": 0.0, "failedBooks": 0.0}, got)
	got = statusLexiconsBlock(t, newDemoServer(":0", "empty"))
	assert.Equal(t, map[string]any{"enabled": false, "runnerAppliesLexicons": false, "books": 0.0, "withLexicon": 0.0,
		"noLexicon": 0.0, "redoBooks": 0.0, "redoTranscripts": 0.0, "notAppliedBooks": 0.0, "failedBooks": 0.0}, got)

	c, err := demoDB{scenario: "active"}.LexiconCoverage(context.Background(), "", 10)
	require.NoError(t, err)
	require.Len(t, c.List, 3, "ok books are not listed")
	assert.Equal(t, []string{db.LexiconMissing, db.LexiconMissing, db.LexiconRedo},
		[]string{c.List[0].Status, c.List[1].Status, c.List[2].Status}, "worst first")

	c, err = demoDB{scenario: "failed"}.LexiconCoverage(context.Background(), "", 10)
	require.NoError(t, err)
	require.Len(t, c.List, 2, "ok and not_applied books are not listed")
	assert.Equal(t, []string{db.LexiconFailed, db.LexiconMissing}, []string{c.List[0].Status, c.List[1].Status})
	assert.EqualValues(t, 2, c.NeedingWork)
	dune, err := demoDB{scenario: "failed"}.LexiconCoverage(context.Background(), "/books/audio-libation/Frank Herbert/Dune [B0011UGNDG]", 10)
	require.NoError(t, err)
	require.Len(t, dune.List, 1)
	assert.Equal(t, db.LexiconNotApplied, dune.List[0].Status, "one book is listed whatever its state")
}
