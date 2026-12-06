package lexicon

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
	"github.com/jedwards1230/earmark/internal/eval"
	"github.com/jedwards1230/earmark/internal/recipe"
)

const goodContent = `{"terms":[{"term":"Lord Juss","kind":"character","aliases":["Juss"],"sounds_like":["lord just"],"confidence":0.95,"source":"knowledge"},` +
	`{"term":"Demonland","kind":"place","aliases":[],"sounds_like":["demon land"],"confidence":0.9,"source":"web"}]}`

// fakeLiteLLM is an OpenAI-compatible /chat/completions endpoint. Each call
// pops the next reply; the request bodies are recorded.
type fakeLiteLLM struct {
	mu      sync.Mutex
	bodies  []map[string]any
	auth    []string
	replies []fakeReply
}

type fakeReply struct {
	status  int
	content string
	finish  string
	model   string
	cost    string
	// raw, when set, is the whole 200 body (a garbled answer).
	raw string
	// delay holds the reply back (until the request is cancelled).
	delay time.Duration
}

func (f *fakeLiteLLM) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		rep := fakeReply{status: 200, content: goodContent, finish: "stop", model: "anthropic/claude-test-20261101"}
		if len(f.replies) > 0 {
			rep = f.replies[0]
			f.replies = f.replies[1:]
		}
		f.mu.Unlock()
		if rep.delay > 0 {
			select {
			case <-time.After(rep.delay):
			case <-r.Context().Done():
				return
			}
		}
		if rep.raw != "" {
			_, _ = io.WriteString(w, rep.raw)
			return
		}
		if rep.status != 200 {
			http.Error(w, `{"error":"upstream says no"}`, rep.status)
			return
		}
		if rep.cost != "" {
			w.Header().Set("x-litellm-response-cost", rep.cost)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": rep.model,
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": rep.content},
				"finish_reason": rep.finish,
			}},
			"usage": map[string]any{"prompt_tokens": 1200, "completion_tokens": 340},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeLiteLLM) body(i int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[i]
}

func (f *fakeLiteLLM) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func worm() Request {
	return Request{BookDir: "/b/Worm", Title: "The Worm Ouroboros", Authors: []string{"E. R. Eddison"}}
}

func newDriver(t *testing.T, srv *httptest.Server, mod func(*LiteLLMConfig)) *LiteLLM {
	t.Helper()
	cfg := LiteLLMConfig{
		BaseURL: srv.URL + "/v1", Model: "anthropic/claude-test", APIKey: "sk-test",
		Policy: eval.CallPolicy{Timeout: 5 * time.Second, BackoffBase: time.Millisecond, BackoffMax: time.Millisecond},
	}
	if mod != nil {
		mod(&cfg)
	}
	p, err := NewLiteLLM(cfg)
	require.NoError(t, err)
	return p
}

