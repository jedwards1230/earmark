package db

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/jedwards1230/earmark/internal/log"
)

// TestDecideBaseline is the no-database half of the baseline proof: what
// version 1 does for each kind of database it can meet.
func TestDecideBaseline(t *testing.T) {
	tests := []struct {
		name    string
		present bool
		missing []string
		want    baselineAction
	}{
		{"empty database is created", false, nil, baselineCreate},
		// A missing list without the legacy table is meaningless — still create.
		{"empty database ignores a missing list", false, []string{"table:x"}, baselineCreate},
		{"complete pre-goose database is only stamped", true, nil, baselineStamp},
		{"complete pre-goose database (empty slice) is only stamped", true, []string{}, baselineStamp},
		{"older pre-goose database is caught up", true, []string{"column:run_metrics.eval_error"}, baselineCatchUp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decideBaseline(tt.present, tt.missing); got != tt.want {
				t.Errorf("decideBaseline(%v, %v) = %v, want %v", tt.present, tt.missing, got, tt.want)
			}
		})
	}
}

// TestBaselineInventory pins what "complete" means for a pre-goose database.
// The inventory is parsed from the baseline file; if the parse silently
// stopped matching, every older database would be "complete" and get stamped
// with columns missing.
func TestBaselineInventory(t *testing.T) {
	inv := baselineInventory()
	for _, want := range []string{
		"table:transcription_jobs", "table:transcripts", "table:transcript_chunks",
		"table:runner_control", "table:run_metrics", "table:book_metadata",
		"table:transcript_findings", "table:pipeline_events",
		"index:transcript_chunks_embedding_idx", "index:transcript_findings_patch_state_idx",
		"constraint:transcription_jobs_file_path_unique", "constraint:transcript_findings_origin_valid",
		"function:transcription_jobs_set_updated_at", "function:transcription_jobs_set_completed_at",
		"trigger:transcription_jobs_updated_at", "trigger:transcription_jobs_completed_at",
		// One per ALTER block, first and last column where it has several.
		"column:runner_control.run_limit", "column:runner_control.runner_heartbeat_at",
		"column:runner_control.runner_version", "column:runner_control.runner_update_at",
		"column:transcript_findings.patch_state", "column:transcript_findings.stale_reason",
		"column:transcript_findings.origin", "column:transcript_findings.resolved_model",
		"column:transcript_chunks.embedding_stale", "column:transcript_chunks.source_text",
		"column:run_metrics.asr_family", "column:run_metrics.mean_word_confidence",
		"column:run_metrics.eval_started_at", "column:run_metrics.eval_error",
		"column:run_metrics.eval_resolved_model",
		"column:book_metadata.description", "column:book_metadata.isbn",
		"column:transcription_jobs.completed_at",
	} {
		if !slices.Contains(inv, want) {
			t.Errorf("baseline inventory is missing %q", want)
		}
	}
	// Every ADD COLUMN in the file must be represented — a regex that stops at
	// the first clause of a multi-column ALTER would under-count.
	src := stripSQLComments(baselineSQL())
	if got, want := countPrefix(inv, "column:"), strings.Count(src, "ADD COLUMN IF NOT EXISTS"); got != want {
		t.Errorf("inventory has %d columns, baseline has %d ADD COLUMN clauses", got, want)
	}
	if got, want := countPrefix(inv, "table:"), strings.Count(src, "CREATE TABLE IF NOT EXISTS"); got != want {
		t.Errorf("inventory has %d tables, baseline creates %d", got, want)
	}
}

// stripSQLComments drops "--" line comments (the baseline's prose mentions
// "ADD COLUMN IF NOT EXISTS" in passing).
func stripSQLComments(src string) string {
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		if at := strings.Index(l, "--"); at >= 0 {
			lines[i] = l[:at]
		}
	}
	return strings.Join(lines, "\n")
}

func countPrefix(xs []string, prefix string) int {
	n := 0
	for _, x := range xs {
		if strings.HasPrefix(x, prefix) {
			n++
		}
	}
	return n
}

// TestMissingObjects: the catch-up trigger is any single missing object.
func TestMissingObjects(t *testing.T) {
	want := []string{"table:a", "column:a.b", "index:c"}
	have := map[string]bool{"table:a": true, "index:c": true, "table:unrelated": true}
	got := missingObjects(want, have)
	if !slices.Equal(got, []string{"column:a.b"}) {
		t.Errorf("missingObjects = %v, want [column:a.b]", got)
	}
	if got := missingObjects(want, map[string]bool{"table:a": true, "column:a.b": true, "index:c": true}); got != nil {
		t.Errorf("complete schema reported missing %v", got)
	}
}

// TestBaselineIsNotAGooseSQLMigration: goose must not ALSO pick the baseline up
// as a plain SQL migration (it would run it unconditionally, re-executing DDL
// on the production database). It is excluded by name and registered as the
// Go migration for version 1.
func TestBaselineIsNotAGooseSQLMigration(t *testing.T) {
	srcs := mustProvider(t).ListSources()
	if len(srcs) == 0 || srcs[0].Version != 1 || srcs[0].Type != "go" {
		t.Fatalf("version 1 must be the registered Go baseline, got %+v", srcs)
	}
	seen := map[int64]bool{}
	for _, s := range srcs {
		if strings.HasSuffix(s.Path, baselineFileName) {
			t.Errorf("goose scanned %s as an SQL migration", baselineFileName)
		}
		if seen[s.Version] {
			t.Errorf("duplicate migration version %d", s.Version)
		}
		seen[s.Version] = true
	}
}

// mustProvider builds the migration provider over an unopened handle: goose's
// NewProvider only collects sources, it does not connect.
func mustProvider(t *testing.T) *goose.Provider {
	t.Helper()
	cfg, err := pgx.ParseConfig("postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = sqlDB.Close() })
	p, err := newMigrationProvider(sqlDB, log.NewLogger("test"))
	if err != nil {
		t.Fatalf("newMigrationProvider: %v", err)
	}
	return p
}

// TestRequeueArchiveMigrationSetsLockTimeout: 00005 takes ACCESS EXCLUSIVE on
// transcript_findings; behind a long reader it must fail fast rather than
// queue and stall every later reader. Both directions set a local timeout
// before their first DDL.
func TestRequeueArchiveMigrationSetsLockTimeout(t *testing.T) {
	src, err := migrationFiles.ReadFile("migrations/00005_requeue_archive.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(src), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout")
		j := strings.Index(part, "ALTER TABLE")
		if i < 0 || j < 0 || i > j {
			t.Errorf("%s: SET LOCAL lock_timeout must precede the first ALTER TABLE", name)
		}
	}
}

