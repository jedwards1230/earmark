package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
)

const (
	testRunnerToken = "s3cr3t-runner-token"
	testJobID       = "3f1c9a52-6a0e-4a43-9a43-0d2a4f7d9b10"
)

// fakeASRStore is a DBInterface that also implements asrRunnerStore. Each
// method records its arguments and returns the canned value set on the fake.
type fakeASRStore struct {
	*SimpleMockDB

	control    db.RunnerControlState
	claim      db.ClaimResult
	stamped    bool
	complete   db.CompleteResult
	released   bool
	transient  *string
	failed     bool
	status     string
	schemaVer  int64
	staleState bool  // SetRunnerUpdateState reports a target mismatch (not applied)
	err        error // returned by every method when set
	completeIn db.TranscriptResult
	// claimHook, when set, runs inside ClaimJob with the handler's context.
	claimHook func(ctx context.Context)

	calls []string
	args  []any
}

func newFakeASR() *fakeASRStore { return &fakeASRStore{SimpleMockDB: &SimpleMockDB{}} }

func (f *fakeASRStore) rec(name string, args ...any) {
	f.calls = append(f.calls, name)
	f.args = append(f.args, args)
}

func (f *fakeASRStore) RunnerControl(context.Context) (db.RunnerControlState, error) {
	f.rec("RunnerControl")
	return f.control, f.err
}

func (f *fakeASRStore) RunnerHeartbeat(_ context.Context, v string) error {
	f.rec("RunnerHeartbeat", v)
	return f.err
}

func (f *fakeASRStore) SetRunnerGPUParked(_ context.Context, p bool) error {
	f.rec("SetRunnerGPUParked", p)
	return f.err
}

func (f *fakeASRStore) SetRunnerUpdateState(_ context.Context, s string, e, v *string) (bool, error) {
	f.rec("SetRunnerUpdateState", s, e, v)
	return !f.staleState, f.err
}

func (f *fakeASRStore) ClaimJob(ctx context.Context, runner string) (db.ClaimResult, error) {
	f.rec("ClaimJob", runner)
	if f.claimHook != nil {
		f.claimHook(ctx)
	}
	return f.claim, f.err
}

func (f *fakeASRStore) JobHeartbeat(_ context.Context, id, runner string) (bool, error) {
	f.rec("JobHeartbeat", id, runner)
	return f.stamped, f.err
}

func (f *fakeASRStore) CompleteJob(_ context.Context, id string, r db.TranscriptResult) (db.CompleteResult, error) {
	f.rec("CompleteJob", id)
	f.completeIn = r
	return f.complete, f.err
}

func (f *fakeASRStore) ReleaseJob(_ context.Context, id, runner string) (bool, error) {
	f.rec("ReleaseJob", id, runner)
	return f.released, f.err
}

func (f *fakeASRStore) ReleaseJobTransient(_ context.Context, id, runner, e string) (*string, error) {
	f.rec("ReleaseJobTransient", id, runner, e)
	return f.transient, f.err
}

func (f *fakeASRStore) FailJob(_ context.Context, id, runner, e string) (bool, error) {
	f.rec("FailJob", id, runner, e)
	return f.failed, f.err
}

func (f *fakeASRStore) JobStatus(_ context.Context, id string) (string, error) {
	f.rec("JobStatus", id)
	return f.status, f.err
}

func (f *fakeASRStore) SchemaVersion(context.Context) (int64, error) {
	f.rec("SchemaVersion")
	return f.schemaVer, f.err
}

var _ asrRunnerStore = (*fakeASRStore)(nil)

// asrServer builds a server with both tokens configured.
func asrServer(store DBInterface) (*MCPServer, http.Handler) {
	s := NewMCPServer(store, &config.Config{ControlAPIToken: testToken, RunnerAPIToken: testRunnerToken})
	return s, s.buildMux()
}

