// Builds every app: each views/<app>.html becomes one self-contained file in
// the Go package that embeds it. `--watch` rebuilds on change.
import { readdirSync } from "node:fs";
import path from "node:path";
import { build } from "vite";
import { viteSingleFile } from "vite-plugin-singlefile";

const here = import.meta.dirname;
const watch = process.argv.includes("--watch");

for (const page of readdirSync(here).filter((f) => f.endsWith(".html"))) {
  // One build per page: a build with several inputs would split the shared code
  // into chunks, which can't be inlined into each page.
  await build({
    root: here,
    configFile: false,
    logLevel: "warn",
    plugins: [viteSingleFile()],
    build: {
      target: "es2022",
      // New enough for light-dark(). For older targets it is rewritten to follow
      // the system's theme, which is wrong when the host uses the other one.
      cssTarget: ["chrome123", "firefox120", "safari17.5"],
      outDir: path.join(here, "../internal/mcp/views"),
      emptyOutDir: false, // views.go lives there too
      rolldownOptions: { input: path.join(here, page) },
      watch: watch ? {} : null,
    },
  });
  console.log(`built ${page}`);
}
