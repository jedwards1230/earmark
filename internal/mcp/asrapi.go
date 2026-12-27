package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/lexicon"
	"github.com/jedwards1230/earmark/internal/runnerfollow"
	"github.com/jedwards1230/earmark/internal/version"
	"github.com/jedwards1230/earmark/runner"
)

// ASR runner API (/api/v1/asr/*, CONTRACT §2.12 "ASR runner API").
//
// The Python ASR runner's database protocol — gated claim, job and liveness
// heartbeats, done/fail/release, self-update state, the GPU-parked stamp —
// served over HTTP so the runner host needs no route to Postgres. Each handler
// is a thin shell over one internal/db call (internal/db/runnerapi.go), apart
// from the arbiter resume, a compatibility no-op, and the runner source, the
// runner.py embedded in this build (for the runner's self-update).
//
// Posture, for every route:
//
//   - RUNNER_API_TOKEN bearer auth, failing closed (503) when unset; the
//     control token is not accepted here (and this token is not accepted on
//     the control mutations) — see requireToken.
//   - JSON bodies, camelCase keys, unknown fields IGNORED (unlike the control
//     API, which rejects them): within apiVersion 1 a newer runner may send
//     fields an older server does not know. Error bodies are {"error":"…"}.
//   - A body is exactly one JSON value (or empty): trailing content → 400.
//     Bodies are capped (64 KiB; 64 MiB for complete) → 413 past the cap,
//     trailing bytes included, and must arrive within a read deadline (10 s;
//     2 min for complete) → 408 when the client is slower.
//   - {id} must be a UUID and "runner" (RUNNER_IDENTITY, 1–200 characters) is
//     required on every call that touches a job → 400 otherwise.
//   - A database error is a logged 500; nothing about it is echoed. On the
//     write routes, a deterministic data error (SQLSTATE class 22/23, e.g. a
//     NUL byte in a text field) is a 422 instead: the runner treats 5xx as
//     transient and would retry a request that can never succeed.
//
// Responses are additive-only within apiVersion 1: clients ignore unknown
// fields, and the server may add fields, routes and info features.

const (
	// asrAPIVersion is the runner API's version (GET /api/v1/asr/info). A
	// breaking change needs a new version and a new prefix.
	asrAPIVersion = 1

	// asrBodyLimit caps every runner request body but complete's.
	asrBodyLimit = 64 << 10
	// asrCompleteBodyLimit caps complete's body: the transcript segments are
	// stored verbatim, and the largest measured is 10.7 MB (a 12.3 h track).
	asrCompleteBodyLimit = 64 << 20

	// asrRunnerMaxLen bounds the runner identity, in characters.
	asrRunnerMaxLen = 200

	// asrDBTimeout bounds one handler's database work; asrCompleteTimeout the
	// complete transaction, which writes a multi-megabyte jsonb.
	asrDBTimeout       = 30 * time.Second
	asrCompleteTimeout = 2 * time.Minute
	// asrBodyReadTimeout bounds reading a runner request body (the server
	// sets only ReadHeaderTimeout); asrCompleteReadTimeout complete's, which
	// can be tens of megabytes.
	asrBodyReadTimeout     = 10 * time.Second
	asrCompleteReadTimeout = 2 * time.Minute
)

// asrFeatures are the route groups this server supports, advertised by GET
// /api/v1/asr/info. New groups are appended; a listed one is never removed or
// changed within apiVersion 1.
var asrFeatures = []string{
	"control", "heartbeat", "gpu-parked", "update-state", "claim", "jobs", "arbiter-resume",
	"runner-source",
}

// asrRunnerStore is the database capability behind the runner API. *db.DB
// implements it; the demo and the test mocks do not, and the routes then
// answer 503 (after authentication) instead of failing to compile in.
type asrRunnerStore interface {
	RunnerControl(ctx context.Context) (db.RunnerControlState, error)
	RunnerHeartbeat(ctx context.Context, version string) error
	SetRunnerGPUParked(ctx context.Context, parked bool) error
	SetRunnerUpdateState(ctx context.Context, state string, errMsg, version *string) (bool, error)
	ClaimJob(ctx context.Context, runner string) (db.ClaimResult, error)
	JobHeartbeat(ctx context.Context, jobID, runner string) (bool, error)
	CompleteJob(ctx context.Context, jobID string, r db.TranscriptResult) (db.CompleteResult, error)
	ReleaseJob(ctx context.Context, jobID, runner string) (bool, error)
	ReleaseJobTransient(ctx context.Context, jobID, runner, errMsg string) (*string, error)
	FailJob(ctx context.Context, jobID, runner, errMsg string) (bool, error)
	JobStatus(ctx context.Context, jobID string) (string, error)
	SchemaVersion(ctx context.Context) (int64, error)
}

// The production store must satisfy asrRunnerStore: asrStore discovers it by
// type assertion, so a signature drift would otherwise compile cleanly and
// answer 503 on every runner route in production.
var _ asrRunnerStore = (*db.DB)(nil)

// ─── Wire types ──────────────────────────────────────────────────────────────
//
// Named, like the control API's, so openapi_schemas.go derives their documented
// shape (roleOpenRequest: unknown fields are ignored, not rejected).