// asrDo sends one request with the given bearer token ("" = no header).
func asrDo(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func decodeBody[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return v
}

// runnerRoutes is every route in the table that uses the runner token, with
// a concrete path and a body valid for it.
func runnerRoutes(t *testing.T) []apiRoute {
	t.Helper()
	var out []apiRoute
	for _, rt := range apiRoutes {
		if rt.auth == authRunner {
			out = append(out, rt)
		}
	}
	if len(out) != 14 {
		t.Fatalf("want 14 runner routes, got %d", len(out))
	}
	return out
}

// concrete fills a route pattern's {id}, and gives the runner source the
// version query it requires.
func concrete(pattern string) string {
	if pattern == "/api/v1/asr/runner-source" {
		return pattern + "?version=v1.2.3"
	}
	return strings.ReplaceAll(pattern, "{id}", testJobID)
}

// TestASRAuth: every runner route fails closed without RUNNER_API_TOKEN,
// 401s a missing, wrong or CONTROL token, and the runner token opens none of
// the control mutations.
func TestASRAuth(t *testing.T) {
	unset := NewMCPServer(newFakeASR(), &config.Config{ControlAPIToken: testToken}).buildMux()
	_, h := asrServer(newFakeASR())

	for _, rt := range runnerRoutes(t) {
		path := concrete(rt.Pattern)
		t.Run(rt.Method+" "+rt.Pattern, func(t *testing.T) {
			w := asrDo(t, unset, rt.Method, path, testRunnerToken, "{}")
			if w.Code != http.StatusServiceUnavailable ||
				decodeBody[errorEnvelope](t, w).Error != "runner API token not configured" {
				t.Errorf("token unset: %d %s, want 503 runner API token not configured", w.Code, w.Body)
			}
			for name, tok := range map[string]string{"missing": "", "wrong": "nope", "control token": testToken} {
				w := asrDo(t, h, rt.Method, path, tok, "{}")
				if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" {
					t.Errorf("%s: %d (WWW-Authenticate %q), want 401 Bearer", name, w.Code, w.Header().Get("WWW-Authenticate"))
				}
			}
		})
	}

	// The runner token is a 401 on every control mutation.
	for _, rt := range apiRoutes {
		if rt.auth != authControl {
			continue
		}
		w := asrDo(t, h, rt.Method, rt.Pattern, testRunnerToken, `{"paused":true}`)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("runner token on %s %s: %d, want 401", rt.Method, rt.Pattern, w.Code)
		}
	}

	// The right token passes the guard.
	f := newFakeASR()
	f.control.Phase = "idle"
	_, h = asrServer(f)
	if w := asrDo(t, h, "GET", "/api/v1/asr/control", testRunnerToken, ""); w.Code != http.StatusOK {
		t.Errorf("runner token: %d %s, want 200", w.Code, w.Body)
	}
}

// TestASRStoreUnavailable: a database without the runner capability (the
// demo, the plain mocks) answers 503 after authentication, never panics —
// except the arbiter resume and the runner source, which never touch the
// store (a dev build serves no runner version: 404).
func TestASRStoreUnavailable(t *testing.T) {
	_, h := asrServer(&SimpleMockDB{})
	for _, rt := range runnerRoutes(t) {
		want := http.StatusServiceUnavailable
		switch rt.Pattern {
		case "/api/v1/asr/arbiter/resume":
			want = http.StatusOK
		case "/api/v1/asr/runner-source":
			want = http.StatusNotFound
		}
		w := asrDo(t, h, rt.Method, concrete(rt.Pattern), testRunnerToken, `{"runner":"r"}`)
		if w.Code != want {
			t.Errorf("%s %s: %d, want %d", rt.Method, rt.Pattern, w.Code, want)
		}
	}
}

func TestASRValidation(t *testing.T) {
	long := strings.Repeat("x", 201)
	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{"bad uuid status", "GET", "/api/v1/asr/jobs/not-a-uuid", "", 400},
		{"bad uuid heartbeat", "POST", "/api/v1/asr/jobs/123/heartbeat", `{"runner":"r"}`, 400},
		{"bad uuid complete", "POST", "/api/v1/asr/jobs/x/complete", `{"runner":"r"}`, 400},
		{"bad uuid release", "POST", "/api/v1/asr/jobs/x/release", `{"runner":"r"}`, 400},
		{"bad uuid transient", "POST", "/api/v1/asr/jobs/x/release-transient", `{"runner":"r"}`, 400},
		{"bad uuid fail", "POST", "/api/v1/asr/jobs/x/fail", `{"runner":"r"}`, 400},
		{"claim no runner", "POST", "/api/v1/asr/claim", `{}`, 400},
		{"claim empty body", "POST", "/api/v1/asr/claim", ``, 400},
		{"claim runner too long", "POST", "/api/v1/asr/claim", `{"runner":"` + long + `"}`, 400},
		{"claim runner 200 ok", "POST", "/api/v1/asr/claim", `{"runner":"` + long[:200] + `"}`, 200},
		{"claim malformed", "POST", "/api/v1/asr/claim", `{"runner":`, 400},
		{"claim runner wrong type", "POST", "/api/v1/asr/claim", `{"runner":5}`, 400},
		{"claim unknown field ignored", "POST", "/api/v1/asr/claim", `{"runner":"r","future":1}`, 200},
		{"heartbeat no runner", "POST", "/api/v1/asr/jobs/" + testJobID + "/heartbeat", `{}`, 400},
		{"release no runner", "POST", "/api/v1/asr/jobs/" + testJobID + "/release", `{}`, 400},
		{"fail no runner", "POST", "/api/v1/asr/jobs/" + testJobID + "/fail", `{"error":"e"}`, 400},
		{"transient no runner", "POST", "/api/v1/asr/jobs/" + testJobID + "/release-transient", `{"error":"e"}`, 400},
		{"update state requested", "PUT", "/api/v1/asr/update-state", `{"state":"requested"}`, 400},
		{"update state idle", "PUT", "/api/v1/asr/update-state", `{"state":"idle"}`, 400},
		{"update state unknown", "PUT", "/api/v1/asr/update-state", `{"state":"bogus"}`, 400},
		{"update state missing", "PUT", "/api/v1/asr/update-state", `{}`, 400},
		{"update state ok", "PUT", "/api/v1/asr/update-state", `{"state":"failed","error":"boom"}`, 204},
		{"gpu parked missing", "PUT", "/api/v1/asr/gpu-parked", `{}`, 400},
		{"gpu parked ok", "PUT", "/api/v1/asr/gpu-parked", `{"parked":false}`, 204},
		{"heartbeat empty body", "POST", "/api/v1/asr/heartbeat", ``, 204},
		{"arbiter empty body", "POST", "/api/v1/asr/arbiter/resume", ``, 200},
		{"arbiter actor", "POST", "/api/v1/asr/arbiter/resume", `{"actor":"gpu-arbiter"}`, 200},
	}
	complete := "/api/v1/asr/jobs/" + testJobID + "/complete"
	for name, body := range map[string]string{
		"segments object":    `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":{}}`,
		"segments string":    `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":"[]"}`,
		"segments null":      `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":null}`,
		"segments missing":   `{"runner":"r","language":"en","modelName":"m","durationSeconds":1}`,
		"duration missing":   `{"runner":"r","language":"en","modelName":"m","segments":[]}`,
		"asrParams array":    `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"asrParams":[1]}`,
		"asrParams string":   `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"asrParams":"x"}`,
		"complete no runner": `{"language":"en","modelName":"m","durationSeconds":1,"segments":[]}`,
		"language missing":   `{"runner":"r","modelName":"m","durationSeconds":1,"segments":[]}`,
		"language empty":     `{"runner":"r","language":"","modelName":"m","durationSeconds":1,"segments":[]}`,
		"modelName missing":  `{"runner":"r","language":"en","durationSeconds":1,"segments":[]}`,
		"modelName empty":    `{"runner":"r","language":"en","modelName":"","durationSeconds":1,"segments":[]}`,
	} {
		cases = append(cases, struct {
			name, method, path, body string
			want                     int
		}{"complete " + name, "POST", complete, body, 400})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeASR()
			f.claim = db.ClaimResult{Reason: db.ClaimEmpty}
			_, h := asrServer(f)
			w := asrDo(t, h, tc.method, tc.path, testRunnerToken, tc.body)
			if w.Code != tc.want {
				t.Fatalf("%d %s, want %d", w.Code, w.Body, tc.want)
			}
			if tc.want == 400 && len(f.calls) != 0 {
				t.Errorf("a rejected request reached the store: %v", f.calls)
			}
		})
	}
}