// TestRecipesMigrationLocksStampedTables: 00002 computes the legacy recipe
// set several times under READ COMMITTED. Writers must be frozen BEFORE the
// first of those reads, or a concurrent commit can add a key the recipes
// INSERT missed (FK failure) or be mislabelled by the constant default.
func TestRecipesMigrationLocksStampedTables(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00002_recipes.sql")
	if err != nil {
		t.Fatal(err)
	}
	src := stripSQLComments(string(b))
	lockAt := strings.Index(src, "LOCK TABLE transcripts, transcript_findings, transcript_chunks IN SHARE ROW EXCLUSIVE MODE;")
	if lockAt < 0 {
		t.Fatal("00002 no longer locks transcripts, transcript_findings and transcript_chunks in SHARE ROW EXCLUSIVE mode")
	}
	for _, first := range []string{"FROM transcripts", "FROM transcript_findings", "FROM transcript_chunks", "ALTER TABLE"} {
		if at := strings.Index(src, first); at >= 0 && at < lockAt {
			t.Errorf("%q appears before the LOCK TABLE — it reads or alters a stamped table unlocked", first)
		}
	}
}

// TestFnCallsMigrationIsNewTableOnly: 00007 creates fn_calls and touches no
// existing table, so it takes no lock a running pod could be waiting behind.
// The cache index's predicate is the one insertFnCallSQL's ON CONFLICT names —
// Postgres infers a partial unique index only when the predicates match — and
// Down drops everything Up creates.
func TestFnCallsMigrationIsNewTableOnly(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00007_fn_calls.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := stripSQLComments(rawUp), stripSQLComments(rawDown)
	for _, banned := range []string{"ALTER TABLE", "LOCK TABLE", "UPDATE ", "DELETE "} {
		if strings.Contains(strings.ToUpper(up), banned) {
			t.Errorf("00007 Up must only create fn_calls, found %q", banned)
		}
	}
	for _, want := range []string{
		"CREATE TABLE fn_calls",
		"input_sha256 ~ '^[0-9a-f]{64}$'",
		"REFERENCES recipes (recipe_id)",
		"REFERENCES fn_calls (id)",
		"CREATE UNIQUE INDEX fn_calls_cache_key_idx",
		"ON fn_calls (fn, prompt_sha256, model_alias, input_sha256)",
		"CREATE INDEX fn_calls_recipe_id_idx ON fn_calls (recipe_id, created_at)",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("00007 Up is missing %q", want)
		}
	}
	const pred = "WHERE error_class IS NULL AND NOT cache_hit"
	if !strings.Contains(norm(up), pred) || !strings.Contains(norm(insertFnCallSQL), pred) {
		t.Errorf("cache index and insertFnCallSQL must share the predicate %q", pred)
	}
	for _, want := range []string{"DROP INDEX fn_calls_recipe_id_idx", "DROP INDEX fn_calls_cache_key_idx", "DROP TABLE fn_calls"} {
		if !strings.Contains(down, want) {
			t.Errorf("00007 Down is missing %q", want)
		}
	}
	if !strings.Contains(resetSQL, "DROP TABLE    IF EXISTS fn_calls") {
		t.Error("resetSQL must drop fn_calls (every migration-created table is reset)")
	}
}

// TestFindingEventsMigration pins 00008: the transition triggers exist (every
// patch_state change and every non-proposed insert is recorded), the log is
// append-only with cascade the only delete, the backfill runs after the
// trigger takes its lock, stale_work keeps 5's superseded filter and gains
// the decide arm, and Down undoes it all.
func TestFindingEventsMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00008_finding_events.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for _, want := range []string{
		"CREATE TABLE finding_events",
		"REFERENCES transcript_findings (id) ON DELETE CASCADE",
		"CHECK (kind IN ('transition', 'decision', 'revoke'))",
		"CHECK (outcome IN ('apply', 'hold', 'reject'))",
		"CHECK (p IS NULL OR p BETWEEN 0 AND 1)",
		"CHECK (evidence IN ('asin_verbatim', 'exact_repeat', 'none'))",
		"REFERENCES fn_calls (id)",
		"REFERENCES finding_events (id)",
		"DEFAULT clock_timestamp()",
		"CREATE INDEX finding_events_finding_idx ON finding_events (finding_id, id DESC)",
		"CREATE INDEX finding_events_recipe_idx ON finding_events (recipe_id, created_at)",
		"CREATE INDEX finding_events_transcript_idx ON finding_events (transcript_id, created_at)",
		"CREATE UNIQUE INDEX finding_events_revokes_idx ON finding_events (revokes_event_id) WHERE kind = 'revoke'",
		// The transition trigger.
		"AFTER UPDATE OF patch_state ON transcript_findings FOR EACH ROW WHEN (OLD.patch_state IS DISTINCT FROM NEW.patch_state)",
		"AFTER INSERT ON transcript_findings FOR EACH ROW WHEN (NEW.patch_state <> 'proposed')",
		"current_setting('earmark.actor', true)",
		"current_setting('earmark.recipe_id', true)",
		// Append-only.
		"BEFORE UPDATE OR DELETE ON finding_events",
		"pg_trigger_depth() > 1",
		"RAISE EXCEPTION 'finding_events is append-only",
		// stale_work keeps 5's filter and adds decide.
		"AND f.patch_state <> 'superseded'",
		"SELECT 'decide', 'transcript_findings'",
		"JOIN cur ON cur.step = 'decide'",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("00008 Up is missing %q", want)
		}
	}
	if got := strings.Count(up, "f.patch_state <> 'superseded'"); got != 2 {
		t.Errorf("Up stale_work filters superseded in %d arms, want propose and decide", got)
	}
	lockAt := strings.Index(up, "SET LOCAL lock_timeout")
	trigAt := strings.Index(up, "CREATE TRIGGER transcript_findings_record_transition")
	fillAt := strings.LastIndex(up, "INSERT INTO finding_events") // the backfill; the first is the trigger body
	if lockAt < 0 || trigAt < lockAt || fillAt < trigAt {
		t.Error("Up must SET LOCAL lock_timeout, then create the trigger, then backfill")
	}
	if strings.Contains(strings.ToUpper(up), "ALTER TABLE TRANSCRIPT_FINDINGS") {
		t.Error("00008 must not alter transcript_findings")
	}
	for _, want := range []string{
		"SET LOCAL lock_timeout",
		"DROP TRIGGER transcript_findings_record_insert ON transcript_findings",
		"DROP TRIGGER transcript_findings_record_transition ON transcript_findings",
		"DROP TABLE finding_events",
		"DROP FUNCTION finding_events_append_only()",
		"DROP FUNCTION finding_events_record_transition()",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("00008 Down is missing %q", want)
		}
	}
	if strings.Contains(down, "'decide'") || !strings.Contains(down, "f.patch_state <> 'superseded'") {
		t.Error("Down must restore 5's stale_work: superseded filter, no decide arm")
	}
	for _, want := range []string{
		"DROP TABLE    IF EXISTS finding_events",
		"DROP FUNCTION IF EXISTS finding_events_record_transition()",
		"DROP FUNCTION IF EXISTS finding_events_append_only()",
	} {
		if !strings.Contains(resetSQL, want) {
			t.Errorf("resetSQL is missing %q (every migration-created object is reset)", want)
		}
	}
}

