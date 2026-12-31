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
const { GovernanceHarness } = await import(
  "@/src/test-utils/GovernanceHarness.tsx"
);
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { switchCluster, currentTarget } = await import("@/lib/cluster.ts");
const originalTarget = currentTarget();
const admin = {
  aiEnabled: true,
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
    JSON.stringify({ sub: user.id, provider: user.provider, sid: "settings" }),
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
    "me/models": { governed: true },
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
test("an unavailable policy leaves administrators a path to disable tools and workflows", async () => {
  switchCluster("local", "local");
  useAuth().user.value = { ...withSessionToken(admin), aiEnabled: true };
  data["admin/policies"] = unavailable(503);
  render(<GovernanceHarness />);
  await settle();
  fireEvent.click(
    body().getByRole("button", { name: "Show disable controls" }),
  );
  await settle();
  expect(calls.some((c) => c.path === "admin/tools/mcp")).toBe(true);
  expect(calls.some((c) => c.path === "admin/workflows")).toBe(true);
  expect(
    (body().getByRole("button", { name: "New workflow" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  expect(
    (
      body().getByRole("button", {
        name: "Review new tool",
      }) as HTMLButtonElement
    ).disabled,
  ).toBe(true);
});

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

test("AI Preferences rechecks the reviewed model once and preserves exact personal usage", async () => {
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
  expect(body().getByText("Selected approved-model")).toBeTruthy();
  expect(calls.filter((c) => c.path === "me/settings")).toHaveLength(2);
  expect(calls.some((c) => c.path === "capabilities")).toBe(false);
  tab("Usage");
  expect(body().getAllByText("9007199254740993")).toHaveLength(3);
  expect(calls.some((c) => c.path.startsWith("admin/"))).toBe(false);
});

test("AI Settings saves retention with revision and clears results on role change", async () => {
  render(<GovernanceHarness />);
  await settle();
  tab("Retention");
  expect(
    calls.some((c) => c.path.startsWith("me/") && c.path !== "me/models"),
  ).toBe(false);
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
  render(<GovernanceHarness />);
  await settle();
  tab("Cluster grants");
  await settle();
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
  render(<GovernanceHarness />);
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
  data["admin/connections"] = new Response(
    JSON.stringify({ error: { message: "other-user-key-canary", code: 404 } }),
    { status: 404 },
  );
  render(<GovernanceHarness />);
  await settle();
  expect(body().getByText(/AI is disabled/)).toBeTruthy();
  expect(document.body.textContent).not.toContain("other-user-key-canary");
  data["admin/connections"] = [];
  click("Try again");
  await settle();
  expect(body().getByRole("tab", { name: "Routing" })).toBeTruthy();
});

test("Saving an agent preserves its exact user and group names", async () => {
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
  render(<GovernanceHarness />);
  await settle();
  click("Show optional features");
  tab("Agents");
  await settle();
  click("Edit");
  click("Save draft");
  await settle();
  expect(
    calls.find((c) => c.path === "admin/agents/payments/draft")?.body,
  ).toMatchObject({ expectedRev: 2, config: { groups, actorIds } });
});

for (const mode of ["selected", "single", "all"] as const) {
  test(`Cluster grants revoke ${mode} routes only after confirmation`, async () => {
    const grants = ["personal-a", "personal-b", "valid"].map((routeId) => ({
      id: `grant-${routeId}`,
      routeId,
      routeRev: 1,
      agentId: "sre",
      agentRev: 1,
      model: "m",
      rules: [],
    }));
    data["admin/policies"] = { ...policies, grants };
    render(<GovernanceHarness />);
    await settle();
    tab("Cluster grants");
    await settle();
    if (mode === "selected") {
      for (const grant of grants.slice(0, 2)) {
        fireEvent.click(
          body().getByLabelText(`Select grant for ${grant.routeId} v1`),
        );
      }
      click("Revoke selected (2)");
      expect(body().getByText("Revoke 2 selected grants?")).toBeTruthy();
      click("Cancel");
      click("Revoke selected (2)");
    } else if (mode === "single") {
      fireEvent.click(
        body().getAllByRole("button", { name: "Revoke grant" })[0],
      );
    } else {
      click("Revoke all grants");
    }
    const writes = () =>
      calls.filter((c) => c.path === "admin/policies" && c.body);
    expect(writes()).toHaveLength(0);
    click("Confirm revocation");
    await settle();
    expect(writes()).toHaveLength(1);
    expect(writes()[0].body).toMatchObject({
      ...policies,
      grants: mode === "all" ? [] : grants.slice(mode === "selected" ? 2 : 1),
    });
  });
}

test("refresh guards unsaved automatic workload reads until the checkbox is restored", async () => {
  const rule = {
    effect: "allow",
    profile: "restricted",
    targets: ["apps/v1/deployments/prod/api/uid"],
    namespaces: ["prod"],
    fields: ["prompt", "instructions", "output", "graph"],
    tools: ["dependency-graph"],
    expiresAt: model.expiresAt,
  };
  data["admin/connections"] = [{ ...routeForRollback, revision: 1 }];
  data["admin/agents"] = [
    {
      id: "sre",
      revision: 1,
      activeRev: 1,
      state: "published",
      config: { name: "SRE", maxLevel: 1, tools: [{ id: "dependency-graph" }] },
    },
  ];
  data["admin/policies"] = {
    ...policies,
    grants: [
      {
        id: "g",
        routeId: "route",
        routeRev: 1,
        rules: [rule],
        assignments: [
          {
            id: "a",
            agentId: "sre",
            agentRev: 1,
            model: model.model,
            defaultFor: ["workload"],
            autoReadWorkload: true,
          },
        ],
      },
    ],
  };
  render(<GovernanceHarness />);
  await settle();
  tab("Cluster grants");
  await settle();
  const toggle = () =>
    body().getByLabelText(/Allow read-only workload/) as HTMLInputElement;
  const previous = window.confirm;
  let prompts = 0;
  window.confirm = () => {
    prompts++;
    return false;
  };
  try {
    expect(toggle().checked).toBe(true);
    fireEvent.click(toggle());
    click("Refresh");
    await settle();
    expect(prompts).toBe(1);
    expect(toggle().checked).toBe(false);
    fireEvent.click(toggle());
    click("Refresh");
    await settle();
    expect(prompts).toBe(1);
    expect(calls.filter((c) => c.path === "admin/policies")).toHaveLength(2);
  } finally {
    window.confirm = previous;
  }
});

test("Changing strict mode preserves workload limits and a group name with commas", async () => {
  const groups = ["CN=review,OU=engineering"];
  const workload = {
    namespace: "prod",
    deployment: "api",
    serviceAccount: "app",
    images: ["registry.example/api:v1"],
    maxReplicas: 2,
    maxCpuMillis: 200,
    maxMemoryBytes: 268435456,
    ports: [8080],
  };
  const rule = {
    effect: "allow",
    profile: "balanced",
    groups,
    namespaces: ["prod"],
    targets: ["apps/v1/deployments/prod/api/absent"],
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
        agentId: "deployment",
        agentRev: 1,
        model: "m",
        workload,
        rules: [rule],
      },
    ],
  };
  render(<GovernanceHarness />);
  await settle();
  tab("Cluster grants");
  await settle();
  click("Edit grant");
  fireEvent.click(body().getByLabelText(/Strict mode/));
  click("Save grant");
  await settle();
  expect(
    calls.find((c) => c.path === "admin/policies" && c.body)?.body,
  ).toMatchObject({
    grants: [{ workload, rules: [{ groups, strict: true }] }],
  });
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
    render(<GovernanceHarness />);
    await settle();
    tab("Cluster grants");
    await settle();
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
    { ...restored, id: "deployment", config: { name: "Deployment" } },
    { ...restored, id: "general", state: "disabled", activeRev: 0 },
    { ...restored, id: "other", action: "seed" },
  ];
  render(<GovernanceHarness />);
  await settle();
  tab("Cluster grants");
  await settle();
  click("Add grant");
  change("Connection", "route");
  const picker = body().getByLabelText("Agent revision") as HTMLSelectElement;
  expect(Array.from(picker.options, (o) => o.value)).toEqual([
    "",
    "sre",
    "deployment",
  ]);
  expect(picker.textContent).toContain("v3");
});

test("A different sign-in provider with the same user ID cannot see pending rollback data", async () => {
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
  render(<GovernanceHarness />);
  await settle();
  tab("Cluster grants");
  await settle();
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
  expect(calls.filter((c) => c.path === "admin/agents")).toHaveLength(1);
});

test("A changed agent head blocks staging a rollback against a stale catalog", async () => {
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
  render(<GovernanceHarness />);
  await settle();
  tab("Cluster grants");
  await settle();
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

const personalConnection = {
  id: "mine",
  revision: 3,
  shared: false,
  kind: "openrouter",
  hasCredential: true,
  endpoint: "https://gateway.example.test",
};
function unavailable(status: number) {
  return new Response(
    JSON.stringify({
      error: { code: status, message: "sensitive-error-canary" },
    }),
    { status },
  );
}

for (const [path, status, section] of [
  ["me/settings", 503, "Preferences"],
  ["me/settings", 429, "Preferences"],
  ["me/usage", 503, "Usage"],
] as const) {
  test(`Personal key revocation survives ${path} HTTP ${status}`, async () => {
    const { default: AISettings } = await import("./AISettings.tsx");
    data["me/connections"] = [personalConnection];
    data[path] = unavailable(status);
    render(<AISettings admin={false} />);
    await settle();
    tab(section);
    expect(body().getByText(/unavailable/i)).toBeTruthy();
    expect(document.body.textContent).not.toContain("sensitive-error-canary");
    expect(calls.filter((c) => c.path === path)).toHaveLength(1);
    tab("Connections");
    click("Revoke");
    data["me/connections"] = [];
    data[path] = unavailable(status);
    click("Confirm revoke");
    await settle();
    expect(
      calls.filter((c) => c.path === "me/connections/mine").map((c) => c.body),
    ).toEqual([{ revision: 3 }]);
    expect(body().queryByRole("button", { name: "Revoke" })).toBeNull();
  });
}

test("An authorization failure in a personal section still blocks the entire settings view", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  data["me/connections"] = [personalConnection];
  data["me/usage"] = unavailable(403);
  render(<AISettings admin={false} />);
  await settle();
  expect(body().getByText(/Access denied/)).toBeTruthy();
  expect(body().queryByRole("tab")).toBeNull();
  expect(document.body.textContent).not.toContain(personalConnection.endpoint);
});

for (const [reason, models] of [
  ["strict mode", [{ ...model, strict: true }]],
  ["fields", [{ ...model, strict: false, fields: ["metadata"] }]],
  ["route revision", [{ ...model, strict: false, routeRev: 2 }]],
  ["model", [{ ...model, strict: false, model: "new-model" }]],
  ["permission removal", []],
] as const) {
  test(`Model selection clears stale details after a change in ${reason}`, async () => {
    const { default: AISettings } = await import("./AISettings.tsx");
    data["me/settings"] = {
      models: [{ ...model, strict: false }],
      gatewayOnly: true,
    };
    render(<AISettings admin={false} />);
    await settle();
    tab("Preferences");
    change("Allowed model", "0");
    expect(body().getByText(/Investigation consent/)).toBeTruthy();
    click("Select model");
    await settle();
    expect(body().getByText("Selected approved-model")).toBeTruthy();
    data["me/settings"] = { models, gatewayOnly: true };
    click("Select model");
    await settle();
    expect(document.body.textContent).not.toContain("Selected approved-model");
    expect(document.body.textContent).not.toContain("Investigation consent");
    expect(body().queryByLabelText("Allowed model")).toBeNull();
    expect(body().getByText(/Refresh.*review/i)).toBeTruthy();
    tab("Usage");
    tab("Preferences");
    expect(document.body.textContent).not.toContain("approved-model");
    expect(calls.filter((c) => c.path === "me/settings")).toHaveLength(3);
  });
}

test("A rate-limited recheck hides stale policy without retrying or blocking revocation", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  data["me/connections"] = [personalConnection];
  render(<AISettings admin={false} />);
  await settle();
  tab("Preferences");
  change("Allowed model", "0");
  data["me/settings"] = unavailable(429);
  click("Select model");
  await settle();
  expect(body().getByText(/Wait a moment before refreshing/)).toBeTruthy();
  expect(document.body.textContent).not.toContain("approved-model");
  expect(calls.filter((c) => c.path === "me/settings")).toHaveLength(2);
  tab("Connections");
  expect(body().getByRole("button", { name: "Revoke" })).toBeTruthy();
});

test("select a model privately without loading advanced settings", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  switchCluster("local", "local");
  const route = {
    id: "local-route",
    revision: 2,
    shared: true,
    owned: true,
    hasCredential: true,
    kind: "lm-studio",
    endpoint: "https://local.example/v1",
  };
  data["me/models"] = { governed: false, models: [], defaultRevision: 0 };
  data["admin/connections"] = [route];
  data["admin/model-access"] = {
    accessId: "choice",
    accessRev: 1,
    model: "meta/muse",
    billing: "shared_credential",
  };
  data["me/default-model"] = { revision: 1 };
  render(<AISettings admin />);
  await settle();
  expect(calls.some((c) => c.path === "admin/policies")).toBe(false);
  fireEvent.change(body().getByLabelText("Model ID"), {
    target: { value: "meta/muse" },
  });
  fireEvent.click(body().getByRole("button", { name: "Use model" }));
  await settle();
  expect(
    calls.find((c) => c.path === "admin/model-access")?.body,
  ).toMatchObject({
    model: "meta/muse",
    routeId: route.id,
    routeRev: 2,
    billing: "shared_credential",
    dataScope: "summaries",
    audience: [],
  });
  expect(calls.find((c) => c.path === "me/default-model")?.body).toMatchObject({
    revision: 0,
    accessId: "choice",
    accessRev: 1,
  });
  expect(calls.some((c) => c.path.includes("verify"))).toBe(false);
});

const savedChoice = {
  accessId: "choice",
  accessRev: 3,
  routeId: "template",
  routeRev: 2,
  endpoint: "https://private.example",
  model: "muse",
  billing: "personal_key",
  dataScope: "summaries",
  owned: true,
  audience: ["private-member"],
};
const savedCatalog = {
  models: [savedChoice],
  governed: false,
  defaultRevision: 5,
  defaultAccessId: "choice",
  defaultAccessRev: 3,
};
const template = {
  id: "template",
  revision: 2,
  shared: true,
  allowPersonal: true,
  owned: true,
  kind: "lm-studio",
  endpoint: savedChoice.endpoint,
};

test("changing the personal key for the current default saves only the payer", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  switchCluster("local", "local");
  data["me/models"] = savedCatalog;
  data["me/connections"] = ["payer-a", "payer-b"].map((id) => ({
    ...personalConnection,
    id,
    templateId: "template",
    templateRev: 2,
  }));
  data["me/default-model"] = { revision: 6 };
  render(<AISettings admin={false} />);
  await settle();
  change("Personal key", "payer-b");
  data["me/models"] = { ...savedCatalog, defaultRevision: 6 };
  click("Use model");
  await settle();
  expect(calls.filter((c) => c.body)).toHaveLength(1);
  expect(calls.find((c) => c.body)).toMatchObject({
    path: "me/default-model",
    body: {
      revision: 5,
      accessId: "choice",
      accessRev: 3,
      routeId: "payer-b",
      routeRev: 3,
    },
  });
  expect(body().getByText(/Saved personal key payer-b · v3/)).toBeTruthy();
});

