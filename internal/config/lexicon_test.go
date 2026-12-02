package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jedwards1230/earmark/internal/recipe"
)

// The lexicon role (CONTRACT §2.21) binds a chat endpoint, is optional, and
// is validated like eval.
func TestLoadConfig_LexiconRole(t *testing.T) {
	const endpoints = `[
		{"id":"embed-1","type":"embeddings","backend":"ollama","baseURL":"http://ollama:11434/v1","model":"nomic-embed-text"},
		{"id":"lex","type":"chat","backend":"openai-compat","baseURL":"http://litellm:4000/v1","model":"anthropic/claude-test","options":{"web_search":"true","web_search_context_size":"high"}},
		{"id":"jev","type":"systemone","backend":"openai-compat","baseURL":"http://litellm:4000/typesafe","model":"jev-1.13.0"}
	]`
	tests := []struct {
		name    string
		roles   string
		eps     string
		wantErr string
	}{
		{name: "bound to a chat endpoint", roles: `{"embeddings":"embed-1","lexicon":"lex"}`, eps: endpoints},
		{name: "absent is off", roles: `{"embeddings":"embed-1"}`, eps: endpoints},
		{name: "unknown id", roles: `{"embeddings":"embed-1","lexicon":"nope"}`, eps: endpoints, wantErr: "AI_ROLES.lexicon"},
		{name: "not a chat endpoint", roles: `{"embeddings":"embed-1","lexicon":"jev"}`, eps: endpoints, wantErr: "AI_ROLES.lexicon"},
		{
			name:  "a non-boolean web_search option is fatal",
			roles: `{"embeddings":"embed-1","lexicon":"lex"}`,
			eps: `[{"id":"embed-1","type":"embeddings","backend":"ollama","baseURL":"http://o/v1","model":"m"},
				{"id":"lex","type":"chat","backend":"openai-compat","baseURL":"http://l/v1","model":"x","options":{"web_search":"sometimes"}}]`,
			wantErr: "web_search",
		},
		{
			name:  "a bad context size is fatal",
			roles: `{"embeddings":"embed-1","lexicon":"lex"}`,
			eps: `[{"id":"embed-1","type":"embeddings","backend":"ollama","baseURL":"http://o/v1","model":"m"},
				{"id":"lex","type":"chat","backend":"openai-compat","baseURL":"http://l/v1","model":"x","options":{"web_search_context_size":"huge"}}]`,
			wantErr: "web_search_context_size",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearContractEnvVars(t)
			t.Setenv("DATABASE_URL", "postgres://u:p@h:5432/db")
			t.Setenv("AI_ENDPOINTS", tc.eps)
			t.Setenv("AI_ROLES", tc.roles)
			cfg, err := LoadConfig()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			ep, ok := cfg.LexiconEndpoint()
			if cfg.AIRoles.Lexicon == "" {
				assert.False(t, ok)
				assert.Equal(t, SourceUnset, cfg.StepSource(recipe.StepLexicon))
				return
			}
			require.True(t, ok)
			assert.Equal(t, "lex", ep.ID)
			assert.Equal(t, "lexicon", cfg.RoleForEndpoint("lex"))
			m, ok := cfg.StepModel(recipe.StepLexicon)
			require.True(t, ok)
			assert.Equal(t, "anthropic/claude-test", m)
		})
	}
}

