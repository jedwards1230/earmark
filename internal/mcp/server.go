package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/eval"
	"github.com/jedwards1230/earmark/internal/log"
	"github.com/jedwards1230/earmark/internal/metaprovider"
	"github.com/jedwards1230/earmark/internal/metrics"
	"github.com/jedwards1230/earmark/internal/recipe"
	"github.com/jedwards1230/earmark/internal/telemetry"
)

// MCPServer wraps the MCP server functionality for the earmark service
type MCPServer struct {
	server   *mcp.Server
	handlers *ToolHandlers
	logger   log.Logger
	db       DBInterface // kept for /readyz probe

	// runnerStaleAfter is how old the runner's last heartbeat may be before the
	// dashboard reports it as "stale" instead of "active". A claimed job alone
	// doesn't prove the runner is alive — a crashed runner keeps a job claimed.
	runnerStaleAfter time.Duration

	// embedURL is the configured embeddings endpoint, shown in the embed-stall
	// warning so an operator knows which Ollama to check.
	embedURL string

	// meta derives (author, title) from book paths using LIBRARY_COLLECTIONS
	// config, so labels aren't hardcoded to one directory layout.
	meta metaprovider.MetadataProvider

	// controlToken is the bearer token required on mutating control-API endpoints.
	// Empty → those endpoints fail closed (503); see requireToken in api.go.
	controlToken string

	// runnerToken is the bearer token required on every ASR runner API route
	// (/api/v1/asr/*, asrapi.go) — a separate secret from controlToken. Empty →
	// those routes fail closed (503).
	runnerToken string

	// asrServers is the static ASR_SERVERS registry (may be empty) the Servers
	// page merges with observed runner activity. Read-only; not used for routing.
	asrServers []config.ASRServer

	// prober polls gpu-arbiter for the live readiness of servers that declare a
	// gpuArbiterUrl (TTL-cached). Swapped for a static fake in the demo.
	prober gpuProber

	// cfg is retained so the Models page can read the AI endpoint
	// registry (CONTRACT §2.14). Read-only after construction.
	cfg *config.Config

	// endpointProber probes each AI endpoint's /models for liveness (TTL-cached).
	// Swapped for a static fake in the demo.
	endpointProber endpointProber

	// eval holds the on-demand LLM-as-judge wiring for the "run eval" dashboard
	// actions (CONTRACT §2.15). Nil-judge / unconfigured → the buttons are hidden
	// with an explanation rather than POSTing into a guaranteed failure.
	eval evalState

	// evalInPipeline reflects the EVAL_IN_PIPELINE config value: when true the
	// embed worker runs the judge inline before embedding, so eval coverage is a
	// live signal the lifecycle view can surface honestly.
	evalInPipeline bool

	// models holds the Models page's two DB snapshot caches (aggregates 30 s,
	// stale counts 5 min), served stale-while-revalidate; the page and GET
	// /api/v1/status roles[] read the same snapshots.
	models modelsCaches

	// gatewayProber reads LiteLLM readiness + the virtual key's own /key/info
	// for gateway endpoints (60 s, stale-while-revalidate). Swapped for a static
	// fake in the demo.
	gatewayProber gatewayProber

	// metrics is the Prometheus registry mounted at /metrics (CONTRACT §2.16).
	// nil in the demo (no DB-backed scrape source).
	metrics *metrics.Registry

	// lexicon is the book lexicon API's generation wiring (lexicon.go,
	// CONTRACT §2.21): the provider builder and the one-at-a-time guard.
	lexicon lexiconState

	// auditInflight counts the audit reads running now (GET /api/v1/audit/…,
	// CONTRACT §2.12.2); past auditMaxInflight the next one is a 429. The zero
	// value is ready to use.
	auditInflight atomic.Int32
}

// evalState carries the dashboard's on-demand eval-run wiring. configured
// reflects whether ResolveChatClient succeeded at construction (an eval chat
// endpoint resolves); run is the bound runner (nil when unconfigured or in a
// test that doesn't exercise it). inFlight guards against overlapping runs — the
// judge issues real LLM calls, so a second click while one is running is
// rejected rather than doubling cost.
type evalState struct {
	configured bool
	run        evalRunFunc
	inFlight   atomic.Bool
	// model / source / host describe what resolved, for the Models page's
	// Judge card: the requested model id, judgeSourceRegistry or
	// judgeSourceEnv, and host[:port] of the endpoint (when reported).
	model  string
	source string
	host   string
}

// evalRunFunc runs the judge over the selected chunks and persists findings.
// Mirrors eval.Run's signature minus the reader/judge/writer (bound at
// construction). Injectable so handler tests don't need a live LLM.
type evalRunFunc func(ctx context.Context, opts eval.RunOptions) (eval.RunStats, error)

