package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/jackc/pgx/v5"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/metaprovider"
)

// readerDB is a book of three audio files: five chunks, none yet, one.
type readerDB struct {
	SimpleMockDB
	files     map[string][]string // audio file → chunk ids, in order
	tracksErr error
	err       error // every chunk read
	hang      bool  // chunk reads wait for their context
	windows   []int
	searched  string
}

const readerDir = "/books/titled/Ann Author/The Whale [B000000009]"

func newReaderDB() *readerDB {
	return &readerDB{
		files: map[string][]string{
			"1.mp3": {"a0", "a1", "a2", "a3", "a4"},
			"2.mp3": {"b0"},
			"3.mp3": nil,
		},
	}
}

func (d *readerDB) GetBookSummaries(_ context.Context, f db.BookFilter) ([]db.BookSummary, int, error) {
	if !strings.Contains("the whale", strings.ToLower(f.Query)) {
		return nil, 0, nil
	}
	return []db.BookSummary{{Dir: readerDir, SamplePath: readerDir + "/1.mp3", Total: 3, Done: 2}}, 1, nil
}

func (d *readerDB) chunk(file string, i int) db.SearchResultWithMetadata {
	id := d.files[file][i]
	return db.SearchResultWithMetadata{
		ID: id, FilePath: readerDir + "/" + file, StartSec: float64(i * 100), ChapterTitle: "Part of " + file, Content: "text of " + id,
	}
}

func (d *readerDB) GetChunkContext(ctx context.Context, chunkID string, window int) ([]db.SearchResultWithMetadata, error) {
	d.windows = append(d.windows, window)
	if d.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if d.err != nil {
		return nil, d.err
	}
	for file, ids := range d.files {
		at := slices.Index(ids, chunkID)
		if at < 0 {
			continue
		}
		var out []db.SearchResultWithMetadata
		for i := max(0, at-window); i < len(ids) && i <= at+window; i++ {
			out = append(out, d.chunk(file, i))
		}
		return out, nil
	}
	return nil, fmt.Errorf("find chunk %q: %w", chunkID, pgx.ErrNoRows)
}

func (d *readerDB) GetBookTracks(context.Context, string) ([]db.RecentJob, error) {
	if d.tracksErr != nil {
		return nil, d.tracksErr
	}
	var out []db.RecentJob
	for i := range len(d.files) {
		t := track(fmt.Sprintf("%s/%d.mp3", readerDir, i+1), 500)
		t.ID = fmt.Sprintf("%d.mp3", i+1)
		out = append(out, t)
	}
	return out, nil
}

func (d *readerDB) EdgeChunkID(_ context.Context, jobID string, last bool) (string, error) {
	ids := d.files[jobID]
	switch {
	case len(ids) == 0:
		return "", nil
	case last:
		return ids[len(ids)-1], nil
	default:
		return ids[0], nil
	}
}

// TextSearch puts a near miss before the real match, as the ranked search can.
func (d *readerDB) TextSearch(context.Context, string, int) ([]db.SearchResultWithMetadata, error) {
	d.searched = "everywhere"
	return []db.SearchResultWithMetadata{d.chunk("1.mp3", 0), d.chunk("1.mp3", 2)}, nil
}

func (d *readerDB) TextSearchInBook(_ context.Context, dir, _ string, _ int) ([]db.SearchResultWithMetadata, error) {
	d.searched = dir
	return []db.SearchResultWithMetadata{d.chunk("1.mp3", 0), d.chunk("1.mp3", 2)}, nil
}

func showTranscript(t *testing.T, d *readerDB, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	meta := metaprovider.NewPathProvider(`[{"root":"titled","layout":"author/title"}]`, "/books")
	res, err := NewToolHandlers(d, meta).handleShowTranscript(context.Background(), req("show_transcript", args))
	if err != nil {
		t.Fatalf("handler returned a protocol error: %v", err)
	}
	return res
}

func readerOutput(t *testing.T, res *mcp.CallToolResult) ReaderOutput {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", res.Content[0].(*mcp.TextContent).Text)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out ReaderOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func chunkIDs(out ReaderOutput) string {
	ids := make([]string, len(out.Chunks))
	for i, c := range out.Chunks {
		ids[i] = c.ChunkID
	}
	return strings.Join(ids, " ")
}