// lexicon is a settable step (CONTRACT §2.20): a chat endpoint, its own
// params, the role rebound by a setting.
func TestLexiconStepSetting(t *testing.T) {
	base := &Config{
		AIEndpoints: []AIEndpoint{
			{ID: "embed-1", Type: AIEndpointTypeEmbeddings, BaseURL: "http://o/v1", Model: "nomic"},
			{ID: "judge", Type: AIEndpointTypeChat, BaseURL: "http://l/v1", Model: "anthropic/claude-haiku"},
			{ID: "jev", Type: AIEndpointTypeSystemOne, BaseURL: "http://l/typesafe", Model: "jev-1.13.0"},
		},
		AIRoles: &AIRoles{Embeddings: "embed-1", Eval: "judge"},
		Models:  &ModelRegistry{Steps: map[string]ModelPin{}},
	}
	assert.Contains(t, SettingSteps, recipe.StepLexicon)

	eff, err := base.WithStepSettings(StepSetting{
		Step: recipe.StepLexicon, EndpointID: "judge", Model: "anthropic/claude-sonnet",
		Params: map[string]any{ParamWebSearch: true, ParamMaxTerms: 80.0, ParamWebSearchContextSize: "low"},
	})
	require.NoError(t, err)
	ep, ok := eff.LexiconEndpoint()
	require.True(t, ok)
	assert.Equal(t, "anthropic/claude-sonnet", ep.Model)
	assert.Equal(t, "judge", ep.BaseID, "another model on a shared endpoint is a synthesized copy")
	judge, _ := eff.EvalEndpoint()
	assert.Equal(t, "anthropic/claude-haiku", judge.Model, "the judge keeps its model")
	assert.Equal(t, true, eff.ModelPin(recipe.StepLexicon).Params[ParamWebSearch])
	assert.Equal(t, SourceDB, eff.StepSource(recipe.StepLexicon))

	for _, tc := range []struct {
		name   string
		s      StepSetting
		errHas string
	}{
		{name: "systemone endpoint", s: StepSetting{Step: recipe.StepLexicon, EndpointID: "jev", Model: "jev-1.13.0"}, errHas: "needs a \"chat\" endpoint"},
		{name: "non-bool web_search", s: StepSetting{Step: recipe.StepLexicon, EndpointID: "judge", Model: "m", Params: map[string]any{ParamWebSearch: "yes"}}, errHas: "web_search"},
		{name: "max_terms out of range", s: StepSetting{Step: recipe.StepLexicon, EndpointID: "judge", Model: "m", Params: map[string]any{ParamMaxTerms: 501.0}}, errHas: "max_terms"},
		{name: "fractional max_terms", s: StepSetting{Step: recipe.StepLexicon, EndpointID: "judge", Model: "m", Params: map[string]any{ParamMaxTerms: 1.5}}, errHas: "max_terms"},
		{name: "a judge-only param", s: StepSetting{Step: recipe.StepLexicon, EndpointID: "judge", Model: "m", Params: map[string]any{ParamJudgePrompt: "v3"}}, errHas: "unknown key"},
		{name: "a lexicon param on propose", s: StepSetting{Step: recipe.StepPropose, EndpointID: "judge", Model: "m", Params: map[string]any{ParamWebSearch: true}}, errHas: "unknown key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, base.ValidateStepSetting(tc.s), tc.errHas)
		})
	}
}

func TestLexiconParamParsers(t *testing.T) {
	for v, want := range map[any]string{"low": "low", " HIGH ": "high", "Medium": "medium"} {
		got, err := WebSearchContextSizeParam(v)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, v := range []any{"", "max", 1, nil} {
		_, err := WebSearchContextSizeParam(v)
		assert.Error(t, err, "%v", v)
	}
	for v, want := range map[any]int{1: 1, 150.0: 150, int64(500): 500} {
		got, err := MaxTermsParam(v)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, v := range []any{0, 501, 2.5, "150", -1} {
		_, err := MaxTermsParam(v)
		assert.Error(t, err, "%v", v)
	}
}

// MODELS_FILE accepts steps.lexicon with its params.
func TestModelRegistryLexicon(t *testing.T) {
	reg, err := ParseModelRegistry(strings.NewReader(`steps:
  lexicon:
    expected_model: anthropic/claude-sonnet-20261101
    params: {web_search: true, max_terms: 120, web_search_context_size: high}
`))
	require.NoError(t, err)
	assert.Equal(t, 120, reg.Steps[recipe.StepLexicon].Params[ParamMaxTerms])
	_, err = ParseModelRegistry(strings.NewReader("steps:\n  lexicon:\n    params: {max_terms: 9000}\n"))
	require.ErrorContains(t, err, "max_terms")
}