// repeatReader yields n bytes of c.
type repeatReader struct {
	c byte
	n int64
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.n {
		p = p[:r.n]
	}
	for i := range p {
		p[i] = r.c
	}
	r.n -= int64(len(p))
	return len(p), nil
}

// bigBody is a JSON object whose rawText holds n filler bytes.
func bigBody(n int64) io.Reader {
	return io.MultiReader(
		strings.NewReader(`{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"rawText":"`),
		&repeatReader{c: 'a', n: n},
		strings.NewReader(`"}`))
}

// TestASRBodyLimits: 64 KiB on the small routes, 64 MiB on complete, 413 past.
func TestASRBodyLimits(t *testing.T) {
	f := newFakeASR()
	_, h := asrServer(f)
	send := func(path string, body io.Reader) int {
		req := httptest.NewRequest("POST", path, body)
		req.Header.Set("Authorization", "Bearer "+testRunnerToken)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	complete := "/api/v1/asr/jobs/" + testJobID + "/complete"

	if c := send("/api/v1/asr/claim", bigBody(asrBodyLimit)); c != http.StatusRequestEntityTooLarge {
		t.Errorf("claim over 64 KiB: %d, want 413", c)
	}
	if c := send("/api/v1/asr/jobs/"+testJobID+"/fail", bigBody(asrBodyLimit)); c != http.StatusRequestEntityTooLarge {
		t.Errorf("fail over 64 KiB: %d, want 413", c)
	}
	// complete takes a body far past the small cap…
	if c := send(complete, bigBody(4<<20)); c != http.StatusOK {
		t.Errorf("complete with a 4 MiB body: %d, want 200", c)
	}
	// …and refuses one past its own, before reaching the store.
	f.calls = nil
	if c := send(complete, bigBody(asrCompleteBodyLimit)); c != http.StatusRequestEntityTooLarge {
		t.Errorf("complete over 64 MiB: %d, want 413", c)
	}
	if len(f.calls) != 0 {
		t.Errorf("an oversized complete reached the store: %v", f.calls)
	}
}

// TestASRBodySingleValue: a body is ONE JSON value followed only by
// whitespace, and the whole body — trailing bytes included — is under the cap.
// A second document or trailing garbage is a 400; a valid body padded past the
// cap is a 413, not executed.
func TestASRBodySingleValue(t *testing.T) {
	complete := "/api/v1/asr/jobs/" + testJobID + "/complete"
	fail := "/api/v1/asr/jobs/" + testJobID + "/fail"
	const okComplete = `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[]}`
	pad := func(body string, n int64) io.Reader {
		return io.MultiReader(strings.NewReader(body), &repeatReader{c: ' ', n: n})
	}
	for _, tc := range []struct {
		name, method, path string
		body               io.Reader
		want               int
	}{
		{"claim trailing whitespace", "POST", "/api/v1/asr/claim", strings.NewReader("{\"runner\":\"r\"}\n\t "), 200},
		{"claim second document", "POST", "/api/v1/asr/claim", strings.NewReader(`{"runner":"r"}{"runner":"r2"}`), 400},
		{"claim second document after newline", "POST", "/api/v1/asr/claim", strings.NewReader("{\"runner\":\"r\"}\n{}"), 400},
		{"claim trailing garbage", "POST", "/api/v1/asr/claim", strings.NewReader(`{"runner":"r"} x`), 400},
		{"claim trailing scalar", "POST", "/api/v1/asr/claim", strings.NewReader(`{"runner":"r"} 1`), 400},
		{"claim padded past the cap", "POST", "/api/v1/asr/claim", pad(`{"runner":"r"}`, asrBodyLimit), 413},
		{"fail padded past the cap", "POST", fail, pad(`{"runner":"r","error":"e"}`, asrBodyLimit), 413},
		{"fail second document", "POST", fail, strings.NewReader(`{"runner":"r","error":"e"}{}`), 400},
		{"arbiter second document", "POST", "/api/v1/asr/arbiter/resume", strings.NewReader(`{}{}`), 400},
		{"heartbeat trailing array", "POST", "/api/v1/asr/heartbeat", strings.NewReader(`{} []`), 400},
		{"complete trailing bracket", "POST", complete, strings.NewReader(okComplete + `]`), 400},
		{"complete trailing whitespace", "POST", complete, pad(okComplete, 1<<20), 200},
		{"complete padded past the cap", "POST", complete, pad(okComplete, asrCompleteBodyLimit), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeASR()
			f.claim = db.ClaimResult{Reason: db.ClaimEmpty}
			_, h := asrServer(f)
			req := httptest.NewRequest(tc.method, tc.path, tc.body)
			req.Header.Set("Authorization", "Bearer "+testRunnerToken)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("%d %s, want %d", w.Code, w.Body, tc.want)
			}
			if tc.want != 200 && len(f.calls) != 0 {
				t.Errorf("a rejected body reached the store: %v", f.calls)
			}
		})
	}
}

