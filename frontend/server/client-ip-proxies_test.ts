import { afterEach, expect, spyOn, test } from "bun:test";
import { createServer, type Server } from "node:http";
import {
  isTrustedProxy,
  refreshClientIpProxies,
  setClientIpProxies,
  startClientIpProxyRefresh,
} from "./client-ip-proxies.ts";

afterEach(() => setClientIpProxies([]));

test("without a list, any private hop is trusted", () => {
  expect(isTrustedProxy("10.0.0.4")).toBe(true);
  expect(isTrustedProxy("203.0.113.5")).toBe(false);
});

test("a list trusts exactly its ranges, IPv4, mapped IPv4 and IPv6", () => {
  setClientIpProxies(["10.42.5.0/24", "fd00:1::/64"]);
  expect(isTrustedProxy("10.42.5.200")).toBe(true);
  expect(isTrustedProxy("::ffff:10.42.5.200")).toBe(true);
  expect(isTrustedProxy("fd00:1::9")).toBe(true);
  expect(isTrustedProxy("10.42.6.1")).toBe(false);
  expect(isTrustedProxy("fd00:2::9")).toBe(false);
  // Clearing the list restores the default.
  setClientIpProxies([]);
  expect(isTrustedProxy("10.42.6.1")).toBe(true);
});

function backend(
  status: number,
  body: unknown,
): Promise<{ url: string; close: () => void }> {
  return new Promise((resolve) => {
    const server: Server = createServer((req, res) => {
      if (req.url !== "/api/v1/internal/client-ip-proxies") {
        res.statusCode = 500;
        res.end();
        return;
      }
      res.statusCode = status;
      res.setHeader("Content-Type", "application/json");
      res.end(JSON.stringify(body));
    });
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address() as { port: number };
      resolve({ url: `http://127.0.0.1:${port}`, close: () => server.close() });
    });
  });
}

test("the refresh adopts the backend's list and keeps it when a fetch fails", async () => {
  const ok = await backend(200, { data: { cidrs: ["10.42.5.0/24"] } });
  await refreshClientIpProxies(ok.url);
  ok.close();
  expect(isTrustedProxy("10.0.0.4")).toBe(false);

  const failing = await backend(503, { error: { code: 503 } });
  await refreshClientIpProxies(failing.url);
  failing.close();
  expect(isTrustedProxy("10.0.0.4")).toBe(false);
  expect(isTrustedProxy("10.42.5.1")).toBe(true);

  await refreshClientIpProxies("http://127.0.0.1:1");
  expect(isTrustedProxy("10.42.5.1")).toBe(true);
});

/** A backend that refuses the first `failures` fetches, then serves a list. */
function flakyBackend(
  failures: number,
): Promise<{ url: string; close: () => void }> {
  let seen = 0;
  return new Promise((resolve) => {
    const server: Server = createServer((_req, res) => {
      res.setHeader("Content-Type", "application/json");
      if (seen++ < failures) {
        res.statusCode = 404;
        res.end("{}");
        return;
      }
      res.end(JSON.stringify({ data: { cidrs: ["10.42.5.0/24"] } }));
    });
    server.listen(0, "127.0.0.1", () => {
      const { port } = server.address() as { port: number };
      resolve({ url: `http://127.0.0.1:${port}`, close: () => server.close() });
    });
  });
}

test("a pod not yet known to the backend retries quickly until the list arrives", async () => {
  const flaky = await flakyBackend(2);
  const stop = startClientIpProxyRefresh({
    backendUrl: flaky.url,
    intervalMs: 60_000,
    firstRetryMs: 20,
  });
  try {
    const deadline = Date.now() + 2_000;
    while (isTrustedProxy("10.0.0.4") && Date.now() < deadline) {
      await Bun.sleep(10);
    }
    expect(isTrustedProxy("10.0.0.4")).toBe(false);
    expect(isTrustedProxy("10.42.5.1")).toBe(true);
  } finally {
    stop();
    flaky.close();
  }
});

test("a failing fetch is logged once, and its recovery once", async () => {
  const warn = spyOn(console, "warn").mockImplementation(() => {});
  const info = spyOn(console, "info").mockImplementation(() => {});
  try {
    const flaky = await flakyBackend(2);
    await refreshClientIpProxies(flaky.url);
    await refreshClientIpProxies(flaky.url);
    expect(warn).toHaveBeenCalledTimes(1);
    expect(String(warn.mock.calls[0]?.[0])).toContain("404");
    expect(await refreshClientIpProxies(flaky.url)).toBe(true);
    await refreshClientIpProxies(flaky.url);
    flaky.close();
    expect(info).toHaveBeenCalledTimes(1);
  } finally {
    warn.mockRestore();
    info.mockRestore();
  }
});
