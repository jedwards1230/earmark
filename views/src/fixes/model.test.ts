import assert from "node:assert/strict";
import { test } from "node:test";
import type { Outcome } from "../shared/result.ts";
import {
  decide,
  decision,
  doneText,
  emptyText,
  failureText,
  isDenied,
  lead,
  nextPage,
  parseFix,
  parseFixes,
  tail,
  undo,
  type Call,
  type Fix,
} from "./model.ts";

/** A row as the server sends it. */
const row = (over: Record<string, unknown> = {}) => ({
  id: "f1",
  state: "proposed",
  originalText: "peak wad",
  suggestedCorrection: "Pequod",
  bookTitle: "Moby-Dick",
  place: "0:34 into The Lee Shore",
  anchor: { status: "ok" },
  context: { before: "On that night, the ", span: "peak wad", after: " thrust her bows." },
  ...over,
});
const fix = (over: Record<string, unknown> = {}): Fix => parseFix(row(over))!;

/**
 * A server with one correction. The nth decide call fails with fails[n];
 * landed ones change the state all the same. calls lists what was asked.
 */
function server(state: string, opts: { fails?: Record<number, string>; landed?: number; deaf?: boolean } = {}) {
  const to: Record<string, string> = { accept: "accepted", reject: "rejected", revert: "reverted", reconsider: "proposed" };
  const calls: string[] = [];
  let n = 0;
  const call: Call = async (name, args): Promise<Outcome> => {
    if (name === "list_transcript_corrections") {
      calls.push("list");
      if (opts.deaf) return { ok: false, reason: "no answer" };
      return { ok: true, data: { corrections: [row({ state })] }, text: "" };
    }
    n++;
    calls.push(`${args.action} from ${args.expected_state}`);
    const reason = opts.fails?.[n];
    if (!reason || opts.landed === n) state = to[String(args.action)]!;
    if (reason) return { ok: false, reason };
    return { ok: true, data: { to: state, correction: row({ state }) }, text: "" };
  };
  return { call, calls };
}

test("a correction is read with its place and the text around it", () => {
  const f = fix();
  assert.deepEqual([f.where, f.unplaced], ["Moby-Dick, 0:34 into The Lee Shore", ""]);
  assert.equal(f.before + f.heard + f.after, "On that night, the peak wad thrust her bows.");
  assert.equal(fix({ place: "At 1:14" }).where, "Moby-Dick, at 1:14");
  assert.equal(parseFix({ id: "x" }), undefined);
  assert.equal(parseFixes({ count: 1 }), undefined);
});

test("a correction that can't be placed says why and keeps the passage", () => {
  const f = fix({ anchor: { status: "anchor_ambiguous" }, context: { chunkExcerpt: "The peak wad and the peak wad." } });
  assert.match(f.unplaced, /“Pequod” for “peak wad”.*more than once/);
  assert.equal(f.before, "The peak wad and the peak wad.");
  for (const status of ["anchor_not_found", "chunk_changed", "no_chunk", "something_new", undefined]) {
    assert.match(fix({ anchor: { status } }).unplaced, /can’t be placed/, String(status));
  }
  assert.match(fix({ suggestedCorrection: undefined }).unplaced, /no replacement was suggested/);
});

test("the text around a word starts at a sentence and marks its cuts", () => {
  const long = "Nothing to see here at all. ".repeat(8) + "Then we were entering on the old and narrow road to the ";
  assert.match(lead(long), /^Nothing|^Then/);
  assert.equal(lead("my soul; whenever my "), "… my soul; whenever my ");
  assert.equal(lead("“My dear, "), "“My dear, ");
  assert.equal(lead("word ".repeat(60)).startsWith("… word "), true);
  assert.equal(tail(" is let at last?”"), " is let at last?”");
  assert.equal(tail(" other"), " other …");
  assert.ok(tail(" word".repeat(60)).length < 180);
  assert.equal(tail(""), "");
});

test("a decision carries the state that was shown", async () => {
  assert.deepEqual(decision(fix(), "accept"), { id: "f1", action: "accept", expected_state: "proposed", decided_by: "corrections app" });
  const s = server("proposed");
  const done = await decide(s.call, fix(), "accept");
  assert.deepEqual([done.ok, done.fix.state, s.calls], [true, "accepted", ["accept from proposed"]]);
});

