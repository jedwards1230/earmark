package mcp

// Book lexicon API (CONTRACT §2.21, §2.12): POST /api/v1/books/lexicon asks
// the lexicon step's model for a book's term list and stores it (unless
// dry_run); GET /api/v1/books/lexicon reads a book's current one — its terms
// to anyone, the full row (book_dir, model, recipe) with the control token. The
// generation is synchronous — one model call, minutes with web search — and
// one runs at a time: a second POST while one is in flight is a 429, so a
// retrying client cannot stack paid calls.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/eval"
	"github.com/jedwards1230/earmark/internal/lexicon"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// lexiconReadTimeout bounds GET /api/v1/books/lexicon's one-row read.
const lexiconReadTimeout = 5 * time.Second

// lexiconGenerationTimeout bounds one API generation as a whole: the
// driver's attempts (each bounded by its call policy) and the insert. The
// generation runs detached from the request's cancellation, so this is its
// only end besides finishing.
const lexiconGenerationTimeout = 20 * time.Minute

// lexiconActor is book_lexicons.created_by for an API generation.
const lexiconActor = "api"

// lexiconStore is the database capability behind the lexicon API (*db.DB
// implements it). A DBInterface without it (the demo, the plain mocks)
// answers 503.
type lexiconStore interface {
	lexicon.Store
	CurrentBookLexicon(ctx context.Context, bookDir string) (db.BookLexicon, error)
}

var _ lexiconStore = (*db.DB)(nil)

// lexiconDriverFunc builds the LiteLLM driver for one generation, on the
// lexicon step's effective model (the model setting re-read per request,
// CONTRACT §2.20). webSearch, when non-nil, overrides the configured switch.
type lexiconDriverFunc func(ctx context.Context, webSearch *bool) (*lexicon.LiteLLM, error)

// lexiconState is the API's generation wiring.
type lexiconState struct {
	// driver is replaced in tests (a driver on a fake endpoint, short
	// timeouts); nil → defaultLexiconDriver.
	driver lexiconDriverFunc
	// inFlight admits one generation at a time. The zero value is ready.
	inFlight atomic.Bool
}

// defaultLexiconDriver is the LiteLLM driver on the lexicon step's effective
// config.
func (s *MCPServer) defaultLexiconDriver(ctx context.Context, webSearch *bool) (*lexicon.LiteLLM, error) {
	if s.cfg == nil {
		return nil, lexicon.ErrNotConfigured
	}
	eff, err := s.effectiveStep(ctx, s.cfg, recipe.StepLexicon)
	if err != nil {
		return nil, err
	}
	return lexicon.FromConfig(eff, lexicon.RunOptions{WebSearch: webSearch})
}

// lexiconRequest is POST /api/v1/books/lexicon's body: exactly one of
// book_dir / asin.
type lexiconRequest struct {
	BookDir string `json:"book_dir,omitempty"`
	ASIN    string `json:"asin,omitempty"`
	// DryRun generates and returns the lexicon without storing it.
	DryRun bool `json:"dry_run,omitempty"`
	// WebSearch, when set, overrides the configured web-search switch for
	// this generation.
	WebSearch *bool `json:"web_search,omitempty"`
	// Hints are free-form notes added to the prompt (at most 20).
	Hints []string `json:"hints,omitempty"`
}

// apiLexiconTerm is one term of a lexicon response.
type apiLexiconTerm struct {
	Term       string   `json:"term"`
	Kind       string   `json:"kind"`
	Aliases    []string `json:"aliases"`
	SoundsLike []string `json:"sounds_like"`
	Confidence float64  `json:"confidence"`
	Source     string   `json:"source"`
}

