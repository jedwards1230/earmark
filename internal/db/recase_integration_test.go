package db

import (
	"context"
	"strings"
	"testing"

	"github.com/jedwards1230/earmark/internal/patch"
)

// TestIntegrationApplyRecasesLowercaseCorrection: an all-lowercase correction
// applied to a cased chunk lands with the span's capitalisation (CONTRACT §2.17
// "Capitalisation") on every accept path — a decide --yes apply
// (ApplyDecisions), a reviewer's accept (SetPatchState, the MCP
// decide_transcript_correction tool) and a direct edit (InsertManualCorrection,
// create_transcript_correction). The overlaid chunk text and
// applied_after_text carry the capitals; suggested_correction and
// correction_key are untouched; a second rebuild is byte-identical. The
// overlay read carries issue_type to replay, so a name that gains a word is
// title-cased and a sentence opener that gains one keeps only its first capital.
func TestIntegrationApplyRecasesLowercaseCorrection(t *testing.T) {
	dbURL := newTestDatabase(t)
	d := integrationDB(t, dbURL)
	conn := connect(t, dbURL)
	ctx := context.Background()
	tID, path := seedTranscript(t, d)

	const source = "Their the Bene Jessarit trained her at Dermstrang with Creature's help."
	const want = "They are the Bene Gesserit trained her at Durm Strang with Kreacher's help."
	sha := patch.ChunkHash(source)
	emb := make([]float32, 768)
	chunk := Chunk{ID: ChunkUUID(tID, 0), TranscriptID: tID, FilePath: path, ChunkIndex: 0,
		StartSec: 0, EndSec: 10, Text: source, SourceText: source, Embedding: emb}
	if err := d.InsertChunks(ctx, []Chunk{chunk}); err != nil {
		t.Fatalf("insert chunk: %v", err)
	}

	propose := func(original, correction, issueType string) string {
		t.Helper()
		var id string
		if err := d.pool.QueryRow(ctx, `
			INSERT INTO transcript_findings (transcript_id, file_path, chunk_id, chunk_index,
			       start_sec, end_sec, original_text, issue_type, suggested_correction,
			       confidence, model, patch_state, anchor_offset, anchor_occurrence, chunk_text_sha256)
			VALUES ($1, $2, $3, 0, 0, 10, $4, $8, $5, 0.9, 'm', 'proposed', $6, 0, $7)
			RETURNING id`,
			tID, path, chunk.ID, original, correction, strings.Index(source, original), sha, issueType).Scan(&id); err != nil {
			t.Fatalf("seed finding: %v", err)
		}
		return id
	}
	keyOf := func(id string) (correction, key string) {
		t.Helper()
		if err := d.pool.QueryRow(ctx,
			`SELECT suggested_correction, correction_key FROM transcript_findings WHERE id = $1`, id,
		).Scan(&correction, &key); err != nil {
			t.Fatalf("read finding %s: %v", id, err)
		}
		return correction, key
	}

	// decide --yes: an apply decision moves the finding to accepted.
	byDecide := propose("Bene Jessarit", "bene gesserit", patch.IssueProperNoun)
	recipe := strings.Repeat("c3", 32)
	registerTestRecipe(t, conn, recipe, 1)
	if _, err := d.ApplyDecisions(ctx, recipe, []DecisionEvent{{
		FindingID: byDecide, RecipeID: recipe, Outcome: OutcomeApply,
		Reason: "lexicon_supported", ChunkTextSHA256: sha,
	}}); err != nil {
		t.Fatalf("apply decision: %v", err)
	}
	// Reviewers' accepts through the MCP tool: a name split in two, and a
	// sentence-opening misheard word split in two.
	byReviewer := propose("Dermstrang", "durm strang", patch.IssueProperNoun)
	byWord := propose("Their", "they are", "misheard_word")
	for _, id := range []string{byReviewer, byWord} {
		if err := d.SetPatchState(ctx, id, patch.StateProposed, patch.StateAccepted, "mcp:it"); err != nil {
			t.Fatalf("accept %s: %v", id, err)
		}
	}
	// A direct edit through create_transcript_correction.
	plan, err := patch.PlanDirectEdit(source, nil, patch.Patch{
		Anchor:     patch.Anchor{OriginalText: "Creature's", Offset: -1, Occurrence: -1},
		Correction: "kreacher's",
	})
	if err != nil {
		t.Fatalf("plan direct edit: %v", err)
	}
	byEdit, err := d.InsertManualCorrection(ctx, ManualCorrection{
		ChunkID: chunk.ID, OriginalText: "Creature's", Correction: "kreacher's",
		AnchorOffset: plan.Span.Start, AnchorOccurrence: plan.Occurrence, ChunkSHA256: plan.ChunkHash,
		IssueType: "misheard_proper_noun", DecidedBy: "agent",
	})
	if err != nil {
		t.Fatalf("manual correction: %v", err)
	}

	ids := []string{byDecide, byReviewer, byWord, byEdit}
	stored := map[string][2]string{}
	for _, id := range ids {
		c, k := keyOf(id)
		stored[id] = [2]string{c, k}
	}

	// The worker's rebuild: read the overlay, replay it onto the pristine
	// chunk, store the projection, record what landed.
	rebuild := func() string {
		t.Helper()
		rows, _, err := d.GetCorrectionOverlay(ctx, tID)
		if err != nil {
			t.Fatalf("overlay: %v", err)
		}
		overlay, unplaceable := BuildOverlay(rows)
		if len(unplaceable) != 0 {
			t.Fatalf("unplaceable: %v", unplaceable)
		}
		res := patch.Replay(source, overlay[0])
		if len(res.Stale) != 0 {
			t.Fatalf("stale: %+v", res.Stale)
		}
		c := chunk
		c.Text = res.Text
		if err := d.InsertChunks(ctx, []Chunk{c}); err != nil {
			t.Fatalf("store projection: %v", err)
		}
		recs := make([]AppliedFinding, len(res.Applied))
		for i, a := range res.Applied {
			recs[i] = AppliedFinding{ID: a.ID, Before: a.Before, After: a.After}
		}
		if err := d.MarkFindingsApplied(ctx, recs); err != nil {
			t.Fatalf("mark applied: %v", err)
		}
		got := readChunks(t, d, tID)
		if len(got) != 1 {
			t.Fatalf("want 1 chunk, got %d", len(got))
		}
		return got[0].text
	}

	first := rebuild()
	if first != want {
		t.Fatalf("overlaid chunk text = %q, want %q", first, want)
	}
	if again := rebuild(); again != first {
		t.Errorf("rebuild not byte-identical: %q vs %q", again, first)
	}

	for id, w := range map[string][2]string{
		byDecide:   {"Bene Jessarit", "Bene Gesserit"},
		byReviewer: {"Dermstrang", "Durm Strang"},
		byWord:     {"Their", "They are"},
		byEdit:     {"Creature's", "Kreacher's"},
	} {
		var state, before, after string
		if err := d.pool.QueryRow(ctx, `
			SELECT patch_state, applied_before_text, applied_after_text
			FROM transcript_findings WHERE id = $1`, id).Scan(&state, &before, &after); err != nil {
			t.Fatalf("read applied %s: %v", id, err)
		}
		if state != patch.StateApplied || before != w[0] || after != w[1] {
			t.Errorf("finding %s: state %q before %q after %q, want applied %q → %q", id, state, before, after, w[0], w[1])
		}
		if c, k := keyOf(id); c != stored[id][0] || k != stored[id][1] {
			t.Errorf("finding %s: suggested_correction/correction_key changed: %q/%q → %q/%q",
				id, stored[id][0], stored[id][1], c, k)
		}
	}
}
