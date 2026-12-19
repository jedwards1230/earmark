package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/jedwards1230/earmark/internal/recipe"
)

// ─── Model registry (CONTRACT §2.18) ──────────────────────────────────────────
//
// MODELS_FILE names a YAML file pinning, per pipeline step, what the model
// behind that step is expected to be. It does NOT duplicate the AI endpoint
// registry (§2.14): where to send a request, and the model id / LiteLLM alias
// to ask for, still come from AI_ENDPOINTS + AI_ROLES. The registry adds what
// those cannot say — which model is expected to ANSWER for that alias, the
// revision it is pinned to, and the prompt version the step should run — and
// those values go into the step's provenance recipe (§1.9). Upgrading a model
// is a one-line PR to this file.
//
//	steps:
//	  propose:                       # the eval judge (AI_ROLES.eval)
//	    alias: earmark-judge         # optional; must equal the eval endpoint's model
//	    expected_model: anthropic/claude-haiku-4-5-20251001
//	    revision: "20251001"
//	    prompt_version: judge@v2     # optional; checked against the code's prompt
//	  embed:                         # AI_ROLES.embeddings
//	    expected_model: nomic-embed-text
//	    revision: sha256:0a109f422b47
//	  asr:                           # recorded only; the ASR runner owns its recipe
//	    expected_model: nvidia/parakeet-tdt-1.1b
//	  decide:                        # AI_ROLES.decide (a systemone endpoint)
//	    alias: jev-1.13.0
//	    params:
//	      usd_per_mtok_in: 0.042     # cost estimate when the gateway reports none
//	      apply_p: 0.85              # decide policy (CONTRACT §2.19); optional
//	audio_vote:                      # optional: `earmark decide --audio-vote` (CONTRACT §2.19)
//	  rule: asr_vote@v2              # the vote rule (finding_asr_votes.detail.rule) it counts
//	  models:                        # every pilot model that must agree (≥ 2)
//	    - {model_id: <hf model id>, revision: <hf commit>}
//
// Unset → no pins: recipes are still stamped, with the requested model as the
// expected one and no revision. A file that is unreadable, malformed, names an
// unknown step or field, or whose alias contradicts the endpoint registry is a
// startup error — the same fail-closed posture as AI_ENDPOINTS.

// ModelPin is one step's entry in the model registry. Empty fields are unpinned.
type ModelPin struct {
	// Alias, when set, must equal the model id the step's endpoint is
	// configured with (AI_ENDPOINTS) — an assertion that the two files agree.
	Alias string `yaml:"alias"`
	// ExpectedModel is the model that should answer for the alias: what the
	// endpoint reports in its response "model" field. It is the current
	// recipe's model_resolved, so a fallback answer becomes a different recipe.
	ExpectedModel string `yaml:"expected_model"`
	// Revision pins the weights: HF commit, .nemo sha256, Ollama digest,
	// provider snapshot id.
	Revision string `yaml:"revision"`
	// PromptVersion, when set, is the prompt version this deployment expects
	// the step to run; a mismatch with the code is logged at startup.
	PromptVersion string `yaml:"prompt_version"`
	// Params are step-specific settings. ParseModelRegistry accepts only
	// known keys (knownPinParams): usd_per_mtok_in (decide, scan), a
	// non-negative number; on the propose step the judge request params
	// reasoning_effort / chat_template_kwargs / temperature; and on the
	// decide step the decide policy keys (DecidePolicyParams).
	Params map[string]any `yaml:"params"`
}

// ParamUSDPerMTokIn is the per-million-input-token price used to estimate a
// System One call's cost when the gateway reports none (CONTRACT §2.18).
const ParamUSDPerMTokIn = "usd_per_mtok_in"

// FloatParam returns a numeric param; ok=false when absent.
func (p ModelPin) FloatParam(key string) (float64, bool) {
	v, ok := p.Params[key]
	if !ok {
		return 0, false
	}
	f, ok := toFloat(v)
	return f, ok
}

