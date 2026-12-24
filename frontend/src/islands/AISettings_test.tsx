import { afterEach, beforeEach, expect, test } from "bun:test";
import { renderToString } from "react-dom/server";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const originalFetch = globalThis.fetch;
setupDom({ browser: true });
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { switchCluster, currentTarget } = await import("@/lib/cluster.ts");
const originalTarget = currentTarget();
const admin = {
  id: "a",
  roles: ["admin"],
  username: "admin",
  provider: "local",
  kubernetesGroups: [],
  kubernetesUsername: "admin",
};
const viewer = { ...admin, id: "b", roles: [] };
function withSessionToken(user: typeof admin) {
  const payload = btoa(
    JSON.stringify({ sub: user.id, provider: user.provider }),
  )
    .replaceAll("=", "")
    .replaceAll("+", "-")
    .replaceAll("/", "_");
  setAccessToken(`eyJhbGciOiJIUzI1NiJ9.${payload}.c2ln`);
  return user;
}
const calls: { path: string; body: unknown; cluster: string | null }[] = [];
const count = { known: "9007199254740993", reserved: "13", unknownAttempts: 1 };
const policies = {
  clusterId: "local",
  generation: "local",
  bindingId: "binding",
  revision: 8,
  grants: [],
};
const model = {
  model: "approved-model",
  grantId: "g",
  assignmentId: "a",
  routeId: "route",
  routeRev: 1,
  agentId: "sre",
  agentRev: 1,
  tools: ["events"],
  fields: ["event"],
  profile: "balanced",
  strict: true,
  level: 1,
  expiresAt: "2099-01-01T00:00:00Z",
};
let data: Record<string, unknown>;
beforeEach(() => {
  useAuth().user.value = withSessionToken(admin);
  calls.length = 0;
  data = {
    "admin/policies": policies,
    "admin/retention": { revision: 3, days: 90 },
    "me/settings": { models: [model], gatewayOnly: true },
    "admin/models": { capabilities: [], gatewayOnly: true },
    "me/usage": {
      attempts: 3,
      settled: 1,
      pending: 1,
      uncertain: 1,
      bytes: count,
      inputTokens: count,
      outputTokens: count,
      costs: [],
      unknownCostAttempts: 1,
    },
    capabilities: { eligible: true },
  };
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const path =
      String(input).split("/api/v1/ai/")[1]?.split("?")[0] ?? "unexpected";
    calls.push({
      path,
      body: init.body ? JSON.parse(String(init.body)) : null,
      cluster: new Headers(init.headers).get("X-Cluster-ID"),
    });
    const value = await (data[path] ?? []);
    return value instanceof Response ? value : json(value);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = originalFetch;
  useAuth().user.value = null;
  switchCluster(originalTarget.clusterId, originalTarget.generation);
});

const tab = (name: string) =>
  fireEvent.click(body().getByRole("tab", { name }));
test("AI Settings SSR does not request data and viewers never request admin settings", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  expect(renderToString(<AISettings admin />)).not.toContain("approved-model");
  useAuth().user.value = withSessionToken(viewer);
  render(<AISettings admin />);
  await settle();
  expect(
    body().getByText("Only administrators can manage AI settings."),
  ).toBeTruthy();
  expect(calls).toHaveLength(0);
});

test("AI Preferences checks only the chosen assignment and preserves exact personal usage", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  useAuth().user.value = withSessionToken(viewer);
  render(<AISettings admin={false} />);
  await settle();
  tab("Preferences");
  fireEvent.change(body().getByLabelText("Allowed model"), {
    target: { value: "0" },
  });
  fireEvent.click(body().getByRole("button", { name: "Select model" }));
  await settle();
  expect(calls.find((c) => c.path === "capabilities")?.body).toEqual({
    grantId: "g",
    assignmentId: "a",
  });
  tab("Usage");
  expect(body().getAllByText("9007199254740993")).toHaveLength(3);
  expect(calls.some((c) => c.path.startsWith("admin/"))).toBe(false);
});

