package eval

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A chat endpoint shared by the eval and lexicon roles may carry the lexicon's
// web_search options: the judge never forwards them.
func TestParseChatOptionsSkipsStepOwnedOptions(t *testing.T) {
	p, err := parseChatOptions(map[string]string{"web_search": "true", "web_search_context_size": "high", "top_k": "20"})
	require.NoError(t, err)
	assert.NotContains(t, p.Extra, "web_search")
	assert.NotContains(t, p.Extra, "web_search_context_size")
	assert.Contains(t, p.Extra, "top_k")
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
