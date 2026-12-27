import assert from "node:assert/strict";
import { test } from "node:test";
import { explain } from "./problem.ts";

const failed = "That search didn’t work.";

// The reasons are the server's texts, word for word: TestErrorsTheAppsRead.
test("a book that isn't there is said plainly, without a pointless retry", () => {
  assert.deepEqual(
    explain('No book matched "Moby \\"Dick\\"". Use list_books to see the available titles, or omit `book` to search the whole library.', failed),
    { text: "No book in the library matches “Moby \"Dick\"”.", retry: false },
  );
});

test("a name that fits several books lists them without ids and directories", () => {
  const reason = '"dune" matched 2 books — please be more specific:\n  • Frank Herbert — Dune [B000000001]  (/b/Dune)\n  • Dune Messiah  (/b/Dune Messiah (2))';
  assert.deepEqual(explain(reason, failed), {
    text: "“dune” fits more than one book, so ask for one of them: Frank Herbert — Dune; Dune Messiah.",
    retry: false,
  });
  const many = `"a" matched 9 books — please be more specific:\n${Array.from({ length: 9 }, (_, i) => `  • Book ${i}  (/b/${i})\n`).join("")}`;
  assert.match(explain(many, failed).text, /Book 4; and 4 more\.$/);
});

test("trying again is offered where it can help", () => {
  const slow = "The search took too long and was stopped. Try again, or name one book to search only that.";
  assert.deepEqual(explain(slow, failed), { text: slow, retry: true });
  const loading = "Loading the library took too long and was stopped. Try again.";
  assert.deepEqual(explain(loading, failed), { text: loading, retry: true });
  assert.deepEqual(explain("MCP error -32001: Request timed out", failed), { text: "This took too long and was stopped.", retry: true });
  assert.deepEqual(explain("Search failed: pq: connection refused", failed), { text: failed, retry: true });
  assert.deepEqual(explain("", failed), { text: failed, retry: true });
});

test("nothing a person reads names a tool, an argument or an error code", () => {
  for (const reason of [
    "Unknown tool: show_passages",
    "Missing or invalid query parameter: missing required parameter: query",
    'Unknown `by` value "x": use "meaning" or "words".',
    "invalid arguments: json: cannot unmarshal",
    "Say where to open the transcript: `find` (exact words), `chunkID` (a search hit) or `book`.",
    "Give either `after` or `before`, not both.",
    "That passage isn't there any more: the book's text was rebuilt. Search for it again.",
  ]) {
    const p = explain(reason, failed);
    assert.equal(p.retry, false, reason);
    assert.doesNotMatch(p.text, /_|`|parameter|tool|json/i);
  }
});
