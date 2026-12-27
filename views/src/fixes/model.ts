/**
 * The data behind the fixes app, and what a decision comes to. No DOM, so the
 * tests cover it.
 *
 * The server's list is the truth. The app never assumes a write went through:
 * it takes the state the server answers with, and after a failure it reads the
 * correction again.
 */
import { isRecord, shorten, str, type Outcome } from "../shared/result.ts";

export const LIST = "list_transcript_corrections";
export const DECIDE = "decide_transcript_correction";

/** One correction (CorrectionEntry in internal/mcp/corrections.go). */
export interface Fix {
  id: string;
  state: string;
  heard: string;
  /** "" when no replacement was suggested. */
  right: string;
  where: string;
  /** Why the server can't put it into the text, "" when it can. */
  unplaced: string;
  before: string;
  after: string;
}

export interface Fixes {
  fixes: Fix[];
  /** What was listed, to ask for more of the same. states is empty for all. */
  states: string[];
  path: string;
  minConfidence: number;
  offset: number;
  more: boolean;
}

export function parseFixes(data: unknown): Fixes | undefined {
  if (!isRecord(data) || !Array.isArray(data.corrections)) return undefined;
  return {
    fixes: data.corrections.flatMap((c) => parseFix(c) ?? []),
    states: Array.isArray(data.states) ? data.states.filter((s) => typeof s === "string") : [],
    path: str(data.path) ?? "",
    minConfidence: typeof data.minConfidence === "number" ? data.minConfidence : 0,
    offset: typeof data.offset === "number" ? data.offset : 0,
    more: typeof data.nextOffset === "number",
  };
}

export function parseFix(c: unknown): Fix | undefined {
  if (!isRecord(c)) return undefined;
  const id = str(c.id);
  const state = str(c.state);
  const heard = str(c.originalText);
  if (!id || !state || !heard) return undefined;
  const right = str(c.suggestedCorrection) ?? "";
  const context = isRecord(c.context) ? c.context : {};
  const status = isRecord(c.anchor) ? str(c.anchor.status) : undefined;
  const placed = status === "ok" && right !== "";
  const place = (str(c.place) ?? "").replace(/^At /, "at ");
  return {
    id,
    state,
    heard,
    right,
    where: [str(c.bookTitle), place].filter(Boolean).join(", "),
    unplaced: placed ? "" : whyUnplaced(status, heard, right),
    ...(placed
      ? { before: lead(str(context.before) ?? ""), after: tail(str(context.after) ?? "") }
      : { before: excerpt(str(context.chunkExcerpt) ?? "", heard), after: "" }),
  };
}

function whyUnplaced(status: string | undefined, heard: string, right: string): string {
  if (!right) return `“${heard}” was marked as misheard, but no replacement was suggested.`;
  const fix = `The suggestion was “${right}” for “${heard}”. It can’t be placed: `;
  switch (status) {
    case "anchor_ambiguous":
      return `${fix}“${heard}” is in this passage more than once and the server can’t tell which one is meant.`;
    case "anchor_not_found":
      return `${fix}“${heard}” isn’t in this passage.`;
    case "chunk_changed":
      return `${fix}the passage has changed since it was suggested.`;
    case "no_chunk":
      return `${fix}the passage it was about is gone.`;
    default:
      return `${fix}the server can’t find its spot in the text.`;
  }
}

/** How much text to show on either side: enough to judge a word by. */
const AROUND = 170;

