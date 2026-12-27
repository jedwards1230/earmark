// Package views holds the built HTML of earmark's MCP Apps: one self-contained
// file per app, produced by the views/ TypeScript project at the repo root and
// committed here so `go build` never needs npm. The package knows nothing about
// MCP; internal/mcp registers the files as resources.
package views

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
)

//go:embed *.html
var embedded embed.FS

// HTML returns the page of the app called name (the file name without .html).
//
// dir overrides the embedded copy with the file on disk (MCP_VIEWS_DIR), so
// views/ can be worked on without rebuilding the binary. When dir is set but the
// file can't be read, HTML returns the embedded page together with the read
// error: the caller has a page to serve and a reason to log.
func HTML(name, dir string) (string, error) {
	page, err := embedded.ReadFile(name + ".html")
	if err != nil {
		return "", fmt.Errorf("no built view %q: %w", name, err)
	}
	if dir == "" {
		return string(page), nil
	}
	override, err := os.ReadFile(filepath.Join(dir, name+".html")) // #nosec G304 -- dir is the operator-set MCP_VIEWS_DIR, name a compile-time app id
	if err != nil {
		return string(page), fmt.Errorf("read view override: %w", err)
	}
	return string(override), nil
}
