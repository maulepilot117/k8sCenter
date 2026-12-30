import { afterEach, beforeEach, expect, test } from "bun:test";
import {
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";
import { currencyMicros, showMoney } from "./setup.ts";

setupDom({ browser: true });
const { GovernanceHarness } = await import(
  "@/src/test-utils/GovernanceHarness.tsx"
);
const { useAuth } = await import("@/lib/auth.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { default: AISettings } = await import("@/src/islands/AISettings.tsx");
const original = globalThis.fetch;
const calls: { path: string; value: Record<string, unknown> }[] = [];
const route = {
  id: "abc",
  kind: "anthropic",
  endpoint: "https://api.anthropic.com",
  shared: true,
  revision: 1,
  hasCredential: true,
};
const assignment = { id: "first", agentId: "sre", agentRev: 1, model: "trial" };
const pin = "apps/v1/deployments/k8scenter/web/uid";
const grant = {
  id: "g",
  routeId: "abc",
  routeRev: 1,
  assignments: [assignment],
  rules: [
    {
      effect: "allow",
      expiresAt: "2099-01-01",
      targets: [pin],
      namespaces: ["k8scenter"],
      fields: ["status"],
    },
  ],
};
const policies = {
  clusterId: "local",
  generation: "local",
  bindingId: "b",
  revision: 2,
  grants: [],
};
const snapshot = {
  model: "trial",
  routeId: "abc",
  routeRev: 1,
  contextLimit: 8192,
  streaming: true,
};
let rows: Record<string, unknown>;
const click = (name: string) =>
  fireEvent.click(body().getByRole("button", { name }));
beforeEach(() => {
  setAccessToken(
    "eyJhbGciOiJIUzI1NiJ9." +
      btoa(
        JSON.stringify({ sub: "u", provider: "local", sid: "setup" }),
      ).replace(/=+$/, "") +
      ".c2ln",
  );
  calls.length = 0;
  useAuth().user.value = {
    aiEnabled: true,
    id: "u",
    roles: ["admin"],
    username: "admin",
    provider: "local",
    kubernetesGroups: [],
    kubernetesUsername: "admin",
  };
  rows = {
    "me/models": { governed: true },
    "admin/connections": [route],
    "admin/policies": policies,
    "admin/models": { capabilities: [] },
    "admin/models/discover": {
      models: [{ model: "trial", contextLimit: 8192 }],
    },
  };
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const path = String(input).split("/api/v1/ai/")[1]?.split("?")[0] ?? "";
    calls.push({ path, value: JSON.parse(String(init.body ?? "{}")) });
    return json(rows[path] ?? []);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = original;
  useAuth().user.value = null;
  setAccessToken(null);
});
test("private endpoints explain HTTPS and reject a loopback address before submitting", async () => {
  render(<AISettings admin />);
  await settle();
  click("Add connection");
  const change = (name: string, value: string) =>
    fireEvent.change(body().getByLabelText(name), { target: { value } });
  const save = () => body().getByRole("button", { name: "Save connection" });
  change("Provider", "lm-studio");
  change("Endpoint", "http://localhost:1234/v1");
  expect(body().getByText(/Use HTTPS/)).toBeTruthy();
  expect(save().hasAttribute("disabled")).toBe(true);
  change("Endpoint", "https://127.0.0.1/v1");
  expect(body().getByText(/backend pod/)).toBeTruthy();
  change("Endpoint", "https://demo:secret@host.test/v1?key=private");
  expect(save().hasAttribute("disabled")).toBe(true);
  expect(document.body.textContent).not.toContain("secret@host");
  change("Endpoint", "https://model.test/v1");
  expect(save().hasAttribute("disabled")).toBe(false);
  expect(body().getByText(/destinations.json/)).toBeTruthy();
  change("Provider", "ollama");
  expect(body().getByText(/native base/)).toBeTruthy();
  change("Provider", "anthropic");
  expect(body().queryByText(/destinations.json/)).toBeNull();
});

test("an approved Ollama proxy ending in /models can rotate its key", async () => {
  const endpoint = "https://proxy.example/models";
  rows["admin/connections"] = [
    { ...route, kind: "ollama", endpoint, trustRef: "internal" },
  ];
  render(<AISettings admin />);
  await settle();
  click("Replace");
  expect(body().getByText(/Check the base URL/)).toBeTruthy();
  const save = body().getByRole("button", { name: "Save connection" });
  expect(save.hasAttribute("disabled")).toBe(false);
  fireEvent.change(body().getByLabelText("API key"), {
    target: { value: "fixture-only" },
  });
  fireEvent.click(save);
  await settle();
  expect(
    calls.find((c) => c.path === "admin/connections/abc")?.value,
  ).toMatchObject({ endpoint, kind: "ollama", revision: 1 });
});
test("local routing lists only current verified reports and guides operator approval without outbound discovery", async () => {
  rows["admin/connections"] = [
    {
      ...route,
      kind: "lm-studio",
      endpoint: "https://model.test/v1",
      trustRef: "internal",
    },
  ];
  rows["admin/models"] = {
    capabilities: [
      snapshot,
      { ...snapshot, model: "meta/demo" },
      { ...snapshot, model: "old", routeRev: 2 },
      { ...snapshot, model: "other", routeId: "elsewhere" },
      { ...snapshot, model: "incomplete", streaming: false },
      { ...snapshot, model: "demo:" + "a".repeat(252) },
    ],
  };
  render(<GovernanceHarness />);
  await settle();
  click("Find models");
  const select = body().getByLabelText("Verified models") as HTMLSelectElement;
  expect(Array.from(select.querySelectorAll("option"), (o) => o.value)).toEqual(
    ["", "trial", "meta/demo"],
  );
  fireEvent.change(select, { target: { value: "meta/demo" } });
  expect(
    body().getByText(/Streaming and the context limit are verified/),
  ).toBeTruthy();
  const binding = JSON.parse(
    body().getByLabelText("Provider approval template").textContent!,
  );
  expect(binding.routes[0]).toMatchObject({
    routeId: "abc",
    revision: 1,
    model: "meta/demo",
    endpoint: "https://model.test/v1",
    kind: "lm-studio",
    auth: "bearer",
  });
  expect(body().queryByText("Fetch models")).toBeNull();
  expect(
    calls.filter(
      (c) => c.path.includes("discover") || c.path.includes("verify"),
    ),
  ).toHaveLength(0);
});

test("an incompatible sole report explains the error without an approval template", async () => {
  rows["admin/connections"] = [
    { ...route, kind: "vllm", endpoint: "https://model.test/v1" },
  ];
  rows["admin/models"] = {
    capabilities: [{ ...snapshot, model: "demo:" + "a".repeat(252) }],
  };
  render(<GovernanceHarness />);
  await settle();
  click("Change model");
  expect(body().getByText(/256 characters/)).toBeTruthy();
  expect(body().queryByLabelText("Provider approval template")).toBeNull();
  expect(body().queryByText("Streaming verified")).toBeNull();
});
test("Ollama needs internal trust before generating an approval", async () => {
  rows["admin/connections"] = [
    { ...route, kind: "ollama", endpoint: "https://model.test" },
  ];
  rows["admin/models"] = { capabilities: [snapshot] };
  render(<GovernanceHarness />);
  await settle();
  click("Change model");
  expect(
    body().getByText(/Ollama requires a private destination/),
  ).toBeTruthy();
  expect(body().queryByLabelText("Provider approval template")).toBeNull();
});
test("local setup rejects Ollama paths and source overrides and separates operator verification from paid tests", async () => {
  rows["admin/connections"] = [
    {
      ...route,
      kind: "ollama",
      endpoint: "https://model.test",
      trustRef: "internal",
    },
  ];
  render(<GovernanceHarness />);
  await settle();
  click("Find models");
  const change = (value: string) =>
    fireEvent.change(body().getByLabelText("Enter model ID manually"), {
      target: { value },
    });
  for (const invalid of [
    "meta\\demo",
    "meta/demo:latest",
    "demo-cloud",
    "demo:cloud",
    "demo:LOCAL",
    "demo:v1-cloud",
    "pull",
    "demo:.-",
  ]) {
    change(invalid);
    expect(body().getByText(/bare local name/)).toBeTruthy();
    expect(
      body()
        .getByRole("button", { name: "Use this model" })
        .hasAttribute("disabled"),
    ).toBe(true);
  }
  change("demo:latest");
  click("Use this model");
  expect(body().getByText("View import steps")).toBeTruthy();
  expect(
    body().getByLabelText("Provider approval template").textContent,
  ).toContain('"localOnly": true');
  fireEvent.click(body().getByLabelText(/uses the no-auth sentinel/));
  expect(
    JSON.parse(body().getByLabelText("Provider approval template").textContent!)
      .routes[0].auth,
  ).toBe("none");
  expect(body().getByText(/import-ai-model/)).toBeTruthy();
  expect(body().queryByText("Review test")).toBeNull();
});
test("saved connection resumes, catalog only runs on request and suggests a budget", async () => {
  render(<GovernanceHarness />);
  await settle();
  expect(body().getByText("AI setup")).toBeTruthy();
  expect(calls.some((c) => c.path.includes("discover"))).toBe(false);
  click("Find models");
  expect(
    body().getByRole("tab", { name: "Routing" }).getAttribute("aria-selected"),
  ).toBe("true");
  click("Fetch models");
  await settle();
  expect(calls.find((c) => c.path.endsWith("discover"))?.value).toEqual({
    routeId: "abc",
    routeRev: 1,
  });
  fireEvent.change(body().getByLabelText("Discovered models"), {
    target: { value: "trial" },
  });
  click("Set limits");
  click("Fill in example limits");
  expect(
    (body().getByLabelText("Tokens") as HTMLInputElement).value,
  ).toBeTruthy();
  expect(
    calls.find((c) => c.path === "admin/budgets" && c.value.calls),
  ).toBeUndefined();
});
test("shared access does not require a personal key or show a disabled button", async () => {
  rows["me/settings"] = {
    models: [{ ...assignment, routeId: "abc", routeRev: 1 }],
    incomplete: false,
  };
  render(<AISettings admin={false} />);
  await settle();
  expect(body().getByText("Shared access")).toBeTruthy();
  expect(body().getByText(/No personal key is needed/)).toBeTruthy();
  expect(
    body()
      .getByRole("link", { name: "Open AI workspace" })
      .getAttribute("href"),
  ).toBe("/ai");
  expect(body().queryByRole("button", { name: "Add connection" })).toBeNull();
  expect(calls.some((c) => c.path.startsWith("admin/"))).toBe(false);
});
test("decimal spending limits keep exact millionths up to the database maximum", () => {
  for (const amount of [
    "0.01",
    "12.34",
    "9007199254.740999",
    "9223372036854.775807",
  ]) {
    expect(showMoney(currencyMicros(amount))).toBe(amount);
  }
  for (const invalid of ["9223372036854.775808", "1.0000001", "1e3", "-1"])
    expect(currencyMicros(invalid)).toBe("");
});
test("expired access or a replaced connection requires a new access check", async () => {
  rows["admin/policies"] = {
    ...policies,
    grants: [
      { ...grant, rules: [{ ...grant.rules[0], expiresAt: "2000-01-01" }] },
    ],
  };
  rows["admin/models"] = { capabilities: [snapshot] };
  render(<GovernanceHarness />);
  await settle();
  expect(body().getByText("Check expiry or level")).toBeTruthy();
  expect(
    (body().getByRole("button", { name: "Check access" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  rows["admin/connections"] = [{ ...route, revision: 2 }];
  setAccessToken(
    "e30." +
      btoa(
        JSON.stringify({ sub: "u", provider: "local", sid: "replacement" }),
      ).replace(/=+$/, "") +
      ".c2ln",
  );
  await settle();
  expect(body().queryByText("Streaming verified")).toBeNull();
  expect(calls.some((c) => c.path.endsWith("verify"))).toBe(false);
});
test("an active grant requires server eligibility, fresh worker, and sufficient remaining budget", async () => {
  rows["admin/policies"] = { ...policies, grants: [grant] };
  rows["admin/budgets"] = [
    {
      startsAt: "2025-01-01",
      endsAt: "2099-01-01",
      calls: "10",
      tokens: "90000",
      bytes: "10000000",
    },
  ];
  rows["admin/models"] = { capabilities: [snapshot] };
  const pressure = {
    lastWorkerAt: new Date().toISOString(),
    lastInteractiveWorkerAt: "",
  };
  rows.operations = {
    clusterId: "local",
    generation: "local",
    admin: true,
    paused: false,
    pressure,
  };
  const result = {
    model: snapshot,
    agentId: "sre",
    agentRev: 1,
    expiresAt: "2099-01-01",
    level: 1,
    tools: ["dependency-graph"],
    fields: ["graph", "instructions", "prompt", "output"],
    targets: [pin],
    providerBound: true,
    inCatalog: true,
    minimumBytes: 500,
    byteCeiling: 1048576,
    capacity: {
      calls: "3",
      tokens: "8000",
      bytes: "2000000",
      requiresPrice: false,
    },
  };
  rows["admin/models/readiness"] = result;
  render(<GovernanceHarness />);
  await settle();
  click("Review readiness");
  click("Check access");
  await settle();
  expect(body().getByText(/No recent interactive/)).toBeTruthy();
  pressure.lastInteractiveWorkerAt = pressure.lastWorkerAt;
  click("Check access");
  await settle();
  expect(body().getByText(/remaining budget cannot cover/)).toBeTruthy();
  expect(body().queryByRole("button", { name: "Open deployment" })).toBeNull();
  result.capacity.tokens = "90000";
  for (const bytes of ["1", "499"]) {
    result.capacity.bytes = bytes;
    click("Check access");
    await settle();
    expect(body().getByText(/remaining budget cannot cover/)).toBeTruthy();
    expect(
      body().queryByRole("button", { name: "Open deployment" }),
    ).toBeNull();
  }
  result.inCatalog = false;
  result.capacity.bytes = "65536";
  click("Check access");
  await settle();
  expect(body().getByText(/model picker/)).toBeTruthy();
  expect(body().queryByRole("button", { name: "Open deployment" })).toBeNull();
  result.inCatalog = true;
  result.providerBound = false;
  click("Check access");
  await settle();
  expect(body().getByText(/installation approval/)).toBeTruthy();
  result.providerBound = true;
  click("Check access");
  await settle();
  expect(body().getByRole("button", { name: "Open deployment" })).toBeTruthy();
  expect(body().getByText("Check preview size")).toBeTruthy();
  expect(body().queryByText("Ready for you")).toBeNull();
  result.capacity.bytes = "2000000";
  click("Check access");
  await settle();
  expect(body().getByText("Ready for you")).toBeTruthy();
  expect(document.querySelector("details")?.open).toBe(true);
  rows["admin/models/readiness"] = { ...result, agentRev: 2 };
  click("Check access");
  await settle();
  expect(body().queryByRole("button", { name: "Open deployment" })).toBeNull();
});

test("verification keeps the current setup open for the first access check", async () => {
  rows["admin/policies"] = { ...policies, grants: [grant] };
  rows["admin/budgets"] = [{ startsAt: "2025-01-01", endsAt: "2099-01-01" }];
  rows["admin/models/verify"] = {
    confirmation: "one-use",
    prompt: "test",
    destination: route.endpoint,
    expiresAt: "2099-01-01",
  };
  render(<GovernanceHarness />);
  await settle();
  click("Verify model");
  click("Review test");
  await settle();
  rows["admin/models/verify"] = { verified: true, usageKnown: true };
  rows["admin/models"] = { capabilities: [snapshot] };
  click("Approve and run once");
  await settle();
  expect(body().getByText("Streaming verified")).toBeTruthy();
  expect(body().getByRole("button", { name: "Check access" })).toBeTruthy();
  click("Refresh");
  await settle();
  expect(body().getByText("Streaming verified")).toBeTruthy();
  expect(calls.filter((c) => c.path === "admin/models/verify")).toHaveLength(2);
});
