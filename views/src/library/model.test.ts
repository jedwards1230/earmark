import assert from "node:assert/strict";
import { test } from "node:test";
import {
  groupBooks,
  groupText,
  lengthText,
  loadingText,
  parseLibrary,
  progressText,
  readMessage,
  scopeText,
  searchMessage,
  type Book,
} from "./model.ts";

const book = (title: string, over: Partial<Book> = {}): Book => ({
  dir: `/b/${title}`,
  title,
  author: "",
  ref: title,
  series: [],
  files: 1,
  done: 1,
  failed: 0,
  ...over,
});
const inSeries = (title: string, name: string, sequence = "") => book(title, { series: [{ name, sequence }] });
const shape = (books: Book[], filter?: string) =>
  groupBooks(books, filter).map((g) => [g.name, ...g.entries.map((e) => `${e.sequence}|${e.book.title}`)]);

test("reads what show_library returns", () => {
  const raw = { dir: "/b/emma", title: "Emma", author: "Jane Austen", ref: "[B01]", series: [{ name: "Novels", sequence: "4" }, { x: 1 }], seconds: 60, files: 3, done: 2 };
  const l = parseLibrary({ total: 40, books: [raw, { author: "no title" }, null] })!;
  assert.deepEqual(l, {
    author: "",
    series: "",
    total: 40,
    books: [{ ...raw, series: [{ name: "Novels", sequence: "4" }], failed: 0 }],
  });
  for (const data of [undefined, [], {}, { books: 3 }]) assert.equal(parseLibrary(data), undefined);
});

test("series come by name, books in series order, books without a series last", () => {
  const books = [
    book("Middlemarch"),
    inSeries("Ten", "Oz", "10"),
    inSeries("Two", "Oz", "2"),
    inSeries("Between", "Oz", "2.5"),
    inSeries("Loose", "Oz"),
    inSeries("Mars", "Barsoom", "1"),
    book("Emma"),
  ];
  assert.deepEqual(shape(books), [
    ["Barsoom", "1|Mars"],
    ["Oz", "2|Two", "2.5|Between", "10|Ten", "|Loose"],
    ["", "|Emma", "|Middlemarch"],
  ]);
});

test("a book in two series is in both", () => {
  const dune = book("Dune", { series: [{ name: "Dune", sequence: "1" }, { name: "Saga", sequence: "12" }] });
  assert.deepEqual(shape([dune]), [["Dune", "1|Dune"], ["Saga", "12|Dune"]]);
});

test("the filter matches title, author or series, whatever the accents and apostrophes", () => {
  const books = [
    inSeries("Twenty Years After", "D’Artagnan", "2"),
    book("Nana", { author: "Émile Zola" }),
    inSeries("Ozma of Oz", "Oz", "3"),
  ];
  assert.deepEqual(shape(books, "dartagnan"), [["D’Artagnan", "2|Twenty Years After"]]);
  assert.deepEqual(shape(books, " emile "), [["", "|Nana"]]);
  assert.deepEqual(shape(books, "ozma"), [["Oz", "3|Ozma of Oz"]]);
  assert.deepEqual(shape(books, "whale"), []);
});

test("lengths, and what is said while some are missing", () => {
  assert.equal(lengthText(book("a", { seconds: 16920 })), "4 h 42 m");
  assert.equal(lengthText(book("a", { seconds: 39960 })), "11 h 06 m");
  assert.equal(lengthText(book("a", { seconds: 1500 })), "25 m");
  assert.equal(lengthText(book("a", { seconds: 7200, files: 3, done: 1 })), "2 h 00 m so far");
  assert.equal(lengthText(book("a")), "");

  const group = (...books: Book[]) => groupText(groupBooks(books)[0]!);
  assert.equal(group(book("a", { seconds: 5400 }), book("b", { seconds: 5400 })), "2 books, 3 h");
  assert.equal(group(book("a", { seconds: 6600 }), book("b")), "2 books, over 1 h");
  assert.equal(group(book("a")), "1 book");
});

test("progress is only mentioned when something is missing", () => {
  assert.equal(progressText(book("a")), "");
  assert.equal(progressText(book("a", { files: 365, done: 219, failed: 1 })), "219 of 365 audio files transcribed, 1 failed.");
  assert.equal(progressText(book("a", { done: 0 })), "Not transcribed yet.");
  assert.equal(progressText(book("a", { done: 0, failed: 1 })), "Transcribing it failed.");
});

test("a narrowed library says so", () => {
  const l = { total: 1, books: [], author: "", series: "" };
  assert.equal(scopeText(l), "");
  assert.equal(scopeText({ ...l, author: "Austen", series: "Novels" }), "Only books by “Austen” in “Novels”.");
  assert.equal(loadingText({ series: "Oz" }), "Looking for books in “Oz”…");
  assert.equal(loadingText({}), "Opening the library…");
});

test("the messages name the book, with its exact reference when it has one", () => {
  const dracula = book("Dracula", { author: "Bram Stoker", ref: "[B05]" });
  assert.equal(searchMessage(dracula), "I want to search in Dracula by Bram Stoker. Ask me what to look for.\n\nBook: [B05]");
  assert.equal(readMessage(book("Emma")), "Show me the transcript of Emma from the start.");
});
