package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/library"
)

// This file is the show_passages tool: the same search as
// semantic_search_audiobooks / text_search_audiobooks, shaped for a person
// instead of a model. Hits are grouped by book, each says where in the book it
// falls, and the passages app (apps.go) draws the result. It is its own tool
// because the search tools are called over and over while a model looks around,
// and an app attached to them would open once per try.

const (
	// byMeaning and byWords are the values of show_passages' `by` argument.
	byMeaning = "meaning"
	byWords   = "words"

	defaultPassages = 10
	// maxPassages keeps the page readable, and bounds the per-book track reads.
	maxPassages = 20

	// passagesTimeout stays under the time a host gives a call made by an app
	// (about 27 s), so a slow search ends in our own message instead of the
	// host's.
	passagesTimeout = 25 * time.Second
	// placesTimeout bounds the reads that only locate the hits. When it runs
	// out the passages are shown without marks.
	placesTimeout = 5 * time.Second

	// passagePreviewChars caps the text result's line per passage.
	passagePreviewChars = 220
	// wordPreviewChars caps the excerpt around a word hit. The app shows two
	// lines of it, about 85 characters on a phone, and the match is in the
	// middle, so a longer excerpt would cut off the match itself.
	wordPreviewChars = 120
)

// PassagesOutput is show_passages' structured content.
type PassagesOutput struct {
	Query string `json:"query"`
	// By is how the passages were found: "meaning" or "words".
	By string `json:"by"`
	// Book echoes the `book` argument when the search was scoped to one title.
	Book  string         `json:"book,omitempty"`
	Count int            `json:"count"`
	Books []PassagesBook `json:"books"`
}

// PassagesBook is one book with hits. Books are ordered by their best hit, the
// passages inside a book by where they come in it.
type PassagesBook struct {
	Title    string    `json:"title"`
	Author   string    `json:"author,omitempty"`
	Passages []Passage `json:"passages"`
}

// Passage is one hit: a chunk, identified for get_chunk_context by ChunkID.
type Passage struct {
	ChunkID string `json:"chunkID"`
	Text    string `json:"text"`
	// Preview is an excerpt around the matched words. Set for word hits whose
	// text is longer than the excerpt; the match may sit anywhere in a chunk.
	Preview string `json:"preview,omitempty"`
	// Place says where the passage is, ready to show: "Letter 2 at 0:28".
	Place string `json:"place"`
	// Position is how far into the book the passage starts, 0 to 1. Omitted
	// when the book's length isn't known, e.g. while it is still transcribing.
	Position *float64 `json:"position,omitempty"`
	// Similarity is the cosine similarity of a meaning hit. Never set for word
	// hits: their rank is a trigram score that says nothing about closeness.
	Similarity *float64 `json:"similarity,omitempty"`
}

// handleShowPassages runs one search and returns its hits grouped by book.
func (h *ToolHandlers) handleShowPassages(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseArgs(req)
	if err != nil {
		return errorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	query, err := args.requireString("query")
	if err != nil {
		return errorResult(fmt.Sprintf("Missing or invalid query parameter: %v", err)), nil
	}
	by := cmp.Or(strings.ToLower(strings.TrimSpace(args.getString("by", ""))), byMeaning)
	if by != byMeaning && by != byWords {
		return errorResult(fmt.Sprintf("Unknown `by` value %q: use %q or %q.", by, byMeaning, byWords)), nil
	}
	book := strings.TrimSpace(args.getString("book", ""))
	limit := min(clampLimit(args.getInt("limit", defaultPassages), defaultPassages), maxPassages)

	ctx, cancel := context.WithTimeout(ctx, passagesTimeout)
	defer cancel()

	dir := ""
	if book != "" {
		var errResult *mcp.CallToolResult
		if dir, errResult = h.resolveBookDir(ctx, book); errResult != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return passagesTooSlow(book), nil
			}
			return errResult, nil
		}
	}

	h.logger.Info("Showing passages", "query", query, "by", by, "book", book, "dir", dir, "limit", limit)
	results, err := h.searchPassages(ctx, query, by, dir, limit)
	if err != nil {
		h.logger.Error("Passage search failed", "by", by, "error", err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return passagesTooSlow(book), nil
		}
		return errorResult(fmt.Sprintf("Search failed: %v", err)), nil
	}

	out := PassagesOutput{Query: query, By: by, Book: book, Count: len(results), Books: h.groupPassages(ctx, results, by, query)}
	return structuredResult(out, passagesText(out)), nil
}

