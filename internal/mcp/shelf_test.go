package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/metaprovider"
)

// shelfDB serves fixed books and records the filter it was asked with.
type shelfDB struct {
	SimpleMockDB
	books  []db.BookSummary
	total  int
	err    error
	hang   bool
	filter db.BookFilter
}

func (d *shelfDB) GetBookSummaries(ctx context.Context, f db.BookFilter) ([]db.BookSummary, int, error) {
	d.filter = f
	if d.hang {
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}
	return d.books, d.total, d.err
}

func showLibrary(t *testing.T, d *shelfDB, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	meta := metaprovider.NewPathProvider(`[{"root":"titled","layout":"author/title"}]`, "/books")
	res, err := NewToolHandlers(d, meta).handleShowLibrary(context.Background(), req("show_library", args))
	if err != nil {
		t.Fatalf("handler returned a protocol error: %v", err)
	}
	return res
}

func libraryOutput(t *testing.T, res *mcp.CallToolResult) LibraryOutput {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", res.Content[0].(*mcp.TextContent).Text)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out LibraryOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestShowLibraryBooks covers what the app draws: titles without the catalogue
// id, the exact reference for other tools, every series, and progress.
func TestShowLibraryBooks(t *testing.T) {
	series, secs := "Whales #1, The Sea", 3600.0
	d := &shelfDB{total: 9, books: []db.BookSummary{
		{Dir: whaleDir, SamplePath: whaleDir + "/1.mp3", Total: 3, Done: 2, Failed: 1, Series: &series, DurationSeconds: &secs},
		{Dir: letterDir, SamplePath: letterDir + "/1.mp3", Total: 1},
	}}
	out := libraryOutput(t, showLibrary(t, d, map[string]any{"offset": 4}))
	want := LibraryOutput{Total: 9, Offset: 4, Books: []LibraryBook{
		{
			Dir: whaleDir, Title: "The Whale", Author: "Ann Author", Ref: "[B000000009]",
			Series:  []metaprovider.SeriesRef{{Name: "Whales", Sequence: "1"}, {Name: "The Sea"}},
			Seconds: &secs, Files: 3, Done: 2, Failed: 1,
		},
		{Dir: letterDir, Title: "Letters", Author: "Ben Author", Ref: "Letters", Files: 1},
	}}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("got  %+v\nwant %+v", out, want)
	}
	text := showLibrary(t, d, map[string]any{"offset": 4}).Content[0].(*mcp.TextContent).Text
	if want := "Books 5 to 6 of 9.\n\nThe Whale by Ann Author, Whales 1, The Sea (2 of 3 audio files transcribed)\nLetters"; !strings.HasPrefix(text, want) {
		t.Errorf("text = %q, want it to start with %q", text, want)
	}
}

// TestLibraryRefResolves: the reference really gets the book, also when another
// title contains it.
func TestLibraryRefResolves(t *testing.T) {
	sequel := "/books/titled/Ann Author/The Whale Returns [B000000010]"
	d := &shelfDB{total: 2, books: []db.BookSummary{
		{Dir: whaleDir, SamplePath: whaleDir + "/1.mp3", Total: 1, Done: 1},
		{Dir: sequel, SamplePath: sequel + "/1.mp3", Total: 1, Done: 1},
	}}
	meta := metaprovider.NewPathProvider(`[{"root":"titled","layout":"author/title"}]`, "/books")
	for _, b := range libraryOutput(t, showLibrary(t, d, nil)).Books {
		dir, errResult := NewToolHandlers(d, meta).resolveBookDir(context.Background(), b.Ref)
		if errResult != nil || dir != b.Dir {
			t.Errorf("ref %q resolved to %q, want %q", b.Ref, dir, b.Dir)
		}
	}
}

func TestShowLibraryArguments(t *testing.T) {
	for _, tt := range []struct {
		args map[string]any
		want db.BookFilter
	}{
		{nil, db.BookFilter{Limit: defaultShelfBooks}},
		{map[string]any{"author": " Austen ", "limit": 20, "offset": 40}, db.BookFilter{Query: "Austen", Limit: 20, Offset: 40}},
		{map[string]any{"series": "Oz", "limit": 900, "offset": -1}, db.BookFilter{Series: "Oz", Limit: maxShelfBooks}},
	} {
		d := &shelfDB{}
		out := libraryOutput(t, showLibrary(t, d, tt.args))
		if d.filter != tt.want {
			t.Errorf("%v asked for %+v, want %+v", tt.args, d.filter, tt.want)
		}
		if out.Books == nil {
			t.Errorf("%v: books is null, want an empty list", tt.args)
		}
	}
}

func TestShowLibraryErrors(t *testing.T) {
	res := showLibrary(t, &shelfDB{err: errors.New("boom")}, nil)
	if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || text != "Failed to load the library: boom" {
		t.Errorf("isError=%v text=%q", res.IsError, text)
	}
	synctest.Test(t, func(t *testing.T) {
		res := showLibrary(t, &shelfDB{hang: true}, nil)
		if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, "took too long") {
			t.Errorf("isError=%v text=%q", res.IsError, text)
		}
	})
}

// TestDemoLibrary: the classics scenario is the library the view is developed
// against.
func TestDemoLibrary(t *testing.T) {
	session := connectCapabilitiesInMemory(t, newDemoServer(":0", "classics").server)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "show_library", Arguments: map[string]any{"limit": 500}})
	if err != nil {
		t.Fatal(err)
	}
	out := libraryOutput(t, res)
	if out.Total != 23 || len(out.Books) != 23 {
		t.Errorf("got %d of %d books, want all 23", len(out.Books), out.Total)
	}
}
