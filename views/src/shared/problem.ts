/**
 * What a person reads when a tool failed. A tool's error text is written for
 * the model: it names tools and arguments, and the chat gets it anyway. The app
 * says the same in one plain sentence, and offers "Try again" only where the
 * same call can go better the next time.
 *
 * The patterns match the messages in internal/mcp (resolveBookDir and the show
 * tools); TestErrorsTheAppsRead there keeps the two together.
 */
export interface Problem {
  text: string;
  retry: boolean;
}

/** How many of the books a name fits are listed. */
const MAX_BOOKS = 5;

/** otherwise is the sentence for a failure of any other kind. */
export function explain(reason: string, otherwise: string): Problem {
  const none = /^No book matched ("(?:[^"\\]|\\.)*")/.exec(reason);
  if (none) return { text: `No book in the library matches “${unquote(none[1]!)}”.`, retry: false };

  const many = /^("(?:[^"\\]|\\.)*") matched \d+ books/.exec(reason);
  if (many) {
    // "  • Author — Title [B000000001]  (/directory)"
    const books = [...reason.matchAll(/^\s*• (.*?)(?:\s*\[[A-Z0-9]{10}\])?\s\s\(.*\)$/gm)].map((m) => m[1]!);
    const more = books.length - MAX_BOOKS;
    const list = books.slice(0, MAX_BOOKS).join("; ") + (more > 0 ? `; and ${more} more` : "");
    return { text: `“${unquote(many[1]!)}” fits more than one book, so ask for one of them${list && `: ${list}`}.`, retry: false };
  }

  // The show tools' own wording for this is already plain.
  if (/^(The search|Loading the \w+) took too long and was stopped\./.test(reason)) return { text: reason, retry: true };
  if (/took too long|timed out|timeout/i.test(reason)) return { text: "This took too long and was stopped.", retry: true };
  if (/unknown tool|not allowed|not permitted|denied|forbidden|unauthori[sz]ed/i.test(reason)) {
    return { text: "You don’t have access to this here.", retry: false };
  }
  if (/^That passage isn't there any more/.test(reason)) return { text: "The book’s text was rebuilt, so search for this passage again.", retry: false };
  if (/^(missing or invalid|unknown `|invalid arguments|say where to open|give either)/i.test(reason)) {
    return { text: "This can’t be shown the way it was asked for. Ask for it again in the chat.", retry: false };
  }
  return { text: otherwise, retry: true };
}

/** Reads a string quoted by Go's %q. */
function unquote(quoted: string): string {
  try {
    return String(JSON.parse(quoted));
  } catch {
    return quoted.slice(1, -1);
  }
}
