import { fileURLToPath } from "node:url";
import node from "@astrojs/node";
import react from "@astrojs/react";
import tailwindcss from "@tailwindcss/vite";
import { defineConfig } from "astro/config";
import { bunServerDevPlugin } from "./server/dev-plugin.ts";

// Resolve against the config, including when Docker builds under /app.
// Keep wizard styles separate so auth pages can load them independently.
const sharedHelpers = new Set(
  ["format", "fuzzy-search", "status-colors", "timeAgo", "uuid"].map((name) =>
    fileURLToPath(new URL(`./lib/${name}.ts`, import.meta.url)).replaceAll(
      "\\",
      "/",
    ),
  ),
);

// U3 stands up the toolchain only -- the outer Bun server that actually
// mounts this adapter's middleware-mode handler is U5's job (KTD2), and the
// pages under src/pages are ported route-by-route in U7 through U9. Until
// then this config exists so `astro check` (part of `bun run check`, see
// package.json) and `astro build` have a valid project to run against.
export default defineConfig({
  // Middleware mode exports a Node-style (req, res) handler instead of
  // running its own listener, so the application's own server (KD5/KTD2)
  // owns the socket and can also own WebSocket upgrades and security
  // headers on every response (KTD3). Astro's own CSP feature stays off
  // for the same reason -- see frontend/main.ts today, ported in U5/U7.
  output: "server",
  // 5173 rather than Astro's own 4321 default. That is the port `make
  // dev-frontend` has always served on, the one CLAUDE.md documents, and the
  // one Playwright's local (non-CI) webServer entry expects. The migration is
  // meant to be invisible to anyone running the app, and a moved dev URL is
  // the most visible thing there is.
  server: { port: 5173 },
  adapter: node({ mode: "middleware" }),
  integrations: [react()],
  vite: {
    // Small leaf helpers shared by both the dashboard and resource pages.
    // Only group client modules without runtime imports. Transitive
    // imports could pull React or shared stores into this chunk.
    environments: {
      client: {
        build: {
          rolldownOptions: {
            output: {
              codeSplitting: {
                groups: [
                  // Auth pages use both the hooks and basic controls, but do
                  // not need DeferredPanel. Let it split independently while
                  // keeping the remaining React leaves in one request.
                  {
                    name: "view-base",
                    test: (id) =>
                      /[/\\]src[/\\]lib[/\\](use-latest|use-signal-value|use-is-client|has-dom|is-browser)\.ts$/.test(
                        id,
                      ) ||
                      /[/\\]components[/\\]ui[/\\](Button|Alert|Spinner)\.tsx$/.test(
                        id,
                      ),
                  },
                  {
                    name: "shared-helpers",
                    test: (id) => sharedHelpers.has(id.replaceAll("\\", "/")),
                  },
                ],
              },
            },
          },
        },
      },
    },
    // U5: wires the same headers/malformed-guard/ws-proxy dispatch used by
    // the built server (frontend/server/prod.ts) into `astro dev`'s own
    // Vite dev server, so dev and prod never diverge on /ws again (R18).
    // See frontend/server/dev-plugin.ts for why this is a Vite plugin
    // rather than a second outer server.
    plugins: [tailwindcss(), bunServerDevPlugin()],
    resolve: {
      // The failure mode this guards against is not Astro but two resolved
      // copies of an identity-checked package. Two copies of React break
      // hooks ("Invalid hook call") and context, so each must dedupe to one
      // copy.
      //
      // U14: the same failure mode, one dependency family over. Vite's dev
      // optimizer was pre-bundling @codemirror/state into two separate
      // copies -- one under the named `@codemirror_state.js` dep chunk, a
      // second inlined into an anonymous `dist-*.js` chunk pulled in
      // through @codemirror/language's own dependency graph. CodeMirror's
      // `Facet`/`Extension` values are identity-checked (not duck-typed),
      // so `EditorState.create()` in CodeMirrorEditor.tsx threw "Unrecognized
      // extension value in extension set" for every extension built from
      // the copy `EditorState.create` itself didn't come from -- a real,
      // browser-only failure invisible to `astro check`/`astro build`/
      // `bun test`, caught only by loading the U9 harness in an actual
      // browser. Dedupe the whole @codemirror/* family so every package
      // shares one resolved copy of @codemirror/state's Facet identities.
      dedupe: [
        "react",
        "react-dom",
        "@codemirror/state",
        "@codemirror/view",
        "@codemirror/commands",
        "@codemirror/language",
        "@codemirror/lang-yaml",
        "@codemirror/search",
        "@lezer/highlight",
      ],
    },
  },
});