// ParamFloat reads a numeric param value (an int from YAML, a float64 from
// JSON or a flag); ok=false for anything else.
func ParamFloat(v any) (float64, bool) { return toFloat(v) }

// ParseParamValue types a --param / --policy flag value: a number is a
// float64, true/false a bool, anything else the string.
func ParseParamValue(v string) any {
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	if b, err := strconv.ParseBool(v); err == nil && (v == "true" || v == "false") {
		return b
	}
	return v
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// ModelRegistry is the parsed MODELS_FILE.
type ModelRegistry struct {
	Steps map[string]ModelPin `yaml:"steps"`
	// AudioVote configures the decide step's audio-vote rung (CONTRACT §2.19
	// "Audio-vote rung"); nil = not configured.
	AudioVote *AudioVoteConfig `yaml:"audio_vote"`
}

// AudioVoteConfig is the audio-vote rung's configuration: the vote rule it
// counts (finding_asr_votes.detail->>'rule') and the second-ASR models whose
// current votes must agree. Both are part of the rung's decide recipe, so a
// change of either is a new recipe.
type AudioVoteConfig struct {
	Rule   string           `yaml:"rule"`
	Models []AudioVoteModel `yaml:"models"`
}

// AudioVoteModel is one pilot model the audio-vote rung counts: its model id
// (finding_asr_votes.model_id) and the revision it is pinned to
// (finding_asr_votes.model_revision). A vote by another revision is ignored.
type AudioVoteModel struct {
	ModelID  string `yaml:"model_id"`
	Revision string `yaml:"revision"`
}

// String is the model as the --audio-model flag spells it: <model_id>@<revision>.
func (m AudioVoteModel) String() string { return m.ModelID + "@" + m.Revision }

// MinAudioVoteModels is how many models the audio-vote rung needs: agreement
// of one model with itself is no agreement.
const MinAudioVoteModels = 2

// Validate requires a rule and at least MinAudioVoteModels models, each with
// a model id and a revision free of whitespace (and of "@" in the id, the
// flag's separator), no model id listed twice: two revisions of one model are
// one opinion, not two.
func (a AudioVoteConfig) Validate() error {
	if r := strings.TrimSpace(a.Rule); r == "" || r != a.Rule || strings.ContainsAny(r, " \t\r\n") {
		return fmt.Errorf("audio_vote.rule %q must be a non-empty token without whitespace", a.Rule)
	}
	if len(a.Models) < MinAudioVoteModels {
		return fmt.Errorf("audio_vote.models lists %d model(s); need at least %d", len(a.Models), MinAudioVoteModels)
	}
	seen := map[string]bool{}
	for i, m := range a.Models {
		switch {
		case !audioToken(m.ModelID) || strings.Contains(m.ModelID, "@"):
			return fmt.Errorf("audio_vote.models[%d].model_id %q must be a non-empty id without whitespace or '@'", i, m.ModelID)
		case !audioToken(m.Revision):
			return fmt.Errorf("audio_vote.models[%d].revision %q must be a non-empty revision without whitespace", i, m.Revision)
		case seen[m.ModelID]:
			return fmt.Errorf("audio_vote.models lists %q twice", m.ModelID)
		}
		seen[m.ModelID] = true
	}
	return nil
}

func audioToken(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsAny(s, " \t\r\n")
}

// ParseAudioModelFlag reads one --audio-model value, <model_id>@<revision>
// (split at the last "@").
func ParseAudioModelFlag(s string) (AudioVoteModel, error) {
	i := strings.LastIndex(s, "@")
	if i <= 0 || i == len(s)-1 {
		return AudioVoteModel{}, fmt.Errorf("--audio-model %q must be <model_id>@<revision>", s)
	}
	return AudioVoteModel{ModelID: s[:i], Revision: s[i+1:]}, nil
}

// AudioVote is the audio-vote rung's configuration (nil when MODELS_FILE has
// no audio_vote block).
func (c *Config) AudioVote() *AudioVoteConfig {
	if c == nil || c.Models == nil {
		return nil
	}
	return c.Models.AudioVote
}

// stepRole maps the steps backed by an AI_ROLES endpoint to that role.
var stepRole = map[string]string{
	recipe.StepPropose: roleEval,
	recipe.StepEmbed:   roleEmbeddings,
	recipe.StepDecide:  roleDecide,
	recipe.StepScan:    roleScan,
	recipe.StepLexicon: roleLexicon,
}

// ParseModelRegistry decodes and validates a model registry document. Unknown
// fields and unknown steps are errors: a typo must not silently unpin a model.
func ParseModelRegistry(r io.Reader) (*ModelRegistry, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var reg ModelRegistry
	if err := dec.Decode(&reg); err != nil {
		if errors.Is(err, io.EOF) {
			return &ModelRegistry{}, nil
		}
		return nil, fmt.Errorf("decode model registry: %w", err)
	}
	var unknown []string
	for step := range reg.Steps {
		if !recipe.KnownStep(step) {
			unknown = append(unknown, step)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("model registry: unknown step(s) %s (known: %s)",
			strings.Join(unknown, ", "), strings.Join(recipe.Steps, ", "))
	}
	for step, pin := range reg.Steps {
		if err := validatePinParams(step, pin.Params); err != nil {
			return nil, fmt.Errorf("model registry: steps.%s.params%w", step, err)
		}
	}
	if reg.AudioVote != nil {
		if err := reg.AudioVote.Validate(); err != nil {
			return nil, fmt.Errorf("model registry: %w", err)
		}
	}
	return &reg, nil
}

// Decide policy params (CONTRACT §2.19 "Decide policy"): the decide step's
// apply/reject rule, settable per model on the decide step only (a
// model_settings row's params, or MODELS_FILE steps.decide.params). This
// package checks each key's type and range; internal/decide checks the
// policy as a whole (known evidence kinds, reject_p < apply_p once merged with
// the model's preset) before any run, and `earmark models set` before storing.
const (
	// ParamApplyP: p at or above it may apply (with allowed evidence); [0, 1].
	ParamApplyP = "apply_p"
	// ParamRejectP: p at or below it rejects; [0, 1].
	ParamRejectP = "reject_p"
	// ParamApplyEvidence: the text-evidence kinds an apply needs — a list, or
	// a comma-separated string ("asin_verbatim,exact_repeat").
	ParamApplyEvidence = "apply_evidence"
	// ParamRejectRequiresLowercase: a reject also needs an all-lowercase
	// replacement (or p < reject_floor); otherwise it holds. A boolean.
	ParamRejectRequiresLowercase = "reject_requires_lowercase"
	// ParamRejectFloor: with reject_requires_lowercase, p below it rejects
	// whatever the case; [0, 1].
	ParamRejectFloor = "reject_floor"
	// ParamLexiconApplyP: with book_lexicon in apply_evidence, the p at or
	// above which a hold the book's lexicon supports is applied; [0, 1]
	// (CONTRACT §2.19 "Book lexicon evidence").
	ParamLexiconApplyP = "lexicon_apply_p"
)

// DecidePolicyParams are the decide policy keys, in display order.
var DecidePolicyParams = []string{
	ParamApplyP, ParamRejectP, ParamApplyEvidence, ParamRejectRequiresLowercase, ParamRejectFloor,
	ParamLexiconApplyP,
}

// IsDecidePolicyParam reports whether key is a decide policy key.
func IsDecidePolicyParam(key string) bool {
	for _, k := range DecidePolicyParams {
		if k == key {
			return true
		}
	}
	return false
}

// StringList reads a list-valued param: a list of strings (YAML/JSON) or a
// comma-separated string (a --param flag). Elements are trimmed; an empty
// element, a non-string element or an empty list is an error.
func StringList(v any) ([]string, error) {
	var raw []string
	switch t := v.(type) {
	case string:
		raw = strings.Split(t, ",")
	case []string:
		raw = t
	case []any:
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("must be a list of strings, got element %v", e)
			}
			raw = append(raw, s)
		}
	default:
		return nil, fmt.Errorf("must be a list of strings or a comma-separated string, got %v", v)
	}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" || strings.ContainsAny(s, " \t\r\n") {
			return nil, fmt.Errorf("has an empty or blank-containing element in %v", v)
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, errors.New("must not be empty")
	}
	return out, nil
}

