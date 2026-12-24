package db

import (
	"strings"
	"testing"
)

func TestBenchQueryValidate(t *testing.T) {
	ok := func() BenchQuery {
		tq := "a quote"
		return BenchQuery{Set: "ic", ID: "b-q01", Book: "b", BookDir: "/books/A/B", Type: "quote",
			Query: "a quote", TextQuery: &tq, Anchor: "a quote"}
	}
	if err := ok().Validate(); err != nil {
		t.Fatalf("valid query: %v", err)
	}
	empty := ""
	long := strings.Repeat("x", 1001)
	for name, tc := range map[string]struct {
		mut  func(*BenchQuery)
		want string
	}{
		"bad set":         {func(q *BenchQuery) { q.Set = "In-Copyright" }, "query set"},
		"empty id":        {func(q *BenchQuery) { q.ID = "" }, "id"},
		"empty book":      {func(q *BenchQuery) { q.Book = "" }, "book"},
		"empty dir":       {func(q *BenchQuery) { q.BookDir = " " }, "book_dir"},
		"bad type":        {func(q *BenchQuery) { q.Type = "summary" }, "type"},
		"empty query":     {func(q *BenchQuery) { q.Query = "" }, "query"},
		"long query":      {func(q *BenchQuery) { q.Query = long }, "query"},
		"empty textquery": {func(q *BenchQuery) { q.TextQuery = &empty }, "text_query"},
		"empty anchor":    {func(q *BenchQuery) { q.Anchor = "" }, "anchor"},
	} {
		t.Run(name, func(t *testing.T) {
			q := ok()
			tc.mut(&q)
			err := q.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want an error naming %q", err, tc.want)
			}
		})
	}
	q := ok()
	q.TextQuery = nil
	if err := q.Validate(); err != nil {
		t.Errorf("no text_query is valid: %v", err)
	}
}
