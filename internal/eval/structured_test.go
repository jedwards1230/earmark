package eval

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The judge forwards every unknown endpoint option, web_search and
// web_search_context_size included, exactly as before the lexicon step shared
// its chat client: only the structured client (OwnedOptions) skips them.
func TestJudgeForwardsWebSearchOptions(t *testing.T) {
	opts := map[string]string{"web_search": "true", "web_search_context_size": "high", "top_k": "20", "apiKey": "sk-opt"}
	p, err := parseChatOptions(opts)
	require.NoError(t, err)
	want := `{"web_search":true,"web_search_context_size":"high","top_k":20}`
	assert.JSONEq(t, want, jsonOf(t, p.Extra))

	c, err := ResolveChatClient(fakeSource{ok: true, ep: EvalEndpoint{BaseURL: "http://litellm:4000/v1", Model: "anthropic/judge", Options: opts}})
	require.NoError(t, err)
	oc := c.(*openAIChatClient)
	assert.JSONEq(t, want, jsonOf(t, oc.extra))
	assert.Equal(t, "sk-opt", oc.apiKey, "options.apiKey is the fallback bearer token")

	sc, err := NewStructuredChatClient(StructuredChatConfig{BaseURL: "http://litellm:4000/v1", Model: "anthropic/x",
		SchemaName: "s", Schema: map[string]any{"type": "object"}, Options: opts,
		OwnedOptions: []string{"web_search", "web_search_context_size"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"top_k":20}`, jsonOf(t, sc.(*openAIChatClient).extra), "owned options are not forwarded")
	assert.Equal(t, "true", opts["web_search"], "the caller's options are not modified")
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func TestEndpointAPIKey(t *testing.T) {
	assert.Equal(t, "sk-env", EndpointAPIKey(" sk-env ", map[string]string{"apiKey": "sk-opt"}))
	assert.Equal(t, "sk-opt", EndpointAPIKey(" ", map[string]string{"apiKey": " sk-opt "}))
	assert.Empty(t, EndpointAPIKey("", nil))
}

func TestNewStructuredChatClient(t *testing.T) {
	schema := map[string]any{"type": "object"}
	t.Run("caller schema, extras and default budget", func(t *testing.T) {
		c, err := NewStructuredChatClient(StructuredChatConfig{
			BaseURL: "http://litellm:4000/v1", Model: "anthropic/x", SchemaName: "s", Schema: schema,
			Options:          map[string]string{"web_search_options": `{"a":1}`, "top_k": "5"},
			DefaultMaxTokens: 9000, Extra: map[string]any{"web_search_options": map[string]any{"search_context_size": "low"}},
		})
		require.NoError(t, err)
		oc := c.(*openAIChatClient)
		assert.Equal(t, "s", oc.responseFormat.JSONSchema.Name)
		assert.True(t, oc.responseFormat.JSONSchema.Strict)
		assert.Equal(t, 9000, oc.maxTokens)
		assert.Equal(t, map[string]any{"search_context_size": "low"}, oc.extra["web_search_options"], "the caller's extra wins over an option")
		assert.Contains(t, oc.extra, "top_k")
		assert.Nil(t, oc.temperature, "hosted route default")
	})
	t.Run("options max_tokens wins over the default", func(t *testing.T) {
		c, err := NewStructuredChatClient(StructuredChatConfig{BaseURL: "http://l/v1", Model: "m", SchemaName: "s", Schema: schema,
			Options: map[string]string{"max_tokens": "100"}, DefaultMaxTokens: 9000})
		require.NoError(t, err)
		assert.Equal(t, 100, c.(*openAIChatClient).maxTokens)
	})
	t.Run("setting temperature and thinking, no EVAL_* env", func(t *testing.T) {
		t.Setenv(envReasoningEffort, "high")
		temp := 0.3
		c, err := NewStructuredChatClient(StructuredChatConfig{BaseURL: "http://l/v1", Model: "qwen3:8b", SchemaName: "s", Schema: schema,
			Setting: JudgeSetting{Temperature: &temp}})
		require.NoError(t, err)
		oc := c.(*openAIChatClient)
		assert.Equal(t, 0.3, *oc.temperature)
		assert.Equal(t, "none", oc.thinking.ReasoningEffort, "route default, the env var is the judge's")
	})
	for name, cfg := range map[string]StructuredChatConfig{
		"no base URL":   {Model: "m", SchemaName: "s", Schema: schema},
		"bad scheme":    {BaseURL: "file:///x", Model: "m", SchemaName: "s", Schema: schema},
		"no schema":     {BaseURL: "http://l/v1", Model: "m"},
		"reserved key":  {BaseURL: "http://l/v1", Model: "m", SchemaName: "s", Schema: schema, Options: map[string]string{"messages": "x"}},
		"bad effort":    {BaseURL: "http://l/v1", Model: "m", SchemaName: "s", Schema: schema, Setting: JudgeSetting{ReasoningEffort: "a b"}},
		"bad max_token": {BaseURL: "http://l/v1", Model: "m", SchemaName: "s", Schema: schema, Options: map[string]string{"max_tokens": "-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewStructuredChatClient(cfg)
			require.Error(t, err)
		})
	}
}
