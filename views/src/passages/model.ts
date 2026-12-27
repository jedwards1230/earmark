/** The data behind the passages app. No DOM, so the tests cover it. */
import { isRecord, shorten, str } from "../shared/result.ts";

/** One hit of show_passages (PassagesOutput in internal/mcp/passages.go). */
export interface Passage {
  chunkID: string;
  text: string;
  /** What the closed row shows: around the matched words, or the start. */
  preview: string;
  place: string;
  /** 0 to 1 through the book, undefined when its length isn't known. */
  position?: number;
}

export interface Book {
  title: string;
  author: string;
  passages: Passage[];
}

export interface Passages {
  query: string;
  by: "meaning" | "words";
  /** The one book that was searched, "" for the whole library. */
  book: string;
  books: Book[];
}

/** Reads the tool's structured content, leaving out rows it can't show. */
export function parsePassages(data: unknown): Passages | undefined {
  if (!isRecord(data) || !Array.isArray(data.books)) return undefined;
  const books = data.books.flatMap((b): Book[] => {
    if (!isRecord(b) || !Array.isArray(b.passages)) return [];
    const passages = b.passages.flatMap(parsePassage);
    return passages.length ? [{ title: str(b.title) ?? "Untitled book", author: str(b.author) ?? "", passages }] : [];
  });
  return {
    query: str(data.query) ?? "",
    by: data.by === "words" ? "words" : "meaning",
    book: str(data.book) ?? "",
    books,
  };
}

function parsePassage(p: unknown): Passage[] {
  if (!isRecord(p)) return [];
  const text = str(p.text);
  if (!text) return [];
  const at = p.position;
  return [
    {
      chunkID: str(p.chunkID) ?? "",
      text,
      preview: str(p.preview) ?? text,
      place: str(p.place) ?? "",
      ...(typeof at === "number" && at >= 0 && at <= 1 && { position: at }),
    },
  ];
}

/** The text next to a passage, marked where it is cut. */
export interface Around {
  before: string;
  after: string;
}

/**
 * Splits get_chunk_context's rows into the text before and after the passage,
 * undefined when the passage isn't among them.
 */
export function parseAround(data: unknown, chunkID: string): Around | undefined {
  if (!isRecord(data) || !Array.isArray(data.results)) return undefined;
  const rows = data.results.filter(isRecord);
  const at = rows.findIndex((r) => r.id === chunkID);
  if (at < 0) return undefined;
  const join = (part: Record<string, unknown>[]) => part.flatMap((r) => str(r.content) ?? []).join(" ");
  return { before: ending(join(rows.slice(0, at))), after: beginning(join(rows.slice(at + 1))) };
}

/** How much of a neighbouring passage is shown: enough to see what led here. */
const AROUND = 200;

function beginning(text: string): string {
  return text && (text.length > AROUND ? shorten(text, AROUND) : `${text} …`);
}

function ending(text: string): string {
  return text && `… ${text.length > AROUND ? text.slice(-AROUND).replace(/^\S*\s+/, "") : text}`;
}

/** The part of a passage shown at first; the whole of it when little is left out. */
export function opening(text: string): string {
  return text.length > 460 ? shorten(text, 340) : text;
}

/** Percent through the book. */
export function percent(position: number): string {
  return `${Math.round(position * 100)}%`;
}

export function countPassages(n: number): string {
  return n === 1 ? "1 passage" : `${n} passages`;
}

export function loadingText(args: Record<string, unknown>): string {
  const query = str(args.query);
  if (!query) return "Looking for passages…";
  return `Looking for “${shorten(query, 80)}” in ${str(args.book) ?? "your books"}…`;
}

export function emptyText(p: Passages): { headline: string; hint: string } {
  const where = p.book ? `in ${p.book}` : "in your books";
  return {
    headline: `No passages ${where} for “${shorten(p.query, 80)}”.`,
    hint:
      p.by === "words"
        ? "This looked for the exact words. Ask for a search by meaning to find passages about it."
        : "Try describing it another way, or ask for the exact words.",
  };
}

/**
 * The message "Ask about this" puts into the chat. The person reads it too, so
 * it has the quote to find the passage by, not its id.
 */
export function askMessage(book: Book, p: Passage): string {
  const source = book.author ? `${book.title} by ${book.author}` : book.title;
  return [
    `Let's talk about this passage from ${source}${p.place ? ` (${p.place})` : ""}:`,
    `“${shorten(p.text, 280)}”`,
  ].join("\n\n");
}