func TestLiteLLMGenerate(t *testing.T) {
	f := &fakeLiteLLM{replies: []fakeReply{{status: 200, content: goodContent, finish: "stop", model: "anthropic/claude-test-20261101", cost: "0.0123"}}}
	srv := f.server(t)
	p := newDriver(t, srv, func(c *LiteLLMConfig) { c.ExpectedModel = "anthropic/claude-test-20261101" })

	lex, err := p.Generate(context.Background(), worm())
	require.NoError(t, err)
	require.Len(t, lex.Terms, 2)
	assert.Equal(t, "Lord Juss", lex.Terms[0].Term)
	assert.Equal(t, ProviderLiteLLM, lex.Provider)
	assert.Equal(t, "anthropic/claude-test", lex.ModelAlias)
	assert.Equal(t, "anthropic/claude-test-20261101", lex.ModelResolved, "from the response")
	assert.False(t, lex.WebSearch)
	assert.Equal(t, PromptVersion, lex.PromptVersion)
	require.NotNil(t, lex.Usage)
	assert.Equal(t, 1200, lex.Usage.InputTokens)
	require.NotNil(t, lex.Usage.CostUSD)
	assert.InDelta(t, 0.0123, *lex.Usage.CostUSD, 1e-9)

	body := f.body(0)
	assert.Equal(t, "anthropic/claude-test", body["model"])
	assert.Equal(t, "Bearer sk-test", f.auth[0])
	assert.EqualValues(t, DefaultMaxTokens, body["max_tokens"])
	assert.NotContains(t, body, "temperature", "hosted route: no temperature by default")
	assert.NotContains(t, body, "reasoning_effort", "hosted route: no thinking knobs by default")
	assert.NotContains(t, body, "web_search_options")
	rf := body["response_format"].(map[string]any)
	assert.Equal(t, "json_schema", rf["type"])
	js := rf["json_schema"].(map[string]any)
	assert.Equal(t, SchemaName, js["name"])
	assert.Equal(t, true, js["strict"])
	msgs := body["messages"].([]any)
	require.Len(t, msgs, 2)
	assert.Equal(t, systemPrompt, msgs[0].(map[string]any)["content"])
	assert.Contains(t, msgs[1].(map[string]any)["content"], "Book: The Worm Ouroboros\n")
	assert.Contains(t, msgs[1].(map[string]any)["content"], "List up to 150 terms.")

	r := lex.Recipe
	assert.Equal(t, recipe.StepLexicon, r.Step)
	assert.Equal(t, StepVersion, r.StepVersion)
	assert.Equal(t, "anthropic/claude-test", r.ModelAlias)
	assert.Equal(t, "anthropic/claude-test-20261101", r.ModelResolved, "the pin's expected model")
	assert.Equal(t, PromptSHA256(), r.PromptSHA256)
	assert.Equal(t, ProviderLiteLLM, r.Params["provider"])
	assert.Equal(t, false, r.Params["web_search"])
	assert.Equal(t, 150, r.Params["max_terms"])
	assert.NotContains(t, r.Params, "max_tokens")
	_, err = r.ID()
	require.NoError(t, err)
}

func TestLiteLLMWebSearchOption(t *testing.T) {
	tests := []struct {
		name     string
		web      bool
		size     string
		wantSent any
	}{
		{name: "off: omitted", web: false, wantSent: nil},
		{name: "on: medium by default", web: true, wantSent: map[string]any{"search_context_size": "medium"}},
		{name: "on: high", web: true, size: "HIGH", wantSent: map[string]any{"search_context_size": "high"}},
		{name: "off ignores a size", web: false, size: "high", wantSent: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeLiteLLM{}
			p := newDriver(t, f.server(t), func(c *LiteLLMConfig) { c.WebSearch, c.SearchContextSize = tc.web, tc.size })
			lex, err := p.Generate(context.Background(), worm())
			require.NoError(t, err)
			assert.Equal(t, tc.web, lex.WebSearch)
			got, sent := f.body(0)["web_search_options"]
			if tc.wantSent == nil {
				assert.False(t, sent, "web_search_options must be omitted")
			} else {
				assert.Equal(t, tc.wantSent, got)
			}
			assert.Equal(t, tc.web, strings.Contains(f.body(0)["messages"].([]any)[1].(map[string]any)["content"].(string), "Search the web"))
			assert.Equal(t, tc.web, lex.Recipe.Params["web_search"])
			assert.Equal(t, tc.wantSent != nil, lex.Recipe.Params["web_search_options"] != nil, "the search option is a recipe input")
		})
	}
}

func TestLiteLLMEndpointOptions(t *testing.T) {
	f := &fakeLiteLLM{}
	p := newDriver(t, f.server(t), func(c *LiteLLMConfig) {
		c.Options = map[string]string{"max_tokens": "4000", "web_search": "true", "web_search_context_size": "low", "top_k": "20"}
	})
	_, err := p.Generate(context.Background(), worm())
	require.NoError(t, err)
	body := f.body(0)
	assert.EqualValues(t, 4000, body["max_tokens"])
	assert.EqualValues(t, 20, body["top_k"], "unknown options are forwarded")
	assert.NotContains(t, body, "web_search", "a step-owned option is never forwarded")
	assert.NotContains(t, body, "web_search_context_size")

	_, err = NewLiteLLM(LiteLLMConfig{BaseURL: "http://x/v1", Model: "m", Options: map[string]string{"web_search_options": `{"search_context_size":"low"}`}})
	require.ErrorContains(t, err, "web_search_options")
	_, err = NewLiteLLM(LiteLLMConfig{BaseURL: "http://x/v1", Model: "m", Options: map[string]string{"response_format": "x"}})
	require.Error(t, err, "reserved keys are refused like the judge's")
	_, err = NewLiteLLM(LiteLLMConfig{BaseURL: "file:///etc", Model: "m"})
	require.Error(t, err)
	_, err = NewLiteLLM(LiteLLMConfig{BaseURL: "http://x/v1", Model: "m", WebSearch: true, SearchContextSize: "huge"})
	require.Error(t, err)
	_, err = NewLiteLLM(LiteLLMConfig{BaseURL: "http://x/v1", Model: "m", MaxTerms: 501})
	require.Error(t, err)
}

