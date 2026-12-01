// Package prunefncalls implements `earmark prune-fn-calls`: it drops the
// duplicate prompt and reply bodies that cache-hit fn_calls rows carry
// (CONTRACT §1.9 "Pruning cache-hit bodies").
//
// A cache hit is logged as its own fn_calls row, and that row copies both
// bodies from the row it was served from (cached_from). Nothing ever reads a
// hit row's bodies, so they are pure duplication — a sixth of the table on the
// live database. This command overwrites them with a small marker. It never
// deletes a row (four foreign keys point into fn_calls) and never touches a
// source row (that would poison the cache slot).
//
// It mirrors prune-chunks' ergonomics: a dry-run preview unless --yes.
package prunefncalls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/jedwards1230/earmark/internal/config"
	"github.com/jedwards1230/earmark/internal/db"
	"github.com/spf13/cobra"
)

// Pruner is the slice of db.DB this command needs (kept small for testing).
type Pruner interface {
	MeasureFnCallPrune(ctx context.Context, olderThan time.Duration) (db.FnCallPruneScope, error)
	PruneFnCallBodies(ctx context.Context, cutoff time.Time, afterID, throughID int64) (db.FnCallPruneBatch, error)
	VacuumFnCalls(ctx context.Context) error
	FnCallsTableBytes(ctx context.Context) (int64, error)
}

const (
	defaultOlderThan   = 24 * time.Hour
	defaultBatch       = 5000
	defaultVacuumEvery = 20000
)

type options struct {
	yes         bool          // apply; without it the command is a dry-run preview
	olderThan   time.Duration // only rows created before now() minus this
	batch       int64         // ids per window (one short transaction each)
	vacuumEvery int64         // VACUUM (ANALYZE) after this many updated rows
	noVacuum    bool          // never VACUUM (leave it to autovacuum)
}

var opts options

// PruneFnCallsCmd is the cobra command registered in main.
var PruneFnCallsCmd = &cobra.Command{
	Use:   "prune-fn-calls",
	Short: "Drop the duplicate bodies of cache-hit fn_calls rows (dry-run unless --yes)",
	Long: `Overwrite the input and output of cache-hit fn_calls rows with a marker,
{"pruned": "cache_hit; body on cached_from row"}.

A cache hit is logged as its own row (cache_hit = true, cached_from = the row
it was served from) and copies BOTH bodies from that row. Nothing reads a hit
row's bodies: the cache serves only non-hit rows, and every aggregate and the
audit endpoint read metadata only. The row itself — id, cache key, model,
recipe, latency, created_at — and every reference to it stay.

A row is pruned only when it is a successful cache hit older than
--older-than, not already pruned, and its cached_from row is a successful
non-hit row that still holds an output and the SAME input and output (JSONB
equality). Source rows, error rows and recent rows are never touched; nothing
is deleted. A re-run updates nothing new.

The walk goes over the primary key in windows of --batch ids, one short
transaction each (lock_timeout 5s, statement_timeout 30s), up to the highest
id that existed when it started. VACUUM (ANALYZE) fn_calls runs every
--vacuum-every updated rows and at the end (--no-vacuum skips it), giving up
after a 5s lock_timeout; a failed VACUUM is reported, not fatal. It makes the
space reusable by new rows but does not shrink the file. Shrinking needs
VACUUM FULL in a maintenance window — a manual step, see CONTRACT §1.9.
Ctrl-C stops between windows; every committed window stays committed.

Examples:
  earmark prune-fn-calls                         # preview: rows and bytes per fn
  earmark prune-fn-calls --yes                   # prune hits older than 24h
  earmark prune-fn-calls --yes --older-than 168h --no-vacuum`,
	Run: runPrune,
}

func init() {
	f := PruneFnCallsCmd.Flags()
	f.BoolVar(&opts.yes, "yes", false, "apply the prune (otherwise dry-run preview)")
	f.DurationVar(&opts.olderThan, "older-than", defaultOlderThan, "only prune cache-hit rows created at least this long ago")
	f.Int64Var(&opts.batch, "batch", defaultBatch, "ids per window; each window is one short transaction")
	f.Int64Var(&opts.vacuumEvery, "vacuum-every", defaultVacuumEvery, "run VACUUM (ANALYZE) fn_calls after this many updated rows (and at the end)")
	f.BoolVar(&opts.noVacuum, "no-vacuum", false, "never run VACUUM (leave the dead rows to autovacuum)")
}

func runPrune(_ *cobra.Command, _ []string) {
	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}
	database, err := db.New(cfg)
	if err != nil {
		fmt.Printf("Error connecting to database: %v\n", err)
		os.Exit(1)
	}
	defer database.Close()

	// Ctrl-C / SIGTERM stops the walk between windows. Each window is its own
	// transaction, so an interrupted run leaves nothing half-written.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Stdout, database, opts); err != nil {
		fmt.Printf("Error: %v\n", err)
		os.Exit(1)
	}
}

func (o options) validate() error {
	switch {
	case o.olderThan < 0:
		return errors.New("--older-than must not be negative")
	case o.batch < 1:
		return errors.New("--batch must be >= 1")
	case !o.noVacuum && o.vacuumEvery < 1:
		return errors.New("--vacuum-every must be >= 1 (or pass --no-vacuum)")
	}
	return nil
}

// mb renders bytes as decimal megabytes, the unit the sizes are quoted in.
func mb(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/1e6) }

// tally is what an apply run did.
type tally struct {
	rows, before, after          int64
	windows, vacuums, vacuumFail int
}

