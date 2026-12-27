/** Reading tool results. No DOM and no SDK runtime, so the tests can use it. */
import type { CallToolResult } from "@modelcontextprotocol/client";

/** What a tool call came to: its structured content and text, or a reason. */
export type Outcome =
  | { ok: true; data: unknown; text: string }
  | { ok: false; reason: string };

/** Longest error text worth showing. */
const MAX_REASON = 300;

export function outcome(result: Pick<CallToolResult, "content" | "structuredContent" | "isError">): Outcome {
  const text = (result.content ?? [])
    .flatMap((c) => (c.type === "text" ? [c.text] : []))
    .join("\n")
    .trim();
  if (result.isError) return { ok: false, reason: shorten(text) };
  return { ok: true, data: result.structuredContent, text };
}

export function failure(err: unknown): Outcome {
  return { ok: false, reason: shorten(err instanceof Error ? err.message : String(err)) };
}

/** Cuts text at a word near max and marks the cut. */
export function shorten(text: string, max = MAX_REASON): string {
  if (text.length <= max) return text;
  const cut = text.slice(0, max);
  const space = cut.lastIndexOf(" ");
  return cut.slice(0, space > max / 2 ? space : max).trimEnd() + "…";
}

export function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

/** v when it is a non-empty string. */
export function str(v: unknown): string | undefined {
  return typeof v === "string" && v !== "" ? v : undefined;
}