// withASRReadTimeouts shortens both body read deadlines for one test.
func withASRReadTimeouts(t *testing.T, d time.Duration) {
	t.Helper()
	small, complete := asrSmallBody, asrCompleteBody
	asrSmallBody.readTimeout, asrCompleteBody.readTimeout = d, d
	t.Cleanup(func() { asrSmallBody, asrCompleteBody = small, complete })
}

// TestASRBodyReadDeadline: over a real connection, a client that stops sending
// its body mid-way is answered 408 (transient: the runner retries) once the
// route's read deadline passes, instead of holding the request open; the
// store is never reached.
func TestASRBodyReadDeadline(t *testing.T) {
	withASRReadTimeouts(t, 200*time.Millisecond)
	for name, path := range map[string]string{
		"claim":    "/api/v1/asr/claim",
		"complete": "/api/v1/asr/jobs/" + testJobID + "/complete",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeASR()
			_, h := asrServer(f)
			srv := httptest.NewServer(h)
			defer srv.Close()

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			// Content-Length promises 1000 bytes; only the first few arrive.
			if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\n"+
				"Content-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"runner\":", path, testRunnerToken); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("no response to a stalled body (after %v): %v", time.Since(start), err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status %d, want 408", resp.StatusCode)
			}
			if len(f.calls) != 0 {
				t.Errorf("a stalled body reached the store: %v", f.calls)
			}
		})
	}
}

// TestASRReadDeadlineClearedAfterBody: the body's read deadline bounds the
// body only. Database work that outlasts it keeps a live request context and
// answers normally — a deadline still armed on the connection would fail
// net/http's background read of the idle connection and cancel the request
// context mid-transaction.
func TestASRReadDeadlineClearedAfterBody(t *testing.T) {
	withASRReadTimeouts(t, 150*time.Millisecond)
	f := newFakeASR()
	f.claim = db.ClaimResult{Reason: db.ClaimEmpty}
	ctxErr := make(chan error, 1)
	f.claimHook = func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(600 * time.Millisecond): // 4× the read deadline
		}
		ctxErr <- ctx.Err()
	}
	_, h := asrServer(f)
	srv := httptest.NewServer(h)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/asr/claim", strings.NewReader(`{"runner":"r"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testRunnerToken)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if err := <-ctxErr; err != nil {
		t.Fatalf("the request context was cancelled during the store call: %v", err)
	}
}