// readOnlyAnnotations is shared by every search/browse/read tool: they only
// query the database; they never mutate state or produce side-effects.
// OpenWorldHint is deliberately left unset (nil), matching the original
// mcp-go tool.ToolAnnotation, which never set it either.
func readOnlyAnnotations() *mcp.ToolAnnotations {
	f := false
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: &f,
		IdempotentHint:  true,
	}
}

// decisionAnnotations describes the correction-decision tool (CONTRACT §2.17).
//
// Not read-only, and not destructive either — and the difference matters to a
// host deciding whether to confirm the call. A decision moves one finding
// through a validated state machine and flags one chunk for re-embed; it
// deletes nothing and edits no transcript text. Deciding the same finding twice
// is NOT idempotent: the second call finds the finding in a different state and
// is refused, which is the point of the guard.
func decisionAnnotations() *mcp.ToolAnnotations {
	f := false
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: &f,
		IdempotentHint:  false,
	}
}

// editAnnotations describes the direct-edit tool. Same shape as
// decisionAnnotations and separate on purpose: this one CREATES a correction
// rather than deciding an existing one, so a repeat call appends a second
// correction instead of failing a state guard.
func editAnnotations() *mcp.ToolAnnotations {
	f := false
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: &f,
		IdempotentHint:  false,
	}
}

// toolTimeoutMiddleware bounds every tools/call request with a d deadline; all
// other methods pass through untouched. A call that FAILED because THIS
// deadline expired is reported through warn with its tool name, so a stuck
// dependency shows up in the logs as which tool was waiting, not only as the
// error the client received. A call that succeeded as the deadline passed, or
// that ran out of a deadline its caller already set, is not reported.
func toolTimeoutMiddleware(d time.Duration, warn func(msg string, args ...any)) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(parent context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" {
				return next(parent, method, req)
			}
			ctx, cancel := context.WithTimeout(parent, d)
			defer cancel()
			res, err := next(ctx, method, req)
			if toolCallFailed(res, err) && errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
				name := ""
				if ctr, ok := req.(*mcp.CallToolRequest); ok && ctr.Params != nil {
					name = ctr.Params.Name
				}
				warn("mcp tool call exceeded its deadline", "tool", name, "timeout", d)
			}
			return res, err
		}
	}
}

// toolCallFailed reports whether a tools/call outcome is a failure: a protocol
// error, or a tool result flagged IsError. Earmark's handlers report their own
// failures (a timed-out search included) as an IsError result with a nil
// error, so the result has to be checked, not only err.
func toolCallFailed(res mcp.Result, err error) bool {
	if err != nil {
		return true
	}
	ctr, ok := res.(*mcp.CallToolResult)
	return ok && ctr != nil && ctr.IsError
}

