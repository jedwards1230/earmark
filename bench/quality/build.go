package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/worker"
)

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	work := fs.String("work", "", "work directory (required)")
	sets := fs.String("sets", "pd,ic", "sets to build (those exported)")
	chunkSize := fs.Int("chunk-size", 512, "CHUNK_SIZE (production: 512)")
	_ = fs.Parse(args)
	if *work == "" {
		return errors.New("--work is required")
	}
	for _, set := range strings.Split(*sets, ",") {
		var tracks []Track
		err := readJSON(filepath.Join(*work, "source", set, "tracks.json"), &tracks)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "set %s: not exported; skipped\n", set)
			continue
		}
		if err != nil {
			return err
		}
		for _, d := range []string{"built", "results"} {
			if err := os.RemoveAll(filepath.Join(*work, d, set)); err != nil {
				return err
			}
		}
		var nChunks, nRows, nApplied, nStale, nCorrected int
		for _, tr := range tracks {
			var ex TrackExport
			if err := readJSON(filepath.Join(*work, "source", set, tr.Clip+".json"), &ex); err != nil {
				return err
			}
			bt, err := buildTrack(&ex, *chunkSize)
			if err != nil {
				return fmt.Errorf("%s: %w", tr.Clip, err)
			}
			if err := writeJSON(filepath.Join(*work, "built", set, tr.Clip+".json"), bt); err != nil {
				return err
			}
			raw, final := make([]string, len(bt.Chunks)), make([]string, len(bt.Chunks))
			for i, c := range bt.Chunks {
				raw[i], final[i] = c.SourceText, c.Text
				if c.Text != c.SourceText {
					nCorrected++
				}
			}
			for version, texts := range map[string][]string{"raw": raw, "final": final} {
				if err := writeJSON(filepath.Join(*work, "results", set, version, tr.Clip+".json"),
					map[string]string{"clip": tr.Clip, "text": strings.Join(texts, " ")}); err != nil {
					return err
				}
			}
			nChunks += len(bt.Chunks)
			nRows += bt.Corrections
			nApplied += bt.Applied
			nStale += bt.Stale
		}
		if err := writeJSON(filepath.Join(*work, "built", set, "summary.json"), map[string]int{
			"tracks": len(tracks), "chunks": nChunks, "chunks_corrected": nCorrected,
			"corrections": nRows, "applied": nApplied, "stale": nStale,
		}); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "set %s: %d tracks, %d chunks (%d corrected); corrections %d, applied %d, stale %d\n",
			set, len(tracks), nChunks, nCorrected, nRows, nApplied, nStale)
	}
	return nil
}

// buildTrack is the embed pass's text path: the worker's pristine chunks, then
// its replay of the track's correction overlay. Text is what earmark embeds,
// searches and serves; SourceText is the pristine chunk.
func buildTrack(ex *TrackExport, chunkSize int) (*BuiltTrack, error) {
	t := &db.Transcript{ID: ex.TranscriptID, JobID: ex.JobID, FilePath: ex.FilePath,
		Segments: ex.Segments, RawText: ex.RawText, ModelName: ex.ModelName}
	pristine, err := worker.PristineChunks(t, chunkSize)
	if err != nil {
		return nil, err
	}
	out, applied, stale := worker.ReplayCorrections(pristine, ex.Corrections)
	bt := &BuiltTrack{Track: ex.Track, JobID: ex.JobID, ModelName: ex.ModelName,
		Corrections: len(ex.Corrections), Applied: len(applied), Stale: len(stale)}
	if n := len(ex.Segments); n > 0 {
		bt.Duration = ex.Segments[n-1].End
	}
	bt.Chunks = make([]BuiltChunk, len(out))
	for i, c := range out {
		bt.Chunks[i] = BuiltChunk{Index: c.ChunkIndex, Start: c.StartSec, End: c.EndSec,
			Text: c.Text, SourceText: c.SourceText}
	}
	return bt, nil
}