for (const pending of [false, true]) {
  test(`cross-tab sign-out clears private settings while ${pending ? "saving" : "editing"}`, async () => {
    const { default: AISettings } = await import("./AISettings.tsx");
    switchCluster("local", "local");
    const previous = Object.getOwnPropertyDescriptor(
      window,
      "BroadcastChannel",
    );
    let logout = () => {};
    Object.defineProperty(window, "BroadcastChannel", {
      configurable: true,
      value: class {
        onmessage?: () => void;
        constructor(name: string) {
          if (name === "kc:sign-out") logout = () => this.onmessage?.();
        }
        close() {}
      },
    });
    try {
      const deferred = Promise.withResolvers<unknown>();
      data["me/models"] = savedCatalog;
      data["admin/connections"] = [
        template,
        { ...personalConnection, templateId: "template", templateRev: 2 },
      ];
      data["admin/model-access"] = deferred.promise;
      render(<AISettings admin />);
      await settle();
      const label = "Share with user IDs (one per line)";
      change(label, "draft-member");
      if (pending) {
        click("Save access and use model");
        await settle();
        expect(calls.some((c) => c.path === "admin/model-access")).toBe(true);
      }
      act(() => logout());
      expect(!!body().queryByLabelText(label)).toBe(false);
      expect(document.body.textContent).not.toContain(savedChoice.endpoint);
      deferred.resolve(savedChoice);
      await settle();
      expect(calls.some((c) => c.path === "me/default-model")).toBe(false);
      expect(document.body.textContent).not.toContain(savedChoice.endpoint);
    } finally {
      if (previous) Object.defineProperty(window, "BroadcastChannel", previous);
      else Reflect.deleteProperty(window, "BroadcastChannel");
    }
  });
}

