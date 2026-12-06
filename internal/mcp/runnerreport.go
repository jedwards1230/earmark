package mcp

// The ASR runner's self-report (CONTRACT §1.12): carried on the HTTP liveness
// heartbeat (POST /api/v1/asr/heartbeat), stored best-effort in runner_reports,
// and served read-only by GET /api/v1/status (runnerReports[], summaries) and
// GET /api/v1/runner/report (one report, log tail included).
//
// The report never decides the heartbeat's response: it is decoded leniently,
// validated and re-capped here whatever the client sent, and upserted after the
// liveness stamp under its own deadline; any failure is logged and dropped.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jedwards1230/earmark/internal/db"
)

// Server-side caps on what a report may store, in characters (CONTRACT §1.12).
// The runner applies the same or tighter ones; these hold whatever it sent.
const (
	reportMaxShort   = 32   // kind, level
	reportMaxAt      = 64   // every "at"
	reportMaxName    = 200  // version, logger, the GPU name
	reportMaxHost    = 255  // host
	reportMaxMessage = 1000 // every message
	reportMaxLogTail = 50   // log records kept (the newest)

	// reportStoreTimeout bounds the best-effort upsert after the liveness stamp.
	reportStoreTimeout = 5 * time.Second
	// reportReadTimeout bounds the report reads (status, report endpoint).
	reportReadTimeout = 3 * time.Second
	// statusRunnerReports caps the summaries in GET /api/v1/status (the table
	// itself keeps db.RunnerReportsKeep rows).
	statusRunnerReports = db.RunnerReportsKeep
)

// runnerReportStore is the database capability behind the self-report. *db.DB
// implements it; the demo and the test mocks do not, and then the heartbeat
// stores nothing, status reports runnerReports: null and the report endpoint
// answers 503.
type runnerReportStore interface {
	UpsertRunnerReport(ctx context.Context, r db.RunnerReportWrite) error
	RunnerReports(ctx context.Context, limit int) ([]db.RunnerReport, error)
	RunnerReport(ctx context.Context, runner string) (db.RunnerReport, error)
}

var _ runnerReportStore = (*db.DB)(nil)

// apiRunnerReport is one runner's self-report summary in GET /api/v1/status:
// everything but the log lines, which are counted.
type apiRunnerReport struct {
	Runner       string           `json:"runner"`
	Version      *string          `json:"version"`
	Host         *string          `json:"host"`
	PID          *int64           `json:"pid"`
	StartedAt    *string          `json:"startedAt"`
	ReportedAt   string           `json:"reportedAt"`
	AgeSeconds   float64          `json:"ageSeconds"`
	GPU          *runnerGPU       `json:"gpu"`
	LastError    *runnerLastError `json:"lastError"`
	LogTailCount int              `json:"logTailCount"`
	// AppliesLexicons: see asrHeartbeatRequest; null when the runner did not
	// say.
	AppliesLexicons *bool `json:"appliesLexicons"`
}

// apiRunnerReportDetail is GET /api/v1/runner/report: the summary plus the
// log tail (oldest first).
type apiRunnerReportDetail struct {
	Runner       string           `json:"runner"`
	Version      *string          `json:"version"`
	Host         *string          `json:"host"`
	PID          *int64           `json:"pid"`
	StartedAt    *string          `json:"startedAt"`
	ReportedAt   string           `json:"reportedAt"`
	AgeSeconds   float64          `json:"ageSeconds"`
	GPU          *runnerGPU       `json:"gpu"`
	LastError    *runnerLastError `json:"lastError"`
	LogTailCount int              `json:"logTailCount"`
	LogTail      []runnerLogEntry `json:"logTail"`
	// AppliesLexicons: see asrHeartbeatRequest.
	AppliesLexicons *bool `json:"appliesLexicons"`
}