/** The end of text, from the start of a sentence where one is near enough. */
export function lead(text: string): string {
  const near = text.slice(-AROUND);
  const whole = near.length === text.length;
  const start = near.search(/(?<=[.!?][”’"')]*\s+)\S/u);
  // The server's own cut lands anywhere, so a capital is the only sign that
  // the text starts with its first word.
  if (whole && (text === "" || /^[“"‘']?\p{Lu}/u.test(text))) return text;
  if (start >= 0 && near.length - start > 40) return near.slice(start);
  return "… " + (whole ? near : near.replace(/^\S*\s+/, ""));
}

/** The start of text, up to a word near the limit. */
export function tail(text: string): string {
  if (text.length > AROUND) {
    const cut = text.slice(0, AROUND);
    return cut.slice(0, cut.lastIndexOf(" ") > 0 ? cut.lastIndexOf(" ") : AROUND).trimEnd() + " …";
  }
  return text === "" || /[.!?][”’"')]*\s*$/u.test(text) ? text : text.trimEnd() + " …";
}

/** The passage around the first mention, for a fix that has no one spot. */
function excerpt(text: string, heard: string): string {
  const at = text.toLowerCase().indexOf(heard.toLowerCase());
  if (at < 0) return shorten(text, 2 * AROUND);
  const end = at + heard.length;
  return lead(text.slice(0, at)) + text.slice(at, end) + tail(text.slice(end));
}

/** The arguments for one decision. The state read last guards the write. */
export function decision(fix: Fix, action: string): Record<string, unknown> {
  return { id: fix.id, action, expected_state: fix.state, decided_by: "corrections app" };
}

/** The states in which a correction is in the text, or on its way there. */
export function isAccepted(state: string): boolean {
  return state === "accepted" || state === "applied";
}

/** What each state means to a person; the server's own word for a new one. */
export function stateText(state: string): string {
  switch (state) {
    case "proposed":
      return "not decided yet";
    case "accepted":
      return "accepted";
    case "applied":
      return "accepted, in the text";
    case "rejected":
      return "kept as heard";
    case "reverted":
      return "taken back out, kept as heard";
    case "stale":
    case "superseded":
      return "out of date";
    case "unanchorable":
      return "can’t be placed";
    case "duplicate":
      return "same as another one";
    default:
      return state;
  }
}

/**
 * The next call on the way back to "not decided yet", undefined when there is
 * none. An accept takes two: the server has no direct way back, so it is
 * refused first and then reopened.
 */
export function undoStep(state: string): string | undefined {
  switch (state) {
    case "accepted":
      return "reject";
    case "applied":
      return "revert";
    case "rejected":
    case "reverted":
      return "reconsider";
    default:
      return undefined;
  }
}

/** How a decision ended. fix is the correction as the server has it now. */
export interface Settled {
  fix: Fix;
  ok: boolean;
  /** The server or the host refused because of who is asking. */
  denied: boolean;
  /** False when the state after a failure couldn't be read back. */
  known: boolean;
  /** The reason given for a failure. */
  reason: string;
}

export type Call = (name: string, args: Record<string, unknown>) => Promise<Outcome>;

/** Accepts or refuses one correction. */
export async function decide(call: Call, fix: Fix, action: "accept" | "reject"): Promise<Settled> {
  return step(call, fix, action);
}

/** Takes a decision back, in as many calls as it needs. Stops at a failure. */
export async function undo(call: Call, fix: Fix): Promise<Settled> {
  let now: Settled = { fix, ok: true, denied: false, known: true, reason: "" };
  // Two steps are the most there are; the bound is against a server that
  // answers with a state that leads in a circle.
  for (let i = 0; i < 2 && now.ok; i++) {
    const action = undoStep(now.fix.state);
    if (!action) break;
    now = await step(call, now.fix, action);
  }
  return now;
}

async function step(call: Call, fix: Fix, action: string): Promise<Settled> {
  const result = await call(DECIDE, decision(fix, action));
  const good = (now: Fix): Settled => ({ fix: now, ok: true, denied: false, known: true, reason: "" });
  if (result.ok && isRecord(result.data)) {
    const after = parseFix(result.data.correction);
    const to = str(result.data.to);
    if (after) return good(after);
    if (to) return good({ ...fix, state: to });
  }
  // An error, or an answer without a state. The write may have landed all the
  // same (a timeout), so what the server says now is what counts.
  const reason = result.ok ? "" : result.reason;
  const now = await reread(call, fix);
  if (now && LEADS_TO[action]?.includes(now.state)) return good(now);
  return { fix: now ?? fix, ok: false, denied: isDenied(reason), known: now !== undefined, reason };
}

/** The states an action ends in. An accept may have been applied already. */
const LEADS_TO: Record<string, string[]> = {
  accept: ["accepted", "applied"],
  reject: ["rejected"],
  revert: ["reverted"],
  reconsider: ["proposed"],
};

/** The correction as the server has it now, undefined when it won't say. */
export async function reread(call: Call, fix: Fix): Promise<Fix | undefined> {
  const result = await call(LIST, { id: fix.id });
  return result.ok ? parseFixes(result.data)?.fixes.find((f) => f.id === fix.id) : undefined;
}

/**
 * Whether an error says the call isn't allowed. A gateway that hides a tool
 * calls it unknown, so that counts.
 */
export function isDenied(reason: string): boolean {
  return /\b(denied|declined|forbidden|not (allowed|permitted|authori[sz]ed)|unauthori[sz]ed|permission|unknown tool|40[13])\b|\btool\b.*\bnot (found|available|enabled)\b/i.test(
    reason,
  );
}

/**
 * What to tell the user about a decision that failed. That it wasn't allowed is
 * left out: the app says that for as long as it holds.
 */
export function failureText(was: Fix, s: Settled): string {
  const cause = s.denied ? "" : "That didn’t go through. ";
  if (!s.known) return `${cause}The server didn’t say where “${was.heard}” stands now, so check again before going on.`;
  if (s.fix.state === was.state) return `${cause}Nothing was changed.`;
  if (isAccepted(was.state) && (s.fix.state === "rejected" || s.fix.state === "reverted")) {
    return `Only half undone. “${was.right}” is no longer accepted, but “${was.heard}” isn’t back in the queue: it now counts as kept as heard.${s.denied ? "" : " Undo it again to finish."}`;
  }
  return `${cause}“${was.heard}” has changed in the meantime: ${stateText(s.fix.state)}.`;
}

/** The arguments for the next page. */
export function nextPage(list: Fixes, known: Fix[]): Record<string, unknown> {
  // Decided rows drop out of a list of undecided ones, which moves the rest up.
  const still = known.filter((f) => list.states.length === 0 || list.states.includes(f.state)).length;
  return {
    state: list.states.join(",") || "all",
    ...(list.path && { path: list.path }),
    ...(list.minConfidence > 0 && { min_confidence: list.minConfidence }),
    offset: list.offset + still,
  };
}

/** Headline and hint for a list with nothing in it. */
export function emptyText(list: Fixes): { headline: string; hint: string } {
  const open = list.states.length === 1 && list.states[0] === "proposed";
  return {
    headline: open ? "No corrections are waiting for you." : "No corrections matched.",
    hint: list.path || list.minConfidence > 0 ? "Only part of the library was looked at." : "",
  };
}

/** "All settled. 2 accepted, 1 kept as heard." when nothing is left to decide. */
export function doneText(all: Fix[], more: boolean): string {
  const yes = all.filter((f) => isAccepted(f.state)).length;
  const no = all.filter((f) => f.state === "rejected" || f.state === "reverted").length;
  const counts = [yes && `${yes} accepted`, no && `${no} kept as heard`].filter(Boolean).join(", ");
  return [more ? "That’s all that is loaded." : "All settled.", counts && `${counts}.`].filter(Boolean).join(" ");
}