test("AI Settings saves retention with revision and clears results on role change", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  render(<AISettings admin />);
  await settle();
  tab("Retention");
  expect(calls.some((c) => c.path.startsWith("me/"))).toBe(false);
  fireEvent.change(body().getByLabelText("Audit retention (days)"), {
    target: { value: "45" },
  });
  fireEvent.click(body().getByRole("button", { name: "Save retention" }));
  await settle();
  expect(
    calls.find((c) => c.path === "admin/retention" && c.body)?.body,
  ).toEqual({ revision: 3, days: 45 });
  act(() => {
    useAuth().user.value = withSessionToken(viewer);
  });
  expect(body().queryByRole("tab")).toBeNull();
  expect(
    body().getByText("Only administrators can manage AI settings."),
  ).toBeTruthy();
});

test("AI Preferences discards late responses after a cluster switch", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  const late = Promise.withResolvers<unknown>();
  data["me/settings"] = late.promise;
  render(<AISettings admin={false} />);
  await settle();
  data["me/settings"] = { models: [] };
  act(() => switchCluster("next", "new"));
  await settle();
  late.resolve({ models: [model] });
  await settle();
  tab("Preferences");
  expect(
    calls.filter((c) => c.path === "me/settings").map((c) => c.cluster),
  ).toEqual(["local", "next"]);
  expect(
    body().getByText("No models are available for this cluster."),
  ).toBeTruthy();
  expect(document.body.textContent).not.toContain("approved-model");
});

const change = (label: string, value: string) =>
  fireEvent.change(body().getByLabelText(label), { target: { value } });
const click = (name: string) =>
  fireEvent.click(body().getByRole("button", { name }));

test("AI Settings stages the publication revision and preserves existing deny rules", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  const previous = {
    id: "prior",
    routeId: "other",
    routeRev: 1,
    agentId: "general",
    agentRev: 1,
    model: "m",
    rules: [
      {
        effect: "deny",
        profile: "",
        fields: null,
        tools: null,
        targets: null,
        namespaces: null,
        expiresAt: "0001-01-01T00:00:00Z",
      },
    ],
  };
  data["admin/policies"] = { ...policies, grants: [previous] };
  data["admin/connections"] = [
    {
      id: "route",
      shared: true,
      kind: "openrouter",
      revision: 2,
      hasCredential: true,
    },
  ];
  data["admin/agents"] = [
    {
      id: "draft",
      revision: 3,
      state: "draft",
      config: {
        name: "Incident review",
        clusterId: "local",
        routeId: "route",
        routeRev: 2,
        bindingId: "binding",
        model: "m1",
        fields: ["event"],
        tools: [{ id: "events", version: 1 }],
        actorIds: ["u1"],
        namespaces: ["prod"],
        maxLevel: 1,
        profile: "balanced",
      },
    },
  ];
  render(<AISettings admin />);
  await settle();
  tab("Cluster grants");
  click("Add grant");
  change("Connection", "route");
  change("Agent revision", "draft");
  change("Target pins", "core/v1/pods/prod/api/uid");
  change("Expires (local time)", "2099-02-01T00:00");
  fireEvent.click(body().getByLabelText(/Strict mode/));
  click("Save grant");
  await settle();
  const saved = calls.find((c) => c.path === "admin/policies" && c.body);
  expect(saved?.cluster).toBe("local");
  expect(saved?.body).toMatchObject({
    ...policies,
    operationId: expect.any(String),
    grants: [
      previous,
      {
        routeId: "route",
        routeRev: 2,
        assignments: [{ agentId: "draft", agentRev: 4, model: "m1" }],
        rules: [
          {
            effect: "allow",
            strict: true,
            profile: "balanced",
            actorIds: ["u1"],
            targets: ["core/v1/pods/prod/api/uid"],
            fields: ["event"],
            tools: ["events"],
          },
        ],
      },
    ],
  });
});

test("AI Settings keeps exact budget limits and binds the registration", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  render(<AISettings admin />);
  await settle();
  tab("Budgets");
  change("Starts (local time)", "2098-01-01T00:00");
  change("Ends (local time)", "2099-01-01T00:00");
  change("Calls", "10");
  change("Bytes", "9007199254740993");
  change("Tokens", "123");
  change("Cost limit (millionths, optional)", "9007199254740999");
  change("Currency (optional)", "usd");
  click("Create budget");
  await settle();
  expect(
    calls.find((c) => c.path === "admin/budgets" && c.body)?.body,
  ).toMatchObject({
    bindingId: "binding",
    calls: "10",
    bytes: "9007199254740993",
    tokens: "123",
    costMicros: "9007199254740999",
    currency: "USD",
  });
});

