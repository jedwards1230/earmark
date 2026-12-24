package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/jedwards1230/earmark/internal/db"
)

// Book is one entry of books.json (the public-domain set's books) or one book
// of a database query set.
type Book struct {
	Gutenberg int    `json:"gutenberg,omitempty"`
	Dir       string `json:"dir"` // under --books-root, as in transcripts.file_path
}

// BooksFile is bench/quality/books.json.
type BooksFile struct {
	Books map[string]Book `json:"books"`
}

// QueryLine is one query in JSONL form: the repo's pd.jsonl, the loader's
// input and queries/<set>.jsonl. BookDir is set for database sets.
type QueryLine struct {
	ID        string  `json:"id"`
	Book      string  `json:"book"`
	BookDir   string  `json:"book_dir,omitempty"`
	Type      string  `json:"type"`
	Query     string  `json:"query"`
	TextQuery *string `json:"text_query,omitempty"`
	Anchor    string  `json:"anchor"`
}

// maxTracksPerBook bounds the track listing read (short columns only). The
// C-collated comparison lets the prefix match use
// transcripts_lexicon_coverage_idx (file_path COLLATE "C", migration 27).
const maxTracksPerBook = 100

const listTracksSQL = `
	SELECT id::text, file_path FROM transcripts
	WHERE file_path COLLATE "C" LIKE $1 ESCAPE '\'
	ORDER BY file_path COLLATE "C"
	LIMIT $2`

const transcriptSQL = `
	SELECT job_id::text, model_name, segments, raw_text FROM transcripts WHERE id = $1::uuid`

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	work := fs.String("work", "", "work directory (required)")
	booksPath := fs.String("books", "bench/quality/books.json", "the public-domain set's books")
	booksRoot := fs.String("books-root", "/books", "BOOKS_DIR prefix of transcripts.file_path")
	sets := fs.String("sets", "pd,ic", "sets to export: pd (books.json) and/or database query sets")
	_ = fs.Parse(args)
	if *work == "" {
		return errors.New("--work is required")
	}
	src := os.Getenv("EARMARK_BENCH_SOURCE_URL")
	if src == "" {
		return errors.New("EARMARK_BENCH_SOURCE_URL is unset (a read-only connection to earmark's database)")
	}
	ctx := context.Background()
	conn, err := sourceConn(ctx, src)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	// Query sets and their baselines come from the same database unless
	// EARMARK_BENCH_QUERIES_URL names another (e.g. a local one holding a set
	// before migration 31 reaches the source).
	qconn := conn
	if qu := os.Getenv("EARMARK_BENCH_QUERIES_URL"); qu != "" {
		if qconn, err = sourceConn(ctx, qu); err != nil {
			return err
		}
		defer func() { _ = qconn.Close(context.Background()) }()
	}

	for _, set := range strings.Split(*sets, ",") {
		books := map[string]string{} // key -> book dir
		if set == "pd" {
			var bf BooksFile
			if err := readJSON(*booksPath, &bf); err != nil {
				return err
			}
			for k, b := range bf.Books {
				books[k] = path.Join(*booksRoot, b.Dir)
			}
		} else {
			n, err := exportQuerySet(ctx, qconn, *work, set, books)
			if err != nil {
				return err
			}
			if n == 0 {
				fmt.Fprintf(os.Stderr, "set %s: bench_queries has no rows; skipped\n", set)
				continue
			}
		}
		if err := exportBooks(ctx, conn, *work, set, books); err != nil {
			return fmt.Errorf("set %s: %w", set, err)
		}
	}
	return nil
}

// sourceConn opens the source database read-only: every transaction on the
// connection is READ ONLY and every statement times out after 60 s.
func sourceConn(ctx context.Context, url string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse the source database URL: %w", err)
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.RuntimeParams["statement_timeout"] = "60s"
	cfg.RuntimeParams["application_name"] = "earmark-quality-bench"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to the source database: %w", err)
	}
	return conn, nil
}