// TestAuditLineageMigration pins 00013: the lock timeout comes first, the
// new tables and columns exist with their guards, the correction key is an
// IMMUTABLE expression with explicit separators, the triggers are in place,
// the transition trigger reads earmark.reason, Down restores 00008's
// transition body and drops everything, and resetSQL drops the new objects.
func TestAuditLineageMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00013_audit_lineage.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	// Locks are taken first, under the timeout, in the order a running judge
	// takes them (recipes, then transcript_findings), before any other DDL.
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout = '5s'")
		r := strings.Index(part, "LOCK TABLE recipes IN SHARE ROW EXCLUSIVE MODE;")
		f := strings.Index(part, "LOCK TABLE transcript_findings IN ACCESS EXCLUSIVE MODE;")
		first := len(part)
		for _, ddl := range []string{"CREATE ", "ALTER TABLE", "DROP ", "UPDATE ", "INSERT "} {
			if at := strings.Index(part, ddl); at >= 0 && at < first {
				first = at
			}
		}
		if i < 0 || r < i || f < r || first < f {
			t.Errorf("%s: want lock_timeout, then LOCK recipes, then LOCK transcript_findings, before any DDL/DML", name)
		}
	}
	for _, want := range []string{
		"CREATE TABLE judge_passes",
		"CHECK (status IN ('running', 'complete', 'partial', 'failed', 'legacy'))",
		"CREATE INDEX judge_passes_complete_idx ON judge_passes (transcript_id, recipe_id) WHERE status = 'complete'",
		"CREATE TABLE transcript_archive",
		"run_metrics JSONB",
		"ADD COLUMN judge_pass_id BIGINT REFERENCES judge_passes (id) ON DELETE SET NULL",
		"ADD COLUMN fn_call_id BIGINT REFERENCES fn_calls (id)",
		"ADD COLUMN origin_transcript_id UUID",
		"ADD COLUMN duplicate_of UUID REFERENCES transcript_findings (id) ON DELETE SET NULL",
		"lower(btrim(regexp_replace(original_text, E'[[:space:]\\u00a0",
		"lower(btrim(regexp_replace(COALESCE(suggested_correction, ''), E'[[:space:]\\u00a0",
		"COLLATE \"und-x-icu\")",
		"|| E'\\x1f' ||",
		"CASE WHEN OLD.anchor_offset IS NULL THEN 'reanchor_placed' ELSE 'reanchor_moved' END",
		"AND f.patch_state NOT IN ('superseded', 'duplicate')",
		") STORED",
		"SELECT pg_temp.set_patch_states('duplicate', NULL)",
		"CHECK (duplicate_of IS NULL OR patch_state IN ('duplicate', 'superseded'))",
		"BEFORE INSERT OR UPDATE OF origin_transcript_id ON transcript_findings",
		"ALTER TABLE finding_events ADD COLUMN anchor_offset INTEGER",
		"current_setting('earmark.reason', true)",
		"AFTER UPDATE OF chunk_text_sha256, anchor_offset ON transcript_findings",
		"'reanchor_moved'",
		"OLD.chunk_text_sha256, OLD.anchor_offset",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("00013 Up is missing %q", want)
		}
	}
	// The generated column must use operators, not concat()/concat_ws(),
	// which are only STABLE and would be refused.
	if strings.Contains(strings.ToLower(up), "concat(") || strings.Contains(strings.ToLower(up), "concat_ws(") {
		t.Error("correction_key must use ||, not concat/concat_ws")
	}
	// The backfill runs after the ALTER takes transcript_findings' lock, and
	// the origin guard is created after the backfill that sets it.
	alterAt := strings.Index(up, "ALTER TABLE transcript_findings ADD COLUMN judge_pass_id")
	fillAt := strings.Index(up, "INSERT INTO judge_passes")
	guardAt := strings.Index(up, "CREATE TRIGGER transcript_findings_keep_origin")
	if alterAt < 0 || fillAt < alterAt || guardAt < fillAt {
		t.Error("Up must ALTER transcript_findings, then backfill, then create the origin guard")
	}
	for _, want := range []string{
		"DROP TRIGGER transcript_findings_record_reanchor ON transcript_findings",
		"DROP FUNCTION finding_events_record_reanchor()",
		"DROP TRIGGER transcript_findings_keep_origin ON transcript_findings",
		"DROP FUNCTION transcript_findings_keep_origin()",
		"SET patch_state = 'proposed', duplicate_of = NULL WHERE patch_state = 'duplicate'",
		"SELECT pg_temp.set_patch_states(NULL, 'duplicate')",
		"ALTER TABLE finding_events DROP COLUMN anchor_offset",
		"DROP TABLE transcript_archive",
		"DROP TABLE judge_passes",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("00013 Down is missing %q", want)
		}
	}
	// Down restores 00008's transition body verbatim (no reason column).
	b8, err := migrationFiles.ReadFile("migrations/00008_finding_events.sql")
	if err != nil {
		t.Fatal(err)
	}
	body := func(src string) string {
		i := strings.Index(src, "RETURNS TRIGGER LANGUAGE plpgsql AS $$ DECLARE stamped")
		j := strings.Index(src[i:], "END $$;")
		if i < 0 || j < 0 {
			return ""
		}
		return src[i : i+j]
	}
	up8, _, _ := strings.Cut(string(b8), "-- +goose Down")
	if want := body(norm(stripSQLComments(up8))); want == "" || body(down) != want {
		t.Error("00013 Down must restore 00008's finding_events_record_transition body exactly")
	}
	for _, want := range []string{
		"DROP TABLE    IF EXISTS judge_passes",
		"DROP TABLE    IF EXISTS transcript_archive",
		"DROP FUNCTION IF EXISTS finding_events_record_reanchor()",
		"DROP FUNCTION IF EXISTS transcript_findings_keep_origin()",
	} {
		if !strings.Contains(resetSQL, want) {
			t.Errorf("resetSQL is missing %q (every migration-created object is reset)", want)
		}
	}
}