// NewMCPServer creates a new MCP server instance
func NewMCPServer(database DBInterface, cfg *config.Config) *MCPServer {
	logger := log.NewLogger("mcp-server")

	staleAfter := cfg.StaleJobTimeout
	if staleAfter <= 0 {
		staleAfter = 30 * time.Minute
	}

	// Create the MCP server. Capabilities is left NIL deliberately: the SDK
	// auto-derives {"listChanged":true} for `tools` and for `resources` (the MCP
	// Apps pages, registerApps) from what is registered below and, since no
	// prompts are registered, omits that key entirely. It never sends a falsy
	// `resources: {}`, which ContextForge's federation gate
	// (`if capabilities.get("resources")`) would read as "no resources".
	// Hand-setting Capabilities here would only be able to reintroduce that
	// trap, so don't. A nil Capabilities also
	// keeps the SDK's default `{"logging":{}}` capability, the equivalent of
	// mcp-go's WithLogging(). Identity metadata (Title) helps a host present
	// the server in a picker; Instructions carries the long-form description
	// mcp-go exposed via the (non-spec) Implementation.Description field,
	// which the official Implementation struct has no equivalent of.
	// websiteUrl/icons are omitted — the only HTTP surface is the self-hosted
	// status dashboard, not a public site, so there's no canonical URL to
	// advertise.
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "earmark",
		Version: "1.0.0",
		Title:   "Audiobook Processor",
	}, &mcp.ServerOptions{
		Instructions: "Semantic and keyword search over audiobook transcripts, plus full-transcript reading and library browsing.",
	})

	// Every tool call runs under a deadline (MCP_TOOL_TIMEOUT, CONTRACT §2.4).
	// The SDK hands a tool handler the request's context, which carries no
	// deadline of its own, so without this a call waiting on the DB pool or the
	// embeddings endpoint waited forever — and kept whatever it held.
	toolTimeout := cfg.MCPToolTimeout
	if toolTimeout <= 0 {
		toolTimeout = config.DefaultMCPToolTimeout
	}
	mcpServer.AddReceivingMiddleware(toolTimeoutMiddleware(toolTimeout, logger.Warn))

	// Build the metadata provider from config. NewPathProvider handles parse
	// errors internally (falls back to generic resolver) — labels are cosmetic,
	// never a startup blocker.
	meta := metaprovider.NewPathProvider(cfg.LibraryCollections, cfg.BooksDir)

	// The tool handlers share the same provider so the `book` argument on the
	// search tools and the list_books labels match the dashboard's labels.
	handlers := NewToolHandlers(database, meta)
	handlers.identity = newIdentityResolver(cfg)

	annotations := readOnlyAnnotations()

	// Add semantic search tool
	mcpServer.AddTool(&mcp.Tool{
		Name: "semantic_search_audiobooks",
		Description: "Search audiobook transcriptions by meaning (vector similarity). " +
			"Searches the WHOLE library by default; pass `book` to scope the search to a single title. " +
			"Each hit is a chunk (the embedding/search unit — a chunk is tens of consecutive ASR " +
			"segments grouped together, so one book has far fewer chunks than segments). " +
			"Each structured hit carries the book's series[] as {name, sequence} entries (omitted when the " +
			"book has no series metadata). " +
			"Use this to find passages about a concept; use list_books to discover titles, " +
			"get_chunk_context to expand around a hit, and get_transcript to read full text.",
		Annotations:  annotations,
		InputSchema:  semanticSearchSchema(),
		OutputSchema: outputSchemaFor[SearchResultsOutput](),
	}, handlers.handleSemanticSearch)

	// Add text search tool
	mcpServer.AddTool(&mcp.Tool{
		Name: "text_search_audiobooks",
		Description: "Search audiobook transcriptions by literal/keyword text (trigram match). " +
			"Searches the WHOLE library by default; pass `book` to scope the search to a single title. " +
			"Each hit is a chunk (the search unit — a chunk is tens of consecutive ASR segments grouped " +
			"together). Ranked by trigram match, not vector distance — results carry a \"trigram match\" " +
			"label, NOT a semantic-similarity score. " +
			"Each structured hit carries the book's series[] as {name, sequence} entries (omitted when the " +
			"book has no series metadata). " +
			"Case, punctuation and apostrophes are ignored when matching, so a quote typed without its " +
			"commas still finds it (\"blood as I was saying\" matches \"blood, as I was saying.\"; " +
			"\"OBrien\" matches \"O'Brien\"). " +
			"Use this for exact phrases or names; use semantic_search_audiobooks for conceptual queries.",
		Annotations:  annotations,
		InputSchema:  textSearchSchema(),
		OutputSchema: outputSchemaFor[SearchResultsOutput](),
	}, handlers.handleTextSearch)

	// Add show_passages tool — the same search shown to the user as an app.
	mcpServer.AddTool(&mcp.Tool{
		Name:  "show_passages",
		Title: "Show passages",
		Description: "Show the user passages from their audiobooks, grouped by book, in a panel they can open and " +
			"read. Use it once, with the final query, when the user wants to SEE the passages; while you are still " +
			"looking around, use semantic_search_audiobooks and text_search_audiobooks, which show nothing. " +
			"by=\"meaning\" (default) finds passages about something, by=\"words\" finds an exact phrase or name. " +
			"Searches the whole library unless `book` names one title. Each passage says where in the book it is " +
			"and carries the chunk ID get_chunk_context takes. The user sees the full passages, so don't repeat them.",
		Annotations:  annotations,
		InputSchema:  showPassagesSchema(),
		OutputSchema: outputSchemaFor[PassagesOutput](),
		Meta:         passagesApp.meta(),
	}, handlers.handleShowPassages)

	// Add show_transcript tool — a transcript shown to the user as an app.
	mcpServer.AddTool(&mcp.Tool{
		Name:  "show_transcript",
		Title: "Show transcript",
		Description: "Open a book's transcript for the user to read, in a panel where they can read on in either " +
			"direction. Use it once, when the user wants to READ from some point; to read text yourself, use " +
			"get_transcript or get_chunk_context, which show nothing. Say where to open it: `find` (exact words, " +
			"best with `book`), `chunkID` (a search hit) or just `book` (its start). For a passage described in " +
			"other words, find its chunk with semantic_search_audiobooks first. The user sees the text, so don't repeat it.",
		Annotations:  annotations,
		InputSchema:  showTranscriptSchema(),
		OutputSchema: outputSchemaFor[ReaderOutput](),
		Meta:         readerApp.meta(),
	}, handlers.handleShowTranscript)

	// Add show_library tool — the library shown to the user as an app.
	mcpServer.AddTool(&mcp.Tool{
		Name:  "show_library",
		Title: "Show library",
		Description: "Show the user their audiobook library in a panel they can look through: books grouped by series, " +
			"with their lengths, to filter and to pick one from. Use it once, when the user wants to BROWSE or asks what " +
			"they have; to look up a title yourself use list_books, which shows nothing. `author` or `series` narrow it. " +
			"The user sees the list, so don't repeat it.",
		Annotations:  annotations,
		InputSchema:  showLibrarySchema(),
		OutputSchema: outputSchemaFor[LibraryOutput](),
		Meta:         libraryApp.meta(),
	}, handlers.handleShowLibrary)

	// Add list_books tool — the library inventory.
	mcpServer.AddTool(&mcp.Tool{
		Name: "list_books",
		Description: "List the audiobook library inventory: each book with author, title, series " +
			"membership, track progress (done/total), total duration, word count, and embedded-chunk count. " +
			"This is the inventory tool — use it to discover which titles exist before scoping a " +
			"search or fetching a transcript. Pass format=tree to group the same books under their " +
			"authors, or format=series to group them by series (ordered by sequence within each series). " +
			"Pass series=\"Dune\" to filter to one series (case-insensitive substring). Each structured book " +
			"carries series[] as {name, sequence} entries — sequence is a STRING because novellas use " +
			"positions like \"1.5\" — and is omitted for books with no series metadata.",
		Annotations:  annotations,
		InputSchema:  listBooksSchema(),
		OutputSchema: outputSchemaFor[ListBooksOutput](),
	}, handlers.handleListBooks)

	// Add get_transcript tool — read the full transcript text (paginated).
	mcpServer.AddTool(&mcp.Tool{
		Name: "get_transcript",
		Description: "Read the full transcript of a book/track, so you can READ the text rather than only " +
			"search fragments. Provide `book` (a title) or `trackID` (a job id from list_books / a track chooser). " +
			"If a book has multiple tracks, this returns the track list so you can pick one by trackID. " +
			"WHICH TEXT: when the track has reviewed corrections, this serves the CORRECTED text — the same " +
			"text search returns — as chunks (each with its start/end time, paged by CHUNK, default 10, max 25) " +
			"and NO word timestamps; the response says `corrected: true`. Otherwise it serves the ASR record as " +
			"timestamped SEGMENTS (`corrected: false`; far more segments than chunks — a chunk is tens of " +
			"consecutive segments). offset/limit count whichever `unit` the response names, and the footer gives " +
			"the next offset. Per-word timestamps are HIDDEN by default; includeWordTimestamps=true returns the " +
			"ASR segments with each word's start/end (for \"exactly when was X said\") — always the UNCORRECTED " +
			"text, flagged in `note` when corrections exist.",
		Annotations:  annotations,
		InputSchema:  getTranscriptSchema(),
		OutputSchema: outputSchemaFor[TranscriptOutput](),
	}, handlers.handleGetTranscript)

	// Add chunk context tool
	mcpServer.AddTool(&mcp.Tool{
		Name: "get_chunk_context",
		Description: "Get the chunks surrounding a search hit, so you can read the full text around a match. " +
			"Operates on CHUNKS (the search/embedding unit — a chunk is tens of consecutive ASR segments grouped " +
			"together; use get_transcript to page raw segments instead). Pass the chunk's UUID from a search result. " +
			"Rows carry the same per-book metadata as a search hit, including series[] as {name, sequence} entries.",
		Annotations:  annotations,
		InputSchema:  getChunkContextSchema(),
		OutputSchema: outputSchemaFor[SearchResultsOutput](),
	}, handlers.handleGetContext)

	// ─── Correction review (CONTRACT §2.17) ──────────────────────────────────
	// The first tools on this server that WRITE. They expose the human gate of
	// the correction overlay: the judge proposes, a reviewer disposes, and the
	// decision is replayed onto a regenerated projection. What they can write is
	// narrow by construction — the decisions layer plus one chunk's re-embed
	// flag — and every write is reversible: a state flip has an inverse, and no
	// finding is ever deleted.

	// Add correction worklist tool (read-only).
	mcpServer.AddTool(&mcp.Tool{
		Name: "list_transcript_corrections",
		Description: "Review the transcription corrections proposed for the audiobook library. Each row is a " +
			"suspected ASR error with the span it covers, the proposed replacement, its issue type and " +
			"confidence, its current decision state, and the surrounding ORIGINAL transcript text — enough " +
			"to judge whether the correction is right. It also reports whether the correction still ANCHORS " +
			"to the text (a finding whose span no longer resolves can never be applied) and which actions " +
			"are legal on it. Defaults to the undecided (`proposed`) queue; pass state=all to see every row. " +
			"Scope with `book` or `path`. Use decide_transcript_correction to act on a row.",
		Annotations:  annotations,
		InputSchema:  listCorrectionsSchema(),
		OutputSchema: outputSchemaFor[ListCorrectionsOutput](),
	}, handlers.handleListCorrections)

	// Add correction decision tool (writes transcript_findings.patch_state).
	mcpServer.AddTool(&mcp.Tool{
		Name: "decide_transcript_correction",
		Description: "Accept, reject, revert, or reconsider one proposed transcript correction. Accepting is " +
			"what makes a correction real: it is replayed onto the chunk's regenerated text on the next " +
			"rebuild, so the searchable/displayed text changes and that chunk is re-embedded. Rejecting " +
			"records the decision and changes no text. Reverting withdraws an already-applied correction — " +
			"the next rebuild simply stops replaying it. Nothing here edits the original ASR transcript, " +
			"which is immutable, and no finding is ever deleted, so every decision is reversible. " +
			"Read the correction first (list_transcript_corrections) — illegal moves are refused.",
		Annotations:  decisionAnnotations(),
		InputSchema:  decideCorrectionSchema(),
		OutputSchema: outputSchemaFor[DecideCorrectionOutput](),
	}, handlers.handleDecideCorrection)

	// Add direct-edit tool (writes a human-authored correction).
	mcpServer.AddTool(&mcp.Tool{
		Name: "create_transcript_correction",
		Description: "Correct a span of transcript text that no model proposed a fix for — the direct-edit " +
			"escape hatch. Pass the chunk UUID (from a search result), the exact span to replace copied " +
			"VERBATIM from the chunk's original text, and the replacement. The edit is verified before it " +
			"is recorded: the span must resolve to exactly one position in that chunk (pass `occurrence` " +
			"when it repeats), the chunk must not have changed, and the span must not overlap a correction " +
			"already accepted there. It is stored as a replayable correction attributed to the caller, not as a " +
			"rewrite of the transcript — the original ASR record is immutable and never edited. The chunk " +
			"is then re-embedded so search reflects the corrected text. Use dry_run=true to check that a " +
			"span anchors before recording anything.",
		Annotations:  editAnnotations(),
		InputSchema:  createCorrectionSchema(),
		OutputSchema: outputSchemaFor[CreateCorrectionOutput](),
	}, handlers.handleCreateCorrection)

	registerApps(mcpServer, cfg.MCPViewsDir, logger.Warn)

	s := &MCPServer{
		server:           mcpServer,
		handlers:         handlers,
		logger:           logger,
		db:               database,
		runnerStaleAfter: staleAfter,
		embedURL:         cfg.EmbeddingsBaseURL,
		meta:             meta,
		controlToken:     cfg.ControlAPIToken,
		runnerToken:      cfg.RunnerAPIToken,
		asrServers:       cfg.ASRServers,
		cfg:              cfg,
		evalInPipeline:   cfg.EvalInPipeline,
		// 2s timeout keeps a slow/unreachable gpu-arbiter from stalling the page;
		// 5s TTL coalesces the /servers + /api/v1/status probes within one refresh.
		prober: newHTTPGPUProber(2*time.Second, 5*time.Second),
		// AI endpoint /models probe: same timeout/TTL budget as the gpu-arbiter
		// prober so a slow upstream can't stall the Models page.
		endpointProber: newHTTPEndpointProber(2*time.Second, 5*time.Second),
		gatewayProber:  newHTTPGatewayProber(2*time.Second, gatewayProbeTTL),
	}
	s.models = newModelsCaches(database, logger.Warn)
	s.initEval(cfg)
	// Prometheus metrics (CONTRACT §2.16): the scrape-time collector reads the DB
	// for current-state gauges. s.db satisfies metrics.StatsSource.
	s.metrics = metrics.New(s.db, 2*time.Second)
	return s
}

