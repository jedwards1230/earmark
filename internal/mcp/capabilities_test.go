package mcp

import (
	"context"
	"encoding/json"
	"testing"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/config"
)

// connectCapabilitiesInMemory wires a client to srv over an in-memory
// transport (net.Pipe under the hood — no sockets, no stdio) and returns the
// connected client session. The caller must close the session.
func connectCapabilitiesInMemory(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	serverTransport, clientTransport := mcp.NewInMemoryTransports()

	if _, err := srv.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("server Connect: %v", err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "capabilities-test-client", Version: "v0.0.1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// TestInitializeCapabilities runs a real in-memory MCP `initialize` handshake
// against the server NewMCPServer builds, and asserts the negotiated
// capabilities carry the parity contract this migration must preserve
// (see docs/projects/mcp-official-sdk-migration-plan.md, parity rule 3):
//
//   - `tools` and `resources` MUST be present and truthy. The SDK auto-derives
//     {"listChanged":true} for each from what is registered (the tools, and the
//     MCP Apps pages) since ServerOptions.Capabilities is left nil in
//     NewMCPServer. A falsy `resources: {}` would be read as "no resources" by
//     ContextForge's federation gate (`if capabilities.get("resources")`) — the
//     exact trap a hand-set Capabilities could reintroduce.
//
// The full capabilities JSON is logged (via -v) so the owner can quote it in
// the migration digest.
func TestInitializeCapabilities(t *testing.T) {
	srv := NewMCPServer(&SimpleMockDB{}, &config.Config{})
	session := connectCapabilitiesInMemory(t, srv.server)

	result := session.InitializeResult()
	if result == nil {
		t.Fatal("InitializeResult() is nil after a successful Connect")
	}

	raw, err := json.MarshalIndent(result.Capabilities, "", "  ")
	if err != nil {
		t.Fatalf("marshal capabilities: %v", err)
	}
	t.Logf("initialize capabilities:\n%s", raw)

	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}

	for _, name := range []string{"tools", "resources"} {
		capRaw, ok := m[name]
		if !ok {
			t.Errorf("capabilities.%s is absent, want present", name)
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal(capRaw, &obj); err != nil {
			t.Fatalf("unmarshal capabilities.%s: %v", name, err)
		}
		if len(obj) == 0 {
			t.Errorf("capabilities.%s is an empty object %s — want a truthy object (e.g. {\"listChanged\":true}); a bare {} is Python-falsy and would break ContextForge federation", name, capRaw)
		}
	}
}