func TestASRControlMapping(t *testing.T) {
	f := newFakeASR()
	limit, age, parked := 3, 12.5, true
	ver, state, src := "v1.2.3", "requested", db.RunnerVersionSourceFollow
	f.control = db.RunnerControlState{
		Paused: true, RunLimit: &limit, Phase: "analyze",
		DesiredRunnerVersion: &ver, DesiredRunnerVersionSource: &src, RunnerUpdateState: &state, RunnerVersion: &ver,
		GPUParked: &parked, HeartbeatAgeSeconds: &age, PendingWork: true,
	}
	_, h := asrServer(f)
	w := asrDo(t, h, "GET", "/api/v1/asr/control", testRunnerToken, "")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"paused": true, "runLimit": 3.0, "phase": "analyze", "pendingWork": true,
		"desiredRunnerVersion": "v1.2.3", "runnerUpdateState": "requested", "runnerVersion": "v1.2.3",
		"gpuParked": true, "heartbeatAgeSeconds": 12.5, "desiredRunnerVersionSource": "follow",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("fields %v, want exactly %v", got, want)
	}

	// Never stamped / never written: nulls, not zero values.
	f.control = db.RunnerControlState{Phase: "idle"}
	w = asrDo(t, h, "GET", "/api/v1/asr/control", testRunnerToken, "")
	got = nil
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	for _, k := range []string{"runLimit", "gpuParked", "heartbeatAgeSeconds", "runnerVersion", "desiredRunnerVersionSource"} {
		if v, ok := got[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
}

func TestASRInfo(t *testing.T) {
	f := newFakeASR()
	f.schemaVer = 19
	_, h := asrServer(f)
	w := asrDo(t, h, "GET", "/api/v1/asr/info", testRunnerToken, "")
	got := decodeBody[asrInfo](t, w)
	if w.Code != 200 || got.APIVersion != 1 || got.SchemaVersion != 19 || got.ServerVersion == "" {
		t.Fatalf("%d %+v", w.Code, got)
	}
	for _, feat := range []string{"control", "claim", "jobs", "heartbeat", "update-state", "gpu-parked", "arbiter-resume", "runner-source"} {
		found := false
		for _, g := range got.Features {
			found = found || g == feat
		}
		if !found {
			t.Errorf("feature %q missing from %v", feat, got.Features)
		}
	}
}

func TestASRClaimMapping(t *testing.T) {
	f := newFakeASR()
	_, h := asrServer(f)

	f.claim = db.ClaimResult{Reason: db.ClaimClaimed, Job: &db.ClaimedJob{
		ID: testJobID, FilePath: "/books/a/b/01.m4b", Checksum: "abc", BiasTerms: []string{"Muad'Dib"},
	}}
	w := asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"gpu-1"}`)
	got := decodeBody[asrClaimResponse](t, w)
	if w.Code != 200 || got.Reason != "claimed" || got.Job == nil || got.Job.ID != testJobID ||
		got.Job.FilePath != "/books/a/b/01.m4b" || len(got.Job.BiasTerms) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if f.args[0].([]any)[0] != "gpu-1" {
		t.Errorf("runner passed = %v", f.args[0])
	}

	for _, reason := range []string{db.ClaimPaused, db.ClaimRunLimit, db.ClaimEmpty} {
		f.claim = db.ClaimResult{Reason: reason}
		w := asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"r"}`)
		if !strings.Contains(w.Body.String(), `"job":null`) || !strings.Contains(w.Body.String(), `"reason":"`+reason+`"`) {
			t.Errorf("%s: %s", reason, w.Body)
		}
	}

	f.claim = db.ClaimResult{Reason: db.ClaimClaimed, Job: &db.ClaimedJob{ID: testJobID}}
	w = asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"r"}`)
	if !strings.Contains(w.Body.String(), `"biasTerms":null`) || !strings.Contains(w.Body.String(), `"resumed":false`) ||
		!strings.Contains(w.Body.String(), `"lexicon":null`) {
		t.Errorf("no bias terms and no lexicon must be null, a new claim resumed:false: %s", w.Body)
	}

	// The book's lexicon: its id and asr_terms (sanitised, aliases after their
	// term, sounds_like never, case-insensitive dedupe — lexicon.ASRTerms).
	f.claim = db.ClaimResult{Reason: db.ClaimClaimed, Job: &db.ClaimedJob{ID: testJobID, Lexicon: &db.ClaimedLexicon{
		ID: 7, Terms: []byte(`[{"term":"Muad'Dib","aliases":["Usul","muad'dib"],"sounds_like":["mad dib"]},{"term":"Chani"}]`),
	}}}
	w = asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"r"}`)
	if got := decodeBody[asrClaimResponse](t, w); got.Job == nil || got.Job.Lexicon == nil || got.Job.Lexicon.ID != 7 ||
		strings.Join(got.Job.Lexicon.ASRTerms, "|") != "Muad'Dib|Usul|Chani" {
		t.Errorf("claim lexicon: %s", w.Body)
	}
	// Stored terms that do not decode: no lexicon, the claim still succeeds.
	f.claim.Job.Lexicon.Terms = []byte(`{"not":"a list"}`)
	w = asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"r"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"lexicon":null`) {
		t.Errorf("undecodable lexicon terms: %d %s", w.Code, w.Body)
	}

	// The caller's own orphaned claim handed back: reason claimed, resumed:true.
	f.claim = db.ClaimResult{Reason: db.ClaimClaimed, Resumed: true, Job: &db.ClaimedJob{ID: testJobID}}
	w = asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"r"}`)
	if got := decodeBody[asrClaimResponse](t, w); w.Code != 200 || got.Reason != "claimed" || !got.Resumed ||
		got.Job == nil || got.Job.ID != testJobID {
		t.Errorf("resumed claim: %d %s", w.Code, w.Body)
	}
}