test("cached AI settings drop private drafts and refresh the catalog on restore", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  switchCluster("local", "local");
  data["me/models"] = savedCatalog;
  data["admin/connections"] = [template];
  render(<AISettings admin />);
  await settle();
  const label = "Share with user IDs (one per line)";
  change(label, "draft-member");
  const transition = (type: string) =>
    act(() => {
      window.dispatchEvent(
        Object.assign(new window.Event(type), { persisted: true }),
      );
    });
  transition("pagehide");
  expect(!!body().queryByLabelText(label)).toBe(false);
  expect(document.body.textContent).not.toContain(savedChoice.endpoint);
  data["me/models"] = {
    ...savedCatalog,
    models: [{ ...savedChoice, audience: ["fresh-member"] }],
  };
  transition("pageshow");
  await settle();
  expect(calls.filter((c) => c.path === "me/models")).toHaveLength(2);
  expect((body().getByLabelText(label) as HTMLTextAreaElement).value).toBe(
    "fresh-member",
  );
});

test("governed Settings keeps connections and links to Operations without loading policies", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  render(<AISettings admin />);
  await settle();
  expect(
    body().getByRole("link", { name: "Governance" }).getAttribute("href"),
  ).toBe("/ai/operations#governance");
  expect(body().getByRole("button", { name: "Add connection" })).toBeTruthy();
  expect(body().queryByRole("tab")).toBeNull();
  expect(body().queryByText("AI setup")).toBeNull();
  expect(calls.map((c) => c.path)).toEqual(["me/models", "admin/connections"]);
});

