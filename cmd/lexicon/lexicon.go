// Package lexicon implements `earmark lexicon`: generate a book's term list —
// the proper nouns and invented words a listener hears in it — for biasing the
// ASR (CONTRACT §2.21 "Book lexicon").
//
//   - `generate` reads the book from the database, asks the lexicon step's
//     provider, and prints the lexicon; with --yes it stores it too.
//   - `draft` needs no database at all: the book comes from flags and the
//     endpoint from flags, and the lexicon is printed. It is what a benchmark
//     calls.
package lexicon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/jedwards1230/earmark/cmd/models"
	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/decide"
	"github.com/jedwards1230/earmark/internal/eval"
	lex "github.com/jedwards1230/earmark/internal/lexicon"
	earmarklog "github.com/jedwards1230/earmark/internal/log"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// LexiconCmd is `earmark lexicon`.
var LexiconCmd = &cobra.Command{
	Use:   "lexicon",
	Short: "Generate a book's term list (names, invented words) for ASR biasing",
	Long: `lexicon asks a model for the proper nouns and invented or unusual words a
listener hears in one book — characters, places, factions, made-up words —
with their canonical spellings, how a listener might mishear them, and a
confidence (CONTRACT §2.21). The ASR runner can bias toward that list.

  generate  the book from the database (DATABASE_URL), the model from the
            lexicon step (AI_ROLES.lexicon / earmark models set lexicon);
            a dry run unless --yes, which stores it in book_lexicons.
  draft     no database: the book and the endpoint come from flags.
  status    which books need a lexicon, or a redo with theirs.

generate and draft print the lexicon as JSON on stdout (with asr_terms, the
cleaned list the ASR gets); diagnostics go to stderr.`,
}

// generateFlags are `lexicon generate`'s flags.
type generateFlags struct {
	book      string
	hints     []string
	webSearch bool
	maxTerms  int
	endpoint  string
	model     string
	timeout   time.Duration
	retries   int
	yes       bool
}

var genFlags generateFlags

var generateCmd = &cobra.Command{
	Use:   "generate --book <book_dir|asin> [--web-search] [--yes]",
	Short: "Generate a stored book's lexicon (dry run unless --yes)",
	Long: `generate builds the request from the book's book_metadata record (title,
authors, narrators, series, the catalogue description with its HTML stripped,
the chapter titles), asks the lexicon step's model, and prints the lexicon.
Without --yes nothing is written; with it the lexicon and its recipe are
appended to book_lexicons, and the newest row is the book's current lexicon.

--book is a book directory when it contains a "/", else an ASIN.

The model is the lexicon step's effective one (CONTRACT §2.20): --endpoint /
--model for this run > the lexicon model setting > AI_ROLES.lexicon.
--web-search (or --web-search=false) overrides the configured switch.

Every call is paid, and a dry run's is not cached: --yes after a dry run asks
again. Like every database command it applies pending migrations on connect.

Examples:
  earmark lexicon generate --book "/books/E.R. Eddison/The Worm Ouroboros"
  earmark lexicon generate --book B0029Z9OBM --web-search --yes`,
	Args: cobra.NoArgs,
	Run:  runGenerate,
}

func init() {
	f := generateCmd.Flags()
	f.StringVar(&genFlags.book, "book", "", "book directory (contains \"/\") or ASIN (required)")
	f.StringArrayVar(&genFlags.hints, "hint", nil, "a note for the model (repeatable, at most 20)")
	f.BoolVar(&genFlags.webSearch, "web-search", false, "ask the provider to search the web (overrides the configured switch when given)")
	f.IntVar(&genFlags.maxTerms, "max-terms", 0, fmt.Sprintf("term cap, 1..%d (default: the lexicon setting's max_terms, else %d)", config.MaxLexiconTerms, lex.DefaultMaxTerms))
	f.StringVar(&genFlags.endpoint, "endpoint", "", "this run only: an AI_ENDPOINTS id for the lexicon step")
	f.StringVar(&genFlags.model, "model", "", "this run only: the model id to request")
	f.DurationVar(&genFlags.timeout, "timeout", lex.DefaultCallTimeout, "deadline of one call attempt")
	f.IntVar(&genFlags.retries, "retries", lex.DefaultRetries, "extra attempts after a 429, 5xx, timeout or transport error")
	f.BoolVar(&genFlags.yes, "yes", false, "store the lexicon in book_lexicons (default: dry run, print only)")
	_ = generateCmd.MarkFlagRequired("book")

	initDraftFlags()
	initStatusFlags()
	LexiconCmd.AddCommand(generateCmd, draftCmd, statusCmd)
}

