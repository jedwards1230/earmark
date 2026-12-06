package lexicon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/eval"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// ProviderLiteLLM names the LiteLLM driver (book_lexicons.provider).
const ProviderLiteLLM = "litellm"

// Driver defaults (CONTRACT §2.21).
const (
	// DefaultMaxTerms is the term cap when nothing sets max_terms.
	DefaultMaxTerms = 150
	// DefaultMaxTokens is max_tokens when the endpoint options set none: a
	// 150-term reply is ~10k tokens, and a hosted reasoning model spends
	// part of the same budget thinking. A reply cut at the cap fails closed
	// (truncated); raise the endpoint's max_tokens option or lower max_terms.
	DefaultMaxTokens = 16384
	// DefaultCallTimeout bounds one attempt: web search makes a call slow.
	DefaultCallTimeout = 5 * time.Minute
	// DefaultRetries is the extra attempts after a retryable failure (429,
	// 5xx, a timeout, a transport error — eval.CallPolicy.RetryDelay).
	DefaultRetries = 2
	// DefaultSearchContextSize is web_search_options.search_context_size.
	DefaultSearchContextSize = "medium"
)

// optionWebSearchOptions is the LiteLLM request field the driver sets from
// its web_search switch. An endpoint option of that name would search
// without the switch saying so (and without the stored web_search flag), so
// the driver refuses it.
const optionWebSearchOptions = "web_search_options"

// LiteLLMConfig configures the LiteLLM driver: one OpenAI-compatible chat
// endpoint (typically the LiteLLM proxy) and the step's knobs.
type LiteLLMConfig struct {
	BaseURL string
	Model   string
	APIKey  string
	// Options are the endpoint's AI_ENDPOINTS options (CONTRACT §2.14).
	Options map[string]string
	// Setting is the lexicon model setting's request knobs (reasoning_effort,
	// chat_template_kwargs, temperature).
	Setting eval.JudgeSetting
	// ExpectedModel / Revision are the step's pin (MODELS_FILE or a model
	// setting); recorded in the recipe.
	ExpectedModel string
	Revision      string
	// WebSearch sends web_search_options with SearchContextSize ("" →
	// DefaultSearchContextSize). Whether it searches depends on the routed
	// model and provider (CONTRACT §2.21 "Web search").
	WebSearch         bool
	SearchContextSize string
	// MaxTerms caps the terms asked for and kept (<= 0 → DefaultMaxTerms).
	MaxTerms int
	// Policy bounds and retries each call (a zero Timeout →
	// DefaultCallTimeout; Retries as given).
	Policy eval.CallPolicy
}

// LiteLLM is the chat-completions driver.
type LiteLLM struct {
	cfg  LiteLLMConfig
	chat eval.StructuredChatClient
}

// NewLiteLLM validates cfg and builds the driver. A bad base URL, option or
// knob is an error here, before any call.
func NewLiteLLM(cfg LiteLLMConfig) (*LiteLLM, error) {
	if _, ok := cfg.Options[optionWebSearchOptions]; ok {
		return nil, fmt.Errorf("lexicon endpoint option %q is set by earmark: use the web_search option or param instead", optionWebSearchOptions)
	}
	if cfg.MaxTerms <= 0 {
		cfg.MaxTerms = DefaultMaxTerms
	}
	if cfg.MaxTerms > config.MaxLexiconTerms {
		return nil, fmt.Errorf("max_terms %d is over %d", cfg.MaxTerms, config.MaxLexiconTerms)
	}
	var extra map[string]any
	if cfg.WebSearch {
		size, err := config.WebSearchContextSizeParam(cmp.Or(cfg.SearchContextSize, DefaultSearchContextSize))
		if err != nil {
			return nil, fmt.Errorf("web_search_context_size %w", err)
		}
		cfg.SearchContextSize = size
		extra = map[string]any{optionWebSearchOptions: map[string]any{"search_context_size": size}}
	} else {
		cfg.SearchContextSize = ""
	}
	if cfg.Policy.Timeout <= 0 {
		cfg.Policy.Timeout = DefaultCallTimeout
	}
	chat, err := eval.NewStructuredChatClient(eval.StructuredChatConfig{
		BaseURL: cfg.BaseURL, Model: cfg.Model, APIKey: cfg.APIKey,
		Options: cfg.Options, OwnedOptions: []string{config.ParamWebSearch, config.ParamWebSearchContextSize},
		Setting: cfg.Setting, Step: recipe.StepLexicon,
		SchemaName: SchemaName, Schema: ResponseSchema(),
		DefaultMaxTokens: DefaultMaxTokens, Extra: extra,
	})
	if err != nil {
		return nil, fmt.Errorf("lexicon chat client: %w", err)
	}
	return &LiteLLM{cfg: cfg, chat: chat}, nil
}

