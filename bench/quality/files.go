package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jedwards1230/earmark/internal/db"
)

// The work directory (--work) holds everything a run reads or writes outside
// the repository: transcripts, chunk text, the private query set, caches and
// reports. It never goes into git.
//
//	source/<set>/tracks.json    the set's tracks (book, clip, file path, transcript id)
//	source/<set>/<clip>.json    one track: transcript + its correction overlay rows
//	queries/<set>.jsonl         a set read from bench_queries (not the repo's pd set)
//	baseline-<set>.json         that set's newest bench_runs baseline, if any
//	built/<set>/<clip>.json     chunks after replay, with their pristine text
//	results/<set>/<raw|final>/<clip>.json   {"clip","text"}: the scorer's input
//	answers/<set>.jsonl         queries resolved to (track, time range) by run.py
//	search/<set>.jsonl          one line per (query, mode): rank of the answer
//	cache/embeddings.bin        document embeddings, by model and text

// Track is one audio file of a bench book.
type Track struct {
	Book         string `json:"book"`
	Clip         string `json:"clip"`
	FilePath     string `json:"file_path"`
	TranscriptID string `json:"transcript_id"`
}

// TrackExport is source/<set>/<clip>.json.
type TrackExport struct {
	Track
	JobID       string             `json:"job_id"`
	ModelName   string             `json:"model_name"`
	Segments    []db.Segment       `json:"segments"`
	RawText     string             `json:"raw_text"`
	Corrections []db.CorrectionRow `json:"corrections"`
}

// BuiltChunk is one search chunk as the embed pass would write it.
type BuiltChunk struct {
	Index      int     `json:"i"`
	Start      float64 `json:"start"`
	End        float64 `json:"end"`
	Text       string  `json:"text"`
	SourceText string  `json:"source_text"`
}

// BuiltTrack is built/<set>/<clip>.json.
type BuiltTrack struct {
	Track
	JobID       string       `json:"job_id"`
	ModelName   string       `json:"model_name"`
	Duration    float64      `json:"duration"`
	Corrections int          `json:"corrections"` // overlay rows offered to replay
	Applied     int          `json:"applied"`
	Stale       int          `json:"stale"`
	Chunks      []BuiltChunk `json:"chunks"`
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Clean(path), b, 0o600)
}

// readJSONL decodes one JSON object per non-blank line.
func readJSONL[T any](path string) ([]T, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(line, &v); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return out, nil
}

// writeJSONL writes one JSON object per line.
func writeJSONL[T any](path string, rows []T) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.Create(filepath.Clean(path))
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, r := range rows {
		if err := enc.Encode(r); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