func TestASRJobRoutesMapping(t *testing.T) {
	f := newFakeASR()
	_, h := asrServer(f)
	base := "/api/v1/asr/jobs/" + strings.ToUpper(testJobID) // canonicalised for the store

	// heartbeat: 204 stamped, 409 lost.
	f.stamped = true
	if w := asrDo(t, h, "POST", base+"/heartbeat", testRunnerToken, `{"runner":"r"}`); w.Code != 204 {
		t.Errorf("heartbeat stamped: %d", w.Code)
	}
	if id := f.args[len(f.args)-1].([]any)[0]; id != testJobID {
		t.Errorf("job id passed = %v, want canonical %s", id, testJobID)
	}
	f.stamped = false
	w := asrDo(t, h, "POST", base+"/heartbeat", testRunnerToken, `{"runner":"r"}`)
	if w.Code != 409 || decodeBody[errorEnvelope](t, w).Error != "claim lost" {
		t.Errorf("heartbeat lost: %d %s", w.Code, w.Body)
	}

	// release.
	f.released = true
	w = asrDo(t, h, "POST", base+"/release", testRunnerToken, `{"runner":"r"}`)
	if w.Code != 200 || !decodeBody[asrReleaseResponse](t, w).Released {
		t.Errorf("release: %d %s", w.Code, w.Body)
	}

	// release-transient: status, or null when not ours.
	pending := "pending"
	f.transient = &pending
	w = asrDo(t, h, "POST", base+"/release-transient", testRunnerToken, `{"runner":"r","error":"io"}`)
	if w.Code != 200 || w.Body.String() != `{"status":"pending"}`+"\n" {
		t.Errorf("transient: %d %s", w.Code, w.Body)
	}
	if a := f.args[len(f.args)-1].([]any); a[2] != "io" {
		t.Errorf("transient error passed = %v", a)
	}
	f.transient = nil
	w = asrDo(t, h, "POST", base+"/release-transient", testRunnerToken, `{"runner":"r","error":"io"}`)
	if w.Body.String() != `{"status":null}`+"\n" {
		t.Errorf("transient not ours: %s", w.Body)
	}

	// fail.
	f.failed = true
	w = asrDo(t, h, "POST", base+"/fail", testRunnerToken, `{"runner":"r","error":"bad file"}`)
	if w.Code != 200 || !decodeBody[asrFailResponse](t, w).Failed {
		t.Errorf("fail: %d %s", w.Code, w.Body)
	}

	// status: 200, 404.
	f.status = "done"
	w = asrDo(t, h, "GET", base, testRunnerToken, "")
	if got := decodeBody[asrJobStatus](t, w); w.Code != 200 || got.Status != "done" || got.ID != testJobID {
		t.Errorf("status: %d %s", w.Code, w.Body)
	}
	f.err = db.ErrJobNotFound
	if w := asrDo(t, h, "GET", base, testRunnerToken, ""); w.Code != 404 {
		t.Errorf("status unknown job: %d", w.Code)
	}

	// A database error is a 500 that echoes nothing.
	f.err = errors.New("pq: secret detail")
	for _, p := range []string{"/heartbeat", "/release", "/fail", "/release-transient"} {
		w := asrDo(t, h, "POST", base+p, testRunnerToken, `{"runner":"r"}`)
		if w.Code != 500 || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s db error: %d %s", p, w.Code, w.Body)
		}
	}
}

