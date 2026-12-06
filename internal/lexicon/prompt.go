package lexicon

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/jedwards1230/earmark/internal/recipe"
)

// PromptVersion names the prompt below. Any edit to systemPrompt, the user
// layout strings or the reply schema must bump it (and StepVersion when the
// step's own logic changes): the prompt hash is a recipe input, so an
// unversioned edit still mints a new recipe, but the version says why.
const PromptVersion = "lexicon@v1"

// StepVersion is the lexicon recipe's step_version (CONTRACT §1.9): bump it
// when the decoding / normalisation in this package changes what is stored.
// 2: entries are sanitised one by one (CleanEntry, 48 runes) and a failing
// one is dropped, where 1 refused the whole reply over a 100-rune entry.
const StepVersion = 2

// systemPrompt is lexicon@v1's instructions. The per-book material and the
// term cap go in the user message.
const systemPrompt = `You build a pronunciation lexicon for one audiobook. A speech recogniser will transcribe the narrator reading THIS book, and it misspells names it has never seen. Your list tells it how those names are written.

List the proper nouns and the invented or unusual words a listener will hear in this book: characters, places, peoples, factions and organisations, ships, creatures, artefacts, titles, languages, made-up words.

Rules:
- Only terms that occur in this book. For a book in a series, the terms this volume uses.
- Nothing generic: no ordinary dictionary words, no everyday first names unless they belong to characters, no author or narrator names unless the text itself speaks them.
- term: the canonical spelling exactly as printed in the book, with its capitals, hyphens and accents.
- kind: character, place, organization, thing (objects, ships, creatures, artefacts), term (invented words, titles, languages, magic) or other.
- aliases: other written forms the book uses for the same thing (short names, titles, epithets); [] if none.
- sounds_like: one to three renderings in plain English words of how the term sounds read aloud, the way a listener who never saw it written might type it; [] if it sounds as written.
- confidence: from 0 to 1, how sure you are that the term appears in this book with this spelling.
- source: "web" if a web search result told you the term, else "knowledge".
- Most important first: the terms a listener hears most often.
- If you do not know the book, list only the terms you can take from the material given.

Reply with JSON only, matching the schema.`

// User message layout. Each line is rendered only when its field is set.
const (
	userTitle       = "Book: %s\n"
	userAuthors     = "Author: %s\n"
	userNarrators   = "Narrator: %s\n"
	userSeries      = "Series: %s\n"
	userSeriesPos   = "Series: %s, book %s\n"
	userASIN        = "ASIN: %s\n"
	userDescription = "\nPublisher's description:\n%s\n"
	userChapters    = "\nChapter titles:\n"
	userHints       = "\nNotes from the person asking:\n"
	userListItem    = "- %s\n"
	userCap         = "\nList up to %d terms.\n"
	userWebSearch   = "Search the web for this book's characters, places and glossary, and use what you find.\n"
)

// userLayout is every user-layout string, in render order, for the hash.
var userLayout = []string{userTitle, userAuthors, userNarrators, userSeries, userSeriesPos, userASIN,
	userDescription, userChapters, userHints, userListItem, userCap, userWebSearch}

// PromptSHA256 hashes lexicon@v1's static parts: the system prompt, the user
// layout and the reply schema.
var PromptSHA256 = sync.OnceValue(func() string {
	parts := append([]string{systemPrompt}, userLayout...)
	return recipe.PromptSHA256(append(parts, schemaJSON())...)
})

// BuildPrompt renders lexicon@v1 for a normalized request: the system
// prompt and the user message.
func BuildPrompt(req Request, maxTerms int, webSearch bool) (system, user string) {
	var b strings.Builder
	fmt.Fprintf(&b, userTitle, req.Title)
	if len(req.Authors) > 0 {
		fmt.Fprintf(&b, userAuthors, strings.Join(req.Authors, ", "))
	}
	if len(req.Narrators) > 0 {
		fmt.Fprintf(&b, userNarrators, strings.Join(req.Narrators, ", "))
	}
	switch {
	case req.Series != "" && req.SeriesPosition != "":
		fmt.Fprintf(&b, userSeriesPos, req.Series, req.SeriesPosition)
	case req.Series != "":
		fmt.Fprintf(&b, userSeries, req.Series)
	}
	if req.ASIN != "" {
		fmt.Fprintf(&b, userASIN, req.ASIN)
	}
	if req.Description != "" {
		fmt.Fprintf(&b, userDescription, req.Description)
	}
	if len(req.Chapters) > 0 {
		b.WriteString(userChapters)
		for _, c := range req.Chapters {
			fmt.Fprintf(&b, userListItem, c)
		}
	}
	if len(req.Hints) > 0 {
		b.WriteString(userHints)
		for _, h := range req.Hints {
			fmt.Fprintf(&b, userListItem, h)
		}
	}
	fmt.Fprintf(&b, userCap, maxTerms)
	if webSearch {
		b.WriteString(userWebSearch)
	}
	return systemPrompt, b.String()
}

// SchemaName is the reply schema's name in response_format.
const SchemaName = "book_lexicon"

// ResponseSchema is the reply's JSON schema (response_format json_schema,
// strict): every property required, no others. Bounds that strict mode does
// not carry everywhere (lengths, counts) are enforced by DecodeTerms.
func ResponseSchema() map[string]any {
	str := map[string]any{"type": "string"}
	strs := map[string]any{"type": "array", "items": str}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"terms": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"term":        map[string]any{"type": "string", "description": "Canonical spelling as printed in the book."},
						"kind":        map[string]any{"type": "string", "enum": Kinds},
						"aliases":     strs,
						"sounds_like": strs,
						"confidence":  map[string]any{"type": "number", "minimum": 0, "maximum": 1},
						"source":      map[string]any{"type": "string", "enum": Sources},
					},
					"required":             []string{"term", "kind", "aliases", "sounds_like", "confidence", "source"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"terms"},
		"additionalProperties": false,
	}
}