// TestFindingLabelsMigration pins 00014: the correction-key function is the
// 13 column expression verbatim, finding_labels refuses UPDATE, DELETE and
// TRUNCATE, its key and target are generated, labels follow a re-anchor,
// Down refuses to drop labels without earmark.allow_data_loss and then drops
// everything, and resetSQL drops the new objects.
func TestFindingLabelsMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00014_finding_labels_scorecard.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	b13, err := migrationFiles.ReadFile("migrations/00013_audit_lineage.sql")
	if err != nil {
		t.Fatal(err)
	}
	up13, _, _ := strings.Cut(string(b13), "-- +goose Down")
	expr := func(src, start string) string {
		i := strings.Index(src, start)
		j := strings.Index(src[i:], " END")
		if i < 0 || j < 0 {
			return ""
		}
		return src[i : i+j]
	}
	// The same CASE … END: the function's parameters carry 13's column names.
	want := expr(norm(stripSQLComments(up13)), "CASE WHEN chunk_text_sha256 IS NULL THEN NULL")
	got := expr(up, "CASE WHEN chunk_text_sha256 IS NULL THEN NULL")
	if want == "" || got != want {
		t.Errorf("finding_correction_key must repeat 13's correction_key expression:\n 13: %s\n 14: %s", want, got)
	}
	for _, want := range []string{
		"SET LOCAL lock_timeout = '5s'",
		"CREATE FUNCTION finding_correction_key(chunk_text_sha256 TEXT, original_text TEXT, suggested_correction TEXT) RETURNS TEXT LANGUAGE sql IMMUTABLE",
		"CREATE TABLE finding_labels",
		"CHECK (label IN ('good', 'junk', 'partial', 'unsure'))",
		"GENERATED ALWAYS AS (finding_correction_key(chunk_text_sha256, original, correction)) STORED",
		"(COALESCE(finding_correction_key(chunk_text_sha256, original, correction), 'finding:' || finding_id::text)) STORED",
		"CREATE INDEX finding_labels_set_target_idx ON finding_labels (label_set, labeler, target, id DESC)",
		"BEFORE UPDATE OR DELETE ON finding_labels FOR EACH ROW",
		"BEFORE TRUNCATE ON finding_labels FOR EACH STATEMENT",
		"CREATE VIEW finding_label_current",
		"e.reason IN ('reanchor_moved', 'reanchor_placed')",
		"ORDER BY finding_id, (labeler LIKE 'human:%') DESC, labelled_at DESC, id DESC",
		"CREATE VIEW recipe_scorecard",
		"CREATE VIEW decide_scorecard",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("00014 Up is missing %q", want)
		}
	}
	if strings.Contains(strings.ToUpper(up), "ALTER TABLE") {
		t.Error("00014 must not alter an existing table")
	}
	for _, want := range []string{
		"refusing to roll back migration 14",
		"current_setting('earmark.allow_data_loss', true)",
		"DROP VIEW decide_scorecard", "DROP VIEW recipe_scorecard", "DROP VIEW finding_label_current",
		"DROP TABLE finding_labels", "DROP FUNCTION finding_labels_append_only()",
		"DROP FUNCTION finding_correction_key(TEXT, TEXT, TEXT)",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("00014 Down is missing %q", want)
		}
	}
	for _, want := range []string{
		"DROP TABLE    IF EXISTS finding_labels",
		"DROP VIEW     IF EXISTS recipe_scorecard",
		"DROP VIEW     IF EXISTS decide_scorecard",
		"DROP VIEW     IF EXISTS finding_label_current",
		"DROP FUNCTION IF EXISTS finding_labels_append_only()",
		"DROP FUNCTION IF EXISTS finding_correction_key(TEXT, TEXT, TEXT)",
	} {
		if !strings.Contains(resetSQL, want) {
			t.Errorf("resetSQL is missing %q (every migration-created object is reset)", want)
		}
	}
}

// TestDecideDuplicatesMigration pins 00015: lock timeout, then the one lock
// (finding_events), before any DDL; the duplicate outcome and its
// representative guard; a plain related_finding_id (no foreign key on the
// append-only log); and a Down that refuses to drop pointers unless
// earmark.allow_data_loss is on and restores the old CHECK NOT VALID.
func TestDecideDuplicatesMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00015_decide_duplicates.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout = '5s'")
		l := strings.Index(part, "LOCK TABLE finding_events IN ACCESS EXCLUSIVE MODE;")
		first := len(part)
		for _, stmt := range []string{"ALTER TABLE", "DROP ", "CREATE ", "DO $$"} {
			if at := strings.Index(part, stmt); at >= 0 && at < first {
				first = at
			}
		}
		if i < 0 || l < i || first < l {
			t.Errorf("%s: want lock_timeout, then LOCK finding_events, before the refusal check and any DDL", name)
		}
	}
	for _, want := range []string{
		"ADD COLUMN related_finding_id UUID;",
		"CHECK (outcome IN ('apply', 'hold', 'reject', 'duplicate'))",
		"CHECK (outcome IS DISTINCT FROM 'duplicate' OR related_finding_id IS NOT NULL) NOT VALID;",
		"CREATE INDEX finding_events_related_idx ON finding_events (related_finding_id) WHERE related_finding_id IS NOT NULL;",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	if strings.Contains(up, "REFERENCES") {
		t.Error("related_finding_id must be a plain column: finding_events is append-only")
	}
	for _, want := range []string{
		"earmark.allow_data_loss",
		"CHECK (outcome IN ('apply', 'hold', 'reject')) NOT VALID;",
		"DROP COLUMN related_finding_id;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down lacks %q", want)
		}
	}
}

// TestASRPilotMigration pins 00017: lock timeout, then both referenced tables
// locked (transcript_findings first, a requeue's order) before any DDL; two
// new tables and no ALTER; the scope column in the unique key; the vote
// CHECK; cascades from the production transcript and the finding; a Down
// that refuses to drop pilot transcripts unless earmark.allow_data_loss is
// on; and resetSQL drops both tables.
func TestASRPilotMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00017_asr_pilot.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	i := strings.Index(up, "SET LOCAL lock_timeout = '5s'")
	l := strings.Index(up, "LOCK TABLE transcript_findings, transcripts IN SHARE ROW EXCLUSIVE MODE;")
	c := strings.Index(up, "CREATE ")
	if i < 0 || l < i || c < l {
		t.Error("Up: want lock_timeout, then LOCK transcript_findings, transcripts, before any DDL")
	}
	for _, want := range []string{
		"CREATE TABLE pilot_transcripts",
		"production_transcript_id UUID NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE",
		"scope TEXT NOT NULL DEFAULT 'full' CONSTRAINT pilot_transcripts_scope_valid CHECK (scope IN ('full', 'findings'))",
		"has_word_times BOOLEAN NOT NULL",
		"CHECK (jsonb_typeof(segments) = 'array')",
		"UNIQUE (file_path, model_id, model_revision, scope)",
		"CREATE TABLE finding_asr_votes",
		"finding_id UUID NOT NULL REFERENCES transcript_findings (id) ON DELETE CASCADE",
		"pilot_transcript_id BIGINT NOT NULL REFERENCES pilot_transcripts (id) ON DELETE CASCADE",
		"CHECK (vote IN ('heard_replacement', 'heard_original', 'neither', 'unmappable', 'style_only'))",
		"UNIQUE (finding_id, pilot_transcript_id)",
		"CREATE INDEX finding_asr_votes_pilot_idx ON finding_asr_votes (pilot_transcript_id)",
		"CREATE INDEX pilot_transcripts_production_idx ON pilot_transcripts (production_transcript_id)",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("00017 Up is missing %q", want)
		}
	}
	upper := strings.ToUpper(up)
	if strings.Contains(upper, "ALTER TABLE") || strings.Contains(upper, "FINDING_EVENTS") {
		t.Error("00017 must not alter an existing table or touch finding_events")
	}
	lk := strings.Index(down, "LOCK TABLE pilot_transcripts, finding_asr_votes IN ACCESS EXCLUSIVE MODE;")
	if dk := strings.Index(down, "DO $$"); lk < 0 || dk < lk {
		t.Error("00017 Down must lock the pilot tables before the refusal check (no row may land between count and drop)")
	}
	for _, col := range []string{"window_sec", "audio_sec", "wall_sec", "rtfx", "span_start_sec", "span_end_sec"} {
		if !strings.Contains(up, col+" DOUBLE PRECISION") {
			t.Errorf("00017 %s must be DOUBLE PRECISION (float4 is ~4 ms coarse on a 10 h track)", col)
		}
	}
	for _, want := range []string{
		"SET LOCAL lock_timeout = '5s'",
		"refusing to roll back migration 17",
		"current_setting('earmark.allow_data_loss', true)",
		"DROP TABLE finding_asr_votes;",
		"DROP TABLE pilot_transcripts;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("00017 Down is missing %q", want)
		}
	}
	for _, want := range []string{
		"DROP TABLE    IF EXISTS finding_asr_votes",
		"DROP TABLE    IF EXISTS pilot_transcripts",
	} {
		if !strings.Contains(resetSQL, want) {
			t.Errorf("resetSQL is missing %q (every migration-created object is reset)", want)
		}
	}
}

