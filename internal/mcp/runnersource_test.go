package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/jedwards1230/earmark/internal/version"
	"github.com/jedwards1230/earmark/runner"
)

const testCommit = "9f1c2d3e4b5a69788796a5b4c3d2e1f001122334"

// stampBuild sets the build stamps the handler matches against for one test.
func stampBuild(t *testing.T, v, commit string) {
	t.Helper()
	oldV, oldC := version.Version, version.Commit
	version.Version, version.Commit = v, commit
	t.Cleanup(func() { version.Version, version.Commit = oldV, oldC })
}

func TestServedRunnerRef(t *testing.T) {
	cases := []struct {
		name, want, serverVersion, commit string
		ref                               string
		ok                                bool
	}{
		{"git tag vs image tag", "v0.63.0", "0.63.0", testCommit, "v0.63.0", true},
		{"git tag vs git tag", "v0.63.0", "v0.63.0", "unknown", "v0.63.0", true},
		{"bare tag vs image tag", "0.63.0", "0.63.0", "unknown", "v0.63.0", true},
		{"older tag", "v0.62.9", "0.63.0", testCommit, "", false},
		{"newer tag", "v0.64.0", "0.63.0", testCommit, "", false},
		{"full commit SHA", testCommit, "0.63.0", testCommit, testCommit, true},
		{"commit SHA, upper case", "9F1C2D3E4B5A69788796A5B4C3D2E1F001122334", "dev", testCommit, testCommit, true},
		{"short SHA", testCommit[:12], "0.63.0", testCommit, "", false},
		{"another SHA", "0000000000000000000000000000000000000000", "0.63.0", testCommit, "", false},
		{"dev build serves nothing", "dev", "dev", "unknown", "", false},
		{"dirty build", "v0.63.0", "0.63.0-dirty", "unknown", "", false},
		{"commit unknown never matches", "unknown", "dev", "unknown", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, ok := servedRunnerRef(tc.want, tc.serverVersion, tc.commit)
			if ref != tc.ref || ok != tc.ok {
				t.Errorf("servedRunnerRef(%q, %q, %q) = %q, %v; want %q, %v",
					tc.want, tc.serverVersion, tc.commit, ref, ok, tc.ref, tc.ok)
			}
		})
	}
}

// TestASRRunnerSource: the embedded runner.py, byte for byte with its
// digest, for exactly this build's version; 404 for any other; 400 without a
// valid version; behind the runner token like every /api/v1/asr route.
func TestASRRunnerSource(t *testing.T) {
	stampBuild(t, "0.63.0", testCommit)
	_, h := asrServer(newFakeASR())
	sum := sha256.Sum256(runner.Source)
	wantSum := hex.EncodeToString(sum[:])

	for _, v := range []string{"v0.63.0", "0.63.0", testCommit} {
		t.Run("serves "+v, func(t *testing.T) {
			w := asrDo(t, h, "GET", "/api/v1/asr/runner-source?version="+v, testRunnerToken, "")
			if w.Code != http.StatusOK {
				t.Fatalf("%d %s, want 200", w.Code, w.Body)
			}
			if !bytes.Equal(w.Body.Bytes(), runner.Source) {
				t.Errorf("body is %d bytes, not the embedded runner.py (%d)", w.Body.Len(), len(runner.Source))
			}
			if got := w.Header().Get(runnerSourceSHA256Header); got != wantSum {
				t.Errorf("%s = %q, want %q", runnerSourceSHA256Header, got, wantSum)
			}
			if got := w.Header().Get("Content-Type"); got != "text/x-python; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}

	t.Run("other version is a 404 naming what is served", func(t *testing.T) {
		w := asrDo(t, h, "GET", "/api/v1/asr/runner-source?version=v0.62.0", testRunnerToken, "")
		if w.Code != http.StatusNotFound {
			t.Fatalf("%d %s, want 404", w.Code, w.Body)
		}
		msg := decodeBody[errorEnvelope](t, w).Error
		if want := "runner v0.62.0 is not served by this server (it serves v0.63.0 or " + testCommit + ")"; msg != want {
			t.Errorf("error %q, want %q", msg, want)
		}
		if w.Header().Get(runnerSourceSHA256Header) != "" {
			t.Error("a 404 carries the source digest")
		}
	})

	for name, q := range map[string]string{
		"missing":   "",
		"empty":     "?version=",
		"slash":     "?version=feat/x",
		"traversal": "?version=..%2F..%2Fetc",
		"space":     "?version=v1%202",
	} {
		t.Run("bad version "+name, func(t *testing.T) {
			w := asrDo(t, h, "GET", "/api/v1/asr/runner-source"+q, testRunnerToken, "")
			if w.Code != http.StatusBadRequest {
				t.Errorf("%d %s, want 400", w.Code, w.Body)
			}
		})
	}

	t.Run("auth required", func(t *testing.T) {
		for name, tok := range map[string]string{"missing": "", "wrong": "nope", "control token": testToken} {
			w := asrDo(t, h, "GET", "/api/v1/asr/runner-source?version=v0.63.0", tok, "")
			if w.Code != http.StatusUnauthorized || w.Body.Len() == 0 || bytes.Contains(w.Body.Bytes(), runner.Source[:64]) {
				t.Errorf("%s: %d, want a 401 without the source", name, w.Code)
			}
		}
	})
}

// A dev build serves no runner source at all.
func TestASRRunnerSourceDevBuild(t *testing.T) {
	stampBuild(t, "dev", "unknown")
	_, h := asrServer(newFakeASR())
	w := asrDo(t, h, "GET", "/api/v1/asr/runner-source?version=dev", testRunnerToken, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("%d %s, want 404", w.Code, w.Body)
	}
	if msg := decodeBody[errorEnvelope](t, w).Error; msg != "runner dev is not served by this server (it serves nothing: not a release build)" {
		t.Errorf("error %q", msg)
	}
}