// asrInfo is GET /api/v1/asr/info: discovery and the extension point.
type asrInfo struct {
	APIVersion    int      `json:"apiVersion"`
	ServerVersion string   `json:"serverVersion"`
	SchemaVersion int64    `json:"schemaVersion"`
	Features      []string `json:"features"`
}

// asrControl is GET /api/v1/asr/control: one advisory read of runner_control
// plus whether claimable work exists.
type asrControl struct {
	Paused               bool     `json:"paused"`
	RunLimit             *int     `json:"runLimit"`
	Phase                string   `json:"phase"`
	PendingWork          bool     `json:"pendingWork"`
	DesiredRunnerVersion *string  `json:"desiredRunnerVersion"`
	RunnerUpdateState    *string  `json:"runnerUpdateState"`
	RunnerVersion        *string  `json:"runnerVersion"`
	GPUParked            *bool    `json:"gpuParked"`
	HeartbeatAgeSeconds  *float64 `json:"heartbeatAgeSeconds"`
	// DesiredRunnerVersionSource (additive, migration 00021): "operator",
	// "follow", or null. The runner logs it; it decides nothing on it.
	DesiredRunnerVersionSource *string `json:"desiredRunnerVersionSource"`
}

// asrHeartbeatRequest is POST /api/v1/asr/heartbeat. An empty version stamps
// liveness only. Every other field is the runner's optional self-report
// (CONTRACT §1.12), stored best-effort when runner is set: it never decides the
// response (see handleASRHeartbeat).
type asrHeartbeatRequest struct {
	Version   string           `json:"version"`
	Runner    *string          `json:"runner"`
	Host      *string          `json:"host"`
	PID       *int64           `json:"pid"`
	StartedAt *string          `json:"startedAt"`
	GPU       *runnerGPU       `json:"gpu"`
	LastError *runnerLastError `json:"lastError"`
	LogTail   []runnerLogEntry `json:"logTail"`
	// AppliesLexicons: the runner boosts with book lexicons
	// (ASR_BIASING_ENABLED on). The lexicon coverage's redo gate (CONTRACT
	// §2.21 "Coverage"); null or absent from an older runner reads as false.
	AppliesLexicons *bool `json:"appliesLexicons"`
}

// runnerGPU is the self-report's GPU snapshot: whatever the runner's probe
// could read, each field nullable. VRAM is device-wide, in MB.
type runnerGPU struct {
	Name        *string  `json:"name"`
	VRAMUsedMB  *float64 `json:"vramUsedMb"`
	VRAMTotalMB *float64 `json:"vramTotalMb"`
	UtilPercent *float64 `json:"utilPercent"`
}

// runnerLastError is the runner's latest failure: kind is job_failed,
// job_transient or claim_loop; at is the runner's clock (RFC 3339).
type runnerLastError struct {
	Message string  `json:"message"`
	At      *string `json:"at"`
	Kind    *string `json:"kind"`
}

// runnerLogEntry is one of the runner's recent WARNING-and-above log records,
// redacted by the runner before it was sent.
type runnerLogEntry struct {
	At      string `json:"at"`
	Level   string `json:"level"`
	Logger  string `json:"logger"`
	Message string `json:"message"`
}

// asrGPUParkedRequest is PUT /api/v1/asr/gpu-parked; parked is required.
//
// Request pointers are nullable (JSON null = absent) unless tagged
// `openapi:"nonnull"`: a required field whose null is a 400 (see
// roleOpenRequest in openapi_schemas.go).
type asrGPUParkedRequest struct {
	Parked *bool `json:"parked" openapi:"nonnull"`
}

// asrUpdateStateRequest is PUT /api/v1/asr/update-state; state is required.
// Version is the target the transition belongs to (optional, additive): when
// set the write applies only while it is still the desired version; absent or
// null is the legacy unconditional write.
type asrUpdateStateRequest struct {
	State   *string `json:"state" openapi:"nonnull"`
	Error   *string `json:"error"`
	Version *string `json:"version"`
}

// asrRunnerRequest names the calling runner (claim, job heartbeat, release).
type asrRunnerRequest struct {
	Runner string `json:"runner"`
}

// asrRunnerErrorRequest is release-transient and fail: the runner and the
// error to record (truncated to 2000 characters).
type asrRunnerErrorRequest struct {
	Runner string `json:"runner"`
	Error  string `json:"error"`
}

// asrClaimedJob is one claimed job. lexicon is the book's current lexicon
// (CONTRACT §2.21 "ASR terms"), null without one: a runner that boosts uses
// its asrTerms in place of biasTerms and reports its id on complete.
type asrClaimedJob struct {
	ID        string             `json:"id"`
	FilePath  string             `json:"filePath"`
	Checksum  string             `json:"checksum"`
	BiasTerms []string           `json:"biasTerms"`
	Lexicon   *asrClaimedLexicon `json:"lexicon"`
}

// asrClaimedLexicon is the claimed job's book lexicon: its id and the same
// asr_terms GET /api/v1/books/lexicon serves (lexicon.ASRTerms).
type asrClaimedLexicon struct {
	ID       int64    `json:"id"`
	ASRTerms []string `json:"asrTerms"`
}

