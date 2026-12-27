/** The button that puts a message into the chat. */
import type { Host } from "./app.ts";
import { el } from "./dom.ts";

/** What was sent from this app, so a redrawn button can't send it again. */
const sent = new Set<string>();

export interface Ask {
  button: HTMLElement;
  /** Goes right under the button. */
  note: HTMLElement;
  /** For a message that changes: call it when it may have. */
  refresh(): void;
}

/**
 * The button and what it came to. Undefined when the host takes no messages
 * from apps. label starts with "Ask": pressing it only writes to the chat.
 */
export function askButton(host: Host, label: string, message: () => string): Ask | undefined {
  if (!host.canSendMessage) return undefined;
  const note = el("p", { class: "muted sm note", role: "status" });
  const button = el("button", { type: "button", onclick: send }, label);
  let busy = false;
  let failed = false;

  function refresh(): void {
    const done = sent.has(message());
    // Not `disabled`, which would drop the keyboard focus.
    button.setAttribute("aria-disabled", String(busy || done));
    const text = done ? "Sent to the chat." : failed ? "The chat didn’t take the message. Try again." : "";
    if (note.textContent !== text) note.textContent = text;
  }

  async function send(): Promise<void> {
    const text = message();
    if (busy || sent.has(text)) return;
    busy = true;
    failed = false;
    refresh();
    failed = !(await host.sendMessage(text));
    if (!failed) sent.add(text);
    busy = false;
    refresh();
  }

  refresh();
  return { button, note, refresh };
}
