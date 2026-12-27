/**
 * The fixes app: misheard words one at a time, each in its sentence, to accept
 * or keep as heard. Every decision is a call of its own that the user made;
 * there is no way to accept several at once.
 */
import { startApp, type Host } from "../shared/app.ts";
import { el, redraw } from "../shared/dom.ts";
import {
  decide,
  doneText,
  emptyText,
  failureText,
  isAccepted,
  LIST,
  nextPage,
  parseFixes,
  reread,
  stateText,
  undo,
  undoStep,
  type Fix,
  type Fixes,
  type Settled,
} from "./model.ts";
import "./style.css";

startApp<Fixes>({
  name: "fixes",
  tool: LIST,
  loading: () => "Looking for corrections…",
  failed: "Couldn’t load the corrections.",
  parse: parseFixes,
  draw,
});

/** Load the next page when this few are left to decide. */
const LOAD_AHEAD = 3;
/** Clicks this soon after a new card came up were meant for the one before. */
const SETTLE_MS = 400;

function draw(root: HTMLElement, first: Fixes, host: Host): void {
  if (first.fixes.length === 0) {
    const { headline, hint } = emptyText(first);
    root.append(el("div", { class: "state" }, el("p", {}, headline), hint && el("p", { class: "muted sm" }, hint)));
    return;
  }

  /** Every correction loaded, in the order of the list. */
  const known = new Map(first.fixes.map((f) => [f.id, f]));
  let queue = first.fixes.filter((f) => f.state === "proposed").map((f) => f.id);
  let hadQueue = queue.length > 0;
  /** Decided here, newest last. */
  let decided: string[] = [];
  /** Corrections whose state couldn't be read back after a failure. */
  const unsure = new Set<string>();
  /** Why nothing can be decided, "" when it can. */
  let blocked = host.canCallTools ? "" : "This chat app can’t pass decisions on, so you can only read them here.";
  let problem: { text: string; reason: string } | undefined;
  let news = "";
  let busy = false;
  let shownAt = 0;

  let more = first.more;
  let loading = false;
  let loadFailed = false;

  const box = el("div", { class: "fixes" });
  root.append(box);

  function update(focus?: string): void {
    const id = queue[0];
    const now = id === undefined ? undefined : known.get(id);
    redraw(box, now ? card(now) : settled(), focus);
  }

  /** Redraws, and keeps the keyboard in the app when its button is gone. */
  function updateFrom(key: string): void {
    update(key);
    if (!box.contains(document.activeElement)) box.querySelector<HTMLElement>("[data-key=text]")?.focus({ preventScroll: true });
  }

  /** Takes over what the server said about one correction. */
  function take(was: Fix, s: Settled): void {
    known.set(was.id, s.fix);
    if (s.known) unsure.delete(was.id);
    else unsure.add(was.id);
    place(s.fix);
    problem = s.ok ? undefined : { text: failureText(was, s), reason: s.reason };
    if (s.denied) blocked = "You aren’t allowed to decide corrections from here, so you can only read them.";
  }

  /** Puts a correction into the queue or takes it out, by its state. */
  function place(fix: Fix): void {
    if (fix.state !== "proposed") queue = queue.filter((id) => id !== fix.id);
    else if (!queue.includes(fix.id)) queue.unshift(fix.id);
    hadQueue ||= queue.length > 0;
  }

  async function run(key: string, work: () => Promise<void>): Promise<void> {
    if (busy) return;
    busy = true;
    news = "";
    problem = undefined;
    update();
    await work();
    busy = false;
    shownAt = performance.now();
    updateFrom(key);
    void loadAhead();
  }

  function onDecide(fix: Fix, action: "accept" | "reject"): void {
    if (performance.now() - shownAt < SETTLE_MS) return;
    void run(action, async () => {
      const s = await decide(host.callTool, fix, action);
      take(fix, s);
      if (s.ok) decided = [...decided.filter((id) => id !== fix.id), fix.id];
    });
  }

  function onUndo(fix: Fix, key: string): void {
    void run(key, async () => {
      const s = await undo(host.callTool, fix);
      take(fix, s);
      if (!s.ok) return;
      decided = decided.filter((id) => id !== fix.id);
      news = `“${fix.heard}” is back in the queue.`;
    });
  }

  function onCheck(fix: Fix, key: string): void {
    void run(key, async () => {
      const now = await reread(host.callTool, fix);
      if (!now) {
        problem = { text: `The server still doesn’t say where “${fix.heard}” stands.`, reason: "" };
        return;
      }
      known.set(now.id, now);
      unsure.delete(now.id);
      place(now);
      news = `“${now.heard}”: ${stateText(now.state)}.`;
    });
  }

  function button(label: string, key: string, onclick: () => void, look = ""): HTMLElement {
    return el("button", { type: "button", class: look, key, "aria-disabled": String(busy), onclick: () => busy || onclick() }, label);
  }

  function card(fix: Fix): HTMLElement[] {
    const check = unsure.has(fix.id);
    return kids(
      el(
        "div",
        { class: "top muted sm" },
        el("span", {}, fix.where),
        el("span", { class: "left" }, `${queue.length}${more ? "+" : ""} left`),
      ),
      sentence(fix),
      fix.unplaced && el("p", { class: "warn sm" }, fix.unplaced),
      blocked && el("p", { class: "sm", role: "status" }, blocked),
      el(
        "div",
        { class: "row" },
        check && !blocked && button("Check again", "check", () => onCheck(fix, "check")),
        !check && !blocked && !fix.unplaced && button("Accept fix", "accept", () => onDecide(fix, "accept"), "primary"),
        !check && !blocked && button("Keep as heard", "reject", () => onDecide(fix, "reject")),
        queue.length > 1 && button(blocked ? "Next" : "Decide later", "later", later, blocked ? "" : "plain"),
        tryAgain(),
      ),
      ...footer(),
    );
  }

  function later(): void {
    queue.push(queue.shift()!);
    news = "";
    problem = undefined;
    shownAt = performance.now();
    updateFrom("later");
  }

  /** After a refusal: the access may have been given in the meantime. */
  function tryAgain(): HTMLElement | false {
    return (
      blocked !== "" &&
      host.canCallTools &&
      button("Try again", "again", () => {
        blocked = "";
        problem = undefined;
        updateFrom("accept");
      }, "plain")
    );
  }

  /** What just happened, and the way back from it. */
  function footer(): (HTMLElement | false)[] {
    const lastID = decided.at(-1);
    const last = lastID === undefined ? undefined : known.get(lastID);
    return [
      problem !== undefined &&
        el("div", { class: "problem", role: "alert" }, el("p", {}, problem.text), problem.reason && el("p", { class: "muted sm" }, problem.reason)),
      news !== "" && el("p", { class: "said", role: "status" }, news),
      last !== undefined &&
        news === "" &&
        el(
          "div",
          { class: "said row" },
          el("span", { class: "grow", role: "status" }, unsure.has(last.id) ? `“${last.heard}”: not known.` : said(last)),
          wayBack(last, "undo"),
        ),
    ];
  }

  function wayBack(fix: Fix, key: string): HTMLElement | false {
    if (blocked) return false;
    if (unsure.has(fix.id)) return button("Check again", key, () => onCheck(fix, key));
    return undoStep(fix.state) !== undefined && button("Undo", key, () => onUndo(fix, key));
  }

  /** Nothing left to decide: what became of everything that was loaded. */
  function settled(): HTMLElement[] {
    const all = [...known.values()];
    const headline = hadQueue ? doneText(all, more) : "None of these is waiting for a decision.";
    return kids(
      el("p", { key: "text", tabindex: "-1", role: "status" }, headline),
      blocked && el("p", { class: "sm" }, blocked),
      problem !== undefined &&
        el("div", { class: "problem", role: "alert" }, el("p", {}, problem.text), problem.reason && el("p", { class: "muted sm" }, problem.reason)),
      news !== "" && el("p", { class: "said", role: "status" }, news),
      el(
        "ul",
        { class: "scroll", key: "list" },
        ...all.map((f) =>
          el(
            "li",
            {},
            el(
              "div",
              { class: "grow" },
              el("p", {}, ...(isAccepted(f.state) ? change(f) : [f.heard])),
              el("p", { class: "muted sm" }, `${capital(unsure.has(f.id) ? "not known" : stateText(f.state))}. ${f.where}`),
            ),
            wayBack(f, `undo ${f.id}`),
          ),
        ),
      ),
      all.some((f) => f.state === "accepted") &&
        el("p", { class: "muted sm" }, "An accepted fix reaches the text and the search when the passage is next rebuilt."),
      more && rest(),
      blocked !== "" && host.canCallTools && el("div", { class: "row" }, tryAgain()),
    );
  }

  function rest(): HTMLElement | false {
    if (loading) return el("p", { class: "muted sm", role: "status" }, "Loading more…");
    return el(
      "div",
      { class: "row" },
      loadFailed && el("span", { class: "sm", role: "alert" }, "Couldn’t load the rest."),
      host.canCallTools
        ? button(loadFailed ? "Try again" : "Load more", "more", () => void loadMore())
        : el("span", { class: "muted sm" }, "There are more. Ask for them in the chat."),
    );
  }

  /** Keeps cards coming, when undecided ones were asked for. */
  async function loadAhead(): Promise<void> {
    const wanted = first.states.length === 0 || first.states.includes("proposed");
    if (wanted && more && !loadFailed && queue.length <= LOAD_AHEAD && host.canCallTools) await loadMore();
  }

  async function loadMore(): Promise<void> {
    if (loading) return;
    loading = true;
    loadFailed = false;
    if (queue.length === 0) update();
    const result = await host.callTool(LIST, nextPage(first, [...known.values()]));
    const page = result.ok ? parseFixes(result.data) : undefined;
    loading = false;
    loadFailed = page === undefined;
    if (page) {
      more = page.more;
      for (const f of page.fixes) {
        if (known.has(f.id)) continue;
        known.set(f.id, f);
        if (f.state === "proposed") queue.push(f.id);
      }
      hadQueue ||= queue.length > 0;
    }
    // A decision under way draws the result itself.
    if (!busy) update();
  }

  shownAt = -SETTLE_MS;
  update();
  void loadAhead();
}

function kids(...nodes: (HTMLElement | "" | false)[]): HTMLElement[] {
  return nodes.filter((n): n is HTMLElement => n !== "" && n !== false);
}

function sentence(fix: Fix): HTMLElement {
  return el("p", { class: "line", key: "text", tabindex: "-1" }, fix.before, ...(fix.unplaced ? [] : change(fix)), fix.after);
}

/** The word as it was heard, struck out, and what it should be. */
function change(fix: Fix): (HTMLElement | string)[] {
  return [
    el("del", {}, el("span", { class: "sr" }, "heard as "), fix.heard),
    " ",
    el("ins", {}, el("span", { class: "sr" }, "should be "), fix.right),
  ];
}

function capital(text: string): string {
  return text.charAt(0).toUpperCase() + text.slice(1);
}

function said(fix: Fix): string {
  if (isAccepted(fix.state)) return `Accepted “${fix.right}”.`;
  if (fix.state === "rejected") return `Kept “${fix.heard}”.`;
  return `“${fix.heard}”: ${stateText(fix.state)}.`;
}
