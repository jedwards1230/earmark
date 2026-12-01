package db

// Postgres proof of the cache-hit body prune (CONTRACT §1.9 "Pruning cache-hit
// bodies", `earmark prune-fn-calls`): the preview writes nothing, the apply
// overwrites only the eligible hit rows, the cache still serves the source's
// output, every metadata aggregate is unchanged, and a re-run updates nothing.
// Skipped unless EARMARK_TEST_DATABASE_URL is set.

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jedwards1230/earmark/internal/recipe"
)

// fnCallsFingerprint hashes the fn_calls rows not in except: the metadata
// (all columns but the bodies) and, separately, the bodies.
func fnCallsFingerprint(t *testing.T, d *DB, except ...int64) (meta, bodies string) {
	t.Helper()
	if except == nil {
		except = []int64{}
	}
	if err := d.pool.QueryRow(context.Background(), `
		SELECT md5(string_agg(format('%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%s',
		                             id, fn, prompt_version, prompt_sha256, model_alias, model_resolved,
		                             model_revision, recipe_id, input_sha256, error_class, latency_ms,
		                             input_tokens, output_tokens, cost_usd, cache_hit, cached_from,
		                             created_at), ',' ORDER BY id)),
		       md5(string_agg(format('%s|%s|%s', id, input, output), ',' ORDER BY id))
		  FROM fn_calls
		 WHERE NOT (id = ANY($1))`, except).Scan(&meta, &bodies); err != nil {
		t.Fatalf("fingerprint fn_calls: %v", err)
	}
	return meta, bodies
}

