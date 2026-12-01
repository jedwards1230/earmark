package db

// Postgres proofs for migration 00023 (pilot_transcripts → pilot_texts,
// CONTRACT §1.11). Skipped unless EARMARK_TEST_DATABASE_URL; see
// migrate_integration_test.go.

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jedwards1230/earmark/internal/config"
)

// The reads as they were before 00023, verbatim: spellingPilotSQL and the
// audio-vote rung's two statements, which joined pilot_transcripts for the
// vote's (model_id, model_revision). The migration test runs them at version
// 19 and compares their answers with the current code's at 23.
const legacySpellingPilotSQL = `
	SELECT p.model_id, p.raw_text
	  FROM pilot_transcripts p
	 WHERE p.id IN (
	        SELECT DISTINCT ON (q.file_path, q.model_id) q.id
	          FROM pilot_transcripts q
	         WHERE q.file_path LIKE $1 ESCAPE '\'
	           AND q.file_path NOT LIKE $3 ESCAPE '\'
	           AND q.scope = 'full'
	         ORDER BY q.file_path, q.model_id, q.created_at DESC, q.id DESC)
	 ORDER BY p.id
	 LIMIT $2`

const legacyCurrentVoteWhere = `v.detail->>'rule' = $R
	   AND v.chunk_text_sha256 = f.chunk_text_sha256
	   AND (p.model_id, p.model_revision) IN (SELECT * FROM unnest($I::text[], $V::text[]))`

func legacyVoteWhere(rule, ids, revs string) string {
	return strings.NewReplacer("$R", rule, "$I", ids, "$V", revs).Replace(legacyCurrentVoteWhere)
}

var legacyAudioVoteWorkSQL = `
	SELECT f.id::text, ld.id
	  FROM transcript_findings f
	  JOIN LATERAL (
	        SELECT e.id, e.recipe_id, e.outcome, e.reason, e.p, e.related_finding_id
	          FROM finding_events e
	         WHERE e.finding_id = f.id AND e.kind = 'decision'
	           AND NOT EXISTS (SELECT 1 FROM finding_events r
	                            WHERE r.kind = 'revoke' AND r.revokes_event_id = e.id)
	         ORDER BY e.id DESC
	         LIMIT 1) ld ON ld.outcome = 'hold'
	 WHERE f.origin = 'judge'
	   AND f.patch_state = 'proposed'
	   AND f.transcript_id IS NOT NULL
	   AND f.chunk_index IS NOT NULL
	   AND f.anchor_offset IS NOT NULL
	   AND f.chunk_text_sha256 IS NOT NULL
	   AND EXISTS (SELECT 1 FROM finding_asr_votes v
	                 JOIN pilot_transcripts p ON p.id = v.pilot_transcript_id
	                WHERE v.finding_id = f.id
	                  AND ` + legacyVoteWhere("$1", "$2", "$3") + `)
	 ORDER BY f.id
	 LIMIT $4`

var legacyCurrentASRVotesSQL = `
	SELECT DISTINCT ON (v.finding_id, p.model_id, p.model_revision)
	       v.finding_id::text, v.id, p.model_id, p.model_revision, v.pilot_transcript_id, v.vote, v.updated_at
	  FROM finding_asr_votes v
	  JOIN pilot_transcripts p ON p.id = v.pilot_transcript_id
	  JOIN transcript_findings f ON f.id = v.finding_id
	 WHERE v.finding_id = ANY($1::uuid[])
	   AND ` + legacyVoteWhere("$2", "$3", "$4") + `
	 ORDER BY v.finding_id, p.model_id, p.model_revision, v.updated_at DESC, v.id DESC`

const ptRule = "asr_vote@v2"

var ptModels = []config.AudioVoteModel{{ModelID: "granite", Revision: "g2"}, {ModelID: "canary", Revision: "c1"}}

func ptModelArrays() (ids, revs []string) { return AudioVoteScope{Models: ptModels}.modelArrays() }

func fmtVote(fid string, v ASRVote) string {
	return fmt.Sprintf("%s vote=%d %s@%s pilot=%d %s %s", fid, v.VoteID, v.ModelID, v.ModelRevision,
		v.PilotTranscriptID, v.Vote, v.UpdatedAt.UTC().Format(time.RFC3339Nano))
}

