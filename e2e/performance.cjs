// Exercise the production entry on loopback. All API responses are synthetic.
const { spawn } = require("node:child_process");
const path = require("node:path");
// Archived profiles can run outside a checkout using an explicit e2e
// package directory and a built frontend. CI keeps the local defaults.
const e2e = path.resolve(process.env.KUBECENTER_PERF_E2E || __dirname);
const { chromium } = require(require.resolve("playwright", { paths: [e2e] }));
const { once } = require("node:events");
const { createInterface } = require("node:readline");
const { setTimeout: delay } = require("node:timers/promises");
// Each row caps decoded bytes, encoded response bodies and request count.
// The four backup views must also leave editor code off the critical path.
const authLimits = [
  ["/auth/callback", 255000, 83000, 19],
  ["/enroll", 252000, 81000, 18],
  ["/login", 261000, 85000, 23],
  ["/setup", 255000, 83500, 22],
  ["/passkey-required", 269000, 90300, 25],
];
const networkingRoutes = [
  "/networking",
  "/networking/cilium-policies",
  "/networking/cni",
  "/networking/endpointslices",
  "/networking/flows",
  "/networking/ingresses",
  "/networking/networkpolicies",
  "/networking/services",
];
const editorRoutes = ["/tools/yaml-apply", "/helm/install"];
const limits = [
  ["/tools/yaml-apply", 975000, 310000, 73],
  ["/helm/install", 785000, 247000, 57],
  ...networkingRoutes.map((route) => [route, 665000, 212000, 83]),
  ["/workloads/pods", 500000, 175000, 69],
  ["/workloads/deployments/demo/example", 530000, 170000, 72],
  ["/workloads/pods/demo/example", 575000, 185000, 82],
  ["/", 560000, 185000, 83],
  ["/security/compliance", 460000, 155000, 75],
  ["/external-secrets/dashboard", 460000, 155000, 72],
  ...[
    "/backup",
    "/backup/backups",
    "/backup/restores",
    "/backup/schedules",
  ].map((route) => [route, 560000, 205000, 96]),
  ...[
    "/ai",
    "/ai/approvals",
    "/ai/operations",
    "/ai/monitors",
    "/ai/workflows",
    "/ai/investigations",
  ].map((route) => [route, 495000, 173000, 68]),
  ["/settings/ai", 650000, 220000, 73],
  ["/settings/ai-preferences", 650000, 220000, 73],
  ...authLimits,
  ["/settings/audit", 540000, 185000, 82],
  ["/notifications", 430000, 152000, 64],
];

function checkRoute(route, sample, decoded, encoded, requests) {
  if (
    sample.decoded < 100000 ||
    sample.encoded <= 0 ||
    sample.requests < 1 ||
    sample.decoded > decoded ||
    sample.encoded > encoded ||
    sample.requests > requests ||
    (sample.editor && !editorRoutes.includes(route)) ||
    sample.invalid
  ) {
    throw new Error(
      "Invalid route or JS budget exceeded on " +
        route +
        ": " +
        JSON.stringify(sample),
    );
  }
}

function trackScriptFailures(page, errors) {
  page.on("response", (r) => {
    if (r.request().resourceType() === "script" && !r.ok())
      errors.push("script failed: " + r.status());
  });
  page.on("requestfailed", (r) => {
    if (r.resourceType() === "script") errors.push("script unavailable");
  });
}

