package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jedwards1230/earmark/internal/db"
)

// fakeReportStore is a fakeASRStore that also keeps runner reports.
type fakeReportStore struct {
	*fakeASRStore

	upserts   []db.RunnerReportWrite
	upsertErr error
	reports   []db.RunnerReport
	readErr   error
	asked     []string
}

func newFakeReports() *fakeReportStore { return &fakeReportStore{fakeASRStore: newFakeASR()} }

func (f *fakeReportStore) UpsertRunnerReport(_ context.Context, r db.RunnerReportWrite) error {
	f.upserts = append(f.upserts, r)
	return f.upsertErr
}

func (f *fakeReportStore) RunnerReports(context.Context, int) ([]db.RunnerReport, error) {
	return f.reports, f.readErr
}

func (f *fakeReportStore) RunnerReport(_ context.Context, runner string) (db.RunnerReport, error) {
	f.asked = append(f.asked, runner)
	if f.readErr != nil {
		return db.RunnerReport{}, f.readErr
	}
	for _, r := range f.reports {
		if runner == "" || r.Runner == runner {
			return r, nil
		}
	}
	return db.RunnerReport{}, db.ErrRunnerReportNotFound
}

var _ runnerReportStore = (*fakeReportStore)(nil)

const fullReport = `{"version":"v1.2.3","runner":"gpu-1","host":"gpu-host","pid":4242,
	"startedAt":"2026-12-01T09:00:00.5+00:00",
	"gpu":{"name":"RTX 5090","vramUsedMb":5120,"vramTotalMb":32607,"utilPercent":87},
	"lastError":{"message":"boom","at":"2026-12-01T09:05:00+00:00","kind":"job_failed"},
	"logTail":[{"at":"2026-12-01T09:04:00+00:00","level":"WARNING","logger":"asr-runner","message":"w1"}],
	"appliesLexicons":true,
	"futureField":{"ignored":true}}`

// TestHeartbeatSelfReportStored: the report is upserted after the liveness
// stamp, with the version, the parsed start time and the re-serialized JSON.
func TestHeartbeatSelfReportStored(t *testing.T) {
	f := newFakeReports()
	_, h := asrServer(f)
	w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, fullReport)
	if w.Code != http.StatusNoContent {
		t.Fatalf("heartbeat = %d %s, want 204", w.Code, w.Body)
	}
	if !slices.Equal(f.calls, []string{"RunnerHeartbeat"}) || f.args[0].([]any)[0] != "v1.2.3" {
		t.Fatalf("liveness calls = %v %v", f.calls, f.args)
	}
	if len(f.upserts) != 1 {
		t.Fatalf("upserts = %d, want 1", len(f.upserts))
	}
	u := f.upserts[0]
	if u.Runner != "gpu-1" || *u.Version != "v1.2.3" || *u.Host != "gpu-host" || *u.PID != 4242 ||
		u.AppliesLexicons == nil || !*u.AppliesLexicons {
		t.Errorf("scalars = %+v", u)
	}
	if u.StartedAt == nil || !u.StartedAt.Equal(time.Date(2026, 12, 1, 9, 0, 0, 5e8, time.UTC)) {
		t.Errorf("startedAt = %v", u.StartedAt)
	}
	if got := string(u.GPU); got != `{"name":"RTX 5090","vramUsedMb":5120,"vramTotalMb":32607,"utilPercent":87}` {
		t.Errorf("gpu = %s", got)
	}
	if got := string(u.LastError); got != `{"message":"boom","at":"2026-12-01T09:05:00+00:00","kind":"job_failed"}` {
		t.Errorf("lastError = %s", got)
	}
	if got := string(u.LogTail); got != `[{"at":"2026-12-01T09:04:00+00:00","level":"WARNING","logger":"asr-runner","message":"w1"}]` {
		t.Errorf("logTail = %s", got)
	}
}

