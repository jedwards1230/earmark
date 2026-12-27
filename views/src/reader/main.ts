/**
 * The reader app: a transcript opened at a passage, to read on from in either
 * direction. Text is added at the ends as it is asked for and what is already
 * there is never redrawn, so the reader keeps their place.
 */
import { startApp, type Host } from "../shared/app.ts";
import { el, reveal } from "../shared/dom.ts";
import { askMessage, loadingText, paragraphs, parseReader, type Chunk, type Edge, type Reader } from "./model.ts";
import "./style.css";

startApp<Reader>({
  name: "reader",
  tool: "show_transcript",
  loading: loadingText,
  failed: "The transcript didn't open.",
  parse: parseReader,
  draw,
});

function draw(root: HTMLElement, data: Reader, host: Host): void {
  const heading =
    data.title !== "" &&
    el("div", { class: "top" }, el("p", { class: "cut" }, el("b", {}, data.title)), el("p", { class: "muted sm" }, placeLine(data)));

  if (data.chunks.length === 0) {
    root.append(heading || "", el("div", { class: "state" }, el("p", {}, data.note || "There is no text here.")));
    return;
  }

  const shown = new Map<Chunk, HTMLElement>();
  const text = el("div", { class: "text" });
  const box = el("div", { class: "scroll page", tabindex: "0", role: "region", "aria-label": "Transcript" });
  const status = el("p", { class: "muted sm", role: "status" });
  const chunks = () => [...shown.keys()];

  /** Puts a chunk's text at one end, under its place where a new part starts. */
  function add(chunk: Chunk, end: "before" | "after"): void {
    const node = el(
      "div",
      { class: "chunk" },
      ...paragraphs(chunk.text, data.find).map((pieces) =>
        el("p", {}, ...pieces.map((p) => (p.mark ? el("mark", {}, p.text) : p.text))),
      ),
    );
    if (end === "after") {
      text.append(node);
      shown.set(chunk, node);
    } else {
      text.prepend(node);
      const rest = [...shown];
      shown.clear();
      shown.set(chunk, node);
      for (const [c, n] of rest) shown.set(c, n);
    }
  }

  /** Marks where the text goes into another chapter or audio file. */
  function markParts(): void {
    let section: string | undefined;
    for (const [chunk, node] of shown) {
      node.querySelector(".part")?.remove();
      if (section !== undefined && chunk.section !== section && chunk.section !== "") {
        node.prepend(el("p", { class: "part muted sm" }, chunk.place));
      }
      section = chunk.section;
    }
  }

  function moreText(end: "before" | "after", edge: Edge): HTMLElement {
    const label = end === "before" ? "Load earlier text" : "Load more";
    const button = el("button", { type: "button", onclick: load }, label);
    const note = el("p", { class: "muted sm", role: "status" }, edge.note);
    const node = el("div", { class: "more" }, edge.more && host.canCallTools && button, note);
    let busy = false;

    async function load(): Promise<void> {
      if (busy) return;
      busy = true;
      button.setAttribute("aria-disabled", "true");
      button.textContent = "Loading…";
      note.textContent = "";
      const from = end === "before" ? chunks()[0]! : chunks().at(-1)!;
      const result = await host.callTool("show_transcript", { [end]: from.id });
      busy = false;
      button.removeAttribute("aria-disabled");
      button.textContent = label;
      const page = result.ok ? parseReader(result.data) : undefined;
      if (!page) {
        note.textContent = `Couldn't load it. ${result.ok ? "The server sent nothing to show." : result.reason}`;
        reveal(box, note);
        return;
      }

      const height = box.scrollHeight;
      const known = new Set(chunks().map((c) => c.id));
      const fresh = page.chunks.filter((c) => !known.has(c.id));
      for (const c of end === "before" ? fresh.toReversed() : fresh) add(c, end);
      markParts();
      note.textContent = page[end].note;
      if (!page[end].more) {
        const focused = document.activeElement === button;
        button.remove();
        if (focused) box.focus({ preventScroll: true });
      }
      // Text added above pushes what was being read down: follow it.
      if (end === "before") box.scrollTop += box.scrollHeight - height;
    }
    return node;
  }

  for (const chunk of data.chunks) add(chunk, "after");
  markParts();
  box.append(moreText("before", data.before), text, moreText("after", data.after));

  const opened = [...shown].find(([c]) => c.id === data.openAt)?.[1];
  const target = opened?.querySelector<HTMLElement>("mark") ?? opened;
  /** Scrolls the page, and only the page, to the match with some text above it. */
  function toMatch(): void {
    if (!target) return;
    box.scrollTop += target.getBoundingClientRect().top - box.getBoundingClientRect().top - 90;
  }

  const askButton = el("button", { type: "button", onclick: ask }, "Ask about this part");
  async function ask(): Promise<void> {
    if (askButton.hasAttribute("aria-disabled")) return;
    status.textContent = "";
    askButton.setAttribute("aria-disabled", "true");
    const sent = await host.sendMessage(askMessage(data, visible()));
    askButton.removeAttribute("aria-disabled");
    status.textContent = sent ? "Sent to the chat." : "The chat didn't take the message. Try again.";
  }

  /** The chunks on screen; the edges of the page don't count as seen. */
  function visible(): Chunk[] {
    const page = box.getBoundingClientRect();
    const seen = [...shown].filter(([, node]) => {
      const r = node.getBoundingClientRect();
      return r.bottom > page.top + 24 && r.top < page.bottom - 24;
    });
    return (seen.length > 0 ? seen : [...shown].slice(0, 1)).map(([c]) => c);
  }

  root.append(heading || "", box);
  if (target || host.canSendMessage) {
    root.append(
      el(
        "div",
        { class: "row foot" },
        target && el("button", { type: "button", onclick: toMatch }, data.find ? "Back to the match" : "Back to the passage"),
        host.canSendMessage && askButton,
        status,
      ),
    );
  }
  toMatch();
}

/** Where the reader opened: the match, or else the first text. */
function placeLine(data: Reader): string {
  const at = data.chunks.find((c) => c.id === data.openAt) ?? data.chunks[0];
  return [data.author, at?.place].filter(Boolean).join(", ");
}