test("fresh governance defers catalogs until the consuming section opens", async () => {
  data["me/models"] = { governed: false, models: [], defaultRevision: 0 };
  render(<GovernanceHarness />);
  await settle();
  expect(body().queryByText("AI setup")).toBeNull();
  expect(body().getByRole("tab", { name: "Diagnostics" })).toBeTruthy();
  expect(
    calls.some((c) => c.path === "admin/agents" || c.path === "admin/tools"),
  ).toBe(false);
  tab("Cluster grants");
  await settle();
  expect(calls.filter((c) => c.path === "admin/agents")).toHaveLength(1);
  expect(calls.some((c) => c.path === "admin/tools")).toBe(false);
  for (const name of ["Agents", "Tools", "Workflows"])
    expect(body().queryByRole("tab", { name })).toBeNull();
  click("Show optional features");
  for (const name of ["Agents", "Tools", "Workflows"])
    expect(body().getByRole("tab", { name })).toBeTruthy();
  expect(calls.some((c) => /workflows|mcp|memory|monitor/.test(c.path))).toBe(
    false,
  );
});

test("governance fails closed until the catalog confirms the cluster mode", async () => {
  data["me/models"] = unavailable(503);
  render(<GovernanceHarness />);
  await settle();
  expect(body().queryByRole("tab")).toBeNull();
  expect(calls.map((c) => c.path)).toEqual(["me/models"]);
  data["me/models"] = { governed: true };
  click("Try again");
  await settle();
  expect(body().getByText("AI setup")).toBeTruthy();
});

