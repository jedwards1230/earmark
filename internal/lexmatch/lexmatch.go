// Package lexmatch decides whether a book's lexicon (CONTRACT §2.21) supports
// a proposed correction — the rule behind the decide step's book-lexicon
// evidence (CONTRACT §2.19 "Book lexicon evidence", rule lexicon_words@v2).
//
// A correction is supported when it swaps a short misheard span for words the
// book's lexicon spells, and the words it removes are neither the lexicon's own
// words nor function words:
//
//   - the differing words (common leading and trailing words dropped) are
//     1–MaxHunkWords words on each side — a short substitution, never a
//     rewrite of a long span that might leave another wrong word in place;
//   - every word the correction adds is a lexicon word (a word of a term or an
//     alias, at least MinWordRunes long, not a function word);
//   - at least one added word is distinctive: not common English (the embedded
//     SCOWL-derived list) — "old" from an alias "Old Sanze" never supports
//     "hold" → "old" on its own;
//   - no word the correction removes is a lexicon word (the book already
//     spells it that way) or a function word ("and her" → "Ender"), or a
//     derived form of an added word ("trantorian" → "Trantor": the adjective
//     was right);
//   - every other word of the replacement — the words the correction keeps —
//     is a lexicon word or English (the embedded SCOWL size-60 list, accents
//     folded): "aragon protested but bromm was firm" → "eragon … bromm" fixes
//     one name and leaves another misspelt, so it is not supported.
//
// The rule does not ask which of the book's names the removed words sound
// most like: a "closer lexicon name" guard ("coroned" is Corund, not
// Corinius) was measured on the same 10 books and not shipped — it caught ~10
// wrong names but blocked ~60 right ones (19 "glayda" → Glaedr lost to the
// place Gil'ead, which sounds identical). The judge saw the context; the
// lexicon only vouches that the spelling is the book's.
//
// Removed words that are common content words are deliberately allowed: the
// ASR maps an invented name onto the nearest real word ("origins" for
// orogenes, "hell grind" for Helgrind), and those are most of what the
// lexicon fixes. Measured on 5,900 held findings of 10 books (2026-12-19):
// a common-word guard on the removed side cost ~90 mostly-correct fixes,
// while the function-word guard alone blocks the observed failures.
//
// v2 added the derived-form and kept-word checks after a blind label of 300
// v1-style supported findings (72 books): 290 right, 8 wrong, 2 unsure. On
// those rows v2 supports 272 right, 0 wrong, 1 unsure; over the 3,601
// lexicon applies of the v1 dry runs it holds 44 (1.2%), most of them
// partial fixes that leave another misspelt name in the span.
//
// Pure: no I/O. internal/decide loads the lexicon and applies the outcome.
package lexmatch

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/jedwards1230/earmark/internal/spelling"
)

// Identity of the rule, recorded in the decide recipe's params and in every
// decision event detail it lifts. Bump RuleID with any change here that can
// change a verdict — the function words, the common-word list, the tokens.
const (
	// RuleID names the rule set (decide recipe param lexicon_rule).
	RuleID = "lexicon_words@v2"
	// DetailRung is finding_events.detail.rung on the events it lifts.
	DetailRung = "lexicon"
	// MaxHunkWords is the most differing words either side may have.
	MaxHunkWords = 2
	// MinWordRunes is the shortest lexicon word: shorter words ("of", "al")
	// are too common in names to carry evidence.
	MinWordRunes = 3
)

// Verdicts (Result.Reason). Supported is the only one that supports.
const (
	Supported = "supported"
	// NoHunk — the differing words are not 1–MaxHunkWords on each side
	// (identical, an insertion or deletion, or a longer rewrite).
	NoHunk = "no_hunk"
	// AddedNotLexicon — an added word is not a lexicon word.
	AddedNotLexicon = "added_not_lexicon"
	// RemovedLexicon — a removed word is itself a lexicon word.
	RemovedLexicon = "removed_lexicon"
	// RemovedFunctionWord — a removed word is a function word.
	RemovedFunctionWord = "removed_function_word"
	// RemovedDerived — a removed word is an added word plus a derivational
	// suffix (trantorian → trantor, zimiamvian → zimiamvia).
	RemovedDerived = "removed_derived"
	// KeptUnknownWord — a word the correction keeps is neither a lexicon word
	// nor English: another misspelt name left in the span.
	KeptUnknownWord = "kept_unknown_word"
	// AddedCommonOnly — every added word is common English.
	AddedCommonOnly = "added_common_only"
)

