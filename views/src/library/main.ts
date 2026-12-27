/**
 * The library app: the books by series, one series open at a time. A filter
 * narrows them as it is typed, and a book opens to ask for a search or its text.
 */
import { startApp, type Host } from "../shared/app.ts";
import { askButton, type Ask } from "../shared/ask.ts";
import { el, first, redraw, reveal, showMore } from "../shared/dom.ts";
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

/** Books asked for at a time; the server's most. */
const PAGE = 500;

/** Shown at first, so that the app stays short enough not to scroll itself. */
const FIRST = { series: 7, books: 5 };
/** The same when a filter leaves several series, which are then all open. */
const FIRST_FOUND = { series: 3, books: 3 };

startApp<Library>({
  name: "library",
  tool: "show_library",
  loading: loadingText,
  failed: "The library didn’t load.",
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

  let books = new Map(data.books.map((b) => [b.dir, b]));
  let total = data.total;
  let open: string | undefined = groupBooks(data.books)[0]?.name;
  let picked = "";
  let allSeries = false;
  /** The series whose books are all listed. */
  const unfolded = new Set<string>();

  const filter = el("input", { type: "search", "aria-label": "Filter books", autocomplete: "off" });
  filter.addEventListener("input", () => {
    picked = "";
    allSeries = false;
    unfolded.clear();
    update();
    list.scrollTop = 0;
  });
  const list = el("div", { class: "scroll" });
  const rest = el("div", { class: "rest row", role: "status" });

  const filtering = () => filter.value.trim() !== "";

  function update(focus?: string): void {
    filter.placeholder = total === 1 ? "Filter 1 book" : `Filter ${total} books`;
    const groups = groupBooks([...books.values()], filter.value);
    const max = filtering() && groups.length > 1 ? FIRST_FOUND : FIRST;
    const listed = allSeries ? groups : first(groups, max.series);
    redraw(
      list,
      groups.length === 0
        ? [el("p", { class: "none muted" }, "No title, author or series matches.")]
        : [
            ...listed.map((g) => section(g, max.books)),
            showMore(groups.length - listed.length, "series", "series", () => {
              allSeries = true;
              const added = groups[listed.length]!;
              update(filtering() ? bookKey(added, added.entries[0]!.book) : seriesKey(added));
            }),
          ],
      focus,
    );
  }

  function section(g: Group, max: number): HTMLElement {
    // Every series is open while filtering, so there is nothing to press.
    const all = filtering();
    const isOpen = all || open === g.name;
    const key = seriesKey(g);
    const listed = unfolded.has(g.name) ? g.entries : first(g.entries, max);
    const heading = [el("b", {}, g.name || "Not in a series"), el("span", { class: "muted sm" }, groupText(g))];
    const toggle = () => {
      open = isOpen ? undefined : g.name;
      picked = "";
      update(key);
      show(key);
    };
    return el(
      "section",
      { class: "group" },
      all
        ? el("div", { class: "line" }, ...heading)
        : el("button", { type: "button", class: "line", key, "aria-expanded": String(isOpen), onclick: toggle }, ...heading),
      isOpen &&
        el(
          "div",
          { class: "books" },
          ...listed.map((e) => row(g, e)),
          showMore(g.entries.length - listed.length, "book", "books", () => {
            unfolded.add(g.name);
            update(bookKey(g, g.entries[listed.length]!.book));
          }),
        ),
    );
  }

  function row(g: Group, { book, sequence }: Entry): HTMLElement {
    const key = bookKey(g, book);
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
    const facts = [author && `${author}.`, progressText(book)].filter(Boolean).join(" ");
    const asks = [
      askButton(host, "Ask to search this book", () => searchMessage(book)),
      askButton(host, "Ask to read from the start", () => readMessage(book)),
    ].filter((a): a is Ask => a !== undefined);
    return el(
      "div",
      { class: "details" },
      facts !== "" && el("p", { class: "muted sm" }, facts),
      book.done > 0 && asks.length > 0 && el("div", { class: "row asks" }, ...asks.map((a) => el("div", {}, a.button, a.note))),
    );
  }

  /** The library as it is now, page by page. Kept when loading stops halfway. */
  const now = new Map<string, Book>();
  let offset = 0;

  /**
   * Reads the library again: the first page came with the result, which may be
   * an old one in a reopened chat, and the filter has to cover every book.
   */
  async function load(): Promise<void> {
    do {
      if (books.size < total) status(`Loading the rest: ${books.size} of ${total} books so far…`);
      const args = { limit: PAGE, offset, ...(data.author && { author: data.author }), ...(data.series && { series: data.series }) };
      const result = await host.callTool("show_library", args);
      const page = result.ok ? parseLibrary(result.data) : undefined;
      if (!page) {
        console.warn("earmark: the library didn't load:", result.ok ? "nothing usable" : result.reason);
        partly();
        return;
      }
      total = page.total;
      if (page.books.length === 0) break;
      offset += page.books.length;
      for (const b of page.books) {
        now.set(b.dir, b);
        books.set(b.dir, b);
      }
      update();
    } while (offset < total);
    books = now;
    update();
    rest.remove();
  }

  /** Says how much of the library is listed, nothing when that is all of it. */
  function partly(): void {
    if (books.size >= total) return;
    status(`Showing ${books.size} of ${total} books.`);
    if (host.canCallTools) rest.append(el("button", { type: "button", onclick: load }, "Load the rest"));
  }

  function status(text: string): void {
    rest.replaceChildren(el("span", { class: "muted sm" }, text));
    if (!rest.isConnected) root.append(rest);
  }

  const scope = scopeText(data);
  root.append(el("div", { class: "find" }, filter, scope && el("p", { class: "muted sm" }, scope)), list);
  update();
  if (host.canCallTools) void load();
  else partly();
}

const seriesKey = (g: Group) => `series ${g.name}`;
const bookKey = (g: Group, b: Book) => `book ${g.name}/${b.dir}`;