// TestRunnerArbiterYieldMigration pins 00018 (CONTRACT §1.4, §1.8): two
// additive, idempotent columns on runner_control — gpu-arbiter's own yield
// flag and its timestamp — under the 5s lock timeout, and nothing else.
func TestRunnerArbiterYieldMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00018_runner_arbiter_yield.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout = '5s';")
		a := strings.Index(part, "ALTER TABLE")
		if i < 0 || a < i {
			t.Errorf("%s: want SET LOCAL lock_timeout before any ALTER", name)
		}
		if n := strings.Count(part, "ALTER TABLE runner_control"); n != 2 || strings.Count(part, "ALTER TABLE") != n {
			t.Errorf("%s: want exactly two ALTERs, both on runner_control; got %q", name, part)
		}
	}
	for _, want := range []string{
		"ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS arbiter_yield BOOLEAN NOT NULL DEFAULT false;",
		"ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS arbiter_yield_at TIMESTAMPTZ;",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	for _, want := range []string{
		"ALTER TABLE runner_control DROP COLUMN IF EXISTS arbiter_yield_at;",
		"ALTER TABLE runner_control DROP COLUMN IF EXISTS arbiter_yield;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down lacks %q", want)
		}
	}
	for _, banned := range []string{"UPDATE ", "DELETE ", "phase"} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must be purely additive and leave phase alone; found %q", banned)
		}
	}
}

// TestFindingEventsDetailMigration pins 00019 (CONTRACT §2.17, §2.19): one
// nullable JSONB column on finding_events and its object CHECK, added NOT
// VALID (no scan under the exclusive lock), under the 5s lock timeout; no
// rewrite, no backfill, no trigger change. Down refuses to drop details
// unless earmark.allow_data_loss is on.
func TestFindingEventsDetailMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00019_finding_events_detail.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout = '5s';")
		a := strings.Index(part, "ALTER TABLE")
		if i < 0 || a < i {
			t.Errorf("%s: want SET LOCAL lock_timeout before any ALTER", name)
		}
	}
	for _, want := range []string{
		"ALTER TABLE finding_events ADD COLUMN detail JSONB;",
		"ALTER TABLE finding_events ADD CONSTRAINT finding_events_detail_object CHECK (detail IS NULL OR jsonb_typeof(detail) = 'object') NOT VALID;",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	if n := strings.Count(up, "ALTER TABLE"); n != 2 {
		t.Errorf("Up: want exactly two ALTERs, got %d: %q", n, up)
	}
	for _, banned := range []string{"UPDATE ", "DELETE ", "TRIGGER", "DEFAULT", "VALIDATE CONSTRAINT", "NOT NULL", "IF NOT EXISTS"} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must be purely additive and rewrite nothing; found %q", banned)
		}
	}
	for _, want := range []string{
		"current_setting('earmark.allow_data_loss', true)",
		"ALTER TABLE finding_events DROP CONSTRAINT IF EXISTS finding_events_detail_object;",
		"ALTER TABLE finding_events DROP COLUMN IF EXISTS detail;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down lacks %q", want)
		}
	}
}

// TestRunnerDesiredVersionSourceMigration pins 00021 (CONTRACT §1.4
// "Following the server version", §1.8): one additive, nullable, idempotent
// column on runner_control naming who set desired_runner_version, with its
// CHECK, under the 5s lock timeout — no default, no backfill, and nothing that
// touches updated_by (the follower's ownership marker is this column, never
// updated_by).
func TestRunnerDesiredVersionSourceMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00021_runner_desired_version_source.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout = '5s';")
		a := strings.Index(part, "ALTER TABLE")
		if i < 0 || a < i {
			t.Errorf("%s: want SET LOCAL lock_timeout before any ALTER", name)
		}
		if n := strings.Count(part, "ALTER TABLE"); n != 1 || strings.Count(part, "ALTER TABLE runner_control") != 1 {
			t.Errorf("%s: want exactly one ALTER, on runner_control; got %q", name, part)
		}
	}
	for _, want := range []string{
		"ALTER TABLE runner_control ADD COLUMN IF NOT EXISTS desired_runner_version_source TEXT",
		"CHECK (desired_runner_version_source IS NULL OR desired_runner_version_source IN ('operator', 'follow'));",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	if !strings.Contains(down, "ALTER TABLE runner_control DROP COLUMN IF EXISTS desired_runner_version_source;") {
		t.Errorf("Down lacks the DROP COLUMN: %q", down)
	}
	for _, banned := range []string{"UPDATE ", "DELETE ", "DEFAULT", "NOT NULL", "updated_by"} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must be purely additive; found %q", banned)
		}
	}
}

// TestRunnerReportsMigration pins 00022 (CONTRACT §1.8, §1.12): one new table
// with its reported_at index under the 5s lock timeout — no ALTER, no foreign
// key, no backfill, nothing locked but the new table — and DEBUG_DB_RESET
// drops it.
func TestRunnerReportsMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00022_runner_reports.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		if !strings.HasPrefix(part, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s: want SET LOCAL lock_timeout first; got %q", name, part)
		}
	}
	for _, want := range []string{
		"CREATE TABLE runner_reports (",
		"runner TEXT PRIMARY KEY CHECK (char_length(runner) BETWEEN 1 AND 200),",
		"gpu JSONB CHECK (gpu IS NULL OR jsonb_typeof(gpu) = 'object'),",
		"last_error JSONB CHECK (last_error IS NULL OR jsonb_typeof(last_error) = 'object'),",
		"log_tail JSONB NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(log_tail) = 'array'),",
		"reported_at TIMESTAMPTZ NOT NULL DEFAULT now()",
		"CREATE INDEX runner_reports_reported_at_idx ON runner_reports (reported_at DESC);",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	for _, banned := range []string{"ALTER ", "UPDATE ", "DELETE ", "INSERT ", "REFERENCES", "TRIGGER", "DROP "} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must only create the new table; found %q", banned)
		}
	}
	if !strings.Contains(down, "DROP TABLE IF EXISTS runner_reports;") {
		t.Errorf("Down lacks the DROP: %q", down)
	}
	if !strings.Contains(resetSQL, "DROP TABLE    IF EXISTS runner_reports      CASCADE;") {
		t.Error("resetSQL must drop runner_reports (every migration-created table is reset)")
	}
}

