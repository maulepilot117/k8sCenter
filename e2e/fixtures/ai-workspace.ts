import { randomUUID } from "node:crypto";
import type { Page } from "@playwright/test";

export async function mockAIWorkspace(page: Page, initialUser = "alice") {
  const id = randomUUID();
  const firstJob = randomUUID();
  const digest = "a".repeat(64);
  const cursor = "b".repeat(64);
  const target = "core/v1/pods/dev/web/uid1";
  const expiresAt = new Date(Date.now() + 600_000).toISOString();
  const model = {
    grantId: randomUUID(),
    assignmentId: randomUUID(),
    agentId: randomUUID(), // A custom agent can be granted logs.
    agentRev: 1,
    routeId: randomUUID(),
    routeRev: 1,
    model: "incident-review",
    level: 1,
    profile: "balanced",
    strict: false,
    tools: ["logs"],
    expiresAt,
    fields: ["prompt", "output", "instructions", "logs"],
  };
  const scope = {
    clusterId: "local",
    generation: "local",
    routeId: model.routeId,
    routeRev: model.routeRev,
    model: model.model,
    profile: model.profile,
    fields: model.fields,
    tools: model.tools,
    expiresAt,
    namespaces: ["dev"],
    targets: [target],
    maxBytes: 65536,
    since: new Date(Date.now() - 60_000).toISOString(),
    until: new Date().toISOString(),
  };
  const writes: object[] = [];
  const unexpected: string[] = [];
  let finishLogs!: () => void;
  const waiting = new Promise<void>((resolve) => {
    finishLogs = resolve;
  });
  const fixture = {
    id,
    scope,
    firstJob,
    model,
    target,
    digest,
    writes,
    unexpected,
    finishLogs,
    readingLogs: false,
    pauseOnOpen: false,
    loadedBobsHistory: false,
    search: "",
    stopped: false,
    deleted: false,
  };
  let username = initialUser;
  const messages: { role: string; content: string }[] = [];
  const frames: object[] = [];
  let state = "";
  let temporary = false;
  const threads = "/ai/investigations";
  const thread = threads + "/" + id;

  // The notification bell opens a separate socket on every page with chrome.
  await page.routeWebSocket("**/ws/v1/ws/resources", () => {});
  await page.route("https://tracker.invalid/**", (route) => {
    unexpected.push("external image");
    return route.abort();
  });
  await page.route("**/api/**", async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const path = url.pathname.replace(/^\/api\/v1/, "");
    const method = req.method();
    const data = (data: unknown) => route.fulfill({ json: { data } });
    const unauthorized = () => route.fulfill({ status: 401, json: {} });
    if (path === "/auth/providers") return data([]);
    if (path === "/auth/logout") {
      username = "";
      return data({});
    }
    if (path === "/auth/login" && !username) username = req.postDataJSON().username;
    const user = {
      username,
      id: username,
      provider: "local",
      aiEnabled: true,
      roles: ["admin"],
      kubernetesUsername: username,
      kubernetesGroups: [],
    };
    const claims = { sub: user.id, provider: user.provider, sid: username + "-session" };
    const accessToken = `e30.${Buffer.from(JSON.stringify(claims)).toString("base64url")}.test`;
    if (path === "/auth/login" || path === "/auth/refresh") {
      return username ? data({ accessToken, expiresIn: 3600 }) : unauthorized();
    }
    if (path === "/clusters") {
      return data([
        { id: "staging", name: "staging", status: "connected", createdAt: scope.since },
      ]);
    }
    if (path !== "/auth/me" && !path.startsWith("/ai/")) return data([]);
    if (!username || req.headers().authorization !== "Bearer " + accessToken) return unauthorized();
    if (path === "/auth/me") {
      return data({ user, rbac: { clusterScoped: {}, namespaces: { dev: {} } } });
    }
    const localOwner = username === "alice" && req.headers()["x-cluster-id"] === "local";
    if (path === "/ai/me/models" && method === "GET") return data({ governed: true });
    if (path === "/ai/me/settings" && method === "GET") {
      return data({ models: [model], gatewayOnly: true, incomplete: false });
    }
    if (path === "/ai/me/connections" && method === "GET") return data([]);
    if (path === "/ai/me/usage" && method === "GET") return data(null);
    const summary = { id, state, agentId: model.agentId, agentRev: model.agentRev };
    if (path === threads && method === "GET") {
      if (username === "bob") fixture.loadedBobsHistory = true;
      return data(localOwner && state && !temporary ? [summary] : []);
    }
    if (localOwner && path === threads + "/search" && method === "POST") {
      fixture.search = req.postDataJSON().query;
      return data(state && !temporary && messages.some((m) => m.content.includes(fixture.search)) ? [summary] : []);
    }
    if (
      !localOwner ||
      (path !== threads && !path.startsWith(thread)) ||
      (path === threads && state)
    ) {
      unexpected.push(method + " " + path);
      return route.fulfill({ status: 404 });
    }
    if (path === thread && method === "DELETE") {
      fixture.deleted = true;
      state = "";
      return route.fulfill({ status: 204 });
    }
    if (method === "POST") {
      const body = req.postDataJSON();
      writes.push(body);
      if (path === thread + "/stop") {
        fixture.stopped = true;
        state = "canceled";
        return data({});
      }
      if (path === threads || (path === thread + "/messages" && state === "complete")) {
        if (path === threads) temporary = !!body.temporary;
        messages.push({ role: "user", content: body.message });
        state = path === threads ? (fixture.pauseOnOpen ? "paused" : "awaiting_consent") : "queued";
        return data({ id });
      }
      if (path === thread + "/messages" && state === "paused" && body.resume) {
        state = "awaiting_consent";
        return data({ id });
      }
      if (path === thread + "/consents" && state === "awaiting_consent") {
        state = "queued";
        return data({ jobId: firstJob, strict: false, expiresAt });
      }
    }
    if (path === thread && method === "GET") {
      if (temporary && fixture.stopped) return route.fulfill({ status: 404 });
      const preview =
        state === "awaiting_consent"
          ? {
              digest,
              preview: {
                messages: [{ role: "system", content: "Review the web pod." }, ...messages],
                maxOutputTokens: 1024,
              },
            }
          : {};
      return data({
        ...summary,
        jobId: firstJob,
        temporary,
        level: 1,
        scope,
        canFollowUp: state === "complete" || state === "paused",
        messages,
        ...preview,
      });
    }
    if (path === thread + "/events" && method === "GET") {
      const after = Number(url.searchParams.get("after"));
      if (after > 0 && req.headers()["x-ai-cursor"] !== cursor) unexpected.push("missing cursor");
      // Follow-ups on this thread share a job, cursor and cumulative sequence.
      if (state === "queued") {
        if (writes.length === 4) {
          fixture.readingLogs = true;
          await waiting;
        }
        const text =
          writes.length === 2
            ? 'prior-user-canary <img src="https://tracker.invalid/pixel">'
            : writes.length === 3
              ? "Check restart counts."
              : "late-log-canary";
        messages.push({ role: "assistant", content: text });
        state = "complete";
        frames.push({ kind: "delta", payload: { text } }, { kind: "terminal", payload: { state } });
      }
      if (state === "awaiting_consent" && !frames.length) {
        frames.push({ kind: "consent", payload: { state } });
      }
      if (after === frames.length) return route.fulfill({ status: 204 });
      const body =
        frames
          .slice(after)
          .map((event, index) =>
            JSON.stringify({ jobId: firstJob, cursor, sequence: after + index + 1, ...event }),
          )
          .join("\n") + "\n";
      return route.fulfill({ contentType: "application/x-ndjson", body });
    }
    unexpected.push(method + " " + path);
    return route.fulfill({ status: 404 });
  });
  return fixture;
}