// pinParamError is a params validation failure. Its message starts with the
// key path suffix (": unknown key …" or ".<key> must be …") so callers can
// prefix the location ("steps.decide.params", "--param").
type pinParamError struct{ msg string }

func (e *pinParamError) Error() string { return e.msg }

// Judge thinking params (CONTRACT §2.15 "Thinking controls"): the propose
// step's per-model reasoning knobs, settable on the propose step only (a
// model_settings row's params, or MODELS_FILE steps.propose.params). They
// outrank the deployment-wide EVAL_REASONING_EFFORT / EVAL_CHAT_TEMPLATE_KWARGS,
// so the knobs travel with the model they were tuned for.
const (
	// ParamReasoningEffort is the judge request's reasoning_effort: "auto"
	// (the route default), "omit" (never sent), or any other token sent
	// verbatim ("none", "low", "medium", "high", …). A string.
	ParamReasoningEffort = "reasoning_effort"
	// ParamChatTemplateKwargs is the judge request's chat_template_kwargs:
	// "auto", "omit", or a JSON object (an object value, or its JSON text).
	ParamChatTemplateKwargs = "chat_template_kwargs"
	// ParamTemperature is the judge request's temperature, a non-negative
	// number. It outranks the endpoint's temperature option and the route
	// default (0 locally, omitted on hosted routes; CONTRACT §2.15).
	ParamTemperature = "temperature"
	// ParamJudgePrompt selects the judge prompt version on the propose step:
	// "v2" (the default) or "v3" (judge@v3, the book record block; CONTRACT
	// §2.15 "Book context"). `earmark eval --judge-prompt` outranks it for
	// one run.
	ParamJudgePrompt = "judge_prompt"
)

