package db

// The quality bench's tables (migration 31, docs/QUALITY_BENCH.md): the query
// sets kept out of the public repository (bench_queries) and the scored runs
// (bench_runs). Package functions over a caller's connection rather than *DB
// methods: the bench and its loader connect to a database they must not open
// with New, because New migrates it to the running binary's schema — a branch
// build pointed at production would apply its unreleased migrations.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// BenchConn is what the bench functions need from a connection; *pgx.Conn and
// *pgxpool.Pool both satisfy it.
type BenchConn interface {
	Begin(ctx context.Context) (pgx.Tx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// BenchQueryTypes are bench_queries.type's values.
var BenchQueryTypes = []string{"name", "quote", "paraphrase"}

// BenchQuery is one row of bench_queries.
type BenchQuery struct {
	Set       string
	ID        string
	Book      string // short label, for reports
	BookDir   string // the book's directory (transcripts.file_path prefix)
	Type      string // name | quote | paraphrase
	Query     string
	TextQuery *string // nil: searched semantically only
	Anchor    string  // verbatim transcript fragment that pins the answer
}

var benchSetRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ValidateBenchSet reports whether set is a valid query_set name.
func ValidateBenchSet(set string) error {
	if !benchSetRE.MatchString(set) {
		return fmt.Errorf("query set %q: want ^[a-z][a-z0-9_-]{0,31}$", set)
	}
	return nil
}

// Validate checks q against bench_queries' CHECK constraints, so a bad line is
// reported with its id before anything is written.
func (q BenchQuery) Validate() error {
	if err := ValidateBenchSet(q.Set); err != nil {
		return err
	}
	runes := func(s string) int { return utf8.RuneCountInString(s) }
	switch {
	case runes(q.ID) < 1 || runes(q.ID) > 128:
		return fmt.Errorf("id %q: want 1..128 characters", q.ID)
	case runes(q.Book) < 1 || runes(q.Book) > 128:
		return fmt.Errorf("%s: book: want 1..128 characters", q.ID)
	case strings.TrimSpace(q.BookDir) == "":
		return fmt.Errorf("%s: book_dir is empty", q.ID)
	case !validBenchType(q.Type):
		return fmt.Errorf("%s: type %q: want one of %s", q.ID, q.Type, strings.Join(BenchQueryTypes, ", "))
	case strings.TrimSpace(q.Query) == "" || runes(q.Query) > 1000:
		return fmt.Errorf("%s: query: want 1..1000 characters", q.ID)
	case q.TextQuery != nil && (strings.TrimSpace(*q.TextQuery) == "" || runes(*q.TextQuery) > 1000):
		return fmt.Errorf("%s: text_query: want 1..1000 characters, or none", q.ID)
	case strings.TrimSpace(q.Anchor) == "" || runes(q.Anchor) > 500:
		return fmt.Errorf("%s: anchor: want 1..500 characters", q.ID)
	}
	return nil
}

func validBenchType(t string) bool {
	for _, v := range BenchQueryTypes {
		if t == v {
			return true
		}
	}
	return false
}

// BenchLoadResult counts what UpsertBenchQueries changed.
type BenchLoadResult struct {
	Inserted, Updated, Unchanged, Deleted int
}

const upsertBenchQuerySQL = `
	INSERT INTO bench_queries (query_set, id, book, book_dir, type, query, text_query, anchor)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	ON CONFLICT (query_set, id) DO UPDATE SET
		book = EXCLUDED.book, book_dir = EXCLUDED.book_dir, type = EXCLUDED.type,
		query = EXCLUDED.query, text_query = EXCLUDED.text_query, anchor = EXCLUDED.anchor,
		updated_at = now()
	WHERE (bench_queries.book, bench_queries.book_dir, bench_queries.type, bench_queries.query,
	       bench_queries.text_query, bench_queries.anchor)
	      IS DISTINCT FROM
	      (EXCLUDED.book, EXCLUDED.book_dir, EXCLUDED.type, EXCLUDED.query,
	       EXCLUDED.text_query, EXCLUDED.anchor)
	RETURNING (xmax = 0)`

const deleteBenchQueriesNotInSQL = `
	DELETE FROM bench_queries WHERE query_set = $1 AND NOT (id = ANY($2))`

// UpsertBenchQueries writes qs (all of one set) in one transaction: new ids are
// inserted, changed rows updated, identical rows left alone. With replace, rows
// of the set whose id is not in qs are deleted. With commit false the
// transaction is rolled back, so the counts are a dry run's.
func UpsertBenchQueries(ctx context.Context, c BenchConn, set string, qs []BenchQuery, replace, commit bool) (BenchLoadResult, error) {
	var res BenchLoadResult
	if err := ValidateBenchSet(set); err != nil {
		return res, err
	}
	ids := make([]string, 0, len(qs))
	seen := make(map[string]bool, len(qs))
	for _, q := range qs {
		if q.Set != set {
			return res, fmt.Errorf("%s: set %q, want %q", q.ID, q.Set, set)
		}
		if err := q.Validate(); err != nil {
			return res, err
		}
		if seen[q.ID] {
			return res, fmt.Errorf("%s: duplicate id", q.ID)
		}
		seen[q.ID] = true
		ids = append(ids, q.ID)
	}

	tx, err := c.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin bench query load: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range qs {
		var inserted bool
		err := tx.QueryRow(ctx, upsertBenchQuerySQL, q.Set, q.ID, q.Book, q.BookDir, q.Type,
			q.Query, q.TextQuery, q.Anchor).Scan(&inserted)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			res.Unchanged++
		case err != nil:
			return res, fmt.Errorf("upsert bench query %s: %w", q.ID, err)
		case inserted:
			res.Inserted++
		default:
			res.Updated++
		}
	}
	if replace {
		tag, err := tx.Exec(ctx, deleteBenchQueriesNotInSQL, set, ids)
		if err != nil {
			return res, fmt.Errorf("delete bench queries not in the file: %w", err)
		}
		res.Deleted = int(tag.RowsAffected())
	}
	if !commit {
		return res, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("commit bench query load: %w", err)
	}
	return res, nil
}

// benchQueryPage bounds each read of a set: short columns only, keyset paged.
const benchQueryPage = 100

const listBenchQueriesSQL = `
	SELECT query_set, id, book, book_dir, type, query, text_query, anchor
	FROM bench_queries
	WHERE query_set = $1 AND id > $2
	ORDER BY id
	LIMIT $3`

// ListBenchQueries returns every query of a set, ordered by id. An empty set
// (or one never loaded) is an empty slice, not an error.
func ListBenchQueries(ctx context.Context, c BenchConn, set string) ([]BenchQuery, error) {
	if err := ValidateBenchSet(set); err != nil {
		return nil, err
	}
	var out []BenchQuery
	after := ""
	for {
		n, last, err := listBenchQueryPage(ctx, c, set, after, &out)
		if err != nil {
			return nil, err
		}
		if n < benchQueryPage {
			return out, nil
		}
		after = last
	}
}

func listBenchQueryPage(ctx context.Context, c BenchConn, set, after string, out *[]BenchQuery) (int, string, error) {
	rows, err := c.Query(ctx, listBenchQueriesSQL, set, after, benchQueryPage)
	if err != nil {
		return 0, "", fmt.Errorf("list bench queries: %w", err)
	}
	defer rows.Close()
	n, last := 0, after
	for rows.Next() {
		var q BenchQuery
		if err := rows.Scan(&q.Set, &q.ID, &q.Book, &q.BookDir, &q.Type, &q.Query, &q.TextQuery, &q.Anchor); err != nil {
			return 0, "", fmt.Errorf("scan bench query: %w", err)
		}
		*out = append(*out, q)
		n++
		last = q.ID
	}
	if err := rows.Err(); err != nil {
		return 0, "", fmt.Errorf("rows error (bench queries): %w", err)
	}
	return n, last, nil
}

// BenchVerdicts are bench_runs.verdict's values.
const (
	BenchVerdictPass       = "pass"
	BenchVerdictRegression = "regression"
	BenchVerdictNoBaseline = "no_baseline"
)

// BenchRun is one row of bench_runs.
type BenchRun struct {
	ID          int64
	Set         string
	StartedAt   time.Time
	FinishedAt  time.Time
	CodeVersion string
	Verdict     string
	Baseline    bool
	Metrics     json.RawMessage // a JSON object
	Regressions json.RawMessage // a JSON array; nil = []
	Note        *string
}

const insertBenchRunSQL = `
	INSERT INTO bench_runs (query_set, started_at, code_version, verdict, baseline, metrics, regressions, note)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	RETURNING id, finished_at`

// InsertBenchRun appends one scored run and returns its id.
func InsertBenchRun(ctx context.Context, c BenchConn, r BenchRun) (int64, error) {
	if err := ValidateBenchSet(r.Set); err != nil {
		return 0, err
	}
	regs := r.Regressions
	if len(regs) == 0 {
		regs = json.RawMessage(`[]`)
	}
	var id int64
	var finished time.Time
	if err := c.QueryRow(ctx, insertBenchRunSQL, r.Set, r.StartedAt, r.CodeVersion, r.Verdict,
		r.Baseline, r.Metrics, regs, r.Note).Scan(&id, &finished); err != nil {
		return 0, fmt.Errorf("insert bench run: %w", err)
	}
	return id, nil
}

const latestBenchBaselineSQL = `
	SELECT id, query_set, started_at, finished_at, code_version, verdict, baseline, metrics, regressions, note
	FROM bench_runs
	WHERE query_set = $1 AND baseline
	ORDER BY id DESC
	LIMIT 1`

// LatestBenchBaseline returns the newest run of a set marked baseline, or nil
// when the set has none (bench_runs_baseline_idx).
func LatestBenchBaseline(ctx context.Context, c BenchConn, set string) (*BenchRun, error) {
	if err := ValidateBenchSet(set); err != nil {
		return nil, err
	}
	var r BenchRun
	err := c.QueryRow(ctx, latestBenchBaselineSQL, set).Scan(&r.ID, &r.Set, &r.StartedAt, &r.FinishedAt,
		&r.CodeVersion, &r.Verdict, &r.Baseline, &r.Metrics, &r.Regressions, &r.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("latest bench baseline: %w", err)
	}
	return &r, nil
}
