package db

// Postgres integration tests for punctuation-folded text search (migration
// 00030, textSearchSQL / textSearchInBookSQL). Skipped unless
// EARMARK_TEST_DATABASE_URL is set (see migrate_integration_test.go).

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jedwards1230/earmark/internal/metaprovider"
)

// foldSeed is one chunk the fold tests insert: a Nemotron-style chunk (casing,
// commas, curly quotes and apostrophes) or a parakeet-style one (lowercase, no
// punctuation).
type foldSeed struct{ path, text string }

// foldPad stands in for the rest of a real ~400-word chunk. It matters: against
// a short chunk the pg_trgm `%` arm matches on similarity alone, which would
// hide whether the substring fallback works.
var foldPad = strings.Repeat("The rain kept falling over the quiet village while the old clock ticked on the mantel and nobody spoke for hours. ", 6)

var foldPadLower = strings.ToLower(strings.ReplaceAll(foldPad, ".", ""))

var foldSeeds = []foldSeed{
	{"/b/Rowling/Azkaban/05.m4b", foldPad + `"Well," she said, "it all comes down to blood, as I was saying." ` + foldPad},
	{"/b/Rowling/Azkaban/09.m4b", foldPad + `Mr. O’Brien took the Time-Turner, and left. ` + foldPad},
	{"/b/Rowling/Azkaban/12.m4b", foldPad + `He tapped the map. I solemnly swear that I am up to no good. ` + foldPad},
	{"/b/Wilde/Dorian/03.m4b", foldPadLower + `i solemnly swear that i am up to no good said obrien and the time turner spun ` + foldPadLower},
	{"/b/Wilde/Dorian/04.m4b", foldPadLower + `a hundred percent of the blood was gone ` + foldPadLower},
}

// foldDB migrates a fresh database, seeds foldSeeds (one track each) and
// returns a DB whose metadata provider resolves the /b/<author>/<title> paths.
func foldDB(t *testing.T) *DB {
	t.Helper()
	_, d := migratedTestDB(t)
	d.meta = metaprovider.NewPathProvider("", "/b")
	for i, s := range foldSeeds {
		tid := seedBookTrack(t, d, s.path)
		vec := "array_fill(0.1, ARRAY[768])::vector"
		if _, err := d.pool.Exec(context.Background(), `INSERT INTO transcript_chunks
			(transcript_id, file_path, chunk_index, start_sec, end_sec, text, embedding)
			VALUES ($1, $2, 0, $3, $4, $5, `+vec+`)`, tid, s.path, float64(i), float64(i)+30, s.text); err != nil {
			t.Fatalf("seed chunk %s: %v", s.path, err)
		}
	}
	return d
}

func hitPaths(rs []SearchResultWithMetadata) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.FilePath)
	}
	slices.Sort(out)
	return out
}

// TestIntegrationTextSearchFoldsPunctuation: a quote matches a chunk whatever
// punctuation either side carries, names match with or without their apostrophe
// or hyphen, the user still sees the stored text, and a query that folds to
// nothing (or is only LIKE metacharacters) matches nothing.
func TestIntegrationTextSearchFoldsPunctuation(t *testing.T) {
	d := foldDB(t)
	const (
		bloodNemotron  = "/b/Rowling/Azkaban/05.m4b"
		obrienNemotron = "/b/Rowling/Azkaban/09.m4b"
		swearNemotron  = "/b/Rowling/Azkaban/12.m4b"
		parakeet       = "/b/Wilde/Dorian/03.m4b"
	)
	cases := []struct {
		name, query string
		want        []string
	}{
		// The regression: commas inside the chunk's phrase, none in the query.
		{"quote without punctuation finds punctuated chunk", "it all comes down to blood as I was saying", []string{bloodNemotron}},
		// The reverse: punctuation typed, the chunk (or this part of it) has none.
		{"punctuated quote finds unpunctuated chunk", "I solemnly swear, that I am up to no good!", []string{swearNemotron, parakeet}},
		{"punctuated quote finds punctuated chunk", `"it all comes down to blood, as I was saying."`, []string{bloodNemotron}},
		{"curly apostrophe chunk, ASCII apostrophe query", "O'Brien", []string{obrienNemotron, parakeet}},
		{"apostrophe dropped in the query", "OBrien", []string{obrienNemotron, parakeet}},
		{"curly apostrophe query", "mr o’brien took", []string{obrienNemotron}},
		{"hyphenated name typed with a space", "Time Turner", []string{obrienNemotron, parakeet}},
		{"hyphenated name typed with the hyphen", "time-turner", []string{obrienNemotron, parakeet}},
		{"case is ignored", "I SOLEMNLY SWEAR", []string{swearNemotron, parakeet}},
		{"punctuation only folds to nothing", "!!!", nil},
		{"LIKE wildcard is not a wildcard", "%", nil},
		{"LIKE single-char wildcard is a literal", "bl__d", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := d.TextSearch(itCtx(t), c.query, 10)
			if err != nil {
				t.Fatalf("TextSearch(%q): %v", c.query, err)
			}
			if paths := hitPaths(got); !slices.Equal(paths, c.want) {
				t.Errorf("TextSearch(%q) = %v, want %v", c.query, paths, c.want)
			}
		})
	}

	// The returned text is the stored chunk text, punctuation and all.
	got, err := d.TextSearch(itCtx(t), "it all comes down to blood as I was saying", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Content != foldSeeds[0].text {
		t.Errorf("%d hits, want 1 carrying the stored (unfolded) chunk text", len(got))
	}
}

