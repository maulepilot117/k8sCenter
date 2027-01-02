import { afterEach, expect, test } from "bun:test";
import type {
  IncomingHttpHeaders,
  IncomingMessage,
  OutgoingHttpHeaders,
} from "node:http";
import { createServer, request as httpRequest, type Server } from "node:http";
import {
  type ApiProxyOptions,
  clientIp,
  handleApiProxy,
  isOIDCRedirectPath,
  isValidBackendPath,
  PROXY_TIMEOUT_MS,
} from "./api-proxy.ts";
import { isPrivateAddress, setClientIpProxies } from "./client-ip-proxies.ts";
import { applySecurityHeaders, SECURITY_HEADERS } from "./headers.ts";

type Cleanup = () => void;
const cleanups: Cleanup[] = [];
afterEach(() => {
  while (cleanups.length) cleanups.pop()?.();
});

// --- pure path-validation helpers (no I/O) ---

test("isValidBackendPath requires the v1/ prefix", () => {
  expect(isValidBackendPath("v1/pods")).toBe(true);
  expect(isValidBackendPath("v2/pods")).toBe(false);
  expect(isValidBackendPath("pods")).toBe(false);
});

test("isValidBackendPath rejects literal and encoded traversal, and double slashes", () => {
  expect(isValidBackendPath("v1/../secret")).toBe(false);
  expect(isValidBackendPath("v1//pods")).toBe(false);
  expect(isValidBackendPath("v1/%2e%2e/secret")).toBe(false);
  expect(isValidBackendPath("v1/%2E%2E/secret")).toBe(false);
});

test("isOIDCRedirectPath matches only the login/callback OIDC paths", () => {
  expect(isOIDCRedirectPath("v1/auth/oidc/okta/login")).toBe(true);
  expect(isOIDCRedirectPath("v1/auth/oidc/okta/callback")).toBe(true);
  expect(isOIDCRedirectPath("v1/auth/oidc/okta/other")).toBe(false);
  expect(isOIDCRedirectPath("v1/pods")).toBe(false);
});

// --- integration harness: a real stub backend + a real proxy server ---

function startStubBackend(
  handler: (
    req: import("node:http").IncomingMessage,
    res: import("node:http").ServerResponse,
  ) => void,
): Promise<{ port: number; url: string; close: () => void }> {
  return new Promise((resolvePromise) => {
    const server = createServer(handler);
    server.listen(0, "127.0.0.1", () => {
      const port = (server.address() as { port: number }).port;
      resolvePromise({
        port,
        url: `http://127.0.0.1:${port}`,
        close: () => server.close(),
      });
    });
  });
}

function startProxyServer(
  options: ApiProxyOptions = {},
): Promise<{ port: number; url: string; close: () => void }> {
  return new Promise((resolvePromise) => {
    const server: Server = createServer((req, res) => {
      applySecurityHeaders(res);
      void handleApiProxy(req, res, options);
    });
    server.listen(0, "127.0.0.1", () => {
      const port = (server.address() as { port: number }).port;
      resolvePromise({
        port,
        url: `http://127.0.0.1:${port}`,
        close: () => server.close(),
      });
    });
  });
}

/** Raw node:http client -- used where the test needs to send header
 * casing or duplicate header lines that fetch's Headers class would
 * normalize away before the request ever left the process. */
function rawRequest(
  url: string,
  opts: {
    method?: string;
    headers?: OutgoingHttpHeaders;
    body?: string;
  } = {},
): Promise<{ status: number; headers: IncomingHttpHeaders; body: string }> {
  return new Promise((resolvePromise, reject) => {
    const u = new URL(url);
    const req = httpRequest(
      {
        hostname: u.hostname,
        port: u.port,
        path: u.pathname + u.search,
        method: opts.method ?? "GET",
        headers: opts.headers,
      },
      (res) => {
        const chunks: Buffer[] = [];
        res.on("data", (c) => chunks.push(c));
        res.on("end", () => {
          resolvePromise({
            status: res.statusCode ?? 0,
            headers: res.headers,
            body: Buffer.concat(chunks).toString("utf8"),
          });
        });
      },
    );
    req.on("error", reject);
    if (opts.body) req.write(opts.body);
    req.end();
  });
}

// --- forward-header allowlist ---

