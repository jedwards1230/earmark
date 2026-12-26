package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/db"
)

// cmdLoadQueries imports a JSONL query set into bench_queries. It connects
// with a plain connection (never db.New, which would migrate the target) and
// is a dry run — the same writes, rolled back — unless --yes.
func cmdLoadQueries(args []string) error {
	fs := flag.NewFlagSet("load-queries", flag.ExitOnError)
	set := fs.String("set", "ic", "query set name")
	bookDirs := fs.String("book-dirs", "", "TSV of <book>\\t<book dir>, for lines without book_dir")
	replace := fs.Bool("replace", false, "also delete the set's rows whose id is not in the file")
	yes := fs.Bool("yes", false, "commit (default: dry run)")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("usage: load-queries [--set ic] [--book-dirs books.tsv] [--replace] [--yes] <file.jsonl>")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is unset (the database to load into)")
	}
	lines, err := readJSONL[QueryLine](fs.Arg(0))
	if err != nil {
		return err
	}
	dirs := map[string]string{}
	if *bookDirs != "" {
		if dirs, err = readBookDirs(*bookDirs); err != nil {
			return err
		}
	}
	qs, err := toBenchQueries(*set, lines, dirs)
	if err != nil {
		return err
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	res, err := db.UpsertBenchQueries(ctx, conn, *set, qs, *replace, *yes)
	if err != nil {
		return err
	}
	verb := "would load"
	if *yes {
		verb = "loaded"
	}
	fmt.Printf("%s set %s: %d queries (inserted %d, updated %d, unchanged %d, deleted %d)\n",
		verb, *set, len(qs), res.Inserted, res.Updated, res.Unchanged, res.Deleted)
	if !*yes {
		fmt.Println("dry run: nothing written; add --yes to commit")
	}
	return nil
}

func readBookDirs(path string) (map[string]string, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	m := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "\t")
		if !ok || k == "" || strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("%s:%d: want <book>\\t<book dir>", path, n)
		}
		m[k] = strings.TrimSpace(v)
	}
	return m, sc.Err()
}

// toBenchQueries maps JSONL lines to rows, taking a line's book_dir or else
// its book's entry in dirs, and validates each.
func toBenchQueries(set string, lines []QueryLine, dirs map[string]string) ([]db.BenchQuery, error) {
	out := make([]db.BenchQuery, len(lines))
	for i, l := range lines {
		dir := l.BookDir
		if dir == "" {
			dir = dirs[l.Book]
		}
		if dir == "" {
			return nil, fmt.Errorf("%s: no book_dir, and book %q is not in --book-dirs", l.ID, l.Book)
		}
		q := db.BenchQuery{Set: set, ID: l.ID, Book: l.Book, BookDir: dir, Type: l.Type,
			Query: l.Query, TextQuery: l.TextQuery, Anchor: l.Anchor}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		out[i] = q
	}
	return out, nil
}

// Report is the part of report-<set>.json (written by run.py) a run row keeps.
type Report struct {
	Set         string          `json:"set"`
	StartedAt   time.Time       `json:"started_at"`
	CodeVersion string          `json:"code_version"`
	Verdict     string          `json:"verdict"`
	Metrics     json.RawMessage `json:"metrics"`
	Regressions json.RawMessage `json:"regressions"`
}

// cmdRecordRun appends report-<set>.json to bench_runs on
// EARMARK_BENCH_RESULTS_URL. A dry run unless --yes.
func cmdRecordRun(args []string) error {
	fs := flag.NewFlagSet("record-run", flag.ExitOnError)
	work := fs.String("work", "", "work directory (required)")
	set := fs.String("set", "pd", "the set whose report to record")
	baseline := fs.Bool("baseline", false, "mark the run as the set's new baseline")
	note := fs.String("note", "", "free-text note")
	yes := fs.Bool("yes", false, "write (default: dry run)")
	_ = fs.Parse(args)
	if *work == "" {
		return errors.New("--work is required")
	}
	var r Report
	if err := readJSON(filepath.Join(*work, "report-"+*set+".json"), &r); err != nil {
		return err
	}
	if r.Set != *set || len(r.Metrics) == 0 || r.CodeVersion == "" || r.StartedAt.IsZero() {
		return fmt.Errorf("report-%s.json is incomplete (set %q, code_version %q)", *set, r.Set, r.CodeVersion)
	}
	run := db.BenchRun{Set: r.Set, StartedAt: r.StartedAt, CodeVersion: r.CodeVersion, Verdict: r.Verdict,
		Baseline: *baseline, Metrics: r.Metrics, Regressions: r.Regressions}
	if *note != "" {
		run.Note = note
	}
	if !*yes {
		fmt.Printf("would record set %s: verdict %s, baseline %v, code %s (dry run; add --yes)\n",
			r.Set, r.Verdict, *baseline, r.CodeVersion)
		return nil
	}
	dsn := os.Getenv("EARMARK_BENCH_RESULTS_URL")
	if dsn == "" {
		return errors.New("EARMARK_BENCH_RESULTS_URL is unset (the database whose bench_runs to append to)")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	id, err := db.InsertBenchRun(ctx, conn, run)
	if err != nil {
		return err
	}
	fmt.Printf("recorded set %s as bench_runs %d (verdict %s, baseline %v)\n", r.Set, id, r.Verdict, *baseline)
	return nil
}