// initEval resolves the LLM-as-judge chat endpoint once at construction and
// binds the on-demand eval runner. When no eval endpoint resolves (no
// AI_ROLES.eval and no EVAL_CHAT_* fallback), eval.configured stays false and
// the "run eval" buttons are hidden — the dashboard never POSTs into a
// guaranteed failure. The runner binds s.db as the read-only ChunkReader and
// insert-only FindingWriter; the judge issues no transcript mutations.
func (s *MCPServer) initEval(cfg *config.Config) {
	db := s.db
	// The judge is resolved per run on the propose step's effective model
	// (CONTRACT §2.20): a model_settings change applies to the next click
	// without a restart, and an invalid row fails the run instead of judging
	// with the env model. Bound even without an env judge, so a valid
	// propose row alone enables the buttons (evalConfigured).
	s.eval.run = func(ctx context.Context, opts eval.RunOptions) (eval.RunStats, error) {
		eff, err := s.effectiveStep(ctx, cfg, recipe.StepPropose)
		if err != nil {
			return eval.RunStats{}, err
		}
		chat, err := eval.ResolveChatClient(eval.ConfigSource(eff))
		if err != nil {
			return eval.RunStats{}, err
		}
		_, stats, err := eval.Run(ctx, db, eval.NewJudgeForConfig(chat, eff), db, opts)
		return stats, err
	}
	chat, err := eval.ResolveChatClient(eval.ConfigSource(cfg))
	if err != nil {
		s.logger.Info("eval layer disabled in env (no chat endpoint configured); a propose model setting can enable it", "reason", err)
		return
	}
	s.eval.configured = true
	s.eval.model = chat.Model()
	s.eval.source = judgeSourceEnv
	if _, ok := evalEndpoint(cfg); ok {
		s.eval.source = judgeSourceRegistry
	}
	if er, ok := chat.(eval.EndpointReporter); ok {
		if ep := er.Endpoint(); ep.Host != "" {
			s.eval.host = ep.Host
			if ep.Port != 0 {
				s.eval.host = fmt.Sprintf("%s:%d", ep.Host, ep.Port)
			}
		}
	}
}