// Model is the model id this driver requests.
func (p *LiteLLM) Model() string { return p.chat.Model() }

// MaxTerms is the term cap this driver asks for and keeps.
func (p *LiteLLM) MaxTerms() int { return p.cfg.MaxTerms }

// WebSearch reports whether this driver asks the provider to search the web.
func (p *LiteLLM) WebSearch() bool { return p.cfg.WebSearch }

// Recipe is the lexicon recipe this driver's answers are made under: the
// requested model, the expected one (the pin, else the requested), the prompt
// and every request field that shapes the reply (max_tokens excluded: a reply
// that hits it is an error, never a lexicon), plus the driver, the term cap
// and the web-search switch.
func (p *LiteLLM) Recipe() recipe.Recipe {
	params := maps.Clone(p.chat.RequestParams())
	delete(params, "max_tokens")
	params["provider"] = ProviderLiteLLM
	params["max_terms"] = p.cfg.MaxTerms
	params["web_search"] = p.cfg.WebSearch
	return recipe.Recipe{
		Step:          recipe.StepLexicon,
		StepVersion:   StepVersion,
		CodeVersion:   recipe.CodeVersion(),
		ModelAlias:    p.chat.Model(),
		ModelResolved: cmp.Or(p.cfg.ExpectedModel, p.chat.Model()),
		ModelRevision: p.cfg.Revision,
		PromptVersion: PromptVersion,
		PromptSHA256:  PromptSHA256(),
		Params:        params,
	}
}

// Generate asks the model for req's lexicon. It fails closed: an unusable
// answer is an error, never an empty or partial Lexicon. Each attempt is
// bounded by the policy's timeout; a 429, a 5xx or a transport failure is retried with
// backoff (the judge's rule), anything about the reply itself is not. The
// reply must decode (DecodeTerms) or the call fails: nothing partial is
// returned.
func (p *LiteLLM) Generate(ctx context.Context, req Request) (Lexicon, error) {
	req, err := req.Normalize()
	if err != nil {
		return Lexicon{}, err
	}
	system, user := BuildPrompt(req, p.cfg.MaxTerms, p.cfg.WebSearch)
	comp, err := p.complete(ctx, system, user)
	if err != nil {
		if errors.Is(err, eval.ErrTruncatedResponse) {
			return Lexicon{}, fmt.Errorf("lexicon call: %w (raise the endpoint's max_tokens option, or lower max_terms)", err)
		}
		return Lexicon{}, fmt.Errorf("lexicon call: %w", err)
	}
	terms, dropped, err := DecodeTerms(comp.Content, p.cfg.MaxTerms)
	if err != nil {
		return Lexicon{}, err
	}
	lex := Lexicon{
		Terms: terms, Dropped: dropped, Provider: ProviderLiteLLM,
		ModelAlias: p.chat.Model(), ModelResolved: comp.ResolvedModel,
		WebSearch: p.cfg.WebSearch, PromptVersion: PromptVersion, PromptSHA256: PromptSHA256(),
		Recipe: p.Recipe(),
	}
	if comp.HasUsage || comp.HasCost {
		lex.Usage = &Usage{InputTokens: comp.InputTokens, OutputTokens: comp.OutputTokens}
		if comp.HasCost {
			c := comp.CostUSD
			lex.Usage.CostUSD = &c
		}
	}
	return lex, nil
}

func (p *LiteLLM) complete(ctx context.Context, system, user string) (eval.Completion, error) {
	for attempt := 0; ; attempt++ {
		actx, cancel := context.WithTimeout(ctx, p.cfg.Policy.Timeout)
		comp, err := p.chat.CompleteWithModel(actx, system, user)
		cancel()
		if err == nil {
			return comp, nil
		}
		wait, retry := p.cfg.Policy.RetryDelay(ctx, err, attempt)
		if !retry {
			return eval.Completion{}, err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return eval.Completion{}, fmt.Errorf("%w (after %v)", ctx.Err(), err)
		case <-t.C:
		}
	}
}

