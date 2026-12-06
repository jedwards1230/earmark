package db

// Postgres proofs for migrations 26 and 27 and LexiconCoverage (CONTRACT §2.21
// "Coverage"): transcripts.lexicon_id and its foreign key, the archive
// column, the coverage classification against the Go rule, and Down's
// refusal. Skipped unless EARMARK_TEST_DATABASE_URL is set.

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// storeLexicon appends a one-term lexicon for dir and returns its id.
func storeLexicon(t *testing.T, d *DB, dir, model string) int64 {
	t.Helper()
	l, err := d.InsertBookLexicon(context.Background(), lexiconRecipe(model), BookLexiconWrite{
		BookDir: dir, Provider: "litellm", ModelAlias: model,
		Terms: json.RawMessage(`[{"term":"Juss"}]`), TermCount: 1, CreatedBy: "it",
	})
	if err != nil {
		t.Fatal(err)
	}
	return l.ID
}

// failLexicon records a failed generation for dir.
func failLexicon(t *testing.T, d *DB, dir, class string) {
	t.Helper()
	if err := d.AppendEvent(context.Background(), PipelineEvent{
		Stage: StageLexicon, Event: EventError, RunnerHost: "api", Reason: class,
		Detail: map[string]any{"book_dir": dir, "error_class": class},
	}); err != nil {
		t.Fatalf("append lexicon failure: %v", err)
	}
}