// pilotReads is what the decide step reads from the pilot tables: the
// spelling pass's text per book dir, the audio-vote work list (finding and
// hold event) and the current votes.
type pilotReads struct {
	texts map[string][]string
	work  []string
	votes []string
}

func legacyPilotReads(t *testing.T, conn *pgx.Conn, dirs, findings []string) pilotReads {
	t.Helper()
	ctx := context.Background()
	out := pilotReads{texts: map[string][]string{}}
	for _, dir := range dirs {
		rows, err := conn.Query(ctx, legacySpellingPilotSQL, bookPathPattern(dir), MaxSpellingPilotRows+1, subDirPattern(dir))
		if err != nil {
			t.Fatal(err)
		}
		var m, s string
		if _, err := pgx.ForEachRow(rows, []any{&m, &s}, func() error {
			out.texts[dir] = append(out.texts[dir], m+"\x00"+s)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ids, revs := ptModelArrays()
	rows, err := conn.Query(ctx, legacyAudioVoteWorkSQL, ptRule, ids, revs, MaxDecideWorkPage)
	if err != nil {
		t.Fatal(err)
	}
	var fid string
	var ev int64
	if _, err := pgx.ForEachRow(rows, []any{&fid, &ev}, func() error {
		out.work = append(out.work, fmt.Sprintf("%s hold=%d", fid, ev))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rows, err = conn.Query(ctx, legacyCurrentASRVotesSQL, findings, ptRule, ids, revs)
	if err != nil {
		t.Fatal(err)
	}
	var v ASRVote
	if _, err := pgx.ForEachRow(rows, []any{&fid, &v.VoteID, &v.ModelID, &v.ModelRevision, &v.PilotTranscriptID, &v.Vote, &v.UpdatedAt},
		func() error {
			out.votes = append(out.votes, fmtVote(fid, v))
			return nil
		}); err != nil {
		t.Fatal(err)
	}
	return out
}

func currentPilotReads(t *testing.T, d *DB, dirs, findings []string) pilotReads {
	t.Helper()
	ctx := context.Background()
	out := pilotReads{texts: map[string][]string{}}
	for _, dir := range dirs {
		if err := d.StreamPilotText(ctx, dir, func(m, s string) error {
			out.texts[dir] = append(out.texts[dir], m+"\x00"+s)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	work, err := d.AudioVoteWork(ctx, AudioVoteScope{Rule: ptRule, Models: ptModels, Limit: MaxDecideWorkPage})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range work {
		out.work = append(out.work, fmt.Sprintf("%s hold=%d", f.ID, f.HoldEventID))
	}
	votes, err := d.CurrentASRVotes(ctx, findings, ptRule, ptModels)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(votes))
	for k := range votes {
		keys = append(keys, k)
	}
	slices.Sort(keys) // the legacy statement's v.finding_id order (lowercase uuid text sorts as uuid)
	for _, k := range keys {
		for _, v := range votes[k] {
			out.votes = append(out.votes, fmtVote(k, v))
		}
	}
	return out
}

func sameStrings(t *testing.T, what string, before, after []string) {
	t.Helper()
	if !slices.Equal(before, after) {
		t.Errorf("%s changed across 00023:\n before %q\n after  %q", what, before, after)
	}
}

// seedPilotAt19 writes, on a schema at version 19, the pilot rows of two
// books, a sub-directory book and another book, and votes on three held
// findings of the first track. Ids do not follow created_at, revisions of one
// model compete on a track, two rows tie on created_at, a findings-scope row
// is the newest of its track, and texts carry Unicode and trailing newlines —
// every case the spelling read's DISTINCT ON and id order decide. One vote's
// model_id is mislabelled: the old join ignored it, and 23 must re-set it
// from its pilot row. It returns the finding ids.
func seedPilotAt19(t *testing.T, d *DB, conn *pgx.Conn, dir string) []string {
	t.Helper()
	ctx := context.Background()
	t1 := seedBookTrack(t, d, dir+"/01.m4b")
	t2 := seedBookTrack(t, d, dir+"/02.m4b")
	tSub := seedBookTrack(t, d, dir+"/CD2/01.m4b")
	tOther := seedBookTrack(t, d, "/books/Other/01.m4b")
	pilot := func(id int64, tID, path, model, rev, scope, created, text string) {
		if _, err := conn.Exec(ctx, `INSERT INTO pilot_transcripts (id, file_path, production_transcript_id, backend,
			model_id, model_revision, scope, has_word_times, segments, raw_text, created_at)
			VALUES ($1, $2, $3, 'b', $4, $5, $6, false, '[{"id":0,"start":0,"end":1,"text":"x","words":[]}]', $7, $8::timestamptz)`,
			id, path, tID, model, rev, scope, text, created); err != nil {
			t.Fatalf("seed pilot %d: %v", id, err)
		}
	}
	p1, p2 := dir+"/01.m4b", dir+"/02.m4b"
	pilot(11, t1, p1, "granite", "g1", "full", "2026-11-01T00:00:00Z", "granite one, old revision ilmus")
	pilot(12, t1, p1, "canary", "c1", "full", "2026-11-03T00:00:00Z", "canary one — Ilmas.\n")
	pilot(13, t1, p1, "granite", "g2", "full", "2026-11-02T00:00:00Z", "granite one ilmas  ")
	pilot(14, t2, p2, "granite", "g2", "full", "2026-11-02T00:00:00Z", "granite two ilmas")
	pilot(15, t2, p2, "granite", "g1", "full", "2026-11-05T00:00:00Z", "granite two, older revision, newer row")
	pilot(16, t2, p2, "canary", "c1", "findings", "2026-11-09T00:00:00Z", "windows only")
	pilot(17, t2, p2, "canary", "c1", "full", "2026-11-04T00:00:00Z", "canary two ilmäs\n\n")
	pilot(18, t1, p1, "canary", "c2", "full", "2026-11-03T00:00:00Z", "canary one, tie on created_at, higher id")
	pilot(19, tSub, dir+"/CD2/01.m4b", "canary", "c1", "full", "2026-11-01T00:00:00Z", "sub-directory book")
	pilot(20, tOther, "/books/Other/01.m4b", "granite", "g2", "full", "2026-11-01T00:00:00Z", "other book")
	pilot(5, t1, p1, "granite", "g0", "full", "2026-11-08T00:00:00Z", "lowest id, newest granite row of track one")

	var chunkID string
	if err := conn.QueryRow(ctx, `INSERT INTO transcript_chunks (transcript_id, file_path, chunk_index, start_sec, end_sec,
		text, embedding) VALUES ($1, $2, 0, 0, 5, 'the ilmus spoke', array_fill(0.1, ARRAY[768])::vector) RETURNING id::text`,
		t1, p1).Scan(&chunkID); err != nil {
		t.Fatal(err)
	}
	r := strings.Repeat("b8", 32)
	registerTestRecipe(t, conn, r, 3)
	var findings []string
	for i := range 4 {
		var id string
		if err := conn.QueryRow(ctx, `INSERT INTO transcript_findings (transcript_id, file_path, chunk_id, chunk_index,
			start_sec, end_sec, original_text, issue_type, suggested_correction, confidence, model, patch_state, origin,
			chunk_text_sha256, anchor_offset)
			VALUES ($1, $2, $3, 0, 0, 1, 'ilmus', 'misheard_proper_noun', 'ilmas', 0.9, 'm', 'proposed', 'judge', 'sha-1', 4)
			RETURNING id::text`, t1, p1, chunkID).Scan(&id); err != nil {
			t.Fatalf("seed finding %d: %v", i, err)
		}
		if _, err := conn.Exec(ctx, `INSERT INTO finding_events (finding_id, transcript_id, kind, outcome, reason, actor, recipe_id)
			VALUES ($1, $2, 'decision', 'hold', 'no_evidence', $3, $4)`, id, t1, "jev:"+r, r); err != nil {
			t.Fatal(err)
		}
		findings = append(findings, id)
	}
	vote := func(f string, pilot int64, model, sha, v, rule, updated string) {
		if _, err := conn.Exec(ctx, `INSERT INTO finding_asr_votes (finding_id, pilot_transcript_id, model_id,
			chunk_text_sha256, vote, detail, updated_at)
			VALUES ($1, $2, $3, $4, $5, jsonb_build_object('rule', $6::text), $7::timestamptz)`,
			f, pilot, model, sha, v, rule, updated); err != nil {
			t.Fatalf("seed vote %s/%d: %v", f, pilot, err)
		}
	}
	const t0, t1v = "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z"
	f1, f2, f3, f4 := findings[0], findings[1], findings[2], findings[3]
	vote(f1, 13, "granite", "sha-1", "heard_replacement", ptRule, t0)
	vote(f1, 12, "canary", "sha-1", "heard_replacement", ptRule, t0)
	vote(f1, 16, "canary", "sha-1", "heard_original", ptRule, t1v) // findings scope, newer: the current canary vote
	vote(f1, 18, "canary", "sha-1", "heard_original", ptRule, t1v) // revision c2: not configured
	vote(f1, 11, "granite", "sha-1", "heard_original", ptRule, t1v) // revision g1: not configured
	vote(f2, 13, "granite-mislabelled", "sha-1", "heard_original", ptRule, t0)
	vote(f2, 17, "canary", "sha-1", "neither", ptRule, t0)
	vote(f3, 13, "granite", "stale-sha", "heard_replacement", ptRule, t0) // stale chunk revision
	vote(f3, 12, "canary", "sha-1", "heard_replacement", "asr_vote@v1", t0)
	vote(f4, 14, "granite", "sha-1", "heard_replacement", ptRule, t0) // track two's pilot: still counted
	return findings
}

// TestIntegrationPilotTextsMigration: 00023 on populated version-19 data.
// What decide reads — StreamPilotText per book, AudioVoteWork and
// CurrentASRVotes — is identical before and after (same rows, order and
// bytes; the same (model_id, model_revision) per vote); pilot_transcripts is
// gone; the votes now hang off pilot_texts. Down refuses while rows exist,
// runs once opted in, and leaves exactly 19's schema; Up then runs again on
// the empty tables and leaves exactly 23's.
func TestIntegrationPilotTextsMigration(t *testing.T) {
	ctx := context.Background()
	fresh19 := newTestDatabase(t)
	if err := migrateTo(itCtx(t), fresh19, testLog(), 19); err != nil {
		t.Fatal(err)
	}
	fresh23 := newTestDatabase(t)
	if err := migrateTo(itCtx(t), fresh23, testLog(), 23); err != nil {
		t.Fatal(err)
	}
	snap19, snap23 := schemaSnapshot(t, fresh19), schemaSnapshot(t, fresh23)

	dbURL := newTestDatabase(t)
	if err := migrateTo(itCtx(t), dbURL, testLog(), 19); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	d := &DB{pool: pool, log: testLog()}
	conn := connect(t, dbURL)
	const dir = `/books/Pilot 50%_Book`
	findings := seedPilotAt19(t, d, conn, dir)
	dirs := []string{dir, dir + "/CD2", "/books/Other", "/books/None"}
	before := legacyPilotReads(t, conn, dirs, findings)
	if len(before.texts[dir]) != 4 || len(before.work) != 3 || len(before.votes) != 5 {
		t.Fatalf("fixture reads too little to prove anything: %d texts, %d work, %d votes:\n%q\n%q",
			len(before.texts[dir]), len(before.work), len(before.votes), before.work, before.votes)
	}

	if err := migrateTo(itCtx(t), dbURL, testLog(), 23); err != nil {
		t.Fatalf("migrate 19 → 23: %v", err)
	}
	if v := gooseVersion(t, dbURL); v != 23 {
		t.Fatalf("goose version %d, want 23", v)
	}
	after := currentPilotReads(t, d, dirs, findings)
	for _, dir := range dirs {
		sameStrings(t, "StreamPilotText("+dir+")", before.texts[dir], after.texts[dir])
	}
	sameStrings(t, "AudioVoteWork", before.work, after.work)
	sameStrings(t, "CurrentASRVotes", before.votes, after.votes)

	if n := countRows(t, conn, `SELECT count(*) FROM pg_class WHERE relname = 'pilot_transcripts'`); n != 0 {
		t.Error("pilot_transcripts survived 00023")
	}
	if n := countRows(t, conn, `SELECT count(*) FROM pilot_texts`); n != 11 {
		t.Errorf("%d pilot_texts rows, want all 11", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM finding_asr_votes v JOIN pilot_texts p ON p.id = v.pilot_transcript_id
		WHERE v.model_id = p.model_id AND v.model_revision = p.model_revision`); n != 10 {
		t.Errorf("%d of 10 votes carry their pilot row's model and revision", n)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO finding_asr_votes (finding_id, pilot_transcript_id, model_id, model_revision, vote)
		VALUES ($1, 999, 'x', 'r', 'neither')`, findings[0]); err == nil {
		t.Error("a vote on a pilot row that does not exist must violate the foreign key to pilot_texts")
	}
	if _, err := conn.Exec(ctx, `INSERT INTO finding_asr_votes (finding_id, pilot_transcript_id, model_id, vote)
		VALUES ($1, 14, 'x', 'neither')`, findings[1]); err == nil {
		t.Error("a vote without model_revision must be refused")
	}

	if _, err := providerFor(t, dbURL).DownTo(ctx, 19); err == nil || !strings.Contains(err.Error(), "refusing to roll back migration 23") {
		t.Fatalf("Down with pilot rows: err = %v, want a refusal", err)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM pilot_texts`); n != 11 {
		t.Fatalf("refused Down left %d pilot_texts rows, want 11", n)
	}
	var name string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `ALTER DATABASE `+pgx.Identifier{name}.Sanitize()+` SET earmark.allow_data_loss = 'on'`); err != nil {
		t.Fatal(err)
	}
	if _, err := providerFor(t, dbURL).DownTo(ctx, 19); err != nil {
		t.Fatalf("opted-in Down: %v", err)
	}
	requireSameSchema(t, "fresh at 19", snap19, "23 rolled back", schemaSnapshot(t, dbURL))
	if n := countRows(t, conn, `SELECT count(*) FROM pilot_transcripts`) + countRows(t, conn, `SELECT count(*) FROM finding_asr_votes`); n != 0 {
		t.Errorf("%d rows after Down, want pilot_transcripts recreated empty and the votes deleted", n)
	}
	if _, err := providerFor(t, dbURL).UpTo(ctx, 23); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
	requireSameSchema(t, "fresh at 23", withoutColumnPositions(snap23), "23 re-applied", withoutColumnPositions(schemaSnapshot(t, dbURL)))
}

// columnPosition is the "#<ordinal_position>" of a schemaSnapshot column line.
var columnPosition = regexp.MustCompile(` #\d+ `)

// withoutColumnPositions drops the column positions from a snapshot. Down
// drops finding_asr_votes.model_revision, and Postgres never reuses a dropped
// column's attnum, so the column Up adds again sits one position later than
// on a fresh database; nothing reads columns by position.
func withoutColumnPositions(snap []string) []string {
	out := make([]string, len(snap))
	for i, l := range snap {
		out[i] = columnPosition.ReplaceAllString(l, " ")
	}
	return out
}

// TestIntegrationPilotTextsEmptyRoundTrip: on empty pilot tables 00023 rolls
// back without the opt-in, to exactly 19's schema, and re-applies.
func TestIntegrationPilotTextsEmptyRoundTrip(t *testing.T) {
	ctx := context.Background()
	fresh19 := newTestDatabase(t)
	if err := migrateTo(itCtx(t), fresh19, testLog(), 19); err != nil {
		t.Fatal(err)
	}
	dbURL := newTestDatabase(t)
	if err := migrateTo(itCtx(t), dbURL, testLog(), 23); err != nil {
		t.Fatal(err)
	}
	snap23 := schemaSnapshot(t, dbURL)
	if _, err := providerFor(t, dbURL).DownTo(ctx, 19); err != nil {
		t.Fatalf("Down on empty tables: %v", err)
	}
	requireSameSchema(t, "fresh at 19", schemaSnapshot(t, fresh19), "23 rolled back", schemaSnapshot(t, dbURL))
	if _, err := providerFor(t, dbURL).UpTo(ctx, 23); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
	requireSameSchema(t, "fresh at 23", withoutColumnPositions(snap23), "23 re-applied", withoutColumnPositions(schemaSnapshot(t, dbURL)))
}

// TestIntegrationPilotRowsForJobs: the requeue preview counts a track's pilot
// texts and votes; pilot_texts keeps 17's unique key and scope CHECK; and
// deleting the production transcript (what a requeue does) cascades to its
// pilot texts and, through them, their votes.
func TestIntegrationPilotRowsForJobs(t *testing.T) {
	ctx := context.Background()
	dbURL, d := migratedTestDB(t)
	conn := connect(t, dbURL)
	tID, path := seedTranscript(t, d)
	other, otherPath := seedTranscript(t, d)
	text := func(id int64, tID, path, model, scope string) {
		if _, err := conn.Exec(ctx, `INSERT INTO pilot_texts (id, file_path, production_transcript_id, model_id,
			model_revision, scope, raw_text) VALUES ($1, $2, $3, $4, 'r1', $5, 'x')`, id, path, tID, model, scope); err != nil {
			t.Fatalf("insert pilot text %d: %v", id, err)
		}
	}
	text(1, tID, path, "canary", "full")
	text(2, tID, path, "canary", "findings") // same track+model+revision, other scope: allowed
	text(3, tID, path, "granite", "full")
	text(4, other, otherPath, "granite", "full")
	if _, err := conn.Exec(ctx, `INSERT INTO pilot_texts (id, file_path, production_transcript_id, model_id,
		model_revision, raw_text) VALUES (5, $1, $2, 'canary', 'r1', 'x')`, path, tID); err == nil {
		t.Error("a second (track, model, revision, scope) row must violate the unique key")
	}
	if _, err := conn.Exec(ctx, `INSERT INTO pilot_texts (id, file_path, production_transcript_id, model_id,
		model_revision, scope, raw_text) VALUES (6, $1, $2, 'x', 'r', 'partial', 'x')`, path, tID); err == nil {
		t.Error("an unknown scope must be refused")
	}
	chunk := func(tID, path string) string {
		var id string
		if err := conn.QueryRow(ctx, `INSERT INTO transcript_chunks (transcript_id, file_path, chunk_index, start_sec, end_sec,
			text, embedding) VALUES ($1, $2, 0, 0, 5, 'x', array_fill(0.1, ARRAY[768])::vector) RETURNING id::text`,
			tID, path).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	f := seedFinding(t, d, tID, chunk(tID, path), 0, "proposed")
	fo := seedFinding(t, d, other, chunk(other, otherPath), 0, "proposed")
	for _, v := range []struct {
		finding string
		pilot   int64
	}{{f, 1}, {f, 2}, {f, 3}, {fo, 4}} {
		if _, err := conn.Exec(ctx, `INSERT INTO finding_asr_votes (finding_id, pilot_transcript_id, model_id, model_revision, vote)
			VALUES ($1, $2, 'm', 'r1', 'neither')`, v.finding, v.pilot); err != nil {
			t.Fatal(err)
		}
	}
	if pt, pv, err := d.PilotRowsForJobs(ctx, []string{jobOf(t, d, tID)}); err != nil || pt != 3 || pv != 3 {
		t.Errorf("PilotRowsForJobs = %d, %d, %v; want the 3 pilot texts and 3 votes a requeue would delete", pt, pv, err)
	}
	if pt, pv, err := d.PilotRowsForJobs(ctx, nil); err != nil || pt != 0 || pv != 0 {
		t.Errorf("PilotRowsForJobs(nil) = %d, %d, %v", pt, pv, err)
	}

	// Requeue supersedes the findings and deletes the production transcript:
	// its pilot texts and their votes go with it; the other track's stay.
	if _, err := conn.Exec(ctx, `UPDATE transcript_findings SET patch_state = 'superseded', superseded_at = now()
		WHERE transcript_id = $1`, tID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM transcripts WHERE id = $1`, tID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM pilot_texts`); n != 1 {
		t.Errorf("%d pilot texts left, want only the other track's", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM finding_asr_votes`); n != 1 {
		t.Errorf("%d votes left, want only the other track's", n)
	}
}