func TestIntegrationPruneFnCalls(t *testing.T) {
	ctx := context.Background()
	d := integrationDB(t, newTestDatabase(t))
	if _, err := d.pool.Exec(ctx, modelsSeedSQL); err != nil {
		t.Fatal(err)
	}
	dec := recipe.Recipe{Step: recipe.StepDecide, StepVersion: 1, CodeVersion: "test", ModelAlias: "jev-1.13.0",
		ModelResolved: "jev-1.13.0", PromptVersion: "should_apply@v1", PromptSHA256: "5e1ec7",
		Params: map[string]any{"fn": "should_apply"}}
	if err := d.SetCurrentRecipes(ctx, dec); err != nil {
		t.Fatal(err)
	}
	decID, _ := dec.ID()

	const old, recent = 48 * time.Hour, time.Hour
	age := func(id int64, ago time.Duration) {
		t.Helper()
		if _, err := d.pool.Exec(ctx, `UPDATE fn_calls SET created_at = now() - $2 * interval '1 second' WHERE id = $1`,
			id, int(ago.Seconds())); err != nil {
			t.Fatal(err)
		}
	}
	// call logs one row through the real writer (InsertFnCall).
	call := func(fn, key, errClass string, output string, ago time.Duration, from *int64) int64 {
		t.Helper()
		c := FnCall{Fn: fn, PromptVersion: fn + "@v1", PromptSHA256: "5e1ec7", ModelAlias: "jev-1.13.0",
			ModelResolved: "typesafe/jev-1.13.0", RecipeID: decID, InputSHA256: hexSHA(fn + key),
			Input: json.RawMessage(fmt.Sprintf(`{"prompt":%q}`, key)), ErrorClass: errClass,
			CacheHit: from != nil, CachedFrom: from}
		if output != "" {
			c.Output = json.RawMessage(output)
		}
		id, ok, err := d.InsertFnCall(ctx, c)
		if err != nil || !ok {
			t.Fatalf("insert %s/%s: %v, %v", fn, key, ok, err)
		}
		age(id, ago)
		return id
	}

	srcA := call("should_apply", "a", "", `{"noul":0.91}`, old+time.Hour, nil)
	hitA1 := call("should_apply", "a", "", `{"noul":0.91}`, old, &srcA)          // eligible
	hitA2 := call("should_apply", "a", "", `{"noul":0.91}`, old, &srcA)          // eligible
	hitNew := call("should_apply", "a", "", `{"noul":0.91}`, recent, &srcA)      // too new
	hitErr := call("should_apply", "a", "timeout", `{"noul":0.91}`, old, &srcA)  // an errored hit: never touched
	errRow := call("should_apply", "e", "429", "", old, nil)                     // error row
	lone := call("should_apply", "l", "", `{"noul":0.2}`, old, nil)              // non-hit, no hits
	srcJ := call("judge_chunk", "j", "", `{"content":"[]"}`, old+time.Hour, nil) // another fn
	hitJ := call("judge_chunk", "j", "", `{"content":"[]"}`, old, &srcJ)         // eligible
	// A source with no output (outside what the writer allows, but the rule
	// must not trust that): its hit keeps its own copy.
	var srcN int64
	if err := d.pool.QueryRow(ctx, `
		INSERT INTO fn_calls (fn, prompt_version, prompt_sha256, model_alias, input_sha256, input, created_at)
		VALUES ('should_apply', 'should_apply@v1', '5e1ec7', 'jev-1.13.0', $1, '{"prompt":"n"}', now() - interval '3 days')
		RETURNING id`, hexSHA("should_applyn")).Scan(&srcN); err != nil {
		t.Fatal(err)
	}
	hitN := call("should_apply", "n", "", `{"noul":0.5}`, old, &srcN)
	// Hits whose bodies differ from their source's (the schema allows it): the
	// marker would claim a body the source does not hold, so they keep theirs.
	hitDiffOut := call("should_apply", "a", "", `{"noul":0.5}`, old, &srcA)
	hitDiffIn := call("should_apply", "a-other", "", `{"noul":0.91}`, old, &srcA)

	// A chunk_scan row citing a hit row: the foreign key keeps resolving.
	if _, err := d.pool.Exec(ctx, `
		INSERT INTO chunk_scan (transcript_id, chunk_index, chunk_text_sha256, recipe_id, fn_call_id, p_needs_fix,
		                        quality, p_boilerplate, p_garbled, p_dialogue, issue_type, issue_probs)
		VALUES ('00000000-0000-0000-0000-0000000000d1', 0, $1, $3, $2, 0.1, 4, 0, 0, 0, 'none', '{}')`,
		hexSHA("chunk"), hitA1, decID); err != nil {
		t.Fatal(err)
	}

	activityBefore, err := d.FnRoleActivity(ctx)
	if err != nil || len(activityBefore) != 1 {
		t.Fatalf("FnRoleActivity before = %+v, %v", activityBefore, err)
	}
	decideBefore, err := d.DecideScorecard(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	proposeBefore, err := d.RecipeScorecard(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	metaBefore, bodiesBefore := fnCallsFingerprint(t, d)
	// The bodies of every row the prune must not touch.
	_, keptBodiesBefore := fnCallsFingerprint(t, d, hitA1, hitA2, hitJ)

	// Dry run: measures, writes nothing.
	scope, err := d.MeasureFnCallPrune(ctx, 24*time.Hour)
	if err != nil {
		t.Fatalf("MeasureFnCallPrune: %v", err)
	}
	if scope.Rows() != 3 || len(scope.ByFn) != 2 ||
		scope.ByFn[0].Fn != "judge_chunk" || scope.ByFn[0].Rows != 1 ||
		scope.ByFn[1].Fn != "should_apply" || scope.ByFn[1].Rows != 2 {
		t.Fatalf("scope = %+v, want judge_chunk 1 + should_apply 2", scope.ByFn)
	}
	if scope.MinID() != hitA1 || scope.MaxID() != hitJ || scope.CeilingID < hitN || scope.Bytes() <= 0 || scope.TableBytes <= 0 {
		t.Errorf("scope ids %d–%d (ceiling %d), bytes %d, table %d; want %d–%d", scope.MinID(), scope.MaxID(),
			scope.CeilingID, scope.Bytes(), scope.TableBytes, hitA1, hitJ)
	}
	if m, b := fnCallsFingerprint(t, d); m != metaBefore || b != bodiesBefore {
		t.Fatal("the dry run wrote to fn_calls")
	}

	// Apply, in windows of two ids, then VACUUM outside any transaction.
	var total FnCallPruneBatch
	for lo := scope.MinID() - 1; lo < scope.MaxID(); lo += 2 {
		b, err := d.PruneFnCallBodies(ctx, scope.Cutoff, lo, min(lo+2, scope.MaxID()))
		if err != nil {
			t.Fatalf("PruneFnCallBodies (%d, …]: %v", lo, err)
		}
		total.Rows += b.Rows
		total.BytesBefore += b.BytesBefore
		total.BytesAfter += b.BytesAfter
	}
	if total.Rows != 3 || total.BytesBefore != scope.Bytes() || total.BytesAfter <= 0 {
		t.Errorf("applied %+v, want 3 rows and %d bytes before", total, scope.Bytes())
	}
	if err := d.VacuumFnCalls(ctx); err != nil {
		t.Fatalf("VacuumFnCalls: %v", err)
	}

	pruned := map[int64]bool{hitA1: true, hitA2: true, hitJ: true}
	for _, id := range []int64{srcA, hitA1, hitA2, hitNew, hitErr, errRow, lone, srcJ, hitJ, srcN, hitN, hitDiffOut, hitDiffIn} {
		var isMarker bool
		if err := d.pool.QueryRow(ctx, `
			SELECT input = $2::jsonb AND output IS NOT DISTINCT FROM $2::jsonb FROM fn_calls WHERE id = $1`,
			id, FnCallPrunedMarker).Scan(&isMarker); err != nil {
			t.Fatal(err)
		}
		if isMarker != pruned[id] {
			t.Errorf("row %d: marker = %v, want %v", id, isMarker, pruned[id])
		}
	}

	// The cache still serves the source's own output.
	got, hit, err := d.LookupFnCache(ctx, FnCacheKey{Fn: "should_apply", PromptSHA256: "5e1ec7",
		ModelAlias: "jev-1.13.0", InputSHA256: hexSHA("should_applya")}, "")
	if err != nil || !hit || got.ID != srcA {
		t.Fatalf("lookup after prune = %+v, %v, %v; want row %d", got, hit, err, srcA)
	}
	var out map[string]float64
	if err := json.Unmarshal(got.Output, &out); err != nil || out["noul"] != 0.91 {
		t.Errorf("served output = %s, %v", got.Output, err)
	}

	// Metadata, and every aggregate over it, unchanged; the citing row resolves.
	if m, _ := fnCallsFingerprint(t, d); m != metaBefore {
		t.Error("the prune changed fn_calls metadata")
	}
	if _, b := fnCallsFingerprint(t, d, hitA1, hitA2, hitJ); b != keptBodiesBefore {
		t.Error("the prune changed the bodies of a row that was not eligible")
	}
	if a, err := d.FnRoleActivity(ctx); err != nil || !reflect.DeepEqual(a, activityBefore) {
		t.Errorf("FnRoleActivity = %+v, %v; want %+v", a, err, activityBefore)
	}
	if s, err := d.DecideScorecard(ctx, time.Time{}); err != nil || !reflect.DeepEqual(s, decideBefore) {
		t.Errorf("DecideScorecard changed: %+v, %v", s, err)
	}
	if s, err := d.RecipeScorecard(ctx, time.Time{}); err != nil || !reflect.DeepEqual(s, proposeBefore) {
		t.Errorf("RecipeScorecard changed: %+v, %v", s, err)
	}
	var cites int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM chunk_scan s JOIN fn_calls c ON c.id = s.fn_call_id WHERE c.id = $1`,
		hitA1).Scan(&cites); err != nil || cites != 1 {
		t.Errorf("chunk_scan citing the pruned row = %d, %v", cites, err)
	}

	// Re-run: nothing left in scope, and a full-range window updates nothing.
	again, err := d.MeasureFnCallPrune(ctx, 24*time.Hour)
	if err != nil || again.Rows() != 0 {
		t.Fatalf("re-run scope = %+v, %v; want empty", again.ByFn, err)
	}
	if b, err := d.PruneFnCallBodies(ctx, again.Cutoff, 0, again.CeilingID); err != nil || b.Rows != 0 {
		t.Errorf("re-run update = %+v, %v; want 0 rows", b, err)
	}
	// --older-than 0 reaches the recent hit too, and nothing else.
	now, err := d.MeasureFnCallPrune(ctx, 0)
	if err != nil || now.Rows() != 1 || now.MinID() != hitNew {
		t.Errorf("older-than 0 scope = %+v, %v; want only row %d", now.ByFn, err, hitNew)
	}
}

// TestIntegrationVacuumFnCallsLockTimeout: the VACUUM gives up after its
// lock_timeout instead of queueing behind a conflicting lock, and its
// session-level timeout never leaks into a pooled connection.
func TestIntegrationVacuumFnCallsLockTimeout(t *testing.T) {
	ctx := context.Background()
	dbURL := newTestDatabase(t)
	d := integrationDB(t, dbURL)

	assertNoLeak := func() {
		t.Helper()
		idle := d.pool.AcquireAllIdle(ctx)
		defer func() {
			for _, c := range idle {
				c.Release()
			}
		}()
		for _, c := range idle {
			var v string
			if err := c.QueryRow(ctx, `SHOW lock_timeout`).Scan(&v); err != nil || v != "0" {
				t.Errorf("pooled session lock_timeout = %q, %v; want 0", v, err)
			}
		}
	}

	if err := d.VacuumFnCalls(ctx); err != nil {
		t.Fatalf("VacuumFnCalls: %v", err)
	}
	assertNoLeak()

	// Hold SHARE UPDATE EXCLUSIVE — what a concurrent VACUUM or some DDL holds.
	holder := connect(t, dbURL)
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE fn_calls IN SHARE UPDATE EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = d.VacuumFnCalls(ctx)
	if err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("VacuumFnCalls behind a lock = %v, want a lock timeout", err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("gave up after %s, want ~5s", took)
	}
	assertNoLeak()
}
