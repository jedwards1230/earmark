package decide

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// ClassReanchor is the report's fourth outcome class: a rung-0 chunk_changed
// or anchor_missing is not a judgement on the correction but a finding whose
// anchor no longer resolves — `earmark reanchor`'s job, not a reject.
const ClassReanchor = "reanchor"

// ClassRung0Pass is the class of a finding that passed rung 0 in a
// --rung0-only replay: eligible for the model, but not decided.
const ClassRung0Pass = "rung0_pass"

// ClassDuplicate is the class of a finding grouped as a duplicate of another
// that proposes the same fix (DecisionDuplicate): agreement, not a reject.
const ClassDuplicate = DecisionDuplicate

// reportClasses is the order outcome classes are printed in; rung0Classes
// the order in a --rung0-only report.
var (
	reportClasses = []string{DecisionApply, DecisionHold, DecisionReject, ClassDuplicate, ClassReanchor}
	rung0Classes  = []string{ClassRung0Pass, DecisionReject, ClassDuplicate, ClassReanchor}
)

// pBuckets is the number of equal-width p histogram buckets over [0, 1].
const pBuckets = 10

// Report is a dry run's result (the --json output). Every count is an
// aggregate — no finding ids or text — except a dry run's
// Grouping.GroupLines / ConflictLines, which name the groups and conflict
// sets it found so they can be checked.
type Report struct {
	DryRun    bool `json:"dry_run"`
	Calibrate bool `json:"calibrate"`
	// Rung0Only is set by --rung0-only: no model was asked, and passes are
	// counted as ClassRung0Pass instead of being decided.
	Rung0Only bool   `json:"rung0_only,omitempty"`
	RecipeID  string `json:"recipe_id"`
	Model     string `json:"model"`
	// Policy is the decide policy the run decided under (CONTRACT §2.19
	// "Decide policy") and PolicySource where it came from.
	Policy       map[string]any `json:"policy,omitempty"`
	PolicySource string         `json:"policy_source,omitempty"`
	// policyLine is Policy in one line, for the text report.
	policyLine string
	Seed       string `json:"seed"`
	// Requested is --sample; Findings is how many the scope held (≤ Requested).
	Requested int `json:"requested"`
	Findings  int `json:"findings"`

	// Outcomes counts apply / hold / reject / duplicate / reanchor.
	Outcomes map[string]int `json:"outcomes"`
	// Grouping counts agreeing findings grouped as duplicates and conflicts
	// ranked by p (CONTRACT §2.19 "Agreeing and conflicting findings").
	Grouping Grouping `json:"grouping"`
	// SpellingSkippedBooks counts the books the spelling pass skipped for
	// being over a read cap (CONTRACT §2.19 "One spelling per book").
	SpellingSkippedBooks int `json:"spelling_skipped_books,omitempty"`
	// Lexicon is what the book-lexicon pass saw and lifted; nil when the
	// policy does not allow book_lexicon evidence (CONTRACT §2.19 "Book
	// lexicon evidence").
	Lexicon *LexiconStats `json:"lexicon,omitempty"`
	// Cells is outcome × issue_type × evidence.
	Cells []Cell `json:"cells"`
	// Reasons counts the decision rule's reasons (holds and model rejects).
	Reasons map[string]int `json:"reasons"`
	// Rung0Rejects counts rung-0 reject reasons; Reanchor the reasons that
	// mean "re-anchor needed" (chunk_changed, anchor_missing).
	Rung0Rejects map[string]int `json:"rung0_rejects"`
	Reanchor     map[string]int `json:"reanchor"`
	// PHistogram counts answered p in ten buckets [0,0.1) … [0.9,1.0].
	PHistogram []int `json:"p_histogram"`
	// Jev is the model calls — under the "jev" key for compatibility, whatever
	// the decide model (Model names it).
	Jev JevStats `json:"jev"`
	// ConflictAsks counts calls made for findings outside the run, asked only
	// so a conflict with one of the run's findings could be ranked by p (they
	// are in Jev's counts; no outcome counts them).
	ConflictAsks int `json:"conflict_asks"`
	latencies    []time.Duration
	// Projection scales the sample's rates to the whole scope.
	Projection Projection `json:"projection"`
	// Calibration is set by --calibrate.
	Calibration *Calibration `json:"calibration,omitempty"`
	// Write is set by --yes: what was written.
	Write *WriteStats `json:"write,omitempty"`
}

// Cell is one outcome × issue_type × evidence count.
type Cell struct {
	Outcome   string `json:"outcome"`
	IssueType string `json:"issue_type"`
	Evidence  string `json:"evidence"`
	Count     int    `json:"count"`
}

