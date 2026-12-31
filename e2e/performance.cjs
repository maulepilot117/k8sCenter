// Exercise the production entry on loopback. All API responses are synthetic.
const { chromium } = require("playwright");
const { spawn } = require("node:child_process");
const path = require("node:path");
const { once } = require("node:events");
const { createInterface } = require("node:readline");
const { setTimeout: delay } = require("node:timers/promises");
const limits = [
  ["/workloads/pods", 500000],
  ["/workloads/pods/demo/example", 700000],
  ["/", 1100000],
];

async function measure(browser, origin, route, budget) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  await page.route("**/*", (r) => {
    const url = new URL(r.request().url());
    if (url.origin !== origin) return r.abort();
    if (url.pathname.startsWith("/api/"))
      return r.fulfill({ status: 503, json: { error: "fixture" } });
    return r.continue();
  });
  page.on("response", (r) => {
    if (r.request().resourceType() === "script" && !r.ok())
      errors.push("script failed: " + r.status());
  });
  const res = await page.goto(origin + route, { waitUntil: "networkidle" });
  const bytes = await page.evaluate(() =>
    performance.getEntriesByType("resource")
      .filter((r) => new URL(r.name).pathname.endsWith(".js"))
      .reduce((n, r) => n + r.decodedBodySize, 0),
  );
  console.log(route, bytes, "decoded JS bytes, budget", budget);
  if (process.env.GITHUB_STEP_SUMMARY)
    require("node:fs").appendFileSync(process.env.GITHUB_STEP_SUMMARY,
      route + " • " + bytes + " decoded JS bytes, budget " + budget + "\n\n");
  await page.close();
  if (errors.length || !res.ok() || bytes < 100000 || bytes > budget)
    throw new Error(`Invalid route or JS budget exceeded on ${route}: ${errors.join(", ")}`);
}

async function run() {
  const server = spawn("bun", ["-e", `
    import { createServer } from "node:http";
    import { resolve } from "node:path";
    import { createStaticHandler } from "./server/static.ts";
    import { createRequestListener } from "./server/dispatch.ts";
    import { handler } from "./dist/server/entry.mjs";
    const app = createServer(createRequestListener({
      astroHandler: handler, serveStatic: createStaticHandler(resolve("dist/client"), true)
    }));
    app.listen(0, "127.0.0.1", () => console.log("READY " + app.address().port));
  `], { cwd: path.join(__dirname, "../frontend"), stdio: ["ignore","pipe","inherit"], windowsHide:true });
  let browser;
  try {
    const lines = createInterface({input: server.stdout});
    const origin = await Promise.race([
      (async () => {
        for await (const line of lines) {
          if (/^READY \d+$/.test(line)) return "http://127.0.0.1:" + line.slice(6);
        }
        throw new Error("SSR startup failed");
      })(),
      delay(30000, null, {ref:false}).then(() => { throw new Error("SSR startup timed out"); }),
      once(server, "error").then(([error]) => { throw error; }),
    ]);
    browser = await chromium.launch();
    for (const [route, budget] of limits) await measure(browser, origin, route, budget);
  } finally {
    server.kill();
    await browser?.close();
  }
}
run().catch((err) => { console.error(err); process.exitCode = 1; });
