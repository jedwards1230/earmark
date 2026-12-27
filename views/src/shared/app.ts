/**
 * What every app shares: the connection to the host, its theme, and the states
 * before and instead of the content (loading, slow, failed, cancelled, nothing
 * usable). An app only says how to read its data and how to draw it.
 */
import {
  App,
  applyDocumentTheme,
  applyHostFonts,
  applyHostStyleVariables,
  type McpUiHostContext,
} from "@modelcontextprotocol/ext-apps";
import "./base.css";
import { el } from "./dom.ts";
import { explain } from "./problem.ts";
import { failure, outcome, type Outcome } from "./result.ts";

/** What a drawn app can do with the host. */
export interface Host {
  /** Calls one of the server's own tools. Never throws. */
  callTool(name: string, args: Record<string, unknown>): Promise<Outcome>;
  /** False when the host can't run tools for the app: hide what needs them. */
  readonly canCallTools: boolean;
  /** Puts a message from the user into the chat; false when it didn't go in. */
  sendMessage(text: string): Promise<boolean>;
  /** False when the host takes no messages from apps: hide the button. */
  readonly canSendMessage: boolean;
}

export interface AppDefinition<T> {
  name: string;
  /** The tool that opens the app; "Try again" calls it with the same input. */
  tool: string;
  /** What is happening, for the loading state. args is empty until known. */
  loading(args: Record<string, unknown>): string;
  /** One sentence for a failure explain() has no better one for. */
  failed: string;
  /** Reads the tool's structured content, undefined when it isn't usable. */
  parse(data: unknown): T | undefined;
  /** Fills root, which is empty. */
  draw(root: HTMLElement, data: T, host: Host): void;
}

/** A host ends an app's call at about 27 s; after this the answer isn't coming. */
const CALL_TIMEOUT_MS = 30_000;

export function startApp<T>(def: AppDefinition<T>): void {
  const root = document.getElementById("app")!;
  const app = new App({ name: `earmark ${def.name}`, version: "1.0.0" });
  let args: Record<string, unknown> | undefined;
  let slow: ReturnType<typeof setTimeout> | undefined;
  // Counts what was shown, so a retry's answer is dropped when something newer
  // is on screen; drawn does the same for the host's own result.
  let shown = 0;
  let drawn = false;

  const host: Host = {
    async callTool(name, toolArgs) {
      try {
        return outcome(await app.callServerTool({ name, arguments: toolArgs }, { timeout: CALL_TIMEOUT_MS }));
      } catch (err) {
        return failure(err);
      }
    },
    get canCallTools() {
      return app.getHostCapabilities()?.serverTools !== undefined;
    },
    async sendMessage(text) {
      try {
        return !(await app.sendMessage({ role: "user", content: [{ type: "text", text }] })).isError;
      } catch (err) {
        console.error("earmark: the host refused the message", err);
        return false;
      }
    },
    get canSendMessage() {
      return app.getHostCapabilities()?.message !== undefined;
    },
  };

  function show(...kids: Parameters<typeof el>[2][]): void {
    clearTimeout(slow);
    shown++;
    root.replaceChildren(el("div", { class: "state" }, ...kids));
  }

  function retry() {
    return (
      args !== undefined &&
      host.canCallTools &&
      el("div", { class: "row" }, el("button", { type: "button", onclick: run }, "Try again"))
    );
  }

  function showLoading(): void {
    show(el("p", { class: "muted", role: "status" }, def.loading(args ?? {})));
    slow = setTimeout(() => {
      root.firstElementChild?.append(el("p", { class: "muted" }, "This is taking longer than usual."), retry() || "");
    }, CALL_TIMEOUT_MS);
  }

  function showFailure(text: string, canRetry: boolean): void {
    show(el("p", { role: "alert" }, text), canRetry && retry());
  }

  function showOutcome(result: Outcome): void {
    if (!result.ok) {
      console.warn("earmark: the tool failed:", result.reason);
      const problem = explain(result.reason, def.failed);
      showFailure(problem.text, problem.retry);
      return;
    }
    const data = def.parse(result.data);
    if (data === undefined) {
      // An older server, or a gateway that dropped the structured content.
      if (result.text) show(el("pre", { tabindex: "0" }, result.text));
      else showFailure("The server sent nothing to show.", true);
      return;
    }
    clearTimeout(slow);
    shown++;
    drawn = true;
    root.replaceChildren();
    try {
      def.draw(root, data, host);
    } catch (err) {
      console.error("earmark: could not draw the result", err);
      showFailure("Something went wrong showing this.", false);
    }
  }

  async function run(): Promise<void> {
    showLoading();
    const mine = shown;
    const result = await host.callTool(def.tool, args ?? {});
    if (shown === mine) showOutcome(result);
  }

  // Every handler has to be in place before connect(): the host may send the
  // tool's input and result right after it.
  app.ontoolinput = (params) => {
    args = params.arguments ?? {};
    drawn = false;
    showLoading();
  };
  app.ontoolresult = (result) => {
    // A retry may have answered first: don't reset what the user is reading.
    if (!drawn) showOutcome(outcome(result));
  };
  app.ontoolcancelled = () => showFailure("This was stopped before it finished.", true);
  app.onhostcontextchanged = applyHostContext;
  app.onteardown = async () => ({});
  app.onerror = (err) => console.error("earmark: MCP Apps error", err);

  app.connect().then(
    () => applyHostContext(app.getHostContext()),
    (err: unknown) => {
      console.error("earmark: could not connect to the host", err);
      showFailure("Couldn’t connect to the chat app.", false);
    },
  );
}

function applyHostContext(ctx: McpUiHostContext | undefined): void {
  if (!ctx) return;
  try {
    if (ctx.theme) applyDocumentTheme(ctx.theme);
    if (ctx.styles?.variables) applyHostStyleVariables(ctx.styles.variables);
    if (ctx.styles?.css?.fonts) applyHostFonts(ctx.styles.css.fonts);
    const px = (name: string, value: number | undefined) => {
      if (value === undefined) document.documentElement.style.removeProperty(name);
      else document.documentElement.style.setProperty(name, `${value}px`);
    };
    for (const side of ["top", "right", "bottom", "left"] as const) {
      if (ctx.safeAreaInsets) px(`--safe-${side}`, ctx.safeAreaInsets[side]);
    }
    const room = ctx.containerDimensions;
    if (room) px("--host-height", "height" in room ? room.height : room.maxHeight);
  } catch (err) {
    // The theme is decoration: the content still has to show.
    console.error("earmark: could not apply the host theme", err);
  }
}
