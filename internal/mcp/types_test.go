package mcp

import (
	"context"
	"strings"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/metaprovider"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFormatSearchResults covers the get_chunk_context path: positional
// neighbours with NO similarity/relevance line (that line is reserved for the
// ranked search tools, which use formatSearchResultsOpts).
func TestFormatSearchResults(t *testing.T) {
	tests := []struct {
		name     string
		results  []db.SearchResultWithMetadata
		expected string
	}{
		{
			name: "single context result has no relevance line",
			results: []db.SearchResultWithMetadata{
				{
					ID:           "chunk-uuid-1",
					Content:      "The dragon soared through the sky",
					Author:       "J.R.R. Tolkien",
					Title:        "The Hobbit",
					ChunkIndex:   5,
					Similarity:   0.85,
					ChapterIndex: 1,
					ChapterTitle: "An Unexpected Party",
					TotalChunks:  50,
					FilePath:     "/media/audiobooks/tolkien/the-hobbit.m4b",
					ChunkID:      "11111111-1111-1111-1111-111111111111",
					WordCount:    8,
				},
			},
			expected: `Found 1 result(s):

**The Hobbit** by J.R.R. Tolkien
Chapter 1: An Unexpected Party (chunk 6/50)
ID: 11111111-1111-1111-1111-111111111111 | File: /media/audiobooks/tolkien/the-hobbit.m4b | Words: 8
> The dragon soared through the sky
`,
		},
		{
			name:     "empty results",
			results:  []db.SearchResultWithMetadata{},
			expected: "No results found.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatSearchResults(tt.results)
			assert.Equal(t, tt.expected, result.Content[0].(*mcp.TextContent).Text)
		})
	}
}

// TestFormatSemanticVsTextRelevance is the regression guard for the misleading
// text-search "similarity" line: semantic results show a similarity percentage;
// text results show "trigram match" and NEVER a percentage.
func TestFormatSemanticVsTextRelevance(t *testing.T) {
	res := []db.SearchResultWithMetadata{{
		ID: "c1", Content: "the spice must flow", Author: "Frank Herbert", Title: "Dune",
		ChunkIndex: 2, ChapterIndex: 3, ChapterTitle: "Arrakis", TotalChunks: 40,
		Similarity: 0.012, ChunkID: "c1",
	}}

	semantic := formatSearchResultsOpts(res, searchSemantic, "spice", 0).Content[0].(*mcp.TextContent).Text
	assert.Contains(t, semantic, "similarity: 1%")

	text := formatSearchResultsOpts(res, searchText, "spice", 0).Content[0].(*mcp.TextContent).Text
	assert.Contains(t, text, "ranked by trigram match")
	assert.NotContains(t, text, "similarity:")
	assert.NotContains(t, text, "%)") // no percentage on a literal-match hit
}

// TestSnippetTruncation covers both truncation paths: text search centres the
// window on the literal match; semantic search returns a leading preview. Both
// append the get_chunk_context marker only when actually shortened. The
// structured payload must honour the same window (issue #124: it used to carry
// the full untruncated chunk), minus the human-prose marker.
func TestSnippetTruncation(t *testing.T) {
	// A leading run of filler well over the 80-char window, then NEEDLE far out so
	// a leading preview clearly excludes it while a centred window includes it.
	long := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi " +
		"omicron pi rho sigma tau upsilon phi chi psi omega aaa bbb ccc ddd eee fff " +
		"ggg hhh iii jjj NEEDLE kkk lll mmm nnn ooo ppp qqq rrr sss ttt uuu vvv www"
	res := []db.SearchResultWithMetadata{{
		ID: "c1", Content: long, Author: "A", Title: "B", ChunkIndex: 0, TotalChunks: 1,
		ChunkID: "c1", WordCount: len(strings.Fields(long)),
	}}

	// Text search, snippet=80, query NEEDLE → centred excerpt that includes NEEDLE.
	textRes := formatSearchResultsOpts(res, searchText, "NEEDLE", 80)
	text := textRes.Content[0].(*mcp.TextContent).Text
	assert.Contains(t, text, "NEEDLE")
	assert.Contains(t, text, "(truncated, use get_chunk_context for full text)")
	assert.NotContains(t, text, "alpha beta gamma") // leading text dropped by centring

	textOut := structuredRows(t, textRes)
	require.Len(t, textOut, 1)
	assert.Less(t, len(textOut[0].Content), len(long), "structured content must honour the snippet window")
	assert.Contains(t, textOut[0].Content, "NEEDLE")
	assert.NotContains(t, textOut[0].Content, "(truncated, use get_chunk_context for full text)",
		"the prose marker is for humans, not the machine payload")
	// The window is a value change only — full-chunk metadata is untouched.
	assert.Equal(t, len(strings.Fields(long)), textOut[0].WordCount)

	// Semantic search, snippet=80 → leading preview (starts at alpha, excludes the
	// far-out NEEDLE since there is no sub-chunk match position to centre on).
	semRes := formatSearchResultsOpts(res, searchSemantic, "NEEDLE", 80)
	sem := semRes.Content[0].(*mcp.TextContent).Text
	assert.Contains(t, sem, "alpha beta")
	assert.NotContains(t, sem, "NEEDLE")
	assert.Contains(t, sem, "(truncated, use get_chunk_context for full text)")

	semOut := structuredRows(t, semRes)
	require.Len(t, semOut, 1)
	assert.Less(t, len(semOut[0].Content), len(long))
	assert.Contains(t, semOut[0].Content, "alpha beta")
	assert.NotContains(t, semOut[0].Content, "NEEDLE")

	// The source slice must not be mutated in place — callers keep the full rows.
	assert.Equal(t, long, res[0].Content, "input rows must not be rewritten")

	// snippet larger than the content → no truncation, no marker.
	fullRes := formatSearchResultsOpts(res, searchSemantic, "", 100000)
	full := fullRes.Content[0].(*mcp.TextContent).Text
	assert.Contains(t, full, long)
	assert.NotContains(t, full, "(truncated")
	assert.Equal(t, long, structuredRows(t, fullRes)[0].Content)

	// snippet=0 (the default) → structured content is identical to the source row.
	offRes := formatSearchResultsOpts(res, searchText, "NEEDLE", 0)
	assert.Contains(t, offRes.Content[0].(*mcp.TextContent).Text, long)
	assert.Equal(t, long, structuredRows(t, offRes)[0].Content)

	// get_chunk_context is never truncated — it exists to return the full text.
	ctxRes := formatSearchResults(res)
	assert.Contains(t, ctxRes.Content[0].(*mcp.TextContent).Text, long)
	assert.Equal(t, long, structuredRows(t, ctxRes)[0].Content)
}