// apiLexicon is a lexicon as the API returns it to the control token: a stored
// row (GET with the token, or a POST that stored it) or a dry run's answer
// (id, created_at, created_by null; stored false).
type apiLexicon struct {
	ID            *int64           `json:"id"`
	Stored        bool             `json:"stored"`
	BookDir       string           `json:"book_dir"`
	ASIN          *string          `json:"asin"`
	RecipeID      string           `json:"recipe_id"`
	Provider      string           `json:"provider"`
	ModelAlias    string           `json:"model_alias"`
	ModelResolved *string          `json:"model_resolved"`
	WebSearch     bool             `json:"web_search"`
	PromptVersion string           `json:"prompt_version"`
	PromptSHA256  string           `json:"prompt_sha256"`
	TermCount     int              `json:"term_count"`
	Terms         []apiLexiconTerm `json:"terms"`
	// Dropped counts the reply's entries the sanitiser refused (CONTRACT
	// §2.21 "Sanitising"); 0 on rows stored before it existed.
	Dropped apiLexiconDropped `json:"dropped"`
	// ASRTerms is the cleaned, capped biasing list the ASR runner reads
	// (lexicon.ASRTerms, at most lexicon.MaxASRTerms entries): never the raw
	// terms.
	ASRTerms  []string `json:"asr_terms"`
	CreatedAt *string  `json:"created_at"`
	CreatedBy *string  `json:"created_by"`
}

// apiPublicLexicon is GET /api/v1/books/lexicon's answer without the control
// token: what a consumer needs to bias an ASR — the row id (a transcript names
// the lexicon it used), the terms and asr_terms — and none of the host or
// model metadata (book_dir is a server path; provider, model, recipe and actor
// describe the deployment).
type apiPublicLexicon struct {
	ID        int64            `json:"id"`
	ASIN      *string          `json:"asin"`
	TermCount int              `json:"term_count"`
	Terms     []apiLexiconTerm `json:"terms"`
	// ASRTerms: see apiLexicon.
	ASRTerms  []string `json:"asr_terms"`
	CreatedAt string   `json:"created_at"`
}

// apiLexiconDropped is a lexicon's sanitiser drop counts.
type apiLexiconDropped struct {
	Terms    int `json:"terms"`
	Variants int `json:"variants"`
}

// handleAPILexiconPost serves POST /api/v1/books/lexicon (control token).
func (s *MCPServer) handleAPILexiconPost(w http.ResponseWriter, r *http.Request) {
	var body lexiconRequest
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	body.BookDir, body.ASIN = strings.TrimSpace(body.BookDir), strings.TrimSpace(body.ASIN)
	if (body.BookDir == "") == (body.ASIN == "") {
		writeJSONError(w, http.StatusBadRequest, `exactly one of "book_dir" and "asin" is required`)
		return
	}
	st, ok := s.db.(lexiconStore)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "book lexicons not available on this server")
		return
	}
	if !s.lexicon.inFlight.CompareAndSwap(false, true) {
		w.Header().Set("Retry-After", "30")
		writeJSONError(w, http.StatusTooManyRequests, "a lexicon generation is already running")
		return
	}
	defer s.lexicon.inFlight.Store(false)

	// The generation is detached from the request: once the provider is
	// called it is billed, so a client disconnect or proxy timeout must not
	// abandon the reply before it is stored. It has its own deadline instead
	// and keeps the one-at-a-time slot until it ends.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), lexiconGenerationTimeout)
	defer cancel()
	build := s.lexicon.driver
	if build == nil {
		build = s.defaultLexiconDriver
	}
	p, err := build(ctx, body.WebSearch)
	if err != nil {
		var se *config.StepSettingError
		switch {
		case errors.Is(err, lexicon.ErrNotConfigured), errors.As(err, &se):
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
		default:
			s.logger.Error("api lexicon: driver not built", "error", err)
			writeJSONError(w, http.StatusServiceUnavailable, "lexicon provider misconfigured: "+err.Error())
		}
		return
	}
	opts := lexicon.GenerateOptions{
		BookDir: body.BookDir, ASIN: body.ASIN, Hints: body.Hints, DryRun: body.DryRun, CreatedBy: lexiconActor,
	}
	if ev, ok := s.db.(db.EventAppender); ok {
		opts.Events = ev // a failed generation is counted by GET /api/v1/status
	}
	res, err := lexicon.GenerateForBook(ctx, st, p, opts)
	if err != nil {
		code, msg := lexiconErrorStatus(err)
		if code >= 500 {
			s.logger.Error("api lexicon: generation failed", "book_dir", body.BookDir, "asin", body.ASIN, "error", err)
		}
		writeJSONError(w, code, msg)
		return
	}
	s.logger.Info("api lexicon generated", "book_dir", res.Request.BookDir, "terms", len(res.Lexicon.Terms),
		"dropped_terms", res.Lexicon.Dropped.Terms, "dropped_variants", res.Lexicon.Dropped.Variants,
		"model", res.Lexicon.ModelAlias, "web_search", res.Lexicon.WebSearch, "stored", res.Stored != nil)
	if res.Stored != nil {
		writeJSON(w, http.StatusCreated, storedLexicon(*res.Stored, res.Lexicon.Terms))
		return
	}
	writeJSON(w, http.StatusOK, dryRunLexicon(res))
}

