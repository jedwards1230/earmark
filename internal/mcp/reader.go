package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
)

// This file is the show_transcript tool: a transcript for a person to read,
// opened at a passage and read on from there in the reader app (apps.go). It
// pages by chunk, the unit search returns, so what it shows is the same
// corrected text a hit quoted, and no call ever reads a whole track. Paging
// carries on across the book's audio files. It is its own tool because
// get_transcript and get_chunk_context are how a model reads, many calls at a
// time, and an app on them would open on each.

const (
	// readerAround is how many chunks are shown on either side of the passage
	// the reader opens at.
	readerAround = 1
	// readerPage is how many chunks one "load more" adds, about 800 words.
	readerPage = 2
	// readerMatches bounds the search behind `find`: the best hit is opened, the
	// rest are only counted.
	readerMatches = 10
)

// ReaderOutput is show_transcript's structured content: consecutive chunks of
// one book.
type ReaderOutput struct {
	Title  string `json:"title,omitempty"`
	Author string `json:"author,omitempty"`
	// Find echoes the `find` argument, for highlighting.
	Find string `json:"find,omitempty"`
	// OpenAt is the chunk the reader opens at. Set when it opens at a passage,
	// not when it opens at the start of a book or pages on.
	OpenAt string        `json:"openAt,omitempty"`
	Chunks []ReaderChunk `json:"chunks"`
	Before ReaderEdge    `json:"before"`
	After  ReaderEdge    `json:"after"`
	// Note says why Chunks is empty.
	Note string `json:"note,omitempty"`
}

// ReaderChunk is one chunk of text and where it is in the book.
type ReaderChunk struct {
	ChunkID string `json:"chunkID"`
	Text    string `json:"text"`
	// Place says where the chunk starts, ready to show: "Letter 2 at 20:15".
	Place string `json:"place"`
	// Section is the chapter the chunk starts in, or the audio file while the
	// chapter isn't known. Empty when the book has no chapter names.
	Section string `json:"section,omitempty"`
}

// ReaderEdge is one end of the chunks: whether the text goes on past it, or a
// note saying why not.
type ReaderEdge struct {
	More bool   `json:"more"`
	Note string `json:"note,omitempty"`
}

// handleShowTranscript opens a transcript at a passage or at a book's start, or
// returns the chunks after or before one.
func (h *ToolHandlers) handleShowTranscript(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := parseArgs(req)
	if err != nil {
		return errorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	arg := func(name string) string { return strings.TrimSpace(args.getString(name, "")) }
	book, find, chunkID, after, before := arg("book"), arg("find"), arg("chunkID"), arg("after"), arg("before")

	ctx, cancel := context.WithTimeout(ctx, passagesTimeout)
	defer cancel()
	h.logger.Info("Showing transcript", "book", book, "find", find, "chunkID", chunkID, "after", after, "before", before)

	var out ReaderOutput
	switch {
	case after != "" && before != "":
		return errorResult("Give either `after` or `before`, not both."), nil
	case after != "":
		out, err = h.readOn(ctx, after, 1)
	case before != "":
		out, err = h.readOn(ctx, before, -1)
	case chunkID != "":
		out, err = h.readAt(ctx, chunkID)
	case find != "":
		out, err = h.readFound(ctx, find, book)
	case book != "":
		out, err = h.readFromStart(ctx, book)
	default:
		return errorResult("Say where to open the transcript: `find` (exact words), `chunkID` (a search hit) or `book`."), nil
	}

	var unresolved bookError
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return errorResult("Loading the transcript took too long and was stopped. Try again."), nil
	case errors.As(err, &unresolved):
		return unresolved.result, nil
	case errors.Is(err, pgx.ErrNoRows):
		return errorResult("That passage isn't there any more: the book's text was rebuilt. Search for it again."), nil
	default:
		h.logger.Error("show transcript failed", "error", err)
		return errorResult(fmt.Sprintf("Failed to load the transcript: %v", err)), nil
	}
	out.Find = find
	return structuredResult(out, readerText(out)), nil
}

// bookError carries resolveBookDir's ready-made error result.
type bookError struct{ result *mcp.CallToolResult }

func (bookError) Error() string { return "book not resolved" }

