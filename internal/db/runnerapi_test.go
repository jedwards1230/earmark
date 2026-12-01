package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestIsDataError: SQLSTATE classes 22 (data exception) and 23 (integrity
// violation) are the runner API's permanent 422s, found through any wrapping;
// everything else — other classes, non-Postgres errors — is not.
func TestIsDataError(t *testing.T) {
	wrap := func(code string) error {
		return fmt.Errorf("complete: insert transcript: %w", &pgconn.PgError{Code: code})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{wrap("22021"), "22021"}, // NUL byte in text
		{wrap("22P05"), "22P05"}, // \u0000 in jsonb
		{wrap("22003"), "22003"}, // numeric out of range
		{wrap("23505"), "23505"}, // unique violation
		{wrap("23503"), "23503"}, // foreign key violation
		{wrap("40001"), ""},      // serialization failure: transient
		{wrap("57014"), ""},      // statement timeout
		{wrap("55P03"), ""},      // lock timeout
		{wrap("08006"), ""},      // connection failure
		{wrap("2"), ""},          // malformed code
		{errors.New("22021"), ""},
		{context.DeadlineExceeded, ""},
		{nil, ""},
	} {
		code, ok := IsDataError(tc.err)
		if ok != (tc.want != "") || code != tc.want {
			t.Errorf("IsDataError(%v) = %q, %v; want %q", tc.err, code, ok, tc.want)
		}
	}
}

// TestArbiterErrorBusy: every way the resume transition runs out of time —
// lock_timeout, statement_timeout, the handler deadline mid-statement or while
// waiting for a pooled connection — is ErrRunnerControlBusy (503, retried);
// anything else is not.
func TestArbiterErrorBusy(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		busy bool
	}{
		"lock timeout":       {&pgconn.PgError{Code: pgLockNotAvailable}, true},
		"statement timeout":  {&pgconn.PgError{Code: pgQueryCanceled}, true},
		"deadline exceeded":  {context.DeadlineExceeded, true},
		"wrapped deadline":   {fmt.Errorf("acquire: %w", context.DeadlineExceeded), true},
		"other sqlstate":     {&pgconn.PgError{Code: "42P01"}, false},
		"client went away":   {context.Canceled, false},
		"plain driver error": {errors.New("conn closed"), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := errors.Is(arbiterError("stage", tc.err), ErrRunnerControlBusy); got != tc.busy {
				t.Errorf("busy = %v, want %v", got, tc.busy)
			}
		})
	}
}