test("undoing an accept refuses it and then reopens it", async () => {
  for (const [state, calls] of [
    ["accepted", ["reject from accepted", "reconsider from rejected"]],
    ["applied", ["revert from applied", "reconsider from reverted"]],
    ["rejected", ["reconsider from rejected"]],
  ] as const) {
    const s = server(state);
    const done = await undo(s.call, fix({ state }));
    assert.deepEqual([done.ok, done.fix.state, s.calls], [true, "proposed", calls], state);
  }
});

test("when the second call of an undo fails, the state shown is the one it stopped at", async () => {
  const s = server("accepted", { fails: { 2: "the database went away" } });
  const was = fix({ state: "accepted" });
  const half = await undo(s.call, was);
  assert.deepEqual([half.ok, half.known, half.fix.state], [false, true, "rejected"]);
  assert.match(failureText(was, half), /^Only half undone\. “Pequod” is no longer accepted.*kept as heard\. Undo it again/);
  // Undoing again goes on from there.
  const rest = await undo(s.call, half.fix);
  assert.deepEqual([rest.ok, rest.fix.state], [true, "proposed"]);
  assert.deepEqual(s.calls, ["reject from accepted", "reconsider from rejected", "list", "reconsider from rejected"]);
});

test("when the first call of an undo fails, nothing else is tried", async () => {
  const s = server("accepted", { fails: { 1: "no" } });
  const was = fix({ state: "accepted" });
  const done = await undo(s.call, was);
  assert.deepEqual(s.calls, ["reject from accepted", "list"]);
  assert.match(failureText(was, done), /Nothing was changed/);
});

test("a call that failed after the write landed counts as done", async () => {
  const s = server("proposed", { fails: { 1: "Request timed out" }, landed: 1 });
  const done = await decide(s.call, fix(), "accept");
  assert.deepEqual([done.ok, done.fix.state], [true, "accepted"]);
});

test("a state that can't be read back is not made up", async () => {
  const s = server("proposed", { fails: { 1: "Request timed out" }, deaf: true });
  const done = await decide(s.call, fix(), "accept");
  assert.deepEqual([done.ok, done.known], [false, false]);
  assert.match(failureText(fix(), done), /didn’t say where “peak wad” stands/);
  assert.doesNotMatch(failureText(fix(), done), /Nothing was changed/);
});

test("someone else's decision is shown as it is", async () => {
  const s = server("rejected", { fails: { 1: 'Correction f1 is in state "rejected", not the expected "proposed"' } });
  const done = await decide(s.call, fix(), "accept");
  assert.deepEqual([done.ok, done.denied, done.fix.state], [false, false, "rejected"]);
  assert.match(failureText(fix(), done), /changed in the meantime: kept as heard/);
});

test("a refusal is told apart from a failure", async () => {
  for (const reason of [
    "MCP error -32602: Unknown tool: decide_transcript_correction",
    "Tool decide_transcript_correction not found",
    "permission denied",
    "403 Forbidden",
    "The user declined this action",
    "You are not allowed to call this tool",
  ]) {
    assert.equal(isDenied(reason), true, reason);
  }
  for (const reason of ["", "Request timed out", "No correction with id f1", 'Unknown action "x"', "Cannot accept correction f1 from state \"stale\". Legal actions here: none"]) {
    assert.equal(isDenied(reason), false, reason);
  }
  const s = server("proposed", { fails: { 1: "Unknown tool" } });
  const done = await decide(s.call, fix(), "accept");
  assert.equal(done.denied, true);
  assert.equal(failureText(fix(), done), "Nothing was changed.");
});

test("the next page starts after the rows still in the list", () => {
  const list = parseFixes({ corrections: [], states: ["proposed"], path: "/b", minConfidence: 0.5, offset: 20, nextOffset: 40 })!;
  const known = [fix(), fix({ id: "f2", state: "accepted" }), fix({ id: "f3" })];
  assert.deepEqual(nextPage(list, known), { state: "proposed", path: "/b", min_confidence: 0.5, offset: 22 });
  const all = parseFixes({ corrections: [], offset: 0 })!;
  assert.deepEqual(nextPage(all, known), { state: "all", offset: 3 });
});

test("the end says what was decided, and only claims all when it is all", () => {
  const decided = [fix({ state: "accepted" }), fix({ state: "applied" }), fix({ state: "rejected" })];
  assert.equal(doneText(decided, false), "All settled. 2 accepted, 1 kept as heard.");
  assert.equal(doneText([], true), "That’s all that is loaded.");
  assert.equal(emptyText(parseFixes({ corrections: [], states: ["proposed"] })!).headline, "No corrections are waiting for you.");
  assert.notEqual(emptyText(parseFixes({ corrections: [], states: ["proposed"], path: "/b" })!).hint, "");
});
