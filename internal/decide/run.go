package decide

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/fn"
	"github.com/jedwards1230/earmark/internal/patch"
	"github.com/jedwards1230/earmark/internal/recipe"
	"github.com/jedwards1230/earmark/internal/runs"
	"github.com/jedwards1230/earmark/internal/systemone"
)

// RunStore is the slice of the database a decide dry run needs (*db.DB
// implements it). Apart from fn.Store's RegisterRecipe and InsertFnCall —
// the recipe row and the model-call log the later full run reuses — every
// method is a read.
type RunStore interface {
	fn.Store
	DecideSample(ctx context.Context, s db.DecideScope) ([]db.DecideFinding, error)
	DecideBacklog(ctx context.Context, s db.DecideScope) (map[string]int, error)
	ChunkStore
}

// ChunkStore is the reads prepare makes: a run's chunks with their
// competitors and overlay, and — for the model's context — the transcripts'
// segments and the books' catalogue records.
type ChunkStore interface {
	DecideChunks(ctx context.Context, recipeID string, keys []db.ChunkKey) (map[db.ChunkKey]*db.DecideChunk, error)
	GetTranscriptSegments(ctx context.Context, ids []string) (map[string][]db.Segment, error)
	GetBookRecords(ctx context.Context, bookDirs []string) (map[string]db.BookRecord, error)
}

// DefaultSweep is the phonetic_min_sim values calibration re-runs rung 0 at.
var DefaultSweep = []float64{0.55, 0.60, 0.67, 0.75, 0.85}

// RunOptions configures a dry run.
type RunOptions struct {
	Scope       db.DecideScope
	Concurrency int
	// Params is the decide policy (+ rung 0's threshold); PolicySource names
	// where the policy came from (Policy.SourceLabel), for the report.
	Params       ShouldApplyParams
	PolicySource string
	// Sweep is the thresholds calibration re-runs rung 0 at (nil = DefaultSweep).
	Sweep []float64
	// Rung0Only stops after rung 0 and text evidence: no model call, no
	// recipe registration, no write of any kind. The report counts rung-0
	// passes (ClassRung0Pass) and reject reasons. The asker may be nil.
	Rung0Only bool
	// Dump, when set, receives one JSON line per sampled finding (DumpRecord),
	// sorted by finding id so two runs over the same sample diff line by line.
	Dump io.Writer
	// Progress, when set, records the run's live progress (CONTRACT §1.10):
	// the phase, one tick per decided finding and the spend. nil = none.
	Progress *runs.Run
	// Model is the decision model asked (zero = DefaultModel): the decide
	// step's effective model (ModelFromConfig after runtime settings).
	Model Model
}

// ClientFromConfig builds the System One client for AI_ROLES.decide. ok is
// false when the role is unbound. The model it asks is ModelFromConfig's —
// the endpoint's (pinned-version) model, which the decide recipe names, so
// a run on another model is another recipe (CONTRACT §2.20).
func ClientFromConfig(cfg *config.Config) (client *systemone.Client, ok bool, err error) {
	ep, ok := cfg.DecideEndpoint()
	if !ok {
		return nil, false, nil
	}
	if err := config.PinnedModel(ep.Model); err != nil {
		return nil, true, fmt.Errorf("decide endpoint %q: %w", ep.ID, err)
	}
	var opts []systemone.Option
	if p, set := cfg.ModelPin(recipe.StepDecide).FloatParam(config.ParamUSDPerMTokIn); set {
		opts = append(opts, systemone.WithUSDPerMTokIn(p))
	}
	client, err = systemone.New(ep.BaseURL, ep.APIKey, opts...)
	if err != nil {
		return nil, true, err
	}
	return client, true, nil
}

// item is one sampled finding with everything Evaluate needs, kept for the
// calibration sweep.
type item struct {
	finding   db.DecideFinding
	input     Input
	chunk     *db.DecideChunk // nil when the chunk is gone
	outcome   Outcome
	sentences []RecordSentence
	// shadow marks a finding outside the run's sample or work page that the
	// run still handles (prepared): never reported as one of the run's
	// findings, never ticked; a conflict shadow is asked for its p, a
	// duplicate shadow is written by --yes with its group.
	shadow bool
}