// TestPilotTextsMigration pins 00023 (CONTRACT §1.11): lock timeout, then
// transcripts, pilot_transcripts and finding_asr_votes locked ACCESS EXCLUSIVE
// in that order (DROP TABLE pilot_transcripts removes transcripts' RI
// triggers) before any DDL; pilot_texts keeps the ids, the scope CHECK, the
// unique key and the cascade from the production transcript; the votes get
// model_revision (and model_id) from their pilot row before it is dropped,
// and their foreign key moves to pilot_texts. Down refuses unless
// earmark.allow_data_loss is on, locks before the check, and restores 17's
// pilot_transcripts and foreign key; resetSQL drops pilot_texts.
func TestPilotTextsMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00023_pilot_texts.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	i := strings.Index(up, "SET LOCAL lock_timeout = '5s';")
	l := strings.Index(up, "LOCK TABLE transcripts, pilot_transcripts, finding_asr_votes IN ACCESS EXCLUSIVE MODE;")
	c := strings.Index(up, "CREATE ")
	if i < 0 || l < i || c < l {
		t.Error("Up: want lock_timeout, then LOCK transcripts, pilot_transcripts, finding_asr_votes, before any DDL")
	}
	steps := []string{
		"CREATE TABLE pilot_texts",
		"INSERT INTO pilot_texts (id, file_path, production_transcript_id, model_id, model_revision, scope, raw_text, created_at) " +
			"SELECT id, file_path, production_transcript_id, model_id, model_revision, scope, raw_text, created_at FROM pilot_transcripts;",
		"ALTER TABLE finding_asr_votes ADD COLUMN model_revision TEXT;",
		"SET model_id = p.model_id, model_revision = p.model_revision FROM pilot_transcripts p WHERE p.id = v.pilot_transcript_id;",
		"ALTER TABLE finding_asr_votes ALTER COLUMN model_revision SET NOT NULL;",
		"ALTER TABLE finding_asr_votes DROP CONSTRAINT finding_asr_votes_pilot_transcript_id_fkey;",
		"ALTER TABLE finding_asr_votes ADD CONSTRAINT finding_asr_votes_pilot_text_fkey FOREIGN KEY (pilot_transcript_id) REFERENCES pilot_texts (id) ON DELETE CASCADE;",
		"DROP TABLE pilot_transcripts;",
	}
	at := 0
	for _, want := range steps {
		n := strings.Index(up[at:], want)
		if n < 0 {
			t.Errorf("00023 Up is missing %q (or it is out of order)", want)
			continue
		}
		at += n + len(want)
	}
	for _, want := range []string{
		"id BIGINT PRIMARY KEY",
		"production_transcript_id UUID NOT NULL REFERENCES transcripts (id) ON DELETE CASCADE",
		"scope TEXT NOT NULL DEFAULT 'full' CONSTRAINT pilot_texts_scope_valid CHECK (scope IN ('full', 'findings'))",
		"raw_text TEXT NOT NULL",
		"created_at TIMESTAMPTZ NOT NULL DEFAULT now()",
		"CONSTRAINT pilot_texts_track_model_unique UNIQUE (file_path, model_id, model_revision, scope)",
		"CREATE INDEX pilot_texts_production_idx ON pilot_texts (production_transcript_id);",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("00023 Up is missing %q", want)
		}
	}
	if strings.Contains(up, "segments") || strings.Contains(up, "updated_at") {
		t.Error("00023 Up must not carry segments over, nor touch a vote's updated_at (the rung orders by it)")
	}
	lk := strings.Index(down, "LOCK TABLE transcripts, pilot_texts, finding_asr_votes IN ACCESS EXCLUSIVE MODE;")
	if dk := strings.Index(down, "DO $$"); lk < 0 || dk < lk {
		t.Error("00023 Down must lock its tables before the refusal check (no row may land between count and drop)")
	}
	for _, want := range []string{
		"SET LOCAL lock_timeout = '5s'",
		"refusing to roll back migration 23",
		"current_setting('earmark.allow_data_loss', true)",
		"DELETE FROM finding_asr_votes;",
		"CREATE TABLE pilot_transcripts",
		"CONSTRAINT pilot_transcripts_segments_array CHECK (jsonb_typeof(segments) = 'array')",
		"CONSTRAINT pilot_transcripts_track_model_unique UNIQUE (file_path, model_id, model_revision, scope)",
		"CREATE INDEX pilot_transcripts_production_idx ON pilot_transcripts (production_transcript_id);",
		"CREATE INDEX pilot_transcripts_model_idx ON pilot_transcripts (model_id, model_revision);",
		"ALTER TABLE finding_asr_votes ADD CONSTRAINT finding_asr_votes_pilot_transcript_id_fkey FOREIGN KEY (pilot_transcript_id) REFERENCES pilot_transcripts (id) ON DELETE CASCADE;",
		"ALTER TABLE finding_asr_votes DROP COLUMN model_revision;",
		"DROP TABLE pilot_texts;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("00023 Down is missing %q", want)
		}
	}
	if !strings.Contains(resetSQL, "DROP TABLE    IF EXISTS pilot_texts") {
		t.Error("resetSQL is missing pilot_texts (every migration-created object is reset)")
	}
}

// TestDropRunnerArbiterYieldMigration pins 00024: drop runner_control's two
// arbiter yield columns (00018) under the 5s lock timeout, idempotently, and
// nothing else; Down re-adds them exactly as 00018 Up did.
func TestDropRunnerArbiterYieldMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00024_drop_runner_arbiter_yield.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		i := strings.Index(part, "SET LOCAL lock_timeout = '5s';")
		a := strings.Index(part, "ALTER TABLE")
		if i < 0 || a < i {
			t.Errorf("%s: want SET LOCAL lock_timeout before any ALTER", name)
		}
		if n := strings.Count(part, "ALTER TABLE runner_control"); n != 2 || strings.Count(part, "ALTER TABLE") != n {
			t.Errorf("%s: want exactly two ALTERs, both on runner_control; got %q", name, part)
		}
	}
	upWant := []string{
		"ALTER TABLE runner_control DROP COLUMN IF EXISTS arbiter_yield_at;",
		"ALTER TABLE runner_control DROP COLUMN IF EXISTS arbiter_yield;",
	}
	for _, want := range upWant {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	if strings.Index(up, upWant[0]) > strings.Index(up, upWant[1]) {
		t.Error("Up must drop arbiter_yield_at before arbiter_yield")
	}
	// Down is 00018's Up, statement for statement.
	b18, err := migrationFiles.ReadFile("migrations/00018_runner_arbiter_yield.sql")
	if err != nil {
		t.Fatal(err)
	}
	up18, _, _ := strings.Cut(string(b18), "-- +goose Down")
	if want := norm(stripSQLComments(up18)); down != want {
		t.Errorf("Down = %q, want 00018 Up %q", down, want)
	}
	for _, banned := range []string{"UPDATE ", "DELETE ", "phase", "CASCADE"} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must only drop the two columns; found %q", banned)
		}
	}
}

