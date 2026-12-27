# views/

The pages of earmark's [MCP Apps](../docs/CONTRACT.md#222-mcp-apps): TypeScript
without a UI framework, built by Vite into one self-contained HTML file per app
in `internal/mcp/views/`, where Go embeds it. The built files are committed, so
`go build` never needs npm. Rebuild and commit them with every change here; the
Views workflow checks.

```bash
npm ci
npm run build    # typecheck, then build every <app>.html
npm test
```

To see changes without rebuilding Go:

```bash
npm run watch
# in the repo root, in another terminal:
MCP_VIEWS_DIR=internal/mcp/views MCP_HTTP_ADDR=:9876 ./earmark mcp --demo
```

## Layout

- `src/shared/`: what every app uses. `app.ts` connects to the host, applies its
  theme and shows the loading, slow, failed and cancelled states; `result.ts`
  reads tool results; `problem.ts` turns a tool's error into a sentence for a
  person; `ask.ts` is the button that writes to the chat; `dom.ts` builds
  elements; `base.css` has the tokens.
- `src/<app>/`: `model.ts` (data and wording, no DOM, tested), `main.ts` (what is
  drawn) and `style.css`.

To add an app: a `<app>.html` here, a `src/<app>/` that calls `startApp`, and an
entry in `apps` in `internal/mcp/apps.go`.

## Rules

- Text from a tool goes in as text, never as HTML.
- No viewport heights (`vh`, `dvh`): hosts size the frame to the content.
- Show less at first ("Show 5 more") instead of scrolling inside the app, and
  never set `overscroll-behavior`: it stops the chat around the app from
  scrolling. Aim for under 850 px; hosts allow 1000.
- No tool names, ids or error texts for the model in what a person reads.
- The colours are the chat's: `button.primary` for the main action, `--accent`
  for links and small marks.
- No forms, storage, cookies, pop-ups or network: strict hosts block them.
- Hide a control when the host lacks what it needs (`canCallTools`,
  `canSendMessage`).