// exportQuerySet writes queries/<set>.jsonl and baseline-<set>.json (when the
// set has a baseline) from the database and fills books from the queries.
func exportQuerySet(ctx context.Context, conn *pgx.Conn, work, set string, books map[string]string) (int, error) {
	qs, err := db.ListBenchQueries(ctx, conn, set)
	if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		// The database predates migration 31: no table, so no rows.
		fmt.Fprintf(os.Stderr, "set %s: bench_queries does not exist there (migration 31 not applied)\n", set)
		qs, err = nil, nil
	}
	if err != nil {
		return 0, err
	}
	lines := make([]QueryLine, len(qs))
	for i, q := range qs {
		if dir, ok := books[q.Book]; ok && dir != q.BookDir {
			return 0, fmt.Errorf("set %s: book %q has two dirs", set, q.Book)
		}
		books[q.Book] = q.BookDir
		lines[i] = QueryLine{ID: q.ID, Book: q.Book, BookDir: q.BookDir, Type: q.Type,
			Query: q.Query, TextQuery: q.TextQuery, Anchor: q.Anchor}
	}
	qPath := filepath.Join(work, "queries", set+".jsonl")
	if len(lines) == 0 {
		// No stale copy: run.py skips a set without a queries file.
		if err := os.Remove(qPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		return 0, nil
	}
	if err := writeJSONL(qPath, lines); err != nil {
		return 0, err
	}
	bl, err := db.LatestBenchBaseline(ctx, conn, set)
	if err != nil {
		return 0, err
	}
	blPath := filepath.Join(work, "baseline-"+set+".json")
	if bl == nil {
		if err := os.Remove(blPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	} else if err := writeJSON(blPath, map[string]any{
		"run_id": bl.ID, "code_version": bl.CodeVersion, "started_at": bl.StartedAt,
		"metrics": json.RawMessage(bl.Metrics),
	}); err != nil {
		return 0, err
	}
	fmt.Fprintf(os.Stderr, "set %s: %d queries over %d books (baseline: %v)\n", set, len(lines), len(books), bl != nil)
	return len(lines), nil
}

var trackNoRE = regexp.MustCompile(` - (\d+) - `)

// clipIDs names each track <book>-<track number>, the number taken from the
// file name's " - NN - " (as bench/asr does), else its position.
func clipIDs(book string, paths []string) ([]string, error) {
	out := make([]string, len(paths))
	seen := map[string]bool{}
	for i, p := range paths {
		n := fmt.Sprintf("%02d", i+1)
		if m := trackNoRE.FindStringSubmatch(path.Base(p)); m != nil {
			n = m[1]
		}
		id := book + "-" + n
		if seen[id] {
			return nil, fmt.Errorf("two tracks of %s are both %s", book, id)
		}
		seen[id] = true
		out[i] = id
	}
	return out, nil
}

func likePrefix(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// exportBooks writes source/<set>/: the track list, then one file per track,
// each read in its own statements (one transcript per query), outside minutes
// :15-:25 of the hour (the eval-backfill CronJob's window).
func exportBooks(ctx context.Context, conn *pgx.Conn, work, set string, books map[string]string) error {
	dir := filepath.Join(work, "source", set)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	keys := make([]string, 0, len(books))
	for k := range books {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var tracks []Track
	for _, book := range keys {
		ids, paths, err := listTracks(ctx, conn, books[book])
		if err != nil {
			return fmt.Errorf("%s: %w", book, err)
		}
		if len(ids) == 0 {
			return fmt.Errorf("%s: no transcripts under the book's directory", book)
		}
		clips, err := clipIDs(book, paths)
		if err != nil {
			return err
		}
		for i := range ids {
			tracks = append(tracks, Track{Book: book, Clip: clips[i], FilePath: paths[i], TranscriptID: ids[i]})
		}
	}
	for _, tr := range tracks {
		waitOutsideBusyWindow()
		ex, err := exportTrack(ctx, conn, tr)
		if err != nil {
			return fmt.Errorf("%s: %w", tr.Clip, err)
		}
		if err := writeJSON(filepath.Join(dir, tr.Clip+".json"), ex); err != nil {
			return err
		}
	}
	if err := writeJSON(filepath.Join(dir, "tracks.json"), tracks); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "set %s: exported %d tracks of %d books\n", set, len(tracks), len(books))
	return nil
}

func listTracks(ctx context.Context, conn *pgx.Conn, bookDir string) ([]string, []string, error) {
	rows, err := conn.Query(ctx, listTracksSQL, likePrefix(bookDir)+"/%", maxTracksPerBook+1)
	if err != nil {
		return nil, nil, fmt.Errorf("list tracks: %w", err)
	}
	defer rows.Close()
	var ids, paths []string
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			return nil, nil, fmt.Errorf("scan track: %w", err)
		}
		ids, paths = append(ids, id), append(paths, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("rows error (tracks): %w", err)
	}
	if len(ids) > maxTracksPerBook {
		return nil, nil, fmt.Errorf("more than %d tracks under %s", maxTracksPerBook, bookDir)
	}
	return ids, paths, nil
}

func exportTrack(ctx context.Context, conn *pgx.Conn, tr Track) (*TrackExport, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ex := &TrackExport{Track: tr}
	var segs []byte
	if err := conn.QueryRow(ctx, transcriptSQL, tr.TranscriptID).Scan(&ex.JobID, &ex.ModelName, &segs, &ex.RawText); err != nil {
		return nil, fmt.Errorf("read transcript: %w", err)
	}
	if err := json.Unmarshal(segs, &ex.Segments); err != nil {
		return nil, fmt.Errorf("decode segments: %w", err)
	}
	rows, _, err := db.ReadCorrectionOverlay(ctx, conn, tr.TranscriptID)
	if err != nil {
		return nil, err
	}
	ex.Corrections = rows
	return ex, nil
}

// waitOutsideBusyWindow keeps source reads out of minutes :15-:25 of each hour.
func waitOutsideBusyWindow() {
	for {
		if m := time.Now().Minute(); m < 15 || m > 25 {
			return
		}
		time.Sleep(30 * time.Second)
	}
}
