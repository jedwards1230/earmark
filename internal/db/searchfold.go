package db

import "unicode"

// SearchFold is search_fold (migration 00030) in Go: apostrophes deleted,
// lowercased, every run of other characters that are not letters or digits one
// space, trimmed. TestIntegrationSearchFoldMatchesGo pins it to the SQL function.
func SearchFold(s string) string {
	r, _ := SearchFoldRunes(s)
	return string(r)
}

// SearchFoldRunes is SearchFold that also returns, for each folded rune, the
// rune offset in s it came from (a collapsed separator maps to its first rune).
// The text search uses it to centre a snippet on a match the database found in
// folded form.
//
// The SQL side folds under the ICU root collation, so letters and digits are
// Unicode's (general categories L* and Nd, as unicode.IsLetter / IsDigit) and
// case mapping is Unicode's. Go's per-rune unicode.ToLower is the simple
// mapping; ICU's lower() is the full one, so the two differ only where the full
// mapping is contextual or expands (Greek final sigma, İ U+0130), which moves a
// snippet but never changes which chunks match.
func SearchFoldRunes(s string) ([]rune, []int) {
	in := []rune(s)
	out := make([]rune, 0, len(in))
	origin := make([]int, 0, len(in))
	sep, sepAt := false, 0
	for i, r := range in {
		switch {
		case r == '\'' || r == '’' || r == '‘' || r == 'ʼ':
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