func TestASRCompleteMapping(t *testing.T) {
	f := newFakeASR()
	_, h := asrServer(f)
	path := "/api/v1/asr/jobs/" + testJobID + "/complete"
	body := `{"runner":"r","language":"en","durationSeconds":12.5,"speakerCount":null,
		"segments":[{"id":0,"start":0,"end":1,"text":"hi","words":[]}],
		"rawText":"hi","modelName":"m","embeddedAsin":"B0","asrModelSha256":null,
		"asrRunnerVersion":"v1","asrParams":{"beam":4},"filePath":"/ignored","checksum":"ignored",
		"metrics":{"audioBytes":10,"chunked":true,"capsApplied":{"word_timestamps":true},
		           "capsRequested":null,"transcribeStartedAt":"2026-11-30T10:00:00Z"}}`

	f.complete = db.CompleteResult{MetricsWritten: true}
	w := asrDo(t, h, "POST", path, testRunnerToken, body)
	if w.Code != 200 || w.Body.String() != `{"status":"done","alreadyDone":false,"metricsWritten":true}`+"\n" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	in := f.completeIn
	if in.Runner != "r" || in.Language != "en" || in.DurationSeconds != 12.5 || in.SpeakerCount != nil ||
		in.RawText != "hi" || in.ModelName != "m" || *in.EmbeddedASIN != "B0" || in.ASRModelSHA256 != nil {
		t.Errorf("transcript fields: %+v", in)
	}
	if string(in.Segments) != `[{"id":0,"start":0,"end":1,"text":"hi","words":[]}]` {
		t.Errorf("segments not verbatim: %s", in.Segments)
	}
	if string(in.ASRParams) != `{"beam":4}` {
		t.Errorf("asrParams = %s", in.ASRParams)
	}
	if in.LexiconID != nil {
		t.Errorf("an older runner's body (no lexiconId) must pass nil, got %d", *in.LexiconID)
	}
	w = asrDo(t, h, "POST", path, testRunnerToken,
		`{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"lexiconId":7}`)
	if w.Code != 200 || f.completeIn.LexiconID == nil || *f.completeIn.LexiconID != 7 {
		t.Errorf("lexiconId: %d %s %v", w.Code, w.Body, f.completeIn.LexiconID)
	}
	w = asrDo(t, h, "POST", path, testRunnerToken,
		`{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"lexiconId":null}`)
	if w.Code != 200 || f.completeIn.LexiconID != nil {
		t.Errorf("lexiconId null: %d %s %v", w.Code, w.Body, f.completeIn.LexiconID)
	}
	m := in.Metrics
	if m == nil || *m.AudioBytes != 10 || !*m.Chunked || string(m.CapsApplied) != `{"word_timestamps":true}` ||
		m.CapsRequested != nil || *m.TranscribeStartedAt != "2026-11-30T10:00:00Z" {
		t.Errorf("metrics: %+v", m)
	}

	if m.ASRGuard != nil {
		t.Errorf("no asrGuard (a runner without ASR_NEMOTRON_ENABLED) must pass nil, got %s", m.ASRGuard)
	}

	// The drop guard's outcome (CONTRACT §2.22) rides verbatim; null is NULL.
	for _, tc := range []struct{ metrics, want string }{
		{`{"asrGuard":{"outcome":"fallback","version":"drop_guard@v1","reason":"no_lexicon"}}`,
			`{"outcome":"fallback","version":"drop_guard@v1","reason":"no_lexicon"}`},
		{`{"asrGuard":null}`, ""},
	} {
		w = asrDo(t, h, "POST", path, testRunnerToken,
			`{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"metrics":`+tc.metrics+`}`)
		if w.Code != 200 || f.completeIn.Metrics == nil || string(f.completeIn.Metrics.ASRGuard) != tc.want {
			t.Errorf("asrGuard %s: %d %s %+v", tc.metrics, w.Code, w.Body, f.completeIn.Metrics)
		}
	}

	// asrParams null → SQL NULL; metrics that do not decode are dropped, not a 400.
	w = asrDo(t, h, "POST", path, testRunnerToken,
		`{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[],"asrParams":null,"metrics":{"audioBytes":"many"}}`)
	if w.Code != 200 || f.completeIn.ASRParams != nil || f.completeIn.Metrics != nil {
		t.Errorf("lenient metrics: %d %s params=%s metrics=%+v", w.Code, w.Body, f.completeIn.ASRParams, f.completeIn.Metrics)
	}

	// Replay after done; claim lost; database error.
	f.complete = db.CompleteResult{AlreadyDone: true}
	w = asrDo(t, h, "POST", path, testRunnerToken, `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[]}`)
	if !decodeBody[asrCompleteResponse](t, w).AlreadyDone {
		t.Errorf("replay: %s", w.Body)
	}
	f.err = db.ErrClaimLost
	if w := asrDo(t, h, "POST", path, testRunnerToken, `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[]}`); w.Code != 409 {
		t.Errorf("claim lost: %d", w.Code)
	}
	f.err = errors.New("boom")
	if w := asrDo(t, h, "POST", path, testRunnerToken, `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[]}`); w.Code != 500 {
		t.Errorf("db error: %d", w.Code)
	}
}

func TestASRSmallWritesMapping(t *testing.T) {
	f := newFakeASR()
	_, h := asrServer(f)

	asrDo(t, h, "POST", "/api/v1/asr/heartbeat", testRunnerToken, `{"version":"v9"}`)
	asrDo(t, h, "PUT", "/api/v1/asr/gpu-parked", testRunnerToken, `{"parked":true}`)
	asrDo(t, h, "PUT", "/api/v1/asr/update-state", testRunnerToken, `{"state":"success","error":null}`)
	if strings.Join(f.calls, ",") != "RunnerHeartbeat,SetRunnerGPUParked,SetRunnerUpdateState" {
		t.Fatalf("calls %v", f.calls)
	}
	if f.args[0].([]any)[0] != "v9" || f.args[1].([]any)[0] != true {
		t.Errorf("args %v", f.args)
	}
	if a := f.args[2].([]any); a[0] != "success" || a[1].(*string) != nil || a[2].(*string) != nil {
		t.Errorf("update-state args %v", a)
	}
}