// parseHeartbeat splits a heartbeat body into the version (which decides the
// response) and the optional self-report (which never does). A body the
// version cannot be read from is an error (400, as before the self-report);
// a report that does not decode or validate is logged and dropped.
func (s *MCPServer) parseHeartbeat(raw json.RawMessage) (string, *db.RunnerReportWrite, error) {
	if len(raw) == 0 {
		return "", nil, nil
	}
	var body asrHeartbeatRequest
	if err := json.Unmarshal(raw, &body); err != nil {
		var v struct {
			Version string `json:"version"`
		}
		if verr := json.Unmarshal(raw, &v); verr != nil {
			return "", nil, errInvalidJSON
		}
		s.logger.Warn("asr api: runner self-report skipped: undecodable", "error", err)
		return v.Version, nil, nil
	}
	if body.Runner == nil || *body.Runner == "" {
		return body.Version, nil, nil // an older runner: liveness only
	}
	rep, err := sanitizeRunnerReport(body)
	if err != nil {
		s.logger.Warn("asr api: runner self-report skipped", "error", err)
		return body.Version, nil, nil
	}
	return body.Version, &rep, nil
}

// sanitizeRunnerReport validates the runner identity and re-caps every stored
// field (CONTRACT §1.12): strings NUL-stripped and truncated, the log tail cut
// to its newest reportMaxLogTail records, startedAt kept only when RFC 3339.
// The JSON columns are this function's own serialization, never the client's
// bytes.
func sanitizeRunnerReport(b asrHeartbeatRequest) (db.RunnerReportWrite, error) {
	runner := *b.Runner
	if n := utf8.RuneCountInString(runner); n == 0 || n > asrRunnerMaxLen || strings.ContainsRune(runner, 0) {
		return db.RunnerReportWrite{}, fmt.Errorf("runner identity must be 1-%d characters without NUL", asrRunnerMaxLen)
	}
	out := db.RunnerReportWrite{
		Runner:  runner,
		Version: clipPtr(&b.Version, reportMaxName),
		Host:    clipPtr(b.Host, reportMaxHost),
		PID:     b.PID,
		// appliesLexicons is stored as sent (null when absent).
		AppliesLexicons: b.AppliesLexicons,
	}
	if b.StartedAt != nil {
		if t, err := time.Parse(time.RFC3339Nano, *b.StartedAt); err == nil {
			out.StartedAt = &t
		}
	}
	var err error
	if b.GPU != nil {
		g := *b.GPU
		g.Name = clipPtr(g.Name, reportMaxName)
		if out.GPU, err = json.Marshal(g); err != nil {
			return db.RunnerReportWrite{}, fmt.Errorf("encode gpu: %w", err)
		}
	}
	if b.LastError != nil {
		e := runnerLastError{
			Message: clip(b.LastError.Message, reportMaxMessage),
			At:      clipPtr(b.LastError.At, reportMaxAt),
			Kind:    clipPtr(b.LastError.Kind, reportMaxShort),
		}
		if out.LastError, err = json.Marshal(e); err != nil {
			return db.RunnerReportWrite{}, fmt.Errorf("encode last error: %w", err)
		}
	}
	tail := b.LogTail
	if len(tail) > reportMaxLogTail {
		tail = tail[len(tail)-reportMaxLogTail:]
	}
	logs := make([]runnerLogEntry, 0, len(tail))
	for _, e := range tail {
		logs = append(logs, runnerLogEntry{
			At:      clip(e.At, reportMaxAt),
			Level:   clip(e.Level, reportMaxShort),
			Logger:  clip(e.Logger, reportMaxName),
			Message: clip(e.Message, reportMaxMessage),
		})
	}
	if out.LogTail, err = json.Marshal(logs); err != nil {
		return db.RunnerReportWrite{}, fmt.Errorf("encode log tail: %w", err)
	}
	return out, nil
}

// clip removes NUL characters (Postgres text and jsonb reject them) and
// truncates s to max characters.
func clip(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\x00", "")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes])
}

// clipPtr is clip for an optional string: nil or "" stays absent (nil).
func clipPtr(s *string, maxRunes int) *string {
	if s == nil {
		return nil
	}
	c := clip(*s, maxRunes)
	if c == "" {
		return nil
	}
	return &c
}

// storeRunnerReport upserts a report best-effort, under its own deadline. A
// server without a report store (the demo) skips it; a failure is logged.
func (s *MCPServer) storeRunnerReport(ctx context.Context, rep db.RunnerReportWrite) {
	st, ok := s.db.(runnerReportStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reportStoreTimeout)
	defer cancel()
	if err := st.UpsertRunnerReport(ctx, rep); err != nil {
		s.logger.Warn("asr api: runner self-report not stored (heartbeat unaffected)",
			"runner", rep.Runner, "error", err)
	}
}