// asrClaimResponse is POST /api/v1/asr/claim. job is set exactly when reason
// is "claimed"; resumed says that job is the caller's own claim handed back
// (db.ClaimJob).
type asrClaimResponse struct {
	Job     *asrClaimedJob `json:"job"`
	Reason  string         `json:"reason"`
	Resumed bool           `json:"resumed"`
}

// asrCompleteRequest is POST /api/v1/asr/jobs/{id}/complete. file_path and
// checksum come from the job row, not from the client.
type asrCompleteRequest struct {
	Runner           string          `json:"runner"`
	Language         string          `json:"language"`
	DurationSeconds  *float64        `json:"durationSeconds" openapi:"nonnull"`
	SpeakerCount     *int            `json:"speakerCount"`
	Segments         json.RawMessage `json:"segments"`
	RawText          string          `json:"rawText"`
	ModelName        string          `json:"modelName"`
	EmbeddedASIN     *string         `json:"embeddedAsin"`
	ASRModelSHA256   *string         `json:"asrModelSha256"`
	ASRRunnerVersion *string         `json:"asrRunnerVersion"`
	ASRParams        rawJSON         `json:"asrParams"`
	Metrics          *asrRunMetrics  `json:"metrics"`
	// LexiconID is the lexicon the runner boosted with: the claim's
	// lexicon.id when word-boosting ran with its terms, else null or absent.
	// Stored when it is a lexicon of the job's book, any version (else NULL,
	// logged; db.CompleteJob).
	LexiconID *int64 `json:"lexiconId"`
}

// asrRunMetrics is the runner's run_metrics slice (CONTRACT §1.5), every key
// optional. It decodes LENIENTLY: a value of the wrong type does not reject
// the request (which would lose the transcript) — the metrics are dropped and
// the response says metricsWritten:false, exactly as a failed metrics write.
type asrRunMetrics struct {
	AudioBytes           *int64   `json:"audioBytes"`
	AudioChannels        *int64   `json:"audioChannels"`
	AudioSampleRate      *int64   `json:"audioSampleRate"`
	AudioCodec           *string  `json:"audioCodec"`
	AudioFormat          *string  `json:"audioFormat"`
	TranscribeStartedAt  *string  `json:"transcribeStartedAt"`
	TranscribeFinishedAt *string  `json:"transcribeFinishedAt"`
	ASRModel             *string  `json:"asrModel"`
	ComputeType          *string  `json:"computeType"`
	RunnerHost           *string  `json:"runnerHost"`
	Chunked              *bool    `json:"chunked"`
	NWindows             *int64   `json:"nWindows"`
	CharCount            *int64   `json:"charCount"`
	WordCount            *int64   `json:"wordCount"`
	SegmentCount         *int64   `json:"segmentCount"`
	ASRFamily            *string  `json:"asrFamily"`
	ASRRuntime           *string  `json:"asrRuntime"`
	CapsApplied          rawJSON  `json:"capsApplied"`
	CapsRequested        rawJSON  `json:"capsRequested"`
	CapsSkippedReason    rawJSON  `json:"capsSkippedReason"`
	MeanWordConfidence   *float64 `json:"meanWordConfidence"`
	// ASRGuard is the Nemotron drop guard's outcome (CONTRACT §2.22); only a
	// runner with ASR_NEMOTRON_ENABLED sends it.
	ASRGuard rawJSON `json:"asrGuard"`

	// decodeErr is set when the object did not decode; the metrics are then
	// skipped. Unexported: never marshalled, never documented.
	decodeErr error
}

// UnmarshalJSON decodes the metrics, recording rather than returning a type
// error (see asrRunMetrics).
func (m *asrRunMetrics) UnmarshalJSON(b []byte) error {
	type plain asrRunMetrics // no methods: no recursion
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		*m = asrRunMetrics{decodeErr: err}
		return nil
	}
	*m = asrRunMetrics(p)
	return nil
}

func (m *asrRunMetrics) toDB() *db.RunnerMetrics {
	return &db.RunnerMetrics{
		AudioBytes: m.AudioBytes, AudioChannels: m.AudioChannels, AudioSampleRate: m.AudioSampleRate,
		AudioCodec: m.AudioCodec, AudioFormat: m.AudioFormat,
		TranscribeStartedAt: m.TranscribeStartedAt, TranscribeFinishedAt: m.TranscribeFinishedAt,
		ASRModel: m.ASRModel, ComputeType: m.ComputeType, RunnerHost: m.RunnerHost,
		Chunked: m.Chunked, NWindows: m.NWindows, CharCount: m.CharCount, WordCount: m.WordCount,
		SegmentCount: m.SegmentCount, ASRFamily: m.ASRFamily, ASRRuntime: m.ASRRuntime,
		CapsApplied: m.CapsApplied.sqlValue(), CapsRequested: m.CapsRequested.sqlValue(),
		CapsSkippedReason: m.CapsSkippedReason.sqlValue(), MeanWordConfidence: m.MeanWordConfidence,
		ASRGuard: m.ASRGuard.sqlValue(),
	}
}

