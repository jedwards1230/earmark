package mcp

// Postgres proof of the runner self-report end to end (CONTRACT §1.12): the
// heartbeat stamps liveness and stores the report, the status and report
// endpoints read it back, the server's caps hold in the database, and a
// report that cannot be stored never fails the heartbeat. Skipped unless
// EARMARK_TEST_DATABASE_URL.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegrationRunnerSelfReport(t *testing.T) {
	d, conn := modelsIntegrationDB(t)
	_, h := asrServer(d)
	ctx := context.Background()

	logs := make([]map[string]string, 60)
	for i := range logs {
		logs[i] = map[string]string{"at": "t", "level": "WARNING", "logger": "asr-runner",
			"message": strings.Repeat("x", 900) + "\u0000" + strings.Repeat("y", 300)}
	}
	body, err := json.Marshal(map[string]any{
		"version": "v9.9.9", "runner": "desktop-2", "host": "gpu-host", "pid": 77,
		"startedAt": "2026-12-01T09:00:00Z",
		"gpu":       map[string]any{"name": "RTX 5090", "vramUsedMb": 100, "vramTotalMb": 32607, "utilPercent": nil},
		"lastError": map[string]any{"message": "claim failed", "at": "2026-12-01T09:01:00Z", "kind": "claim_loop"},
		"logTail":   logs[:40], // 40 × ~1.2 KB: under the 64 KiB request cap
	})
	require.NoError(t, err)
	w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, string(body))
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	var version string
	require.NoError(t, conn.QueryRow(ctx,
		`SELECT runner_version FROM runner_control WHERE id = 1 AND runner_heartbeat_at > now() - interval '1 minute'`).Scan(&version))
	assert.Equal(t, "v9.9.9", version)

	var n, maxLen int
	var hasNUL bool
	require.NoError(t, conn.QueryRow(ctx, `
		SELECT jsonb_array_length(log_tail),
		       (SELECT max(char_length(e->>'message')) FROM jsonb_array_elements(log_tail) e),
		       strpos(log_tail::text, '\u0000') > 0
		  FROM runner_reports WHERE runner = 'desktop-2'`).Scan(&n, &maxLen, &hasNUL))
	assert.Equal(t, 40, n)
	assert.Equal(t, reportMaxMessage, maxLen, "every message capped at 1000 characters")
	assert.False(t, hasNUL)

	// Status: the summary, additive.
	sw := httptest.NewRecorder()
	h.ServeHTTP(sw, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	require.Equal(t, http.StatusOK, sw.Code)
	var st struct {
		RunnerReports []apiRunnerReport `json:"runnerReports"`
	}
	require.NoError(t, json.Unmarshal(sw.Body.Bytes(), &st))
	require.Len(t, st.RunnerReports, 1)
	s0 := st.RunnerReports[0]
	assert.Equal(t, "desktop-2", s0.Runner)
	assert.Equal(t, 40, s0.LogTailCount)
	require.NotNil(t, s0.GPU)
	assert.Equal(t, "RTX 5090", *s0.GPU.Name)
	assert.Nil(t, s0.GPU.UtilPercent)
	require.NotNil(t, s0.LastError)
	assert.Equal(t, "claim_loop", *s0.LastError.Kind)
	assert.Equal(t, "2026-12-01T09:00:00Z", *s0.StartedAt)

	// The full report.
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/api/v1/runner/report?runner=desktop-2", nil))
	require.Equal(t, http.StatusOK, rw.Code, rw.Body.String())
	full := decodeBody[apiRunnerReportDetail](t, rw)
	require.Len(t, full.LogTail, 40)
	assert.Equal(t, reportMaxMessage, utf8.RuneCountInString(full.LogTail[0].Message))
	assert.Equal(t, int64(77), *full.PID)

	// An older runner (no "runner"): liveness only, no new row.
	w = asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, `{"version":"v1"}`)
	require.Equal(t, http.StatusNoContent, w.Code)
	assert.Equal(t, 1, countASR(t, conn, `SELECT count(*) FROM runner_reports`))

	// The report cannot be stored (table gone): the heartbeat still stamps
	// liveness and answers 204.
	_, err = conn.Exec(ctx, `DROP TABLE runner_reports`)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `UPDATE runner_control SET runner_heartbeat_at = now() - interval '1 day', runner_version = 'old'`)
	require.NoError(t, err)
	w = asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, string(body))
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	assert.Equal(t, 1, countASR(t, conn,
		`SELECT count(*) FROM runner_control WHERE runner_version = 'v9.9.9' AND runner_heartbeat_at > now() - interval '1 minute'`))
	// …and the reads degrade: status null, the endpoint an opaque 500.
	sw = httptest.NewRecorder()
	h.ServeHTTP(sw, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	require.Equal(t, http.StatusOK, sw.Code)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(sw.Body.Bytes(), &raw))
	assert.Equal(t, "null", string(raw["runnerReports"]))
}