// Entry is a lexicon term as stored in book_lexicons.terms: only the written
// forms are read (internal/lexicon owns the full shape; it imports
// internal/decide, so decide cannot import it).
type Entry struct {
	Term    string   `json:"term"`
	Aliases []string `json:"aliases"`
}

// DecodeEntries reads a stored terms array. Fields other than term and
// aliases are ignored; the stored rows passed lexicon.DecodeTerms when written.
func DecodeEntries(raw []byte) ([]Entry, error) {
	var es []Entry
	if err := json.Unmarshal(raw, &es); err != nil {
		return nil, fmt.Errorf("lexicon terms: %w", err)
	}
	return es, nil
}

// Vocab is a lexicon's words: each word of each term and alias (tokens as
// spelling.Tokens reads them — lower-case, possessive dropped, hyphen splits),
// at least MinWordRunes long and not a function word, mapped to the first
// term it came from.
type Vocab struct {
	words  map[string]string
	folded map[string]bool // words with accents folded (Fold)
}

// NewVocab builds the vocabulary of es, in order.
func NewVocab(es []Entry) *Vocab {
	v := &Vocab{words: map[string]string{}, folded: map[string]bool{}}
	for _, e := range es {
		for _, s := range append([]string{e.Term}, e.Aliases...) {
			for _, w := range spelling.Tokens(s) {
				if utf8.RuneCountInString(w) < MinWordRunes || IsFunctionWord(w) {
					continue
				}
				if _, ok := v.words[w]; !ok {
					v.words[w] = e.Term
				}
				v.folded[Fold(w)] = true
			}
		}
	}
	return v
}

// Len is the number of words.
func (v *Vocab) Len() int {
	if v == nil {
		return 0
	}
	return len(v.words)
}

// Has reports whether w (a spelling.Tokens token) is a lexicon word.
func (v *Vocab) Has(w string) bool {
	if v == nil {
		return false
	}
	_, ok := v.words[w]
	return ok
}

// Result is Check's verdict: Reason is Supported or the first check that
// failed; Added and Removed are the differing words (nil when there is no
// hunk); Terms the canonical terms the added lexicon words come from, sorted;
// Unknown the kept words that failed KeptUnknownWord.
type Result struct {
	Reason  string
	Added   []string
	Removed []string
	Terms   []string
	Unknown []string
}

// OK reports whether the lexicon supports the correction.
func (r Result) OK() bool { return r.Reason == Supported }

// Check applies the rule to a correction of original into replacement.
func (v *Vocab) Check(original, replacement string) Result {
	removed, added, ok := Hunk(original, replacement)
	if !ok {
		return Result{Reason: NoHunk}
	}
	r := Result{Added: added, Removed: removed}
	for _, w := range added {
		if !v.Has(w) {
			r.Reason = AddedNotLexicon
			return r
		}
		if t := v.words[w]; !slices.Contains(r.Terms, t) {
			r.Terms = append(r.Terms, t)
		}
	}
	slices.Sort(r.Terms)
	switch {
	case slices.ContainsFunc(removed, v.Has):
		r.Reason = RemovedLexicon
	case slices.ContainsFunc(removed, IsFunctionWord):
		r.Reason = RemovedFunctionWord
	case derivedForm(removed, added):
		r.Reason = RemovedDerived
	case !slices.ContainsFunc(added, func(w string) bool { return !IsCommon(w) }):
		r.Reason = AddedCommonOnly
	default:
		if r.Unknown = v.unknownKept(replacement, added); len(r.Unknown) > 0 {
			r.Reason = KeptUnknownWord
		} else {
			r.Reason = Supported
		}
	}
	return r
}

// derivationalSuffixes turn a name into an adjective or demonym. The short
// ones ("n", "ns") count only after a vowel (Zimiamvia → Zimiamvian).
var derivationalSuffixes = []string{"ian", "ians", "ean", "eans", "an", "ans", "ese", "ish", "ic", "ics", "ite", "ites", "n", "ns"}