// rawJSON is a JSON value carried verbatim into a jsonb column. It differs from
// json.RawMessage only in how openapi_schemas.go documents it: any JSON value,
// where a json.RawMessage in this API is an array of objects.
type rawJSON []byte

// UnmarshalJSON keeps the value's bytes as they arrived.
func (r *rawJSON) UnmarshalJSON(b []byte) error {
	*r = append((*r)[:0], b...)
	return nil
}

// sqlValue is the bytes to bind: nil — SQL NULL — for an absent or JSON null
// value, as the runner's _json_or_none binds None.
func (r rawJSON) sqlValue() []byte {
	if len(r) == 0 || bytes.Equal(bytes.TrimSpace(r), []byte("null")) {
		return nil
	}
	return r
}

// asrCompleteResponse is the complete result.
type asrCompleteResponse struct {
	Status         string `json:"status"`
	AlreadyDone    bool   `json:"alreadyDone"`
	MetricsWritten bool   `json:"metricsWritten"`
}

// asrReleaseResponse is the release result; released is false when the job is
// no longer claimed by the caller (nothing changed).
type asrReleaseResponse struct {
	Released bool `json:"released"`
}

// asrReleaseTransientResponse is the transient-release result: the job's new
// status, or null when it is not claimed by the caller.
type asrReleaseTransientResponse struct {
	Status *string `json:"status"`
}

// asrFailResponse is the fail result; failed is false when the job is not
// claimed by the caller.
type asrFailResponse struct {
	Failed bool `json:"failed"`
}

// asrJobStatus is GET /api/v1/asr/jobs/{id}.
type asrJobStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// asrArbiterResumeRequest is POST /api/v1/asr/arbiter/resume. The body may be
// empty; actor is accepted and ignored for now.
type asrArbiterResumeRequest struct {
	Actor *string `json:"actor"`
}

// asrArbiterResumeResponse keeps the keys gpu-arbiter's gate logs; all false.
type asrArbiterResumeResponse struct {
	RowMissing     bool `json:"rowMissing"`
	YieldCleared   bool `json:"yieldCleared"`
	LegacyReleased bool `json:"legacyReleased"`
}

// ─── Plumbing ────────────────────────────────────────────────────────────────

var (
	// errBodyTooLarge is a body past its cap (413).
	errBodyTooLarge = errors.New("request body too large")
	// errBodyTimeout is a body not received within its read deadline (408 —
	// transient to the runner, which retries).
	errBodyTimeout = errors.New("request body not received in time")
	// errTrailingData is content after the body's JSON value (400).
	errTrailingData = errors.New("request body must be a single JSON value")
)

// asrBody is how one route reads its request body: the size cap and the
// deadline for receiving it. Variables, not constants, so a test can shorten
// the deadline.
type asrBody struct {
	limit       int64
	readTimeout time.Duration
}

var (
	// asrSmallBody is every runner route's body but complete's.
	asrSmallBody = asrBody{limit: asrBodyLimit, readTimeout: asrBodyReadTimeout}
	// asrCompleteBody is complete's: the transcript.
	asrCompleteBody = asrBody{limit: asrCompleteBodyLimit, readTimeout: asrCompleteReadTimeout}
)

// decodeASRBody decodes a capped JSON body into v, ignoring unknown fields. An
// empty body decodes as {}. The body must be ONE JSON value followed only by
// whitespace, all of it within the cap: past the cap → errBodyTooLarge (413);
// anything after the value → errTrailingData (400); malformed →
// errInvalidJSON (400; the raw decoder error can echo request bytes).
//
// The connection's read deadline covers the body: the server sets only
// ReadHeaderTimeout, so without it a client trickling a body could hold a
// request (and up to 64 MiB of buffer) open indefinitely. A body not received
// in time → errBodyTimeout (408).
//
// The deadline bounds the body only, never the handler's database work: once
// the whole body is read it is cleared (net/http also clears it when it starts
// watching the idle connection; clearing here does not depend on that), so a
// transaction outlasting it keeps a live request context. On a failure it
// stays set, because net/http drains an unread body before writing the
// response — without the deadline a stalled client would hold that drain (and
// the error response) open indefinitely.
func (s *MCPServer) decodeASRBody(w http.ResponseWriter, r *http.Request, b asrBody, v any) error {
	rc := http.NewResponseController(w)
	s.setASRReadDeadline(rc, time.Now().Add(b.readTimeout))
	if err := decodeSingleJSON(json.NewDecoder(http.MaxBytesReader(w, r.Body, b.limit)), v); err != nil {
		return err
	}
	s.setASRReadDeadline(rc, time.Time{})
	return nil
}

// decodeSingleJSON decodes exactly one JSON value (or an empty body) into v
// and requires the rest of the stream to be whitespace up to EOF.
func decodeSingleJSON(dec *json.Decoder, v any) error {
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) { // empty body
			return nil
		}
		return classifyBodyError(err, errInvalidJSON)
	}
	// Only whitespace may follow, and it counts against the cap.
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errTrailingData
	default:
		return classifyBodyError(err, errTrailingData)
	}
}