// structuredRows extracts the typed search rows from a tool result's
// structuredContent, failing the test if the payload is missing or mistyped.
func structuredRows(t *testing.T, res *mcp.CallToolResult) []db.SearchResultWithMetadata {
	t.Helper()
	require.NotNil(t, res.StructuredContent, "search results must emit structuredContent")
	out, ok := res.StructuredContent.(SearchResultsOutput)
	require.True(t, ok, "structuredContent should be a SearchResultsOutput, got %T", res.StructuredContent)
	return out.Results
}

// TestMakeSnippetKindGate tests makeSnippet directly to assert the centering gate
// is kind-gated: searchSemantic ALWAYS returns a leading window, even when the
// query string appears mid-chunk; searchText centres on the match.
func TestMakeSnippetKindGate(t *testing.T) {
	// Build a chunk whose query word sits well past the first 80 chars so that a
	// leading window excludes it while a centred window includes it.
	prefix := "word1 word2 word3 word4 word5 word6 word7 word8 word9 word10 word11 word12 "
	needle := "TARGET"
	suffix := " word13 word14 word15 word16 word17 word18 word19 word20"
	chunk := prefix + needle + suffix
	max := 80

	// searchSemantic: NEVER centres — even when needle is in the content, the
	// result must be a leading window that starts at the beginning of the chunk.
	semSnip, truncated := makeSnippet(chunk, needle, max, searchSemantic)
	if truncated {
		// Leading window: must start with the first word(s) of the chunk.
		if !strings.HasPrefix(semSnip, "word1") && !strings.HasPrefix(semSnip, "…") {
			// Allow a leading ellipsis only if start==0 (it won't be here).
			t.Errorf("semantic snippet does not start at chunk beginning: %q", semSnip)
		}
		// Must NOT contain the needle (it is beyond the leading window).
		if strings.Contains(semSnip, needle) {
			t.Errorf("semantic snippet centered on query match (contains %q); want leading preview: %q", needle, semSnip)
		}
	}

	// searchText: DOES centre — the excerpt must contain the needle.
	textSnip, _ := makeSnippet(chunk, needle, max, searchText)
	if !strings.Contains(textSnip, needle) {
		t.Errorf("text snippet does not contain query match %q: %q", needle, textSnip)
	}
}

// TestFoldMatchRune pins the Go copy of search_fold (migration 00030) used to
// centre text-search snippets: it finds the query where the database's folded
// substring match found it, and returns the offset in the ORIGINAL text.
func TestFoldMatchRune(t *testing.T) {
	for _, c := range []struct {
		name, content, query string
		want                 int
	}{
		{"exact", "say hello world", "hello", 4},
		{"case", "Say HELLO world", "hello", 4},
		{"comma inside the chunk's phrase", `"Well," she said, "it all comes down to blood, as I was saying."`, "blood as I was saying", 40},
		{"punctuation typed in the query", "i solemnly swear that i am up to no good", "I solemnly swear, that I am up to no good!", 0},
		{"curly apostrophe vs ASCII", "Mr. O’Brien left", "O'Brien", 4},
		{"apostrophe omitted", "Mr. O’Brien left", "obrien", 4},
		{"hyphen vs space", "took the Time-Turner, and", "time turner", 9},
		{"multi-byte before the match", "Café — naïve, then the Time-Turner", "time turner", 23},
		{"absent", "nothing to see", "blood", -1},
		{"query folds to nothing", "a, b, c", "!!", -1},
		{"no partial-word false hit across punctuation", "a-b", "ab", -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := foldMatchRune(c.content, c.query); got != c.want {
				t.Errorf("foldMatchRune(%q, %q) = %d, want %d", c.content, c.query, got, c.want)
			}
		})
	}
}

