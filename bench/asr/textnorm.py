"""Text normalisation for the ASR bench (stdlib only).

Every token keeps two forms: ``raw`` (as written, case and punctuation kept, used
for the casing and punctuation scores) and ``norm`` (what WER compares). The
normalisation follows earmark's pilot report (CONTRACT §1.11) so numbers line up:
lowercase, dashes and slashes split words, integers/years/ordinals spelt out,
mr/mrs/dr/st folded, remaining punctuation dropped.
"""

from __future__ import annotations

import re
import unicodedata
from dataclasses import dataclass

_ONES = ["zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen"]
_TENS = ["_", "_", "twenty", "thirty", "forty", "fifty", "sixty", "seventy", "eighty", "ninety"]
_ORD = {
    "one": "first", "two": "second", "three": "third", "five": "fifth",
    "eight": "eighth", "nine": "ninth", "twelve": "twelfth",
}
_TITLES = {"mr": "mister", "mrs": "missus", "dr": "doctor", "st": "saint"}
# Gutenberg's archaic hyphenation; narrators and every ASR model write these joined.
_JOINED = {"to-day": "today", "to-night": "tonight", "to-morrow": "tomorrow",
           "to-morrow's": "tomorrow's", "to-day's": "today's"}
_ROMAN = {"i": 1, "v": 5, "x": 10, "l": 50, "c": 100}
_HEADING_WORDS = {"chapter", "letter", "book", "volume", "part"}
# Capitalised mid-sentence but not names a model can misspell.
_NOT_NAMES = {"mister", "missus", "doctor", "saint", "sir", "madam", "lord", "lady", "god",
              "chapter", "letter", "book", "volume", "part", "january", "february", "march",
              "april", "june", "july", "august", "september", "october", "november",
              "december", "monday", "tuesday", "wednesday", "thursday", "friday",
              "saturday", "sunday", "english", "england", "london", "paris"}


def int_words(n: int) -> list[str]:
    """Cardinal words for 0 <= n < 1_000_000."""
    if n < 20:
        return [_ONES[n]]
    if n < 100:
        t, o = divmod(n, 10)
        return [_TENS[t]] + ([_ONES[o]] if o else [])
    if n < 1000:
        h, r = divmod(n, 100)
        return [_ONES[h], "hundred"] + (int_words(r) if r else [])
    th, r = divmod(n, 1000)
    return int_words(th) + ["thousand"] + (int_words(r) if r else [])


def year_words(n: int) -> list[str]:
    """Years read in pairs: 1897 -> eighteen ninety seven, 1900 -> nineteen hundred."""
    hi, lo = divmod(n, 100)
    if lo == 0:
        return int_words(hi) + ["hundred"]
    if lo < 10:
        return int_words(hi) + ["oh"] + int_words(lo)
    return int_words(hi) + int_words(lo)


def ordinal_words(n: int) -> list[str]:
    words = int_words(n)
    last = words[-1]
    if last in _ORD:
        words[-1] = _ORD[last]
    elif last.endswith("y"):
        words[-1] = last[:-1] + "ieth"
    else:
        words[-1] = last + "th"
    return words


def roman_value(s: str) -> int | None:
    s = s.lower()
    if not s or any(c not in _ROMAN for c in s):
        return None
    total, prev = 0, 0
    for c in reversed(s):
        v = _ROMAN[c]
        total = total - v if v < prev else total + v
        prev = max(prev, v)
    return total if 0 < total < 400 else None


def number_words(tok: str) -> list[str] | None:
    """Spell out a numeric token, or None if it is not one."""
    t = tok.replace(",", "")
    m = re.fullmatch(r"(\d+)(st|nd|rd|th)", t)
    if m:
        return ordinal_words(int(m.group(1)))
    if re.fullmatch(r"\d+\.\d+", t):
        a, b = t.split(".")
        return int_words(int(a)) + ["point"] + [_ONES[int(d)] for d in b]
    if re.fullmatch(r"\d+", t):
        n = int(t)
        if 1100 <= n <= 1999 or 2010 <= n <= 2099:
            return year_words(n)
        if n < 1_000_000:
            return int_words(n)
    return None


@dataclass(frozen=True)
class Token:
    raw: str   # as written (case + attached punctuation); "" for a continuation
    norm: str  # comparison form


_QUOTES = str.maketrans({"‘": "'", "’": "'", "“": '"', "”": '"',
                         "—": " - ", "–": " - ", "‒": " - ", "―": " - "})
_STRIP = re.compile(r"[^\w']+")


def fold_accents(s: str) -> str:
    return "".join(c for c in unicodedata.normalize("NFKD", s) if not unicodedata.combining(c))