test("personal usage and optional memory remain available without legacy setup on a fresh install", async () => {
  const { default: AISettings } = await import("./AISettings.tsx");
  useAuth().user.value = withSessionToken(viewer);
  data["me/models"] = { governed: false, models: [], defaultRevision: 0 };
  data["me/settings"] = { models: [] };
  render(<AISettings admin={false} />);
  await settle();
  click("Usage and preferences");
  await settle();
  expect(document.body.textContent).not.toContain("cluster grant");
  tab("Preferences");
  expect(document.body.textContent).not.toContain("No models are available");
  expect(body().queryByRole("button", { name: "Memory" })).toBeNull();
  click("Show optional features");
  expect(body().getByRole("button", { name: "Memory" })).toBeTruthy();
  tab("Usage");
  expect(body().getAllByText("9007199254740993")).toHaveLength(3);
  expect(calls.some((c) => /admin|memory/.test(c.path))).toBe(false);
});

test("losing the admin role before catalog resolution prevents governance reads", async () => {
  const late = Promise.withResolvers<unknown>();
  data["me/models"] = late.promise;
  render(<GovernanceHarness />);
  await settle();
  act(() => {
    useAuth().user.value = withSessionToken(viewer);
  });
  late.resolve({ governed: true });
  await settle();
  expect(calls.map((c) => c.path)).toEqual(["me/models"]);
  expect(body().queryByRole("tab")).toBeNull();
});

