/**
 * The passages app: search hits grouped by book. One book is open at a time,
 * and in it one passage can be opened to read, with the text around it.
 */
import { startApp, type Host } from "../shared/app.ts";
import { askButton } from "../shared/ask.ts";
import { el, redraw, reveal } from "../shared/dom.ts";
import {
  askMessage,
  countPassages,
  emptyText,
  loadingText,
  opening,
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
  failed: "That search didn’t work.",
  parse: parsePassages,
  draw,
});

/** Shown at first, so that the app stays short enough not to scroll itself. */
const FIRST_BOOKS = 5;
const FIRST_PASSAGES = 3;

function draw(root: HTMLElement, data: Passages, host: Host): void {
  if (data.books.length === 0) {
    const { headline, hint } = emptyText(data);
    root.append(el("div", { class: "state" }, el("p", {}, headline), el("p", { class: "muted sm" }, hint)));
    return;
  }

  let openBook: Book | undefined = data.books[0];
  let open: OpenPassage | undefined;
  /** An open passage hides the book's other ones until asked for. */
  let alone = false;
  let allBooks = false;
  /** The books whose passages are all listed. */
  const unfolded = new Set<Book>();
  const list = el("div", { class: "scroll" });

  const update = (focus?: string) => {
    const books = allBooks ? data.books : first(data.books, FIRST_BOOKS);
    redraw(
      list,
      [
        ...books.map(section),
        showMore(data.books.length - books.length, "book", () => {
          allBooks = true;
          update(`book ${books.length}`);
        }),
      ],
      focus,
    );
  };

  function section(book: Book, i: number): HTMLElement {
    const isOpen = book === openBook;
    const listed = unfolded.has(book) ? book.passages : first(book.passages, FIRST_PASSAGES);
    const passages = open && alone && isOpen ? [open.passage] : listed;
    const key = (p: Passage) => `hit ${i} ${book.passages.indexOf(p)}`;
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
      isOpen &&
        el(
          "div",
          { class: "hits" },
          ...passages.map((p) => hit(book, p, key(p))),
          showMore(book.passages.length - passages.length, "passage", () => {
            if (!alone) unfolded.add(book);
            alone = false;
            const added = book.passages.find((p) => !passages.includes(p));
            update(added && key(added));
          }),
        ),
    );
  }

  function toggleBook(book: Book, e: MouseEvent): void {
    openBook = openBook === book ? undefined : book;
    open = undefined;
    alone = false;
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
              alone = false;
              update(key);
            });
            alone = true;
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

/** The first max of items, or all of them when that leaves out only one. */
function first<T>(items: T[], max: number): T[] {
  return items.length > max + 1 ? items.slice(0, max) : items;
}

function showMore(n: number, what: string, onclick: () => void): HTMLElement | undefined {
  return n > 0 ? el("button", { type: "button", class: "plain more", onclick }, `Show ${n} more ${what}${n === 1 ? "" : "s"}`) : undefined;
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
 * An opened passage. It updates its own parts instead of being redrawn, so the
 * focus stays put while the text around it loads.
 */
function openPassage(book: Book, passage: Passage, host: Host, close: () => void): OpenPassage {
  let around: Around | undefined;
  let showAround = false;
  let whole = opening(passage.text) === passage.text;
  let busy = false;

  const text = el("div", { class: "full", tabindex: "-1", role: "region", "aria-label": "Passage" });
  const note = el("p", { class: "muted sm note", role: "status" });
  const moreButton = el("button", { type: "button", onclick: showWhole }, "Show more");
  const aroundButton = el("button", { type: "button", onclick: toggleAround }, "Read around it");
  const ask = askButton(host, "Ask about this", () => askMessage(book, passage));
  const node = el(
    "div",
    {},
    text,
    el("p", { class: "place muted sm" }, passage.place),
    el(
      "div",
      { class: "row" },
      !whole && moreButton,
      host.canCallTools && passage.chunkID !== "" && aroundButton,
      ask?.button,
      el("button", { type: "button", class: "plain", onclick: close }, "Close"),
    ),
    ask?.note,
    note,
  );

  function showText(): void {
    text.replaceChildren(
      ...(showAround && around?.before ? [el("p", { class: "muted" }, around.before)] : []),
      el("p", {}, whole ? passage.text : opening(passage.text)),
      ...(showAround && around?.after ? [el("p", { class: "muted" }, around.after)] : []),
    );
  }

  function showWhole(): void {
    whole = true;
    showText();
    if (document.activeElement === moreButton) text.focus({ preventScroll: true });
    moreButton.remove();
  }

  async function toggleAround(): Promise<void> {
    if (busy) return;
    note.textContent = "";
    if (!around) {
      // Marked as working. It stays focusable, unlike a disabled one.
      busy = true;
      aroundButton.setAttribute("aria-disabled", "true");
      aroundButton.textContent = "Loading…";
      const result = await host.callTool("get_chunk_context", { chunkID: passage.chunkID, contextWindow: 1 });
      busy = false;
      aroundButton.setAttribute("aria-disabled", "false");
      around = result.ok ? parseAround(result.data, passage.chunkID) : undefined;
      if (!around) {
        aroundButton.textContent = "Read around it";
        note.textContent = "Couldn’t load the text around it. Try again.";
        return;
      }
    }
    showAround = !showAround;
    aroundButton.textContent = showAround ? "Just the passage" : "Read around it";
    if (showAround && !around.before && !around.after) note.textContent = "There is no text around this passage.";
    // What comes after follows on from the end of the passage.
    if (showAround) showWhole();
    else showText();
  }

  showText();
  return { passage, node, text };
}