// run holds the testable logic: validate flags, measure, then (under --yes)
// walk the id windows.
func run(ctx context.Context, out io.Writer, p Pruner, o options) error {
	pf := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	if err := o.validate(); err != nil {
		return err
	}

	scope, err := p.MeasureFnCallPrune(ctx, o.olderThan)
	if err != nil {
		return err
	}
	printScope(out, scope)
	if scope.Rows() == 0 {
		pf("Nothing to prune.\n")
		return nil
	}
	if !o.yes {
		pf("\n(dry-run) nothing written. Pass --yes to overwrite the input/output of %d cache-hit row(s) (%s) with the pruned marker.\n",
			scope.Rows(), mb(scope.Bytes()))
		return nil
	}

	t, err := walk(ctx, out, p, scope, o)
	pf("\nUpdated %d row(s) in %d window(s): body bytes %s → %s (estimate, as stored); %d VACUUM run(s).\n",
		t.rows, t.windows, mb(t.before), mb(t.after), t.vacuums)
	if t.vacuumFail > 0 {
		pf("%d VACUUM run(s) failed: the pruned rows' space is reclaimed by autovacuum, or run VACUUM (ANALYZE) fn_calls by hand.\n",
			t.vacuumFail)
	}
	if err != nil {
		if ctx.Err() != nil {
			pf("Interrupted: committed windows stay pruned; re-run to finish (it skips pruned rows).\n")
		}
		return err
	}
	if size, serr := p.FnCallsTableBytes(ctx); serr == nil {
		pf("fn_calls on disk: %s before, %s after. VACUUM makes the space reusable; it does not shrink the file (VACUUM FULL: CONTRACT §1.9).\n",
			mb(scope.TableBytes), mb(size))
	} else {
		pf("fn_calls size after the run unavailable: %v\n", serr)
	}
	return nil
}

// walk prunes the id windows (MinID-1, MaxID] of the scope, VACUUMing as it
// goes. It returns what it did even when it stops on an error.
func walk(ctx context.Context, out io.Writer, p Pruner, scope db.FnCallPruneScope, o options) (tally, error) {
	pf := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	var t tally
	var sinceVacuum int64
	// vacuum runs one VACUUM. A failure (a lock timeout behind DDL, say) does
	// not stop the walk — the prune is the work, the VACUUM only housekeeping —
	// it is reported and retried after the next --vacuum-every rows. Only an
	// interrupted run returns an error.
	vacuum := func() error {
		if err := ctx.Err(); err != nil {
			return err // interrupted: leave the dead rows to autovacuum
		}
		sinceVacuum = 0
		start := time.Now()
		if err := p.VacuumFnCalls(ctx); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			t.vacuumFail++
			pf("  VACUUM (ANALYZE) fn_calls failed, continuing: %v\n", err)
			return nil
		}
		t.vacuums++
		pf("  VACUUM (ANALYZE) fn_calls: %s\n", time.Since(start).Round(time.Millisecond))
		return nil
	}

	end := scope.MaxID()
	for lo := scope.MinID() - 1; lo < end; {
		if err := ctx.Err(); err != nil {
			return t, err
		}
		hi := min(lo+o.batch, end)
		b, err := p.PruneFnCallBodies(ctx, scope.Cutoff, lo, hi)
		if err != nil {
			if errors.Is(err, db.ErrFnCallPruneCommitUnknown) {
				// The commit may have landed with its reply lost; a re-run
				// settles it (pruned rows are skipped).
				pf("  ids (%d, %d]: outcome unknown (the commit failed; not counted below) — re-run to settle it\n", lo, hi)
			} else {
				pf("  ids (%d, %d]: not committed\n", lo, hi)
			}
			return t, err
		}
		t.windows++
		t.rows += b.Rows
		t.before += b.BytesBefore
		t.after += b.BytesAfter
		sinceVacuum += b.Rows
		if b.Rows > 0 {
			pf("  ids (%d, %d]: %d row(s), %s → %s\n", lo, hi, b.Rows, mb(b.BytesBefore), mb(b.BytesAfter))
		}
		lo = hi
		if !o.noVacuum && sinceVacuum >= o.vacuumEvery {
			if err := vacuum(); err != nil {
				return t, err
			}
		}
	}
	if !o.noVacuum && sinceVacuum > 0 {
		if err := vacuum(); err != nil {
			return t, err
		}
	}
	return t, nil
}

func printScope(out io.Writer, s db.FnCallPruneScope) {
	pf := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	pf("fn_calls: %s on disk (heap + TOAST + indexes), ids up to %d.\n", mb(s.TableBytes), s.CeilingID)
	pf("Cache-hit rows created before %s whose body lives on their cached_from row:\n\n",
		s.Cutoff.UTC().Format(time.RFC3339))
	if len(s.ByFn) == 0 {
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	_, _ = fmt.Fprintln(tw, "fn\trows\tinput\toutput\tids\t")
	var in, outB int64
	for _, f := range s.ByFn {
		in += f.InputBytes
		outB += f.OutputBytes
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%d–%d\t\n", f.Fn, f.Rows, mb(f.InputBytes), mb(f.OutputBytes), f.MinID, f.MaxID)
	}
	_, _ = fmt.Fprintf(tw, "all\t%d\t%s\t%s\t%d–%d\t\n", s.Rows(), mb(in), mb(outB), s.MinID(), s.MaxID())
	_ = tw.Flush()
}