// Output is what both subcommands print: the lexicon, flattened, plus where
// it was stored. id, created_at and created_by are null unless stored.
type Output struct {
	ID        *int64  `json:"id"`
	Stored    bool    `json:"stored"`
	BookDir   string  `json:"book_dir,omitempty"`
	ASIN      string  `json:"asin,omitempty"`
	Title     string  `json:"title,omitempty"`
	RecipeID  string  `json:"recipe_id"`
	CreatedAt *string `json:"created_at"`
	CreatedBy *string `json:"created_by"`
	lex.Lexicon
	// ASRTerms is the cleaned, capped biasing list the ASR gets
	// (lex.ASRTerms, at most lex.MaxASRTerms entries).
	ASRTerms []string `json:"asr_terms"`
}

// newOutput is the printed form of a lexicon.
func newOutput(l lex.Lexicon, recipeID string) Output {
	return Output{RecipeID: recipeID, Lexicon: l, ASRTerms: lex.ASRTerms(l.Terms, lex.MaxASRTerms)}
}

// reportDropped tells stderr what the sanitiser dropped from the reply.
func reportDropped(l lex.Lexicon) {
	fmt.Fprintf(os.Stderr, "lexicon: %d terms kept, %d dropped by the sanitiser (and %d aliases / sounds_like entries); %d ASR terms\n",
		len(l.Terms), l.Dropped.Terms, l.Dropped.Variants, len(lex.ASRTerms(l.Terms, lex.MaxASRTerms)))
}

func runGenerate(cmd *cobra.Command, _ []string) {
	earmarklog.SetOutput(os.Stderr)
	f := genFlags
	var ws *bool
	if cmd.Flags().Changed("web-search") {
		ws = &f.webSearch
	}
	exitOn(validateGenerate(f), 2)

	cfg, err := config.LoadConfig()
	exitOn(err, 1)
	database, err := db.New(cfg)
	exitOn(err, 1)
	defer database.Close()

	ctx := cmd.Context()
	eff, err := resolveGenerateStep(ctx, database, cfg, f.endpoint, f.model)
	exitOn(err, 1)
	p, err := lex.FromConfig(eff, lex.RunOptions{
		WebSearch: ws, MaxTerms: f.maxTerms,
		Policy: eval.CallPolicy{Timeout: f.timeout, Retries: f.retries},
	})
	exitOn(err, 1)
	fmt.Fprintf(os.Stderr, "lexicon: %s, web search %v, up to %d terms\n", eff.DescribeStep(recipe.StepLexicon), p.WebSearch(), p.MaxTerms())
	exitOn(Generate(ctx, os.Stdout, database, p, f, models.Actor(), database), 1)
}