test("native credential delivery requires login without a browser origin or cookies", async () => {
  const seen: unknown[] = [];
  const backend = await startStubBackend((req, res) => {
    seen.push(req.headers["x-k8scenter-client"]);
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  for (const [path, extra] of [
    ["login", {}],
    ["login", { Origin: "https://app.example" }],
    ["login", { Cookie: "name=value" }],
    ["refresh", {}],
  ] as const) {
    const res = await fetch(`${proxy.url}/api/v1/auth/${path}`, {
      method: "POST",
      headers: { "X-K8sCenter-Client": "mobile", ...extra },
    });
    expect(await res.text()).toBe("ok");
  }
  expect(seen).toEqual(["mobile", undefined, undefined, undefined]);
});

test("managed generation and retry headers reach only their intended routes", async () => {
  const seen: unknown[] = [];
  const backend = await startStubBackend((req, res) => {
    seen.push([
      req.headers["x-cluster-generation"],
      req.headers["idempotency-key"],
    ]);
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  const key = crypto.randomUUID();
  for (const path of [
    "access/targets/remote/permissions",
    "admin/access/commit",
    "admin/access/targets",
    "admin/access/preview",
    "pods",
  ]) {
    const res = await fetch(`${proxy.url}/api/v1/${path}`, {
      method: path.startsWith("admin") ? "POST" : "GET",
      headers: { "Idempotency-Key": key, "X-Cluster-Generation": "g" },
    });
    expect(await res.text()).toBe("ok");
  }
  expect(seen).toEqual([
    ["g", undefined],
    [undefined, key],
    [undefined, key],
    [undefined, undefined],
    [undefined, undefined],
  ]);
});

test("AI retry keys reach only memory and share creates", async () => {
  const seen: unknown[] = [];
  const backend = await startStubBackend((req, res) => {
    seen.push(req.headers["idempotency-key"]);
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  const key = `${Date.now()}.${crypto.randomUUID()}`;
  for (const [method, path] of [
    ["POST", "memory"],
    ["POST", "investigations/test/shares"],
    ["GET", "memory"],
    ["POST", "investigations"],
  ]) {
    const res = await fetch(`${proxy.url}/api/v1/ai/${path}`, {
      method,
      headers: { "Idempotency-Key": key },
    });
    expect(await res.text()).toBe("ok");
  }
  expect(seen).toEqual([key, key, undefined, undefined]);
});

test("a header outside the forward allowlist is not sent to the backend", async () => {
  let seenHeaders: IncomingHttpHeaders = {};
  const backend = await startStubBackend((req, res) => {
    seenHeaders = req.headers;
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  await fetch(`${proxy.url}/api/v1/pods`, {
    headers: {
      authorization: "Bearer secret-token",
      "x-not-allowlisted": "should-not-cross",
    },
  });

  expect(seenHeaders.authorization).toBe("Bearer secret-token");
  expect(seenHeaders["x-not-allowlisted"]).toBeUndefined();
});

test("the browser's IP reaches the backend as X-Real-IP, never the client's own", async () => {
  const seen: (string | string[] | undefined)[] = [];
  const backend = await startStubBackend((req, res) => {
    seen.push(req.headers["x-real-ip"]);
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  // Behind an ingress: the right-most X-Forwarded-For entry, which the
  // ingress appended, not the client-written left-most one or X-Real-IP.
  await fetch(`${proxy.url}/api/v1/pods`, {
    headers: {
      "x-forwarded-for": "203.0.113.9, 198.51.100.7",
      "x-real-ip": "6.6.6.6",
    },
  });
  // No proxy in front: the socket peer.
  await fetch(`${proxy.url}/api/v1/pods`);

  expect(seen[0]).toBe("198.51.100.7");
  expect(seen[1]).toMatch(/127\.0\.0\.1$/);
});

test("X-Forwarded-For counts only when a private hop sent it", () => {
  const req = (peer: string, xff?: string) =>
    ({
      socket: { remoteAddress: peer },
      headers: xff ? { "x-forwarded-for": xff } : {},
    }) as unknown as IncomingMessage;

  // A public peer is the browser itself: its header is its own choice.
  expect(clientIp(req("203.0.113.50", "1.2.3.4"))).toBe("203.0.113.50");
  // An ingress pod appended the last entry.
  expect(clientIp(req("10.42.0.7", "1.2.3.4, 198.51.100.7"))).toBe(
    "198.51.100.7",
  );
  expect(clientIp(req("::ffff:192.168.1.4", "198.51.100.7"))).toBe(
    "198.51.100.7",
  );
  expect(clientIp(req("fd00::1", "198.51.100.7"))).toBe("198.51.100.7");
  expect(clientIp(req("10.42.0.7"))).toBe("10.42.0.7");
  expect(isPrivateAddress("172.32.0.1")).toBe(false);
  expect(isPrivateAddress("100.64.0.1")).toBe(true);
});

test("with a proxy list, only those proxies may supply the browser's address", () => {
  const req = (peer: string, xff: string) =>
    ({
      socket: { remoteAddress: peer },
      headers: { "x-forwarded-for": xff },
    }) as unknown as IncomingMessage;
  setClientIpProxies(["10.42.5.0/24"]);
  cleanups.push(() => setClientIpProxies([]));

  expect(clientIp(req("10.42.5.17", "198.51.100.7"))).toBe("198.51.100.7");
  // A node IP after a NodePort's source NAT is private but not listed.
  expect(clientIp(req("10.0.0.4", "198.51.100.7"))).toBe("10.0.0.4");
  expect(clientIp(req("::ffff:10.42.5.17", "198.51.100.7"))).toBe(
    "198.51.100.7",
  );
});

test("a browser cannot reach the backend's internal routes through the proxy", async () => {
  let reached = false;
  const backend = await startStubBackend((_req, res) => {
    reached = true;
    res.end("{}");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const res = await fetch(`${proxy.url}/api/v1/internal/client-ip-proxies`);
  expect(res.status).toBe(404);
  expect(reached).toBe(false);
});

test("a forwarded header arriving with unexpected casing is still matched by the allowlist", async () => {
  let seenHeaders: IncomingHttpHeaders = {};
  const backend = await startStubBackend((req, res) => {
    seenHeaders = req.headers;
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const result = await rawRequest(`${proxy.url}/api/v1/pods`, {
    headers: { "X-CLUSTER-ID": "cluster-7" },
  });

  expect(result.status).toBe(200);
  expect(seenHeaders["x-cluster-id"]).toBe("cluster-7");
});

test("a duplicated forwarded header still reaches the backend rather than being dropped", async () => {
  let seenHeaders: IncomingHttpHeaders = {};
  const backend = await startStubBackend((req, res) => {
    seenHeaders = req.headers;
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  await rawRequest(`${proxy.url}/api/v1/pods`, {
    // node:http sends one header line per array entry.
    headers: {
      "X-Cluster-Id": ["cluster-a", "cluster-b"] as unknown as string,
    },
  });

  expect(seenHeaders["x-cluster-id"]).toBeTruthy();
  expect(seenHeaders["x-cluster-id"]).toContain("cluster-a");
});

// --- hop-by-hop response stripping ---

test("a hop-by-hop header returned by the backend is stripped from the response", async () => {
  const backend = await startStubBackend((_req, res) => {
    res.setHeader("Proxy-Authenticate", "Basic");
    res.setHeader("X-Backend-Marker", "present");
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const res = await fetch(`${proxy.url}/api/v1/pods`);

  expect(res.headers.get("proxy-authenticate")).toBeNull();
  expect(res.headers.get("x-backend-marker")).toBe("present");
});

test("a hop-by-hop header returned with unexpected casing is still stripped", async () => {
  const backend = await startStubBackend((_req, res) => {
    res.setHeader("TE", "trailers");
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const result = await rawRequest(`${proxy.url}/api/v1/pods`);
  expect(result.headers.te).toBeUndefined();
});

// --- path validation (SSRF guard) ---

test("a path not starting with v1/ is refused with 400", async () => {
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  const res = await fetch(`${proxy.url}/api/v2/pods`);
  expect(res.status).toBe(400);
  const body = await res.json();
  expect(body.error.code).toBe(400);
});

test("a path containing .. is refused with 400", async () => {
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  const res = await fetch(`${proxy.url}/api/v1/../secret`);
  expect(res.status).toBe(400);
});

test("a path containing a double slash is refused with 400", async () => {
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  const result = await rawRequest(`${proxy.url}/api/v1//pods`);
  expect(result.status).toBe(400);
});

test("a path containing an encoded traversal sequence is refused with 400", async () => {
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  const res = await fetch(`${proxy.url}/api/v1/%2e%2e/secret`);
  expect(res.status).toBe(400);
});

// --- timeout vs connection-refused ---

test("a backend that never responds produces 504 after the timeout elapses", async () => {
  const backend = await startStubBackend(() => {
    // never call res.end()
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({
    backendUrl: backend.url,
    timeoutMs: 150,
  });
  cleanups.push(proxy.close);

  const start = Date.now();
  const res = await fetch(`${proxy.url}/api/v1/pods`);
  const elapsed = Date.now() - start;

  expect(res.status).toBe(504);
  expect(elapsed).toBeLessThan(5000);
  const body = await res.json();
  expect(body.error.code).toBe(504);
});

test("a backend that refuses the connection produces 502", async () => {
  // Port 1 is privileged; nothing listens there in a test environment.
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);

  const res = await fetch(`${proxy.url}/api/v1/pods`);
  expect(res.status).toBe(502);
  const body = await res.json();
  expect(body.error.code).toBe(502);
});

test("PROXY_TIMEOUT_MS default matches the spec exactly", () => {
  expect(PROXY_TIMEOUT_MS).toBe(30_000);
});

test("only the private settings GET receives contextual resource pins", async () => {
  const seen: IncomingHttpHeaders[] = [];
  const backend = await startStubBackend((req, res) => {
    seen.push(req.headers);
    res.setHeader("Cache-Control", "public");
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  const headers = {
    "X-AI-Target": "apps/v1/deployments/dev/web/uid",
    "X-AI-Generation": "local",
  };
  const endpoint = `${proxy.url}/api/v1/ai/me/settings`;
  const response = await fetch(endpoint, { headers });
  expect(response.headers.get("cache-control")).toContain("no-store");
  await fetch(endpoint, { headers, method: "POST" });
  await fetch(`${proxy.url}/api/v1/ai/me/usage`, { headers });
  expect(seen).toHaveLength(3);
  for (const [name, value] of Object.entries(headers)) {
    expect(seen[0][name.toLowerCase()]).toBe(value);
    expect(seen[1][name.toLowerCase()]).toBeUndefined();
    expect(seen[2][name.toLowerCase()]).toBeUndefined();
  }
});

// --- resumable AI answer streams ---

const eventsPath = "/api/v1/ai/investigations/job-1/events?after=7";

test("AI events stream split UTF-8 bytes before EOF and forward the resume cursor only on this route", async () => {
  const frames = Buffer.from('{"seq":8,"text":"🌐"}\n{"seq":9,"text":"ok"}\n');
  const split = frames.indexOf("🌐") + 2;
  const seen: IncomingHttpHeaders[] = [];
  const finish = Promise.withResolvers<void>();
  cleanups.push(finish.resolve);
  const backend = await startStubBackend((req, res) => {
    seen.push(req.headers);
    if (req.url !== eventsPath) {
      res.end("other route");
      return;
    }
    res.setHeader("Content-Type", "application/x-ndjson");
    res.setHeader("Cache-Control", "public, max-age=3600");
    res.write(frames.subarray(0, split));
    void finish.promise.then(() => res.end(frames.subarray(split)));
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  const headers = {
    "X-AI-Cursor": "opaque-7",
    authorization: "Bearer test",
    "X-Cluster-ID": "test-cluster",
  };
  const res = await fetch(proxy.url + eventsPath, {
    headers,
    signal: AbortSignal.timeout(2000),
  });
  expect(res.headers.get("content-type")).toBe("application/x-ndjson");
  const reader = res.body!.getReader();
  const first = await reader.read();
  expect(first.value?.length).toBeGreaterThan(0);
  finish.resolve();
  const chunks = [first.value!];
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    chunks.push(value);
  }
  expect(Buffer.concat(chunks)).toEqual(frames);
  expect(seen[0]?.authorization).toBe("Bearer test");
  expect(seen[0]?.["x-cluster-id"]).toBe("test-cluster");
  expect(seen[0]?.["x-ai-cursor"]).toBe("opaque-7");
  expect(res.headers.get("cache-control")).toContain("no-store");
  await fetch(`${proxy.url}/api/v1/pods`, { headers });
  expect(seen[1]?.["x-ai-cursor"]).toBeUndefined();
});

test("AI events prohibit caching an upstream error", async () => {
  const backend = await startStubBackend((_req, res) => {
    res.writeHead(410, { "Cache-Control": "public" });
    res.end("expired");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  const res = await fetch(proxy.url + eventsPath);
  expect(res.status).toBe(410);
  expect(res.headers.get("cache-control")).toContain("no-store");
});

test("AI events refuse redirects instead of forwarding the cursor to another endpoint", async () => {
  const originalError = console.error;
  const logged: string[] = [];
  console.error = (...args) => logged.push(args.join(" "));
  cleanups.push(() => {
    console.error = originalError;
  });
  let redirected = false;
  const backend = await startStubBackend((req, res) => {
    if (req.url === eventsPath) {
      res.writeHead(302, { Location: "/api/v1/pods" });
    } else {
      redirected = true;
    }
    res.end();
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);
  const res = await fetch(proxy.url + eventsPath, {
    headers: { "X-AI-Cursor": "opaque-7" },
  });
  expect(redirected).toBe(false);
  expect(res.status).toBe(502);
  expect(res.headers.get("cache-control")).toContain("no-store");
  expect(logged.join(" ")).not.toContain(backend.url);
  expect(logged.join(" ")).not.toContain(eventsPath);
});

test("AI events return a non-cacheable 504 on proxy timeout", async () => {
  const backend = await startStubBackend(() => {});
  cleanups.push(backend.close);
  const proxy = await startProxyServer({
    backendUrl: backend.url,
    timeoutMs: 100,
  });
  cleanups.push(proxy.close);
  const res = await fetch(proxy.url + eventsPath);
  expect(res.status).toBe(504);
  expect(res.headers.get("cache-control")).toContain("no-store");
});

for (const streaming of [false, true]) {
  test(`AI events abort the backend on client disconnect ${streaming ? "during streaming" : "before headers"}`, async () => {
    const started = Promise.withResolvers<void>();
    const closed = Promise.withResolvers<void>();
    const backend = await startStubBackend((_req, res) => {
      res.once("close", closed.resolve);
      cleanups.push(() => res.end());
      if (streaming) res.write('{"seq":8}\n');
      started.resolve();
    });
    cleanups.push(backend.close);
    const proxy = await startProxyServer({ backendUrl: backend.url });
    cleanups.push(proxy.close);
    const controller = new AbortController();
    const response = fetch(proxy.url + eventsPath, {
      signal: controller.signal,
    });
    await started.promise;
    if (streaming) {
      const reader = (await response).body!.getReader();
      expect((await reader.read()).done).toBe(false);
    }
    controller.abort();
    await response.catch(() => {});
    await Promise.race([
      closed.promise,
      Bun.sleep(1000).then(() => {
        throw new Error("backend subscription remained open");
      }),
    ]);
  });
}

// --- no backend-URL leakage ---

test("neither the 502 body nor any console.error line contains the backend URL", async () => {
  const backendUrl = "http://127.0.0.1:1";
  const proxy = await startProxyServer({ backendUrl });
  cleanups.push(proxy.close);

  const originalError = console.error;
  const logged: unknown[] = [];
  console.error = (...args: unknown[]) => {
    logged.push(args.join(" "));
  };
  try {
    const res = await fetch(`${proxy.url}/api/v1/pods`);
    const bodyText = await res.text();
    expect(bodyText).not.toContain("127.0.0.1:1");
    expect(bodyText).not.toContain(backendUrl);
    for (const line of logged) {
      expect(String(line)).not.toContain("127.0.0.1:1");
    }
  } finally {
    console.error = originalError;
  }
});

test("neither the 504 body nor any console.error line contains the backend URL", async () => {
  const backend = await startStubBackend(() => {
    // never respond
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({
    backendUrl: backend.url,
    timeoutMs: 100,
  });
  cleanups.push(proxy.close);

  const originalError = console.error;
  const logged: unknown[] = [];
  console.error = (...args: unknown[]) => {
    logged.push(args.join(" "));
  };
  try {
    const res = await fetch(`${proxy.url}/api/v1/pods`);
    const bodyText = await res.text();
    expect(bodyText).not.toContain(backend.url);
    expect(bodyText).not.toContain(String(backend.port));
    for (const line of logged) {
      expect(String(line)).not.toContain(backend.url);
    }
  } finally {
    console.error = originalError;
  }
});

test("the cookie header never appears in a log line, even on a proxy failure", async () => {
  const originalError = console.error;
  const logged: unknown[] = [];
  console.error = (...args: unknown[]) => {
    logged.push(args.join(" "));
  };
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  try {
    await fetch(`${proxy.url}/api/v1/pods`, {
      headers: { cookie: "session=super-secret-cookie-value" },
    });
    for (const line of logged) {
      expect(String(line)).not.toContain("super-secret-cookie-value");
    }
  } finally {
    console.error = originalError;
  }
});

// --- OIDC manual redirect ---

test("an OIDC login path returns the backend's 302 to the browser rather than following it server-side", async () => {
  const backend = await startStubBackend((_req, res) => {
    res.statusCode = 302;
    res.setHeader("Location", "http://example.invalid/elsewhere");
    res.end();
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const res = await fetch(`${proxy.url}/api/v1/auth/oidc/okta/login`, {
    redirect: "manual",
  });

  expect(res.status).toBe(302);
  expect(res.headers.get("location")).toBe("http://example.invalid/elsewhere");
});

test("a non-OIDC path follows a backend redirect rather than passing it through raw", async () => {
  const backend = await startStubBackend((req, res) => {
    if (req.url === "/api/v1/redirect-source") {
      res.statusCode = 302;
      res.setHeader("Location", "/api/v1/redirect-target");
      res.end();
      return;
    }
    res.end("final destination");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const res = await fetch(`${proxy.url}/api/v1/redirect-source`);
  expect(res.status).toBe(200);
  expect(await res.text()).toBe("final destination");
});

// --- streamed request body ---

test("a streamed request body reaches the backend intact", async () => {
  let received = "";
  const backend = await startStubBackend((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      received = Buffer.concat(chunks).toString("utf8");
      res.end("received");
    });
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const encoder = new TextEncoder();
  const parts = ["chunk-one-", "chunk-two-", "chunk-three"];
  const stream = new ReadableStream<Uint8Array>({
    async start(controller) {
      for (const part of parts) {
        controller.enqueue(encoder.encode(part));
        await new Promise((r) => setTimeout(r, 5));
      }
      controller.close();
    },
  });

  const res = await fetch(`${proxy.url}/api/v1/echo`, {
    method: "POST",
    body: stream,
  });

  expect(res.status).toBe(200);
  expect(received).toBe(parts.join(""));
});

// The test above passes with or without `duplex` because Bun's fetch does not
// require it. Node's does, and `astro dev` runs the proxy under Node: dropping
// it broke every POST in development (login returned 502) while this suite
// stayed green. So the option itself is asserted on the fetch call.
test("a request with a body is sent with duplex: half; one without is not", async () => {
  const realFetch = globalThis.fetch;
  const seen: Array<{ method?: string; duplex?: unknown }> = [];
  globalThis.fetch = (async (_input: unknown, init?: RequestInit) => {
    seen.push({
      method: init?.method,
      duplex: (init as { duplex?: unknown } | undefined)?.duplex,
    });
    return new Response("ok");
  }) as typeof fetch;
  cleanups.push(() => {
    globalThis.fetch = realFetch;
  });

  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);

  await rawRequest(`${proxy.url}/api/v1/auth/login`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: "{}",
  });
  await rawRequest(`${proxy.url}/api/v1/pods`);

  expect(seen).toEqual([
    { method: "POST", duplex: "half" },
    { method: "GET", duplex: undefined },
  ]);
});

// --- security headers on handler-constructed error responses ---

test("the five security headers are present on a proxy pass-through response", async () => {
  const backend = await startStubBackend((_req, res) => {
    res.end("ok");
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({ backendUrl: backend.url });
  cleanups.push(proxy.close);

  const res = await fetch(`${proxy.url}/api/v1/pods`);
  for (const [name] of SECURITY_HEADERS) {
    expect(res.headers.get(name.toLowerCase())).not.toBeNull();
  }
});

test("the five security headers are present on the handler's own 400 response", async () => {
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  const res = await fetch(`${proxy.url}/api/foo`);
  expect(res.status).toBe(400);
  for (const [name] of SECURITY_HEADERS) {
    expect(res.headers.get(name.toLowerCase())).not.toBeNull();
  }
});

test("the five security headers are present on the handler's own 502 response", async () => {
  const proxy = await startProxyServer({ backendUrl: "http://127.0.0.1:1" });
  cleanups.push(proxy.close);
  const res = await fetch(`${proxy.url}/api/v1/pods`);
  expect(res.status).toBe(502);
  for (const [name] of SECURITY_HEADERS) {
    expect(res.headers.get(name.toLowerCase())).not.toBeNull();
  }
});

test("the five security headers are present on the handler's own 504 response", async () => {
  const backend = await startStubBackend(() => {
    // never respond
  });
  cleanups.push(backend.close);
  const proxy = await startProxyServer({
    backendUrl: backend.url,
    timeoutMs: 100,
  });
  cleanups.push(proxy.close);
  const res = await fetch(`${proxy.url}/api/v1/pods`);
  expect(res.status).toBe(504);
  for (const [name] of SECURITY_HEADERS) {
    expect(res.headers.get(name.toLowerCase())).not.toBeNull();
  }
});
