// Package chunkcount implements `earmark chunk-count`: how many chunks the
// embed worker would build from a set of segments, without touching the
// database.
//
// runner/resegment.py needs it before rewriting a transcript's segments. A
// re-embed into FEWER chunks retires the proposed findings addressed to the
// dropped tail (InsertChunks' prune, CONTRACT §2.17), so the backfill holds
// such rows, and it can only know the new count from the real chunker
// (cl100k tokenizer), which lives here.
package chunkcount

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/worker"
	"github.com/spf13/cobra"
)

// maxLine bounds one JSON line: a whole book's segments with word timings.
const maxLine = 256 << 20

var chunkSize int

// ChunkCountCmd is the cobra command registered in main.
var ChunkCountCmd = &cobra.Command{
	Use:   "chunk-count",
	Short: "Count the chunks the embed worker would build from segments (stdin JSONL)",
	Long: `Read JSON lines {"id": ..., "segments": [...]} on stdin and write
{"id": ..., "chunks": N} for each: the number of chunks the embed worker builds
from those segments (the same pristine chunker and tokenizer). It reads and
writes nothing else; no database connection.

--chunk-size defaults to CHUNK_SIZE, else 512, like the worker. Run it with the
deployment's value, or the counts are for a different chunking.

Example (the resegment backfill's input and output):
  earmark chunk-count < /tmp/reseg-new.jsonl > /tmp/reseg-counts.jsonl`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		size := chunkSize
		if !cmd.Flags().Changed("chunk-size") {
			var err error
			if size, err = envChunkSize(); err != nil {
				return err
			}
		}
		return run(cmd.InOrStdin(), cmd.OutOrStdout(), size)
	},
}

func init() {
	ChunkCountCmd.Flags().IntVar(&chunkSize, "chunk-size", 512, "tokens per chunk (default: CHUNK_SIZE, else 512)")
}

func envChunkSize() (int, error) {
	cs := os.Getenv("CHUNK_SIZE")
	if cs == "" {
		return 512, nil
	}
	n, err := strconv.Atoi(cs)
	if err != nil {
		return 0, fmt.Errorf("CHUNK_SIZE %q: %w", cs, err)
	}
	return n, nil
}

type input struct {
	ID       string       `json:"id"`
	Segments []db.Segment `json:"segments"`
}

type output struct {
	ID     string `json:"id"`
	Chunks int    `json:"chunks"`
}

func run(in io.Reader, out io.Writer, size int) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 1<<20), maxLine)
	enc := json.NewEncoder(out)
	line := 0
	for sc.Scan() {
		line++
		if len(sc.Bytes()) == 0 {
			continue
		}
		var rec input
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			return fmt.Errorf("line %d: %w", line, err)
		}
		if rec.ID == "" {
			return fmt.Errorf("line %d: missing id", line)
		}
		if len(rec.Segments) == 0 {
			return fmt.Errorf("line %d (%s): no segments", line, rec.ID)
		}
		chunks, err := worker.PristineChunks(&db.Transcript{ID: rec.ID, Segments: rec.Segments}, size)
		if err != nil {
			return fmt.Errorf("line %d (%s): %w", line, rec.ID, err)
		}
		if err := enc.Encode(output{ID: rec.ID, Chunks: len(chunks)}); err != nil {
			return fmt.Errorf("writing %s: %w", rec.ID, err)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading line %d: %w", line+1, err)
	}
	return nil
}