// TestRunnerErrorText: every runner-reported error drops its NUL bytes (text
// columns reject them: SQLSTATE 22021, which would make a fail a 422 that
// leaves the job claimed) before it is truncated to RunnerMaxErrorLen
// characters — so a NUL never costs a character of the budget.
func TestRunnerErrorText(t *testing.T) {
	long := strings.Repeat("é", RunnerMaxErrorLen+10)
	for name, tc := range map[string]struct{ in, want string }{
		"plain":             {"boom", "boom"},
		"empty":             {"", ""},
		"NUL inside":        {"ffmpeg: \x00bad\x00 frame", "ffmpeg: bad frame"},
		"only NULs":         {"\x00\x00", ""},
		"truncated":         {long, long[:RunnerMaxErrorLen*len("é")]},
		"NULs before limit": {strings.Repeat("\x00", 5) + long, long[:RunnerMaxErrorLen*len("é")]},
	} {
		t.Run(name, func(t *testing.T) {
			got := runnerErrorText(tc.in)
			if got != tc.want {
				t.Fatalf("runnerErrorText(%q…) = %q…", firstN(tc.in, 20), firstN(got, 20))
			}
			if strings.ContainsRune(got, 0) || utf8.RuneCountInString(got) > RunnerMaxErrorLen {
				t.Fatalf("result still has a NUL or is over the limit (%d runes)", utf8.RuneCountInString(got))
			}
		})
	}
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// TestDropJSONNUL: a \u0000 escape — which jsonb rejects (22P05) — is dropped
// from every string, keys included, at any depth; numbers keep their exact
// text; a document without one is returned as the very same bytes; an escaped
// backslash before "u0000" is not a NUL and survives the walk.
func TestDropJSONNUL(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"no NUL":           {`[{"text":"a<b","n":1.50}]`, `[{"text":"a<b","n":1.50}]`},
		"value":            {`[{"text":"a\u0000b"}]`, `[{"text":"ab"}]`},
		"nested word":      {`[{"words":[{"word":"x\u0000","start":0.10,"p":1e-7}]}]`, `[{"words":[{"p":1e-7,"start":0.10,"word":"x"}]}]`},
		"key":              {`{"be\u0000am":4}`, `{"beam":4}`},
		"big number":       {`[12345678901234567890123,"\u0000"]`, `[12345678901234567890123,""]`},
		"HTML not escaped": {`["<&>\u0000"]`, `["<&>"]`},
		"escaped slash":    {`["a\\u0000b","\u0000"]`, `["a\\u0000b",""]`},
		"invalid JSON":     {`[\u0000`, `[\u0000`},
	} {
		t.Run(name, func(t *testing.T) {
			got := dropJSONNUL([]byte(tc.in))
			if string(got) != tc.want {
				t.Fatalf("dropJSONNUL(%s) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
	in := []byte(`[{"text":"clean"}]`)
	if got := dropJSONNUL(in); &got[0] != &in[0] {
		t.Error("a document without \\u0000 must be returned as is, not copied")
	}
	if got := dropJSONNUL(nil); got != nil {
		t.Errorf("nil stays nil (SQL NULL), got %q", got)
	}
}

// TestTranscriptWithoutNUL: every text and JSON field of a complete loses its
// NULs; the runner identity does not; the caller's metrics are not modified.
func TestTranscriptWithoutNUL(t *testing.T) {
	s := func(v string) *string { return &v }
	m := &RunnerMetrics{AudioCodec: s("a\x00ac"), RunnerHost: s("desk\x00top"), CapsApplied: []byte(`{"x\u0000":true}`)}
	in := TranscriptResult{
		Runner: "r\x001", Language: "e\x00n", RawText: "hel\x00lo", ModelName: "m\x00",
		Segments: []byte(`[{"text":"a\u0000b"}]`), EmbeddedASIN: s("B0\x00"), ASRModelSHA256: s("ab\x00c"),
		ASRRunnerVersion: s("v1\x00"), ASRParams: []byte(`{"k":"v\u0000"}`), Metrics: m,
	}
	got := in.withoutNUL()
	for name, v := range map[string]string{
		"language": got.Language, "rawText": got.RawText, "modelName": got.ModelName,
		"segments": string(got.Segments), "embeddedAsin": *got.EmbeddedASIN, "sha": *got.ASRModelSHA256,
		"version": *got.ASRRunnerVersion, "asrParams": string(got.ASRParams),
		"audioCodec": *got.Metrics.AudioCodec, "runnerHost": *got.Metrics.RunnerHost,
		"capsApplied": string(got.Metrics.CapsApplied),
	} {
		if strings.ContainsRune(v, 0) || strings.Contains(v, `\u0000`) {
			t.Errorf("%s still carries a NUL: %q", name, v)
		}
	}
	if got.RawText != "hello" || string(got.Segments) != `[{"text":"ab"}]` || *got.Metrics.RunnerHost != "desktop" {
		t.Errorf("unexpected result: %q %s %q", got.RawText, got.Segments, *got.Metrics.RunnerHost)
	}
	if got.Runner != "r\x001" {
		t.Error("the runner identity is a key and must be left as sent")
	}
	if *m.AudioCodec != "a\x00ac" || got.Metrics == m {
		t.Error("the caller's metrics were modified in place")
	}
}
