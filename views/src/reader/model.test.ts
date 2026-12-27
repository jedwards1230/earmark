import assert from "node:assert/strict";
import { test } from "node:test";
import { askMessage, findRanges, loadingText, paragraphs, parseReader } from "./model.ts";

const marked = (text: string, find: string) => findRanges(text, find).map(([a, b]) => text.slice(a, b));

test("reads what show_transcript returns", () => {
  const r = parseReader({
    title: "Moby-Dick",
    openAt: "c1",
    chunks: [{ chunkID: "c1", text: " Call me Ishmael. ", place: "Loomings at 0:00", section: "Loomings" }],
    before: { more: false, note: "The book starts here." },
    after: { more: true },
  })!;
  assert.deepEqual(r.chunks, [{ id: "c1", text: "Call me Ishmael.", place: "Loomings at 0:00", section: "Loomings" }]);
  assert.deepEqual([r.before, r.after], [{ more: false, note: "The book starts here." }, { more: true, note: "" }]);
  assert.deepEqual([r.author, r.find, r.note], ["", "", ""]);
});

test("chunks that can't be shown are left out, and other shapes are refused", () => {
  assert.deepEqual(parseReader({ chunks: [null, { chunkID: "a" }, { text: "b" }, { chunkID: "c", text: " " }] })!.chunks, []);
  for (const data of [undefined, null, [], {}, { chunks: "x" }]) assert.equal(parseReader(data), undefined);
});

test("the match is found whatever its case, punctuation and apostrophes", () => {
  assert.deepEqual(marked("that at last he loses his identity; takes", "Loses his identity"), ["loses his identity"]);
  assert.deepEqual(marked("Moreover, “blood, as I was saying”.", "blood as i was saying"), ["blood, as I was saying"]);
  assert.deepEqual(marked("It was O’Brien.", "obrien"), ["O’Brien"]);
  assert.deepEqual(marked("the sea, the sea", "the sea"), ["the sea", "the sea"]);
  assert.deepEqual(marked("𝒳 marks 😀 the spot", "marks the"), ["marks 😀 the"]);
  assert.deepEqual(marked("anything", " ;"), []);
  assert.deepEqual(marked("anything", ""), []);
});

test("paragraphs keep every word, break after sentences and never inside a mark", () => {
  const text = "One sentence of several words here. ".repeat(40).trim();
  const all = paragraphs(text, "");
  assert.ok(all.length > 1);
  assert.equal(all.map((p) => p.map((x) => x.text).join("")).join(" "), text);
  assert.ok(all.every((p) => p.at(-1)!.text.endsWith(".")));

  const across = paragraphs(text, "words here. One sentence");
  assert.equal(across.flat().filter((x) => x.mark).length, 39);
  assert.equal(across.length, 1);
});

test("a short chunk is one paragraph with its match marked", () => {
  assert.deepEqual(paragraphs("Call me Ishmael.", "me"), [
    [
      { text: "Call ", mark: false },
      { text: "me", mark: true },
      { text: " Ishmael.", mark: false },
    ],
  ]);
});

test("the loading line says what is opening", () => {
  assert.equal(loadingText({ find: "lee shore", book: "Moby-Dick" }), "Looking for “lee shore” in Moby-Dick…");
  assert.equal(loadingText({ book: "Emma" }), "Opening Emma…");
  assert.equal(loadingText({}), "Opening the transcript…");
});

test("the question names the book, the place and the chunks on screen", () => {
  const chunk = (id: string) => ({ id, text: `Text ${id}.`, place: `At ${id}`, section: "" });
  assert.equal(
    askMessage({ title: "Emma", author: "Jane Austen" }, [chunk("1"), chunk("2")]),
    "Let's talk about this part of Emma by Jane Austen (At 1):\n\n“Text 1. Text 2.”\n\nChunk IDs: 1, 2",
  );
});
