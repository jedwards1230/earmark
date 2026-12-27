package mcp

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/config"
)

// TestAppsAreLinkedAndServed connects a real client and follows the path a host
// takes: the tool names a ui:// resource, and reading it returns the page with
// the MIME type hosts look for. Tools without an app must not name one.
func TestAppsAreLinkedAndServed(t *testing.T) {
	session := connectCapabilitiesInMemory(t, NewMCPServer(&SimpleMockDB{}, &config.Config{}).server)
	ctx := context.Background()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	linked := map[string]string{} // tool → resource
	for _, tool := range tools.Tools {
		if ui, ok := tool.Meta["ui"].(map[string]any); ok {
			linked[tool.Name], _ = ui["resourceUri"].(string)
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Errorf("%s opens an app but is not marked read-only", tool.Name)
			}
		}
	}
	want := map[string]string{
		"show_passages":               "ui://earmark/passages",
		"list_transcript_corrections": "ui://earmark/fixes",
	}
	if !maps.Equal(linked, want) {
		t.Errorf("tools linked to an app = %v, want %v", linked, want)
	}

	resources, err := session.ListResources(ctx, nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	if len(resources.Resources) != len(apps) {
		t.Errorf("listed %d resources, want one per app (%d)", len(resources.Resources), len(apps))
	}
	for tool, uri := range linked {
		res, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatalf("ReadResource(%s) for %s: %v", uri, tool, err)
		}
		if len(res.Contents) != 1 {
			t.Fatalf("%s returned %d contents, want 1", uri, len(res.Contents))
		}
		c := res.Contents[0]
		if c.URI != uri || c.MIMEType != "text/html;profile=mcp-app" {
			t.Errorf("%s served as %q with type %q", uri, c.URI, c.MIMEType)
		}
		if !strings.Contains(c.Text, "<html") {
			t.Errorf("%s is not an HTML page", uri)
		}
	}
}

// TestAppsViewsDir covers the MCP_VIEWS_DIR loop: the file on disk is served,
// re-read on every request, and a missing one falls back to the built-in page.
func TestAppsViewsDir(t *testing.T) {
	dir := t.TempDir()
	session := connectCapabilitiesInMemory(t, NewMCPServer(&SimpleMockDB{}, &config.Config{MCPViewsDir: dir}).server)
	read := func() string {
		t.Helper()
		res, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: passagesApp.uri()})
		if err != nil {
			t.Fatalf("ReadResource: %v", err)
		}
		return res.Contents[0].Text
	}

	if got := read(); !strings.Contains(got, "<html") {
		t.Errorf("without an override file got %q, want the built-in page", got)
	}
	for _, want := range []string{"<html>one</html>", "<html>two</html>"} {
		if err := os.WriteFile(filepath.Join(dir, "passages.html"), []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := read(); got != want {
			t.Errorf("served %q, want the file on disk %q", got, want)
		}
	}
}

// TestDemoOpensPassagesApp runs the tool through the demo server, the setup the
// view is developed against, and checks its structured content fits the
// declared output schema closely enough to be read back.
func TestDemoOpensPassagesApp(t *testing.T) {
	call := func(t *testing.T, scenario string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		session := connectCapabilitiesInMemory(t, newDemoServer(":0", scenario).server)
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "show_passages", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		return res
	}

	t.Run("active", func(t *testing.T) {
		out := decodePassages(t, call(t, "active", map[string]any{"query": "alone at sea"}))
		if out.Count != len(demoPassageHits) || len(out.Books) != len(demoPassageBooks) {
			t.Errorf("got %d passages in %d books, want %d in %d", out.Count, len(out.Books), len(demoPassageHits), len(demoPassageBooks))
		}
	})
	t.Run("empty", func(t *testing.T) {
		res := call(t, "empty", map[string]any{"query": "alone at sea"})
		if out := decodePassages(t, res); out.Count != 0 || out.Books == nil {
			t.Errorf("got %+v, want no passages and a books list", out)
		}
	})
	t.Run("search-flaky fails once", func(t *testing.T) {
		session := connectCapabilitiesInMemory(t, newDemoServer(":0", "search-flaky").server)
		for i, wantErr := range []bool{true, false} {
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "show_passages", Arguments: map[string]any{"query": "sea"}})
			if err != nil || res.IsError != wantErr {
				t.Errorf("call %d: isError=%v err=%v, want isError=%v", i+1, res.IsError, err, wantErr)
			}
		}
	})
}

// decodePassages reads a result's structured content back the way a client
// does, through JSON.
func decodePassages(t *testing.T, res *mcp.CallToolResult) PassagesOutput {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", res.Content[0].(*mcp.TextContent).Text)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out PassagesOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
	return out
}