// TestShowTranscriptPaging covers where the reader opens and what each page
// holds, across audio files and up to both ends.
func TestShowTranscriptPaging(t *testing.T) {
	const (
		starts  = "The book starts here."
		nothing = "The next part isn't ready to read yet."
	)
	for _, tt := range []struct {
		name          string
		args          map[string]any
		chunks        string
		openAt        string
		before, after ReaderEdge
	}{
		{"at a passage", map[string]any{"chunkID": "a2"}, "a1 a2 a3", "a2", ReaderEdge{More: true}, ReaderEdge{More: true}},
		{"at exact words", map[string]any{"find": "Text of a2!"}, "a1 a2 a3", "a2", ReaderEdge{More: true}, ReaderEdge{More: true}},
		{"at a book's start", map[string]any{"book": "The Whale"}, "a0 a1", "", ReaderEdge{Note: starts}, ReaderEdge{More: true}},
		{"at the last chunk of a file", map[string]any{"chunkID": "a4"}, "a3 a4", "a4", ReaderEdge{More: true}, ReaderEdge{More: true}},
		{"at the last chunk there is", map[string]any{"chunkID": "b0"}, "b0", "b0", ReaderEdge{More: true}, ReaderEdge{Note: nothing}},
		{"after", map[string]any{"after": "a1"}, "a2 a3", "", ReaderEdge{More: true}, ReaderEdge{More: true}},
		{"after, up to the end of the file", map[string]any{"after": "a2"}, "a3 a4", "", ReaderEdge{More: true}, ReaderEdge{More: true}},
		{"after, into the next file", map[string]any{"after": "a4"}, "b0", "", ReaderEdge{More: true}, ReaderEdge{Note: nothing}},
		{"after the last chunk", map[string]any{"after": "b0"}, "", "", ReaderEdge{More: true}, ReaderEdge{Note: nothing}},
		{"before", map[string]any{"before": "a4"}, "a2 a3", "", ReaderEdge{More: true}, ReaderEdge{More: true}},
		{"before, up to the start", map[string]any{"before": "a2"}, "a0 a1", "", ReaderEdge{Note: starts}, ReaderEdge{More: true}},
		{"before, into the previous file", map[string]any{"before": "b0"}, "a3 a4", "", ReaderEdge{More: true}, ReaderEdge{More: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newReaderDB()
			out := readerOutput(t, showTranscript(t, d, tt.args))
			if got := chunkIDs(out); got != tt.chunks {
				t.Errorf("chunks = %q, want %q", got, tt.chunks)
			}
			if out.OpenAt != tt.openAt {
				t.Errorf("openAt = %q, want %q", out.OpenAt, tt.openAt)
			}
			if out.Before != tt.before || out.After != tt.after {
				t.Errorf("before, after = %+v, %+v, want %+v, %+v", out.Before, out.After, tt.before, tt.after)
			}
			if out.Title != "The Whale" || out.Author != "Ann Author" {
				t.Errorf("book = %q by %q", out.Title, out.Author)
			}
			if w := slices.Max(d.windows); w > readerPage+1 {
				t.Errorf("read %d chunks to each side, want at most %d", w, readerPage+1)
			}
		})
	}
}

// TestShowTranscriptPlaces: a chunk says where it is on the whole book's clock.
func TestShowTranscriptPlaces(t *testing.T) {
	out := readerOutput(t, showTranscript(t, newReaderDB(), map[string]any{"chunkID": "b0"}))
	want := ReaderChunk{ChunkID: "b0", Text: "text of b0", Place: "Part of 2.mp3 at 8:20", Section: "Part of 2.mp3"}
	if out.Chunks[0] != want {
		t.Errorf("chunk = %+v, want %+v", out.Chunks[0], want)
	}
}

