package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/metaprovider"
)

// passagesDB answers the reads show_passages makes and records which search ran.
type passagesDB struct {
	SimpleMockDB
	hits      []db.SearchResultWithMetadata
	tracks    map[string][]db.RecentJob
	searchErr error
	tracksErr error
	hang      bool // searches wait for their context
	hangPlace bool // track reads wait for their context

	ran   string // "<search>:<dir>"
	limit int
}

func (d *passagesDB) search(ctx context.Context, name string, limit int) ([]db.SearchResultWithMetadata, error) {
	d.ran, d.limit = name, limit
	if d.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return d.hits, d.searchErr
}

func (d *passagesDB) Search(ctx context.Context, _ string, limit int, _ float64) ([]db.SearchResultWithMetadata, error) {
	return d.search(ctx, "meaning:", limit)
}

func (d *passagesDB) SearchInBook(ctx context.Context, _, dir string, limit int, _ float64) ([]db.SearchResultWithMetadata, error) {
	return d.search(ctx, "meaning:"+dir, limit)
}

func (d *passagesDB) TextSearch(ctx context.Context, _ string, limit int) ([]db.SearchResultWithMetadata, error) {
	return d.search(ctx, "words:", limit)
}

func (d *passagesDB) TextSearchInBook(ctx context.Context, dir, _ string, limit int) ([]db.SearchResultWithMetadata, error) {
	return d.search(ctx, "words:"+dir, limit)
}

func (d *passagesDB) GetBookTracks(ctx context.Context, dir string) ([]db.RecentJob, error) {
	if d.hangPlace {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return d.tracks[dir], d.tracksErr
}

func showPassages(t *testing.T, d *passagesDB, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	meta := metaprovider.NewPathProvider(`[{"root":"titled","layout":"author/title"},{"root":"loose","layout":"author"}]`, "/books")
	res, err := NewToolHandlers(d, meta).handleShowPassages(context.Background(), req("show_passages", args))
	if err != nil {
		t.Fatalf("handler returned a protocol error: %v", err)
	}
	return res
}

const (
	whaleDir  = "/books/titled/Ann Author/The Whale [B000000009]"
	letterDir = "/books/titled/Ben Author/Letters"
	looseDir  = "/books/loose/Cat Author"
)

func track(path string, secs float64) db.RecentJob {
	j := db.RecentJob{FilePath: path}
	if secs > 0 {
		j.DurationSeconds = &secs
	}
	return j
}

func hit(id, path string, start, similarity float64, chapter string) db.SearchResultWithMetadata {
	return db.SearchResultWithMetadata{ID: id, FilePath: path, StartSec: start, Similarity: similarity, ChapterTitle: chapter, Content: "text of " + id}
}

// TestShowPassagesGrouping covers the shape the app draws: books in the order
// of their best hit, passages in story order, cleaned titles, and positions on
// the whole book's clock.
func TestShowPassagesGrouping(t *testing.T) {
	d := &passagesDB{
		hits: []db.SearchResultWithMetadata{
			hit("w3", whaleDir+"/2.mp3", 100, 0.9, "The Chase"),
			hit("l1", letterDir+"/1.mp3", 28, 0.8, "7"),
			hit("w1", whaleDir+"/1.mp3", 300, 0.7, "Loomings"),
			hit("w2", whaleDir+"/2.mp3", 20, 0.6, ""),
		},
		tracks: map[string][]db.RecentJob{
			whaleDir:  {track(whaleDir+"/1.mp3", 600), track(whaleDir+"/2.mp3", 400)},
			letterDir: {track(letterDir+"/1.mp3", 280)},
		},
	}
	out := decodePassages(t, showPassages(t, d, map[string]any{"query": "sea"}))

	var got []string
	for _, b := range out.Books {
		for _, p := range b.Passages {
			if p.Position == nil || p.Similarity == nil {
				t.Fatalf("%s has position %v and similarity %v, want both", p.ChunkID, p.Position, p.Similarity)
			}
			got = append(got, fmt.Sprintf("%s/%s/%s/%s/%.2f/%.1f", b.Title, b.Author, p.ChunkID, p.Place, *p.Position, *p.Similarity))
		}
	}
	want := []string{
		"The Whale/Ann Author/w1/Loomings at 5:00/0.30/0.7",
		"The Whale/Ann Author/w2/At 10:20/0.62/0.6",
		"The Whale/Ann Author/w3/The Chase at 11:40/0.70/0.9",
		"Letters/Ben Author/l1/Chapter 7 at 0:28/0.10/0.8",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("passages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if out.Count != 4 || out.By != "meaning" || out.Query != "sea" {
		t.Errorf("count=%d by=%q query=%q", out.Count, out.By, out.Query)
	}
}

// TestShowPassagesUnknownPlaces: a missing track length must not turn into a
// wrong mark or a wrong chapter.
func TestShowPassagesUnknownPlaces(t *testing.T) {
	one, two := whaleDir+"/The Whale [B000000009] - 1.mp3", whaleDir+"/The Whale [B000000009] - 2.mp3"
	tests := []struct {
		name   string
		tracks []db.RecentJob
		err    error
		path   string
		want   string
	}{
		{"an earlier file isn't transcribed", []db.RecentJob{track(one, 0), track(two, 400)}, nil, two, "1:40 into The Whale - 2"},
		{"a later file isn't transcribed", []db.RecentJob{track(one, 600), track(two, 0)}, nil, one, "The Chase at 1:40"},
		{"the track read failed", nil, errors.New("no database"), one, "1:40 into The Whale - 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &passagesDB{
				hits:      []db.SearchResultWithMetadata{hit("w", tt.path, 100, 0.9, "The Chase")},
				tracks:    map[string][]db.RecentJob{whaleDir: tt.tracks},
				tracksErr: tt.err,
			}
			p := decodePassages(t, showPassages(t, d, map[string]any{"query": "sea"})).Books[0].Passages[0]
			if p.Place != tt.want {
				t.Errorf("place = %q, want %q", p.Place, tt.want)
			}
			if p.Position != nil {
				t.Errorf("position = %v, want none: the book's length isn't known", *p.Position)
			}
		})
	}
}

