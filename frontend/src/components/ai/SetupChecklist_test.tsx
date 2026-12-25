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
    id: "u",
    roles: ["admin"],
    username: "admin",
    provider: "local",
    kubernetesGroups: [],
    kubernetesUsername: "admin",
  };
  rows = {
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
test("saved connection resumes, catalog only runs on request and suggests a budget", async () => {
  render(<AISettings admin />);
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
  render(<AISettings admin />);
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
  render(<AISettings admin />);
  await settle();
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