func setLexicon(t *testing.T, d *DB, transcriptID string, lexiconID int64) {
	t.Helper()
	if _, err := d.pool.Exec(context.Background(), `UPDATE transcripts SET lexicon_id = $2 WHERE id = $1`, transcriptID, lexiconID); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationLexiconCoverage(t *testing.T) {
	ctx := context.Background()
	d := integrationDB(t, newTestDatabase(t))

	empty, err := d.LexiconCoverage(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Books != 0 || len(empty.List) != 0 || empty.List == nil {
		t.Fatalf("empty library: %+v", empty)
	}

	// ok: every transcript carries the current lexicon.
	okA := seedBookTrack(t, d, "/b/Ok/01.m4b")
	okB := seedBookTrack(t, d, "/b/Ok/02.m4b")
	okLex := storeLexicon(t, d, "/b/Ok", "m")
	setLexicon(t, d, okA, okLex)
	setLexicon(t, d, okB, okLex)
	// redo: one transcript without a lexicon, one with the OLD lexicon.
	redoA := seedBookTrack(t, d, "/b/Redo/01.m4b")
	seedBookTrack(t, d, "/b/Redo/02.m4b")
	seedBookTrack(t, d, "/b/Redo/03.m4b")
	old := storeLexicon(t, d, "/b/Redo", "m1")
	setLexicon(t, d, redoA, old)
	redoCur := storeLexicon(t, d, "/b/Redo", "m2")
	// no_lexicon: transcripts, nothing stored.
	seedBookTrack(t, d, "/b/None/01.m4b")
	// failed, with an older lexicon: the failure is newer.
	seedBookTrack(t, d, "/b/Failed/01.m4b")
	storeLexicon(t, d, "/b/Failed", "m")
	failLexicon(t, d, "/b/Failed", "invalid_reply")
	// a failure followed by a stored lexicon is not failed (and its one
	// transcript predates the lexicon: redo).
	failLexicon(t, d, "/b/Recovered", "timeout")
	seedBookTrack(t, d, "/b/Recovered/01.m4b")
	storeLexicon(t, d, "/b/Recovered", "m")
	// failed, never transcribed, nothing stored.
	failLexicon(t, d, "/b/Fresh", "http_503")
	// a lexicon, no transcripts yet: ok.
	storeLexicon(t, d, "/b/Early", "m")
	// a failure event with no book_dir is ignored.
	if err := d.AppendEvent(ctx, PipelineEvent{Stage: StageLexicon, Event: EventError, Reason: "error"}); err != nil {
		t.Fatal(err)
	}

	// No runner applies lexicons: the three stale books are not_applied, not
	// redo, and off the worklist (/b/Failed stays failed).
	gated, err := d.LexiconCoverage(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	var gatedOrder []string
	for _, b := range gated.List {
		gatedOrder = append(gatedOrder, b.Status+" "+b.BookDir)
	}
	if gated.RunnerApplies || gated.RedoBooks != 0 || gated.RedoTranscripts != 0 || gated.NotAppliedBooks != 3 ||
		gated.NeedingWork != 3 || strings.Join(gatedOrder, ",") != "failed /b/Fresh,failed /b/Failed,no_lexicon /b/None" {
		t.Errorf("no runner applies lexicons: %+v (list %v)", gated, gatedOrder)
	}
	if one, err := d.LexiconCoverage(ctx, "/b/Redo", 50); err != nil || len(one.List) != 1 || one.List[0].Status != LexiconNotApplied {
		t.Errorf("one gated book: %+v, %v", one, err)
	}
	// Neither a runner that does not apply them, nor one that has not reported
	// within LexiconRunnerWindow, opens the gate.
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "plain", AppliesLexicons: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "retired", AppliesLexicons: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `UPDATE runner_reports SET reported_at = now() - interval '8 days' WHERE runner = 'retired'`); err != nil {
		t.Fatal(err)
	}
	if g, err := d.LexiconCoverage(ctx, "", 0); err != nil || g.RunnerApplies || g.RedoBooks != 0 || g.NotAppliedBooks != 3 {
		t.Errorf("a plain and a stale runner: %+v, %v", g, err)
	}
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "biasing", AppliesLexicons: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	c, err := d.LexiconCoverage(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	want := LexiconCoverage{RunnerApplies: true, Books: 7, WithLexicon: 5, NoLexicon: 1, RedoBooks: 3, RedoTranscripts: 3 + 1 + 1,
		FailedBooks: 2, NeedingWork: 5}
	got := c
	got.List = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("counts = %+v\nwant     %+v", got, want)
	}
	var order []string
	byDir := map[string]LexiconBook{}
	for _, b := range c.List {
		order = append(order, b.Status+" "+b.BookDir)
		byDir[b.BookDir] = b
	}
	wantOrder := []string{
		"failed /b/Fresh", "failed /b/Failed", // failed first; no lexicon before a stale one
		"no_lexicon /b/None",
		"redo /b/Redo", "redo /b/Recovered", // more stale transcripts first
	}
	if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
		t.Errorf("list = %v\nwant   %v", order, wantOrder)
	}
	if r := byDir["/b/Redo"]; r.Transcripts != 3 || r.Stale != 3 || r.LexiconID == nil || *r.LexiconID != redoCur {
		t.Errorf("redo row %+v (want 3 of 3 stale, lexicon %d)", r, redoCur)
	}
	if f := byDir["/b/Failed"]; f.FailureClass != "invalid_reply" || f.FailedAt == nil || f.LexiconID == nil || f.Stale != 1 {
		t.Errorf("failed row %+v", f)
	}
	if f := byDir["/b/Fresh"]; f.FailureClass != "http_503" || f.Transcripts != 0 || f.LexiconID != nil {
		t.Errorf("fresh failed row %+v", f)
	}
	// The SQL's classification is the Go rule's.
	for _, b := range c.List {
		failed := b.FailedAt != nil && (b.LexiconID == nil || b.FailedAt.After(*b.LexiconAt))
		if want := ClassifyLexiconBook(b.Transcripts, b.Stale, b.LexiconID != nil, failed, true); b.Status != want {
			t.Errorf("%s: status %s, the Go rule says %s", b.BookDir, b.Status, want)
		}
	}

	// One book: listed whatever its state.
	one, err := d.LexiconCoverage(ctx, "/b/Ok", 50)
	if err != nil {
		t.Fatal(err)
	}
	if one.Books != 1 || one.WithLexicon != 1 || len(one.List) != 1 || one.List[0].Status != LexiconOK || one.List[0].Transcripts != 2 {
		t.Errorf("one ok book: %+v", one)
	}
	// The limit bounds the list, never the counts; 0 reads the counts only.
	capped, err := d.LexiconCoverage(ctx, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(capped.List) != 2 || capped.Books != 7 || capped.NeedingWork != 5 {
		t.Errorf("limit 2: %d listed, %d books, %d needing work", len(capped.List), capped.Books, capped.NeedingWork)
	}
	counts, err := d.LexiconCoverage(ctx, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(counts.List) != 0 || counts.RedoTranscripts != 5 {
		t.Errorf("limit 0: %+v", counts)
	}

	// The indexes these reads use exist (27's on transcripts, 25's on the
	// failure events).
	var exists bool
	if err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'transcripts_lexicon_coverage_idx')
		AND EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'pipeline_events_lexicon_idx')`).Scan(&exists); err != nil || !exists {
		t.Errorf("coverage indexes missing (%v)", err)
	}
}

func TestIntegrationLexiconColumns(t *testing.T) {
	ctx := context.Background()
	d := integrationDB(t, newTestDatabase(t))

	l, err := d.InsertBookLexicon(ctx, lexiconRecipe("m"), BookLexiconWrite{
		BookDir: "/b/Worm", Provider: "litellm", ModelAlias: "m",
		Terms: json.RawMessage(`[{"term":"Juss"}]`), TermCount: 1, CreatedBy: "it",
	})
	if err != nil {
		t.Fatal(err)
	}

	// transcripts.lexicon_id: NULL by default, FK-checked, archived by a requeue.
	tid := seedBookTrack(t, d, "/b/Worm/01.m4b")
	var lid *int64
	if err := d.pool.QueryRow(ctx, `SELECT lexicon_id FROM transcripts WHERE id = $1`, tid).Scan(&lid); err != nil || lid != nil {
		t.Errorf("a new transcript's lexicon_id = %v (%v), want NULL", lid, err)
	}
	if _, err := d.pool.Exec(ctx, `UPDATE transcripts SET lexicon_id = 999999 WHERE id = $1`, tid); err == nil {
		t.Error("the foreign key must refuse an unknown lexicon")
	}
	setLexicon(t, d, tid, l.ID)
	var fk string
	if err := d.pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'transcripts_lexicon_id_fkey'`).Scan(&fk); err != nil ||
		!strings.Contains(fk, "REFERENCES book_lexicons(id) ON DELETE SET NULL") {
		t.Errorf("transcripts_lexicon_id_fkey = %q (%v)", fk, err)
	}
	if _, err := d.RequeueByDir(ctx, "/b/Worm"); err != nil {
		t.Fatal(err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM transcript_archive WHERE lexicon_id = $1`, l.ID); n != 1 {
		t.Errorf("the requeue archived %d rows with the lexicon id, want 1", n)
	}
}

// TestIntegrationLexiconCoverageDown: rolling 26 back (27's index first) refuses while a
// transcript names a lexicon, until the session opts in; the opted-in Down
// drops the columns and leaves migration 24's lexicons and failure events
// alone; Up applies again.
func TestIntegrationLexiconCoverageDown(t *testing.T) {
	ctx := context.Background()
	dbURL := newTestDatabase(t)
	d := integrationDB(t, dbURL)
	tid := seedBookTrack(t, d, "/b/Worm/01.m4b")
	setLexicon(t, d, tid, storeLexicon(t, d, "/b/Worm", "m"))
	failLexicon(t, d, "/b/Worm", "timeout")

	_, err := providerFor(t, dbURL).DownTo(ctx, 25)
	if err == nil || !strings.Contains(err.Error(), "refusing to roll back migration 26") {
		t.Fatalf("Down with a lexicon id stored: err = %v, want a refusal", err)
	}
	if v := gooseVersion(t, dbURL); v != 26 {
		t.Errorf("goose version %d after a refused Down, want 26", v)
	}
	conn := connect(t, dbURL)
	var name string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `ALTER DATABASE `+pgx.Identifier{name}.Sanitize()+` SET earmark.allow_data_loss = 'on'`); err != nil {
		t.Fatal(err)
	}
	if _, err := providerFor(t, dbURL).DownTo(ctx, 25); err != nil {
		t.Fatalf("Down with earmark.allow_data_loss = on: %v", err)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM information_schema.columns
		WHERE table_name IN ('transcripts', 'transcript_archive') AND column_name = 'lexicon_id'`); n != 0 {
		t.Errorf("%d migration-26 columns survived Down", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM pg_indexes WHERE indexname = 'transcripts_lexicon_coverage_idx'`); n != 0 {
		t.Error("migration 27's index survived Down")
	}
	if n := countRows(t, conn, `SELECT count(*) FROM pipeline_events WHERE stage = 'lexicon'`); n != 1 {
		t.Errorf("%d lexicon events after Down, want 24's one kept", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM book_lexicons`); n != 1 {
		t.Errorf("%d lexicons after Down, want 24's one kept", n)
	}
	if _, err := providerFor(t, dbURL).UpTo(ctx, 27); err != nil {
		t.Fatalf("Up after an opted-in Down: %v", err)
	}
}

// TestIntegrationLexiconCoverageOneBook: --book's range prefilter keeps the
// book's own tracks only — not a sibling whose name extends it ("/b/Ok2",
// "/b/Ok 2", "/b/Ok-2") nor a sub-directory ("/b/Ok/Disc 2") — and matches
// the whole-library read for that book.
func TestIntegrationLexiconCoverageOneBook(t *testing.T) {
	ctx := context.Background()
	d := integrationDB(t, newTestDatabase(t))
	a := seedBookTrack(t, d, "/b/Ok/01.m4b")
	seedBookTrack(t, d, "/b/Ok/02.m4b")
	for _, p := range []string{"/b/Ok2/01.m4b", "/b/Ok 2/01.m4b", "/b/Ok-2/01.m4b", "/b/Ok/Disc 2/01.m4b", "/b/O/01.m4b"} {
		seedBookTrack(t, d, p)
	}
	setLexicon(t, d, a, storeLexicon(t, d, "/b/Ok", "m"))
	if err := d.UpsertRunnerReport(ctx, RunnerReportWrite{Runner: "biasing", AppliesLexicons: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	one, err := d.LexiconCoverage(ctx, "/b/Ok", 50)
	if err != nil {
		t.Fatal(err)
	}
	if one.Books != 1 || len(one.List) != 1 || one.List[0].Transcripts != 2 || one.List[0].Stale != 1 || one.List[0].Status != LexiconRedo {
		t.Errorf("one book: %+v (list %+v)", one, one.List)
	}
	// The same book named with a trailing slash, a doubled slash or spaces
	// reads the same row; a relative path or the root is refused.
	for _, dir := range []string{"/b/Ok/", "/b//Ok", " /b/Ok/ "} {
		got, err := d.LexiconCoverage(ctx, dir, 50)
		if err != nil {
			t.Fatalf("%q: %v", dir, err)
		}
		if !reflect.DeepEqual(got, one) {
			t.Errorf("%q: %+v, want %+v", dir, got, one)
		}
	}
	for _, dir := range []string{"/", "b/Ok", "./b/Ok"} {
		if _, err := d.LexiconCoverage(ctx, dir, 50); !errors.Is(err, ErrInvalidBookDir) {
			t.Errorf("%q: err %v, want ErrInvalidBookDir", dir, err)
		}
	}
	all, err := d.LexiconCoverage(ctx, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range all.List {
		if b.BookDir == "/b/Ok" && !reflect.DeepEqual(b, one.List[0]) {
			t.Errorf("library row %+v differs from the one-book row %+v", b, one.List[0])
		}
	}
	if all.Books != 6 {
		t.Errorf("library: %d books, want 6", all.Books)
	}
}
