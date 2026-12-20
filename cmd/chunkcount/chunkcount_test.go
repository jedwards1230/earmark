package chunkcount

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/worker"
)

func segs(n int) []db.Segment {
	out := make([]db.Segment, n)
	for i := range out {
		text := fmt.Sprintf("segment number %d says a handful of ordinary words here", i)
		var words []db.Word
		for j, w := range strings.Fields(text) {
			words = append(words, db.Word{Word: w, Start: float64(i) + float64(j)/20, End: float64(i) + float64(j+1)/20})
		}
		out[i] = db.Segment{ID: i, Start: float64(i), End: float64(i) + 1, Text: text, Words: words}
	}
	return out
}

func line(t *testing.T, id string, s []db.Segment) string {
	t.Helper()
	b, err := json.Marshal(input{ID: id, Segments: s})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func TestRunMatchesTheWorkerChunker(t *testing.T) {
	tests := []struct {
		name string
		n    int
		size int
	}{
		{"one chunk", 2, 512},
		{"several chunks", 40, 32},
		{"smaller size, more chunks", 40, 16},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := segs(tc.n)
			want, err := worker.PristineChunks(&db.Transcript{ID: "t", Segments: s}, tc.size)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := run(strings.NewReader(line(t, "t", s)), &out, tc.size); err != nil {
				t.Fatal(err)
			}
			var got output
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("output %q: %v", out.String(), err)
			}
			if got.ID != "t" || got.Chunks != len(want) {
				t.Fatalf("got %+v, want id t with %d chunks", got, len(want))
			}
		})
	}
	// The sizes above must actually produce different counts, or the table
	// proves nothing about which size was used.
	a, _ := worker.PristineChunks(&db.Transcript{ID: "t", Segments: segs(40)}, 32)
	b, _ := worker.PristineChunks(&db.Transcript{ID: "t", Segments: segs(40)}, 16)
	if len(a) < 2 || len(a) == len(b) {
		t.Fatalf("fixture too small: %d vs %d chunks", len(a), len(b))
	}
}

func TestRunOneLinePerRecord(t *testing.T) {
	in := line(t, "a", segs(2)) + "\n" + line(t, "b", segs(40))
	var out bytes.Buffer
	if err := run(strings.NewReader(in), &out, 32); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"id":"a"`) || !strings.Contains(lines[1], `"id":"b"`) {
		t.Fatalf("got %q", out.String())
	}
}

func TestRunRejectsBadInput(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"not json", "{\n", "line 1"},
		{"no id", `{"segments":[{"text":"x"}]}` + "\n", "missing id"},
		{"no segments", `{"id":"x","segments":[]}` + "\n", "no segments"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := run(strings.NewReader(tc.in), &bytes.Buffer{}, 512)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestEnvChunkSize(t *testing.T) {
	t.Setenv("CHUNK_SIZE", "")
	if n, err := envChunkSize(); err != nil || n != 512 {
		t.Fatalf("unset: %d %v", n, err)
	}
	t.Setenv("CHUNK_SIZE", "256")
	if n, err := envChunkSize(); err != nil || n != 256 {
		t.Fatalf("256: %d %v", n, err)
	}
	t.Setenv("CHUNK_SIZE", "abc")
	if _, err := envChunkSize(); err == nil {
		t.Fatal("abc: want error")
	}
}