// passagesTooSlow is the result of a search that ran out of time. A search
// over the whole library is the slow kind, so it suggests naming a book unless
// the caller already did.
func passagesTooSlow(book string) *mcp.CallToolResult {
	msg := "The search took too long and was stopped. Try again"
	if book == "" {
		msg += ", or name one book to search only that"
	}
	return errorResult(msg + ".")
}

// searchPassages picks the database search for `by`, scoped to dir when set.
func (h *ToolHandlers) searchPassages(ctx context.Context, query, by, dir string, limit int) ([]db.SearchResultWithMetadata, error) {
	const threshold = 0.3 // semantic_search_audiobooks' default
	switch {
	case by == byWords && dir != "":
		return h.db.TextSearchInBook(ctx, dir, query, limit)
	case by == byWords:
		return h.db.TextSearch(ctx, query, limit)
	case dir != "":
		return h.db.SearchInBook(ctx, query, dir, limit, threshold)
	default:
		return h.db.Search(ctx, query, limit, threshold)
	}
}

// bookKey identifies a book among hits. The directory alone is not enough: an
// author directory can hold the loose files of several books.
type bookKey struct{ dir, title string }

// labels returns the book key and author of an audio file. The title is raw
// (it may carry a catalogue id); bookTitle makes it presentable.
func (h *ToolHandlers) labels(ctx context.Context, filePath string) (bookKey, string) {
	m, _ := h.meta.Lookup(ctx, filePath, filePath)
	return bookKey{dir: filepath.Dir(filePath), title: m.Title}, m.Author
}

// bookTitle is the title to show a person: the catalogue id ("[B08GB58KD5]")
// goes, and a title that was nothing but an id stays as it is. Every app uses
// it, so a book is called the same everywhere.
func bookTitle(title string) string {
	return cmp.Or(library.StripASIN(title), title)
}