// TestShowPassagesSharedDirectory: an author directory with two books in it is
// two books, each on its own clock, and without chapters (those are stored per
// directory).
func TestShowPassagesSharedDirectory(t *testing.T) {
	first, second := looseDir+"/First Book.m4b", looseDir+"/Second Book.m4b"
	d := &passagesDB{
		hits: []db.SearchResultWithMetadata{
			hit("b", second, 50, 0.9, "A chapter of First Book"),
			hit("a", first, 500, 0.8, "A chapter of First Book"),
		},
		tracks: map[string][]db.RecentJob{looseDir: {track(first, 1000), track(second, 200)}},
	}
	out := decodePassages(t, showPassages(t, d, map[string]any{"query": "sea"}))
	if len(out.Books) != 2 {
		t.Fatalf("got %d books, want 2", len(out.Books))
	}
	for i, want := range []struct {
		title, place string
		position     float64
	}{{"Second Book", "At 0:50", 0.25}, {"First Book", "At 8:20", 0.5}} {
		b := out.Books[i]
		p := b.Passages[0]
		if b.Title != want.title || p.Place != want.place || p.Position == nil || math.Abs(*p.Position-want.position) > 1e-9 {
			t.Errorf("book %d = %q, %q, %v; want %+v", i, b.Title, p.Place, p.Position, want)
		}
	}
}

// TestShowPassagesWordHits: a word hit's score is a trigram rank (about 0.05 on
// an exact match). It must never leave the server as a similarity, and the
// excerpt has to contain the words, wherever they sit in the chunk.
func TestShowPassagesWordHits(t *testing.T) {
	h := hit("w", whaleDir+"/1.mp3", 0, 0.05, "")
	h.Content = strings.Repeat("The boat drifted on without a sound. ", 30) + "Then the bell rang. " + strings.Repeat("Nobody spoke for a while. ", 30)
	res := showPassages(t, &passagesDB{hits: []db.SearchResultWithMetadata{h}}, map[string]any{"query": "the bell, rang", "by": "words"})

	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "similarity") {
		t.Errorf("structured content of a word search mentions a similarity:\n%s", raw)
	}
	p := decodePassages(t, res).Books[0].Passages[0]
	// Two lines on a phone hold about 85 characters.
	if at := strings.Index(p.Preview, "the bell rang"); at < 0 || at+len("the bell rang") > 85 {
		t.Errorf("preview = %q, want the match near its start", p.Preview)
	}
	if p.Text != h.Content {
		t.Error("text is not the whole passage")
	}
}