def name_key(norm: str) -> str:
    """A name's base form: possessive dropped (``harker's`` -> ``harker``)."""
    return norm.removesuffix("'s")


def clean_raw(text: str) -> str:
    text = unicodedata.normalize("NFKC", text).translate(_QUOTES)
    text = re.sub(r"\[(Illustration|Footnote|Transcriber)[^\]]*\]", " ", text, flags=re.IGNORECASE)
    return text.replace("_", "")  # Gutenberg italics


def tokenize(text: str) -> list[Token]:
    """Split text into tokens with raw and normalised forms.

    A raw word that normalises to several words (``1897`` becomes three) yields
    one Token per normalised word; the extra ones carry an empty raw so casing
    and punctuation are scored once per written word.
    """
    out: list[Token] = []
    prev_heading = False
    for raw in clean_raw(text).split():
        low = raw.lower().strip("\"'()[]{}*.,;:!?")
        parts = [_JOINED[low]] if low in _JOINED else [p for p in re.split(r"[-/]+", raw) if p]
        first = True
        for part in parts:
            bare = part.strip("\"'()[]{}*,;:!?").rstrip(".")
            if re.fullmatch(r"\d+\.\d+", bare):  # a decimal: keep its point
                core = bare
            else:
                core = _STRIP.sub(" ", fold_accents(part.lower())).strip()
            norms: list[str] = []
            for c in core.split():
                c = c.strip("'")
                if not c:
                    continue
                num = number_words(c)
                rv = roman_value(c) if prev_heading and c != "i" else None
                if num:
                    norms.extend(num)
                elif rv:
                    norms.extend(int_words(rv))
                else:
                    norms.append(_TITLES.get(c, c))
            for n in norms:
                out.append(Token(raw if first else "", n))
                first = False
        prev_heading = low in _HEADING_WORDS
    return out


def norm_words(text: str) -> list[str]:
    return [t.norm for t in tokenize(text)]


_SENT_END = re.compile(r"[.!?][\"')\]]*$")
_COMMA = re.compile(r"[,;:][\"')\]]*$")


def punct_class(raw: str) -> str:
    """'end' (. ! ?), 'comma' (, ; :) or '' for a raw token's trailing mark."""
    if _SENT_END.search(raw):
        return "end"
    if _COMMA.search(raw):
        return "comma"
    return ""


def is_capitalised(raw: str) -> bool:
    for c in raw:
        if c.isalpha():
            return c.isupper()
    return False


def strip_gutenberg(text: str) -> str:
    """Body between the *** START / *** END markers (whole text if absent)."""
    m = re.search(r"\*\*\* ?START OF (THE|THIS) PROJECT GUTENBERG[^\n]*\n", text, re.IGNORECASE)
    if m:
        text = text[m.end():]
    m = re.search(r"\*\*\* ?END OF (THE|THIS) PROJECT GUTENBERG", text, re.IGNORECASE)
    if m:
        text = text[: m.start()]
    return text


def extract_names(tokens: list[Token], min_count: int = 3) -> dict[str, int]:
    """Proper nouns of a reference text: words written capitalised mid-sentence at
    least ``min_count`` times and never written in lowercase. Returns norm -> count.
    """
    cap: dict[str, int] = {}
    lower: set[str] = set()
    prev = ""
    for t in tokens:
        if not t.raw:
            continue
        word = t.raw.lstrip("\"'([{")
        if not word or not word[0].isalpha():
            prev = t.raw
            continue
        sentence_start = (not prev) or bool(_SENT_END.search(prev)) or t.raw[0] in "\"'("
        if word[0].isupper():
            if not sentence_start and len(t.norm) >= 3:
                key = name_key(t.norm)
                cap[key] = cap.get(key, 0) + 1
        else:
            lower.add(name_key(t.norm))
        prev = t.raw
    return {w: n for w, n in cap.items()
            if n >= min_count and w not in lower and w not in _NOT_NAMES}


def name_forms(tokens: list[Token], names: dict[str, int]) -> list[str]:
    """Display spellings for ``names`` (most common written form, possessive and
    punctuation dropped), most frequent name first — the bias list for prompts."""
    seen: dict[str, dict[str, int]] = {}
    for t in tokens:
        key = name_key(t.norm)
        if t.raw and key in names:
            word = t.raw.strip("\"'()[]{}*.,;:!?")
            word = word.removesuffix("'s")
            forms = seen.setdefault(key, {})
            forms[word] = forms.get(word, 0) + 1
    order = sorted(names, key=lambda n: -names[n])
    return [max(seen[n], key=seen[n].get) for n in order if n in seen]