// classifyBodyError maps a body read/decode error: past the cap →
// errBodyTooLarge, past the read deadline → errBodyTimeout, else fallback.
func classifyBodyError(err, fallback error) error {
	var (
		tooLarge *http.MaxBytesError
		netErr   net.Error
	)
	switch {
	case errors.As(err, &tooLarge):
		return errBodyTooLarge
	case errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return errBodyTimeout
	default:
		return fallback
	}
}

// setASRReadDeadline sets (zero: clears) the connection's read deadline, as
// audit.go sets its write deadline: a writer without deadline support (a test
// recorder) is not an error.
func (s *MCPServer) setASRReadDeadline(rc *http.ResponseController, t time.Time) {
	if err := rc.SetReadDeadline(t); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.logger.Debug("asr api: set read deadline", "error", err)
	}
}

// writeDecodeError answers a decodeASRBody failure.
func writeDecodeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errBodyTooLarge):
		writeJSONError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, errBodyTimeout):
		writeJSONError(w, http.StatusRequestTimeout, err.Error())
	default:
		writeJSONError(w, http.StatusBadRequest, err.Error())
	}
}

// asrStore returns the runner-API store, or answers 503 when this server's
// database does not provide one (the demo).
func (s *MCPServer) asrStore(w http.ResponseWriter) (asrRunnerStore, bool) {
	st, ok := s.db.(asrRunnerStore)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "runner API not available on this server")
		return nil, false
	}
	return st, true
}

// asrJobID validates the {id} path value as a UUID and returns its canonical
// form, or answers 400.
func asrJobID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "job id must be a UUID")
		return "", false
	}
	return id.String(), true
}

// validRunner checks the runner identity, or answers 400.
func validRunner(w http.ResponseWriter, runner string) bool {
	if n := utf8.RuneCountInString(runner); n == 0 || n > asrRunnerMaxLen {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf(`field "runner" is required (1-%d characters)`, asrRunnerMaxLen))
		return false
	}
	return true
}

// asrInternalError logs a database failure and answers 500.
func (s *MCPServer) asrInternalError(w http.ResponseWriter, op string, err error) {
	s.logger.Error("asr api: "+op+" failed", "error", err)
	writeJSONError(w, http.StatusInternalServerError, "internal error")
}

// asrWriteError answers a write route's database failure: 422 when Postgres
// rejected the request's own data (db.IsDataError — permanent, the runner must
// not retry it; only the SQLSTATE is echoed), else asrInternalError's 500.
func (s *MCPServer) asrWriteError(w http.ResponseWriter, op string, err error) {
	if code, ok := db.IsDataError(err); ok {
		s.logger.Warn("asr api: "+op+" rejected by the database", "sqlstate", code, "error", err)
		writeJSONError(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("request data rejected by the database (SQLSTATE %s)", code))
		return
	}
	s.asrInternalError(w, op, err)
}

// statusRecorder captures the status code a handler writes. Unwrap keeps
// http.ResponseController (write deadlines) working through it.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// countASRRequest counts every request to route in
// earmark_asr_api_requests_total{route,code} (CONTRACT §2.16).
func (s *MCPServer) countASRRequest(route string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		next(rec, r)
		code := rec.code
		if code == 0 {
			code = http.StatusOK
		}
		s.metrics.RecordASRAPIRequest(route, code)
	}
}

func rfc3339OrNil(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return rfc3339Ptr(*t)
}

// ─── Handlers ────────────────────────────────────────────────────────────────

// handleASRInfo serves GET /api/v1/asr/info: API version, build, schema version
// and the supported route groups.
func (s *MCPServer) handleASRInfo(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	v, err := st.SchemaVersion(ctx)
	if err != nil {
		s.asrInternalError(w, "schema version", err)
		return
	}
	writeJSON(w, http.StatusOK, asrInfo{
		APIVersion:    asrAPIVersion,
		ServerVersion: version.Version,
		SchemaVersion: v,
		Features:      append([]string(nil), asrFeatures...),
	})
}

// handleASRControl serves GET /api/v1/asr/control.
func (s *MCPServer) handleASRControl(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	c, err := st.RunnerControl(ctx)
	if err != nil {
		s.asrInternalError(w, "control read", err)
		return
	}
	writeJSON(w, http.StatusOK, asrControl{
		Paused: c.Paused, RunLimit: c.RunLimit, Phase: c.Phase,
		PendingWork:          c.PendingWork,
		DesiredRunnerVersion: c.DesiredRunnerVersion, RunnerUpdateState: c.RunnerUpdateState,
		RunnerVersion: c.RunnerVersion, GPUParked: c.GPUParked,
		HeartbeatAgeSeconds:        c.HeartbeatAgeSeconds,
		DesiredRunnerVersionSource: c.DesiredRunnerVersionSource,
	})
}