// TestBookLexiconsMigration pins 00025 (CONTRACT §2.21): lock timeout, the
// four step-CHECK tables locked in their writers' order (then pipeline_events)
// before the CHECKs are widened to admit 'lexicon', the append-only
// book_lexicons table with its bounded terms, drop counts and indexes, the
// pipeline_events stage CHECK widened under its existing name with the partial
// failure index; Down refuses unless earmark.allow_data_loss is on, locks
// before the check, and narrows the CHECKs back; resetSQL drops the table and
// its trigger function.
func TestBookLexiconsMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00025_book_lexicons.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		if !strings.HasPrefix(part, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s: want SET LOCAL lock_timeout first; got %q", name, part[:min(80, len(part))])
		}
	}
	lock := strings.Index(up, "LOCK TABLE recipes, current_recipes, model_settings, model_setting_events, pipeline_events IN ACCESS EXCLUSIVE MODE;")
	alter := strings.Index(up, "ALTER TABLE")
	if lock < 0 || alter < lock {
		t.Error("Up must lock the five tables, in their writers' order, before any ALTER")
	}
	for _, want := range []string{
		"ADD CONSTRAINT recipes_step_valid CHECK (step IN ('asr','propose','decide','propagate','scan','format','embed','lexicon'));",
		"ADD CONSTRAINT current_recipes_step_valid CHECK (step IN ('asr','propose','decide','propagate','scan','format','embed','lexicon'));",
		"ADD CONSTRAINT model_settings_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed', 'lexicon'));",
		"ADD CONSTRAINT model_setting_events_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed', 'lexicon'));",
		"CREATE TABLE book_lexicons (",
		"recipe_id TEXT NOT NULL REFERENCES recipes (recipe_id),",
		"CONSTRAINT book_lexicons_term_count_valid CHECK (term_count BETWEEN 1 AND 500),",
		"CONSTRAINT book_lexicons_terms_array CHECK (jsonb_typeof(terms) = 'array' AND jsonb_array_length(terms) = term_count)",
		"CREATE INDEX book_lexicons_book_dir_idx ON book_lexicons (book_dir, id DESC);",
		"CREATE INDEX book_lexicons_asin_idx ON book_lexicons (asin, id DESC) WHERE asin IS NOT NULL;",
		"BEFORE UPDATE OR DELETE ON book_lexicons",
		"dropped_terms INTEGER NOT NULL DEFAULT 0 CONSTRAINT book_lexicons_dropped_terms_valid CHECK (dropped_terms >= 0),",
		"dropped_variants INTEGER NOT NULL DEFAULT 0 CONSTRAINT book_lexicons_dropped_variants_valid CHECK (dropped_variants >= 0),",
		"DROP CONSTRAINT pipeline_events_stage_check, ADD CONSTRAINT pipeline_events_stage_check CHECK (stage IN",
		"'runner_availability','lexicon'));",
		"CREATE INDEX pipeline_events_lexicon_idx ON pipeline_events ((detail ->> 'book_dir'), id DESC) WHERE stage = 'lexicon';",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	for _, banned := range []string{"UPDATE recipes", "DELETE FROM", "INSERT INTO"} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must not touch existing rows; found %q", banned)
		}
	}
	if lk, guard := strings.Index(down, "LOCK TABLE"), strings.Index(down, "earmark.allow_data_loss"); lk < 0 || guard < lk {
		t.Error("Down must lock its tables before the refusal check")
	}
	for _, want := range []string{
		"DROP TABLE book_lexicons;",
		"DELETE FROM recipes WHERE step = 'lexicon';",
		"DELETE FROM pipeline_events WHERE stage = 'lexicon';",
		"DROP INDEX pipeline_events_lexicon_idx;",
		"'heartbeat','runner_availability'));",
		"ADD CONSTRAINT recipes_step_valid CHECK (step IN ('asr','propose','decide','propagate','scan','format','embed'));",
		"ADD CONSTRAINT model_settings_step_valid CHECK (step IN ('propose', 'decide', 'scan', 'embed'));",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down lacks %q", want)
		}
	}
	if strings.Contains(down, "'lexicon'));") {
		t.Error("Down must narrow the pipeline_events stage CHECK back")
	}
	for _, want := range []string{"DROP TABLE    IF EXISTS book_lexicons       CASCADE;", "DROP FUNCTION IF EXISTS book_lexicons_append_only()"} {
		if !strings.Contains(resetSQL, want) {
			t.Errorf("resetSQL lacks %q (every migration-created object is reset)", want)
		}
	}
}

// TestLexiconCoverageMigration pins 00026 (CONTRACT §2.21 "Coverage"): lock
// timeout and book_lexicons locked before transcripts/transcript_archive, all before any ALTER;
// transcripts.lexicon_id with its foreign key; the archive column; no index
// and no scan under its ACCESS EXCLUSIVE (the index is 00027's); nothing else
// (25 owns the drop counts and the lexicon stage). Down refuses unless
// earmark.allow_data_loss is on, locks before the check, and drops both
// columns.
func TestLexiconCoverageMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00026_lexicon_coverage.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		if !strings.HasPrefix(part, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s: want SET LOCAL lock_timeout first; got %q", name, part[:min(80, len(part))])
		}
		lock := strings.Index(part, "LOCK TABLE book_lexicons IN SHARE ROW EXCLUSIVE MODE; LOCK TABLE transcripts, transcript_archive IN ACCESS EXCLUSIVE MODE;")
		if alter := strings.Index(part, "ALTER TABLE"); lock < 0 || alter < lock {
			t.Errorf("%s must lock book_lexicons, then transcripts and transcript_archive, before any ALTER", name)
		}
	}
	for _, want := range []string{
		"ADD COLUMN lexicon_id BIGINT CONSTRAINT transcripts_lexicon_id_fkey REFERENCES book_lexicons (id) ON DELETE SET NULL;",
		"ALTER TABLE transcript_archive ADD COLUMN lexicon_id BIGINT;",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	for _, banned := range []string{"CREATE INDEX", "UPDATE ", "DELETE FROM", "INSERT INTO", "pipeline_events", "dropped_", "DEFAULT"} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must only add the two nullable lexicon_id columns; found %q", banned)
		}
	}
	if lk, guard := strings.Index(down, "LOCK TABLE"), strings.Index(down, "earmark.allow_data_loss"); lk < 0 || guard < lk {
		t.Error("Down must lock its tables before the refusal check")
	}
	for _, want := range []string{
		"ALTER TABLE transcripts DROP COLUMN lexicon_id;",
		"ALTER TABLE transcript_archive DROP COLUMN lexicon_id;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down lacks %q", want)
		}
	}
}

