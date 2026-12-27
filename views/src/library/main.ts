/**
 * The library app: the books by series, one series open at first. A filter
 * narrows them as it is typed, and a book opens to be searched or read.
 */
import { startApp, type Host } from "../shared/app.ts";
import { el, redraw, reveal } from "../shared/dom.ts";
import {
  groupBooks,
  groupText,
  lengthText,
  loadingText,
  parseLibrary,
  progressText,
  readMessage,
  scopeText,
  searchMessage,
  type Book,
  type Entry,
  type Group,
  type Library,
} from "./model.ts";
import "./style.css";

/** Books asked for at a time after the first page; the server's most. */
const PAGE = 500;

startApp<Library>({
  name: "library",
  tool: "show_library",
  loading: loadingText,
  failed: "The library didn't load.",
  parse: parseLibrary,
  draw,
});

function draw(root: HTMLElement, data: Library, host: Host): void {
  if (data.books.length === 0) {
    const scope = scopeText(data);
    root.append(
      el(
        "div",
        { class: "state" },
        el("p", {}, scope ? "No books match." : "There are no books yet."),
        el("p", { class: "muted sm" }, scope || "Books show up here once their audio files have been found."),
      ),
    );
    return;
  }

  const books = new Map(data.books.map((b) => [b.dir, b]));
  let total = data.total;
  let offset = data.books.length;
  const open = new Set<string>();
  let picked = "";

  const filter = el("input", { type: "search", "aria-label": "Filter books", autocomplete: "off" });
  filter.addEventListener("input", () => {
    picked = "";
    update();
    list.scrollTop = 0;
  });
  const list = el("div", { class: "scroll list" });
  const rest = el("div", { class: "rest row", role: "status" });

  function update(focus?: string): void {
    filter.placeholder = total === 1 ? "Filter 1 book" : `Filter ${total} books`;
    const groups = groupBooks([...books.values()], filter.value);
    redraw(
      list,
      groups.length > 0 ? groups.map(section) : [el("p", { class: "none muted" }, "No title, author or series matches.")],
      focus,
    );
  }

  function section(g: Group): HTMLElement {
    const isOpen = filter.value.trim() !== "" || open.has(g.name);
    const key = `series ${g.name}`;
    return el(
      "section",
      { class: "group" },
      el(
        "button",
        {
          type: "button",
          class: "line",
          key,
          "aria-expanded": String(isOpen),
          onclick: () => {
            if (!open.delete(g.name)) open.add(g.name);
            update(key);
            show(key);
          },
        },
        el("b", {}, g.name || "Not in a series"),
        el("span", { class: "muted sm" }, groupText(g)),
      ),
      isOpen && el("div", { class: "books" }, ...g.entries.map((e) => row(g, e))),
    );
  }

  function row(g: Group, { book, sequence }: Entry): HTMLElement {
    const key = `book ${g.name}/${book.dir}`;
    return el(
      "div",
      {},
      el(
        "button",
        {
          type: "button",
          class: "line",
          key,
          "aria-expanded": String(picked === key),
          onclick: () => {
            picked = picked === key ? "" : key;
            update(key);
            show(key);
          },
        },
        el("span", {}, sequence && `${sequence}. `, book.title, g.name === "" && book.author && el("span", { class: "muted sm" }, ` ${book.author}`)),
        el("span", { class: "muted sm num" }, lengthText(book)),
      ),
      picked === key && details(book, g.name === "" ? "" : book.author),
    );
  }

  /** Brings what was just opened into view, its heading first. */
  function show(key: string): void {
    const button = [...list.querySelectorAll<HTMLElement>("[data-key]")].find((n) => n.dataset.key === key);
    if (button) reveal(list, button.parentElement!);
  }

  /** author is "" where the row already names them. */
  function details(book: Book, author: string): HTMLElement {
    const note = el("p", { class: "muted sm", role: "status" });
    const facts = [author && `${author}.`, progressText(book)].filter(Boolean).join(" ");
    return el(
      "div",
      { class: "details" },
      facts !== "" && el("p", { class: "muted sm" }, facts),
      host.canSendMessage &&
        book.done > 0 &&
        el(
          "div",
          { class: "row" },
          send("Search this book", searchMessage(book), note),
          send("Read from the start", readMessage(book), note),
          note,
        ),
    );
  }

  /** A button that puts a message into the chat and says whether it went in. */
  function send(label: string, message: string, note: HTMLElement): HTMLElement {
    const button = el("button", { type: "button", key: label, onclick }, label);
    async function onclick(): Promise<void> {
      if (button.hasAttribute("aria-disabled")) return;
      button.setAttribute("aria-disabled", "true");
      note.textContent = "";
      const sent = await host.sendMessage(message);
      button.removeAttribute("aria-disabled");
      note.textContent = sent ? "Sent to the chat." : "The chat didn't take the message. Try again.";
    }
    return button;
  }

  /** Loads the pages after the first, so that the filter covers every book. */
  async function loadRest(): Promise<void> {
    while (offset < total) {
      rest.replaceChildren(el("span", { class: "muted sm" }, `Loading the rest: ${books.size} of ${total} books so far…`));
      const args = { limit: PAGE, offset, ...(data.author && { author: data.author }), ...(data.series && { series: data.series }) };
      const result = await host.callTool("show_library", args);
      const page = result.ok ? parseLibrary(result.data) : undefined;
      if (!page) {
        partly(result.ok ? "" : result.reason);
        return;
      }
      total = page.total;
      if (page.books.length === 0) break;
      offset += page.books.length;
      for (const b of page.books) books.set(b.dir, b);
      update();
    }
    rest.remove();
  }

  function partly(reason: string): void {
    rest.replaceChildren(
      el("span", { class: "muted sm" }, `Showing ${books.size} of ${total} books. ${reason}`),
      ...(host.canCallTools ? [el("button", { type: "button", onclick: loadRest }, "Load the rest")] : []),
    );
  }

  const first = groupBooks(data.books)[0];
  if (first) open.add(first.name);
  const scope = scopeText(data);
  root.append(el("div", { class: "find" }, filter, scope && el("p", { class: "muted sm" }, scope)), list);
  update();
  if (total > books.size) {
    root.append(rest);
    if (host.canCallTools) void loadRest();
    else partly("");
  }
}