test("AI Settings masks server errors, reports disabled AI and retries explicitly", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  data["admin/connections"] = new Response(
    JSON.stringify({ error: { message: "other-user-key-canary", code: 404 } }),
    { status: 404 },
  );
  render(<AISettings admin />);
  await settle();
  expect(body().getByText(/AI is disabled/)).toBeTruthy();
  expect(document.body.textContent).not.toContain("other-user-key-canary");
  data["admin/connections"] = [];
  click("Try again");
  await settle();
  expect(body().getByRole("tab", { name: "Agents" })).toBeTruthy();
});

test("Saving an agent preserves its exact user and group names", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  const { agentConfig } = await import("@/lib/ai-editors.ts");
  const groups = ["CN=review,OU=engineering", "operators"];
  const actorIds = ["ext:user,team"];
  const config = {
    ...agentConfig(),
    name: "Payments",
    description: "Reviewer",
    instructions: "Check status",
    actorIds,
    groups,
    namespaces: ["prod"],
    clusterId: "local",
    bindingId: "binding",
    routeId: "route",
    routeRev: 1,
    model: "model",
  };
  data["admin/agents"] = [
    { id: "payments", state: "draft", revision: 2, activeRev: 0, config },
  ];
  data["admin/connections"] = [
    { id: "route", revision: 1, shared: true, hasCredential: true },
  ];
  render(<AISettings admin />);
  await settle();
  tab("Agents");
  click("Edit");
  click("Save draft");
  await settle();
  expect(
    calls.find((c) => c.path === "admin/agents/payments/draft")?.body,
  ).toMatchObject({ expectedRev: 2, config: { groups, actorIds } });
});

test("Changing strict mode preserves a group name with commas", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  const groups = ["CN=review,OU=engineering"];
  const rule = {
    effect: "allow",
    profile: "balanced",
    groups,
    namespaces: ["prod"],
    targets: ["core/v1/pods/prod/api/uid"],
    fields: ["event"],
    tools: ["events"],
    strict: false,
    expiresAt: "2099-01-01T00:00:00Z",
  };
  data["admin/policies"] = {
    ...policies,
    grants: [
      {
        id: "g",
        routeId: "route",
        routeRev: 1,
        agentId: "sre",
        agentRev: 1,
        model: "m",
        rules: [rule],
      },
    ],
  };
  render(<AISettings admin />);
  await settle();
  tab("Cluster grants");
  click("Edit grant");
  fireEvent.click(body().getByLabelText(/Strict mode/));
  click("Save grant");
  await settle();
  expect(
    calls.find((c) => c.path === "admin/policies" && c.body)?.body,
  ).toMatchObject({ grants: [{ rules: [{ groups, strict: true }] }] });
});

const routeForRollback = {
  id: "route",
  shared: true,
  revision: 2,
  hasCredential: true,
  kind: "openrouter",
};
const priorConfig = {
  name: "Prior configuration",
  clusterId: "local",
  bindingId: "binding",
  routeId: "route",
  routeRev: 2,
  model: "historical-model",
  fields: ["event"],
  tools: [{ id: "events", version: 1 }],
  actorIds: ["u1"],
  namespaces: ["prod"],
  maxLevel: 1,
  profile: "balanced",
};
for (const state of ["disabled", "published"]) {
  test(`Grant staging restores a ${state} agent from a compatible publication only`, async () => {
    const { default: AISettings } = await import("./AISettings.tsx");
    const head = {
      id: "agent",
      state,
      revision: 6,
      activeRev: state === "published" ? 6 : 0,
      config: { ...priorConfig, routeId: "replaced", model: "new-model" },
    };
    data["admin/connections"] = [
      routeForRollback,
      { ...routeForRollback, id: "another" },
    ];
    data["admin/agents"] = [head, { ...head, id: "unrelated" }];
    const historical = {
      ...head,
      state: "published",
      revision: 5,
      config: priorConfig,
    };
    data["admin/agents/agent/revisions"] = [
      head,
      historical,
      { ...historical, revision: 4, config: { ...priorConfig, routeRev: 1 } },
      {
        ...historical,
        revision: 3,
        config: { ...priorConfig, bindingId: "wrong" },
      },
      {
        ...historical,
        revision: 2,
        config: { ...priorConfig, clusterId: "wrong" },
      },
      { ...historical, revision: 1, state: "draft" },
    ];
    render(<AISettings admin />);
    await settle();
    tab("Cluster grants");
    click("Add grant");
    change("Connection", "route");
    expect(calls.some((c) => c.path.includes("revisions"))).toBe(false);
    fireEvent.click(body().getByLabelText("Stage a rollback"));
    change("Agent to restore", "agent");
    await settle();
    expect(
      calls.filter((c) => c.path.includes("revisions")).map((c) => c.path),
    ).toEqual(["admin/agents/agent/revisions"]);
    const sources = body().getByLabelText(
      "Published configuration",
    ) as HTMLSelectElement;
    expect(Array.from(sources.options, (o) => o.value)).toEqual(["", "5"]);
    change("Published configuration", "5");
    expect((body().getByLabelText("Model") as HTMLInputElement).value).toBe(
      "historical-model",
    );
    change("Target pins", "core/v1/pods/prod/api/uid");
    change("Expires (local time)", "2099-02-01T00:00");
    click("Save grant");
    await settle();
    expect(
      calls.find((c) => c.path === "admin/policies" && c.body)?.body,
    ).toMatchObject({
      grants: [
        {
          routeId: "route",
          routeRev: 2,
          assignments: [
            { agentId: "agent", agentRev: 7, model: "historical-model" },
          ],
          rules: [{ actorIds: ["u1"], fields: ["event"] }],
        },
      ],
    });
  });
}