// lexiconErrorStatus maps a generation error to a status and a message that
// never carries a provider body (it can echo the prompt).
func lexiconErrorStatus(err error) (int, string) {
	var se *eval.StatusError
	var me *eval.MalformedResponseError
	var be *eval.BodyReadError
	var ue *url.Error
	switch {
	case errors.Is(err, lexicon.ErrInvalidRequest):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, lexicon.ErrBookNotFound):
		return http.StatusNotFound, err.Error()
	case errors.Is(err, lexicon.ErrAmbiguousASIN):
		return http.StatusConflict, err.Error()
	case errors.Is(err, lexicon.ErrInvalidReply):
		return http.StatusBadGateway, "lexicon provider failed: invalid_reply (the reply is not a valid term list)"
	case errors.Is(err, lexicon.ErrEmptyLexicon):
		return http.StatusBadGateway, "lexicon provider failed: empty (the reply listed no terms)"
	case errors.Is(err, eval.ErrTruncatedResponse):
		return http.StatusBadGateway, "lexicon provider failed: truncated (raise the endpoint's max_tokens option, or lower max_terms)"
	case errors.Is(err, eval.ErrRefusalResponse):
		return http.StatusBadGateway, "lexicon provider failed: refused"
	case errors.Is(err, eval.ErrThinkingOnlyResponse), errors.Is(err, eval.ErrEmptyResponse):
		return http.StatusBadGateway, "lexicon provider failed: empty reply"
	case errors.As(err, &se):
		return http.StatusBadGateway, fmt.Sprintf("lexicon provider failed: the endpoint answered %d", se.Code)
	case errors.As(err, &me):
		return http.StatusBadGateway, "lexicon provider failed: malformed_response (the endpoint's answer is not a chat completion)"
	case errors.As(err, &be):
		return http.StatusBadGateway, "lexicon provider failed: body_read (the endpoint's answer could not be read)"
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "lexicon provider failed: timeout"
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable, "lexicon generation cancelled"
	case errors.As(err, &ue):
		return http.StatusBadGateway, "lexicon provider failed: unreachable"
	}
	return http.StatusInternalServerError, "internal error"
}