// TestHeartbeatReportNeverDecides: a failed upsert, a malformed report, an
// invalid runner, or no report store at all — the heartbeat is still the
// liveness stamp's 204; a failed liveness stamp stores no report.
func TestHeartbeatReportNeverDecides(t *testing.T) {
	long := strings.Repeat("r", asrRunnerMaxLen+1)
	for _, tc := range []struct {
		name, body string
		upsertErr  error
		wantUpsert bool
	}{
		{"upsert fails", fullReport, errors.New("runner_reports is gone"), true},
		{"pid of the wrong type", `{"version":"v1","runner":"r","pid":"x"}`, nil, false},
		{"gpu of the wrong type", `{"version":"v1","runner":"r","gpu":[1,2]}`, nil, false},
		{"runner too long", `{"version":"v1","runner":"` + long + `"}`, nil, false},
		{"runner with NUL", `{"version":"v1","runner":"r\u0000x"}`, nil, false},
		{"no runner (older runner)", `{"version":"v1","host":"h"}`, nil, false},
		{"empty runner", `{"version":"v1","runner":""}`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeReports()
			f.upsertErr = tc.upsertErr
			_, h := asrServer(f)
			w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, tc.body)
			if w.Code != http.StatusNoContent {
				t.Fatalf("heartbeat = %d %s, want 204", w.Code, w.Body)
			}
			if len(f.calls) != 1 || f.calls[0] != "RunnerHeartbeat" {
				t.Fatalf("liveness calls = %v", f.calls)
			}
			if got := f.args[0].([]any)[0]; got != "v1" && got != "v1.2.3" {
				t.Errorf("liveness version = %v", got)
			}
			if (len(f.upserts) == 1) != tc.wantUpsert {
				t.Errorf("upserts = %d, want upsert %v", len(f.upserts), tc.wantUpsert)
			}
		})
	}

	t.Run("version unreadable is still 400", func(t *testing.T) {
		f := newFakeReports()
		_, h := asrServer(f)
		w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, `{"version":5,"runner":"r"}`)
		if w.Code != http.StatusBadRequest || len(f.calls) != 0 || len(f.upserts) != 0 {
			t.Errorf("= %d, calls %v, upserts %d; want 400 and nothing", w.Code, f.calls, len(f.upserts))
		}
	})

	t.Run("liveness failure stores no report", func(t *testing.T) {
		f := newFakeReports()
		f.err = errors.New("db down")
		_, h := asrServer(f)
		w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, fullReport)
		if w.Code != http.StatusInternalServerError || len(f.upserts) != 0 {
			t.Errorf("= %d, upserts %d; want 500 and no report", w.Code, len(f.upserts))
		}
	})

	t.Run("no report store", func(t *testing.T) {
		f := newFakeASR() // implements the runner API but keeps no reports
		_, h := asrServer(f)
		if w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, fullReport); w.Code != http.StatusNoContent {
			t.Errorf("= %d, want 204", w.Code)
		}
	})
}

