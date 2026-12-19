package decide

// Postgres proof of the book-lexicon pass end to end: with the book's lexicon
// stored (book_lexicons, migration 25) and book_lexicon in the policy, a held
// correction toward a lexicon name is applied lexicon_supported by a dry run
// (writing no decision) and by --yes (evidence none, the match in
// finding_events.detail), while a held correction the lexicon does not
// support stays held. Skipped unless EARMARK_TEST_DATABASE_URL is set.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/lexmatch"
	"github.com/jedwards1230/earmark/internal/patch"
	"github.com/jedwards1230/earmark/internal/recipe"
)

const (
	lxT    = "00000000-0000-0000-0000-0000000007e1"
	lxText = "then lord juice rode out from the hall"
	lxF1   = "00000000-0000-0000-0000-0000000007f1"
	lxF2   = "00000000-0000-0000-0000-0000000007f2"
)

func seedLexicon(t *testing.T, d *db.DB, conn *pgx.Conn) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := conn.Exec(ctx, `
		INSERT INTO transcription_jobs (id, file_path, checksum, status) VALUES
		  ('00000000-0000-0000-0000-00000000070a', '/b/Worm/01.m4b', 'cs1', 'done');
		INSERT INTO transcripts (id, job_id, file_path, checksum, language, duration_seconds, segments, raw_text, model_name) VALUES
		  ('`+lxT+`', '00000000-0000-0000-0000-00000000070a', '/b/Worm/01.m4b', 'cs1', 'en', 6,
		   '[{"id":0,"start":0,"end":6,"text":"`+lxText+`","words":[]}]', 'x', 'parakeet');
		INSERT INTO transcript_chunks (id, transcript_id, file_path, chunk_index, start_sec, end_sec, text, source_text, embedding) VALUES
		  ('00000000-0000-0000-0000-0000000007c0', '`+lxT+`', '/b/Worm/01.m4b', 0, 0, 6, '`+lxText+`', '`+lxText+`', array_fill(0.1, ARRAY[768])::vector);`); err != nil {
		t.Fatal(err)
	}
	hash := patch.ChunkHash(lxText)
	for _, r := range []struct {
		id, orig, issue, repl string
	}{
		{lxF1, "juice", IssueMisheardProperNoun, "Juss"}, // the lexicon spells it → lifted
		{lxF2, "rode", IssueHomophone, "road"},           // not a lexicon word → stays held
	} {
		if _, err := conn.Exec(ctx, `
			INSERT INTO transcript_findings (id, transcript_id, file_path, chunk_index, start_sec, end_sec, original_text,
			       issue_type, suggested_correction, confidence, model, patch_state, origin, chunk_text_sha256,
			       anchor_offset, anchor_occurrence)
			VALUES ($1, $2, '/b/Worm/01.m4b', 0, 0, 6, $3, $4, $5, 0.9, 'judge-model', 'proposed', 'judge', $6, $7, -1)`,
			r.id, lxT, r.orig, r.issue, r.repl, hash, strings.Index(lxText, r.orig)); err != nil {
			t.Fatalf("seed %s: %v", r.id, err)
		}
	}
	l, err := d.InsertBookLexicon(ctx, recipe.Recipe{
		Step: recipe.StepLexicon, StepVersion: 2, CodeVersion: "test+it", ModelAlias: "m", ModelResolved: "m",
		PromptVersion: "lexicon@v1", PromptSHA256: strings.Repeat("ab", 32), Params: map[string]any{"provider": "litellm"},
	}, db.BookLexiconWrite{
		BookDir: "/b/Worm", Provider: "litellm", ModelAlias: "m", TermCount: 1, CreatedBy: "cli:test",
		Terms: json.RawMessage(`[{"term":"Lord Juss","kind":"character","aliases":["Juss"],"sounds_like":["lord just"],"confidence":0.9,"source":"knowledge"}]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return l.ID
}

func TestIntegrationLexiconLiftsHold(t *testing.T) {
	d, conn := integrationDB(t)
	ctx := context.Background()
	lexID := seedLexicon(t, d, conn)
	asker := &fakeAsker{p: func(string) (float64, error) { return 0.5, nil }}
	params := lexParams(DefaultLexiconApplyP)

	before := snapshot(t, conn)
	dry, err := DryRun(ctx, d, asker, RunOptions{Scope: db.DecideScope{Sample: 10, Seed: "q4"}, Concurrency: 2, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Reasons[ReasonLexiconSupported] != 1 || dry.Reasons[ReasonUncertain] != 1 {
		t.Fatalf("dry run reasons %v, want one lexicon_supported and one uncertain", dry.Reasons)
	}
	if l := dry.Lexicon; l == nil || l.WithLexicon != 1 || l.Checked != 2 || l.Lifted[ReasonUncertain] != 1 ||
		l.Verdicts[lexmatch.AddedNotLexicon] != 1 {
		t.Errorf("dry run lexicon stats %+v", dry.Lexicon)
	}
	after := snapshot(t, conn)
	for k, v := range before {
		if after[k] != v {
			t.Errorf("dry run changed %s", k)
		}
	}

	rep, err := Apply(ctx, d, asker, ApplyOptions{Concurrency: 2, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if w := rep.Write; w.Accepted != 1 || w.Held != 1 || w.Rejected != 0 {
		t.Fatalf("write %+v, want 1 accepted, 1 held", w)
	}
	if got := spellingReasons(t, conn, rep.RecipeID); got["f1"] != DecisionApply+"/"+ReasonLexiconSupported ||
		got["f2"] != DecisionHold+"/"+ReasonUncertain {
		t.Errorf("decisions %v", got)
	}
	var evidence string
	var raw []byte
	if err := conn.QueryRow(ctx, `SELECT evidence, detail FROM finding_events
		WHERE kind = 'decision' AND recipe_id = $1 AND finding_id = $2`, rep.RecipeID, lxF1).Scan(&evidence, &raw); err != nil {
		t.Fatal(err)
	}
	var dt lexiconDetail
	if err := json.Unmarshal(raw, &dt); err != nil {
		t.Fatalf("detail %s: %v", raw, err)
	}
	if evidence != EvidenceNone || dt.Rung != lexmatch.DetailRung || dt.Rule != lexmatch.RuleID || dt.LexiconID != lexID ||
		dt.PriorReason != ReasonUncertain || strings.Join(dt.Added, ",") != "juss" || strings.Join(dt.Removed, ",") != "juice" ||
		strings.Join(dt.Terms, ",") != "Lord Juss" {
		t.Errorf("evidence %q detail %+v", evidence, dt)
	}
	var rule string
	if err := conn.QueryRow(ctx, `SELECT params->>'lexicon_rule' FROM recipes WHERE recipe_id = $1`, rep.RecipeID).Scan(&rule); err != nil || rule != lexmatch.RuleID {
		t.Errorf("recipe lexicon_rule %q, %v", rule, err)
	}
	if s := findingStates(t, conn); !strings.HasPrefix(s["f1"], "accepted|") || !strings.HasPrefix(s["f2"], "proposed|") {
		t.Errorf("states %v", s)
	}
}
