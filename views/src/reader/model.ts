/** Reading show_transcript's result and wording the reader. No DOM here. */
import { isRecord, shorten, str } from "../shared/result.ts";

/** One chunk of transcript, the unit the server pages by. */
export interface Chunk {
  id: string;
  text: string;
  /** Ready to show: "The Mast-Head at 5:51:40". */
  place: string;
  /** The chapter it starts in, "" when the book has no chapter names. */
  section: string;
}

/** One end of the text: whether it goes on, or a note saying why not. */
export interface Edge {
  more: boolean;
  note: string;
}

export interface Reader {
  title: string;
  author: string;
  /** The words to mark, "" for none. */
  find: string;
  /** The chunk the reader opens at, "" when it opens at a book's start. */
  openAt: string;
  chunks: Chunk[];
  before: Edge;
  after: Edge;
  /** Why there is nothing to read. */
  note: string;
}

export function parseReader(data: unknown): Reader | undefined {
  if (!isRecord(data) || !Array.isArray(data.chunks)) return undefined;
  const chunks = data.chunks.filter(isRecord).flatMap((c): Chunk[] => {
    const id = str(c.chunkID);
    const text = str(c.text)?.trim();
    return id && text ? [{ id, text, place: str(c.place) ?? "", section: str(c.section) ?? "" }] : [];
  });
  return {
    title: str(data.title) ?? "",
    author: str(data.author) ?? "",
    find: str(data.find) ?? "",
    openAt: str(data.openAt) ?? "",
    chunks,
    before: parseEdge(data.before),
    after: parseEdge(data.after),
    note: str(data.note) ?? "",
  };
}

function parseEdge(v: unknown): Edge {
  return isRecord(v) ? { more: v.more === true, note: str(v.note) ?? "" } : { more: false, note: "" };
}

/** A stretch of text, [start, end) in UTF-16 units. */
export type Range = [start: number, end: number];

/**
 * Where find occurs in text, compared as the server's word search does: case
 * and punctuation don't count, and neither do apostrophes. The Go original is
 * db.SearchFoldRunes.
 */
export function findRanges(text: string, find: string): Range[] {
  const needle = fold(find);
  if (needle.text === "") return [];
  const hay = fold(text);
  const ranges: Range[] = [];
  for (let i = hay.text.indexOf(needle.text); i >= 0; i = hay.text.indexOf(needle.text, i + needle.text.length)) {
    ranges.push([hay.starts[i]!, hay.ends[i + needle.text.length - 1]!]);
  }
  return ranges;
}

/** The folded text, and where each of its units came from. */
function fold(s: string): { text: string; starts: number[]; ends: number[] } {
  let text = "";
  const starts: number[] = [];
  const ends: number[] = [];
  let gap = -1;
  let at = 0;
  for (const char of s) {
    const end = at + char.length;
    if (/[\p{L}\p{Nd}]/u.test(char)) {
      if (gap >= 0 && text !== "") {
        text += " ";
        starts.push(gap);
        ends.push(at);
      }
      gap = -1;
      const lower = char.toLowerCase();
      text += lower;
      for (let i = 0; i < lower.length; i++) {
        starts.push(at);
        ends.push(end);
      }
    } else if (!/['’‘ʼ]/.test(char) && gap < 0) {
      gap = at;
    }
    at = end;
  }
  return { text, starts, ends };
}

/** Shortest paragraph worth breaking off. */
const PARAGRAPH = 420;

export interface Piece {
  text: string;
  mark: boolean;
}

/**
 * A chunk's text as paragraphs of plain and marked pieces. A transcript has no
 * paragraphs of its own, so long text is broken after a sentence, never inside
 * a mark.
 */
export function paragraphs(text: string, find: string): Piece[][] {
  const marks = findRanges(text, find);
  const breaks: number[] = [];
  let from = 0;
  for (const m of text.matchAll(/[.!?…]["”’)]*\s+/g)) {
    const at = m.index + m[0].length;
    const inside = marks.some(([a, b]) => a < at && at < b);
    if (at - from >= PARAGRAPH && text.length - at >= PARAGRAPH / 2 && !inside) {
      breaks.push(at);
      from = at;
    }
  }
  return [...breaks, text.length].map((end, i) => {
    const start = breaks[i - 1] ?? 0;
    const pieces: Piece[] = [];
    let at = start;
    for (const [a, b] of marks) {
      if (a < start || b > end) continue;
      if (a > at) pieces.push({ text: text.slice(at, a), mark: false });
      pieces.push({ text: text.slice(a, b), mark: true });
      at = b;
    }
    if (at < end) pieces.push({ text: text.slice(at, end).trimEnd(), mark: false });
    return pieces;
  });
}

export function loadingText(args: Record<string, unknown>): string {
  const find = str(args.find);
  const book = str(args.book);
  if (find) return `Looking for “${shorten(find, 80)}” in ${book ?? "your books"}…`;
  return book ? `Opening ${shorten(book, 80)}…` : "Opening the transcript…";
}

/**
 * The message "Ask about this part" puts into the chat, about what is on
 * screen. The person reads it too, so it quotes the text instead of naming ids.
 */
export function askMessage(r: Pick<Reader, "title" | "author">, visible: Chunk[]): string {
  const source = r.author ? `${r.title} by ${r.author}` : r.title;
  const first = visible[0]!;
  return [
    `Let's talk about this part of ${source || "the transcript"}${first.place ? ` (${first.place})` : ""}:`,
    `“${shorten(visible.map((c) => c.text).join(" "), 280)}”`,
  ].join("\n\n");
}