// TestHeartbeatReportCaps: the server re-caps whatever the client sent — the
// newest 50 log records, 1000-character messages, NULs removed, a 255
// character host, an unparsable startedAt dropped — and keeps the 64 KiB cap.
func TestHeartbeatReportCaps(t *testing.T) {
	big := strings.Repeat("é", 1500) + "\x00"
	logs := make([]runnerLogEntry, 80)
	for i := range logs {
		logs[i] = runnerLogEntry{At: fmt.Sprint(i), Level: strings.Repeat("W", 100), Logger: "l", Message: "m\x00" + big[:40]}
	}
	host := strings.Repeat("h", 1000)
	body, err := json.Marshal(map[string]any{
		"version": "v1", "runner": "r", "host": host, "startedAt": "yesterday",
		"lastError": map[string]any{"message": big, "kind": strings.Repeat("k", 100)},
		"gpu":       map[string]any{"name": big},
		"logTail":   logs,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeReports()
	_, h := asrServer(f)
	if w := asrDo(t, h, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, string(body)); w.Code != http.StatusNoContent {
		t.Fatalf("heartbeat = %d %s", w.Code, w.Body)
	}
	u := f.upserts[0]
	if utf8.RuneCountInString(*u.Host) != reportMaxHost || u.StartedAt != nil {
		t.Errorf("host %d chars, startedAt %v", utf8.RuneCountInString(*u.Host), u.StartedAt)
	}
	var stored []runnerLogEntry
	if err := json.Unmarshal(u.LogTail, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != reportMaxLogTail || stored[0].At != "30" || stored[49].At != "79" {
		t.Fatalf("log tail kept %d, first %q last %q; want the newest 50", len(stored), stored[0].At, stored[len(stored)-1].At)
	}
	if len(stored[0].Level) != reportMaxShort || strings.ContainsRune(stored[0].Message, 0) {
		t.Errorf("entry not capped: %+v", stored[0])
	}
	var le runnerLastError
	if err := json.Unmarshal(u.LastError, &le); err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(le.Message) != reportMaxMessage || strings.ContainsRune(le.Message, 0) || len(*le.Kind) != reportMaxShort {
		t.Errorf("lastError not capped: %d chars, kind %d", utf8.RuneCountInString(le.Message), len(*le.Kind))
	}
	var g runnerGPU
	if err := json.Unmarshal(u.GPU, &g); err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(*g.Name) != reportMaxName {
		t.Errorf("gpu name %d chars", utf8.RuneCountInString(*g.Name))
	}

	// The request cap is unchanged: past 64 KiB is a 413 before any write.
	f2 := newFakeReports()
	_, h2 := asrServer(f2)
	huge := `{"version":"v1","runner":"r","host":"` + strings.Repeat("h", asrBodyLimit) + `"}`
	if w := asrDo(t, h2, http.MethodPost, "/api/v1/asr/heartbeat", testRunnerToken, huge); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over 64 KiB = %d, want 413", w.Code)
	}
	if len(f2.calls) != 0 || len(f2.upserts) != 0 {
		t.Errorf("an oversized heartbeat reached the store")
	}
}

// oldStatusKeys are the top-level GET /api/v1/status keys before the runner
// self-report; anyctl reads this shape, so none may change.
var oldStatusKeys = []string{
	"pending", "claimed", "done", "failed", "transcripts", "chunks", "embedBacklog",
	"totalJobs", "doneLastHour", "paused", "runLimit", "runnerActive", "runnerId",
	"lastHeartbeat", "runnerUpdate", "avgProcessingSeconds", "totalEmbedTokens", "eta",
	"servers", "endpoints", "roles", "runs", "gateways", "pipeline",
}

func statusKeys(t *testing.T, store DBInterface) map[string]json.RawMessage {
	t.Helper()
	h := buildTestMux(store)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestStatusRunnerReportsAdditive: runnerReports (and the later lexicons
// block, CONTRACT §2.21) are the only new keys; every
// other key is one that existed before, and with or without a report store the
// old keys are the same set.
func TestStatusRunnerReportsAdditive(t *testing.T) {
	plain := statusKeys(t, &SimpleMockDB{})
	if string(plain["runnerReports"]) != "null" {
		t.Errorf("no report store: runnerReports = %s, want null", plain["runnerReports"])
	}
	f := newFakeReports()
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	f.reports = []db.RunnerReport{{
		Runner: "gpu-1", Host: ptr("gpu-host"), StartedAt: &started,
		GPU:          []byte(`{"name":"RTX 5090","vramUsedMb":1,"vramTotalMb":2,"utilPercent":null}`),
		LastError:    []byte(`{"message":"boom","at":null,"kind":"claim_loop"}`),
		LogTailCount: 7, ReportedAt: started.Add(time.Minute), AgeSeconds: 12.5,
	}}
	withStore := statusKeys(t, f)
	for name, m := range map[string]map[string]json.RawMessage{"plain": plain, "with store": withStore} {
		var extra []string
		for k := range m {
			if !slices.Contains(oldStatusKeys, k) {
				extra = append(extra, k)
			}
		}
		slices.Sort(extra)
		if !slices.Equal(extra, []string{"lexicons", "runnerReports"}) {
			t.Errorf("%s: new top-level keys %v, want only lexicons and runnerReports (both additive)", name, extra)
		}
	}
	for k := range plain {
		if _, ok := withStore[k]; !ok {
			t.Errorf("key %q disappeared with a report store", k)
		}
	}
	var reps []map[string]json.RawMessage
	if err := json.Unmarshal(withStore["runnerReports"], &reps); err != nil || len(reps) != 1 {
		t.Fatalf("runnerReports = %s (%v)", withStore["runnerReports"], err)
	}
	r := reps[0]
	if _, ok := r["logTail"]; ok {
		t.Error("the status summary must not carry the log lines")
	}
	for k, want := range map[string]string{
		"runner": `"gpu-1"`, "host": `"gpu-host"`, "version": "null", "pid": "null",
		"startedAt": `"2026-12-01T09:00:00Z"`, "reportedAt": `"2026-12-01T09:01:00Z"`,
		"ageSeconds": "12.5", "logTailCount": "7",
		"gpu":       `{"name":"RTX 5090","vramUsedMb":1,"vramTotalMb":2,"utilPercent":null}`,
		"lastError": `{"message":"boom","at":null,"kind":"claim_loop"}`,
	} {
		if string(r[k]) != want {
			t.Errorf("%s = %s, want %s", k, r[k], want)
		}
	}

	// A failed read is null, never a failed status.
	f.readErr = errors.New("boom")
	if got := statusKeys(t, f)["runnerReports"]; string(got) != "null" {
		t.Errorf("read error: runnerReports = %s, want null", got)
	}
	// None reported: [].
	f.readErr, f.reports = nil, nil
	if got := statusKeys(t, f)["runnerReports"]; string(got) != "[]" {
		t.Errorf("no reports: runnerReports = %s, want []", got)
	}
}

func ptr[T any](v T) *T { return &v }

// TestAPIRunnerReport: GET /api/v1/runner/report — open, newest by default,
// by runner on request, strict parameters, 404/503/500.
func TestAPIRunnerReport(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	f := newFakeReports()
	f.reports = []db.RunnerReport{
		{Runner: "newest", ReportedAt: now, LogTail: []byte(`[{"at":"a","level":"ERROR","logger":"asr-runner","message":"m"}]`), LogTailCount: 1,
			AppliesLexicons: new(true)},
		{Runner: "older", ReportedAt: now.Add(-time.Hour), LogTail: []byte(`[]`)},
	}
	_, h := asrServer(f)
	get := func(target string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil)) // no token: open
		return w
	}

	w := get("/api/v1/runner/report")
	if w.Code != http.StatusOK {
		t.Fatalf("default = %d %s", w.Code, w.Body)
	}
	d := decodeBody[apiRunnerReportDetail](t, w)
	if d.Runner != "newest" || len(d.LogTail) != 1 || d.LogTail[0].Level != "ERROR" || d.LogTailCount != 1 ||
		d.AppliesLexicons == nil || !*d.AppliesLexicons {
		t.Errorf("default report = %+v", d)
	}
	if w = get("/api/v1/runner/report?runner=older"); w.Code != http.StatusOK {
		t.Fatalf("by runner = %d", w.Code)
	}
	if d = decodeBody[apiRunnerReportDetail](t, w); d.Runner != "older" || d.LogTail == nil || len(d.LogTail) != 0 ||
		d.AppliesLexicons != nil {
		t.Errorf("by runner = %+v (logTail must be [] not null)", d)
	}
	if !slices.Equal(f.asked, []string{"", "older"}) {
		t.Errorf("asked = %v", f.asked)
	}

	for target, want := range map[string]int{
		"/api/v1/runner/report?runner=nobody":                      http.StatusNotFound,
		"/api/v1/runner/report?runner=":                            http.StatusBadRequest,
		"/api/v1/runner/report?runner=" + strings.Repeat("x", 201): http.StatusBadRequest,
		"/api/v1/runner/report?runner=a&runner=b":                  http.StatusBadRequest,
		"/api/v1/runner/report?limit=5":                            http.StatusBadRequest,
		"/api/v1/runner/report?runner=%zz":                         http.StatusBadRequest,
	} {
		if w := get(target); w.Code != want {
			t.Errorf("%s = %d, want %d", target, w.Code, want)
		}
	}

	f.readErr = errors.New("db down")
	if w := get("/api/v1/runner/report"); w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "db down") {
		t.Errorf("read error = %d %s, want an opaque 500", w.Code, w.Body)
	}

	_, plain := asrServer(&SimpleMockDB{})
	w = httptest.NewRecorder()
	plain.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/runner/report", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("no report store = %d, want 503", w.Code)
	}
}
