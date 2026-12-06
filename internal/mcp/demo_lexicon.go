package mcp

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jedwards1230/earmark/internal/db"
)

// LexiconCoverage is the lexicon coverage fixture (CONTRACT §2.21
// "Coverage"), built from the demo library (demoBooks) so the counts name
// real demo books: Project Hail Mary's one transcript was made with its
// lexicon (ok), Dune has a lexicon its 22 transcripts predate (redo), and the
// other transcribed books have none. The failed scenario is the one where
// things went wrong: Noise's newest generation failed (invalid_reply) and no
// runner applies lexicons, so Dune is not_applied instead of a redo. The empty
// scenario has no books and no runner.
func (d demoDB) LexiconCoverage(_ context.Context, bookDir string, limit int) (db.LexiconCoverage, error) {
	bookDir, err := db.CleanBookDir(bookDir) // the real read's normalisation
	if err != nil {
		return db.LexiconCoverage{}, err
	}
	c := db.LexiconCoverage{List: []db.LexiconBook{}}
	if d.scenario == "empty" {
		return c, nil
	}
	c.RunnerApplies = d.scenario != "failed"
	now := time.Now().UTC()
	at := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	lexicons := map[string]int64{
		"/books/audio-libation/Andy Weir/Project Hail Mary [B08GB58KD5]": 1,
		"/books/audio-libation/Frank Herbert/Dune [B0011UGNDG]":          2,
	}
	var books []db.LexiconBook
	for _, b := range demoBooks() {
		if b.Done == 0 || (bookDir != "" && b.Dir != bookDir) {
			continue
		}
		lb := db.LexiconBook{BookDir: b.Dir, Transcripts: int64(b.Done)}
		if id, ok := lexicons[b.Dir]; ok {
			lb.LexiconID, lb.LexiconAt = &id, at(time.Duration(id)*24*time.Hour)
			if id == 2 {
				lb.Stale = lb.Transcripts
			}
		}
		failed := d.scenario == "failed" && b.Dir == "/books/audio-libation/Daniel Kahneman/Noise [1984832069]"
		if failed {
			lb.FailedAt, lb.FailureClass = at(2*time.Hour), "invalid_reply"
		}
		lb.Status = db.ClassifyLexiconBook(lb.Transcripts, lb.Stale, lb.LexiconID != nil, failed, c.RunnerApplies)
		books = append(books, lb)

		c.Books++
		switch {
		case lb.LexiconID != nil:
			c.WithLexicon++
		case lb.Transcripts > 0:
			c.NoLexicon++
		}
		switch {
		case lb.LexiconID == nil || lb.Stale == 0:
		case c.RunnerApplies:
			c.RedoBooks++
			c.RedoTranscripts += lb.Stale
		default:
			c.NotAppliedBooks++
		}
		if failed {
			c.FailedBooks++
		}
		if lexiconWork(lb.Status) {
			c.NeedingWork++
		}
	}
	rank := map[string]int{db.LexiconFailed: 0, db.LexiconMissing: 1, db.LexiconRedo: 2, db.LexiconNotApplied: 3, db.LexiconOK: 4}
	slices.SortStableFunc(books, func(a, b db.LexiconBook) int { return cmp.Compare(rank[a.Status], rank[b.Status]) })
	for _, b := range books {
		if len(c.List) == limit {
			break
		}
		if bookDir != "" || lexiconWork(b.Status) {
			c.List = append(c.List, b)
		}
	}
	return c, nil
}

// lexiconWork reports whether a book in this state is on the worklist: not
// ok, and not not_applied (nothing to requeue until a runner applies
// lexicons).
func lexiconWork(status string) bool {
	return status != db.LexiconOK && status != db.LexiconNotApplied
}