// A local route gets the judge's local defaults (temperature 0, thinking
// suppressed) — but never the judge's EVAL_* env knobs.
func TestLiteLLMLocalRouteIgnoresJudgeEnv(t *testing.T) {
	t.Setenv("EVAL_REASONING_EFFORT", "high")
	f := &fakeLiteLLM{}
	p := newDriver(t, f.server(t), func(c *LiteLLMConfig) { c.Model = "qwen3:8b" })
	_, err := p.Generate(context.Background(), worm())
	require.NoError(t, err)
	body := f.body(0)
	assert.EqualValues(t, 0, body["temperature"])
	assert.Equal(t, "none", body["reasoning_effort"], "the route default, not EVAL_REASONING_EFFORT")

	f2 := &fakeLiteLLM{}
	p2 := newDriver(t, f2.server(t), func(c *LiteLLMConfig) {
		c.Model = "qwen3:8b"
		c.Setting = eval.JudgeSetting{ReasoningEffort: "low"}
	})
	_, err = p2.Generate(context.Background(), worm())
	require.NoError(t, err)
	assert.Equal(t, "low", f2.body(0)["reasoning_effort"], "the lexicon setting wins")
}

func TestLiteLLMFailsClosed(t *testing.T) {
	tests := []struct {
		name      string
		replies   []fakeReply
		retries   int
		wantErr   error
		wantCalls int
	}{
		{name: "malformed content", replies: []fakeReply{{status: 200, content: "Juss, Spitfire, Brandoch Daha", finish: "stop"}}, retries: 2, wantErr: ErrInvalidReply, wantCalls: 1},
		{name: "no terms", replies: []fakeReply{{status: 200, content: `{"terms":[]}`, finish: "stop"}}, retries: 2, wantErr: ErrEmptyLexicon, wantCalls: 1},
		{name: "truncated", replies: []fakeReply{{status: 200, content: `{"terms":[{"term":"Ju`, finish: "length"}}, retries: 2, wantErr: eval.ErrTruncatedResponse, wantCalls: 1},
		{name: "refused", replies: []fakeReply{{status: 200, content: "", finish: "content_filter"}}, retries: 2, wantErr: eval.ErrRefusalResponse, wantCalls: 1},
		{name: "400 is not retried", replies: []fakeReply{{status: 400}}, retries: 2, wantCalls: 1},
		{name: "5xx retried until spent", replies: []fakeReply{{status: 503}, {status: 502}, {status: 500}}, retries: 2, wantCalls: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeLiteLLM{replies: tc.replies}
			p := newDriver(t, f.server(t), func(c *LiteLLMConfig) { c.Policy.Retries = tc.retries })
			lex, err := p.Generate(context.Background(), worm())
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			var se *eval.StatusError
			if tc.wantErr == nil {
				require.ErrorAs(t, err, &se)
				assert.NotContains(t, err.Error(), "sk-test")
			}
			assert.Empty(t, lex.Terms)
			assert.Equal(t, tc.wantCalls, f.calls())
		})
	}
}

func TestLiteLLMRetriesThenSucceeds(t *testing.T) {
	f := &fakeLiteLLM{replies: []fakeReply{{status: 429}, {status: 200, content: goodContent, finish: "stop", model: "m"}}}
	p := newDriver(t, f.server(t), func(c *LiteLLMConfig) { c.Policy.Retries = 1 })
	lex, err := p.Generate(context.Background(), worm())
	require.NoError(t, err)
	assert.Len(t, lex.Terms, 2)
	assert.Equal(t, 2, f.calls())
}

func TestLiteLLMInvalidRequest(t *testing.T) {
	f := &fakeLiteLLM{}
	p := newDriver(t, f.server(t), nil)
	_, err := p.Generate(context.Background(), Request{Authors: []string{"A"}})
	require.ErrorIs(t, err, ErrInvalidRequest)
	assert.Zero(t, f.calls(), "no call without a title")
}

