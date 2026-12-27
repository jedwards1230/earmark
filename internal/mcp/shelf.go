package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/library"
	"github.com/jedwards1230/earmark/internal/metaprovider"
)

// This file is the show_library tool: the library for a person to look
// through, in the library app (apps.go). It lists the same books as list_books,
// which stays without an app because models call it to resolve titles, often and
// in the middle of other work.

const (
	defaultShelfBooks = 100
	// maxShelfBooks is one page. The app loads the pages after the first
	// itself; 500 books are about 150 KB, far under what hosts accept.
	maxShelfBooks = 500
)

// LibraryOutput is show_library's structured content: one page of books.
type LibraryOutput struct {
	// Author and Series echo the filters the call set.
	Author string        `json:"author,omitempty"`
	Series string        `json:"series,omitempty"`
	Total  int           `json:"total"`
	Offset int           `json:"offset"`
	Books  []LibraryBook `json:"books"`
}

// LibraryBook is one book of the library.
type LibraryBook struct {
	// Dir identifies the book.
	Dir    string `json:"dir"`
	Title  string `json:"title"`
	Author string `json:"author,omitempty"`
	// Ref is what to pass as another tool's `book` argument to get this book:
	// its catalogue id when it has one, which is exact, else its title.
	Ref    string                   `json:"ref"`
	Series []metaprovider.SeriesRef `json:"series,omitempty"`
	// Seconds is the length of the audio files transcribed so far, omitted
	// while that isn't known for any.
	Seconds *float64 `json:"seconds,omitempty"`
	Files   int      `json:"files"`
	Done    int      `json:"done"`
	Failed  int      `json:"failed,omitempty"`
}

// handleShowLibrary returns one page of the library.
func (h *ToolHandlers) handleShowLibrary(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseArgs(req)
	if err != nil {
		return errorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	author := strings.TrimSpace(args.getString("author", ""))
	series := strings.TrimSpace(args.getString("series", ""))
	limit := min(clampLimit(args.getInt("limit", defaultShelfBooks), defaultShelfBooks), maxShelfBooks)
	offset := clampOffset(args.getInt("offset", 0))

	ctx, cancel := context.WithTimeout(ctx, passagesTimeout)
	defer cancel()
	h.logger.Info("Showing library", "author", author, "series", series, "limit", limit, "offset", offset)
	books, total, err := h.db.GetBookSummaries(ctx, db.BookFilter{Query: author, Series: series, Limit: limit, Offset: offset})
	if err != nil {
		h.logger.Error("show library failed", "error", err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errorResult("Loading the library took too long and was stopped. Try again."), nil
		}
		return errorResult(fmt.Sprintf("Failed to load the library: %v", err)), nil
	}

	out := LibraryOutput{Author: author, Series: series, Total: total, Offset: offset, Books: make([]LibraryBook, 0, len(books))}
	for _, b := range books {
		out.Books = append(out.Books, h.libraryBook(ctx, b))
	}
	return structuredResult(out, libraryText(out)), nil
}

func (h *ToolHandlers) libraryBook(ctx context.Context, b db.BookSummary) LibraryBook {
	key, author := h.labels(ctx, b.SamplePath)
	title := cmp.Or(bookTitle(key.title), b.Dir)
	ref := title
	if id := library.ExtractASIN(b.Dir); id != "" {
		ref = "[" + id + "]"
	}
	return LibraryBook{
		Dir: b.Dir, Title: title, Author: author, Ref: ref, Series: bookSeries(b),
		Seconds: b.DurationSeconds, Files: b.Total, Done: b.Done, Failed: b.Failed,
	}
}

// libraryText is the plain rendering for hosts without the app, and what the
// model reads.
func libraryText(out LibraryOutput) string {
	if out.Total == 0 || len(out.Books) == 0 {
		return "No books to show."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Books %d to %d of %d.\n", out.Offset+1, out.Offset+len(out.Books), out.Total)
	for _, bk := range out.Books {
		b.WriteString("\n" + bk.Title)
		if bk.Author != "" {
			b.WriteString(" by " + bk.Author)
		}
		for _, s := range bk.Series {
			b.WriteString(", " + strings.TrimSpace(s.Name+" "+s.Sequence))
		}
		if bk.Done < bk.Files {
			fmt.Fprintf(&b, " (%d of %d audio files transcribed)", bk.Done, bk.Files)
		}
	}
	return b.String()
}
