/** Reading show_library's result, grouping and wording the library. No DOM here. */
import { isRecord, shorten, str } from "../shared/result.ts";

export interface Book {
  /** Identifies the book. */
  dir: string;
  title: string;
  author: string;
  /** What to pass as another tool's `book` argument. */
  ref: string;
  series: { name: string; sequence: string }[];
  /** Length of the audio files transcribed so far, undefined while unknown. */
  seconds?: number;
  files: number;
  done: number;
  failed: number;
}

/** One page of the library. */
export interface Library {
  /** The filters the list was asked with, "" for none. */
  author: string;
  series: string;
  total: number;
  books: Book[];
}

export function parseLibrary(data: unknown): Library | undefined {
  if (!isRecord(data) || !Array.isArray(data.books)) return undefined;
  const books = data.books.filter(isRecord).flatMap((b): Book[] => {
    const title = str(b.title);
    if (!title) return [];
    return [
      {
        dir: str(b.dir) ?? title,
        title,
        author: str(b.author) ?? "",
        ref: str(b.ref) ?? title,
        series: (Array.isArray(b.series) ? b.series : [])
          .filter(isRecord)
          .flatMap((s) => (str(s.name) ? [{ name: str(s.name)!, sequence: str(s.sequence) ?? "" }] : [])),
        ...(typeof b.seconds === "number" && b.seconds > 0 ? { seconds: b.seconds } : {}),
        files: count(b.files),
        done: count(b.done),
        failed: count(b.failed),
      },
    ];
  });
  return { author: str(data.author) ?? "", series: str(data.series) ?? "", total: Math.max(count(data.total), books.length), books };
}

const count = (v: unknown) => (typeof v === "number" && v > 0 ? v : 0);

/** A book in one of its series, or in the group of books without one. */
export interface Entry {
  book: Book;
  sequence: string;
}

export interface Group {
  /** The series, "" for the books in none. */
  name: string;
  entries: Entry[];
}

/** The books that match filter, by series. A book is listed in each of its series. */
export function groupBooks(books: Book[], filter = ""): Group[] {
  const want = fold(filter);
  const groups = new Map<string, Entry[]>();
  const add = (name: string, entry: Entry) => groups.set(name, [...(groups.get(name) ?? []), entry]);
  for (const book of books) {
    const own = fold(`${book.title} ${book.author}`).includes(want);
    if (book.series.length === 0 && own) add("", { book, sequence: "" });
    for (const s of book.series) {
      if (own || fold(s.name).includes(want)) add(s.name, { book, sequence: s.sequence });
    }
  }
  return [...groups]
    .map(([name, entries]) => ({ name, entries: entries.sort(byPlace) }))
    .sort((a, b) => Number(a.name === "") - Number(b.name === "") || compare(a.name, b.name));
}

const compare = new Intl.Collator("en", { numeric: true, sensitivity: "base" }).compare;

/** Series order; a book without a position comes after those that have one. */
function byPlace(a: Entry, b: Entry): number {
  return (
    Number(a.sequence === "") - Number(b.sequence === "") ||
    (parseFloat(a.sequence) || 0) - (parseFloat(b.sequence) || 0) ||
    compare(a.sequence, b.sequence) ||
    compare(a.book.title, b.book.title)
  );
}

/** For comparing: accents, case, punctuation and apostrophes don't count. */
function fold(s: string): string {
  return s
    .normalize("NFD")
    .replace(/[\p{M}'’‘ʼ]/gu, "")
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
}

/** "4 h 42 m", "36 h 20 m so far" while files are missing, "" when unknown. */
export function lengthText(b: Book): string {
  if (b.seconds === undefined) return "";
  const minutes = Math.max(1, Math.round(b.seconds / 60));
  const h = Math.floor(minutes / 60);
  const m = minutes % 60;
  return (h > 0 ? `${h} h ${String(m).padStart(2, "0")} m` : `${m} m`) + (b.done < b.files ? " so far" : "");
}

/** "7 books, 54 h". The hours are a floor while some length isn't known. */
export function groupText(g: Group): string {
  const n = g.entries.length;
  const books = n === 1 ? "1 book" : `${n} books`;
  const seconds = g.entries.reduce((sum, e) => sum + (e.book.seconds ?? 0), 0);
  const partly = g.entries.some((e) => e.book.seconds === undefined || e.book.done < e.book.files);
  const hours = partly ? Math.floor(seconds / 3600) : Math.round(seconds / 3600);
  return hours === 0 ? books : `${books}, ${partly ? "over " : ""}${hours} h`;
}

/** What is missing from the book's transcript, "" when it is complete. */
export function progressText(b: Book): string {
  if (b.done >= b.files) return "";
  const failed = b.failed > 0 ? `, ${b.failed} failed` : "";
  if (b.done === 0) return b.failed > 0 && b.failed === b.files ? "Transcribing it failed." : `Not transcribed yet${failed}.`;
  return `${b.done} of ${b.files} audio files transcribed${failed}.`;
}

export function loadingText(args: Record<string, unknown>): string {
  const author = str(args.author);
  const series = str(args.series);
  if (series) return `Looking for books in “${shorten(series, 60)}”…`;
  if (author) return `Looking for books by “${shorten(author, 60)}”…`;
  return "Opening the library…";
}

/** Says which part of the library this is, "" for all of it. */
export function scopeText(l: Library): string {
  const parts = [l.author && `by “${shorten(l.author, 60)}”`, l.series && `in “${shorten(l.series, 60)}”`].filter(Boolean);
  return parts.length > 0 ? `Only books ${parts.join(" ")}.` : "";
}

/** The messages the two buttons put into the chat. */
export function searchMessage(b: Book): string {
  return `I want to search in ${named(b)}. Ask me what to look for.${reference(b)}`;
}

export function readMessage(b: Book): string {
  return `Show me the transcript of ${named(b)} from the start.${reference(b)}`;
}

const named = (b: Book) => (b.author ? `${b.title} by ${b.author}` : b.title);
const reference = (b: Book) => (b.ref === b.title ? "" : `\n\nBook: ${b.ref}`);
