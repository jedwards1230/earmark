package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/openai"
)

// Answer is one line of answers/<set>.jsonl (written by run.py): a query and
// where its passage is in the set's transcripts.
type Answer struct {
	QueryLine
	Answer struct {
		Clip     string     `json:"clip"`
		FilePath string     `json:"file_path"`
		Range    [2]float64 `json:"range"`
	} `json:"answer"`
}

// SearchResult is one line of search/<set>.jsonl. Rank is the 1-based rank of
// the first result in the answer's track whose time range overlaps the answer
// range; 0 = none in the results. No result text is written.
type SearchResult struct {
	ID   string `json:"id"`
	Mode string `json:"mode"` // semantic | semantic_book | text | text_book
	Rank int    `json:"rank"`
	N    int    `json:"n"`
}

// Search modes: the MCP tools' four shapes (semantic_search_audiobooks and
// text_search_audiobooks, each with and without `book`).
const (
	modeSemantic     = "semantic"
	modeSemanticBook = "semantic_book"
	modeText         = "text"
	modeTextBook     = "text_book"
)

func cmdSearch(args []string) error {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	work := fs.String("work", "", "work directory (required)")
	set := fs.String("set", "pd", "the set to index and search")
	limit := fs.Int("limit", 10, "results per search (MCP default 10)")
	threshold := fs.Float64("threshold", 0.3, "semantic threshold (MCP default 0.3)")
	embURL := fs.String("embeddings-url", os.Getenv("EMBEDDINGS_BASE_URL"),
		"OpenAI-compatible embeddings base URL (default $EMBEDDINGS_BASE_URL; required)")
	embModel := fs.String("embeddings-model", envOr("EMBEDDINGS_MODEL", "nomic-embed-text"), "embeddings model")
	workers := fs.Int("workers", 2, "embedding requests in flight (1..4)")
	_ = fs.Parse(args)
	if *work == "" {
		return errors.New("--work is required")
	}
	if *embURL == "" {
		return errors.New("no embeddings endpoint: set EMBEDDINGS_BASE_URL or --embeddings-url")
	}
	if *workers < 1 || *workers > 4 {
		return errors.New("--workers must be 1..4")
	}
	if err := db.ValidateBenchSet(*set); err != nil {
		return err
	}
	admin := os.Getenv("EARMARK_BENCH_PG_URL")
	if admin == "" {
		return errors.New("EARMARK_BENCH_PG_URL is unset (a scratch Postgres with pgvector; see bench/quality/README.md)")
	}
	key := os.Getenv("LITELLM_API_KEY")
	if key == "" {
		return errors.New("LITELLM_API_KEY is unset (the embeddings endpoint's key)")
	}

	var tracks []Track
	if err := readJSON(filepath.Join(*work, "source", *set, "tracks.json"), &tracks); err != nil {
		return err
	}
	answers, err := readJSONL[Answer](filepath.Join(*work, "answers", *set+".jsonl"))
	if err != nil {
		return err
	}

	ctx := context.Background()
	dbURL, err := freshDatabase(ctx, admin, "earmark_quality_"+*set)
	if err != nil {
		return err
	}
	cfg := &config.Config{
		DatabaseURL: dbURL,
		ChunkSize:   512,
		AIEndpoints: []config.AIEndpoint{{ID: "bench-embed", Type: config.AIEndpointTypeEmbeddings,
			Backend: "openai-compat", BaseURL: *embURL, Model: *embModel, APIKey: key}},
		AIRoles: &config.AIRoles{Embeddings: "bench-embed"},
	}
	// New runs every migration: the scratch database gets this build's schema
	// (the search_fold function and its index included), as production would.
	d, err := db.New(cfg)
	if err != nil {
		return fmt.Errorf("open the scratch database: %w", err)
	}
	defer d.Close()

	cache, err := openCache(filepath.Join(*work, "cache", "embeddings.bin"))
	if err != nil {
		return err
	}
	t0 := time.Now()
	n, err := indexTracks(ctx, d, dbURL, openai.NewEmbeddings(cfg), cache, *embModel, *work, *set, tracks, *workers)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "set %s: indexed %d chunks of %d tracks (%s)\n", *set, n, len(tracks), time.Since(t0).Round(time.Second))

	results := make([]SearchResult, 0, 4*len(answers))
	for _, a := range answers {
		rs, err := searchOne(ctx, d, a, *limit, *threshold)
		if err != nil {
			return fmt.Errorf("%s: %w", a.ID, err)
		}
		results = append(results, rs...)
	}
	if err := writeJSONL(filepath.Join(*work, "search", *set+".jsonl"), results); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "set %s: %d queries searched\n", *set, len(answers))
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// freshDatabase drops and re-creates the named database on the admin server and
// returns its URL.
func freshDatabase(ctx context.Context, admin, name string) (string, error) {
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		return "", fmt.Errorf("connect EARMARK_BENCH_PG_URL: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	ident := pgx.Identifier{name}.Sanitize()
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil { // #nosec G202 -- a quoted identifier built from a validated set name, not input text
		return "", fmt.Errorf("drop %s: %w", name, err)
	}
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+ident); err != nil { // #nosec G202 -- as above
		return "", fmt.Errorf("create %s: %w", name, err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		return "", fmt.Errorf("parse EARMARK_BENCH_PG_URL: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

// The parents a chunk row needs (transcript_chunks → transcripts →
// transcription_jobs). Search reads neither table's text, so the transcript is
// stored without its segments and raw text.
const (
	seedJobSQL = `INSERT INTO transcription_jobs (id, file_path, checksum, status)
		VALUES ($1::uuid, $2, $3, 'done')`
	seedTranscriptSQL = `INSERT INTO transcripts (id, job_id, file_path, checksum, language,
		duration_seconds, segments, raw_text, model_name)
		VALUES ($1::uuid, $2::uuid, $3, $4, 'en', $5, '[]', '', $6)`
)

// indexTracks writes every built chunk through db.InsertChunks, the embed
// pass's own insert, with its embedding (cached by model and text).
func indexTracks(ctx context.Context, d *db.DB, dbURL string, emb *openai.Embeddings, cache *embCache,
	model, work, set string, tracks []Track, workers int) (int, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return 0, fmt.Errorf("connect the scratch database: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	built := make([]BuiltTrack, len(tracks))
	var texts []string
	for i, tr := range tracks {
		if err := readJSON(filepath.Join(work, "built", set, tr.Clip+".json"), &built[i]); err != nil {
			return 0, err
		}
		for _, c := range built[i].Chunks {
			texts = append(texts, c.Text)
		}
	}
	vecs, err := embedDocs(cache, emb, model, texts, workers)
	if err != nil {
		return 0, err
	}
	k := 0
	for _, bt := range built {
		if _, err := conn.Exec(ctx, seedJobSQL, bt.JobID, bt.FilePath, "bench-"+bt.TranscriptID); err != nil {
			return 0, fmt.Errorf("seed job %s: %w", bt.Clip, err)
		}
		if _, err := conn.Exec(ctx, seedTranscriptSQL, bt.TranscriptID, bt.JobID, bt.FilePath,
			"bench-"+bt.TranscriptID, bt.Duration, bt.ModelName); err != nil {
			return 0, fmt.Errorf("seed transcript %s: %w", bt.Clip, err)
		}
		chunks := make([]db.Chunk, len(bt.Chunks))
		for i, c := range bt.Chunks {
			chunks[i] = db.Chunk{ID: db.ChunkUUID(bt.TranscriptID, c.Index), TranscriptID: bt.TranscriptID,
				FilePath: bt.FilePath, ChunkIndex: c.Index, StartSec: c.Start, EndSec: c.End,
				Text: c.Text, SourceText: c.SourceText, Embedding: vecs[k]}
			k++
		}
		if err := d.InsertChunks(ctx, chunks); err != nil {
			return 0, fmt.Errorf("insert chunks %s: %w", bt.Clip, err)
		}
	}
	// The worker's database has statistics; a freshly loaded one does not.
	if _, err := conn.Exec(ctx, "ANALYZE transcript_chunks"); err != nil {
		return 0, fmt.Errorf("analyze: %w", err)
	}
	return k, nil
}

// searchOne runs a query through the MCP tools' four search shapes: semantic
// always, text only when the query has a text form.
func searchOne(ctx context.Context, d *db.DB, a Answer, limit int, threshold float64) ([]SearchResult, error) {
	type run struct {
		mode string
		do   func() ([]db.SearchResultWithMetadata, error)
	}
	runs := []run{
		{modeSemantic, func() ([]db.SearchResultWithMetadata, error) { return d.Search(ctx, a.Query, limit, threshold) }},
		{modeSemanticBook, func() ([]db.SearchResultWithMetadata, error) {
			return d.SearchInBook(ctx, a.Query, a.BookDir, limit, threshold)
		}},
	}
	if a.TextQuery != nil {
		tq := *a.TextQuery
		runs = append(runs,
			run{modeText, func() ([]db.SearchResultWithMetadata, error) { return d.TextSearch(ctx, tq, limit) }},
			run{modeTextBook, func() ([]db.SearchResultWithMetadata, error) { return d.TextSearchInBook(ctx, a.BookDir, tq, limit) }})
	}
	out := make([]SearchResult, 0, len(runs))
	for _, r := range runs {
		hits, err := r.do()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.mode, err)
		}
		out = append(out, SearchResult{ID: a.ID, Mode: r.mode, Rank: answerRank(hits, a), N: len(hits)})
	}
	return out, nil
}

// answerRank is the 1-based rank of the first hit in the answer's track whose
// time range overlaps the answer's, or 0.
func answerRank(hits []db.SearchResultWithMetadata, a Answer) int {
	for i, h := range hits {
		if h.FilePath == a.Answer.FilePath && h.StartSec <= a.Answer.Range[1] && h.EndSec >= a.Answer.Range[0] {
			return i + 1
		}
	}
	return 0
}
