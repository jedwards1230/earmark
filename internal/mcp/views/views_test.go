package views

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestHTML(t *testing.T) {
	builtIn, err := HTML("passages", "")
	if err != nil || !strings.Contains(builtIn, "<html") {
		t.Fatalf("built-in page: err=%v, %d bytes", err, len(builtIn))
	}

	dir := t.TempDir()
	if got, err := HTML("passages", dir); got != builtIn || err == nil {
		t.Errorf("without a file in the override directory: want the built-in page and an error, got %d bytes and %v", len(got), err)
	}
	if err := os.WriteFile(filepath.Join(dir, "passages.html"), []byte("<html>mine</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := HTML("passages", dir); got != "<html>mine</html>" || err != nil {
		t.Errorf("override = %q, %v", got, err)
	}

	if got, err := HTML("nope", dir); got != "" || err == nil {
		t.Errorf("unknown view = %q, %v; want an error", got, err)
	}
}

// TestBuiltPages checks rules every app has to keep. They are tested on what
// ships, the built files.
func TestBuiltPages(t *testing.T) {
	entries, err := embedded.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	style := regexp.MustCompile(`(?s)<style[^>]*>(.*?)</style>`)
	// Hosts size the frame to the content, so a height taken from the viewport
	// locks the frame at the size it started with.
	viewportHeight := regexp.MustCompile(`[\d.]+(?:[sld]?v(?:h|b|min|max))\b`)
	// The frame has no network access unless the resource asks for it.
	external := regexp.MustCompile(`(?:src|href)\s*=\s*["']?(?:https?:)?//|@import|url\(\s*["']?(?:https?:)?//`)

	for _, e := range entries {
		t.Run(e.Name(), func(t *testing.T) {
			page, err := HTML(strings.TrimSuffix(e.Name(), ".html"), "")
			if err != nil {
				t.Fatal(err)
			}
			var css strings.Builder
			for _, m := range style.FindAllStringSubmatch(page, -1) {
				css.WriteString(m[1])
			}
			if css.Len() == 0 {
				t.Fatal("no <style> block")
			}
			if got := viewportHeight.FindAllString(css.String(), -1); len(got) > 0 {
				t.Errorf("CSS uses viewport units %q", got)
			}
			// It stops the chat from scrolling while the pointer is over the app.
			if strings.Contains(css.String(), "overscroll-behavior") {
				t.Error("CSS sets overscroll-behavior")
			}
			// What light-dark() turns into for old browsers. It follows the
			// system's theme, so a dark host on a light system gets light colours.
			if strings.Contains(css.String(), "--lightningcss-light") {
				t.Error("light-dark() was rewritten: the build's cssTarget is too old")
			}
			// Everything around the scripts: markup and styles.
			markup := regexp.MustCompile(`(?s)(<script[^>]*>).*?</script>`).ReplaceAllString(page, "$1</script>")
			if got := external.FindAllString(markup, -1); len(got) > 0 {
				t.Errorf("page loads from elsewhere: %q", got)
			}
			if strings.Contains(markup, `type="module" crossorigin src=`) {
				t.Error("the script was not inlined")
			}
		})
	}
}
