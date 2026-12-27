import assert from "node:assert/strict";
import { test } from "node:test";
import { askMessage, emptyText, loadingText, opening, parseAround, parsePassages, percent } from "./model.ts";

const passage = { chunkID: "c1", text: "Call me Ishmael.", place: "Loomings at 0:04", position: 0.01, similarity: 0.7 };
const reply = (over: object = {}) => ({
  query: "names",
  by: "meaning",
  count: 1,
  books: [{ title: "Moby-Dick", author: "Herman Melville", passages: [{ ...passage, ...over }] }],
});

test("reads what show_passages returns", () => {
  const p = parsePassages(reply())!;
  assert.equal(p.books[0]!.title, "Moby-Dick");
  assert.deepEqual(p.books[0]!.passages[0], {
    chunkID: "c1",
    text: "Call me Ishmael.",
    preview: "Call me Ishmael.",
    place: "Loomings at 0:04",
    position: 0.01,
  });
});

test("a closed row shows the excerpt around the matched words when there is one", () => {
  assert.equal(parsePassages(reply({ preview: "…me Ishmael." }))!.books[0]!.passages[0]!.preview, "…me Ishmael.");
});

test("an unknown or impossible position gives no mark", () => {
  for (const position of [undefined, null, -0.1, 1.2, "0.5", Number.NaN]) {
    assert.equal("position" in parsePassages(reply({ position }))!.books[0]!.passages[0]!, false, String(position));
  }
});

test("rows that can't be shown are left out, and so is a book without any", () => {
  const p = parsePassages({ books: [null, { title: "A" }, { title: "B", passages: [{ place: "no text" }, 7] }, reply().books[0]] })!;
  assert.deepEqual(p.books.map((b) => b.title), ["Moby-Dick"]);
});

test("anything that isn't a passages result is refused", () => {
  for (const data of [undefined, null, "text", [], {}, { books: "none" }]) assert.equal(parsePassages(data), undefined);
});

test("the text around a passage is split at the passage", () => {
  const results = [
    { id: "c0", content: "Before." },
    { id: "c1", content: "Call me Ishmael." },
    { id: "c2", content: "After." },
  ];
  assert.deepEqual(parseAround({ results }, "c1"), { before: "… Before.", after: "After. …" });
  assert.deepEqual(parseAround({ results: results.slice(1) }, "c1"), { before: "", after: "After. …" });
  assert.equal(parseAround({ results }, "c9"), undefined);
  assert.equal(parseAround({ results: null }, "c1"), undefined);
});

test("long neighbours are cut to what is next to the passage", () => {
  const long = (word: string) => Array.from({ length: 200 }, (_, i) => `${word}${i}`).join(" ");
  const a = parseAround({ results: [{ id: "c0", content: long("b") }, { id: "c1", content: "x" }, { id: "c2", content: long("a") }] }, "c1")!;
  assert.match(a.before, /^… b\d+ .* b199$/);
  assert.match(a.after, /^a0 .* a\d+…$/);
  assert.ok(a.before.length <= 203 && a.after.length <= 203);
});

test("a long passage opens cut, one just over the limit doesn't", () => {
  assert.ok(opening("word ".repeat(400)).length <= 341);
  const near = "word ".repeat(90);
  assert.equal(opening(near), near);
});

test("the loading line says what is being looked for, and where", () => {
  assert.equal(loadingText({}), "Looking for passages…");
  assert.equal(loadingText({ query: "the sea" }), "Looking for “the sea” in your books…");
  assert.equal(loadingText({ query: "the sea", book: "Dracula" }), "Looking for “the sea” in Dracula…");
});

test("the empty state suggests the other kind of search", () => {
  const empty = { query: "the sea", book: "", books: [] };
  assert.match(emptyText({ ...empty, by: "words" }).hint, /by meaning/);
  assert.match(emptyText({ ...empty, by: "meaning" }).hint, /exact words/);
  assert.match(emptyText({ ...empty, by: "words", book: "Dracula" }).headline, /in Dracula/);
});

test("the chat message names the source and quotes the start, without an id", () => {
  const [book] = parsePassages(reply({ text: "word ".repeat(200) }))!.books;
  const text = askMessage(book!, book!.passages[0]!);
  assert.match(text, /Moby-Dick by Herman Melville \(Loomings at 0:04\)/);
  assert.doesNotMatch(text, /c1|chunk/i);
  assert.ok(text.length < 450, `message is ${text.length} characters`);
});

test("percent", () => {
  assert.equal(percent(0.254), "25%");
});
