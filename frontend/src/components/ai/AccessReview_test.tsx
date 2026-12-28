import { afterEach, beforeEach, expect, test } from "bun:test";
import {
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { AccessReview } = await import("./AccessReview.tsx");
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const original = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = original;
  setAccessToken(null);
  useAuth().user.value = null;
});
const policies = {
  clusterId: "local",
  generation: "local",
  bindingId: "pin",
  revision: 3,
  grants: [
    { id: "grant", routeId: "route", routeRev: 1, model: "model", rules: [] },
  ],
};
const scope = {
  model: "model",
  endpoint: "https://models.example/v1",
  targets: ["deployment/dev/web#uid"],
  groups: [["ops", "dev"], ["team"]],
  strict: true,
  budgetRequired: true,
  budgets: [
    { id: "cap", calls: "25", tokens: "9007199254740993", bytes: "98765" },
  ],
};
const calls: Record<string, unknown>[] = [];
const click = async (name: string) => {
  fireEvent.click(body().getByRole("button", { name }));
  await settle();
};
beforeEach(() => {
  calls.length = 0;
  useAuth().user.value = {
    id: "admin",
    username: "admin",
    provider: "local",
    kubernetesUsername: "admin",
    kubernetesGroups: [],
    roles: ["admin"],
    aiEnabled: true,
  };
  const payload = btoa(
    JSON.stringify({ sub: "admin", provider: "local", sid: "review" }),
  ).replaceAll("=", "");
  setAccessToken(`header.${payload}.signature`);
});
function mount(reverse = false, stale = false) {
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    const req = JSON.parse(String(init.body));
    calls.push(req);
    if (url.endsWith("apply")) return json({ policyRev: 4, reverse });
    return json({
      ...req,
      changes: reverse ? ["restore", "optional-budget"] : req.changes,
      available: reverse ? [] : ["optional-budget", "parent-targets"],
      before: reverse
        ? {
            ...scope,
            budgetRequired: false,
            actorIds: ["alice", "bob"],
            budgets: [{ ...scope.budgets[0], actorId: "bob" }],
          }
        : scope,
      after: scope,
      policyRev: stale ? 4 : 3,
      bindingId: "pin",
      generation: "local",
      routeRev: 1,
      digest: "proof",
      expiresAt: new Date(Date.now() + 60000).toISOString(),
    });
  }) as unknown as typeof fetch;
  return render(
    <AccessReview
      policies={policies}
      reviewed={reverse ? [{ grantId: "grant", policyRev: 3 }] : []}
      discard={() => true}
      reload={() => {}}
    />,
  );
}
test("preserves every restriction by default and requires confirmation after each new comparison", async () => {
  mount();
  expect(calls).toHaveLength(0);
  await click("Review simpler setup");
  expect(calls[0]).toEqual({ grantId: "grant", reverse: false, changes: [] });
  expect(document.body.textContent).toContain("9007199254740993");
  expect(document.body.textContent).toContain(
    "Blocked until a spending window is active",
  );
  expect(document.body.textContent).toContain("deployment/dev/web#uid");
  const toggle = async (label: RegExp) => {
    fireEvent.click(body().getByLabelText(label));
    await settle();
  };
  await toggle(/^Allow investigations/);
  await toggle(/^Confirm.*Allow investigations/);
  await toggle(/^Use all targets/);
  await click("Apply simpler setup");
  expect(calls).toHaveLength(3);
  await toggle(/^Confirm.*Use all targets/);
  await toggle(/^Confirm.*Allow investigations/);
  await click("Apply simpler setup");
  expect(calls[3]).toMatchObject({
    policyRev: 3,
    routeRev: 1,
    digest: "proof",
    confirmed: ["optional-budget", "parent-targets"],
  });
  expect(calls[3]).not.toHaveProperty("after");
});
test("requires explicit confirmation to restore an earlier setup", async () => {
  mount(true);
  await click("Review previous setup");
  expect(document.body.textContent).toContain(
    "Required for bob. Optional for other users",
  );
  expect(document.body.textContent).toContain(
    "One user's window cannot cover another user.",
  );
  await click("Restore previous setup");
  expect(calls).toHaveLength(1);
  for (const checkbox of body().getAllByRole("checkbox"))
    fireEvent.click(checkbox);
  await click("Restore previous setup");
  expect(calls[1]).toMatchObject({
    reverse: true,
    confirmed: ["restore", "optional-budget"],
  });
});
test("rejects a preview from another policy revision", async () => {
  mount(false, true);
  await click("Review simpler setup");
  expect(body().queryByText("Apply simpler setup")).toBeNull();
  expect(body().getByRole("alert")).toBeTruthy();
});