async function measure(browser, origin, route, decoded, encoded, requests) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  const errors = [];
  trackScriptFailures(page, errors);
  // Small repeated downloads can fit inside the byte and request budgets.
  // Count successful responses independently of resource timing entries.
  if (authLimits.some(([name]) => name === route)) {
    const seen = new Set();
    page.on("response", (response) => {
      const url = new URL(response.url());
      if (!response.ok() || url.origin !== origin || !url.pathname.endsWith(".js"))
        return;
      if (seen.has(url.href)) errors.push("duplicate script: " + url.pathname);
      seen.add(url.href);
    });
  }
  page.on("pageerror", (error) => errors.push(error.message));
  await page.routeWebSocket("**/*", () => {});
  await page.route("**/*", (r) => {
    const url = new URL(r.request().url());
    if (url.origin !== origin) return r.abort();
    if (url.pathname.startsWith("/api/"))
      return r.fulfill({ status: 503, json: { error: "fixture" } });
    return r.continue();
  });
  try {
    await page.addInitScript(() =>
      performance.setResourceTimingBufferSize(2000),
    );
    const res = await page.goto(origin + route, { waitUntil: "networkidle" });
    const sample = await page.evaluate(() => {
      const scripts = performance
        .getEntriesByType("resource")
        .filter((r) => new URL(r.name).pathname.endsWith(".js"));
      return {
        decoded: scripts.reduce((n, r) => n + r.decodedBodySize, 0),
        encoded: scripts.reduce((n, r) => n + r.encodedBodySize, 0),
        requests: scripts.length,
        editor: scripts.some((r) =>
          new URL(r.name).pathname.includes("/CodeMirrorEditor."),
        ),
        invalid: scripts.some((r) => !r.decodedBodySize || !r.encodedBodySize),
      };
    });
    const report =
      route +
      " • JS decoded " +
      sample.decoded +
      "/" +
      decoded +
      ", encoded " +
      sample.encoded +
      "/" +
      encoded +
      ", requests " +
      sample.requests +
      "/" +
      requests;
    console.log(report);
    if (process.env.GITHUB_STEP_SUMMARY)
      require("node:fs").appendFileSync(
        process.env.GITHUB_STEP_SUMMARY,
        report + "\n\n",
      );
    if (errors.length || !res.ok() || new URL(page.url()).pathname !== route)
      throw new Error("Invalid route " + route + ": " + errors.join(", "));
    checkRoute(route, sample, decoded, encoded, requests);
  } finally {
    await page.close();
  }
}
// Production bundle, synthetic user and loopback-only traffic. No real API
// requests or session material. Require the row to change after keyboard input.
async function interaction(browser, origin, route, latency = 0) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  const errors = [];
  trackScriptFailures(page, errors);
  page.on("pageerror", (error) => errors.push(error.message));
  page.setDefaultTimeout(8000);
  if (latency) {
    const session = await page.context().newCDPSession(page);
    await session.send("Network.enable");
    await session.send("Network.emulateNetworkConditions", {
      offline: false,
      latency,
      downloadThroughput: 2_000_000,
      uploadThroughput: 1_000_000,
    });
  }
  const deployment = route === "/workloads/deployments/demo/example";
  if (deployment) {
    const session = await page.context().newCDPSession(page);
    await session.send("Emulation.setCPUThrottlingRate", { rate: 4 });
  }
  const user = {
    id: "fixture",
    username: "fixture",
    provider: "local",
    roles: ["admin"],
    kubernetesUsername: "fixture",
    kubernetesGroups: [],
  };
  const claims = { sub: user.id, provider: user.provider, sid: "fixture" };
  const accessToken =
    "fixture." +
    Buffer.from(JSON.stringify(claims)).toString("base64url") +
    ".test";
  const requests = [];
  let feed;
  await page.routeWebSocket("**/*", (ws) => {
    let authenticated = false;
    ws.onMessage((raw) => {
      const msg = JSON.parse(raw);
      if (msg.type === "auth" && msg.token === accessToken) {
        authenticated = true;
        ws.send(JSON.stringify({ type: "auth_ok" }));
      }
      if (authenticated && msg.type === "subscribe" && msg.id === "notif-feed")
        feed = ws;
    });
  });
  await page.route("**/*", (r) => {
    const url = new URL(r.request().url());
    if (url.origin !== origin) return r.abort();
    if (!url.pathname.startsWith("/api/")) return r.continue();
    const data = (value, metadata) =>
      r.fulfill({ json: { data: value, metadata } });
    const endpoint = url.pathname.slice(7);
    if (endpoint === "/auth/refresh")
      return data({ accessToken, expiresIn: 3600 });
    if (endpoint === "/auth/me")
      return data({ user, rbac: { clusterScoped: {}, namespaces: {} } });
    if (endpoint === "/notifications/unread-count") return data({ count: 0 });
    if (endpoint === "/resources/deployments/demo/example")
      return data({
        apiVersion: "apps/v1",
        kind: "Deployment",
        metadata: {
          name: "example",
          namespace: "demo",
          uid: "deployment",
          resourceVersion: "235",
        },
        spec: { replicas: 1, selector: { matchLabels: { app: "example" } } },
        status: { readyReplicas: 1, replicas: 1 },
      });
    if (endpoint === "/resources/pods/demo/example")
      return data({
        apiVersion: "v1",
        kind: "Pod",
        metadata: {
          name: "example",
          namespace: "demo",
          uid: "example",
          resourceVersion: "234",
          managedFields: [{ manager: "hidden-manager" }],
        },
        spec: { containers: [{ name: "app", image: "example" }] },
        status: { phase: "Running" },
      });
    if (
      endpoint === "/audit/logs" ||
      (endpoint === "/notifications" && url.searchParams.get("limit") === "25")
    ) {
      const headers = r.request().headers();
      if (headers.authorization !== "Bearer " + accessToken)
        return r.fulfill({ status: 401, json: { error: { code: 401 } } });
      if (headers["x-cluster-id"] !== "local")
        errors.push("Unexpected cluster");
      const q = url.searchParams;
      const cursor = q.get("cursor");
      if (
        q.has("offset") ||
        q.has("page") ||
        !["start", "next"].includes(cursor)
      )
        errors.push("Expected cursor paging");
      const second = cursor === "next";
      requests.push(cursor);
      const label = second ? "row-two" : "row-one";
      const stamp = "2026-01-01T00:00:00Z";
      const audit = endpoint === "/audit/logs";
      const rows = Array.from({ length: audit ? 50 : 25 }, (_, i) =>
        audit
          ? {
              timestamp: stamp,
              user: label,
              action: "create",
              resourceKind: "pod",
              resourceName: "pod-" + i,
              result: "success",
              detail: "",
            }
          : {
              id: String(i),
              source: "alert",
              severity: "info",
              title: label,
              message: "test",
              createdAt: stamp,
            },
      );
      return data(rows, { continue: second ? "" : "next" });
    }
    return data([]);
  });
  // A font host must not block app hydration. Keep the CSS pending until
  // the deployment has hydrated, then confirm the late sheet applies.
  let releaseFont;
  if (deployment) {
    const pending = new Promise((resolve) => { releaseFont = resolve; });
    await page.route("https://fonts.googleapis.com/**", async (request) => {
      await pending;
      await request.fulfill({
        contentType: "text/css",
        body: ":root { --fixture-font: ready; }",
      });
    });
  }
  try {
    const opened = performance.now();
    await page.goto(origin + route, { waitUntil: "domcontentloaded" });
    if (deployment) {
      await page.getByText("Overview", { exact: true }).first().waitFor();
      await page.waitForFunction(() =>
        !document.querySelector('astro-island[client="load"][ssr]'),
      );
      releaseFont();
      await page.waitForFunction(() =>
        getComputedStyle(document.documentElement)
          .getPropertyValue("--fixture-font").trim() === "ready",
      );
      await page.waitForLoadState("networkidle");
      const started = performance.now();
      await page.keyboard.press("Control+k");
      const search = page.locator('[aria-label="Command palette"] input:focus');
      await search.waitFor();
      await page.keyboard.type("Deployments");
      await page.locator("#cmd-results").getByText("Deployments", { exact: true }).first().waitFor();
      const elapsed = Math.round(performance.now() - started);
      console.log(route, "shortcut to results ms", elapsed);
      if (elapsed > 2000)
        throw new Error("Palette input budget exceeded on " + route);
      await page.keyboard.press("Escape");
      await search.waitFor({ state: "hidden" });
      await page.evaluate(() => dispatchEvent(new Event("open-command-palette")));
      await search.waitFor();
      await page.keyboard.type("Deployments");
      await page.keyboard.press("Enter");
      await page.waitForURL(origin + "/workloads/deployments");
    } else if (route === "/tools/yaml-apply") {
      const editor = page.locator(".cm-content[contenteditable=true]").first();
      await editor.waitFor();
      await editor.focus();
      await page.keyboard.type("kind: Pod");
      await editor.filter({ hasText: "kind: Pod" }).waitFor();
      const elapsed = Math.round(performance.now() - opened);
      console.log(route, "first edit ms", elapsed, "latency ms", latency);
      if (elapsed > 5000)
        throw new Error("YAML editor readiness budget exceeded");
    } else if (route === "/workloads/pods/demo/example") {
      const tab = page.getByRole("tab", { name: "YAML", exact: true });
      const manifest = page.locator(".cm-content").filter({ hasText: "kind: Pod" }).first();
      await tab.waitFor();
      const start = performance.now();
      // The SSR tab is visible before React can handle a click. Charge
      // hydration to the same first-view budget and click exactly once.
      await tab.locator("xpath=ancestor::astro-island[1][@ssr]").waitFor({
        state: "detached",
      });
      await tab.click();
      await manifest.waitFor();
      const elapsed = Math.round(performance.now() - start);
      console.log(route, "first YAML view ms", elapsed);
      if (elapsed > 5000 || (await manifest.innerText()).includes("hidden-manager"))
        throw new Error("Detail YAML was slow or included managed fields");
      await page.getByText("Overview", { exact: true }).first().click();
      await manifest.waitFor({ state: "hidden" });
      await tab.click();
      await manifest.waitFor();
      await page.getByTitle("Edit YAML", { exact: true }).click();
      await page.locator(".cm-content[contenteditable=true]").filter({ hasText: "kind: Pod" }).first().waitFor();
    } else {
      await page.getByText("row-one", { exact: true }).first().waitFor();
      await page.waitForLoadState("networkidle");
      if (requests.at(-1) !== "start")
        throw new Error("Missing initial cursor on " + route);
      for (const [button, label] of [
        ["Next", "row-two"],
        ["Previous", "row-one"],
      ]) {
        const target = page.getByRole("button", { name: button, exact: true });
        await target.focus();
        const previousCount = requests.length;
        const start = performance.now();
        await page.keyboard.press("Enter");
        await page.getByText(label, { exact: true }).first().waitFor();
        const ms = Math.round(performance.now() - start);
        const last = requests.at(-1);
        console.log(route, button, ms, "ms");
        if (
          ms > 1500 ||
          requests.length !== previousCount + 1 ||
          last !== (button === "Next" ? "next" : "start")
        )
          throw new Error("Paging budget or scope failed on " + route);
      }
    }
    if (route === "/notifications") {
      if (!feed) throw new Error("Missing feed subscription");
      const initial = requests.length;
      for (let i = 0; i < 100; i++)
        feed.send(
          JSON.stringify({
            type: "event",
            id: "notif-feed",
            eventType: "ADDED",
            object: {},
          }),
        );
      await page.waitForTimeout(3000);
      if (requests.length !== initial + 1 || requests.at(-1) !== "start")
        throw new Error("Expected one debounced feed refresh");
      console.log("100 watch updates • one refresh");
    }
    if (errors.length) throw new Error(errors.join(", "));
  } finally {
    releaseFont?.();
    await page.close();
  }
}

