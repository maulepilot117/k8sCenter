import { randomUUID } from "node:crypto";
import { mockAIOverview } from "./ai-governance.ts";
import type { Page } from "@playwright/test";
import { expect, test as base } from "./base.ts";
import {
  createSecondUser,
  E2E_PASSWORD,
  E2E_USERNAME,
  PageErrorWatcher,
  postWithBackoff,
  type SecondUser,
} from "../helpers.ts";

export const gateway = "https://gateway.example.test/v1";
export const keys = {
  shared: "shared-gateway-key-canary",
  original: "original-personal-key-canary",
  rotated: "other-user-key-canary",
};

const tools = [
  ["deployment-status", "status", "object"],
  ["events", "event", "event"],
  ["dependency-graph", "graph", "graph"],
].map(([id, field, kind]) => ({
  id,
  version: 1,
  field,
  kind,
  effect: "read",
  verbs: ["get"],
  destinations: ["registered-cluster"],
  maxSeconds: 10,
  maxBytes: 65536,
  inputSchema: { type: "object" },
  outputSchema: { type: "object" },
}));

function setupAISettingsFixture() {
  const template = {
    id: randomUUID(),
    shared: true,
    revision: 1,
    kind: "litellm",
    endpoint: gateway,
    allowPersonal: true,
  };
  const personalId = randomUUID();
  const sre = {
    id: "sre",
    revision: 1,
    activeRev: 1,
    state: "published",
    action: "seed",
    ownerId: "system",
    publisherId: "system",
    operationId: randomUUID(),
    disableEpoch: 0,
    changed: [],
    createdAt: new Date().toISOString(),
    config: {
      name: "SRE",
      description: "Correlate deployment status, events and dependencies.",
      instructions: "Explain likely causes using authorized evidence.",
      clusterId: "",
      bindingId: "",
      routeId: "",
      model: "",
      profile: "",
      routeRev: 0,
      groups: [],
      actorIds: [],
      namespaces: [],
      fields: [],
      memorySources: [],
      tools: tools.map(({ id, version }) => ({ id, version })),
      maxLevel: 1,
      maxCalls: 6,
      maxSeconds: 120,
      maxBytes: 1048576,
    },
  };
  const agents = [sre];
  const bindingId = randomUUID();
  // A preapproved assignment pins the published SRE revision. A draft with
  // the same display name must not keep that assignment available.
  const model = {
    grantId: randomUUID(),
    assignmentId: randomUUID(),
    routeId: template.id,
    routeRev: 1,
    agentId: sre.id,
    agentRev: 1,
    model: "incident-review",
    profile: "metadata",
    tools: ["deployment-status"],
    fields: ["status"],
    strict: true,
    level: 1,
    expiresAt: "2099-12-31T00:00:00Z",
  };
  const zero = { known: "0", reserved: "0", unknownAttempts: 0 };
  const usage = {
    attempts: 0,
    pending: 0,
    uncertain: 0,
    settled: 0,
    costs: [],
    unknownCostAttempts: 0,
    bytes: zero,
    inputTokens: zero,
    outputTokens: zero,
  };
  const counts = { writes: 0, denied: 0, provider: 0, audit: 0, leaks: 0 };
  const audit: object[] = [];
  let shared = false;
  const sharedView = { ...template, hasCredential: true };

  async function installAIRoutes(page: Page, actor: "admin" | "viewer") {
    // These pages exercise synthetic AI settings even on the AI-off backend.
    await page.route("**/api/v1/auth/me*", async (route) => {
      const response = await route.fetch();
      if (!response.ok()) return route.fulfill({ response });
      const json = await response.json();
      json.data.user.aiEnabled = true;
      return route.fulfill({ response, json });
    });
    // Personal records are scoped to the authenticated context. Only approved
    // templates cross that boundary, without even hasCredential.
    const personalView = {
      id: personalId,
      shared: false,
      kind: template.kind,
      endpoint: gateway,
      hasCredential: true,
      templateId: template.id,
      templateRev: template.revision,
    };
    let personal: (typeof personalView & { revision: number }) | undefined;
    const sensitive = actor === "viewer" ? [...Object.values(keys), personalId] : Object.values(keys);
    const check = (text: string) => {
      if (sensitive.some((value) => text.includes(value))) counts.leaks++;
    };
    page.on("request", (request) => {
      check(request.url());
      if (actor === "viewer") check(request.postData() ?? "");
    });
    page.on("console", (message) => check(message.text()));
    await page.route("https://gateway.example.test/**", (route) => {
      counts.provider++;
      return route.abort();
    });
    await page.route("**/api/v1/ai/**", async (route) => {
      const request = route.request();
      const path = new URL(request.url()).pathname.slice("/api/v1/ai/".length);
      const method = request.method();
      const send = (data: unknown) => {
        check(JSON.stringify(data));
        return route.fulfill({ json: { data } });
      };
      if (method !== "GET") counts.writes++;
      if (actor !== "admin" && path.startsWith("admin/")) {
        if (method !== "GET") counts.denied++;
        return route.fulfill({
          status: 403,
          json: { error: { code: 403, message: "admin access required" } },
        });
      }
      if (method === "GET") {
        switch (path) {
          case "admin/connections":
            return send(shared ? [sharedView] : []);
          case "admin/agents":
            return send(agents);
          case "admin/tools":
            return send(tools);
          case "admin/models":
            return send({ gatewayOnly: true, capabilities: [] });
          case "admin/budgets":
            return send([]);
          case "admin/retention":
            return send({ days: 90, revision: 1 });
          case "admin/audit":
            return send(audit);
          case "admin/policies":
            return send({
              clusterId: "local",
              generation: "local",
              bindingId,
              revision: 1,
              grants: [],
            });
          case "me/models":
            return send({ governed: true });
          case "me/settings":
            return send({
              gatewayOnly: true,
              incomplete: false,
              models: shared && agents[0].activeRev === model.agentRev ? [model] : [],
            });
          case "me/usage":
            return send(usage);
          case "me/connections":
            return send([...(personal ? [personal] : []), ...(shared ? [template] : [])]);
        }
      }
      const body = request.postDataJSON() ?? {};
      const success = (action: string, data: unknown) => {
        expect(body.operationId).toMatch(/^[0-9a-f-]{36}$/);
        const entry = {
          attemptId: randomUUID(),
          operationId: body.operationId,
          actorId: actor,
          action,
          occurredAt: new Date().toISOString(),
          inputTokens: 0,
          outputTokens: 0,
        };
        audit.push(
          { ...entry, id: randomUUID(), phase: "attempt" },
          { ...entry, id: randomUUID(), phase: "outcome", outcome: "success" },
        );
        counts.audit += 2;
        return send(data);
      };
      if (method === "POST" && path === "admin/connections") {
        expect(body).toMatchObject({
          kind: template.kind,
          endpoint: gateway,
          allowPersonal: true,
          credential: keys.shared,
        });
        shared = true;
        return success("connection.create", sharedView);
      }
      if (
        (method === "POST" && path === "me/connections") ||
        (method === "PUT" && path === `me/connections/${personalId}`)
      ) {
        const rotate = method === "PUT";
        expect(shared).toBe(true);
        expect(body).toMatchObject({
          templateId: template.id,
          templateRev: 1,
          credential: rotate ? keys.rotated : keys.original,
        });
        expect(body.revision ?? 0).toBe(rotate ? 1 : 0);
        if (rotate) expect(personal?.revision).toBe(1);
        personal = { ...personalView, revision: rotate ? 2 : 1 };
        return success(rotate ? "connection.update" : "connection.create", personal);
      }
      const clone = /^admin\/agents\/([0-9a-f-]{36})\/clone$/.exec(path);
      if (method === "POST" && clone) {
        expect(body).toMatchObject({ sourceId: sre.id, sourceRev: 1, expectedRev: 0 });
        const draft = {
          ...sre,
          id: clone[1],
          sourceId: sre.id,
          sourceRev: 1,
          state: "draft",
          action: "clone",
          activeRev: 0,
          ownerId: actor,
          publisherId: actor,
          operationId: body.operationId,
        };
        agents.push(draft);
        return success("agent.clone", draft);
      }
      if (method === "POST" && path === "admin/agents/sre/disable") {
        expect(body.expectedRev).toBe(1);
        agents[0] = {
          ...sre,
          action: "disable",
          state: "disabled",
          disableEpoch: 1,
          activeRev: 0,
          revision: 2,
          publisherId: actor,
          operationId: body.operationId,
        };
        return success("agent.disable", agents[0]);
      }
      throw new Error(`Unexpected AI request: ${method} ${path}`);
    });
    await mockAIOverview(page, actor === "admin");
  }
  return { installAIRoutes, counts, templateId: template.id, personalId };
}