// TestLexiconCoverageIndexMigration pins 00027: the coverage index, byte
// ordered for the one-book range, built under SHARE (reads continue), not
// under 00026's ACCESS EXCLUSIVE.
func TestLexiconCoverageIndexMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00027_transcripts_lexicon_coverage_idx.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	if want := "SET LOCAL lock_timeout = '5s'; LOCK TABLE transcripts IN SHARE MODE; " +
		`CREATE INDEX transcripts_lexicon_coverage_idx ON transcripts (file_path COLLATE "C", lexicon_id);`; up != want {
		t.Errorf("Up = %q\nwant %q", up, want)
	}
	if strings.Contains(up, "EXCLUSIVE") {
		t.Error("Up must not take an EXCLUSIVE lock: reads continue during the build")
	}
	if want := "SET LOCAL lock_timeout = '5s'; DROP INDEX transcripts_lexicon_coverage_idx;"; down != want {
		t.Errorf("Down = %q\nwant %q", down, want)
	}
}

// TestRunnerReportsAppliesLexiconsMigration pins 00028: one nullable column on
// runner_reports (catalogue-only), and a Down that drops it.
func TestRunnerReportsAppliesLexiconsMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00028_runner_reports_applies_lexicons.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	if want := "SET LOCAL lock_timeout = '5s'; ALTER TABLE runner_reports ADD COLUMN applies_lexicons BOOLEAN;"; up != want {
		t.Errorf("Up = %q\nwant %q", up, want)
	}
	if want := "SET LOCAL lock_timeout = '5s'; ALTER TABLE runner_reports DROP COLUMN applies_lexicons;"; down != want {
		t.Errorf("Down = %q\nwant %q", down, want)
	}
}

// TestRunMetricsASRGuardMigration pins 00029: one nullable JSONB column on
// run_metrics with a NOT VALID object CHECK (no scan under the lock), and a
// Down that refuses to drop stored outcomes without earmark.allow_data_loss.
func TestRunMetricsASRGuardMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00029_run_metrics_asr_guard.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	if want := "SET LOCAL lock_timeout = '5s'; ALTER TABLE run_metrics ADD COLUMN asr_guard JSONB; " +
		"ALTER TABLE run_metrics ADD CONSTRAINT run_metrics_asr_guard_object " +
		"CHECK (asr_guard IS NULL OR jsonb_typeof(asr_guard) = 'object') NOT VALID;"; up != want {
		t.Errorf("Up = %q\nwant %q", up, want)
	}
	for _, want := range []string{
		"LOCK TABLE run_metrics IN ACCESS EXCLUSIVE MODE;",
		"current_setting('earmark.allow_data_loss', true)",
		"ALTER TABLE run_metrics DROP COLUMN asr_guard;",
	} {
		if !strings.Contains(down, want) {
			t.Errorf("Down is missing %q:\n%s", want, down)
		}
	}
}

// TestTextSearchFoldMigration pins 00030: the search_fold() normal form and its
// trigram expression index, built under SHARE (search keeps reading) with no
// table rewrite, and the exact expression the search SQL folds with — an index
// on any other expression would never be used.
func TestTextSearchFoldMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00030_text_search_fold.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	if want := "SET LOCAL lock_timeout = '5s'; LOCK TABLE transcript_chunks IN SHARE MODE; " +
		"CREATE FUNCTION search_fold(t TEXT) RETURNS TEXT LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE " +
		"RETURN btrim(regexp_replace(lower(regexp_replace(t COLLATE \"und-x-icu\", '[''’‘ʼ]', '', 'g')), '[^[:alnum:]]+', ' ', 'g')); " +
		"CREATE INDEX transcript_chunks_text_fold_trgm_idx ON transcript_chunks USING gin (search_fold(text) gin_trgm_ops);"; up != want {
		t.Errorf("Up = %q\nwant %q", up, want)
	}
	if strings.Count(up, `COLLATE "und-x-icu"`) != 1 {
		t.Error(`search_fold must fold under COLLATE "und-x-icu": lower() and [:alnum:] otherwise follow LC_CTYPE (ASCII only under C)`)
	}
	for _, bad := range []string{"EXCLUSIVE", "ALTER TABLE", "STORED"} {
		if strings.Contains(up, bad) {
			t.Errorf("Up must not contain %q: no rewrite of transcript_chunks, reads continue during the build", bad)
		}
	}
	if want := "SET LOCAL lock_timeout = '5s'; DROP INDEX transcript_chunks_text_fold_trgm_idx; DROP FUNCTION search_fold(TEXT);"; down != want {
		t.Errorf("Down = %q\nwant %q", down, want)
	}
	if !strings.Contains(resetSQL, "DROP FUNCTION IF EXISTS search_fold(TEXT)") {
		t.Error("resetSQL must drop search_fold, or the re-migration's CREATE FUNCTION fails")
	}
}

// TestBenchMigration pins 00031 (docs/QUALITY_BENCH.md): two new tables under
// the 5s lock timeout — no ALTER, no foreign key, no backfill — a guarded
// Down, and DEBUG_DB_RESET drops both.
func TestBenchMigration(t *testing.T) {
	b, err := migrationFiles.ReadFile("migrations/00031_bench.sql")
	if err != nil {
		t.Fatal(err)
	}
	rawUp, rawDown, ok := strings.Cut(string(b), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up, down := norm(stripSQLComments(rawUp)), norm(stripSQLComments(rawDown))
	for name, part := range map[string]string{"Up": up, "Down": down} {
		if !strings.HasPrefix(part, "SET LOCAL lock_timeout = '5s';") {
			t.Errorf("%s: want SET LOCAL lock_timeout first; got %q", name, part)
		}
	}
	for _, want := range []string{
		"CREATE TABLE bench_queries (",
		"PRIMARY KEY (query_set, id)",
		"CHECK (type IN ('name', 'quote', 'paraphrase'))",
		"CREATE TABLE bench_runs (",
		"CHECK (verdict IN ('pass', 'regression', 'no_baseline'))",
		"CREATE INDEX bench_runs_baseline_idx ON bench_runs (query_set, id DESC) WHERE baseline;",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("Up lacks %q", want)
		}
	}
	for _, banned := range []string{"ALTER ", "UPDATE ", "DELETE ", "INSERT ", "REFERENCES", "TRIGGER", "DROP "} {
		if strings.Contains(up, banned) {
			t.Errorf("Up must only create the new tables; found %q", banned)
		}
	}
	if !strings.Contains(down, "earmark.allow_data_loss") || !strings.Contains(down, "DROP TABLE IF EXISTS bench_queries;") {
		t.Errorf("Down lacks the guard or the DROP: %q", down)
	}
	for _, tbl := range []string{"bench_runs", "bench_queries"} {
		if !strings.Contains(resetSQL, "DROP TABLE    IF EXISTS "+tbl) {
			t.Errorf("resetSQL must drop %s", tbl)
		}
	}
}