// Playwright's HTTP routing disables Chromium's cache. Use a separate
// context with a loopback-only proxy bypass and server-side API fixtures.
async function warmNavigation(browser, origin, routes) {
  const page = await browser.newPage({
    serviceWorkers: "block",
    proxy: { server: "http://127.0.0.1:1", bypass: "127.0.0.1" },
  });
  const errors = [];
  trackScriptFailures(page, errors);
  page.on("pageerror", (e) => errors.push(e.message));
  await page.routeWebSocket("**/*", () => {});
  try {
    for (const [index, route] of routes.entries()) {
      const res = await page.goto(origin + route, { waitUntil: "networkidle" });
      if (!res.ok() || new URL(page.url()).pathname !== route)
        throw new Error("Warm navigation failed");
      if (index === 0) continue;
      const warm = await page.evaluate(() => {
        const scripts = performance
          .getEntriesByType("resource")
          .filter((r) => new URL(r.name).pathname.endsWith(".js"));
        return {
          bytes: scripts.reduce((n, r) => n + r.transferSize, 0),
          total: scripts.length,
          cached: scripts.filter(
            (r) => r.transferSize === 0 && r.decodedBodySize > 0,
          ).length,
        };
      });
      console.log("Warm navigation", route, warm);
      if (
        errors.length ||
        !warm.cached ||
        warm.cached < warm.total * 0.8 ||
        warm.bytes > 50000
      )
        throw new Error("Warm JS cache budget failed: " + errors.join(", "));
    }
  } finally {
    await page.close();
  }
}
async function run() {
  const server = spawn(
    "bun",
    [
      "-e",
      `
    import { createServer } from "node:http";
    import { resolve } from "node:path";
    import { createStaticHandler } from "./server/static.ts";
    import { createRequestListener } from "./server/dispatch.ts";
    import { handler } from "./dist/server/entry.mjs";
    const listener = createRequestListener({
      astroHandler: handler, serveStatic: createStaticHandler(resolve("dist/client"), true)
    });
    const app = createServer((req,res) => {
      if (req.url.startsWith("/api/")) {
        res.writeHead(503, {"Content-Type":"application/json"});
        res.end(JSON.stringify({error:"fixture"}));
        return;
      }
      return listener(req,res);
    });
    app.listen(0, "127.0.0.1", () => console.log("READY " + app.address().port));
  `,
    ],
    {
      cwd: path.resolve(
        process.env.KUBECENTER_PERF_FRONTEND ||
          path.join(__dirname, "../frontend"),
      ),
      stdio: ["ignore", "pipe", "inherit"],
      windowsHide: true,
    },
  );
  let browser;
  try {
    const lines = createInterface({ input: server.stdout });
    const origin = await Promise.race([
      (async () => {
        for await (const line of lines) {
          if (/^READY \d+$/.test(line))
            return "http://127.0.0.1:" + line.slice(6);
        }
        throw new Error("SSR startup failed");
      })(),
      delay(30000, null, { ref: false }).then(() => {
        throw new Error("SSR startup timed out");
      }),
      once(server, "error").then(([error]) => {
        throw error;
      }),
    ]);
    browser = await chromium.launch();
    for (const entry of limits) await measure(browser, origin, ...entry);
    await warmNavigation(browser, origin, ["/backup", "/backup/backups"]);
    await warmNavigation(browser, origin, [...networkingRoutes, networkingRoutes[0]]);
    for (const route of editorRoutes)
      await warmNavigation(browser, origin, [route, route]);
    await interaction(browser, origin, "/tools/yaml-apply", 50);
    for (const path of [
      "/workloads/deployments/demo/example",
      "/tools/yaml-apply",
      "/workloads/pods/demo/example",
      "/notifications",
      "/settings/audit",
    ]) {
      await interaction(browser, origin, path);
    }
  } finally {
    server.kill();
    await browser?.close();
  }
}
run().catch((err) => {
  console.error(err);
  process.exitCode = 1;
});