// statusRunnerReports is GET /api/v1/status's runnerReports: the summaries,
// newest first ([] when none), or nil — JSON null — when this server keeps no
// reports or the read failed (logged; it never fails the status response).
func (s *MCPServer) statusRunnerReports(ctx context.Context) []apiRunnerReport {
	st, ok := s.db.(runnerReportStore)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	reps, err := st.RunnerReports(ctx, statusRunnerReports)
	if err != nil {
		s.logger.Warn("api status: runner reports error; runnerReports null", "error", err)
		return nil
	}
	out := make([]apiRunnerReport, 0, len(reps))
	for _, r := range reps {
		out = append(out, apiRunnerReport{
			Runner: r.Runner, Version: r.Version, Host: r.Host, PID: r.PID,
			StartedAt:       rfc3339OrNil(r.StartedAt),
			ReportedAt:      r.ReportedAt.UTC().Format(time.RFC3339),
			AgeSeconds:      r.AgeSeconds,
			GPU:             decodeReportJSON[runnerGPU](r.GPU),
			LastError:       decodeReportJSON[runnerLastError](r.LastError),
			LogTailCount:    r.LogTailCount,
			AppliesLexicons: r.AppliesLexicons,
		})
	}
	return out
}

// decodeReportJSON decodes a stored JSON object, or nil for NULL or a value
// that does not decode (the server wrote it, so the latter is not expected).
func decodeReportJSON[T any](b []byte) *T {
	if len(b) == 0 {
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return nil
	}
	return &v
}

// handleAPIRunnerReport serves GET /api/v1/runner/report[?runner=<id>]: one
// runner's latest full self-report, by default the most recently reported
// runner's. Unauthenticated like the other reads: the runner redacts and caps
// what it sends (CONTRACT §1.12).
func (s *MCPServer) handleAPIRunnerReport(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "malformed query string")
		return
	}
	runner := ""
	for k, vs := range q {
		if k != "runner" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown parameter %q", k))
			return
		}
		if len(vs) != 1 {
			writeJSONError(w, http.StatusBadRequest, `parameter "runner" given more than once`)
			return
		}
		runner = vs[0]
		if n := utf8.RuneCountInString(runner); n == 0 || n > asrRunnerMaxLen {
			writeJSONError(w, http.StatusBadRequest,
				fmt.Sprintf(`parameter "runner" must be 1-%d characters`, asrRunnerMaxLen))
			return
		}
	}
	st, ok := s.db.(runnerReportStore)
	if !ok {
		writeJSONError(w, http.StatusServiceUnavailable, "runner reports not available on this server")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), reportReadTimeout)
	defer cancel()
	rep, err := st.RunnerReport(ctx, runner)
	if errors.Is(err, db.ErrRunnerReportNotFound) {
		writeJSONError(w, http.StatusNotFound, "no runner report")
		return
	}
	if err != nil {
		s.logger.Error("api runner report error", "error", err)
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	logs := []runnerLogEntry{}
	if len(rep.LogTail) > 0 {
		if err := json.Unmarshal(rep.LogTail, &logs); err != nil {
			s.logger.Warn("api runner report: stored log tail undecodable", "runner", rep.Runner, "error", err)
			logs = []runnerLogEntry{}
		}
	}
	writeJSON(w, http.StatusOK, apiRunnerReportDetail{
		Runner: rep.Runner, Version: rep.Version, Host: rep.Host, PID: rep.PID,
		StartedAt:       rfc3339OrNil(rep.StartedAt),
		ReportedAt:      rep.ReportedAt.UTC().Format(time.RFC3339),
		AgeSeconds:      rep.AgeSeconds,
		GPU:             decodeReportJSON[runnerGPU](rep.GPU),
		LastError:       decodeReportJSON[runnerLastError](rep.LastError),
		LogTailCount:    rep.LogTailCount,
		LogTail:         logs,
		AppliesLexicons: rep.AppliesLexicons,
	})
}