// resolveGenerateStep is the lexicon step's effective config for one generate
// run: base, the lexicon model setting, then --endpoint/--model (db.ResolveStep).
// An override that changes the model replaces the step's pin wholesale
// (CONTRACT §2.20), which would drop the setting's web_search,
// web_search_context_size and max_terms: those shape the request, not the
// model, so they are carried over (config.LexiconRunParams). The run's own
// flags still outrank them (lex.RunOptions).
func resolveGenerateStep(ctx context.Context, r db.SettingsReader, base *config.Config, endpoint, model string) (*config.Config, error) {
	cfg, err := db.EffectiveConfig(ctx, r, base, recipe.StepLexicon)
	if err != nil {
		return nil, err
	}
	ov, ok, err := cfg.OverrideSetting(recipe.StepLexicon, endpoint, model)
	if err != nil || !ok {
		return cfg, err
	}
	eff, err := cfg.WithStepSettings(ov)
	if err != nil {
		return nil, err
	}
	return eff.CarryPinParams(cfg, recipe.StepLexicon, config.LexiconRunParams...), nil
}

func validateGenerate(f generateFlags) error {
	if strings.TrimSpace(f.book) == "" {
		return errors.New("--book is required")
	}
	if f.maxTerms < 0 || f.maxTerms > config.MaxLexiconTerms {
		return fmt.Errorf("--max-terms must be 1..%d", config.MaxLexiconTerms)
	}
	if f.retries < 0 {
		return errors.New("--retries must be >= 0")
	}
	return nil
}

// bookTarget splits --book into a book directory or an ASIN.
func bookTarget(book string) (bookDir, asin string) {
	book = strings.TrimSpace(book)
	if strings.Contains(book, "/") {
		return book, ""
	}
	return "", book
}

// Generate runs one generation for a stored book and prints it: a dry run
// unless f.yes. A failed generation that would have been stored is recorded
// through ev (nil: not recorded) as a lexicon pipeline event.
func Generate(ctx context.Context, out io.Writer, s lex.Store, p *lex.LiteLLM, f generateFlags, actor string, ev db.EventAppender) error {
	bookDir, asin := bookTarget(f.book)
	res, err := lex.GenerateForBook(ctx, s, p, lex.GenerateOptions{
		BookDir: bookDir, ASIN: asin, Hints: f.hints, DryRun: !f.yes, CreatedBy: actor, Events: ev,
	})
	if err != nil {
		return err
	}
	reportDropped(res.Lexicon)
	o := newOutput(res.Lexicon, res.RecipeID)
	o.BookDir, o.ASIN, o.Title = res.Request.BookDir, res.Request.ASIN, res.Request.Title
	if res.Stored != nil {
		id, at, by := res.Stored.ID, res.Stored.CreatedAt.UTC().Format(time.RFC3339), res.Stored.CreatedBy
		o.ID, o.Stored, o.CreatedAt, o.CreatedBy = &id, true, &at, &by
	} else {
		fmt.Fprintln(os.Stderr, "dry run: nothing stored (add --yes to store it)")
	}
	return writeJSON(out, o)
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func exitOn(err error, code int) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(code)
	}
}

// ─── draft: no database ──────────────────────────────────────────────────────

// draftFlags are `lexicon draft`'s flags.
type draftFlags struct {
	title           string
	authors         []string
	narrators       []string
	series          string
	seriesPosition  string
	asin            string
	descriptionFile string
	chaptersFile    string
	hints           []string

	endpointURL       string
	model             string
	apiKeyEnv         string
	webSearch         bool
	searchContextSize string
	maxTerms          int
	maxTokens         int
	reasoningEffort   string
	timeout           time.Duration
	retries           int
}

var drFlags draftFlags