// TestMakeSnippetCentresOnFoldedMatch: a text-search hit found only by folding
// (the query has no comma, the chunk does) still gets a snippet centred on the
// matched passage, not the chunk's opening.
func TestMakeSnippetCentresOnFoldedMatch(t *testing.T) {
	pad := strings.Repeat("the rain kept falling over the quiet village ", 6)
	chunk := pad + `"Well," she said, "it all comes down to blood, as I was saying." ` + pad
	snip, truncated := makeSnippet(chunk, "it all comes down to blood as I was saying", 120, searchText)
	if !truncated {
		t.Fatalf("snippet not truncated: %q", snip)
	}
	if !strings.Contains(snip, "it all comes down to blood, as I was saying") {
		t.Errorf("snippet not centred on the folded match: %q", snip)
	}
}

// TestFormatBookTree asserts the author-grouped list_books output groups the same
// rows under their author with the same per-book metadata.
func TestFormatBookTree(t *testing.T) {
	const collectionsJSON = `[{"root":"audio-libation","layout":"author/title"}]`
	meta := metaprovider.NewPathProvider(collectionsJSON, "/books")
	books := []db.BookSummary{
		{Dir: "/books/audio-libation/Andy Weir/Project Hail Mary",
			SamplePath: "/books/audio-libation/Andy Weir/Project Hail Mary/PHM.m4b",
			Total:      1, Done: 1, DurationSeconds: fpT(58320), WordCount: ipT(124800), EmbedChunkCount: ipT(412)},
		{Dir: "/books/audio-libation/Andy Weir/The Martian",
			SamplePath: "/books/audio-libation/Andy Weir/The Martian/TM.m4b",
			Total:      1, Done: 1},
		{Dir: "/books/audio-libation/Frank Herbert/Dune",
			SamplePath: "/books/audio-libation/Frank Herbert/Dune/01.mp3",
			Total:      24, Done: 22, Pending: 2},
	}
	totals := db.LibraryTotals{TotalBooks: 3, FullyTranscribed: 2, WithPending: 1}
	out := formatBookTree(context.Background(), books, 3, 0, totals, meta).Content[0].(*mcp.TextContent).Text
	assert.Contains(t, out, "Library: 3 books — 2 fully transcribed, 1 with pending tracks.")
	assert.Contains(t, out, "Library: 3 book(s) across 2 author(s)")
	assert.Contains(t, out, "Andy Weir\n")
	assert.Contains(t, out, "Frank Herbert\n")
	assert.Contains(t, out, "• Project Hail Mary — tracks: 1/1 done")
	assert.Contains(t, out, "• The Martian — tracks: 1/1 done")
	assert.Contains(t, out, "• Dune — tracks: 22/24 done, 2 pending")
	assert.Contains(t, out, "words: 124800")
	assert.Contains(t, out, "chunks: 412")
	// Tree view KEEPS the per-book dir line.
	assert.Contains(t, out, "dir: /books/audio-libation/Andy Weir/Project Hail Mary")
}

// TestFormatChapterZeroSuppressed asserts the dead "Chapter 0:" label is dropped
// when there's no real chapter data (index 0 + empty title), while a real chapter
// (non-zero index or a title) still renders.
func TestFormatChapterZeroSuppressed(t *testing.T) {
	// No chapter data → no "Chapter" prefix at all.
	noChap := []db.SearchResultWithMetadata{{
		ID: "c1", Content: "passage", Author: "A", Title: "B",
		ChunkIndex: 4, TotalChunks: 10, Similarity: 0.5, ChunkID: "c1",
	}}
	sem := formatSearchResultsOpts(noChap, searchSemantic, "q", 0).Content[0].(*mcp.TextContent).Text
	assert.NotContains(t, sem, "Chapter 0:")
	assert.NotContains(t, sem, "Chapter")
	assert.Contains(t, sem, "(chunk 5/10, similarity: 50%)")

	txt := formatSearchResultsOpts(noChap, searchText, "q", 0).Content[0].(*mcp.TextContent).Text
	assert.NotContains(t, txt, "Chapter")
	assert.Contains(t, txt, "(chunk 5/10, ranked by trigram match)")

	ctx := formatSearchResults(noChap).Content[0].(*mcp.TextContent).Text
	assert.NotContains(t, ctx, "Chapter")
	assert.Contains(t, ctx, "(chunk 5/10)")

	// A populated chapter (index 0 but with a title) still renders.
	titled := []db.SearchResultWithMetadata{{
		ID: "c2", Content: "x", Author: "A", Title: "B",
		ChunkIndex: 0, TotalChunks: 3, ChapterIndex: 0, ChapterTitle: "Prologue", ChunkID: "c2",
	}}
	out := formatSearchResults(titled).Content[0].(*mcp.TextContent).Text
	assert.Contains(t, out, "Chapter 0: Prologue (chunk 1/3)")
}

func fpT(v float64) *float64 { return &v }
func ipT(v int) *int         { return &v }