type AI = ReturnType<typeof setupAISettingsFixture> & { viewer: SecondUser };

export const test = base.extend<{ ai: AI }>({
  ai: async ({ page, browser, baseURL }, use) => {
    // User creation and cleanup are real, even when AI is disabled.
    if (!baseURL || !["localhost", "127.0.0.1", "[::1]"].includes(new URL(baseURL).hostname)) {
      throw new Error("Use a disposable local E2E instance for AI settings");
    }
    // Boot rotates the refresh cookie to populate the in-memory token checked
    // by the AI account guard. Each spec must own its session before navigation.
    const login = await postWithBackoff(page, "/api/v1/auth/login", "AI admin login", {
      headers: { "Content-Type": "application/json", "X-Requested-With": "XMLHttpRequest" },
      data: { username: E2E_USERNAME, password: E2E_PASSWORD },
    });
    if (!login.ok()) throw new Error(`AI admin login failed (${login.status()})`);
    const ai = setupAISettingsFixture();
    await ai.installAIRoutes(page, "admin");
    await page.goto("/settings/ai");
    const viewer = await createSecondUser(page, browser, "AI settings viewer");
    const watcher = new PageErrorWatcher(viewer.context);
    try {
      await ai.installAIRoutes(viewer.page, "viewer");
      await use({ ...ai, viewer });
      const errors = watcher.unexpected();
      if (errors.length) throw new Error(PageErrorWatcher.describe(errors));
    } finally {
      await viewer.remove();
    }
  },
});

export { expect };
