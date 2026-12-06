package lexicon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	earmarklog "github.com/jedwards1230/earmark/internal/log"
	"github.com/jedwards1230/earmark/internal/recipe"
)

// statusFlags are `lexicon status`'s flags.
type statusFlags struct {
	book    string
	json    bool
	limit   int
	timeout time.Duration
}

var stFlags statusFlags

var statusCmd = &cobra.Command{
	Use:   "status [--book <book_dir>] [--json] [--limit N]",
	Short: "Which books need a lexicon, or a redo with theirs",
	Long: `status classifies the library's books by their lexicon (CONTRACT §2.21
"Coverage") and lists the ones that need work, worst first:

  failed      the newest stored-mode generation failed (its error class shown)
  no_lexicon  the book has transcripts and no stored lexicon
  redo        the book has a lexicon, and transcripts made without it
              (transcripts.lexicon_id NULL or another lexicon's id): they
              need transcribing again for the lexicon to help
  not_applied as redo, but no ASR runner applies lexicons (none reported
              appliesLexicons in the last 7 days; ASR_BIASING_ENABLED is
              off): a requeue would transcribe without it again, so it is
              not listed as work
  ok          every transcript carries the current lexicon

The runner records the lexicon it boosted with (transcripts.lexicon_id) only
when word-boosting ran with it. The counts are the same as GET /api/v1/status
"lexicons". With --book, that one book is listed whatever its state.
Read-only.

Examples:
  earmark lexicon status
  earmark lexicon status --book "/books/E.R. Eddison/The Worm Ouroboros" --json`,
	Args: cobra.NoArgs,
	Run:  runStatus,
}

func initStatusFlags() {
	f := statusCmd.Flags()
	f.StringVar(&stFlags.book, "book", "", "one book directory, absolute; a trailing slash is ignored (default: the whole library)")
	f.BoolVar(&stFlags.json, "json", false, "print JSON")
	f.IntVar(&stFlags.limit, "limit", 50, fmt.Sprintf("books to list, 0..%d (0: counts only)", db.MaxLexiconCoverageBooks))
	f.DurationVar(&stFlags.timeout, "timeout", 30*time.Second, "deadline of the read")
}

// coverageReader is the read `lexicon status` makes (*db.DB implements it).
type coverageReader interface {
	LexiconCoverage(ctx context.Context, bookDir string, limit int) (db.LexiconCoverage, error)
}

// StatusOutput is `lexicon status --json`.
type StatusOutput struct {
	// Enabled reports whether the lexicon step has an endpoint (AI_ROLES.lexicon
	// or a lexicon model setting); Step describes it, or why it is off.
	Enabled bool   `json:"enabled"`
	Step    string `json:"step"`
	db.LexiconCoverage
}

func runStatus(cmd *cobra.Command, _ []string) {
	earmarklog.SetOutput(os.Stderr)
	f := stFlags
	exitOn(validateStatus(f), 2)
	cfg, err := config.LoadConfig()
	exitOn(err, 1)
	database, err := db.New(cfg)
	exitOn(err, 1)
	defer database.Close()

	ctx, cancel := context.WithTimeout(cmd.Context(), f.timeout)
	defer cancel()
	enabled, step := lexiconStep(ctx, database, cfg)
	exitOn(Status(ctx, os.Stdout, database, enabled, step, f), 1)
}

func validateStatus(f statusFlags) error {
	if f.limit < 0 || f.limit > db.MaxLexiconCoverageBooks {
		return fmt.Errorf("--limit must be 0..%d", db.MaxLexiconCoverageBooks)
	}
	if f.timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	return nil
}