// TestShowTranscriptWithoutTracks: when the list of files can't be read the
// text still opens, and the ends say what is unknown instead of "the end".
func TestShowTranscriptWithoutTracks(t *testing.T) {
	d := newReaderDB()
	d.tracksErr = errors.New("boom")
	out := readerOutput(t, showTranscript(t, d, map[string]any{"chunkID": "a4"}))
	if chunkIDs(out) != "a3 a4" || out.After.More || !strings.HasPrefix(out.After.Note, "Couldn't tell") {
		t.Errorf("got %+v", out)
	}
}

func TestShowTranscriptFindScope(t *testing.T) {
	d := newReaderDB()
	out := readerOutput(t, showTranscript(t, d, map[string]any{"find": "text of a2", "book": "whale"}))
	if d.searched != readerDir || out.OpenAt != "a2" || out.Find != "text of a2" {
		t.Errorf("searched %q, opened at %q, find %q", d.searched, out.OpenAt, out.Find)
	}

	// Only near misses: nothing to open, and not an error.
	out = readerOutput(t, showTranscript(t, d, map[string]any{"find": "white whale"}))
	if len(out.Chunks) != 0 || out.Note != "“white whale” isn't in your books word for word." {
		t.Errorf("near misses gave %+v", out)
	}
}

func TestShowTranscriptErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		args map[string]any
		err  error
		want string
	}{
		{"nowhere to open", nil, nil, "Say where to open"},
		{"both directions", map[string]any{"after": "a1", "before": "a3"}, nil, "not both"},
		{"unknown book", map[string]any{"book": "Emma"}, nil, "Emma"},
		{"chunk gone", map[string]any{"after": "zz"}, nil, "rebuilt"},
		{"database", map[string]any{"chunkID": "a1"}, errors.New("boom"), "Failed to load the transcript: boom"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newReaderDB()
			d.err = tt.err
			res := showTranscript(t, d, tt.args)
			if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, tt.want) {
				t.Errorf("isError=%v text=%q, want an error with %q", res.IsError, text, tt.want)
			}
		})
	}
}

// TestShowTranscriptDeadline: a stuck read ends before the host gives up on it.
func TestShowTranscriptDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newReaderDB()
		d.hang = true
		res := showTranscript(t, d, map[string]any{"chunkID": "a1"})
		if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, "took too long") {
			t.Errorf("isError=%v text=%q", res.IsError, text)
		}
	})
}

// TestReaderText: without the app the text itself is in the reply, with how to
// read on in each direction that has more.
func TestReaderText(t *testing.T) {
	const earlier, later = "first ID as `before`", "last ID as `after`"
	for _, tt := range []struct {
		name  string
		args  map[string]any
		want  []string
		never string
	}{
		{"middle", map[string]any{"chunkID": "a2"}, []string{"The Whale by Ann Author", "Part of 1.mp3 at 3:20 (ID: a2)\ntext of a2", earlier, later}, "starts here"},
		{"start", map[string]any{"book": "whale"}, []string{"The book starts here.", later}, earlier},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := showTranscript(t, newReaderDB(), tt.args).Content[0].(*mcp.TextContent).Text
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("text lacks %q:\n%s", want, text)
				}
			}
			if strings.Contains(text, tt.never) {
				t.Errorf("text says %q:\n%s", tt.never, text)
			}
		})
	}
}

// TestDemoReader follows the demo text the way the app does: from a match to
// both ends of a file, and across files.
func TestDemoReader(t *testing.T) {
	session := connectCapabilitiesInMemory(t, newDemoServer(":0", "classics").server)
	call := func(args map[string]any) ReaderOutput {
		t.Helper()
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "show_transcript", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return readerOutput(t, res)
	}
	out := call(map[string]any{"find": "loses his identity", "book": "Moby-Dick"})
	if len(out.Chunks) != 3 || out.OpenAt != out.Chunks[1].ChunkID || out.Title != "Moby-Dick" {
		t.Fatalf("opened at %+v", out)
	}
	frank := call(map[string]any{"book": "Frankenstein"})
	last := frank.Chunks[len(frank.Chunks)-1]
	next := call(map[string]any{"after": last.ChunkID})
	if last.Section != "Letter 1" || len(next.Chunks) != 1 || next.Chunks[0].Section != "Letter 2" {
		t.Errorf("after %+v came %+v", last, next)
	}
}