// TestIntegrationTextSearchInBookFolds: the book-scoped search folds the same
// way and stays inside the book on both arms.
func TestIntegrationTextSearchInBookFolds(t *testing.T) {
	d := foldDB(t)
	for _, c := range []struct {
		dir, query string
		want       []string
	}{
		{"/b/Rowling/Azkaban", "I solemnly swear that I am up to no good", []string{"/b/Rowling/Azkaban/12.m4b"}},
		{"/b/Wilde/Dorian", "I solemnly swear, that I am up to no good.", []string{"/b/Wilde/Dorian/03.m4b"}},
		{"/b/Wilde/Dorian", "O'Brien", []string{"/b/Wilde/Dorian/03.m4b"}},
		{"/b/Wilde/Dorian", "blood, as I was saying", nil},
	} {
		got, err := d.TextSearchInBook(itCtx(t), c.dir, c.query, 10)
		if err != nil {
			t.Fatalf("TextSearchInBook(%q, %q): %v", c.dir, c.query, err)
		}
		if paths := hitPaths(got); !slices.Equal(paths, c.want) {
			t.Errorf("TextSearchInBook(%q, %q) = %v, want %v", c.dir, c.query, paths, c.want)
		}
	}
}

// TestIntegrationTextSearchFoldUsesIndex: the fallback arm's expression is the
// indexed one, so the planner can serve it from transcript_chunks_text_fold_trgm_idx
// (a mismatch would silently scan every chunk).
func TestIntegrationTextSearchFoldUsesIndex(t *testing.T) {
	d := foldDB(t)
	ctx := itCtx(t)
	// SET LOCAL inside a transaction: the settings end with it, so they never
	// leak to whoever takes the pooled connection next. Plain index scans are
	// off too: on a five-row table PG 18 otherwise prefers a full scan of the
	// primary key with the match as a filter, and GIN only does bitmap scans.
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, set := range []string{"enable_seqscan", "enable_indexscan", "enable_indexonlyscan"} {
		if _, err := tx.Exec(ctx, `SET LOCAL `+set+` = off`); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := tx.Query(ctx, `EXPLAIN `+textSearchSQL, "it all comes down to blood as I was saying", 10)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []string{"transcript_chunks_text_fold_trgm_idx", "transcript_chunks_text_trgm_idx"} {
		if !strings.Contains(plan.String(), idx) {
			t.Errorf("plan does not use %s:\n%s", idx, plan.String())
		}
	}
}

// TestIntegrationTextSearchFoldDown: 00030's Down removes the index and the
// function, and Up applies again.
func TestIntegrationTextSearchFoldDown(t *testing.T) {
	ctx := itCtx(t)
	dbURL, _ := migratedTestDB(t)
	if _, err := providerFor(t, dbURL).DownTo(ctx, 29); err != nil {
		t.Fatalf("Down to 29: %v", err)
	}
	conn := connect(t, dbURL)
	if n := countRows(t, conn, `SELECT count(*) FROM pg_indexes WHERE indexname = 'transcript_chunks_text_fold_trgm_idx'`); n != 0 {
		t.Error("the fold index survived Down")
	}
	if n := countRows(t, conn, `SELECT count(*) FROM pg_proc WHERE proname = 'search_fold'`); n != 0 {
		t.Error("search_fold survived Down")
	}
	if _, err := providerFor(t, dbURL).UpTo(ctx, 30); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
}

// searchFoldCorpus covers what the fold has to agree on: ASCII case and
// punctuation, every apostrophe it deletes, LIKE's metacharacters (separators
// like any other punctuation), non-ASCII letters and digits in several scripts,
// and non-letters (symbols, emoji, a combining accent) that must separate.
var searchFoldCorpus = []string{
	"", "!!!", "  Hello,   World!  ", "blood, as I was saying.", "Time-Turner", "50%_off\\now",
	"O'Brien", "O’Brien", "O‘Brien", "Oʼbrien", "don't", "rock 'n' roll",
	"ÉMILE Zola", "Zoë", "ZOË", "Ñandú", "Straße", "ÆSIR Ørsted", "Łódź", "ÇA",
	"ΑΘΗΝΑ καλημέρα", "МОСКВА", "東京タワー", "١٢٣ ٤٥", "ⅫⅢ", "ｆｕｌｌ ＷＩＤＴＨ",
	"a—b–c…d", "tab\tnew\nline\u00a0nbsp", "caf\u00e9", "cafe\u0301", "heart ❤ emoji 🎧 here",
}

// TestIntegrationSearchFoldMatchesGo pins search_fold (SQL) to SearchFold (Go,
// the snippet centring) on a database created LC_CTYPE=C, LC_COLLATE=C, where
// a locale-following lower() would leave É alone and [:alnum:] would drop ë,
// and on the default-locale test database.
func TestIntegrationSearchFoldMatchesGo(t *testing.T) {
	cURL := newTestDatabaseCLocale(t)
	if err := migrate(itCtx(t), cURL, testLog()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defURL, _ := migratedTestDB(t)
	for _, db := range []struct{ name, url string }{{"C locale", cURL}, {"default locale", defURL}} {
		t.Run(db.name, func(t *testing.T) {
			ctx := itCtx(t)
			conn := connect(t, db.url)
			for _, in := range searchFoldCorpus {
				var got string
				if err := conn.QueryRow(ctx, `SELECT search_fold($1)`, in).Scan(&got); err != nil {
					t.Fatalf("search_fold(%q): %v", in, err)
				}
				if want := SearchFold(in); got != want {
					t.Errorf("search_fold(%q) = %q, SearchFold = %q", in, got, want)
				}
			}
			var ok bool
			if err := conn.QueryRow(ctx, `SELECT search_fold('ZOË LAMBERT, DE ÉMILE') LIKE '%' || search_fold('zoë lambert de émile') || '%'`).
				Scan(&ok); err != nil || !ok {
				t.Errorf("non-ASCII case does not fold: match = %v, %v", ok, err)
			}
		})
	}
}
