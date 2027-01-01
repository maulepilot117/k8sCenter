// Run with Bun against a frontend source tree. See PERFORMANCE.md.
import { createRequire } from "node:module";
import { resolve } from "node:path";

const frontend = resolve(
  process.env.KUBECENTER_PERF_FRONTEND ||
    resolve(import.meta.dir, "../frontend"),
);
const e2e = resolve(process.env.KUBECENTER_PERF_E2E || import.meta.dir);
const require = createRequire(resolve(e2e, "package.json"));
const { chromium } = require("playwright");
const profile = process.argv[2] ?? "current";
if (!["current", "pre-windowing"].includes(profile))
  throw Error("Unknown table profile");

const entry = resolve(frontend, "src/islands/ResourceTable.tsx");
const bundle = await Bun.build({
  entrypoints: [entry],
  root: frontend,
  target: "browser",
  format: "iife",
  define: { "process.env.NODE_ENV": '"production"' },
  plugins: [
    {
      name: "synthetic-table",
      setup(build) {
        build.onLoad({ filter: /ResourceTable\.tsx$/ }, async ({ path }) => {
          if (path !== entry) return;
          const source = await Bun.file(path).text();
          return {
            loader: "tsx",
            contents:
              source +
              `
          import {createRoot} from "react-dom/client";
          import {setAccessToken} from "@/lib/api.ts";
          setAccessToken("fixture");
          createRoot(document.body).render(<ResourceTableIsland kind="deployments" title="Deployments"/>);
        `,
          };
        });
      },
    },
  ],
});
if (!bundle.success)
  throw new AggregateError(bundle.logs, "Table fixture build failed");

const browser = await chromium.launch();
try {
  const page = await browser.newPage({ serviceWorkers: "block" });
  const errors = [];
  page.on("pageerror", (error) => errors.push(error));
  page.setDefaultTimeout(15000);
  await page.route("**/*", (route) =>
    route.fulfill({ contentType: "text/html", body: "<body></body>" }),
  );
  await page.goto("http://127.0.0.1/");
  await page.evaluate(() => {
    const items = Array.from({ length: 10000 }, (_, i) => ({
      metadata: {
        name: "App-" + String(i).padStart(5, "0"),
        namespace: "Shop",
        uid: String(i),
        creationTimestamp: "2026-01-02T00:00:00Z",
      },
      spec: { replicas: 2 },
      status: { readyReplicas: 1 },
    }));
    window.fetch = async (url) =>
      Response.json({ data: String(url).includes("/resources/") ? items : [] });
    window.WebSocket = class {
      static OPEN = 1;
      readyState = 1;
      constructor() {
        window.replaceRow = () =>
          this.onmessage({
            data: JSON.stringify({
              type: "event",
              id: "deployments-all",
              eventType: "MODIFIED",
              object: {
                ...items[1],
                metadata: { ...items[1].metadata, name: "App-Replaced" },
              },
            }),
          });
        setTimeout(() => this.onopen(), 1);
      }
      send(data) {
        if (JSON.parse(data).type === "auth")
          this.onmessage({ data: '{"type":"auth_ok"}' });
      }
      close() {}
    };
  });
  await page.addScriptTag({ content: await bundle.outputs[0].text() });
  await page.locator("button[title=Actions]").first().waitFor();
  await page.evaluate(() => {
    const lower = String.prototype.toLowerCase;
    window.fields = 0;
    String.prototype.toLowerCase = function () {
      if (this.startsWith("App-") || String(this) === "Shop") window.fields++;
      return lower.call(this);
    };
  });
  const search = page.locator("[data-search-input]");
  for (const text of [
    "a",
    "aP",
    "apP",
    "APP-",
    "apP-0",
    "APP-09",
    "apP-099",
    "App-0999",
    "App-09999",
  ]) {
    await search.fill(text);
    await page.evaluate(
      () =>
        new Promise((r) =>
          requestAnimationFrame(() => requestAnimationFrame(r)),
        ),
    );
  }
  const expectSingleResult = async (name) => {
    await page.waitForFunction((expected) => {
      const rows = document.querySelectorAll("[role=row]");
      return rows.length === 2 && rows[1].textContent.includes(expected);
    }, name);
    await page.getByText(name, { exact: true }).first().waitFor();
  };
  await expectSingleResult("App-09999");
  const counters = await page.evaluate(() => ({
    fields: window.fields,
    matched: document.querySelectorAll("[role=row]").length,
  }));
  if (counters.matched !== 2) throw Error("Expected one result and the header");
  // A lowercase query first could satisfy the assertion before this
  // mixed-case namespace search has actually been processed.
  await search.fill("ShOp");
  if (profile === "current") {
    await page.locator('[aria-rowcount="10001"]').waitFor();
  } else {
    await page.waitForFunction(
      () => document.querySelectorAll("[role=row]").length === 10001,
    );
  }
  await page.evaluate(() => window.replaceRow());
  await search.fill("RePlaCed");
  await expectSingleResult("App-Replaced");
  if (errors.length) throw new AggregateError(errors, "Browser fixture errors");
  console.log(
    JSON.stringify({
      profile: "table-v1/" + profile,
      playwright: require("playwright/package.json").version,
      chromium: browser.version(),
      bun: Bun.version,
      ...counters,
    }),
  );
} finally {
  await browser.close();
}