// Book lexicon params (CONTRACT §2.21): the lexicon step's own knobs, on a
// model_settings row or MODELS_FILE steps.lexicon.params. web_search and
// web_search_context_size are also accepted as the lexicon endpoint's
// AI_ENDPOINTS options (strings there); a per-run flag outranks both.
const (
	// ParamWebSearch turns on the provider's web search for the request
	// (LiteLLM web_search_options). A boolean; default false.
	ParamWebSearch = "web_search"
	// ParamWebSearchContextSize is web_search_options.search_context_size:
	// "low", "medium" (the default) or "high".
	ParamWebSearchContextSize = "web_search_context_size"
	// ParamMaxTerms caps the terms asked for and kept, 1..MaxLexiconTerms
	// (default 150).
	ParamMaxTerms = "max_terms"
	// MaxLexiconTerms is the largest max_terms accepted.
	MaxLexiconTerms = 500
)

// LexiconRunParams are the lexicon params that shape the request rather than
// say which model answers: a per-run --endpoint/--model override keeps the
// configured ones (CarryPinParams) while it replaces the pin.
var LexiconRunParams = []string{ParamWebSearch, ParamWebSearchContextSize, ParamMaxTerms}

// WebSearchContextSizeParam reads a web_search_context_size value: "low",
// "medium" or "high", any case, returned lower-cased.
func WebSearchContextSizeParam(v any) (string, error) {
	s, ok := v.(string)
	if ok {
		switch l := strings.ToLower(strings.TrimSpace(s)); l {
		case "low", "medium", "high":
			return l, nil
		}
	}
	return "", fmt.Errorf("must be \"low\", \"medium\" or \"high\", got %v", v)
}

