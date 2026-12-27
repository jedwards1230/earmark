package mcp

import (
	"context"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/earmark/internal/mcp/views"
)

// This file registers earmark's MCP Apps (CONTRACT §2.2.2): small pages a host
// that supports the MCP Apps extension shows next to a tool's result. Each app
// is one HTML resource plus the tool that links to it through
// _meta.ui.resourceUri. Hosts without the extension ignore both and use the
// tool's text and structured content as before.

// appMIMEType marks a resource as an MCP App. Hosts compare it exactly.
const appMIMEType = "text/html;profile=mcp-app"

// app is one MCP App. id names the built page (internal/mcp/views/<id>.html)
// and the resource (ui://earmark/<id>).
type app struct {
	id          string
	title       string
	description string
}

// passagesApp shows search hits grouped by book (opened by show_passages).
var passagesApp = app{
	id:          "passages",
	title:       "Passages, book by book",
	description: "Search hits grouped by book, with marks showing where in each book they fall.",
}

// readerApp shows a transcript to read on from a passage (opened by
// show_transcript).
var readerApp = app{
	id:          "reader",
	title:       "Read a transcript",
	description: "A book's transcript, opened at a passage, to read on in either direction.",
}

// libraryApp shows the library to look through (opened by show_library).
var libraryApp = app{
	id:          "library",
	title:       "Browse the library",
	description: "The library's books by series, to filter and to pick one to search or read.",
}

// apps lists every app the server offers. A new app is an entry here, a page in
// views/, and app.meta() on the tool that opens it.
var apps = []app{passagesApp, readerApp, libraryApp}

func (a app) uri() string { return "ui://earmark/" + a.id }

// meta is the tool _meta that makes a host open the app on the tool's result.
func (a app) meta() mcp.Meta {
	return mcp.Meta{"ui": map[string]any{"resourceUri": a.uri()}}
}

// registerApps adds one HTML resource per app. The page is read on every
// request, so with viewsDir set (MCP_VIEWS_DIR) a rebuilt view shows up without
// a restart.
func registerApps(srv *mcp.Server, viewsDir string, warn func(msg string, args ...any)) {
	for _, a := range apps {
		srv.AddResource(&mcp.Resource{
			URI:         a.uri(),
			Name:        a.id,
			Title:       a.title,
			Description: a.description,
			MIMEType:    appMIMEType,
		}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			html, err := views.HTML(a.id, viewsDir)
			if html == "" {
				return nil, err
			}
			if err != nil {
				warn("MCP app view override not usable, serving the built-in page", "app", a.id, "error", err)
			}
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{{URI: a.uri(), MIMEType: appMIMEType, Text: html}},
			}, nil
		})
	}
}
