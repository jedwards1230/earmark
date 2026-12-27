import assert from "node:assert/strict";
import { test } from "node:test";
import { failure, outcome, shorten } from "./result.ts";

const text = (t: string) => [{ type: "text" as const, text: t }];

test("a tool error keeps the server's reason", () => {
  assert.deepEqual(outcome({ content: text("No book matched."), isError: true }), { ok: false, reason: "No book matched." });
});

test("a result carries its structured content and its text", () => {
  assert.deepEqual(outcome({ content: text("hi"), structuredContent: { a: 1 } }), { ok: true, data: { a: 1 }, text: "hi" });
  assert.deepEqual(outcome({ content: [] }), { ok: true, data: undefined, text: "" });
});

test("a call that threw becomes a reason", () => {
  assert.deepEqual(failure(new Error("failed to send message")), { ok: false, reason: "failed to send message" });
  assert.deepEqual(failure("gone"), { ok: false, reason: "gone" });
});

test("long text is cut at a word", () => {
  assert.equal(shorten("short", 10), "short");
  assert.equal(shorten("one two three four", 12), "one two…");
  assert.equal(shorten("x".repeat(20), 10), "x".repeat(10) + "…");
});