// groupPassages turns ranked hits into books, best book first, with each
// book's passages in story order.
func (h *ToolHandlers) groupPassages(ctx context.Context, results []db.SearchResultWithMetadata, by, query string) []PassagesBook {
	type group struct {
		key    bookKey
		author string
		hits   []db.SearchResultWithMetadata
	}
	var groups []*group
	byKey := make(map[bookKey]*group)
	for _, r := range results {
		key, author := h.labels(ctx, r.FilePath)
		g, ok := byKey[key]
		if !ok {
			g = &group{key: key, author: author}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.hits = append(g.hits, r)
	}

	placesCtx, cancel := context.WithTimeout(ctx, placesTimeout)
	defer cancel()

	books := make([]PassagesBook, 0, len(groups))
	for _, g := range groups {
		tl := h.bookTimeline(placesCtx, g.key)
		slices.SortStableFunc(g.hits, func(a, b db.SearchResultWithMetadata) int {
			return cmp.Or(tl.compareTracks(a.FilePath, b.FilePath), cmp.Compare(a.StartSec, b.StartSec))
		})
		b := PassagesBook{Title: bookTitle(g.key.title), Author: g.author, Passages: make([]Passage, 0, len(g.hits))}
		for _, r := range g.hits {
			p := Passage{ChunkID: r.ID, Text: r.Content, Place: tl.place(r), Position: tl.position(r)}
			if by == byWords {
				if excerpt, cut := makeSnippet(r.Content, query, wordPreviewChars, searchText); cut {
					p.Preview = excerpt
				}
			} else {
				p.Similarity = &r.Similarity
			}
			b.Passages = append(b.Passages, p)
		}
		books = append(books, b)
	}
	return books
}

// timeline places the tracks of one book on the book's own clock.
type timeline struct {
	tracks []db.RecentJob     // the book's tracks, in order
	order  map[string]int     // track path → index in tracks
	start  map[string]float64 // track path → seconds before it; only while every earlier length is known
	total  float64            // whole length in seconds; 0 when any track's length is unknown
	// shared is set when the directory also holds other books. Chapters are
	// stored per directory, so there they can't be trusted to be this book's.
	shared bool
}

// bookTimeline reads the book's tracks and lays them end to end. A failed read
// gives an empty timeline: the passages still show, only without marks.
func (h *ToolHandlers) bookTimeline(ctx context.Context, key bookKey) timeline {
	tl := timeline{order: map[string]int{}, start: map[string]float64{}}
	tracks, err := h.db.GetBookTracks(ctx, key.dir)
	if err != nil {
		h.logger.Warn("book track lookup failed, passages shown without their position", "dir", key.dir, "error", err)
		return tl
	}
	at, known := 0.0, true
	for _, t := range tracks {
		if k, _ := h.labels(ctx, t.FilePath); k != key {
			tl.shared = true
			continue
		}
		tl.order[t.FilePath] = len(tl.tracks)
		tl.tracks = append(tl.tracks, t)
		if known {
			tl.start[t.FilePath] = at
		}
		if t.DurationSeconds == nil || *t.DurationSeconds <= 0 {
			known = false
			continue
		}
		at += *t.DurationSeconds
	}
	if known {
		tl.total = at
	}
	return tl
}

// compareTracks orders two track paths as the book does, by name when the
// timeline doesn't have both.
func (tl timeline) compareTracks(a, b string) int {
	ai, aok := tl.order[a]
	bi, bok := tl.order[b]
	if aok && bok {
		return cmp.Compare(ai, bi)
	}
	return cmp.Compare(a, b)
}

// position is how far into the book a hit starts, nil when that isn't known.
func (tl timeline) position(r db.SearchResultWithMetadata) *float64 {
	start, ok := tl.start[r.FilePath]
	if !ok || tl.total <= 0 {
		return nil
	}
	p := min((start+r.StartSec)/tl.total, 1)
	return &p
}

// place says where a hit is. With the track's start known that is the chapter
// and the time in the book. Otherwise it is the time in the audio file: the
// chapter comes from the same sum of track lengths, so it would be a guess too.
func (tl timeline) place(r db.SearchResultWithMetadata) string {
	section := tl.section(r)
	start, ok := tl.start[r.FilePath]
	switch {
	case !ok:
		return clock(r.StartSec) + " into " + section
	case section == "":
		return "At " + clock(start+r.StartSec)
	default:
		return section + " at " + clock(start+r.StartSec)
	}
}

// section names the part of the book a hit is in: its chapter, or the audio
// file when the chapter would be a guess (see place). "" when the book has no
// chapter names to trust.
func (tl timeline) section(r db.SearchResultWithMetadata) string {
	if _, ok := tl.start[r.FilePath]; !ok {
		name := filepath.Base(r.FilePath)
		return bookTitle(strings.TrimSuffix(name, filepath.Ext(name)))
	}
	chapter := strings.TrimSpace(r.ChapterTitle)
	if chapter == "" || tl.shared {
		return ""
	}
	if strings.Trim(chapter, "0123456789") == "" {
		return "Chapter " + chapter
	}
	return chapter
}

// clock renders seconds the way a player does: 0:28, 12:05, 6:01:09.
func clock(secs float64) string {
	return strings.TrimPrefix(mmss(secs), "0")
}

// passagesText is the plain rendering for hosts without the app, and what the
// model reads. It is short on purpose: the full text is in the structured
// content and one get_chunk_context call away.
func passagesText(out PassagesOutput) string {
	if out.Count == 0 {
		return fmt.Sprintf("No passages found for %q.", out.Query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s in %s for %q (by %s). Use get_chunk_context with an ID to read around a passage.\n",
		counted(out.Count, "passage"), counted(len(out.Books), "book"), out.Query, out.By)
	for _, bk := range out.Books {
		b.WriteString("\n" + bk.Title)
		if bk.Author != "" {
			b.WriteString(" by " + bk.Author)
		}
		b.WriteString("\n")
		for _, p := range bk.Passages {
			text := p.Preview
			if text == "" {
				text, _ = makeSnippet(p.Text, "", passagePreviewChars, searchSemantic)
			}
			fmt.Fprintf(&b, "- %s (ID: %s): %s\n", p.Place, p.ChunkID, text)
		}
	}
	return b.String()
}

func counted(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
