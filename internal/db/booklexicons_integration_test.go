package db

// Postgres proofs for book_lexicons (booklexicons.go; CONTRACT §2.21,
// migration 24): the insert registers the lexicon recipe, the current read
// returns the newest row by book_dir and by asin, the table is append-only,
// its CHECKs bound the terms and the drop counts, and the widened step and
// pipeline_events stage CHECKs admit 'lexicon'.
// Skipped unless EARMARK_TEST_DATABASE_URL is set.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jedwards1230/earmark/internal/recipe"
)

func lexiconRecipe(model string) recipe.Recipe {
	return recipe.Recipe{
		Step: recipe.StepLexicon, StepVersion: 1, CodeVersion: "test+it",
		ModelAlias: model, ModelResolved: model, PromptVersion: "lexicon@v1", PromptSHA256: strings.Repeat("ab", 32),
		Params: map[string]any{"provider": "litellm", "max_terms": 150, "web_search": false},
	}
}

func TestIntegrationBookLexicons(t *testing.T) {
	d := integrationDB(t, newTestDatabase(t))
	ctx := context.Background()
	if _, err := d.pool.Exec(ctx, `
		INSERT INTO book_metadata (book_dir, title, asin) VALUES
		    ('/b/Worm', 'The Worm Ouroboros', 'B1'), ('/b/A', 'A', 'B2'), ('/b/B', 'B', 'B2'), ('/b/None', 'None', NULL)`); err != nil {
		t.Fatal(err)
	}

	// BookDirsForASIN: one, several (sorted), none.
	for asin, want := range map[string]string{"B1": "/b/Worm", "B2": "/b/A,/b/B", "B9": ""} {
		dirs, err := d.BookDirsForASIN(ctx, asin)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(dirs, ","); got != want {
			t.Errorf("BookDirsForASIN(%s) = %q, want %q", asin, got, want)
		}
	}

	if _, err := d.CurrentBookLexicon(ctx, "/b/Worm", ""); !errors.Is(err, ErrBookLexiconNotFound) {
		t.Fatalf("empty table: %v, want ErrBookLexiconNotFound", err)
	}

	terms := json.RawMessage(`[{"term":"Lord Juss","kind":"character","aliases":["Juss"],"sounds_like":["lord just"],"confidence":0.9,"source":"knowledge"}]`)
	first, err := d.InsertBookLexicon(ctx, lexiconRecipe("m1"), BookLexiconWrite{
		BookDir: "/b/Worm", ASIN: "B1", Provider: "litellm", ModelAlias: "m1", ModelResolved: "m1-2026",
		Terms: terms, TermCount: 1, CreatedBy: "cli:test",
	})
	if err != nil {
		t.Fatal(err)
	}
	two := json.RawMessage(`[{"term":"Demonland","kind":"place","aliases":[],"sounds_like":[],"confidence":1,"source":"web"},` +
		`{"term":"Witchland","kind":"place","aliases":[],"sounds_like":[],"confidence":1,"source":"web"}]`)
	second, err := d.InsertBookLexicon(ctx, lexiconRecipe("m2"), BookLexiconWrite{
		BookDir: "/b/Worm", ASIN: "B1", Provider: "litellm", ModelAlias: "m2", WebSearch: true,
		Terms: two, TermCount: 2, CreatedBy: "api", DroppedTerms: 3, DroppedVariants: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.ID <= first.ID || first.RecipeID == second.RecipeID {
		t.Errorf("ids %d then %d, recipes %s / %s", first.ID, second.ID, first.RecipeID, second.RecipeID)
	}

	for _, by := range [][2]string{{"/b/Worm", ""}, {"", "B1"}} {
		cur, err := d.CurrentBookLexicon(ctx, by[0], by[1])
		if err != nil {
			t.Fatal(err)
		}
		if cur.ID != second.ID || cur.TermCount != 2 || !cur.WebSearch || cur.ModelResolved != "" ||
			cur.PromptVersion != "lexicon@v1" || cur.RecipeID != second.RecipeID || cur.CreatedBy != "api" || cur.ASIN != "B1" ||
			cur.DroppedTerms != 3 || cur.DroppedVariants != 4 {
			t.Errorf("current by %v = %+v", by, cur)
		}
		var got []map[string]any
		if err := json.Unmarshal(cur.Terms, &got); err != nil || len(got) != 2 || got[0]["term"] != "Demonland" {
			t.Errorf("terms %s (%v)", cur.Terms, err)
		}
	}
	if _, err := d.CurrentBookLexicon(ctx, "/b/Worm", "B1"); err == nil {
		t.Error("both keys must be refused")
	}

	// The recipe was registered with its step.
	var step string
	if err := d.pool.QueryRow(ctx, `SELECT step FROM recipes WHERE recipe_id = $1`, second.RecipeID).Scan(&step); err != nil || step != "lexicon" {
		t.Errorf("recipe step %q (%v)", step, err)
	}

	// Append-only.
	if _, err := d.pool.Exec(ctx, `UPDATE book_lexicons SET created_by = 'x'`); err == nil {
		t.Error("UPDATE must be refused")
	}
	if _, err := d.pool.Exec(ctx, `DELETE FROM book_lexicons`); err == nil {
		t.Error("DELETE must be refused")
	}

	// CHECKs: term_count must match the array; an object is not a term list.
	for name, sql := range map[string]string{
		"count mismatch": `INSERT INTO book_lexicons (book_dir, recipe_id, provider, model_alias, web_search, terms, term_count, created_by)
			VALUES ('/b/Worm', $1, 'litellm', 'm', false, '[{}]', 2, 'x')`,
		"not an array": `INSERT INTO book_lexicons (book_dir, recipe_id, provider, model_alias, web_search, terms, term_count, created_by)
			VALUES ('/b/Worm', $1, 'litellm', 'm', false, '{}', 1, 'x')`,
		"zero terms": `INSERT INTO book_lexicons (book_dir, recipe_id, provider, model_alias, web_search, terms, term_count, created_by)
			VALUES ('/b/Worm', $1, 'litellm', 'm', false, '[]', 0, 'x')`,
		"bad provider": `INSERT INTO book_lexicons (book_dir, recipe_id, provider, model_alias, web_search, terms, term_count, created_by)
			VALUES ('/b/Worm', $1, 'Lite LLM', 'm', false, '[{}]', 1, 'x')`,
		"negative drops": `INSERT INTO book_lexicons (book_dir, recipe_id, provider, model_alias, web_search, terms, term_count, created_by, dropped_terms)
			VALUES ('/b/Worm', $1, 'litellm', 'm', false, '[{}]', 1, 'x', -1)`,
	} {
		if _, err := d.pool.Exec(ctx, sql, second.RecipeID); err == nil {
			t.Errorf("%s: insert must be refused", name)
		}
	}

	// The Go-side guard refuses a non-lexicon recipe before any write.
	r := lexiconRecipe("m3")
	r.Step = recipe.StepPropose
	if _, err := d.InsertBookLexicon(ctx, r, BookLexiconWrite{BookDir: "/b/Worm", Provider: "litellm", ModelAlias: "m",
		Terms: terms, TermCount: 1, CreatedBy: "x"}); err == nil {
		t.Error("a propose recipe must be refused")
	}

	// The widened CHECKs: a lexicon model setting can be stored.
	if _, err := d.pool.Exec(ctx, `INSERT INTO model_settings (step, endpoint_id, model, updated_by) VALUES ('lexicon', 'lex', 'm', 'cli:test')`); err != nil {
		t.Errorf("model_settings refuses step lexicon: %v", err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO current_recipes (step, recipe_id) VALUES ('lexicon', $1)`, second.RecipeID); err != nil {
		t.Errorf("current_recipes refuses step lexicon: %v", err)
	}
	// A failed generation's event (lexicon.FailureEvent's shape).
	if err := d.AppendEvent(ctx, PipelineEvent{Stage: StageLexicon, Event: EventError, RunnerHost: "api", Reason: "invalid_reply",
		Detail: map[string]any{"book_dir": "/b/Worm", "error_class": "invalid_reply"}}); err != nil {
		t.Errorf("pipeline_events refuses stage lexicon: %v", err)
	}
	if n := countRowsPool(t, d, `SELECT count(*) FROM pg_indexes WHERE indexname = 'pipeline_events_lexicon_idx'`); n != 1 {
		t.Error("pipeline_events_lexicon_idx is missing")
	}
}

// TestIntegrationBookLexiconsDown: rolling migration 24 back refuses while a
// lexicon exists, until the session opts in; the opted-in Down removes the
// table and the lexicon rows and narrows the CHECKs; Up applies again.
func TestIntegrationBookLexiconsDown(t *testing.T) {
	ctx := context.Background()
	dbURL := newTestDatabase(t)
	d := integrationDB(t, dbURL)
	if _, err := d.InsertBookLexicon(ctx, lexiconRecipe("m"), BookLexiconWrite{
		BookDir: "/b/Worm", Provider: "litellm", ModelAlias: "m",
		Terms: json.RawMessage(`[{"term":"Juss"}]`), TermCount: 1, CreatedBy: "x",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO model_settings (step, endpoint_id, model, updated_by) VALUES ('lexicon', 'lex', 'm', 'x')`); err != nil {
		t.Fatal(err)
	}
	// A lexicon event (deleted by an opted-in Down) and a propose one (kept,
	// so the append-only trigger has a row to refuse afterwards).
	if _, err := d.pool.Exec(ctx, `INSERT INTO model_setting_events (step, action, new_value, actor)
		VALUES ('lexicon', 'set', '{}', 'x'), ('propose', 'set', '{}', 'x')`); err != nil {
		t.Fatal(err)
	}
	if err := d.AppendEvent(ctx, PipelineEvent{Stage: StageLexicon, Event: EventError, Reason: "timeout",
		Detail: map[string]any{"book_dir": "/b/Worm"}}); err != nil {
		t.Fatal(err)
	}
	_, err := providerFor(t, dbURL).DownTo(ctx, 23)
	if err == nil || !strings.Contains(err.Error(), "refusing to roll back migration 24") {
		t.Fatalf("Down with a lexicon stored: err = %v, want a refusal", err)
	}
	if v := gooseVersion(t, dbURL); v != 24 {
		t.Errorf("goose version %d after a refused Down, want 24", v)
	}
	conn := connect(t, dbURL)
	var name string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `ALTER DATABASE `+pgx.Identifier{name}.Sanitize()+` SET earmark.allow_data_loss = 'on'`); err != nil {
		t.Fatal(err)
	}
	if _, err := providerFor(t, dbURL).DownTo(ctx, 23); err != nil {
		t.Fatalf("Down with earmark.allow_data_loss = on: %v", err)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'book_lexicons'`); n != 0 {
		t.Error("the opted-in Down kept book_lexicons")
	}
	for _, q := range []string{
		`SELECT count(*) FROM recipes WHERE step = 'lexicon'`,
		`SELECT count(*) FROM model_settings WHERE step = 'lexicon'`,
		`SELECT count(*) FROM model_setting_events WHERE step = 'lexicon'`,
		`SELECT count(*) FROM pipeline_events WHERE stage = 'lexicon'`,
	} {
		if n := countRows(t, conn, q); n != 0 {
			t.Errorf("%s = %d after Down", q, n)
		}
	}
	if _, err := conn.Exec(ctx, `INSERT INTO model_settings (step, endpoint_id, model, updated_by) VALUES ('lexicon', 'lex', 'm', 'x')`); err == nil {
		t.Error("the narrowed CHECK must refuse step lexicon")
	}
	if _, err := conn.Exec(ctx, `INSERT INTO pipeline_events (stage, event) VALUES ('lexicon', 'error')`); err == nil {
		t.Error("the narrowed stage CHECK must refuse stage lexicon")
	}
	if n := countRows(t, conn, `SELECT count(*) FROM model_setting_events WHERE step = 'propose'`); n != 1 {
		t.Errorf("%d propose events after Down, want the one kept", n)
	}
	if _, err := conn.Exec(ctx, `UPDATE model_setting_events SET actor = 'y'`); err == nil {
		t.Error("the append-only trigger must be enabled again after Down")
	}
	if _, err := providerFor(t, dbURL).UpTo(ctx, 24); err != nil {
		t.Fatalf("Up after an opted-in Down: %v", err)
	}
}
