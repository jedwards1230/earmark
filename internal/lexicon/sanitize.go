package lexicon

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxEntryRunes caps a term, an alias or a sounds_like entry, in runes after
// whitespace is collapsed. Measured on 32 generated lexicons (1,600+ terms):
// term length p50 9, p95 19, p99 28, max 40; the longest variant 42.
const MaxEntryRunes = 48

// Dropped counts the entries of a reply the sanitiser refused (CONTRACT §2.21
// "Sanitising"). Blank entries, repeats and an alias equal to its own term
// are not counted: they carry nothing.
type Dropped struct {
	// Terms refused, each with its aliases and sounds_like.
	Terms int `json:"terms"`
	// Variants are aliases and sounds_like entries refused on their own (a
	// kept term's).
	Variants int `json:"variants"`
}

// CleanEntry is the sanitiser every term, alias and sounds_like entry passes
// before it can be stored or reach an ASR prompt: whitespace collapsed to
// single spaces, then refused (ok false) unless it is 1–MaxEntryRunes runes
// of Unicode letters and combining marks, digits, the ASCII space, the
// apostrophes ' and ’, the hyphen and the period, with at least one letter.
// Web-sourced text can carry anything — markup, control and zero-width
// characters, prompt fragments — and none of it belongs in a recogniser's
// biasing list. "Ra'zac", "Nimbus 2000", "E. R. Eddison" and
// "D-X-three-nine-oh-six" pass; "Brisingr!", "Dungeon Crawler World: Earth"
// and "1984" do not.
func CleanEntry(s string) (string, bool) {
	s = oneLine(s)
	if s == "" || utf8.RuneCountInString(s) > MaxEntryRunes {
		return s, false
	}
	letter := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r):
			letter = true
		case unicode.Is(unicode.M, r), unicode.IsDigit(r):
		case r == ' ', r == '\'', r == '’', r == '-', r == '.':
		default:
			return s, false
		}
	}
	return s, letter
}

// MaxASRTerms caps the strings ASRTerms hands the recogniser — terms and
// aliases together, every string emitted counted once. A term's aliases ride
// on the cap like any other string, so a lexicon with many aliases reaches
// the recogniser shorter in terms; the list never grows past the cap.
//
// Why 150 and not the benchmark's 60 (bench/asr/run.py --bias-top 60): on
// real lists, coverage of the corrected / reference names plateaus by rank 60
// for the four public-domain benchmark books, but not for bigger lists. A
// 122-term Harry Potter list has its corrected names at ranks 69–71 (0 %
// covered at 60, 100 % at 80); an 85-term The Fifth Season list goes from
// 50 % to 75 % between 60 and 80. Models list characters first and places
// later, so a low cap cuts the places. Lists observed: 1–122 terms, median
// ~45. The prompt cost is small: ~4 tokens a string, so 150 strings is ~600
// tokens per 20-minute audio window. A GPU A/B (60 vs 150 on Nemotron) is
// pending in the ASR bench's Gate 0; revisit this cap with its result.
const MaxASRTerms = 150

// ASRTerms is the biasing list the ASR runner reads for a lexicon (CONTRACT
// §2.21 "ASR terms"), at most limit strings (≤ 0 → MaxASRTerms). The rule,
// which the ASR bench mirrors:
//
//  1. Walk the terms in rank order (the model's order). A term that fails
//     CleanEntry is skipped together with its aliases.
//  2. For each term emit the term, then its aliases in order; an alias that
//     fails CleanEntry is skipped.
//  3. Deduplicate case-insensitively: a string already emitted is skipped and
//     not counted.
//  4. Every emitted string counts toward the cap. Stop at the first string
//     that would exceed it: a term can be emitted with only some of its
//     aliases, and nothing after the cap is emitted.
//
// sounds_like entries are never included: they are how a listener mishears a
// name, the opposite of what to bias toward. A stored lexicon is re-sanitised
// here, so rows written before the sanitiser existed are safe too. Never nil.
func ASRTerms(terms []Term, limit int) []string {
	if limit <= 0 {
		limit = MaxASRTerms
	}
	out := []string{}
	seen := map[string]bool{}
	// add emits s unless it is a repeat; false once the cap is reached.
	add := func(s string) bool {
		if k := strings.ToLower(s); !seen[k] {
			if len(out) == limit {
				return false
			}
			seen[k] = true
			out = append(out, s)
		}
		return true
	}
	for _, t := range terms {
		term, ok := CleanEntry(t.Term)
		if !ok {
			continue
		}
		if !add(term) {
			return out
		}
		for _, a := range t.Aliases {
			if a, ok := CleanEntry(a); ok && !add(a) {
				return out
			}
		}
	}
	return out
}