func TestShowPassagesSearchArguments(t *testing.T) {
	library := []db.BookSummary{{Dir: whaleDir, SamplePath: whaleDir + "/1.mp3"}, {Dir: letterDir, SamplePath: letterDir + "/1.mp3"}}
	tests := []struct {
		name  string
		args  map[string]any
		ran   string
		limit int
	}{
		{"defaults", map[string]any{"query": "q"}, "meaning:", 10},
		{"words", map[string]any{"query": "q", "by": "words"}, "words:", 10},
		{"limit is capped", map[string]any{"query": "q", "limit": 500}, "meaning:", 20},
		{"one book", map[string]any{"query": "q", "book": "the whale"}, "meaning:" + whaleDir, 10},
		{"words in one book", map[string]any{"query": "q", "by": "words", "book": "the whale"}, "words:" + whaleDir, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &passagesDB{SimpleMockDB: SimpleMockDB{bookSummaries: library}}
			if res := showPassages(t, d, tt.args); res.IsError {
				t.Fatalf("tool error: %v", res.Content[0])
			}
			if d.ran != tt.ran || d.limit != tt.limit {
				t.Errorf("ran %q with limit %d, want %q with %d", d.ran, d.limit, tt.ran, tt.limit)
			}
		})
	}
}

func TestShowPassagesErrors(t *testing.T) {
	tests := []struct {
		name string
		db   *passagesDB
		args map[string]any
		want string
	}{
		{"no query", &passagesDB{}, map[string]any{}, "query"},
		{"unknown by", &passagesDB{}, map[string]any{"query": "q", "by": "vibes"}, `"meaning" or "words"`},
		{"unknown book", &passagesDB{}, map[string]any{"query": "q", "book": "Nope"}, "No book matched"},
		{"search failed", &passagesDB{searchErr: errors.New("connection refused")}, map[string]any{"query": "q"}, "connection refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := showPassages(t, tt.db, tt.args)
			if !res.IsError {
				t.Fatal("want a tool error")
			}
			if got := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(got, tt.want) {
				t.Errorf("error = %q, want it to mention %q", got, tt.want)
			}
		})
	}
}

// TestShowPassagesDeadlines: a search that hangs has to end, with a message
// worth showing, before a host gives up on the call at about 27 s. Reads that
// only place the hits may not cost the user the hits.
func TestShowPassagesDeadlines(t *testing.T) {
	t.Run("search", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			begin := time.Now()
			res := showPassages(t, &passagesDB{hang: true}, map[string]any{"query": "q", "by": "words"})
			if took := time.Since(begin); took >= 27*time.Second {
				t.Errorf("took %v", took)
			}
			text := res.Content[0].(*mcp.TextContent).Text
			if !res.IsError || !strings.Contains(text, "too long") || !strings.Contains(text, "name one book") {
				t.Errorf("isError=%v, text=%q", res.IsError, text)
			}
		})
	})
	t.Run("places", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := &passagesDB{hangPlace: true, hits: []db.SearchResultWithMetadata{
				hit("w", whaleDir+"/1.mp3", 1, 0.9, ""), hit("l", letterDir+"/1.mp3", 1, 0.9, ""),
			}}
			begin := time.Now()
			out := decodePassages(t, showPassages(t, d, map[string]any{"query": "q"}))
			if took := time.Since(begin); out.Count != 2 || took > 6*time.Second {
				t.Errorf("got %d passages after %v, want both after about 5 s", out.Count, took)
			}
		})
	})
}

// TestBookTitle: list_books titles carry the catalogue id and search titles may
// not; what a person sees is the same either way.
func TestBookTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Dune [B0011UGNDG]": "Dune",
		"Dune":              "Dune",
		"[B0011UGNDG]":      "[B0011UGNDG]",
	} {
		if got := bookTitle(in); got != want {
			t.Errorf("bookTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