func TestLiteLLMCancelled(t *testing.T) {
	f := &fakeLiteLLM{replies: []fakeReply{{status: 503}, {status: 503}}}
	p := newDriver(t, f.server(t), func(c *LiteLLMConfig) {
		c.Policy = eval.CallPolicy{Timeout: time.Second, Retries: 5, BackoffBase: time.Hour, BackoffMax: time.Hour}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := p.Generate(ctx, worm())
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "the backoff wait honours the context: %v", err)
}

func lexiconCfg(opts map[string]string, pin config.ModelPin) *config.Config {
	return &config.Config{
		AIEndpoints: []config.AIEndpoint{
			{ID: "embed", Type: config.AIEndpointTypeEmbeddings, BaseURL: "http://e/v1", Model: "nomic"},
			{ID: "lex", Type: config.AIEndpointTypeChat, BaseURL: "http://litellm:4000/v1", Model: "anthropic/claude-test", APIKey: "k", Options: opts},
		},
		AIRoles: &config.AIRoles{Embeddings: "embed", Lexicon: "lex"},
		Models:  &config.ModelRegistry{Steps: map[string]config.ModelPin{recipe.StepLexicon: pin}},
	}
}

func TestFromConfig(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name      string
		opts      map[string]string
		params    map[string]any
		run       RunOptions
		wantWeb   bool
		wantTerms int
		wantErr   string
	}{
		{name: "defaults", wantWeb: false, wantTerms: DefaultMaxTerms},
		{name: "endpoint option", opts: map[string]string{"web_search": "true"}, wantWeb: true, wantTerms: DefaultMaxTerms},
		{name: "param beats option", opts: map[string]string{"web_search": "true"}, params: map[string]any{"web_search": false}, wantWeb: false, wantTerms: DefaultMaxTerms},
		{name: "run beats param", params: map[string]any{"web_search": false, "max_terms": 40}, run: RunOptions{WebSearch: &yes}, wantWeb: true, wantTerms: 40},
		{name: "run off beats option", opts: map[string]string{"web_search": "true"}, run: RunOptions{WebSearch: &no, MaxTerms: 10}, wantWeb: false, wantTerms: 10},
		{name: "bad option", opts: map[string]string{"web_search": "maybe"}, wantErr: "web_search"},
		{name: "bad param", params: map[string]any{"max_terms": 0}, wantErr: "max_terms"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := FromConfig(lexiconCfg(tc.opts, config.ModelPin{Params: tc.params}), tc.run)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantWeb, p.WebSearch())
			assert.Equal(t, tc.wantTerms, p.MaxTerms())
		})
	}
	t.Run("unbound role", func(t *testing.T) {
		cfg := lexiconCfg(nil, config.ModelPin{})
		cfg.AIRoles.Lexicon = ""
		_, err := FromConfig(cfg, RunOptions{})
		require.ErrorIs(t, err, ErrNotConfigured)
	})
	t.Run("options.apiKey is the fallback bearer token, as the judge's", func(t *testing.T) {
		for _, tc := range []struct{ key, optKey, want string }{
			{key: "", optKey: "sk-opt", want: "Bearer sk-opt"},
			{key: "sk-env", optKey: "sk-opt", want: "Bearer sk-env"},
		} {
			f := &fakeLiteLLM{}
			srv := f.server(t)
			cfg := lexiconCfg(map[string]string{"apiKey": tc.optKey, "web_search": "true"}, config.ModelPin{})
			cfg.AIEndpoints[1].BaseURL, cfg.AIEndpoints[1].APIKey = srv.URL+"/v1", tc.key
			p, err := FromConfig(cfg, RunOptions{})
			require.NoError(t, err)
			_, err = p.Generate(context.Background(), worm())
			require.NoError(t, err)
			assert.Equal(t, tc.want, f.auth[0])
			body := f.body(0)
			assert.NotContains(t, body, "apiKey", "the key is never forwarded")
			assert.NotContains(t, body, "web_search", "the lexicon's own switch is never forwarded")
			assert.Contains(t, body, "web_search_options")
		}
	})
	t.Run("pin is recorded", func(t *testing.T) {
		p, err := FromConfig(lexiconCfg(nil, config.ModelPin{ExpectedModel: "x-2026", Revision: "r1"}), RunOptions{})
		require.NoError(t, err)
		assert.Equal(t, "x-2026", p.Recipe().ModelResolved)
		assert.Equal(t, "r1", p.Recipe().ModelRevision)
	})
}