// derivedForm reports whether a removed word is an added word (≥ 4 bytes)
// plus a derivational suffix.
func derivedForm(removed, added []string) bool {
	for _, r := range removed {
		for _, a := range added {
			if len(a) < 4 || len(r) <= len(a) || !strings.HasPrefix(r, a) {
				continue
			}
			rest := r[len(a):]
			if !slices.Contains(derivationalSuffixes, rest) {
				continue
			}
			if len(rest) > 2 || strings.ContainsAny(a[len(a)-1:], "aei") {
				return true
			}
		}
	}
	return false
}

// unknownKept is the words of replacement outside the added ones (≥
// MinWordRunes, no digit, not function words) that are neither lexicon
// words nor English, accents folded on both.
func (v *Vocab) unknownKept(replacement string, added []string) []string {
	var out []string
	for _, w := range spelling.Tokens(replacement) {
		if slices.Contains(added, w) || utf8.RuneCountInString(w) < MinWordRunes || IsFunctionWord(w) ||
			strings.ContainsFunc(w, unicode.IsDigit) || v.Has(w) {
			continue
		}
		if f := Fold(w); v.folded[f] || IsEnglish(w) || IsEnglish(f) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// Fold is w with its combining marks removed (NFD): "húrin" → "hurin".
func Fold(w string) string {
	if !strings.ContainsFunc(w, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return w
	}
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, norm.NFD.String(w))
}

// Hunk is the differing words of a correction: both sides as spelling.Tokens
// with their common leading and trailing tokens dropped. ok only when each
// side keeps 1–MaxHunkWords tokens (a substitution) and the sides differ.
func Hunk(original, replacement string) (removed, added []string, ok bool) {
	a, b := spelling.Tokens(original), spelling.Tokens(replacement)
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	removed, added = a[pre:len(a)-suf], b[pre:len(b)-suf]
	if len(removed) < 1 || len(added) < 1 || len(removed) > MaxHunkWords || len(added) > MaxHunkWords ||
		slices.Equal(removed, added) {
		return nil, nil, false
	}
	return slices.Clone(removed), slices.Clone(added), true
}

// IsFunctionWord reports whether w is a function word (pronoun, article,
// preposition, conjunction, auxiliary, common contraction), compared with
// its apostrophes removed.
func IsFunctionWord(w string) bool {
	return functionWords[strings.NewReplacer("'", "", "’", "").Replace(strings.ToLower(w))]
}

// IsCommon reports whether w (lower-case) is common English: in the embedded
// SCOWL-derived list (commonwords.txt), or a function word.
func IsCommon(w string) bool {
	return commonWords[strings.ToLower(w)] || IsFunctionWord(w)
}

// CommonWords is the size of the embedded common-word list.
func CommonWords() int { return len(commonWords) }

// IsEnglish reports whether w (lower-case) is an English word: common
// (IsCommon), or in the embedded SCOWL size-60 list (englishwords.txt).
func IsEnglish(w string) bool {
	return IsCommon(w) || englishWords()[strings.ToLower(w)]
}

// EnglishWords is the size of the embedded list beyond the common words.
func EnglishWords() int { return len(englishWords()) }

//go:embed englishwords.txt
var englishWordsTxt string

// englishWords is parsed on first use: only decide's lexicon pass needs it.
var englishWords = sync.OnceValue(func() map[string]bool { return parseWordList(englishWordsTxt) })

//go:embed commonwords.txt
var commonWordsTxt string

var commonWords = parseWordList(commonWordsTxt)

// parseWordList reads one word per line, skipping blanks and # comments.
func parseWordList(txt string) map[string]bool {
	m := map[string]bool{}
	for line := range strings.SplitSeq(txt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m[line] = true
	}
	return m
}

// functionWords is the closed-class English vocabulary, apostrophes removed.
// A copy of decide's evidence stopwords (d2a_new_tokens_verbatim@v1) on
// purpose: each rule's version pins its own list.
var functionWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a about above after again against all am an and any are as at be because
		been before being below between both but by can cannot could did do does doing down during each
		few for from further had has have having he her here hers herself him himself his how i if in
		into is it its itself just me more most my myself no nor not now of off on once only or other
		our ours ourselves out over own same she should so some such than that the their theirs them
		themselves then there these they this those through to too under until up very was we were
		what when where which while who whom why will with would you your yours yourself yourselves
		im ive id ill youre youve youd youll hes shes its were weve theyre theyve theyd theyll
		dont doesnt didnt cant couldnt wont wouldnt shouldnt isnt arent wasnt werent hasnt havent hadnt
		thats whats lets also may might must shall`) {
		m[w] = true
	}
	return m
}()