// readFound opens the transcript at the best match for some exact words.
func (h *ToolHandlers) readFound(ctx context.Context, find, book string) (ReaderOutput, error) {
	var hits []db.SearchResultWithMetadata
	var err error
	if book == "" {
		hits, err = h.db.TextSearch(ctx, find, readerMatches)
	} else {
		dir, errResult := h.resolveBookDir(ctx, book)
		if errResult != nil {
			return ReaderOutput{}, bookError{errResult}
		}
		hits, err = h.db.TextSearchInBook(ctx, dir, find, readerMatches)
	}
	if err != nil {
		return ReaderOutput{}, err
	}
	// The search also returns near misses; only a chunk with the words in it is
	// somewhere to open.
	i := slices.IndexFunc(hits, func(r db.SearchResultWithMetadata) bool { return foldMatchRune(r.Content, find) >= 0 })
	if i < 0 {
		where := "your books"
		if book != "" {
			where = book
		}
		return ReaderOutput{Chunks: []ReaderChunk{}, Note: fmt.Sprintf("“%s” isn't in %s word for word.", find, where)}, nil
	}
	return h.readAt(ctx, hits[i].ID)
}

// readFromStart opens a book at its first chunk.
func (h *ToolHandlers) readFromStart(ctx context.Context, book string) (ReaderOutput, error) {
	dir, errResult := h.resolveBookDir(ctx, book)
	if errResult != nil {
		return ReaderOutput{}, bookError{errResult}
	}
	tracks, err := h.db.GetBookTracks(ctx, dir)
	if err != nil {
		return ReaderOutput{}, err
	}
	if len(tracks) == 0 {
		return ReaderOutput{Chunks: []ReaderChunk{}, Note: "This book has no audio files."}, nil
	}
	first, err := h.db.EdgeChunkID(ctx, tracks[0].ID, false)
	if err != nil {
		return ReaderOutput{}, err
	}
	if first == "" {
		key, author := h.labels(ctx, tracks[0].FilePath)
		return ReaderOutput{Title: bookTitle(key.title), Author: author, Chunks: []ReaderChunk{}, Note: "The start of this book isn't ready to read yet."}, nil
	}
	out, err := h.readAt(ctx, first)
	out.OpenAt = ""
	return out, err
}

// readAt returns a chunk with readerAround chunks on either side.
func (h *ToolHandlers) readAt(ctx context.Context, chunkID string) (ReaderOutput, error) {
	// One more on each side than is shown says whether the text goes on.
	rows, at, err := h.chunksAround(ctx, chunkID, readerAround+1)
	if err != nil {
		return ReaderOutput{}, err
	}
	from, to := max(0, at-readerAround), min(len(rows), at+readerAround+1)
	bk := h.openBook(ctx, rows[at].FilePath)
	out := bk.output(rows[from:to])
	out.OpenAt = chunkID
	if out.Before, _, err = h.edge(ctx, bk, rows[from].FilePath, -1, from > 0); err != nil {
		return ReaderOutput{}, err
	}
	out.After, _, err = h.edge(ctx, bk, rows[from].FilePath, 1, to < len(rows))
	return out, err
}

// readOn returns the readerPage chunks after (dir 1) or before (dir -1) a
// chunk, going into the next audio file when its own has no more.
func (h *ToolHandlers) readOn(ctx context.Context, chunkID string, dir int) (ReaderOutput, error) {
	rows, at, err := h.chunksAround(ctx, chunkID, readerPage+1)
	if err != nil {
		return ReaderOutput{}, err
	}
	bk := h.openBook(ctx, rows[at].FilePath)
	past := rows[at+1:]
	if dir < 0 {
		past = rows[:at]
	}
	if len(past) == 0 {
		e, next, err := h.edge(ctx, bk, rows[at].FilePath, dir, false)
		if err != nil {
			return ReaderOutput{}, err
		}
		if next == "" {
			out := bk.output(nil)
			out.setEdge(dir, e)
			return out, nil
		}
		if past, _, err = h.chunksAround(ctx, next, readerPage); err != nil {
			return ReaderOutput{}, err
		}
	}
	shown := past[:min(len(past), readerPage)]
	if dir < 0 {
		shown = past[max(0, len(past)-readerPage):]
	}
	out := bk.output(shown)
	e, _, err := h.edge(ctx, bk, shown[0].FilePath, dir, len(shown) < len(past))
	out.setEdge(dir, e)
	return out, err
}