test("Restored built-ins are grantable by stable ID, disabled built-ins and seed lookalikes are not", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  data["admin/connections"] = [routeForRollback];
  const restored = {
    id: "sre",
    state: "published",
    action: "rollback",
    revision: 3,
    activeRev: 3,
    config: { name: "SRE" },
  };
  data["admin/agents"] = [
    restored,
    { ...restored, id: "general", state: "disabled", activeRev: 0 },
    { ...restored, id: "other", action: "seed" },
  ];
  render(<AISettings admin />);
  await settle();
  tab("Cluster grants");
  click("Add grant");
  change("Connection", "route");
  const picker = body().getByLabelText("Agent revision") as HTMLSelectElement;
  expect(Array.from(picker.options, (o) => o.value)).toEqual(["", "sre"]);
  expect(picker.textContent).toContain("v3");
});

test("A different sign-in provider with the same user ID cannot see pending rollback data", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  const head = {
    id: "agent",
    state: "disabled",
    revision: 4,
    activeRev: 0,
    config: priorConfig,
  };
  const pending = Promise.withResolvers<unknown>();
  data["admin/connections"] = [routeForRollback];
  data["admin/agents"] = [head];
  data["admin/agents/agent/revisions"] = pending.promise;
  render(<AISettings admin />);
  await settle();
  tab("Cluster grants");
  click("Add grant");
  change("Connection", "route");
  fireEvent.click(body().getByLabelText("Stage a rollback"));
  change("Agent to restore", "agent");
  await settle();
  expect(body().getByText("Loading publication history…")).toBeTruthy();
  data["admin/agents"] = [];
  act(() => {
    useAuth().user.value = withSessionToken({ ...admin, provider: "oidc" });
  });
  pending.resolve([head, { ...head, state: "published", revision: 3 }]);
  await settle();
  expect(body().queryByLabelText("Published configuration")).toBeNull();
  expect(document.body.textContent).not.toContain("historical-model");
  expect(calls.filter((c) => c.path === "admin/agents")).toHaveLength(2);
});

test("A changed agent head blocks staging a rollback against a stale catalog", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  const head = {
    id: "agent",
    state: "disabled",
    revision: 4,
    activeRev: 0,
    config: priorConfig,
  };
  data["admin/connections"] = [routeForRollback];
  data["admin/agents"] = [head];
  data["admin/agents/agent/revisions"] = [
    { ...head, revision: 5, state: "published" },
    head,
  ];
  render(<AISettings admin />);
  await settle();
  tab("Cluster grants");
  click("Add grant");
  change("Connection", "route");
  fireEvent.click(body().getByLabelText("Stage a rollback"));
  change("Agent to restore", "agent");
  await settle();
  expect(body().getByText(/Agent history changed/)).toBeTruthy();
  expect(
    (body().getByRole("button", { name: "Save grant" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  expect(
    calls.find((c) => c.path === "admin/policies" && c.body),
  ).toBeUndefined();
});