// StartStdio starts the MCP server using stdio transport
func (s *MCPServer) StartStdio() error {
	s.logger.Info("Starting MCP server with stdio transport")

	return s.server.Run(context.Background(), &mcp.StdioTransport{})
}

// getOnly wraps a handler so non-GET requests get 405 Method Not Allowed.
// Used for the dashboard routes (which are read-only) in place of a "GET /"
// ServeMux method pattern, which would conflict with the method-less /mcp and
// /health routes and panic at registration.
func getOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h(w, r)
	}
}

// buildMux constructs the HTTP mux used by the HTTP transport.
//
// Routes:
//
//	GET  /                     — home: the Pipeline ops page (full HTML shell)
//	GET  /library              — Library page (shell)
//	GET  /pipeline             — Pipeline ops page (status fragment + folded-in Failed view)
//	GET  /track                — per-track detail page (shell)
//	GET  /track/data           — per-track detail fragment (header + reader + chunks)
//	GET  /status/data          — htmx-refreshed fragment (counts + recent jobs + controls)
//	GET  /failed/data          — failed-jobs fragment (no standalone page; rendered inside /pipeline)
//	GET  /servers              — Models page (shell)
//	GET  /servers/data         — Models fragment (role board + recipes + runners + endpoints)
//	GET  /servers/track-record — Models "Track record" fragment (judge passes + decisions per model alias)
//	GET  /static/htmx.min.js   — vendored htmx library
//	POST /actions/requeue      — re-transcribe one job (htmx-guarded)
//	POST /actions/retry-failed — re-transcribe all failed jobs (htmx-guarded)
//	POST /actions/run          — arm a bounded run of N claims then auto-pause (htmx + token)
//	POST /actions/run-clear    — clear a bounded run / back to unlimited (htmx + token)
//	POST /actions/eval         — run the LLM judge over one book (htmx + token, async)
//	POST /actions/eval-sample  — run the LLM judge over a library sample (htmx + token, async)
//	GET  /api/v1/status              — pipeline status snapshot (JSON, no auth)
//	GET  /api/v1/audit/{source}      — audit trail rows as stored, paged by id (JSON, no auth)
//	GET  /api/v1/pipeline/pause      — current pause/run-limit state (JSON, no auth)
//	PUT  /api/v1/pipeline/pause      — pause/resume (JSON, bearer token)
//	POST /api/v1/pipeline/run        — run N jobs then auto-pause (JSON, bearer token)
//	DELETE /api/v1/pipeline/run      — clear a bounded run (JSON, bearer token)
//	POST /api/v1/runner/update       — request a runner self-update (JSON, bearer token)
//	GET  /api/v1/openapi.yaml        — this API's OpenAPI 3.1 contract (YAML, no auth)
//	*    /api/v1/asr/*               — ASR runner API (JSON, RUNNER_API_TOKEN; asrapi.go)
//	GET  /health               — liveness probe (always 200 "ok")
//	GET  /readyz               — readiness probe (200 if DB ping OK, 503 otherwise)
//	POST /mcp                  — MCP streamable-HTTP handler (stateless; GET/DELETE answer 405)
//
// Extracted so that tests can wire the same mux without binding a port.
func (s *MCPServer) buildMux() *http.ServeMux {
	// getServer returns the single prebuilt server for every request — the tool
	// set is process-wide, not per-request.
	//
	// Stateless is required, not optional: a stateful handler rejects a forwarded
	// _meta protocolVersion with -32022; only stateless serves 2026-07-28 (docs/CONTRACT.md §2.2).
	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s.server },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)

	mux := http.NewServeMux()

	// The home page (/) is now the Library; the Pipeline ops page lives at
	// /pipeline (status fragment + folded-in Failed view). Each page shell loads
	// its data fragment via htmx. GET is enforced with a wrapper rather than a
	// "GET /" method pattern, which would conflict with the method-less "/mcp"
	// route and make ServeMux panic. Only reachable under HTTP transport.
	// "/" is the home/default page → the Pipeline ops page. handlePipelinePage is
	// the catch-all (it 404s unmatched paths). Library moved to "/library".
	mux.HandleFunc("/", getOnly(s.handlePipelinePage))
	mux.HandleFunc("/pipeline", getOnly(s.handlePipelinePage))
	mux.HandleFunc("/status/data", getOnly(s.handleStatusData))
	mux.HandleFunc("/library", getOnly(s.handleLibraryPage))
	mux.HandleFunc("/library/data", getOnly(s.handleLibraryData))
	mux.HandleFunc("/book", getOnly(s.handleBookPage))
	mux.HandleFunc("/book/data", getOnly(s.handleBookData))
	mux.HandleFunc("/track", getOnly(s.handleTrackPage))
	mux.HandleFunc("/track/data", getOnly(s.handleTrackData))
	mux.HandleFunc("/track/segments", getOnly(s.handleTrackSegments))
	mux.HandleFunc("/servers", getOnly(s.handleServersPage))
	mux.HandleFunc("/servers/data", getOnly(s.handleServersData))
	mux.HandleFunc("/runs/data", getOnly(s.handleRunsData))
	mux.HandleFunc("/servers/track-record", getOnly(s.handleTrackRecordData))
	mux.HandleFunc("/findings", getOnly(s.handleFindingsPage))
	mux.HandleFunc("/findings/data", getOnly(s.handleFindingsData))

	// Per-book transcript search (read-only; accepts the htmx form POST or a GET).
	// Specific path → method patterns are safe (no "/" catch-all conflict).
	mux.HandleFunc("GET /search/book", s.handleBookSearch)
	mux.HandleFunc("POST /search/book", s.handleBookSearch)
	mux.HandleFunc("/failed/data", getOnly(s.handleFailedData))

	// Vendored htmx (pinned), served from the binary so the dashboard needs no
	// external CDN at runtime.
	mux.HandleFunc("/static/htmx.min.js", getOnly(s.handleHTMX))

	// Mutating actions — POST-only (method pattern is safe here: these are
	// specific paths, unlike the "/" catch-all). htmx-guarded inside the handler.
	mux.HandleFunc("POST /actions/requeue", s.handleRequeueJob)
	mux.HandleFunc("POST /actions/retry-failed", s.handleRetryFailed)
	mux.HandleFunc("POST /actions/book-requeue", s.handleBookRequeue)
	mux.HandleFunc("POST /actions/pause", s.handlePause)
	mux.HandleFunc("POST /actions/resume", s.handleResume)
	// Bounded-run controls (Pipeline page): arm a run of N claims then auto-pause,
	// or clear the bound. htmx-guarded + fail-closed on an unset CONTROL_API_TOKEN.
	mux.HandleFunc("POST /actions/run", s.handleRunBudget)
	mux.HandleFunc("POST /actions/run-clear", s.handleClearBudget)
	// On-demand LLM-as-judge runs (CONTRACT §2.15): htmx-guarded, fail-closed on
	// an unset CONTROL_API_TOKEN, async (background goroutine).
	mux.HandleFunc("POST /actions/eval", s.handleEvalBook)
	mux.HandleFunc("POST /actions/eval-sample", s.handleEvalSample)
	// Clear recorded findings (htmx-guarded, fail-closed on an unset
	// CONTROL_API_TOKEN like the eval actions). Archives transcript_findings
	// rows as superseded (never deletes), then re-renders the /findings fragment.
	mux.HandleFunc("POST /actions/findings-clear", s.handleFindingsClear)
	// Runner self-update (CONTRACT §2.12): request the runner switch to a target
	// earmark tag (or clear the request). htmx-guarded + fail-closed on an unset
	// CONTROL_API_TOKEN; the runner performs the swap.
	mux.HandleFunc("POST /actions/runner-update", s.handleRunnerUpdate)

	// JSON control API (script/agent-facing) — distinct from the htmx dashboard
	// actions above. Reads are unauthenticated; mutations require the bearer token
	// (requireToken). These specific method+path patterns don't conflict with the
	// "/" catch-all or the method-less "/mcp" handler.
	//
	// The routes themselves live in the apiRoutes table in routes.go, which is the
	// single source of truth shared with docs/openapi.yaml (TestOpenAPISync keeps
	// the two in exact sync).
	s.registerAPIRoutes(mux)

	// Liveness — no external deps. Both /health (back-compat) and /healthz (the
	// uniform name the ingest pod also exposes) are served so Helm probes can use
	// /healthz on both pods.
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}
	mux.HandleFunc("/health", healthHandler)
	mux.HandleFunc("/healthz", healthHandler)

	// Prometheus metrics (CONTRACT §2.16). nil in the demo (no DB scrape source).
	if s.metrics != nil {
		mux.Handle("GET /metrics", s.metrics.Handler())
	}

	// Readiness — confirms the DB pool is reachable before accepting traffic.
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.db.Ping(ctx); err != nil {
			s.logger.Warn("readyz: DB ping failed", "error", err)
			http.Error(w, "db unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// MCP protocol handler at /mcp (ServeHTTP handles all methods; path-based
	// routing is done internally by the SDK when used as an http.Handler).
	mux.Handle("/mcp", mcpHandler)

	return mux
}

// StartHTTP starts the MCP server using HTTP transport on the specified address.
func (s *MCPServer) StartHTTP(addr string) error {
	s.logger.Info("Starting MCP server with HTTP transport", "address", addr)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           s.buildMux(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	return httpSrv.ListenAndServe()
}

// GetServerInfo returns server information for introspection
func (s *MCPServer) GetServerInfo() (string, string) {
	return "earmark", "1.0.0"
}

// Close gracefully shuts down the MCP server
func (s *MCPServer) Close() error {
	s.logger.Info("Shutting down MCP server")
	return nil
}

// errSharedAPIToken refuses a start with RUNNER_API_TOKEN equal to
// CONTROL_API_TOKEN (CONTRACT §2.4, §2.12.3).
var errSharedAPIToken = errors.New("RUNNER_API_TOKEN and CONTROL_API_TOKEN are set to the same value: " +
	"the runner API and the control API must use distinct tokens (a runner host would hold the operator's " +
	"control token, and rotating one would rotate both); set a different RUNNER_API_TOKEN")

// errSharedGatewayToken refuses a start with MCP_GATEWAY_TOKEN equal to either
// API token: a runner host could then name itself as any agent.
var errSharedGatewayToken = errors.New("MCP_GATEWAY_TOKEN is set to the same value as RUNNER_API_TOKEN or " +
	"CONTROL_API_TOKEN: it vouches for agent names, so only the MCP gateway may hold it; set a different value")

// checkAPITokens is the startup check of the bearer tokens: the ones that are
// set must differ. Each route accepts exactly one of them, so a shared value
// would hand every runner host the control API's mutations. The errors never
// contain a token.
func checkAPITokens(cfg *config.Config) error {
	if cfg.RunnerAPIToken != "" && cfg.RunnerAPIToken == cfg.ControlAPIToken {
		return errSharedAPIToken
	}
	if g := cfg.MCPGatewayToken; g != "" && (g == cfg.RunnerAPIToken || g == cfg.ControlAPIToken) {
		return errSharedGatewayToken
	}
	return nil
}

// StartMCPService is a convenience function to start MCP server with configuration
func StartMCPService(database DBInterface, cfg *config.Config) error {
	return StartMCPServiceWithTelemetry(database, cfg, nil)
}

// StartMCPServiceWithTelemetry is StartMCPService that also serves tel's
// OpenTelemetry instruments on /metrics and bridges this server's metric
// registry into tel's OTLP push (CONTRACT §2.16). tel may be nil.
func StartMCPServiceWithTelemetry(database DBInterface, cfg *config.Config, tel *telemetry.Telemetry) error {
	if err := checkAPITokens(cfg); err != nil {
		return err
	}
	mcpServer := NewMCPServer(database, cfg)
	if tel != nil {
		mcpServer.metrics.AddGatherer(tel.Gatherer())
		tel.SetLegacyGatherer(mcpServer.metrics.Gatherer())
	}

	// Check for MCP_TRANSPORT environment variable to determine transport type
	transport := os.Getenv("MCP_TRANSPORT")
	if transport == "" {
		transport = "stdio" // Default to stdio
	}

	switch transport {
	case "stdio":
		return mcpServer.StartStdio()
	case "http":
		addr := cfg.MCPHTTPAddr // use config value (populated from MCP_HTTP_ADDR) rather than re-reading env
		if addr == "" {
			addr = ":8081"
		}
		return mcpServer.StartHTTP(addr)
	default:
		return fmt.Errorf("unsupported MCP transport: %s (use 'stdio' or 'http')", transport)
	}
}
