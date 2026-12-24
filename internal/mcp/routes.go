package mcp

import "net/http"

// apiRoute describes one route of the JSON control API (/api/v1/*).
//
// The apiRoutes table below is the single source of truth for both
// registerAPIRoutes and the OpenAPI sync test (openapi_sync_test.go), so
// docs/openapi.yaml cannot silently drift from the registered surface: adding a
// route here without documenting it (or vice versa) fails TestOpenAPISync.
type apiRoute struct {
	Method  string
	Pattern string
	// auth selects the bearer token the route demands (see apiAuth).
	auth apiAuth
	// handler is the method expression for the route's handler, bound to the
	// receiver at registration time.
	handler func(*MCPServer, http.ResponseWriter, *http.Request)
}

// apiAuth is a route's authentication: which bearer token it demands. The
// control and runner tokens are separate secrets guarding separate surfaces —
// a runner token cannot drive the control API and a control token cannot act
// as a runner.
type apiAuth int

const (
	// authNone: registered bare. Control-API reads are deliberately
	// unauthenticated (§2.12).
	authNone apiAuth = iota
	// authControl: "Authorization: Bearer <CONTROL_API_TOKEN>" (401 when
	// absent/wrong), failing closed with 503 when no token is configured.
	authControl
	// authRunner: "Authorization: Bearer <RUNNER_API_TOKEN>" on the ASR runner
	// API (/api/v1/asr/*, §2.12 "ASR runner API"), same 401/503 posture.
	authRunner
)