// schemaJSON is the schema's canonical JSON, hashed into the prompt sha.
func schemaJSON() string {
	b, err := recipe.MarshalCanonical(ResponseSchema())
	if err != nil {
		panic(fmt.Sprintf("lexicon schema does not marshal: %v", err)) // a static literal
	}
	return string(b)
}

// Reply bounds DecodeTerms enforces structurally (an entry's length is
// CleanEntry's).
const (
	maxAliases    = 10
	maxSoundsLike = 5
)

// DecodeTerms parses a reply into at most maxTerms terms and counts what the
// sanitiser dropped. The reply's structure fails closed (ErrInvalidReply):
// content that is not exactly the schema's object (unknown fields, trailing
// data, a wrong type), a term with an unknown kind or source, a confidence
// outside [0, 1], or over 10 aliases or 5 sounds_like entries. Its text is
// cleaned per entry instead (CleanEntry): a term that fails is dropped with
// its aliases and sounds_like, an alias or sounds_like entry that fails is
// dropped alone, and each drop is counted. A reply left with no terms is
// ErrEmptyLexicon. A repeated term (case-insensitive) keeps its first entry;
// aliases and sounds_like drop blanks, repeats and the term itself; the list
// is cut to maxTerms in the model's order, and drops past the cut are not
// counted.
func DecodeTerms(content string, maxTerms int) ([]Term, Dropped, error) {
	dec := json.NewDecoder(strings.NewReader(content))
	dec.DisallowUnknownFields()
	var reply struct {
		Terms *[]struct {
			Term       *string   `json:"term"`
			Kind       *string   `json:"kind"`
			Aliases    *[]string `json:"aliases"`
			SoundsLike *[]string `json:"sounds_like"`
			Confidence *float64  `json:"confidence"`
			Source     *string   `json:"source"`
		} `json:"terms"`
	}
	if err := dec.Decode(&reply); err != nil {
		return nil, Dropped{}, fmt.Errorf("%w: %w", ErrInvalidReply, err)
	}
	// Anything but JSON whitespace after the object is refused. dec.More()
	// would miss a stray "}" or "]": it reports false before a closing
	// delimiter.
	if strings.TrimLeft(content[dec.InputOffset():], " \t\r\n") != "" {
		return nil, Dropped{}, fmt.Errorf("%w: trailing content after the JSON object", ErrInvalidReply)
	}
	if reply.Terms == nil {
		return nil, Dropped{}, fmt.Errorf("%w: no terms array", ErrInvalidReply)
	}
	var out []Term
	var dropped Dropped
	seen := map[string]bool{}
	for i, t := range *reply.Terms {
		if t.Term == nil || t.Kind == nil || t.Aliases == nil || t.SoundsLike == nil || t.Confidence == nil || t.Source == nil {
			return nil, Dropped{}, fmt.Errorf("%w: term %d lacks a required field", ErrInvalidReply, i)
		}
		switch {
		case !slices.Contains(Kinds, *t.Kind):
			return nil, Dropped{}, fmt.Errorf("%w: term %d has kind %q", ErrInvalidReply, i, *t.Kind)
		case !slices.Contains(Sources, *t.Source):
			return nil, Dropped{}, fmt.Errorf("%w: term %d has source %q", ErrInvalidReply, i, *t.Source)
		case !(*t.Confidence >= 0 && *t.Confidence <= 1): // NaN fails too
			return nil, Dropped{}, fmt.Errorf("%w: term %d has confidence %v", ErrInvalidReply, i, *t.Confidence)
		case len(*t.Aliases) > maxAliases || len(*t.SoundsLike) > maxSoundsLike:
			return nil, Dropped{}, fmt.Errorf("%w: term %d has over %d aliases or %d sounds_like", ErrInvalidReply, i, maxAliases, maxSoundsLike)
		}
		if len(out) == maxTerms {
			continue // past the cut: still validated above, never kept or counted
		}
		term, ok := CleanEntry(*t.Term)
		if !ok {
			dropped.Terms++
			continue
		}
		key := strings.ToLower(term)
		if seen[key] {
			continue
		}
		seen[key] = true
		aliases, da := variants(*t.Aliases, term)
		sounds, ds := variants(*t.SoundsLike, term)
		dropped.Variants += da + ds
		out = append(out, Term{Term: term, Kind: *t.Kind, Aliases: aliases, SoundsLike: sounds,
			Confidence: *t.Confidence, Source: *t.Source})
	}
	if len(out) == 0 {
		return nil, dropped, ErrEmptyLexicon
	}
	return out, dropped, nil
}

// variants cleans an aliases / sounds_like list: each entry through
// CleanEntry (a failure is dropped and counted), blanks, repeats and the term
// itself dropped uncounted (case-insensitive). Never nil.
func variants(in []string, term string) ([]string, int) {
	out := []string{}
	dropped := 0
	seen := map[string]bool{strings.ToLower(term): true}
	for _, v := range in {
		if strings.TrimSpace(v) == "" {
			continue
		}
		v, ok := CleanEntry(v)
		if !ok {
			dropped++
			continue
		}
		k := strings.ToLower(v)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, v)
	}
	return out, dropped
}