// handleASRHeartbeat serves POST /api/v1/asr/heartbeat.
func (s *MCPServer) handleASRHeartbeat(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	// One JSON value under the small cap and read deadline (decodeASRBody);
	// the version and the lenient self-report are then parsed from it.
	var raw json.RawMessage
	if err := s.decodeASRBody(w, r, asrSmallBody, &raw); err != nil {
		writeDecodeError(w, err)
		return
	}
	version, report, err := s.parseHeartbeat(raw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	// The liveness stamp alone decides the response (CONTRACT §1.12).
	if err := st.RunnerHeartbeat(ctx, version); err != nil {
		s.asrWriteError(w, "runner heartbeat", err)
		return
	}
	if report != nil {
		s.storeRunnerReport(r.Context(), *report)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleASRGPUParked serves PUT /api/v1/asr/gpu-parked.
func (s *MCPServer) handleASRGPUParked(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	var body asrGPUParkedRequest
	if err := s.decodeASRBody(w, r, asrSmallBody, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	if body.Parked == nil {
		writeJSONError(w, http.StatusBadRequest, `field "parked" is required`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	if err := st.SetRunnerGPUParked(ctx, *body.Parked); err != nil {
		s.asrWriteError(w, "gpu parked stamp", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleASRUpdateState serves PUT /api/v1/asr/update-state. Only the runner's
// own states are accepted; 'requested' and 'idle' belong to the control API.
// A version makes the write target-scoped: a no-op (still 204) when that
// version is no longer the desired one.
func (s *MCPServer) handleASRUpdateState(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	var body asrUpdateStateRequest
	if err := s.decodeASRBody(w, r, asrSmallBody, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	if body.State == nil || !db.RunnerReportedUpdateStates[*body.State] {
		writeJSONError(w, http.StatusBadRequest, `field "state" must be one of updating, success, failed`)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	applied, err := st.SetRunnerUpdateState(ctx, *body.State, body.Error, body.Version)
	if err != nil {
		s.asrWriteError(w, "update state", err)
		return
	}
	if body.Version != nil && !applied {
		// Target-scoped and the target was replaced meanwhile (CONTRACT §1.4):
		// the stale stamp is dropped; still a 204 — there is nothing to retry.
		s.logger.Info("runner update state ignored: target no longer desired",
			"state", *body.State, "version", *body.Version)
	} else {
		s.logger.Info("runner update state reported", "state", *body.State)
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleASRClaim serves POST /api/v1/asr/claim: the gated claim.
func (s *MCPServer) handleASRClaim(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	var body asrRunnerRequest
	if err := s.decodeASRBody(w, r, asrSmallBody, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	if !validRunner(w, body.Runner) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	res, err := st.ClaimJob(ctx, body.Runner)
	if err != nil {
		s.asrWriteError(w, "claim", err)
		return
	}
	out := asrClaimResponse{Reason: res.Reason, Resumed: res.Resumed}
	if res.Job != nil {
		out.Job = &asrClaimedJob{
			ID: res.Job.ID, FilePath: res.Job.FilePath, Checksum: res.Job.Checksum,
			BiasTerms: res.Job.BiasTerms, Lexicon: s.claimedLexicon(res.Job),
		}
		s.logger.Info("asr job claimed", "job_id", res.Job.ID, "runner", body.Runner,
			"file", res.Job.FilePath, "bias_terms", len(res.Job.BiasTerms),
			"lexicon", out.Job.Lexicon != nil, "resumed", res.Resumed)
	}
	writeJSON(w, http.StatusOK, out)
}

// claimedLexicon is the claim's lexicon block: the stored terms re-sanitised
// and capped as GET /api/v1/books/lexicon serves them. nil when the book has
// none, or its stored terms do not decode (logged; the job falls back to
// biasTerms).
func (s *MCPServer) claimedLexicon(job *db.ClaimedJob) *asrClaimedLexicon {
	if job.Lexicon == nil {
		return nil
	}
	var terms []lexicon.Term
	if err := json.Unmarshal(job.Lexicon.Terms, &terms); err != nil {
		s.logger.Warn("asr claim: stored lexicon terms undecodable; job proceeds without it",
			"job_id", job.ID, "lexicon_id", job.Lexicon.ID, "error", err)
		return nil
	}
	return &asrClaimedLexicon{ID: job.Lexicon.ID, ASRTerms: lexicon.ASRTerms(terms, lexicon.MaxASRTerms)}
}

// handleASRJobStatus serves GET /api/v1/asr/jobs/{id}.
func (s *MCPServer) handleASRJobStatus(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	id, ok := asrJobID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	status, err := st.JobStatus(ctx, id)
	if errors.Is(err, db.ErrJobNotFound) {
		writeJSONError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		s.asrInternalError(w, "job status", err)
		return
	}
	writeJSON(w, http.StatusOK, asrJobStatus{ID: id, Status: status})
}

// handleASRJobHeartbeat serves POST /api/v1/asr/jobs/{id}/heartbeat: 204
// stamped, 409 when the caller no longer holds the claim.
func (s *MCPServer) handleASRJobHeartbeat(w http.ResponseWriter, r *http.Request) {
	st, id, body, ok := s.asrJobRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	stamped, err := st.JobHeartbeat(ctx, id, body.Runner)
	if err != nil {
		s.asrWriteError(w, "job heartbeat", err)
		return
	}
	if !stamped {
		writeJSONError(w, http.StatusConflict, "claim lost")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// asrJobRequest is the shared front half of the job routes that take only
// {"runner"}: store, {id}, body, runner.
func (s *MCPServer) asrJobRequest(w http.ResponseWriter, r *http.Request) (asrRunnerStore, string, asrRunnerRequest, bool) {
	var body asrRunnerRequest
	st, ok := s.asrStore(w)
	if !ok {
		return nil, "", body, false
	}
	id, ok := asrJobID(w, r)
	if !ok {
		return nil, "", body, false
	}
	if err := s.decodeASRBody(w, r, asrSmallBody, &body); err != nil {
		writeDecodeError(w, err)
		return nil, "", body, false
	}
	if !validRunner(w, body.Runner) {
		return nil, "", body, false
	}
	return st, id, body, true
}

// asrJobErrorRequest is asrJobRequest for the routes that also carry "error".
func (s *MCPServer) asrJobErrorRequest(w http.ResponseWriter, r *http.Request) (asrRunnerStore, string, asrRunnerErrorRequest, bool) {
	var body asrRunnerErrorRequest
	st, ok := s.asrStore(w)
	if !ok {
		return nil, "", body, false
	}
	id, ok := asrJobID(w, r)
	if !ok {
		return nil, "", body, false
	}
	if err := s.decodeASRBody(w, r, asrSmallBody, &body); err != nil {
		writeDecodeError(w, err)
		return nil, "", body, false
	}
	if !validRunner(w, body.Runner) {
		return nil, "", body, false
	}
	return st, id, body, true
}

// handleASRComplete serves POST /api/v1/asr/jobs/{id}/complete: transcript +
// done + run_metrics in one transaction (db.CompleteJob). 409 when the claim
// is lost; a replay after the job is done is 200 alreadyDone.
func (s *MCPServer) handleASRComplete(w http.ResponseWriter, r *http.Request) {
	st, ok := s.asrStore(w)
	if !ok {
		return
	}
	id, ok := asrJobID(w, r)
	if !ok {
		return
	}
	var body asrCompleteRequest
	if err := s.decodeASRBody(w, r, asrCompleteBody, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	if !validRunner(w, body.Runner) {
		return
	}
	if msg := validateComplete(&body); msg != "" {
		writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	res := db.TranscriptResult{
		Runner: body.Runner, Language: body.Language, DurationSeconds: *body.DurationSeconds,
		SpeakerCount: body.SpeakerCount, Segments: body.Segments, RawText: body.RawText,
		ModelName: body.ModelName, EmbeddedASIN: body.EmbeddedASIN, ASRModelSHA256: body.ASRModelSHA256,
		ASRRunnerVersion: body.ASRRunnerVersion, ASRParams: body.ASRParams.sqlValue(),
		LexiconID: body.LexiconID,
	}
	if m := body.Metrics; m != nil {
		if m.decodeErr != nil {
			s.logger.Warn("asr complete: metrics did not decode; transcript written without them",
				"job_id", id, "error", m.decodeErr)
		} else {
			res.Metrics = m.toDB()
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), asrCompleteTimeout)
	defer cancel()
	out, err := st.CompleteJob(ctx, id, res)
	if errors.Is(err, db.ErrClaimLost) {
		s.logger.Info("asr complete refused: claim lost", "job_id", id, "runner", body.Runner)
		writeJSONError(w, http.StatusConflict, "claim lost")
		return
	}
	if err != nil {
		s.asrWriteError(w, "complete", err)
		return
	}
	s.logger.Info("asr job completed", "job_id", id, "runner", body.Runner,
		"already_done", out.AlreadyDone, "metrics_written", out.MetricsWritten,
		"segments_bytes", len(body.Segments))
	writeJSON(w, http.StatusOK, asrCompleteResponse{
		Status: "done", AlreadyDone: out.AlreadyDone, MetricsWritten: out.MetricsWritten,
	})
}

// validateComplete checks the complete body's required shape; "" when valid.
func validateComplete(b *asrCompleteRequest) string {
	if b.Language == "" {
		return `field "language" is required`
	}
	if b.ModelName == "" {
		return `field "modelName" is required`
	}
	if b.DurationSeconds == nil {
		return `field "durationSeconds" is required`
	}
	if t := bytes.TrimSpace(b.Segments); len(t) == 0 || t[0] != '[' {
		return `field "segments" must be a JSON array`
	}
	if p := bytes.TrimSpace(b.ASRParams.sqlValue()); len(p) > 0 && p[0] != '{' {
		return `field "asrParams" must be a JSON object or null`
	}
	return ""
}

// handleASRRelease serves POST /api/v1/asr/jobs/{id}/release: back to pending
// with the attempt refunded.
func (s *MCPServer) handleASRRelease(w http.ResponseWriter, r *http.Request) {
	st, id, body, ok := s.asrJobRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	released, err := st.ReleaseJob(ctx, id, body.Runner)
	if err != nil {
		s.asrWriteError(w, "release", err)
		return
	}
	s.logger.Info("asr job released", "job_id", id, "runner", body.Runner, "released", released)
	writeJSON(w, http.StatusOK, asrReleaseResponse{Released: released})
}

// handleASRReleaseTransient serves POST /api/v1/asr/jobs/{id}/release-transient:
// pending with the attempt kept, or failed on the last attempt.
func (s *MCPServer) handleASRReleaseTransient(w http.ResponseWriter, r *http.Request) {
	st, id, body, ok := s.asrJobErrorRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	status, err := st.ReleaseJobTransient(ctx, id, body.Runner, body.Error)
	if err != nil {
		s.asrWriteError(w, "transient release", err)
		return
	}
	s.logger.Info("asr job released after a transient failure", "job_id", id, "runner", body.Runner,
		"status", derefStr(status), "error", truncateRunes(body.Error, maxAPIErrorLen))
	writeJSON(w, http.StatusOK, asrReleaseTransientResponse{Status: status})
}

// handleASRFail serves POST /api/v1/asr/jobs/{id}/fail.
func (s *MCPServer) handleASRFail(w http.ResponseWriter, r *http.Request) {
	st, id, body, ok := s.asrJobErrorRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), asrDBTimeout)
	defer cancel()
	failed, err := st.FailJob(ctx, id, body.Runner, body.Error)
	if err != nil {
		s.asrWriteError(w, "fail", err)
		return
	}
	s.logger.Info("asr job failed", "job_id", id, "runner", body.Runner, "failed", failed,
		"error", truncateRunes(body.Error, maxAPIErrorLen))
	writeJSON(w, http.StatusOK, asrFailResponse{Failed: failed})
}

// handleASRArbiterResume serves POST /api/v1/asr/arbiter/resume as a
// compatibility no-op: no database access, always 200 with every flag false.
// runner_control has no arbiter yield any more (migration 00024), but the
// deployed gpu_gate resume hook still calls this route and treats a non-200 as
// a failure the arbiter retries forever. It is retained so that hook keeps
// exiting 0, and can be removed once homelab-ansible drops the call.
func (s *MCPServer) handleASRArbiterResume(w http.ResponseWriter, r *http.Request) {
	var body asrArbiterResumeRequest
	if err := s.decodeASRBody(w, r, asrSmallBody, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, asrArbiterResumeResponse{})
}

// runnerSourceSHA256Header carries the served runner.py's SHA-256 (lowercase
// hex); the runner refuses a body that does not match it.
const runnerSourceSHA256Header = "X-Runner-Source-SHA256"

// runnerRefRe is the runner's own ref whitelist (_validate_version_ref in
// runner.py): a release tag or a commit SHA, nothing with a "/" or a space.
var runnerRefRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// fullSHARe is a full 40-character git commit SHA.
var fullSHARe = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// servedRunnerRef reports whether this build's embedded runner.py IS runner
// version want, and the ref it serves under. A release build serves its tag,
// with or without the "v" (the image tag is X.Y.Z, the git tag — what the
// follower writes and the runner reports — is vX.Y.Z); any build stamped with
// a full commit SHA also serves that SHA, case-insensitively. A dev build
// (version "dev", commit "unknown") serves nothing. Pure: the build stamps
// come in as arguments.
func servedRunnerRef(want, serverVersion, commit string) (string, bool) {
	if tag, ok := runnerfollow.ReleaseTag(serverVersion); ok {
		if wantTag, ok := runnerfollow.ReleaseTag(want); ok && wantTag == tag {
			return tag, true
		}
	}
	if fullSHARe.MatchString(commit) && strings.EqualFold(want, commit) {
		return strings.ToLower(commit), true
	}
	return "", false
}

// servedRunnerRefs names what this build serves, for the 404's message.
func servedRunnerRefs(serverVersion, commit string) string {
	var refs []string
	if tag, ok := runnerfollow.ReleaseTag(serverVersion); ok {
		refs = append(refs, tag)
	}
	if fullSHARe.MatchString(commit) {
		refs = append(refs, strings.ToLower(commit))
	}
	if len(refs) == 0 {
		return "nothing: not a release build"
	}
	return strings.Join(refs, " or ")
}

// handleASRRunnerSource serves GET /api/v1/asr/runner-source?version=<ref>:
// the runner.py embedded in this build (package runner), for the runner's
// self-update, so the runner host needs no access to GitHub. It answers only
// for the version this build IS (servedRunnerRef): 200 with the file as
// text/x-python and its SHA-256 in X-Runner-Source-SHA256, else 404 — the
// runner then falls back to GitHub raw, which works while the repository is
// public. A missing or malformed version is a 400. No database access.
func (s *MCPServer) handleASRRunnerSource(w http.ResponseWriter, r *http.Request) {
	want := r.URL.Query().Get("version")
	if !runnerRefRe.MatchString(want) {
		writeJSONError(w, http.StatusBadRequest,
			`query parameter "version" is required: a release tag or a commit SHA ([A-Za-z0-9._-], 1-128 characters)`)
		return
	}
	ref, ok := servedRunnerRef(want, version.Version, version.Commit)
	if !ok {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf(
			"runner %s is not served by this server (it serves %s)", want,
			servedRunnerRefs(version.Version, version.Commit)))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/x-python; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(runner.Source)))
	h.Set(runnerSourceSHA256Header, runner.SourceSHA256)
	h.Set("X-Runner-Source-Version", ref)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(runner.Source); err != nil {
		s.logger.Debug("asr api: write runner source", "error", err)
	}
}