// DryRun samples findings, decides each — rung 0, evidence, should_apply —
// and reports what a full run would do. It writes nothing but the decide
// recipe row and the fn_calls rows the model calls leave (so a later full run
// is served from cache): no decision events, no state changes. With
// o.Rung0Only it writes nothing at all and makes no model call.
func DryRun(ctx context.Context, store RunStore, asker Asker, o RunOptions) (*Report, error) {
	if o.Concurrency < 1 {
		return nil, errors.New("decide: concurrency must be >= 1")
	}
	var ev *Evaluator
	var recipeID string
	if o.Rung0Only {
		// The recipe id is computed, never registered: a rung-0 replay
		// writes nothing.
		f, err := ShouldApplyFnFor(o.Params, o.Model)
		if err != nil {
			return nil, err
		}
		if recipeID, err = f.Recipe("").ID(); err != nil {
			return nil, fmt.Errorf("decide recipe id: %w", err)
		}
	} else {
		var err error
		if ev, err = NewEvaluatorFor(store, asker, o.Params, o.Model); err != nil {
			return nil, err
		}
		if recipeID, err = store.RegisterRecipe(ctx, ev.Recipe()); err != nil {
			return nil, fmt.Errorf("register decide recipe: %w", err)
		}
	}
	rec := o.Progress
	rec.SetRecipe(recipeID, o.Model.orDefault().Alias)
	rec.Phase("sampling findings")
	sample, err := store.DecideSample(ctx, o.Scope)
	if err != nil {
		return nil, err
	}
	rec.SetTotal(int64(len(sample)))
	backlog, err := store.DecideBacklog(ctx, o.Scope)
	if err != nil {
		return nil, err
	}
	rec.Phase("loading chunks + rung-0")
	prep, err := prepare(ctx, store, sample, o.Params, recipeID)
	if err != nil {
		return nil, err
	}
	var grouping Grouping
	grouping.addGroups(prep.groups, true)
	spellings := newSpellingPass(store)
	var lexicons *lexiconPass
	if !o.Rung0Only {
		lexicons = newLexiconPass(store, o.Params)
	}
	if o.Rung0Only {
		rec.Phase("rung-0")
		rung0Outcomes(prep.items)
		for _, it := range prep.items {
			if !it.shadow {
				tickOutcome(rec, it.outcome)
			}
		}
	} else {
		rec.Phase(askingPhase(o.Model))
		evaluateAll(ctx, ev, prep.items, o.Concurrency, rec)
		if err := spellings.run(ctx, prep.items); err != nil {
			return nil, err
		}
		if err := lexicons.run(ctx, prep.items); err != nil {
			return nil, err
		}
		resolveConflicts(prep.items, &grouping, true)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	items, shadows := splitShadows(prep.items)
	rep := buildReport(o, recipeID, items, backlog)
	rep.Grouping = grouping
	rep.SpellingSkippedBooks = spellings.skipped
	rep.Lexicon = lexicons.statsOrNil()
	rep.addShadowCalls(shadows)
	if o.Scope.Calibrate {
		sweep := o.Sweep
		if sweep == nil {
			sweep = DefaultSweep
		}
		rep.Calibration = calibrate(items, o.Params, sweep)
	}
	if o.Dump != nil {
		if err := writeDump(o.Dump, items); err != nil {
			return nil, fmt.Errorf("write dump: %w", err)
		}
	}
	return rep, nil
}

// splitShadows separates the run's items from the shadow items.
func splitShadows(all []*item) (items, shadows []*item) {
	for _, it := range all {
		if it.shadow {
			shadows = append(shadows, it)
		} else {
			items = append(items, it)
		}
	}
	return items, shadows
}

// rung0Outcomes fills each item's outcome from its rung-0 verdict alone: a
// failure is the reject Evaluate would return, a pass is left undecided
// (Decision "", reported as ClassRung0Pass) with its text evidence — a
// conflict too: ranking needs p. A duplicate keeps its outcome. No call.
func rung0Outcomes(items []*item) {
	for _, it := range items {
		if it.outcome.Decision == DecisionDuplicate {
			continue
		}
		c, v := it.input.Candidate, *it.input.Verdict
		out := Outcome{FindingID: c.FindingID, Rung0: v, ChunkHash: c.ChunkHash, Evidence: EvidenceNone}
		if v.Pass {
			out.Evidence = TextEvidence(c, v, it.sentences)
		} else {
			out.Decision, out.Reason = DecisionReject, v.Reason
		}
		it.outcome = out
	}
}

// prepared is what prepare builds: the run's items, plus shadow items — a
// competitor (a proposed finding of the same chunk outside the run) that is
// in a conflict with a run item, so it must be asked for its p, or that is
// grouped as a duplicate in a group holding a run item — and the groups of
// agreeing findings that hold a run item.
type prepared struct {
	items  []*item
	groups []DupGroup
}

// prepare groups the sample by transcript, loads chunks, segments and book
// records in bounded batches, and runs rung 0 per chunk (Check, grouping of
// agreeing findings, then Dedupe over the chunk's sampled findings, its other
// proposed findings, and its accepted/applied overlay). runRecipe is the
// decide recipe the run decides under: db.DecideChunks marks the findings
// already decided under it or a recipe equivalent to it ("" = none).
func prepare(ctx context.Context, store ChunkStore, sample []db.DecideFinding, p ShouldApplyParams, runRecipe string) (*prepared, error) {
	return prepareWith(ctx, store, sample, p.PhoneticMinSim, runRecipe, true)
}

// prepareWith is prepare at rung-0 threshold threshold. withContext=false
// skips the segments and catalogue records — the model's context and the text
// evidence — for a caller that asks no model (the audio-vote rung): rung 0,
// grouping and Dedupe are unchanged.
func prepareWith(ctx context.Context, store ChunkStore, sample []db.DecideFinding, threshold float64, runRecipe string,
	withContext bool) (*prepared, error) {
	byTranscript := map[string][]db.DecideFinding{}
	for _, f := range sample {
		byTranscript[f.TranscriptID] = append(byTranscript[f.TranscriptID], f)
	}
	tids := make([]string, 0, len(byTranscript))
	for t := range byTranscript {
		tids = append(tids, t)
	}
	sort.Strings(tids)

	out := &prepared{}
	for start := 0; start < len(tids); start += db.MaxDecideTranscriptBatch {
		batch := tids[start:min(start+db.MaxDecideTranscriptBatch, len(tids))]
		segs := map[string][]db.Segment{}
		if withContext {
			var err error
			if segs, err = store.GetTranscriptSegments(ctx, batch); err != nil {
				return nil, fmt.Errorf("load segments of %d transcripts: %w", len(batch), err)
			}
		}
		var keys []db.ChunkKey
		keySet := map[db.ChunkKey]bool{}
		dirSet := map[string]bool{}
		for _, t := range batch {
			for _, f := range byTranscript[t] {
				k := db.ChunkKey{TranscriptID: f.TranscriptID, ChunkIndex: f.ChunkIndex}
				if !keySet[k] {
					keySet[k] = true
					keys = append(keys, k)
				}
				dirSet[filepath.Dir(f.FilePath)] = true
			}
		}
		chunks := map[db.ChunkKey]*db.DecideChunk{}
		for k0 := 0; k0 < len(keys); k0 += db.MaxDecideChunkBatch {
			part, err := store.DecideChunks(ctx, runRecipe, keys[k0:min(k0+db.MaxDecideChunkBatch, len(keys))])
			if err != nil {
				return nil, fmt.Errorf("load chunks %d-%d of %d: %w", k0, min(k0+db.MaxDecideChunkBatch, len(keys)), len(keys), err)
			}
			for k, c := range part {
				chunks[k] = c
			}
		}
		dirs := make([]string, 0, len(dirSet))
		for d := range dirSet {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		records := map[string]db.BookRecord{}
		for d0 := 0; withContext && d0 < len(dirs); d0 += db.MaxDecideBookBatch {
			part, err := store.GetBookRecords(ctx, dirs[d0:min(d0+db.MaxDecideBookBatch, len(dirs))])
			if err != nil {
				return nil, fmt.Errorf("load catalogue records of %d books: %w", len(dirs), err)
			}
			for k, r := range part {
				records[k] = r
			}
		}

		for _, t := range batch {
			items, groups := prepareTranscript(byTranscript[t], chunks, segs[t], records, threshold)
			out.items = append(out.items, items...)
			out.groups = append(out.groups, groups...)
		}
	}
	return out, nil
}

func prepareTranscript(fs []db.DecideFinding, chunks map[db.ChunkKey]*db.DecideChunk,
	segs []db.Segment, records map[string]db.BookRecord, threshold float64) ([]*item, []DupGroup) {
	byChunk := map[db.ChunkKey][]db.DecideFinding{}
	var order []db.ChunkKey
	for _, f := range fs {
		k := db.ChunkKey{TranscriptID: f.TranscriptID, ChunkIndex: f.ChunkIndex}
		if _, seen := byChunk[k]; !seen {
			order = append(order, k)
		}
		byChunk[k] = append(byChunk[k], f)
	}
	sort.Slice(order, func(i, j int) bool { return order[i].ChunkIndex < order[j].ChunkIndex })

	var out []*item
	var groups []DupGroup
	for _, k := range order {
		chunk := chunks[k]
		plan := planChunk(byChunk[k], chunk, threshold)
		mk := func(f db.DecideFinding, shadow bool) *item {
			var rec *db.BookRecord
			if r, ok := records[filepath.Dir(f.FilePath)]; ok {
				rec = &r
			}
			it := &item{finding: f, chunk: chunk, sentences: RecordSentences(rec), shadow: shadow}
			v := plan.verdicts[f.ID]
			it.input = Input{Candidate: candidateOf(f, chunk), Verdict: &v, Segments: segs, Record: rec}
			if chunk != nil {
				it.input.Chunk = ChunkWindow{StartSec: chunk.StartSec, EndSec: chunk.EndSec}
			}
			if rep := plan.dupOf[f.ID]; rep != "" {
				it.outcome = duplicateOutcome(f, v, rep)
			}
			return it
		}
		inRun := map[string]bool{}
		for _, f := range byChunk[k] {
			inRun[f.ID] = true
			out = append(out, mk(f, false))
		}
		if chunk == nil {
			continue
		}
		// Groups and conflicts that hold a run item pull in the chunk's other
		// proposed findings: a duplicate is recorded with its group, and a
		// conflicting competitor is asked so the set can be ranked by p.
		touched := plan.touching(inRun)
		for _, g := range plan.groups {
			if touched[g.Rep] || slices.ContainsFunc(g.Members, func(m string) bool { return touched[m] }) {
				groups = append(groups, g)
			}
		}
		for _, f := range chunk.Competitors {
			if !inRun[f.ID] && touched[f.ID] && (plan.dupOf[f.ID] != "" || len(plan.verdicts[f.ID].Conflicts) > 0) {
				out = append(out, mk(f, true))
			}
		}
	}
	return out, groups
}

// chunkPlan is rung 0 over one chunk: every candidate's verdict (after
// grouping and Dedupe), the duplicates (member → representative) and the
// groups of agreeing findings.
type chunkPlan struct {
	verdicts map[string]Verdict
	dupOf    map[string]string
	groups   []DupGroup
}

// touching returns the ids connected to a run finding (inRun) through a
// group or a conflict: the run findings themselves, their groups' members and
// representatives, and every finding in a conflict set with one of them.
func (cp chunkPlan) touching(inRun map[string]bool) map[string]bool {
	adj := map[string][]string{}
	link := func(a, b string) {
		adj[a] = append(adj[a], b)
		adj[b] = append(adj[b], a)
	}
	for _, g := range cp.groups {
		for _, m := range g.Members {
			link(g.Rep, m)
		}
	}
	for id, v := range cp.verdicts {
		for _, o := range v.Conflicts {
			link(id, o)
		}
	}
	seen := map[string]bool{}
	var stack []string
	for id := range inRun {
		seen[id] = true
		stack = append(stack, id)
	}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, n := range adj[id] {
			if !seen[n] {
				seen[n] = true
				stack = append(stack, n)
			}
		}
	}
	return seen
}

// planChunk runs rung 0 for the sampled findings of one chunk, with the
// chunk's other proposed findings as competitors: Check on each, then the
// grouping of agreeing findings (groupChunk, with the chunk's overlay), then
// Dedupe over everything not grouped as a duplicate. A missing chunk fails
// every sampled finding chunk_changed.
func planChunk(sampled []db.DecideFinding, chunk *db.DecideChunk, threshold float64) chunkPlan {
	plan := chunkPlan{verdicts: map[string]Verdict{}, dupOf: map[string]string{}}
	if chunk == nil {
		for _, f := range sampled {
			plan.verdicts[f.ID] = Verdict{Reason: ReasonChunkChanged, Evidence: "chunk no longer exists"}
		}
		return plan
	}
	// The chunk's view of each finding carries the grouping fields
	// (db.DecideChunks); a sampled finding takes them from there.
	view := map[string]db.DecideFinding{}
	for _, f := range chunk.Competitors {
		view[f.ID] = f
	}
	for _, f := range chunk.OverlayFindings {
		view[f.ID] = f
	}
	fs := make([]db.DecideFinding, 0, len(sampled)+len(chunk.Competitors))
	seen := map[string]bool{}
	for _, f := range sampled {
		if v, ok := view[f.ID]; ok {
			f.CorrectionKey, f.CurrentPropose, f.CreatedAt = v.CorrectionKey, v.CurrentPropose, v.CreatedAt
			f.HasDuplicates, f.DecidedHere = v.HasDuplicates, v.DecidedHere
		}
		fs = append(fs, f)
		seen[f.ID] = true
	}
	for _, f := range chunk.Competitors {
		if !seen[f.ID] {
			fs = append(fs, f)
		}
	}
	rp := Params{SoundAlikeThreshold: threshold}
	for _, f := range fs {
		plan.verdicts[f.ID] = Check(candidateOf(f, chunk), rp)
	}
	plan.dupOf, plan.groups = groupChunk(chunk.Text, fs, plan.verdicts, chunk.OverlayFindings)

	var cands []Candidate
	var vs []Verdict
	for _, f := range fs {
		if plan.dupOf[f.ID] != "" {
			continue
		}
		cands = append(cands, candidateOf(f, chunk))
		vs = append(vs, plan.verdicts[f.ID])
	}
	for i, v := range Dedupe(cands, vs, chunk.Overlay) {
		plan.verdicts[cands[i].FindingID] = v
	}
	return plan
}

// chunkVerdicts is planChunk's verdicts for the sampled findings alone (the
// calibration sweep's view).
func chunkVerdicts(sampled []db.DecideFinding, chunk *db.DecideChunk, threshold float64) map[string]Verdict {
	plan := planChunk(sampled, chunk, threshold)
	out := make(map[string]Verdict, len(sampled))
	for _, f := range sampled {
		out[f.ID] = plan.verdicts[f.ID]
	}
	return out
}

func candidateOf(f db.DecideFinding, chunk *db.DecideChunk) Candidate {
	c := Candidate{
		FindingID:   f.ID,
		IssueType:   f.IssueType,
		Original:    f.Original,
		Replacement: f.Replacement,
		Confidence:  f.Confidence,
		Anchor:      patch.Anchor{OriginalText: f.Original, Offset: f.AnchorOffset, Occurrence: f.AnchorOccurrence},
		ChunkHash:   f.ChunkTextSHA256,
	}
	if chunk != nil {
		c.ChunkText = chunk.Text
	}
	return c
}

// askingPhase is the phase recorded while should_apply calls are in flight.
func askingPhase(m Model) string { return "asking " + m.orDefault().Alias }

// tickOutcome records one decided finding on rec: its class (apply, hold,
// reject, reanchor, rung0_pass), a cache hit, a model error, and the spend.
// A duplicate ticks "duplicate" here — a finding of the run's own list only; it
// is not the "duplicates" rows-written counter of Apply (CONTRACT §1.10).
func tickOutcome(rec *runs.Run, o Outcome) {
	if rec == nil {
		return
	}
	rec.Tick(classOf(o), o.CostUSD)
	if o.CacheHit {
		rec.Count("cached", 1)
	}
	if o.ErrorClass != "" {
		rec.Count("errors", 1)
	}
}

// evaluateAll runs Evaluate over items with at most n calls in flight.
// Rung-0 failures return without a call, so they never wait for a slot; a
// duplicate keeps the outcome grouping gave it and is never asked. Each
// finished item but a shadow ticks rec (nil = no progress recording); a
// shadow's call is counted as "conflict_asks".
func evaluateAll(ctx context.Context, ev *Evaluator, items []*item, n int, rec *runs.Run) {
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	tick := func(it *item) {
		if it.shadow {
			if it.outcome.Asked {
				rec.Count("conflict_asks", 1)
			}
			return
		}
		tickOutcome(rec, it.outcome)
	}
	for _, it := range items {
		if it.outcome.Decision == DecisionDuplicate {
			tick(it)
			continue
		}
		if !it.input.Verdict.Pass {
			it.outcome = ev.Evaluate(ctx, it.input)
			tick(it)
			continue
		}
		if ctx.Err() != nil {
			continue // DryRun returns ctx.Err(); no call is made
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			continue // DryRun returns ctx.Err(); no call is made
		}
		wg.Add(1)
		go func(it *item) {
			defer wg.Done()
			defer func() { <-sem }()
			it.outcome = ev.Evaluate(ctx, it.input)
			tick(it)
		}(it)
	}
	wg.Wait()
}
