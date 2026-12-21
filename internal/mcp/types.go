package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/metaprovider"
)

// fmtHMS renders a second count as "Hh MMm SSs" (em dash when unknown), matching
// the dashboard's humanizeSeconds style for the library list.
func fmtHMS(secs *float64) string {
	if secs == nil {
		return "—"
	}
	total := int64(*secs + 0.5)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// mmss renders seconds as mm:ss (or hh:mm:ss past an hour) for segment markers.
func mmss(secs float64) string {
	total := int64(secs + 0.5)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

// intOrDash renders an optional count, em dash when unknown (no run_metrics row).
func intOrDash(n *int) string {
	if n == nil {
		return "—"
	}
	return fmt.Sprintf("%d", *n)
}

// librarySummaryLine renders the one-line library summary header from the
// whole-library totals: total books, how many are fully transcribed, and how many
// still have pending tracks. Returns "" when there are no books (so the caller can
// skip it for an empty library).
func librarySummaryLine(t db.LibraryTotals) string {
	if t.TotalBooks == 0 {
		return ""
	}
	return fmt.Sprintf("Library: %d books — %d fully transcribed, %d with pending tracks.",
		t.TotalBooks, t.FullyTranscribed, t.WithPending)
}

// formatBookList renders the library inventory for the list_books tool: one line
// per book with author/title, track progress, duration, word count, and chunk
// count. A book with no run_metrics yet shows em dashes / 0 for its aggregates.
// The flat view omits each book's dir line to keep the payload small (the tree
// view keeps it); a leading summary line reports whole-library totals.
func formatBookList(ctx context.Context, books []db.BookSummary, total, offset int, totals db.LibraryTotals, meta metaprovider.MetadataProvider) *mcp.CallToolResult {
	if len(books) == 0 {
		return structuredResult(
			ListBooksOutput{Format: "flat", Books: []BookEntry{}, Totals: libraryTotalsOutput(totals), Total: total, Offset: offset},
			"No books found.",
		)
	}

	entries := make([]BookEntry, 0, len(books))

	var b strings.Builder
	if summary := librarySummaryLine(totals); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Library: %d book(s)", total)
	if offset > 0 || len(books) < total {
		fmt.Fprintf(&b, " (showing %d–%d)", offset+1, offset+len(books))
	}
	b.WriteString("\n\n")

	for _, bk := range books {
		bookMeta, _ := meta.Lookup(ctx, bk.SamplePath, bk.SamplePath)
		author, title := bookMeta.Author, bookMeta.Title
		if title == "" {
			title = filepath.Base(bk.Dir)
		}
		if author == "" {
			author = "Unknown"
		}
		entries = append(entries, bookEntry(bk, author, title))
		fmt.Fprintf(&b, "**%s** by %s\n", title, author)
		fmt.Fprintf(&b, "  tracks: %d/%d done", bk.Done, bk.Total)
		if bk.Pending > 0 {
			fmt.Fprintf(&b, ", %d pending", bk.Pending)
		}
		if bk.Claimed > 0 {
			fmt.Fprintf(&b, ", %d in progress", bk.Claimed)
		}
		if bk.Failed > 0 {
			fmt.Fprintf(&b, ", %d failed", bk.Failed)
		}
		// Flat view drops the dir line (it ~doubles the payload); use format=tree
		// to see each book's directory.
		fmt.Fprintf(&b, " | duration: %s | words: %s | chunks: %s\n\n",
			fmtHMS(bk.DurationSeconds), intOrDash(bk.WordCount), intOrDash(bk.EmbedChunkCount))
	}

	var nextOffset *int
	if offset+len(books) < total {
		n := offset + len(books)
		nextOffset = &n
		fmt.Fprintf(&b, "Showing %d of %d books. Next page: offset=%d.\n", offset+len(books), total, n)
	}

	return structuredResult(
		ListBooksOutput{Format: "flat", Books: entries, Totals: libraryTotalsOutput(totals), Total: total, Offset: offset, NextOffset: nextOffset},
		strings.TrimRight(b.String(), "\n"),
	)
}

// bookEntry builds the structured BookEntry for one book row, using the
// provider-resolved author/title (already defaulted by the caller) and the
// parsed form of the raw book_metadata.series column.
func bookEntry(bk db.BookSummary, author, title string) BookEntry {
	return BookEntry{
		Dir:             bk.Dir,
		Author:          author,
		Title:           title,
		Series:          bookSeries(bk),
		Total:           bk.Total,
		Pending:         bk.Pending,
		Claimed:         bk.Claimed,
		Done:            bk.Done,
		Failed:          bk.Failed,
		DurationSeconds: bk.DurationSeconds,
		WordCount:       bk.WordCount,
		EmbedChunkCount: bk.EmbedChunkCount,
	}
}

// libraryTotalsOutput maps the tagless db.LibraryTotals to the JSON-tagged
// structured-output type.
func libraryTotalsOutput(t db.LibraryTotals) LibraryTotalsOutput {
	return LibraryTotalsOutput{
		TotalBooks:       t.TotalBooks,
		FullyTranscribed: t.FullyTranscribed,
		WithPending:      t.WithPending,
	}
}

// formatTrackChooser lists a multi-track book's tracks so the caller can pick one
// (by trackID) for get_transcript.
func formatTrackChooser(book string, tracks []db.RecentJob) *mcp.CallToolResult {
	refs := make([]TrackRef, 0, len(tracks))
	var b strings.Builder
	fmt.Fprintf(&b, "%q has %d tracks. Call get_transcript again with one of these trackID values:\n\n", book, len(tracks))
	for _, t := range tracks {
		refs = append(refs, TrackRef{TrackID: t.ID, FilePath: t.FilePath, Status: t.Status})
		fmt.Fprintf(&b, "  • %s  [%s]  trackID=%s\n", filepath.Base(t.FilePath), t.Status, t.ID)
	}
	return structuredResult(
		TranscriptOutput{Kind: "trackChooser", Book: book, Tracks: refs},
		strings.TrimRight(b.String(), "\n"),
	)
}

// formatTranscriptPage renders a page of a track's ASR transcript as timestamped
// segments (corrected=false). raw_text can be hundreds of thousands of
// characters, so segments are paginated by offset/limit with a footer pointing
// at the next page.
//
// includeWords gates the per-word timestamp array on each structured segment.
// When false (the default), segments omit the `words` field entirely. The
// human-readable text rendering is unaffected by the flag.
//
// This is the ASR record (transcripts.segments), which never carries
// corrections. It is served when the track has none — the projection then says
// the same thing and the segments add word timestamps — or when the caller asked
// for word timestamps, which only the ASR record has. corr is the track's
// correction counts (nil or zero when it has none); when corrections exist the
// payload says so, so a caller never mistakes this for the corrected text.
func formatTranscriptPage(d *db.TrackDetail, corr *db.CorrectedTranscriptPage, offset, limit int, includeWords bool) *mcp.CallToolResult {
	// Defensive: the caller checks for nil, but guard here too so the helper is
	// safe to reuse. A nil detail has no transcript to render.
	if d == nil {
		return errorResult("no transcript available")
	}
	totalSegs := len(d.Segments)
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}

	// Common header fields for the structured payload (shared by both the
	// past-the-end and the normal-page returns below).
	base := TranscriptOutput{
		Kind:            "transcript",
		FilePath:        d.FilePath,
		Language:        d.Language,
		ModelName:       d.ModelName,
		DurationSeconds: d.DurationSeconds,
		Offset:          offset,
		Limit:           limit,
		TotalSegments:   totalSegs,
		Segments:        []TranscriptSegment{},
		Corrected:       false,
		Unit:            "segment",
	}
	textLine := "Text: ASR segments (no corrections on this track)."
	if corr != nil && corr.CorrectedChunks > 0 {
		base.TotalChunks = corr.TotalChunks
		base.CorrectedChunks = corr.CorrectedChunks
		base.Note = fmt.Sprintf("UNCORRECTED: %d of %d chunks of this track carry reviewed corrections, "+
			"but word timestamps exist only for the ASR record. Call again without includeWordTimestamps "+
			"to read the corrected text.", corr.CorrectedChunks, corr.TotalChunks)
		textLine = "Text: " + base.Note
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Transcript: %s\n", d.FilePath)
	fmt.Fprintf(&b, "Language: %s | Model: %s | Duration: %s\n", d.Language, d.ModelName, fmtHMS(&d.DurationSeconds))
	fmt.Fprintf(&b, "%s\n\n", textLine)

	if offset >= totalSegs {
		fmt.Fprintf(&b, "(offset %d is past the end — %d segments total)", offset, totalSegs)
		return structuredResult(base, b.String())
	}

	end := offset + limit
	if end > totalSegs {
		end = totalSegs
	}
	segs := make([]TranscriptSegment, 0, end-offset)
	for _, seg := range d.Segments[offset:end] {
		ts := TranscriptSegment{Start: seg.Start, End: seg.End, Text: strings.TrimSpace(seg.Text)}
		if includeWords {
			ts.Words = transcriptWords(seg.Words)
		}
		segs = append(segs, ts)
		fmt.Fprintf(&b, "[%s → %s] %s\n", mmss(seg.Start), mmss(seg.End), strings.TrimSpace(seg.Text))
	}
	base.Segments = segs

	b.WriteString("\n")
	if end < totalSegs {
		next := end
		base.NextOffset = &next
		fmt.Fprintf(&b, "Showing segments %d–%d of %d. Next page: offset=%d.", offset+1, end, totalSegs, end)
	} else {
		fmt.Fprintf(&b, "Showing segments %d–%d of %d (end of transcript).", offset+1, end, totalSegs)
	}
	return structuredResult(base, b.String())
}

// formatCorrectedTranscriptPage renders a page of a track's CORRECTED text
// (corrected=true): chunks of the projection search returns, with each chunk's
// time range and no word timestamps (CONTRACT §2.17). offset is in chunks; the
// page holds at most limit chunks starting there.
func formatCorrectedTranscriptPage(d *db.TrackDetail, p *db.CorrectedTranscriptPage, offset, limit int) *mcp.CallToolResult {
	if d == nil || p == nil {
		return errorResult("no transcript available")
	}
	base := TranscriptOutput{
		Kind:            "transcript",
		FilePath:        d.FilePath,
		Language:        d.Language,
		ModelName:       d.ModelName,
		DurationSeconds: d.DurationSeconds,
		Offset:          offset,
		Limit:           limit,
		TotalSegments:   len(d.Segments),
		Corrected:       true,
		Unit:            "chunk",
		Chunks:          []TranscriptChunk{},
		TotalChunks:     p.TotalChunks,
		CorrectedChunks: p.CorrectedChunks,
		Note: fmt.Sprintf("CORRECTED: the same text search returns, with reviewed corrections applied "+
			"(%d of %d chunks changed). Paged by chunk; no word timestamps — pass "+
			"includeWordTimestamps=true for the uncorrected ASR segments with word times.",
			p.CorrectedChunks, p.TotalChunks),
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Transcript: %s\n", d.FilePath)
	fmt.Fprintf(&b, "Language: %s | Model: %s | Duration: %s\n", d.Language, d.ModelName, fmtHMS(&d.DurationSeconds))
	fmt.Fprintf(&b, "Text: %s\n\n", base.Note)

	if offset >= p.TotalChunks || len(p.Chunks) == 0 {
		fmt.Fprintf(&b, "(offset %d is past the end — %d chunks total)", offset, p.TotalChunks)
		return structuredResult(base, b.String())
	}

	for _, c := range p.Chunks {
		base.Chunks = append(base.Chunks, TranscriptChunk{
			ChunkID: c.ID, ChunkIndex: c.ChunkIndex, Start: c.StartSec, End: c.EndSec,
			Text: strings.TrimSpace(c.Text), Corrected: c.Corrected,
		})
		mark := ""
		if c.Corrected {
			mark = "(corrected) "
		}
		fmt.Fprintf(&b, "[%s → %s] %s%s\n\n", mmss(c.StartSec), mmss(c.EndSec), mark, strings.TrimSpace(c.Text))
	}

	end := offset + len(p.Chunks)
	if end < p.TotalChunks {
		next := end
		base.NextOffset = &next
		fmt.Fprintf(&b, "Showing chunks %d–%d of %d. Next page: offset=%d.", offset+1, end, p.TotalChunks, end)
	} else {
		fmt.Fprintf(&b, "Showing chunks %d–%d of %d (end of transcript).", offset+1, end, p.TotalChunks)
	}
	return structuredResult(base, b.String())
}

// transcriptWords maps the DB's per-segment word tokens to the structured output
// type. It returns nil for an empty input so the segment's `words` field is
// omitted entirely (rather than rendered as an empty array) when a segment
// carries no word-level data.
func transcriptWords(words []db.Word) []TranscriptWord {
	if len(words) == 0 {
		return nil
	}
	out := make([]TranscriptWord, 0, len(words))
	for _, w := range words {
		out = append(out, TranscriptWord{
			Word:    w.Word,
			Start:   w.Start,
			End:     w.End,
			Score:   w.Score,
			Speaker: w.Speaker,
		})
	}
	return out
}

// searchKind labels how a result set was ranked, so the formatter can render an
// honest relevance line. Semantic results carry a real cosine-similarity score;
// text (trigram) results are ranked by pg_trgm match — a value the user must not
// read as a semantic-vector score (a literal hit can show a ~1% trigram score).
type searchKind int

const (
	// searchContext is the neutral kind for get_chunk_context, where there is no
	// query-relative relevance to report (the rows are positional neighbours).
	searchContext searchKind = iota
	// searchSemantic ranks by vector cosine similarity (semantic_search_audiobooks).
	searchSemantic
	// searchText ranks by pg_trgm trigram match (text_search_audiobooks).
	searchText
)

// label returns the stable string used in structured output's `kind` field, so a
// consumer can tell how the rows were ranked without re-deriving it from the tool
// name.
func (k searchKind) label() string {
	switch k {
	case searchSemantic:
		return "semantic"
	case searchText:
		return "trigram"
	default:
		return "context"
	}
}

// formatSearchResults renders results with no query-relative relevance line —
// used by get_chunk_context, whose rows are positional neighbours, not ranked
// hits. Search tools use formatSearchResultsOpts so they can label relevance and
// honour the snippet window.
func formatSearchResults(results []db.SearchResultWithMetadata) *mcp.CallToolResult {
	return formatSearchResultsOpts(results, searchContext, "", 0)
}

// formatSearchResultsOpts renders search results as MCP text content.
//
//   - kind controls the per-hit relevance line: semantic shows "similarity: NN%"
//     (a real cosine score); text shows "trigram match" (NOT a semantic score —
//     pg_trgm values are tiny for a literal hit and would mislead if labelled
//     "similarity"); context omits the line entirely.
//   - query/snippet drive the optional excerpt window: when snippet > 0 the chunk
//     text is truncated to ~snippet chars in BOTH the text rendering and the
//     structured payload's results[].content. Text search centres the window on
//     the literal query match; semantic search returns a leading preview (no
//     sub-chunk match position exists). Truncated text gets a marker pointing at
//     get_chunk_context for the full surrounding text; the structured rows carry
//     the bare excerpt (its … markers already signal truncation, and chunkID
//     already names the follow-up call).
func formatSearchResultsOpts(results []db.SearchResultWithMetadata, kind searchKind, query string, snippet int) *mcp.CallToolResult {
	if len(results) == 0 {
		// Even the empty case emits structured content so a consumer can rely on
		// the shape unconditionally (results: []).
		return structuredResult(
			SearchResultsOutput{Kind: kind.label(), Query: query, Count: 0, Results: []db.SearchResultWithMetadata{}},
			"No results found.",
		)
	}

	var output strings.Builder
	fmt.Fprintf(&output, "Found %d result(s):\n\n", len(results))

	// Rows for the structured payload. With the snippet window off this is the
	// original slice (no copy, byte-identical to the input); with it on, a shallow
	// copy whose Content carries the same excerpt the text rendering shows —
	// SearchResultWithMetadata is flat (its only pointer, Speaker, is never
	// rewritten here), so a shallow copy is safe.
	out := results
	if snippet > 0 {
		out = make([]db.SearchResultWithMetadata, len(results))
		copy(out, results)
	}

	for i, result := range results {
		// Format: **Title** by Author
		fmt.Fprintf(&output, "**%s** by %s\n", result.Title, result.Author)

		// Chapter mapping IS populated when the book has a provider chapter list
		// (book_metadata.chapters); it stays empty for books without one, or when
		// the chunk's track offset can't be established. Suppress the misleading
		// "Chapter 0:" prefix in exactly those cases — index 0 AND empty title.
		chapterPrefix := ""
		if result.ChapterIndex != 0 || strings.TrimSpace(result.ChapterTitle) != "" {
			chapterPrefix = fmt.Sprintf("Chapter %d: %s ", result.ChapterIndex, result.ChapterTitle)
		}

		// Relevance line varies by ranking mechanism.
		switch kind {
		case searchSemantic:
			fmt.Fprintf(&output, "%s(chunk %d/%d, similarity: %d%%)\n",
				chapterPrefix, result.ChunkIndex+1, result.TotalChunks, int(result.Similarity*100))
		case searchText:
			// pg_trgm rank — deliberately NOT shown as a percentage "similarity",
			// which reads like a broken semantic score for literal matches.
			fmt.Fprintf(&output, "%s(chunk %d/%d, ranked by trigram match)\n",
				chapterPrefix, result.ChunkIndex+1, result.TotalChunks)
		default: // searchContext
			fmt.Fprintf(&output, "%s(chunk %d/%d)\n",
				chapterPrefix, result.ChunkIndex+1, result.TotalChunks)
		}

		// Enhanced citation info
		if result.ChunkID != "" {
			fmt.Fprintf(&output, "ID: %s", result.ChunkID)
			if result.FilePath != "" {
				fmt.Fprintf(&output, " | File: %s", result.FilePath)
			}
			if result.WordCount > 0 {
				fmt.Fprintf(&output, " | Words: %d", result.WordCount)
			}
			output.WriteString("\n")
		}

		// Format: > Content (optionally windowed to a snippet).
		content := result.Content
		if snippet > 0 {
			excerpt, truncated := makeSnippet(content, query, snippet, kind)
			content = excerpt
			if truncated {
				content += " …(truncated, use get_chunk_context for full text)"
			}
			// The structured row gets the bare excerpt: the prose marker is an
			// English sentence, wrong in a machine payload.
			out[i].Content = excerpt
		}
		fmt.Fprintf(&output, "> %s\n", content)

		// Add spacing between results
		if result.ID != results[len(results)-1].ID {
			output.WriteString("\n")
		}
	}

	// Structured payload mirrors the text: the typed rows (content honouring the
	// snippet window when set) plus the ranking kind. The text rendering above
	// remains the spec-required back-compat fallback (Content[0]).
	return structuredResult(
		SearchResultsOutput{Kind: kind.label(), Query: query, Count: len(results), Results: out},
		output.String(),
	)
}

// makeSnippet trims content to roughly max characters. For text search it centres
// the window on the first occurrence of query in content, matched the way the
// search matched it (foldMatchRune: case, punctuation and apostrophes ignored);
// for semantic search (or when query is absent / not found) it returns a
// leading window. It
// reports whether the content was actually shortened so the caller can append a
// truncation marker. Trimming is rune-safe and snaps to surrounding spaces so
// words aren't sliced mid-character/mid-word.
func makeSnippet(content, query string, max int, kind searchKind) (string, bool) {
	r := []rune(content)
	if len(r) <= max {
		return content, false
	}

	start := 0
	if kind == searchText && query != "" {
		if matchRune := foldMatchRune(content, query); matchRune >= 0 {
			start = matchRune - (max-len([]rune(query)))/2
			if start < 0 {
				start = 0
			}
		}
	}
	end := start + max
	if end > len(r) {
		end = len(r)
		start = end - max
		if start < 0 {
			start = 0
		}
	}

	// Snap the start forward to the next space (so we don't begin mid-word) when
	// we're not already at the very beginning.
	if start > 0 {
		for start < end && r[start] != ' ' {
			start++
		}
		for start < end && r[start] == ' ' {
			start++
		}
	}
	// Snap the end back to the previous space for the same reason.
	if end < len(r) {
		for end > start && r[end-1] != ' ' {
			end--
		}
	}
	if start >= end { // degenerate (e.g. a single very long token) → hard cut.
		start, end = 0, max
	}

	excerpt := strings.TrimSpace(string(r[start:end]))
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(r) {
		suffix = "…"
	}
	return prefix + excerpt + suffix, true
}

// bookSeries parses a book summary's raw book_metadata.series column into its
// structured memberships. A nil column (no metadata row, or an ABS record with
// no series) yields nil, so the `series` key is omitted from the JSON entirely.
func bookSeries(bk db.BookSummary) []metaprovider.SeriesRef {
	if bk.Series == nil {
		return nil
	}
	return metaprovider.ParseSeries(*bk.Series)
}

// authorGroup is one author and their books, used to render the list_books tree.
type authorGroup struct {
	author string
	books  []db.BookSummary
}

// formatBookTree renders the same inventory as formatBookList but grouped by
// author (list_books format=tree). It only regroups the rows list_books already
// produced — no new queries — so author → books, books in their original order.
func formatBookTree(ctx context.Context, books []db.BookSummary, total, offset int, totals db.LibraryTotals, meta metaprovider.MetadataProvider) *mcp.CallToolResult {
	if len(books) == 0 {
		return structuredResult(
			ListBooksOutput{Format: "tree", Books: []BookEntry{}, Totals: libraryTotalsOutput(totals), Total: total, Offset: offset},
			"No books found.",
		)
	}

	// The structured payload is the same flat book list regardless of text
	// grouping — `format` records which text shape was rendered. Collected in
	// page order alongside the per-author grouping below.
	entries := make([]BookEntry, 0, len(books))

	// Group books by provider-derived author, preserving first-seen order.
	var groups []authorGroup
	index := map[string]int{}
	for _, bk := range books {
		bookMeta, _ := meta.Lookup(ctx, bk.SamplePath, bk.SamplePath)
		author := bookMeta.Author
		if author == "" {
			author = "Unknown"
		}
		entryTitle := bookMeta.Title
		if entryTitle == "" {
			entryTitle = filepath.Base(bk.Dir)
		}
		entries = append(entries, bookEntry(bk, author, entryTitle))
		if i, ok := index[author]; ok {
			groups[i].books = append(groups[i].books, bk)
		} else {
			index[author] = len(groups)
			groups = append(groups, authorGroup{author: author, books: []db.BookSummary{bk}})
		}
	}

	var b strings.Builder
	if summary := librarySummaryLine(totals); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Library: %d book(s) across %d author(s)", total, len(groups))
	if offset > 0 || len(books) < total {
		fmt.Fprintf(&b, " (showing %d–%d)", offset+1, offset+len(books))
	}
	b.WriteString("\n\n")

	for _, g := range groups {
		fmt.Fprintf(&b, "%s\n", g.author)
		for _, bk := range g.books {
			bkMeta, _ := meta.Lookup(ctx, bk.SamplePath, bk.SamplePath)
			title := bkMeta.Title
			if title == "" {
				title = filepath.Base(bk.Dir)
			}
			fmt.Fprintf(&b, "  • %s — tracks: %d/%d done", title, bk.Done, bk.Total)
			if bk.Pending > 0 {
				fmt.Fprintf(&b, ", %d pending", bk.Pending)
			}
			if bk.Failed > 0 {
				fmt.Fprintf(&b, ", %d failed", bk.Failed)
			}
			fmt.Fprintf(&b, " | duration: %s | words: %s | chunks: %s\n",
				fmtHMS(bk.DurationSeconds), intOrDash(bk.WordCount), intOrDash(bk.EmbedChunkCount))
			fmt.Fprintf(&b, "    dir: %s\n", bk.Dir)
		}
		b.WriteString("\n")
	}

	var nextOffset *int
	if offset+len(books) < total {
		n := offset + len(books)
		nextOffset = &n
		fmt.Fprintf(&b, "Showing %d of %d books. Next page: offset=%d.\n", offset+len(books), total, n)
	}

	return structuredResult(
		ListBooksOutput{Format: "tree", Books: entries, Totals: libraryTotalsOutput(totals), Total: total, Offset: offset, NextOffset: nextOffset},
		strings.TrimRight(b.String(), "\n"),
	)
}

// noSeriesGroup labels the trailing bucket in the series view. Books with no
// book_metadata.series (every path-sourced book, and any ABS book that isn't
// part of a series) land here rather than being dropped from the listing.
const noSeriesGroup = "No series"

// seriesMember is one book inside a series group, carrying the sequence it holds
// in THAT series (a book in several series has a different one in each).
type seriesMember struct {
	book     db.BookSummary
	title    string
	sequence string
}

// seriesGroup is one series name and its books, used to render list_books
// format=series.
type seriesGroup struct {
	name    string
	members []seriesMember
}

// formatBookSeries renders the same inventory as formatBookList but grouped by
// SERIES name (list_books format=series). Like format=tree it only regroups the
// rows list_books already produced — no new queries.
//
// Groups appear in first-seen order, with the "No series" bucket appended last
// so no book silently disappears from the listing. Within a group, books are
// ordered by their sequence in that series (see compareSequence). A book that
// belongs to several series appears under EACH of them — that is correct, not a
// duplication bug, and the rendered header says so.
//
// The structured payload is the same flat book list as the other formats (each
// entry carrying its full `series` array); only the text rendering regroups.
func formatBookSeries(ctx context.Context, books []db.BookSummary, total, offset int, totals db.LibraryTotals, meta metaprovider.MetadataProvider) *mcp.CallToolResult {
	if len(books) == 0 {
		return structuredResult(
			ListBooksOutput{Format: "series", Books: []BookEntry{}, Totals: libraryTotalsOutput(totals), Total: total, Offset: offset},
			"No books found.",
		)
	}

	entries := make([]BookEntry, 0, len(books))

	var (
		groups   []seriesGroup
		index    = map[string]int{}
		unsorted []seriesMember // the "No series" bucket, kept for the tail
	)
	addMember := func(name string, m seriesMember) {
		if i, ok := index[name]; ok {
			groups[i].members = append(groups[i].members, m)
			return
		}
		index[name] = len(groups)
		groups = append(groups, seriesGroup{name: name, members: []seriesMember{m}})
	}

	for _, bk := range books {
		bookMeta, _ := meta.Lookup(ctx, bk.SamplePath, bk.SamplePath)
		author := bookMeta.Author
		if author == "" {
			author = "Unknown"
		}
		title := bookMeta.Title
		if title == "" {
			title = filepath.Base(bk.Dir)
		}
		entry := bookEntry(bk, author, title)
		entries = append(entries, entry)

		if len(entry.Series) == 0 {
			unsorted = append(unsorted, seriesMember{book: bk, title: title})
			continue
		}
		for _, ref := range entry.Series {
			addMember(ref.Name, seriesMember{book: bk, title: title, sequence: ref.Sequence})
		}
	}
	for i := range groups {
		members := groups[i].members
		sort.SliceStable(members, func(a, b int) bool {
			return compareSequence(members[a].sequence, members[b].sequence)
		})
	}
	if len(unsorted) > 0 {
		groups = append(groups, seriesGroup{name: noSeriesGroup, members: unsorted})
	}

	var b strings.Builder
	if summary := librarySummaryLine(totals); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Library: %d book(s) across %d series group(s)", total, len(groups))
	if offset > 0 || len(books) < total {
		fmt.Fprintf(&b, " (showing %d–%d)", offset+1, offset+len(books))
	}
	b.WriteString("\n(a book in several series is listed under each of them)\n\n")

	for _, g := range groups {
		fmt.Fprintf(&b, "%s\n", g.name)
		for _, m := range g.members {
			label := m.title
			if m.sequence != "" {
				label = "#" + m.sequence + " " + m.title
			}
			fmt.Fprintf(&b, "  • %s — tracks: %d/%d done", label, m.book.Done, m.book.Total)
			if m.book.Pending > 0 {
				fmt.Fprintf(&b, ", %d pending", m.book.Pending)
			}
			if m.book.Failed > 0 {
				fmt.Fprintf(&b, ", %d failed", m.book.Failed)
			}
			fmt.Fprintf(&b, " | duration: %s | words: %s | chunks: %s\n",
				fmtHMS(m.book.DurationSeconds), intOrDash(m.book.WordCount), intOrDash(m.book.EmbedChunkCount))
			fmt.Fprintf(&b, "    dir: %s\n", m.book.Dir)
		}
		b.WriteString("\n")
	}

	var nextOffset *int
	if offset+len(books) < total {
		n := offset + len(books)
		nextOffset = &n
		fmt.Fprintf(&b, "Showing %d of %d books. Next page: offset=%d.\n", offset+len(books), total, n)
	}

	return structuredResult(
		ListBooksOutput{Format: "series", Books: entries, Totals: libraryTotalsOutput(totals), Total: total, Offset: offset, NextOffset: nextOffset},
		strings.TrimRight(b.String(), "\n"),
	)
}

// compareSequence reports whether series sequence a sorts before b.
//
// Sequences are strings on purpose (metaprovider.SeriesRef) because real values
// include novella decimals like "1.5" and non-numeric forms like "1-3". So:
// when BOTH parse as floats we compare numerically (2 before 10, 1 before 1.5);
// otherwise we fall back to a plain string comparison, which is stable and
// never panics on an exotic value. An empty sequence (a series membership with
// no declared position) sorts LAST within its group — it can't be placed among
// numbered entries honestly.
func compareSequence(a, b string) bool {
	if a == b {
		return false
	}
	if a == "" {
		return false
	}
	if b == "" {
		return true
	}
	af, aerr := strconv.ParseFloat(a, 64)
	bf, berr := strconv.ParseFloat(b, 64)
	if aerr == nil && berr == nil {
		return af < bf
	}
	return a < b
}

// foldMatchRune returns the rune offset in content at which query occurs once
// both are in search_fold's normal form (migration 00030, the text search's
// substring match): apostrophes deleted, lowercased, every run of other
// non-alphanumerics one space, trimmed. -1 when it does not occur or query folds
// to nothing. It lets the snippet centre on a hit the database found by folding
// — "blood as I was saying" in a chunk that reads "blood, as I was saying" —
// where a plain case-insensitive search would miss it and fall back to the
// chunk's start.
func foldMatchRune(content, query string) int {
	fq, _ := foldRunes(query)
	if len(fq) == 0 {
		return -1
	}
	fc, origin := foldRunes(content)
	for i := 0; i+len(fq) <= len(fc); i++ {
		if slices.Equal(fc[i:i+len(fq)], fq) {
			return origin[i]
		}
	}
	return -1
}

// foldRunes is search_fold in Go: the folded runes, and for each the offset of
// the rune in s it came from (a collapsed separator maps to its first rune).
func foldRunes(s string) ([]rune, []int) {
	in := []rune(s)
	out := make([]rune, 0, len(in))
	origin := make([]int, 0, len(in))
	sep, sepAt := false, 0
	for i, r := range in {
		switch {
		case r == '\'' || r == '\u2019' || r == '\u2018' || r == '\u02BC':
			// Apostrophes are deleted, not separators: O'Brien == OBrien.
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if sep && len(out) > 0 {
				out = append(out, ' ')
				origin = append(origin, sepAt)
			}
			sep = false
			out = append(out, unicode.ToLower(r))
			origin = append(origin, i)
		case !sep:
			sep, sepAt = true, i
		}
	}
	return out, origin
}