var draftCmd = &cobra.Command{
	Use:   "draft --title T --author A [--series S] [--description-file F] [--chapters-file F] --endpoint-url URL --model M [--api-key-env VAR] [--web-search]",
	Short: "Draft a lexicon from flags alone — no database",
	Long: `draft builds the request from flags, asks an OpenAI-compatible chat endpoint
(LiteLLM) directly, and prints the lexicon. It never reads DATABASE_URL, the
AI_ENDPOINTS registry or the model settings, and never connects to a database:
everything it needs is on the command line, plus the API key's environment
variable. Nothing is stored. It is the entry point for benchmarks.

--description-file may hold the catalogue HTML (tags are stripped) or plain
text; "-" reads stdin. --chapters-file holds one chapter title per line;
titles that are only numbering ("Chapter 12", "Part II") are dropped.

--endpoint-url is the OpenAI-compatible base (the LiteLLM proxy root ending in
/v1, e.g. http://litellm:4000/v1); the client posts to <url>/chat/completions.
--api-key-env names the variable holding the bearer token (the LiteLLM virtual
key), never the key itself.

--web-search sends LiteLLM's web_search_options (search_context_size
--search-context-size). Whether a search happens depends on the routed model
and provider (CONTRACT §2.21 "Web search"); terms the model says it found on
the web carry source "web".

Example:
  LITELLM_API_KEY=sk-… earmark lexicon draft \
    --title "The Worm Ouroboros" --author "E. R. Eddison" \
    --description-file worm.html --chapters-file worm-chapters.txt \
    --endpoint-url http://litellm:4000/v1 --model <litellm model name> \
    --api-key-env LITELLM_API_KEY > worm-lexicon.json`,
	Args: cobra.NoArgs,
	Run:  runDraft,
}

func initDraftFlags() {
	f := draftCmd.Flags()
	f.StringVar(&drFlags.title, "title", "", "book title (required)")
	f.StringArrayVar(&drFlags.authors, "author", nil, "author (required; repeatable)")
	f.StringArrayVar(&drFlags.narrators, "narrator", nil, "narrator (repeatable)")
	f.StringVar(&drFlags.series, "series", "", "series name")
	f.StringVar(&drFlags.seriesPosition, "series-position", "", "the book's position in the series (\"1\", \"2.5\")")
	f.StringVar(&drFlags.asin, "asin", "", "ASIN (shown to the model)")
	f.StringVar(&drFlags.descriptionFile, "description-file", "", "file with the publisher's description (HTML or text; - for stdin)")
	f.StringVar(&drFlags.chaptersFile, "chapters-file", "", "file with one chapter title per line")
	f.StringArrayVar(&drFlags.hints, "hint", nil, "a note for the model (repeatable, at most 20)")
	f.StringVar(&drFlags.endpointURL, "endpoint-url", "", "OpenAI-compatible base URL, e.g. http://litellm:4000/v1 (required)")
	f.StringVar(&drFlags.model, "model", "", "model id to request, e.g. a LiteLLM model name (required)")
	f.StringVar(&drFlags.apiKeyEnv, "api-key-env", "", "name of the env var holding the bearer token")
	f.BoolVar(&drFlags.webSearch, "web-search", false, "send web_search_options (provider-dependent)")
	f.StringVar(&drFlags.searchContextSize, "search-context-size", lex.DefaultSearchContextSize, "web_search_options.search_context_size: low, medium or high")
	f.IntVar(&drFlags.maxTerms, "max-terms", lex.DefaultMaxTerms, fmt.Sprintf("term cap, 1..%d", config.MaxLexiconTerms))
	f.IntVar(&drFlags.maxTokens, "max-tokens", lex.DefaultMaxTokens, "max_tokens of the reply (shared with thinking on reasoning models)")
	f.StringVar(&drFlags.reasoningEffort, "reasoning-effort", "", "reasoning_effort to send (auto: none for local models, omitted for hosted routes; omit: never)")
	f.DurationVar(&drFlags.timeout, "timeout", lex.DefaultCallTimeout, "deadline of one call attempt")
	f.IntVar(&drFlags.retries, "retries", lex.DefaultRetries, "extra attempts after a 429, 5xx, timeout or transport error")
	for _, name := range []string{"title", "author", "endpoint-url", "model"} {
		_ = draftCmd.MarkFlagRequired(name)
	}
}

func runDraft(cmd *cobra.Command, _ []string) {
	earmarklog.SetOutput(os.Stderr)
	exitOn(Draft(cmd.Context(), os.Stdout, os.Stdin, drFlags), 1)
}