// apiRoutes is the complete JSON control API surface (CONTRACT §2.12).
//
// Deliberately scoped: the htmx dashboard routes (the page shells, their
// "/…/data" fragments, and the "POST /actions/*" mutations) return HTML
// fragments, not JSON, and are NOT part of this contract — they are excluded
// from both this table and docs/openapi.yaml on purpose. Likewise the probes
// (/health, /healthz, /readyz), /metrics, /static/*, and the MCP transport at
// /mcp, none of which are control-API operations.
//
// Keep in sync with docs/openapi.yaml — TestOpenAPISync enforces that both
// directions match exactly.
var apiRoutes = []apiRoute{
	// Read-only routes — unauthenticated; the pipeline snapshot is non-sensitive
	// and the spec is the public contract.
	{Method: "GET", Pattern: "/api/v1/status", handler: (*MCPServer).handleAPIStatus},
	{Method: "GET", Pattern: "/api/v1/runs", handler: (*MCPServer).handleAPIRuns},
	{Method: "GET", Pattern: "/api/v1/audit/{source}", handler: (*MCPServer).handleAPIAudit},
	{Method: "GET", Pattern: "/api/v1/pipeline/pause", handler: (*MCPServer).handleAPIPauseGet},
	// The ASR runner's self-report (CONTRACT §1.12): redacted and capped by the
	// runner, so open like the other reads.
	{Method: "GET", Pattern: "/api/v1/runner/report", handler: (*MCPServer).handleAPIRunnerReport},
	{Method: "GET", Pattern: "/api/v1/openapi.yaml", handler: (*MCPServer).handleOpenAPISpec},
	// A book's current lexicon (CONTRACT §2.21): book metadata, open like the
	// other reads.
	{Method: "GET", Pattern: "/api/v1/books/lexicon", handler: (*MCPServer).handleAPILexiconGet},

	// Mutating routes — bearer-token guarded, fail-closed (503) when
	// CONTROL_API_TOKEN is unset.
	{Method: "PUT", Pattern: "/api/v1/pipeline/pause", auth: authControl, handler: (*MCPServer).handleAPIPausePut},
	{Method: "POST", Pattern: "/api/v1/pipeline/run", auth: authControl, handler: (*MCPServer).handleAPIRun},
	{Method: "DELETE", Pattern: "/api/v1/pipeline/run", auth: authControl, handler: (*MCPServer).handleAPIRunClear},
	{Method: "POST", Pattern: "/api/v1/runner/update", auth: authControl, handler: (*MCPServer).handleAPIRunnerUpdate},
	// Generates (paid model call) and stores a book lexicon (CONTRACT §2.21).
	{Method: "POST", Pattern: "/api/v1/books/lexicon", auth: authControl, handler: (*MCPServer).handleAPILexiconPost},

	// ASR runner API (CONTRACT §2.12 "ASR runner API") — the runner's database
	// protocol over HTTP, plus gpu-arbiter's resume (a compatibility no-op).
	// Every route, reads included, needs RUNNER_API_TOKEN and fails closed
	// (503) without it. The prefix is /api/v1/asr/, apart from the
	// control-token /api/v1/runner/update an operator uses to REQUEST an update.
	{Method: "GET", Pattern: "/api/v1/asr/info", auth: authRunner, handler: (*MCPServer).handleASRInfo},
	{Method: "GET", Pattern: "/api/v1/asr/control", auth: authRunner, handler: (*MCPServer).handleASRControl},
	{Method: "POST", Pattern: "/api/v1/asr/heartbeat", auth: authRunner, handler: (*MCPServer).handleASRHeartbeat},
	{Method: "PUT", Pattern: "/api/v1/asr/gpu-parked", auth: authRunner, handler: (*MCPServer).handleASRGPUParked},
	{Method: "PUT", Pattern: "/api/v1/asr/update-state", auth: authRunner, handler: (*MCPServer).handleASRUpdateState},
	{Method: "POST", Pattern: "/api/v1/asr/claim", auth: authRunner, handler: (*MCPServer).handleASRClaim},
	{Method: "GET", Pattern: "/api/v1/asr/jobs/{id}", auth: authRunner, handler: (*MCPServer).handleASRJobStatus},
	{Method: "POST", Pattern: "/api/v1/asr/jobs/{id}/heartbeat", auth: authRunner, handler: (*MCPServer).handleASRJobHeartbeat},
	{Method: "POST", Pattern: "/api/v1/asr/jobs/{id}/complete", auth: authRunner, handler: (*MCPServer).handleASRComplete},
	{Method: "POST", Pattern: "/api/v1/asr/jobs/{id}/release", auth: authRunner, handler: (*MCPServer).handleASRRelease},
	{Method: "POST", Pattern: "/api/v1/asr/jobs/{id}/release-transient", auth: authRunner, handler: (*MCPServer).handleASRReleaseTransient},
	{Method: "POST", Pattern: "/api/v1/asr/jobs/{id}/fail", auth: authRunner, handler: (*MCPServer).handleASRFail},
	{Method: "POST", Pattern: "/api/v1/asr/arbiter/resume", auth: authRunner, handler: (*MCPServer).handleASRArbiterResume},
	// The runner.py embedded in this build, for the runner's self-update.
	{Method: "GET", Pattern: "/api/v1/asr/runner-source", auth: authRunner, handler: (*MCPServer).handleASRRunnerSource},
}

// registerAPIRoutes registers every route in apiRoutes on mux, wrapped in
// requireToken with the token its auth kind names (authNone → bare). Runner
// routes are also counted in earmark_asr_api_requests_total{route,code}
// (§2.16), auth failures included. Each pattern is a specific method+path, so
// none of them conflict with the "/" catch-all page handler or the method-less
// "/mcp" handler.
func (s *MCPServer) registerAPIRoutes(mux *http.ServeMux) {
	for _, rt := range apiRoutes {
		fn := rt.handler
		h := func(w http.ResponseWriter, r *http.Request) { fn(s, w, r) }
		switch rt.auth {
		case authNone:
			// Registered bare.
		case authControl:
			h = requireToken(s.controlToken, "control API token not configured", h)
		case authRunner:
			h = s.countASRRequest(rt.Pattern,
				requireToken(s.runnerToken, "runner API token not configured", h))
		}
		mux.HandleFunc(rt.Method+" "+rt.Pattern, h)
	}
}
