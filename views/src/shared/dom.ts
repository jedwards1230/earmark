/** Small DOM helpers. Text always goes in as text, never as HTML. */

type Kid = Node | string | false | null | undefined;
type Props = {
  class?: string;
  /** Names the element across redraws, see redraw(). */
  key?: string;
  onclick?: (e: MouseEvent) => void;
  [attr: string]: unknown;
};

/** el("button", { class: "plain", onclick }, "Close"). */
export function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  props: Props = {},
  ...kids: Kid[]
): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(props)) {
    if (value === undefined || value === null || value === false) continue;
    if (name === "onclick") node.addEventListener("click", value as EventListener);
    else if (name === "key") node.dataset.key = String(value);
    else node.setAttribute(name, String(value));
  }
  for (const kid of kids) if (kid) node.append(kid);
  return node;
}

function byKey(root: HTMLElement, key: string): HTMLElement | undefined {
  return [...root.querySelectorAll<HTMLElement>("[data-key]")].find((n) => n.dataset.key === key);
}

/**
 * Replaces what is in root but keeps its scroll position and the keyboard
 * focus. Focus goes to the element with the key `focus`, or back to the one
 * that had it.
 */
export function redraw(root: HTMLElement, kids: Kid[], focus?: string): void {
  const active = document.activeElement;
  const key = focus ?? (active instanceof HTMLElement && root.contains(active) ? active.dataset.key : undefined);
  const top = root.scrollTop;
  root.replaceChildren(...kids.filter((k): k is Node | string => !!k));
  root.scrollTop = top;
  if (key) byKey(root, key)?.focus({ preventScroll: true });
}

/**
 * Scrolls box, and only box, until node is inside it. scrollIntoView would also
 * move the conversation around the app.
 */
export function reveal(box: HTMLElement, node: HTMLElement): void {
  const b = box.getBoundingClientRect();
  const n = node.getBoundingClientRect();
  if (n.top < b.top) box.scrollTop -= b.top - n.top;
  else if (n.bottom > b.bottom) box.scrollTop += Math.min(n.bottom - b.bottom, n.top - b.top);
}

/** The first max of items, or all of them when that leaves out only one. */
export function first<T>(items: T[], max: number): T[] {
  return items.length > max + 1 ? items.slice(0, max) : items;
}

/** "Show 5 more books", undefined when nothing is left out. */
export function showMore(n: number, one: string, many: string, onclick: () => void): HTMLElement | undefined {
  return n > 0 ? el("button", { type: "button", class: "plain more", onclick }, `Show ${n} more ${n === 1 ? one : many}`) : undefined;
}