test("a catalog outage lets administrators explicitly open only disable controls", async () => {
  data["me/models"] = unavailable(503);
  render(<GovernanceHarness />);
  await settle();
  expect(calls.map((c) => c.path)).toEqual(["me/models"]);
  click("Show disable controls");
  await settle();
  expect(calls.map((c) => c.path).sort()).toEqual([
    "admin/tools/mcp",
    "admin/workflows",
    "me/models",
  ]);
  expect(body().queryByRole("tab")).toBeNull();
  for (const name of ["New workflow", "Review new tool"])
    expect(body().getByRole("button", { name }).hasAttribute("disabled")).toBe(
      true,
    );
  expect(document.body.textContent).not.toContain("sensitive-error-canary");
});

for (const status of [403, 429, "malformed"] as const)
  test(`catalog ${status} keeps recovery and normal editors closed`, async () => {
    data["me/models"] =
      status === "malformed" ? { governed: "true" } : unavailable(status);
    render(<GovernanceHarness />);
    await settle();
    expect(body().getByText(/Model access could not be checked/)).toBeTruthy();
    expect(
      body().queryByRole("button", { name: "Show disable controls" }),
    ).toBeNull();
    expect(body().queryByRole("tab")).toBeNull();
    expect(calls.map((c) => c.path)).toEqual(["me/models"]);
  });

test("tools page only on request and abort on an identity change", async () => {
  const tools = Array.from({ length: 100 }, (_, i) => ({
    id: "tool-" + i,
    version: 1,
    effect: "read",
    field: "status",
  }));
  data["admin/tools"] = tools;
  const original = globalThis.fetch;
  const pages: { url: string; signal?: AbortSignal | null }[] = [];
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    if (input.includes("/ai/admin/tools?"))
      pages.push({ url: input, signal: init.signal });
    return original(input, init);
  }) as unknown as typeof fetch;
  render(<GovernanceHarness />);
  await settle();
  expect(pages).toHaveLength(0);
  click("Show optional features");
  tab("Agents");
  await settle();
  expect(pages).toHaveLength(1);
  expect(pages[0].url).toContain("offset=0");
  const next = Promise.withResolvers<unknown>();
  data["admin/tools"] = next.promise;
  click("Load more tools");
  await settle();
  expect(pages).toHaveLength(2);
  expect(pages[1].url).toContain("offset=100");
  act(() => {
    useAuth().user.value = withSessionToken(viewer);
  });
  expect(pages[1].signal?.aborted).toBe(true);
  next.resolve([{ ...tools[0], id: "obsolete-tool" }]);
  await settle();
  expect(document.body.textContent).not.toContain("obsolete-tool");
  expect(document.body.textContent).not.toContain("tool-0");
});

test("a denied next tools page closes the editor with the old catalog", async () => {
  data["admin/tools"] = Array.from({ length: 100 }, (_, i) => ({
    id: "tool-" + i,
    version: 1,
    effect: "read",
    field: "status",
  }));
  render(<GovernanceHarness />);
  await settle();
  click("Show optional features");
  tab("Agents");
  await settle();
  expect(body().getByRole("button", { name: "New agent" })).toBeTruthy();
  data["admin/tools"] = unavailable(403);
  click("Load more tools");
  await settle();
  expect(!!body().queryByRole("button", { name: "New agent" })).toBe(false);
  expect(document.body.textContent).not.toContain("sensitive-error-canary");
});
