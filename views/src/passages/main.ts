/**
 * The passages app: search hits grouped by book. One book is open at a time,
 * and in it one passage can be opened to read, with the text around it.
 */
import { startApp, type Host } from "../shared/app.ts";
import { el, redraw, reveal } from "../shared/dom.ts";
import {
  askMessage,
  countPassages,
  emptyText,
  loadingText,
  parseAround,
  parsePassages,
  percent,
  type Around,
  type Book,
  type Passage,
  type Passages,
} from "./model.ts";
import "./style.css";

startApp<Passages>({
  name: "passages",
  tool: "show_passages",
  loading: loadingText,
  failed: "That search didn't work.",
  parse: parsePassages,
  draw,
});

function draw(root: HTMLElement, data: Passages, host: Host): void {
  if (data.books.length === 0) {
    const { headline, hint } = emptyText(data);
    root.append(el("div", { class: "state" }, el("p", {}, headline), el("p", { class: "muted sm" }, hint)));
    return;
  }

  let openBook: Book | undefined = data.books[0];
  let open: OpenPassage | undefined;
  const list = el("div", { class: "scroll" });

  const update = (focus?: string) => redraw(list, data.books.map(section), focus);

  function section(book: Book, i: number): HTMLElement {
    const isOpen = book === openBook;
    return el(
      "section",
      { class: "book" },
      el(
        "button",
        { type: "button", class: "head", key: `book ${i}`, "aria-expanded": String(isOpen), onclick: (e) => toggleBook(book, e) },
        el("b", { class: "cut" }, book.title),
        el("span", { class: "muted sm" }, [book.author, countPassages(book.passages.length)].filter(Boolean).join(", ")),
        strip(book.passages),
      ),
      isOpen && el("div", { class: "hits" }, ...book.passages.map((p, j) => hit(book, p, `hit ${i} ${j}`))),
    );
  }

  function toggleBook(book: Book, e: MouseEvent): void {
    openBook = openBook === book ? undefined : book;
    open = undefined;
    update();
    // The book above may have closed, which moves this one.
    const key = (e.currentTarget as HTMLElement).dataset.key;
    const head = [...list.querySelectorAll<HTMLElement>(".head")].find((n) => n.dataset.key === key);
    if (head) reveal(list, head.parentElement!);
  }

  function hit(book: Book, p: Passage, key: string): HTMLElement {
    if (open?.passage === p) return el("div", { class: "hit" }, open.node);
    return el(
      "div",
      { class: "hit" },
      el(
        "button",
        {
          type: "button",
          class: "closed",
          key,
          "aria-expanded": "false",
          onclick: () => {
            open = openPassage(book, p, host, () => {
              open = undefined;
              update(key);
            });
            update();
            open.text.focus({ preventScroll: true });
            reveal(list, open.node);
          },
        },
        el("span", { class: "clamp" }, p.preview),
        el("span", { class: "muted sm" }, p.place),
      ),
    );
  }

  root.append(list);
  if (data.books.some((b) => b.passages.some((p) => p.position !== undefined))) {
    root.append(el("p", { class: "caption muted sm" }, "Marks show where in the book each passage falls."));
  }
  update();
}

/** Where the passages sit in the book, its start on the left. */
function strip(passages: Passage[]): HTMLElement | undefined {
  const at = passages.flatMap((p) => p.position ?? []);
  if (at.length === 0) return undefined;
  return el(
    "span",
    { class: "strip", role: "img", "aria-label": `Found at ${at.map(percent).join(", ")} of the book` },
    ...at.map((pos) => {
      const mark = el("i");
      mark.style.left = `${pos * 100}%`;
      return mark;
    }),
  );
}

interface OpenPassage {
  passage: Passage;
  node: HTMLElement;
  text: HTMLElement;
}

/**
 * An opened passage. It updates its own parts instead of being redrawn, so its
 * scroll position and focus stay put while the text around it loads.
 */
function openPassage(book: Book, passage: Passage, host: Host, close: () => void): OpenPassage {
  let around: Around | undefined;
  let showAround = false;
  let busy = false;

  const own = el("p", {}, passage.text);
  const text = el("div", { class: "full", tabindex: "0", role: "region", "aria-label": "Passage" }, own);
  const note = el("p", { class: "muted sm", role: "status" });
  const aroundButton = el("button", { type: "button", onclick: toggleAround }, "Read around it");
  const askButton = el("button", { type: "button", onclick: ask }, "Ask about this");
  const node = el(
    "div",
    {},
    text,
    el("p", { class: "place muted sm" }, passage.place),
    el(
      "div",
      { class: "row" },
      host.canCallTools && passage.chunkID !== "" && aroundButton,
      host.canSendMessage && askButton,
      el("button", { type: "button", class: "plain", onclick: close }, "Close"),
      note,
    ),
  );

  /** Marks a button as working. It stays focusable, unlike a disabled one. */
  function working(button: HTMLButtonElement, on: boolean): void {
    busy = on;
    button.setAttribute("aria-disabled", String(on));
  }

  async function toggleAround(): Promise<void> {
    if (busy) return;
    note.textContent = "";
    if (!around) {
      working(aroundButton, true);
      aroundButton.textContent = "Loading…";
      const result = await host.callTool("get_chunk_context", { chunkID: passage.chunkID, contextWindow: 1 });
      working(aroundButton, false);
      around = result.ok ? parseAround(result.data, passage.chunkID) : undefined;
      if (!around) {
        aroundButton.textContent = "Read around it";
        note.textContent = "Couldn't load the text around it. Try again.";
        return;
      }
    }
    showAround = !showAround;
    aroundButton.textContent = showAround ? "Just the passage" : "Read around it";
    if (showAround && !around.before && !around.after) note.textContent = "There is no text around this passage.";
    text.replaceChildren(
      ...(showAround && around.before ? [el("p", { class: "muted" }, `… ${around.before}`)] : []),
      own,
      ...(showAround && around.after ? [el("p", { class: "muted" }, `${around.after} …`)] : []),
    );
    // Keep the passage itself in view, with a little of what comes before it.
    text.scrollTop = showAround ? Math.max(0, own.offsetTop - 60) : 0;
  }

  async function ask(): Promise<void> {
    if (busy) return;
    note.textContent = "";
    working(askButton, true);
    const sent = await host.sendMessage(askMessage(book, passage));
    working(askButton, false);
    note.textContent = sent ? "Sent to the chat." : "The chat didn't take the message. Try again.";
  }

  return { passage, node, text };
}