// JevStats describes the model calls.
type JevStats struct {
	// Asked: rung 0 passed and the model was asked. Answered: a usable answer
	// came back (from the model or the cache). Unavailable: jev_unavailable.
	Asked       int `json:"asked"`
	Answered    int `json:"answered"`
	Unavailable int `json:"unavailable"`
	CacheHits   int `json:"cache_hits"`
	// Errors counts jev_unavailable by bounded class.
	Errors map[string]int `json:"errors"`
	// Latency percentiles over calls that went to the model (cache hits
	// excluded), in milliseconds; nil with no such call.
	LatencyP50MS *int64  `json:"latency_p50_ms,omitempty"`
	LatencyP95MS *int64  `json:"latency_p95_ms,omitempty"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

// Projection is the sample scaled to the scope's population, per issue type.
type Projection struct {
	// Backlog is the scope's size; ByIssue its per-issue-type counts.
	Backlog int            `json:"backlog"`
	ByIssue map[string]int `json:"by_issue"`
	// Outcomes is the projected count per outcome class (rounded).
	Outcomes map[string]int `json:"outcomes"`
	// Unprojected counts backlog findings of issue types the sample has none
	// of (no rate to scale).
	Unprojected int `json:"unprojected"`
	// Asked is the projected model calls; CostUSD their projected cost at the
	// sample's mean cost per uncached call (nil when no call was uncached).
	Asked   int      `json:"asked"`
	CostUSD *float64 `json:"cost_usd,omitempty"`
}

// classOf is the report class of an outcome.
func classOf(o Outcome) string {
	if o.Decision == DecisionDuplicate {
		return ClassDuplicate
	}
	if o.Rung0.Pass && o.Decision == "" {
		return ClassRung0Pass
	}
	if o.Decision == DecisionReject && (o.Reason == ReasonChunkChanged || o.Reason == ReasonAnchorMissing) {
		return ClassReanchor
	}
	return o.Decision
}

func buildReport(o RunOptions, recipeID string, items []*item, backlog map[string]int) *Report {
	rep := &Report{
		DryRun: true, Calibrate: o.Scope.Calibrate, Rung0Only: o.Rung0Only, RecipeID: recipeID, Model: o.Model.orDefault().Alias,
		Seed: o.Scope.Seed, Requested: o.Scope.Sample, Findings: len(items),
		Outcomes: map[string]int{}, Reasons: map[string]int{}, Rung0Rejects: map[string]int{},
		Reanchor: map[string]int{}, PHistogram: make([]int, pBuckets),
		Jev: JevStats{Errors: map[string]int{}},
	}
	if o.Params.Validate() == nil {
		rep.Policy, rep.PolicySource, rep.policyLine = o.Params.PolicyParams(), o.PolicySource, o.Params.Describe()
	}
	cells := map[Cell]int{}
	type issueTally struct {
		n, asked int
		classes  map[string]int
	}
	byIssue := map[string]*issueTally{}
	var latencies []time.Duration
	uncached := 0

	for _, it := range items {
		out := it.outcome
		class := classOf(out)
		rep.Outcomes[class]++
		cells[Cell{Outcome: class, IssueType: it.finding.IssueType, Evidence: out.Evidence}]++
		t := byIssue[it.finding.IssueType]
		if t == nil {
			t = &issueTally{classes: map[string]int{}}
			byIssue[it.finding.IssueType] = t
		}
		t.n++
		t.classes[class]++
		switch {
		case class == ClassReanchor:
			rep.Reanchor[out.Reason]++
		case class == ClassRung0Pass, class == ClassDuplicate:
		case !out.Rung0.Pass:
			rep.Rung0Rejects[out.Reason]++
		default:
			rep.Reasons[out.Reason]++
		}
		if !out.Asked {
			continue
		}
		t.asked++
		if rep.countCall(out, &latencies) {
			uncached++
		}
	}
	for c, n := range cells {
		c.Count = n
		rep.Cells = append(rep.Cells, c)
	}
	sort.Slice(rep.Cells, func(i, j int) bool {
		a, b := rep.Cells[i], rep.Cells[j]
		if a.Outcome != b.Outcome {
			return classRank(a.Outcome) < classRank(b.Outcome)
		}
		if a.IssueType != b.IssueType {
			return a.IssueType < b.IssueType
		}
		return a.Evidence < b.Evidence
	})
	rep.latencies = latencies
	rep.Jev.LatencyP50MS = percentileMS(latencies, 0.50)
	rep.Jev.LatencyP95MS = percentileMS(latencies, 0.95)

	proj := Projection{ByIssue: backlog, Outcomes: map[string]int{}}
	projected := map[string]float64{}
	var asked float64
	for issue, n := range backlog {
		proj.Backlog += n
		t := byIssue[issue]
		if t == nil {
			proj.Unprojected += n
			continue
		}
		for class, k := range t.classes {
			projected[class] += float64(n) * float64(k) / float64(t.n)
		}
		asked += float64(n) * float64(t.asked) / float64(t.n)
	}
	for class, v := range projected {
		proj.Outcomes[class] = int(math.Round(v))
	}
	proj.Asked = int(math.Round(asked))
	if uncached > 0 {
		c := asked * rep.Jev.CostUSD / float64(uncached)
		proj.CostUSD = &c
	}
	rep.Projection = proj
	return rep
}

// countCall adds one asked outcome to the call stats; it reports whether the
// call was uncached and answered (the projection's cost basis).
func (r *Report) countCall(out Outcome, latencies *[]time.Duration) bool {
	r.Jev.Asked++
	if out.CacheHit {
		r.Jev.CacheHits++
	} else if out.Latency > 0 {
		*latencies = append(*latencies, out.Latency)
	}
	if out.P != nil {
		r.Jev.Answered++
		r.PHistogram[min(int(*out.P*pBuckets), pBuckets-1)]++
	}
	if out.ErrorClass != "" {
		r.Jev.Unavailable++
		r.Jev.Errors[out.ErrorClass]++
	}
	r.Jev.InputTokens += out.InputTokens
	r.Jev.OutputTokens += out.OutputTokens
	r.Jev.CostUSD += out.CostUSD
	return !out.CacheHit && out.ErrorClass == ""
}

// addShadowCalls adds the model calls made for shadow items — competitors
// asked only so a conflict could be ranked by p — to the call stats. They
// are not the run's findings, so no outcome counts them; ConflictAsks does.
func (r *Report) addShadowCalls(shadows []*item) {
	for _, it := range shadows {
		if it.outcome.Asked {
			r.ConflictAsks++
			r.countCall(it.outcome, &r.latencies)
		}
	}
	r.Jev.LatencyP50MS = percentileMS(r.latencies, 0.50)
	r.Jev.LatencyP95MS = percentileMS(r.latencies, 0.95)
}

func classRank(c string) int {
	all := append(slices.Clone(reportClasses), ClassRung0Pass)
	if i := slices.Index(all, c); i >= 0 {
		return i
	}
	return len(all)
}

// classes is the order this report's outcome classes print in.
func (r *Report) classes() []string {
	if r.Rung0Only {
		return rung0Classes
	}
	return reportClasses
}

// percentileMS is the nearest-rank percentile of ds in milliseconds.
func percentileMS(ds []time.Duration, q float64) *int64 {
	if len(ds) == 0 {
		return nil
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	i := int(math.Ceil(q*float64(len(s)))) - 1
	ms := s[max(0, min(i, len(s)-1))].Milliseconds()
	return &ms
}

// Print writes the report as text, or as indented JSON.
func (r *Report) Print(w io.Writer, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	mode := "dry run"
	switch {
	case r.Calibrate:
		mode = "calibration (human-decided findings)"
	case r.Write != nil:
		mode = "run (--yes)"
	}
	if r.Rung0Only {
		mode += ", rung 0 only"
	}
	p("decide %s · recipe %s · model %s", mode, short(r.RecipeID), r.Model)
	if r.Write == nil {
		p(" · seed %q", r.Seed)
	}
	p("\n")
	if r.policyLine != "" {
		p("policy: %s", r.policyLine)
		if r.PolicySource != "" {
			p(" (source %s)", r.PolicySource)
		}
		p("\n")
	}
	if r.Write != nil {
		p("decided %d findings", r.Findings)
		if r.Requested > 0 {
			p(" (--limit %d)", r.Requested)
		}
		p("\n")
	} else {
		p("sampled %d of %d requested · scope %d\n", r.Findings, r.Requested, r.Projection.Backlog)
	}
	if r.Findings == 0 {
		p("\nNo findings in scope.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}

	p("\noutcomes: %s\n", counts(r.Outcomes, r.classes()))
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "outcome\tissue_type\tevidence\tcount")
	for _, c := range r.Cells {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", c.Outcome, c.IssueType, c.Evidence, c.Count)
	}
	_ = tw.Flush()

	p("\ndecision reasons: %s\n", counts(r.Reasons, sortedKeys(r.Reasons)))
	p("rung-0 rejects:   %s\n", counts(r.Rung0Rejects, sortedKeys(r.Rung0Rejects)))
	p("reanchor needed:  %s\n", counts(r.Reanchor, sortedKeys(r.Reanchor)))
	r.Grouping.print(p)
	if r.SpellingSkippedBooks > 0 {
		p("spelling pass:    skipped %d book(s) over a read cap\n", r.SpellingSkippedBooks)
	}
	if l := r.Lexicon; l != nil {
		p("lexicon pass:     %d/%d book(s) with a lexicon · checked %d · supported %d · lifted %d (%s) · below lexicon_apply_p %d · model-rejected %d\n",
			l.WithLexicon, l.Books, l.Checked, l.Supported, sumCounts(l.Lifted), counts(l.Lifted, sortedKeys(l.Lifted)),
			l.BelowP, l.RejectedSupported)
		p("lexicon verdicts: %s\n", counts(l.Verdicts, sortedKeys(l.Verdicts)))
	}
	if r.Rung0Only {
		r.printRung0Only(p)
		_, err := io.WriteString(w, b.String())
		return err
	}

	p("\np histogram (answered %d):\n", r.Jev.Answered)
	for i, n := range r.PHistogram {
		hi := "1.0]"
		if i < pBuckets-1 {
			hi = fmt.Sprintf("%.1f)", float64(i+1)/pBuckets)
		}
		p("  [%.1f,%s %5d", float64(i)/pBuckets, hi, n)
		if w := bar(n, r.PHistogram); w > 0 {
			p(" %s", strings.Repeat("#", w))
		}
		p("\n")
	}

	j := r.Jev
	p("\n%s: asked %d · answered %d · unavailable %d · cache hits %d", r.Model, j.Asked, j.Answered, j.Unavailable, j.CacheHits)
	if r.ConflictAsks > 0 {
		p(" (incl. %d to rank conflicts with findings outside the run)", r.ConflictAsks)
	}
	p("\n")
	if len(j.Errors) > 0 {
		p("%s errors: %s\n", r.Model, counts(j.Errors, sortedKeys(j.Errors)))
	}
	if j.LatencyP50MS != nil {
		p("latency: p50 %dms · p95 %dms (uncached calls)\n", *j.LatencyP50MS, *j.LatencyP95MS)
	}
	p("tokens: %d in · %d out · cost $%.6f\n", j.InputTokens, j.OutputTokens, j.CostUSD)

	if ws := r.Write; ws != nil {
		ws.print(p)
		p("\nUndo with: earmark decide revert --recipe %s --yes (narrow with --finding / --since)\n", r.RecipeID)
		_, err := io.WriteString(w, b.String())
		return err
	}
	pr := r.Projection
	p("\nprojection to the scope (%d findings): %s\n", pr.Backlog, counts(pr.Outcomes, reportClasses))
	if pr.Unprojected > 0 {
		p("  %d findings of issue types not in the sample are not projected\n", pr.Unprojected)
	}
	if pr.CostUSD != nil {
		p("  ~%d model calls · ~$%.2f (cache hits are free)\n", pr.Asked, *pr.CostUSD)
	} else {
		p("  ~%d model calls · cost unknown (no uncached call in the sample)\n", pr.Asked)
	}

	if c := r.Calibration; c != nil {
		c.print(p, reportClasses)
	}
	p("\n(dry run) nothing decided: no finding_events, no state changes. Model answers are cached in fn_calls.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// printRung0Only is the tail of a --rung0-only report: the projection of
// the rung-0 classes, calibration if asked, and the no-call, no-write footer.
func (r *Report) printRung0Only(p func(string, ...any)) {
	pr := r.Projection
	p("\nprojection to the scope (%d findings): %s\n", pr.Backlog, counts(pr.Outcomes, rung0Classes))
	if pr.Unprojected > 0 {
		p("  %d findings of issue types not in the sample are not projected\n", pr.Unprojected)
	}
	if c := r.Calibration; c != nil {
		c.print(p, rung0Classes)
	}
	p("\n(rung 0 only) no model calls, no recipe registered, no decisions written (startup migrations still run).\n")
}

func counts(m map[string]int, keys []string) string {
	if len(keys) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, " · ")
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// bar scales n to at most 40 characters against the largest bucket.
func bar(n int, all []int) int {
	top := 0
	for _, v := range all {
		top = max(top, v)
	}
	if top == 0 {
		return 0
	}
	return int(math.Round(40 * float64(n) / float64(top)))
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// print writes the grouping summary and, in a dry run, one line per group and
// per ranked conflict set.
func (g Grouping) print(p func(string, ...any)) {
	p("\nduplicates grouped: %d group(s) · %d duplicate(s) (agreeing findings: one representative decided, the rest recorded as duplicates)\n",
		g.Groups, g.Duplicates)
	for _, l := range g.GroupLines {
		p("  %s\n", l)
	}
	p("conflicts ranked by p: %d set(s) · %d finding(s) · %d overlap_dup · %d overlap_pending (winner held)",
		g.Conflicts, g.Ranked, g.Losers, g.Pending)
	if g.Unranked > 0 {
		p(" · %d unranked (a member had no p; nothing in them applied)", g.Unranked)
	}
	p("\n")
	for _, l := range g.ConflictLines {
		p("  %s\n", l)
	}
}

// sumCounts is the total of m.
func sumCounts(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}
