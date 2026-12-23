package patch

import (
	"strings"
	"unicode"
)

// Recase carries the capitalisation of the replaced span onto an all-lowercase
// correction (CONTRACT §2.17 "Capitalisation"). The judge writes many
// corrections in lowercase — it learned on lowercase parakeet text — and on a
// cased transcript a verbatim splice would fix a name's spelling and lose its
// capital ("Dermstrang" → "durmstrang").
//
// It acts only when correction has no upper-case letter and span has at least
// one; any other correction is returned unchanged, so a correction that already
// carries a capital is taken exactly as written. When it acts:
//
//   - the same number of words: each correction word copies its span word's
//     pattern — ALL CAPS (two or more letters, all upper) → upper-cased, a
//     leading capital → first letter capitalised, lower → left alone.
//     Apostrophes stay where they are ("Creature's" → "kreacher's" →
//     "Kreacher's"); a hyphenated word whose parts line up with the span
//     word's parts copies the pattern part by part ("Mary-Jane" → "Mary-Jayne");
//   - a different number of words: when name is true (the finding is a
//     misheard_proper_noun, IssueProperNoun) and every span word starts with a
//     capital, every correction word does, except a minor word (minorWords:
//     "of", "the", "le", …) after the first ("Dermstrang" → "durm of strang"
//     → "Durm of Strang"). Otherwise, if the first span word starts with a
//     capital, only the first correction word does: a capitalised word that is
//     not a name is most likely a sentence opener ("Their" → "they are" →
//     "They are").
//
// Pure and deterministic, like the rest of replay: the same span and
// correction always give the same text, so a rebuild stays byte-identical.
// Only the replayed text changes; transcript_findings.suggested_correction is
// never rewritten.
func Recase(span, correction string, name bool) string {
	if hasUpper(correction) || !hasUpper(span) {
		return correction
	}
	orig := strings.Fields(span)
	words := wordRanges(correction)
	if len(orig) == 0 || len(words) == 0 {
		return correction
	}

	var b strings.Builder
	b.Grow(len(correction))
	last := 0
	emit := func(i int, w string) {
		b.WriteString(correction[last:words[i].start])
		b.WriteString(w)
		last = words[i].end
	}

	switch {
	case len(orig) == len(words):
		for i, r := range words {
			emit(i, copyWordCase(orig[i], correction[r.start:r.end]))
		}
	case name && allCapitalised(orig):
		for i, r := range words {
			w := correction[r.start:r.end]
			if i > 0 && minorWords[strings.TrimFunc(w, notLetter)] {
				emit(i, w) // title case keeps "of", "the", "le", … lowercase
				continue
			}
			emit(i, capitaliseFirst(w))
		}
	case startsCapitalised(orig[0]):
		emit(0, capitaliseFirst(correction[words[0].start:words[0].end]))
	default:
		return correction
	}
	b.WriteString(correction[last:])
	return b.String()
}

// IssueProperNoun is the transcript_findings.issue_type of a misheard name
// (CONTRACT §2.15). Only a correction of this type is title-cased when its word
// count differs from the span's; see Recase.
const IssueProperNoun = "misheard_proper_noun"

// minorWords stay lowercase after the first word when Recase title-cases a
// name whose word count differs from the span's: articles, short
// conjunctions and prepositions, and the name particles common in the library
// ("Morgan le Fay", "Ludwig van Beethoven"). A word in the span keeps its own
// case on the same-count path, so this list only matters when words are added.
var minorWords = map[string]bool{
	"a": true, "an": true, "and": true, "as": true, "at": true, "but": true,
	"by": true, "for": true, "in": true, "nor": true, "of": true, "on": true,
	"or": true, "the": true, "to": true,
	"da": true, "de": true, "del": true, "della": true, "der": true, "di": true,
	"du": true, "la": true, "le": true, "van": true, "von": true,
}

// byteRange is a [start, end) byte range of one whitespace-separated word.
type byteRange struct{ start, end int }

// wordRanges finds the whitespace-separated words of s, keeping their
// positions so the separators between them survive Recase verbatim.
func wordRanges(s string) []byteRange {
	var out []byteRange
	start := -1
	for i, r := range s {
		switch {
		case unicode.IsSpace(r) && start >= 0:
			out = append(out, byteRange{start, i})
			start = -1
		case !unicode.IsSpace(r) && start < 0:
			start = i
		}
	}
	if start >= 0 {
		out = append(out, byteRange{start, len(s)})
	}
	return out
}

// copyWordCase gives the lowercase word w the case pattern of orig.
func copyWordCase(orig, w string) string {
	if op, wp := strings.Split(orig, "-"), strings.Split(w, "-"); len(op) > 1 && len(op) == len(wp) {
		for i := range wp {
			wp[i] = copyWordCase(op[i], wp[i])
		}
		return strings.Join(wp, "-")
	}
	switch {
	case allCaps(orig):
		return strings.ToUpper(w)
	case startsCapitalised(orig):
		return capitaliseFirst(w)
	default:
		return w
	}
}

// capitaliseFirst upper-cases the first letter of w, leaving any leading
// punctuation ("'tis" → "'Tis") and every later letter alone.
func capitaliseFirst(w string) string {
	for i, r := range w {
		if unicode.IsLetter(r) {
			return w[:i] + string(unicode.ToTitle(r)) + w[i+len(string(r)):]
		}
	}
	return w
}

// startsCapitalised reports whether the first letter of w is upper-case.
func startsCapitalised(w string) bool {
	for _, r := range w {
		if unicode.IsLetter(r) {
			return unicode.IsUpper(r) || unicode.IsTitle(r)
		}
	}
	return false
}

// allCapitalised reports whether every word starts with a capital.
func allCapitalised(words []string) bool {
	for _, w := range words {
		if !startsCapitalised(w) {
			return false
		}
	}
	return true
}

// allCaps reports whether w has two or more letters and all are upper-case.
// A single capital ("I", "A") is a leading capital, not an acronym.
func allCaps(w string) bool {
	letters := 0
	for _, r := range w {
		if !unicode.IsLetter(r) {
			continue
		}
		if !unicode.IsUpper(r) {
			return false
		}
		letters++
	}
	return letters >= 2
}

// notLetter reports whether r is not a letter (TrimFunc's cut set for the
// minor-word lookup, so "of," and "the." still match).
func notLetter(r rune) bool { return !unicode.IsLetter(r) }

// hasUpper reports whether s has any upper- or title-case letter.
func hasUpper(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsUpper(r) || unicode.IsTitle(r) }) >= 0
}