// handleAPILexiconGet serves GET /api/v1/books/lexicon?book_dir=…|asin=… —
// the book's current (newest) lexicon. Open like the other reads: without an
// Authorization header the answer is the public shape (apiPublicLexicon, a
// term list is book metadata); with the control token it is the full row; any
// other token is a 401, as on the mutations. An ASIN is resolved to its book
// directory through book_metadata as the POST resolves it: one that names
// several directories is a 409, never another book's lexicon.
func (s *MCPServer) handleAPILexiconGet(w http.ResponseWriter, r *http.Request) {
	full := false
	if h := r.Header.Get("Authorization"); h != "" {
		if s.controlToken == "" || !tokenMatches(sha256.Sum256([]byte(s.controlToken)), h) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		full = true
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "malformed query string")
		return
	}
	var bookDir, asin string
	for k, vs := range q {
		if k != "book_dir" && k != "asin" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown parameter %q", k))
			return
		}
		if len(vs) != 1 || strings.TrimSpace(vs[0]) == "" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("parameter %q must be given once, non-empty", k))
			return
		}
		if k == "book_dir" {
			bookDir = strings.TrimSpace(vs[0])
		} else {
			asin = strings.TrimSpace(vs[0])
		}
	}
	if (bookDir == "") == (asin == "") {
		writeJSONError(w, http.StatusBadRequest, `exactly one of "book_dir" and "asin" is required`)
		return
	}
	st, ok := s.db.(lexiconStore)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "book lexicons not available on this server")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), lexiconReadTimeout)
	defer cancel()
	if bookDir == "" {
		if bookDir, err = lexicon.ResolveASIN(ctx, st, asin); err != nil {
			code, msg := lexiconErrorStatus(err)
			if code >= 500 {
				s.logger.Error("api lexicon read error", "error", err)
			}
			if errors.Is(err, lexicon.ErrAmbiguousASIN) && !full {
				// The detailed message names the matched book directories —
				// server paths the open shape never shows.
				msg = "asin " + asin + " matches more than one book: give a book_dir"
			}
			writeJSONError(w, code, msg)
			return
		}
	}
	l, err := st.CurrentBookLexicon(ctx, bookDir)
	if errors.Is(err, db.ErrBookLexiconNotFound) {
		writeJSONError(w, http.StatusNotFound, "no lexicon for this book")
		return
	}
	if err != nil {
		s.logger.Error("api lexicon read error", "error", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	var terms []lexicon.Term
	if err := json.Unmarshal(l.Terms, &terms); err != nil {
		s.logger.Error("api lexicon: stored terms undecodable", "id", l.ID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if full {
		writeJSON(w, http.StatusOK, storedLexicon(l, terms))
		return
	}
	writeJSON(w, http.StatusOK, apiPublicLexicon{
		ID: l.ID, ASIN: nonEmpty(l.ASIN), TermCount: len(terms), Terms: apiTerms(terms),
		ASRTerms: lexicon.ASRTerms(terms, lexicon.MaxASRTerms), CreatedAt: l.CreatedAt.UTC().Format(time.RFC3339),
	})
}

// storedLexicon is the response for a stored row.
func storedLexicon(l db.BookLexicon, terms []lexicon.Term) apiLexicon {
	id, at, by := l.ID, l.CreatedAt.UTC().Format(time.RFC3339), l.CreatedBy
	return apiLexicon{
		ID: &id, Stored: true, BookDir: l.BookDir, ASIN: nonEmpty(l.ASIN), RecipeID: l.RecipeID,
		Provider: l.Provider, ModelAlias: l.ModelAlias, ModelResolved: nonEmpty(l.ModelResolved),
		WebSearch: l.WebSearch, PromptVersion: l.PromptVersion, PromptSHA256: l.PromptSHA256,
		TermCount: len(terms), Terms: apiTerms(terms), CreatedAt: &at, CreatedBy: &by,
		Dropped:  apiLexiconDropped{Terms: l.DroppedTerms, Variants: l.DroppedVariants},
		ASRTerms: lexicon.ASRTerms(terms, lexicon.MaxASRTerms),
	}
}

// dryRunLexicon is the response for a generation that stored nothing.
func dryRunLexicon(res lexicon.Result) apiLexicon {
	lex := res.Lexicon
	return apiLexicon{
		BookDir: res.Request.BookDir, ASIN: nonEmpty(res.Request.ASIN), RecipeID: res.RecipeID,
		Provider: lex.Provider, ModelAlias: lex.ModelAlias, ModelResolved: nonEmpty(lex.ModelResolved),
		WebSearch: lex.WebSearch, PromptVersion: lex.PromptVersion, PromptSHA256: lex.PromptSHA256,
		TermCount: len(lex.Terms), Terms: apiTerms(lex.Terms),
		Dropped:  apiLexiconDropped(lex.Dropped),
		ASRTerms: lexicon.ASRTerms(lex.Terms, lexicon.MaxASRTerms),
	}
}

func apiTerms(in []lexicon.Term) []apiLexiconTerm {
	out := make([]apiLexiconTerm, len(in))
	for i, t := range in {
		out[i] = apiLexiconTerm(t)
	}
	return out
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// lexiconStatusTimeout bounds GET /api/v1/status's coverage read.
const lexiconStatusTimeout = 5 * time.Second

// lexiconCoverageStore is the coverage read behind the status block (*db.DB
// implements it, and the demo; the plain mocks do not, and then the counts
// are null).
type lexiconCoverageStore interface {
	LexiconCoverage(ctx context.Context, bookDir string, limit int) (db.LexiconCoverage, error)
}

var _ lexiconCoverageStore = (*db.DB)(nil)

// apiLexiconStatus is GET /api/v1/status's lexicons block (CONTRACT §2.21
// "Coverage"). It is always present: enabled false says the lexicon step is
// off (no lexicon endpoint, no model setting) — books still transcribed
// without a lexicon are counted either way. The counts are null when this
// server keeps no lexicons or the read failed.
type apiLexiconStatus struct {
	Enabled bool `json:"enabled"`
	// RunnerApplies is the redo gate: a runner that applies lexicons
	// (appliesLexicons on its self-report) reported within the last 7 days
	// (db.LexiconRunnerWindow). While false, redoBooks and redoTranscripts are
	// 0: the books whose transcripts predate their lexicon are notAppliedBooks,
	// since a requeue would transcribe them without it again.
	RunnerApplies *bool `json:"runnerAppliesLexicons"`
	// Books has a transcript, a stored lexicon or a recorded failure.
	Books *int64 `json:"books"`
	// WithLexicon has a stored lexicon; NoLexicon has transcripts and none.
	WithLexicon *int64 `json:"withLexicon"`
	NoLexicon   *int64 `json:"noLexicon"`
	// RedoBooks has a lexicon and transcripts made without it (RedoTranscripts
	// of them in all), and a runner applies lexicons: they need transcribing
	// again.
	RedoBooks       *int64 `json:"redoBooks"`
	RedoTranscripts *int64 `json:"redoTranscripts"`
	// NotAppliedBooks has a lexicon and transcripts made without it while no
	// runner applies lexicons: nothing to requeue yet.
	NotAppliedBooks *int64 `json:"notAppliedBooks"`
	// FailedBooks had their newest generation fail.
	FailedBooks *int64 `json:"failedBooks"`
}

// statusLexicons is the lexicons block: enabled from the effective config
// (the lexicon model setting applied), the counts best-effort under their own
// deadline (a read error is logged and leaves them null).
func (s *MCPServer) statusLexicons(ctx context.Context, cfg *config.Config) apiLexiconStatus {
	var out apiLexiconStatus
	if cfg != nil {
		_, out.Enabled = cfg.LexiconEndpoint()
	}
	st, ok := s.db.(lexiconCoverageStore)
	if !ok {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, lexiconStatusTimeout)
	defer cancel()
	c, err := st.LexiconCoverage(ctx, "", 0)
	if err != nil {
		s.logger.Warn("api status: lexicon coverage error; counts null", "error", err)
		return out
	}
	out.Books, out.WithLexicon, out.NoLexicon = &c.Books, &c.WithLexicon, &c.NoLexicon
	out.RedoBooks, out.RedoTranscripts, out.FailedBooks = &c.RedoBooks, &c.RedoTranscripts, &c.FailedBooks
	out.RunnerApplies, out.NotAppliedBooks = &c.RunnerApplies, &c.NotAppliedBooks
	return out
}