// MaxTermsParam reads a max_terms value: an integer in 1..MaxLexiconTerms
// (an int from YAML, a float64 from JSON or a --param flag).
func MaxTermsParam(v any) (int, error) {
	f, ok := toFloat(v)
	if !ok || f != math.Trunc(f) || f < 1 || f > MaxLexiconTerms {
		return 0, fmt.Errorf("must be an integer in 1..%d, got %v", MaxLexiconTerms, v)
	}
	return int(f), nil
}

// JudgePromptParam reads a judge_prompt param: "v2" or "v3" (also
// "judge@v2" / "judge@v3"), any case, returned as "v2" / "v3".
func JudgePromptParam(v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("must be \"v2\" or \"v3\", got %v", v)
	}
	switch p := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "judge@"); p {
	case "v2", "v3":
		return p, nil
	}
	return "", fmt.Errorf("must be \"v2\" or \"v3\", got %q", s)
}

// knownPinParams are the param keys a step accepts: usd_per_mtok_in on any
// step, plus the step's own keys.
func knownPinParams(step string) []string {
	switch step {
	case recipe.StepPropose:
		return []string{ParamUSDPerMTokIn, ParamReasoningEffort, ParamChatTemplateKwargs, ParamTemperature, ParamJudgePrompt}
	case recipe.StepDecide:
		return append([]string{ParamUSDPerMTokIn}, DecidePolicyParams...)
	case recipe.StepLexicon:
		return []string{ParamUSDPerMTokIn, ParamReasoningEffort, ParamChatTemplateKwargs, ParamTemperature,
			ParamWebSearch, ParamWebSearchContextSize, ParamMaxTerms}
	}
	return []string{ParamUSDPerMTokIn}
}

// validatePinParams accepts only the step's known pin params (knownPinParams)
// with valid values. Shared by MODELS_FILE and the runtime model settings
// (CONTRACT §2.20) so both refuse the same input.
func validatePinParams(step string, params map[string]any) error {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	known := knownPinParams(step)
	for _, k := range keys {
		v := params[k]
		if !slices.Contains(known, k) {
			// A misspelt key must not silently fall back to a default.
			return &pinParamError{fmt.Sprintf(": unknown key %q (known for %s: %s)", k, step, strings.Join(known, ", "))}
		}
		switch k {
		case ParamUSDPerMTokIn:
			if f, ok := toFloat(v); !ok || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
				return &pinParamError{fmt.Sprintf(".%s must be a non-negative number, got %v", k, v)}
			}
		case ParamReasoningEffort:
			if _, err := ReasoningEffortParam(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		case ParamChatTemplateKwargs:
			if _, err := ChatTemplateKwargsParam(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		case ParamTemperature:
			if _, err := TemperatureParam(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		case ParamJudgePrompt:
			if _, err := JudgePromptParam(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		case ParamApplyP, ParamRejectP, ParamRejectFloor, ParamLexiconApplyP:
			if f, ok := toFloat(v); !ok || f < 0 || f > 1 || math.IsNaN(f) {
				return &pinParamError{fmt.Sprintf(".%s must be a number in [0, 1], got %v", k, v)}
			}
		case ParamWebSearchContextSize:
			if _, err := WebSearchContextSizeParam(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		case ParamMaxTerms:
			if _, err := MaxTermsParam(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		case ParamRejectRequiresLowercase, ParamWebSearch:
			if _, ok := v.(bool); !ok {
				return &pinParamError{fmt.Sprintf(".%s must be true or false, got %v", k, v)}
			}
		case ParamApplyEvidence:
			if _, err := StringList(v); err != nil {
				return &pinParamError{fmt.Sprintf(".%s %v", k, err)}
			}
		}
	}
	return nil
}

// TemperatureParam reads a temperature param: a finite non-negative number
// (an int from YAML, a float64 from JSON or a --param flag). A string such as
// "zero" is refused rather than silently leaving the route default.
func TemperatureParam(v any) (float64, error) {
	f, ok := toFloat(v)
	if !ok || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("must be a non-negative number, got %v", v)
	}
	return f, nil
}

// ReasoningEffortParam reads a reasoning_effort param: a non-empty string
// token with no whitespace ("auto", "omit", "none", "low", …), trimmed.
// Numbers and other types are refused: a typo must not turn into a request
// field the provider rejects at run time.
func ReasoningEffortParam(v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("must be a string (auto, omit, none, low, medium, high, …), got %v", v)
	}
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("must be a non-empty token without whitespace, got %q", v)
	}
	return s, nil
}

// ChatTemplateKwargsParam reads a chat_template_kwargs param and returns it
// as text: "auto" or "omit" (lower-cased), or the JSON of an object. It
// accepts an object (YAML / a JSON params document) or a string holding
// "auto", "omit" or a JSON object (a --param flag).
func ChatTemplateKwargsParam(v any) (string, error) {
	// An empty object is refused: the judge request drops an empty
	// chat_template_kwargs (omitempty), so it could never take effect.
	const want = "must be \"auto\", \"omit\" or a non-empty JSON object"
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			return "", fmt.Errorf("%s (use omit), got {}", want)
		}
		b, err := json.Marshal(t)
		if err != nil {
			return "", fmt.Errorf("must be a JSON object: %w", err)
		}
		return string(b), nil
	case string:
		s := strings.TrimSpace(t)
		if l := strings.ToLower(s); l == "auto" || l == "omit" {
			return l, nil
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(s), &obj); err != nil || len(obj) == 0 {
			return "", fmt.Errorf("%s, got %q", want, t)
		}
		return s, nil
	}
	return "", fmt.Errorf("%s, got %v", want, v)
}