// TestASRUpdateStateVersion: the optional version is passed through as the
// target the stamp belongs to (absent or null → nil, the legacy unconditional
// write), and a stamp for a target that is no longer desired is still a 204.
func TestASRUpdateStateVersion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       *string
		stale      bool
	}{
		{"legacy runner, no version", `{"state":"failed","error":"boom"}`, nil, false},
		{"explicit null", `{"state":"failed","error":"boom","version":null}`, nil, false},
		{"target-scoped", `{"state":"updating","error":null,"version":"v1.0.0"}`, sp("v1.0.0"), false},
		{"target replaced meanwhile", `{"state":"failed","error":"boom","version":"v1.0.0"}`, sp("v1.0.0"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeASR()
			f.staleState = tc.stale
			_, h := asrServer(f)
			if w := asrDo(t, h, "PUT", "/api/v1/asr/update-state", testRunnerToken, tc.body); w.Code != http.StatusNoContent {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
			got := f.args[0].([]any)[2].(*string)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("version passed = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestASRArbiterResumeNoOp: the resume route is a compatibility no-op — 200
// with the keys the deployed gpu_gate hook logs, all false, and no store call,
// so even a failing database cannot make the arbiter retry it.
func TestASRArbiterResumeNoOp(t *testing.T) {
	f := newFakeASR()
	f.err = errors.New("database down")
	_, h := asrServer(f)
	for _, body := range []string{``, `{}`, `{"actor":"gpu-arbiter"}`} {
		w := asrDo(t, h, "POST", "/api/v1/asr/arbiter/resume", testRunnerToken, body)
		if w.Code != 200 || w.Body.String() != `{"rowMissing":false,"yieldCleared":false,"legacyReleased":false}`+"\n" {
			t.Errorf("body %q: %d %s", body, w.Code, w.Body)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("store calls %v, want none", f.calls)
	}
	if w := asrDo(t, h, "POST", "/api/v1/asr/arbiter/resume", "", `{}`); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", w.Code)
	}
}

// TestASRRequestMetrics: every runner request, auth failures included, is
// counted by route pattern and code.
func TestASRRequestMetrics(t *testing.T) {
	f := newFakeASR()
	f.claim = db.ClaimResult{Reason: db.ClaimEmpty}
	s, h := asrServer(f)
	asrDo(t, h, "POST", "/api/v1/asr/claim", testRunnerToken, `{"runner":"r"}`)
	asrDo(t, h, "POST", "/api/v1/asr/claim", "", `{"runner":"r"}`)
	asrDo(t, h, "POST", "/api/v1/asr/jobs/"+testJobID+"/heartbeat", testRunnerToken, `{"runner":"r"}`)

	fams, err := s.metrics.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, mf := range fams {
		if mf.GetName() != "earmark_asr_api_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[labels["route"]+" "+labels["code"]] = m.GetCounter().GetValue()
		}
	}
	want := map[string]float64{
		"/api/v1/asr/claim 200":               1,
		"/api/v1/asr/claim 401":               1,
		"/api/v1/asr/jobs/{id}/heartbeat 409": 1,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v (all: %v)", k, got[k], v, got)
		}
	}
}

// TestASRDataErrors: a deterministic data error (SQLSTATE class 22/23) on a
// write route is a 422 — permanent, so the runner does not retry a request
// that can never succeed — naming only the SQLSTATE. Any other database error
// stays a 500 (transient), and the read routes never answer 422.
func TestASRDataErrors(t *testing.T) {
	base := "/api/v1/asr/jobs/" + testJobID
	completeBody := `{"runner":"r","language":"en","modelName":"m","durationSeconds":1,"segments":[]}`
	writes := []struct{ method, path, body string }{
		{"POST", "/api/v1/asr/heartbeat", `{"version":"v1"}`},
		{"PUT", "/api/v1/asr/gpu-parked", `{"parked":true}`},
		{"PUT", "/api/v1/asr/update-state", `{"state":"failed","error":"e"}`},
		{"POST", "/api/v1/asr/claim", `{"runner":"r"}`},
		{"POST", base + "/heartbeat", `{"runner":"r"}`},
		{"POST", base + "/complete", completeBody},
		{"POST", base + "/release", `{"runner":"r"}`},
		{"POST", base + "/release-transient", `{"runner":"r","error":"e"}`},
		{"POST", base + "/fail", `{"runner":"r","error":"e"}`},
	}
	reads := []struct{ method, path, body string }{
		{"GET", "/api/v1/asr/info", ""},
		{"GET", "/api/v1/asr/control", ""},
		{"GET", base, ""},
	}
	pgErr := func(code string) error {
		return fmt.Errorf("complete: insert transcript: %w",
			&pgconn.PgError{Code: code, Message: "secret detail"})
	}
	for _, code := range []string{"22021", "22P05", "22003", "23505", "23502"} {
		for _, rt := range writes {
			t.Run(code+" "+rt.method+" "+rt.path, func(t *testing.T) {
				f := newFakeASR()
				f.err = pgErr(code)
				_, h := asrServer(f)
				w := asrDo(t, h, rt.method, rt.path, testRunnerToken, rt.body)
				if w.Code != http.StatusUnprocessableEntity {
					t.Fatalf("%d %s, want 422", w.Code, w.Body)
				}
				msg := decodeBody[errorEnvelope](t, w).Error
				if !strings.Contains(msg, code) || strings.Contains(msg, "secret") {
					t.Errorf("error body %q: want the SQLSTATE, never the detail", msg)
				}
			})
		}
	}
	for _, code := range []string{"40001", "57014", "08006", "XX000"} {
		for _, rt := range writes {
			t.Run(code+" "+rt.method+" "+rt.path, func(t *testing.T) {
				f := newFakeASR()
				f.err = pgErr(code)
				_, h := asrServer(f)
				if w := asrDo(t, h, rt.method, rt.path, testRunnerToken, rt.body); w.Code != 500 {
					t.Fatalf("%d %s, want 500 (transient)", w.Code, w.Body)
				}
			})
		}
	}
	for _, rt := range reads {
		t.Run("read 22021 "+rt.method+" "+rt.path, func(t *testing.T) {
			f := newFakeASR()
			f.err = pgErr("22021")
			_, h := asrServer(f)
			if w := asrDo(t, h, rt.method, rt.path, testRunnerToken, rt.body); w.Code != 500 {
				t.Fatalf("%d %s, want 500", w.Code, w.Body)
			}
		})
	}
}
