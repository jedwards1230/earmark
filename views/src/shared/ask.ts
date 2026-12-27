/** The button that puts a message into the chat. */
import type { Host } from "./app.ts";
import { el } from "./dom.ts";

/** What was sent from this app, so a redrawn button can't send it again. */
const sent = new Set<string>();

/**
 * A button and the line that goes right under it. Undefined when the host takes
 * no messages from apps. label starts with "Ask": pressing it only writes to
 * the chat. look is the button's class.
 */
export function askButton(host: Host, label: string, message: string, look = ""): { button: HTMLElement; note: HTMLElement } | undefined {
  if (!host.canSendMessage) return undefined;
  const note = el("p", { class: "muted sm note", role: "status" });
  const button = el("button", { type: "button", class: look, onclick: send }, label);
  let busy = false;

  function show(): void {
    // Not `disabled`, which would drop the keyboard focus.
    button.setAttribute("aria-disabled", String(busy || sent.has(message)));
    if (sent.has(message)) note.textContent = "Sent to the chat.";
  }

  async function send(): Promise<void> {
    if (busy || sent.has(message)) return;
    busy = true;
    note.textContent = "";
    show();
    if (await host.sendMessage(message)) sent.add(message);
    else note.textContent = "The chat didn’t take the message. Try again.";
    busy = false;
    show();
  }

  show();
  return { button, note };
}