// setEdge sets the end that was read towards. The other end is where the caller
// came from, so there is always more on that side.
func (o *ReaderOutput) setEdge(dir int, e ReaderEdge) {
	o.Before, o.After = ReaderEdge{More: true}, e
	if dir < 0 {
		o.Before, o.After = e, ReaderEdge{More: true}
	}
}

// chunksAround returns a chunk's neighbours in its own audio file and its index
// among them.
func (h *ToolHandlers) chunksAround(ctx context.Context, chunkID string, window int) ([]db.SearchResultWithMetadata, int, error) {
	rows, err := h.db.GetChunkContext(ctx, chunkID, window)
	if err != nil {
		return nil, 0, err
	}
	at := slices.IndexFunc(rows, func(r db.SearchResultWithMetadata) bool { return r.ID == chunkID })
	if at < 0 {
		// It was there for the first of GetChunkContext's two reads only.
		return nil, 0, fmt.Errorf("chunk %s: %w", chunkID, pgx.ErrNoRows)
	}
	return rows, at, nil
}

// readerBook is the book being read.
type readerBook struct {
	title, author string
	timeline
}

func (h *ToolHandlers) openBook(ctx context.Context, filePath string) readerBook {
	key, author := h.labels(ctx, filePath)
	placesCtx, cancel := context.WithTimeout(ctx, placesTimeout)
	defer cancel()
	return readerBook{title: bookTitle(key.title), author: author, timeline: h.bookTimeline(placesCtx, key)}
}

func (b readerBook) output(rows []db.SearchResultWithMetadata) ReaderOutput {
	out := ReaderOutput{Title: b.title, Author: b.author, Chunks: make([]ReaderChunk, 0, len(rows))}
	for _, r := range rows {
		out.Chunks = append(out.Chunks, ReaderChunk{ChunkID: r.ID, Text: r.Content, Place: b.place(r), Section: b.section(r)})
	}
	return out
}

// edge describes one end of the text read so far, which is in the audio file
// filePath. more says the file itself goes on. If it doesn't, next is the chunk
// the neighbouring file goes on with, "" when there is none.
func (h *ToolHandlers) edge(ctx context.Context, b readerBook, filePath string, dir int, more bool) (e ReaderEdge, next string, err error) {
	if more {
		return ReaderEdge{More: true}, "", nil
	}
	at, ok := b.order[filePath]
	if !ok {
		// The list of files couldn't be read (bookTimeline logged why).
		return ReaderEdge{Note: "Couldn't tell what comes next in this book. Open it again to try once more."}, "", nil
	}
	at += dir
	switch {
	case at < 0:
		return ReaderEdge{Note: "The book starts here."}, "", nil
	case at >= len(b.tracks):
		return ReaderEdge{Note: "The book ends here."}, "", nil
	}
	if next, err = h.db.EdgeChunkID(ctx, b.tracks[at].ID, dir < 0); err != nil {
		return ReaderEdge{}, "", err
	}
	if next == "" {
		if dir < 0 {
			return ReaderEdge{Note: "The part before this isn't ready to read yet."}, "", nil
		}
		return ReaderEdge{Note: "The next part isn't ready to read yet."}, "", nil
	}
	return ReaderEdge{More: true}, next, nil
}

// readerText is the plain rendering for hosts without the app, and what the
// model reads: the same chunks, each under its place.
func readerText(out ReaderOutput) string {
	var b strings.Builder
	if out.Title != "" {
		b.WriteString(out.Title)
		if out.Author != "" {
			b.WriteString(" by " + out.Author)
		}
		b.WriteString("\n")
	}
	if out.Note != "" {
		return b.String() + out.Note
	}
	for _, c := range out.Chunks {
		fmt.Fprintf(&b, "\n%s (ID: %s)\n%s\n", c.Place, c.ChunkID, c.Text)
	}
	b.WriteString("\n")
	if out.Before.Note != "" {
		b.WriteString(out.Before.Note + " ")
	}
	if out.Before.More {
		b.WriteString("Pass the first ID as `before` to read what comes earlier. ")
	}
	if out.After.More {
		b.WriteString("Pass the last ID as `after` to read on.")
	} else {
		b.WriteString(out.After.Note)
	}
	return b.String()
}