// RunOptions are a run's overrides of the step's configured knobs.
type RunOptions struct {
	// WebSearch, when non-nil, overrides the setting and endpoint option.
	WebSearch *bool
	// MaxTerms, when > 0, overrides the setting.
	MaxTerms int
	// Policy bounds and retries each call (zero → DefaultPolicy).
	Policy eval.CallPolicy
}

// DefaultPolicy is the call policy of a run that sets none.
func DefaultPolicy() eval.CallPolicy {
	return eval.CallPolicy{Timeout: DefaultCallTimeout, Retries: DefaultRetries}
}

// FromConfig builds the LiteLLM driver for cfg's lexicon step — cfg is the
// effective config, the step's model setting already applied (CONTRACT
// §2.20). Each knob resolves run option > the step's pin params (a model
// setting row, or MODELS_FILE steps.lexicon.params) > the endpoint's option
// (web_search, web_search_context_size) > the default. The bearer token is the
// endpoint's resolved key, else its options.apiKey, as the judge's
// (eval.EndpointAPIKey). ErrNotConfigured when the lexicon role is unbound.
func FromConfig(cfg *config.Config, o RunOptions) (*LiteLLM, error) {
	ep, ok := cfg.LexiconEndpoint()
	if !ok {
		return nil, ErrNotConfigured
	}
	pin := cfg.ModelPin(recipe.StepLexicon)
	lc := LiteLLMConfig{
		BaseURL: ep.BaseURL, Model: ep.Model, APIKey: eval.EndpointAPIKey(ep.APIKey, ep.Options), Options: ep.Options,
		ExpectedModel: pin.ExpectedModel, Revision: pin.Revision,
		Policy: o.Policy,
	}
	if lc.Policy == (eval.CallPolicy{}) {
		lc.Policy = DefaultPolicy()
	}
	var err error
	if lc.Setting, err = settingFromParams(pin.Params); err != nil {
		return nil, err
	}

	if v, ok := ep.Options[config.ParamWebSearch]; ok {
		if lc.WebSearch, err = strconv.ParseBool(strings.TrimSpace(v)); err != nil {
			return nil, fmt.Errorf("lexicon endpoint option %s must be true or false, got %q", config.ParamWebSearch, v)
		}
	}
	if v, ok := pin.Params[config.ParamWebSearch]; ok {
		b, isBool := v.(bool)
		if !isBool {
			return nil, fmt.Errorf("lexicon params.%s must be true or false, got %v", config.ParamWebSearch, v)
		}
		lc.WebSearch = b
	}
	if o.WebSearch != nil {
		lc.WebSearch = *o.WebSearch
	}

	lc.SearchContextSize = ep.Options[config.ParamWebSearchContextSize]
	if v, ok := pin.Params[config.ParamWebSearchContextSize]; ok {
		if lc.SearchContextSize, err = config.WebSearchContextSizeParam(v); err != nil {
			return nil, fmt.Errorf("lexicon params.%s %w", config.ParamWebSearchContextSize, err)
		}
	}

	if v, ok := pin.Params[config.ParamMaxTerms]; ok {
		if lc.MaxTerms, err = config.MaxTermsParam(v); err != nil {
			return nil, fmt.Errorf("lexicon params.%s %w", config.ParamMaxTerms, err)
		}
	}
	if o.MaxTerms > 0 {
		lc.MaxTerms = o.MaxTerms
	}
	return NewLiteLLM(lc)
}

// settingFromParams reads the request knobs from the lexicon pin params,
// with the parsers the setting was validated by (a value that slipped past —
// a hand-built config — still fails closed).
func settingFromParams(params map[string]any) (eval.JudgeSetting, error) {
	var s eval.JudgeSetting
	if v, ok := params[config.ParamReasoningEffort]; ok {
		effort, err := config.ReasoningEffortParam(v)
		if err != nil {
			return s, fmt.Errorf("lexicon params.%s %w", config.ParamReasoningEffort, err)
		}
		s.ReasoningEffort = effort
	}
	if v, ok := params[config.ParamChatTemplateKwargs]; ok {
		kwargs, err := config.ChatTemplateKwargsParam(v)
		if err != nil {
			return s, fmt.Errorf("lexicon params.%s %w", config.ParamChatTemplateKwargs, err)
		}
		s.ChatTemplateKwargs = kwargs
	}
	if v, ok := params[config.ParamTemperature]; ok {
		t, err := config.TemperatureParam(v)
		if err != nil {
			return s, fmt.Errorf("lexicon params.%s %w", config.ParamTemperature, err)
		}
		s.Temperature = &t
	}
	return s, nil
}