// lexiconStep reports whether the lexicon step is on in the effective config
// (the lexicon model setting applied) and describes it. An unreadable or
// invalid setting reads as off, with the reason.
func lexiconStep(ctx context.Context, r db.SettingsReader, cfg *config.Config) (bool, string) {
	eff, err := db.ResolveStep(ctx, r, cfg, recipe.StepLexicon, "", "")
	if err != nil {
		return false, "off: " + err.Error()
	}
	if _, ok := eff.LexiconEndpoint(); !ok {
		return false, "off: no lexicon endpoint (AI_ROLES.lexicon unbound, no lexicon model setting)"
	}
	return true, eff.DescribeStep(recipe.StepLexicon)
}

// Status reads the coverage and prints it: a summary and the books that need
// work, or JSON.
func Status(ctx context.Context, out io.Writer, s coverageReader, enabled bool, step string, f statusFlags) error {
	c, err := s.LexiconCoverage(ctx, strings.TrimSpace(f.book), f.limit)
	if err != nil {
		return err
	}
	if f.json {
		return writeJSON(out, StatusOutput{Enabled: enabled, Step: step, LexiconCoverage: c})
	}
	state := "enabled"
	if !enabled {
		state = "DISABLED"
	}
	w := &errWriter{w: out}
	w.printf("lexicon step: %s (%s)\n", state, step)
	w.printf("books %d · with a lexicon %d · no lexicon %d · redo %d books (%d transcripts) · newest generation failed %d\n",
		c.Books, c.WithLexicon, c.NoLexicon, c.RedoBooks, c.RedoTranscripts, c.FailedBooks)
	if c.RunnerApplies {
		w.printf("asr runner: applies lexicons\n")
	} else {
		w.printf("asr runner: none applies lexicons (ASR_BIASING_ENABLED off) · not applied %d books: "+
			"their lexicon exists but a requeue would not use it, so they are not listed as redo\n", c.NotAppliedBooks)
	}
	// The counts are scoped to --book, so they say whether the book has
	// anything; the list may be empty only because --limit 0 asked for none.
	if f.book != "" && c.Books == 0 {
		w.printf("no transcripts, lexicon or failure for this book\n")
		return w.err
	}
	if len(c.List) == 0 {
		return w.err
	}
	w.printf("\n")
	tab := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	tw := &errWriter{w: tab}
	tw.printf("STATUS\tTRANSCRIPTS\tREASON\tBOOK\n")
	for _, b := range c.List {
		tw.printf("%s\t%d\t%s\t%s\n", b.Status, b.Transcripts, statusReason(b), b.BookDir)
	}
	if tw.err != nil {
		return tw.err
	}
	if err := tab.Flush(); err != nil {
		return err
	}
	if f.book == "" && int64(len(c.List)) < c.NeedingWork {
		w.printf("(the first %d of %d books needing work listed; --limit for more)\n", len(c.List), c.NeedingWork)
	}
	return w.err
}

// errWriter keeps the first write error, so a report is a run of printf
// calls checked once.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	e.err = err
	return n, err
}

func (e *errWriter) printf(format string, a ...any) {
	if e.err == nil {
		_, e.err = fmt.Fprintf(e.w, format, a...)
	}
}

// statusReason says why a book needs work.
func statusReason(b db.LexiconBook) string {
	switch b.Status {
	case db.LexiconFailed:
		r := fmt.Sprintf("newest generation failed (%s) %s", b.FailureClass, b.FailedAt.UTC().Format(time.RFC3339))
		if b.LexiconID != nil {
			r += fmt.Sprintf("; lexicon #%d older", *b.LexiconID)
		}
		return r
	case db.LexiconMissing:
		return "transcribed without a lexicon; none stored"
	case db.LexiconRedo:
		return fmt.Sprintf("%d of %d transcripts not made with lexicon #%d", b.Stale, b.Transcripts, *b.LexiconID)
	case db.LexiconNotApplied:
		return fmt.Sprintf("%d of %d transcripts not made with lexicon #%d; no runner applies lexicons yet",
			b.Stale, b.Transcripts, *b.LexiconID)
	}
	if b.LexiconID != nil {
		return fmt.Sprintf("every transcript made with lexicon #%d", *b.LexiconID)
	}
	return "nothing to do"
}