// Draft builds the request and the provider from flags, generates and prints
// the lexicon. It touches no database and no registry.
func Draft(ctx context.Context, out io.Writer, stdin io.Reader, f draftFlags) error {
	req, err := draftRequest(f, stdin)
	if err != nil {
		return err
	}
	p, err := draftProvider(f)
	if err != nil {
		return err
	}
	l, err := p.Generate(ctx, req)
	if err != nil {
		return err
	}
	id, err := l.Recipe.ID()
	if err != nil {
		return fmt.Errorf("lexicon recipe: %w", err)
	}
	norm, _ := req.Normalize() // Generate already succeeded with it
	reportDropped(l)
	o := newOutput(l, id)
	o.ASIN, o.Title = norm.ASIN, norm.Title
	return writeJSON(out, o)
}

func draftRequest(f draftFlags, stdin io.Reader) (lex.Request, error) {
	req := lex.Request{
		ASIN: f.asin, Title: f.title, Authors: f.authors, Narrators: f.narrators,
		Series: f.series, SeriesPosition: f.seriesPosition, Hints: f.hints,
	}
	if f.descriptionFile != "" {
		b, err := readInput(f.descriptionFile, stdin)
		if err != nil {
			return lex.Request{}, fmt.Errorf("--description-file: %w", err)
		}
		req.Description = decide.StripHTML(string(b))
	}
	if f.chaptersFile != "" {
		if f.chaptersFile == "-" && f.descriptionFile == "-" {
			return lex.Request{}, errors.New("only one of --description-file and --chapters-file can read stdin")
		}
		b, err := readInput(f.chaptersFile, stdin)
		if err != nil {
			return lex.Request{}, fmt.Errorf("--chapters-file: %w", err)
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if !lex.GenericChapterTitle(line) {
				req.Chapters = append(req.Chapters, line)
			}
		}
	}
	if len(req.Authors) == 0 {
		return lex.Request{}, errors.New("--author is required")
	}
	if _, err := req.Normalize(); err != nil {
		return lex.Request{}, err
	}
	return req, nil
}

// maxInputBytes caps a description or chapters file.
const maxInputBytes = 1 << 20

func readInput(path string, stdin io.Reader) ([]byte, error) {
	r := stdin
	if path != "-" {
		fh, err := os.Open(path) // #nosec G304 -- the operator's own file, named on the command line
		if err != nil {
			return nil, err
		}
		defer func() { _ = fh.Close() }()
		r = fh
	}
	b, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxInputBytes {
		return nil, fmt.Errorf("over %d bytes", maxInputBytes)
	}
	return b, nil
}

func draftProvider(f draftFlags) (*lex.LiteLLM, error) {
	var key string
	if name := strings.TrimSpace(f.apiKeyEnv); name != "" {
		key = strings.TrimSpace(os.Getenv(name))
		if key == "" {
			return nil, fmt.Errorf("--api-key-env %s: the variable is unset or empty", name)
		}
	}
	if f.retries < 0 {
		return nil, errors.New("--retries must be >= 0")
	}
	if f.maxTokens <= 0 {
		return nil, errors.New("--max-tokens must be positive")
	}
	if f.maxTerms < 1 || f.maxTerms > config.MaxLexiconTerms {
		return nil, fmt.Errorf("--max-terms must be 1..%d", config.MaxLexiconTerms)
	}
	return lex.NewLiteLLM(lex.LiteLLMConfig{
		BaseURL: f.endpointURL, Model: f.model, APIKey: key,
		Options:   map[string]string{"max_tokens": fmt.Sprint(f.maxTokens)},
		Setting:   eval.JudgeSetting{ReasoningEffort: f.reasoningEffort},
		WebSearch: f.webSearch, SearchContextSize: f.searchContextSize,
		MaxTerms: f.maxTerms,
		Policy:   eval.CallPolicy{Timeout: f.timeout, Retries: f.retries},
	})
}