// loadModelRegistry reads MODELS_FILE into c.Models and checks every pinned
// alias against the endpoint the step's role is bound to. Unset → empty.
func (c *Config) loadModelRegistry() error {
	path := strings.TrimSpace(os.Getenv("MODELS_FILE"))
	if path == "" {
		c.Models = &ModelRegistry{}
		return nil
	}
	// The path is the operator's own MODELS_FILE setting, read once at startup —
	// the same trust level as every other env var; there is no untrusted input.
	raw, err := os.ReadFile(path) // #nosec G304 G703 -- operator-supplied config path
	if err != nil {
		return fmt.Errorf("MODELS_FILE: %w", err)
	}
	reg, err := ParseModelRegistry(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("MODELS_FILE %s: %w", path, err)
	}
	c.Models = reg
	return c.checkModelAliases()
}

// checkModelAliases rejects a pinned alias that contradicts the model the
// step's endpoint is configured to request.
func (c *Config) checkModelAliases() error {
	for step, pin := range c.Models.Steps {
		if pin.Alias == "" {
			continue
		}
		configured, ok := c.stepModel(step)
		if !ok {
			continue // no endpoint for this step here; nothing to contradict
		}
		if configured != pin.Alias {
			return fmt.Errorf("MODELS_FILE: steps.%s.alias is %q but the configured endpoint requests %q",
				step, pin.Alias, configured)
		}
	}
	return nil
}

// stepModel is the model id this deployment requests for a step: the model of
// the endpoint bound to the step's role, or for propose the EVAL_CHAT_MODEL
// fallback (CONTRACT §2.15).
func (c *Config) stepModel(step string) (string, bool) {
	role, ok := stepRole[step]
	if !ok {
		return "", false
	}
	if ep, ok := c.endpointForRole(role); ok {
		return ep.Model, true
	}
	if step == recipe.StepPropose {
		if m := strings.TrimSpace(os.Getenv("EVAL_CHAT_MODEL")); m != "" {
			return m, true
		}
	}
	return "", false
}

// ModelPin returns the registry entry for a step (zero value when unpinned or
// when no registry is loaded).
func (c *Config) ModelPin(step string) ModelPin {
	if c == nil || c.Models == nil {
		return ModelPin{}
	}
	return c.Models.Steps[step]
}
