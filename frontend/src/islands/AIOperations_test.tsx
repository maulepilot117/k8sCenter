import { afterEach, beforeEach, expect, test } from "bun:test";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const original = globalThis.fetch;
setupDom({ browser: true });
const { useAuth } = await import("@/lib/auth.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { currentTarget, switchCluster } = await import("@/lib/cluster.ts");
const { settingsForRole } = await import("@/lib/nav.ts");
const { default: AIOperations } = await import("./AIOperations.tsx");
const id = "f3715ce5-ddfa-4fd3-a8f2-51c4f23ebeb8";
const target = "apps/v1/deployments/dev/web/abc";
const old = currentTarget();
const calls: { method: string; path: string; body: unknown }[] = [];
const overview = {
  clusterId: "local",
  generation: "local",
  admin: true,
  paused: false,
  monitoring: true,
  pressure: null,
  usage: null,
  backlog: 0,
  dropped: 2,
  jobs: [],
  monitors: [],
  approvals: [],
  submittedWrites: [],
  audit: [],
  findings: [],
  providers: [],
};
beforeEach(() => {
  calls.length = 0;
  switchCluster("local", "local");
  useAuth().user.value = {
    id: "a",
    roles: ["admin"],
    username: "alice",
    provider: "local",
    aiEnabled: true,
    kubernetesUsername: "alice",
    kubernetesGroups: [],
  };
  setAccessToken(
    `head.${btoa(JSON.stringify({ sub: "a", provider: "local", sid: "session" })).replaceAll("=", "")}.sig`,
  );
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const path = String(input).split("/v1/ai/")[1],
      method = init.method ?? "GET",
      data = JSON.parse(String(init.body ?? "null"));
    calls.push({ path, method, body: data });
    if (path === "operations") return json(overview);
    if (path === "monitors")
      return json({
        id,
        ownerId: "a",
        clusterId: "local",
        state: "draft",
        revision: 7,
        config: data,
        preview: {
          targets: [target],
          routeId: "approved-route",
          routeRev: 2,
          agentId: "sre",
          agentRev: 1,
          model: "demo",
          profile: "balanced",
          policyRev: 4,
          expiresAt: "2099-01-01T00:00:00Z",
          requiresApproval: true,
          prompt: "Private test prompt",
          calls: 1,
        },
      });
    if (method === "PATCH")
      return json({ id, clusterId: "local", state: "active", revision: 8 });
    return json({}, 404);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = original;
  act(() => {
    useAuth().user.value = null;
    setAccessToken(null);
    switchCluster(old.clusterId, old.generation);
  });
  history.replaceState(null, "", "/");
});
test("AI Operations is gated in the navigation", () => {
  for (const enabled of [true, false])
    expect(
      JSON.stringify(settingsForRole(false, enabled)).includes(
        "/ai/operations",
      ),
    ).toBe(enabled);
});
test("monitor requires bounded collection and review of the returned revision", async () => {
  render(<AIOperations />);
  await settle();
  const click = (name: string) =>
    fireEvent.click(body().getByRole("button", { name }));
  const fill = (label: string, value: string) =>
    fireEvent.change(body().getByLabelText(label), { target: { value } });
  click("New monitor");
  fill("Trigger", "continuous");
  fill("Target", "core/v1/pods/dev/web/abc");
  fill("Background identity", "oncall");
  fill("Grant ID", id);
  fireEvent.click(
    body().getByLabelText("I authorize these fields and destinations"),
  );
  const submit = () =>
    fireEvent.submit(body().getByRole("form", { name: "New monitor" }));
  submit();
  await settle();
  expect(calls.map((x) => x.method)).toEqual(["GET"]);
  expect(body().getByRole("alert").textContent).toMatch(/limit|interval/i);
  fill("Trigger", "alert");
  fill("Target", target);
  submit();
  await settle();
  expect(calls.at(-1)?.body).toMatchObject({
    source: "alert",
    fields: ["metadata", "output"],
    unattended: false,
    target,
  });
  expect(body().getByText(/Private test prompt/)).toBeTruthy();
  expect(body().getByText(/approved-route/)).toBeTruthy();
  click("Activate monitor");
  await settle();
  expect(calls.find((x) => x.method === "PATCH")).toEqual({
    path: `monitors/${id}`,
    method: "PATCH",
    body: { action: "activate", revision: 7 },
  });
});
test("stale cluster link does not open operations in another registration", async () => {
  history.replaceState(
    null,
    "",
    "/ai/operations?clusterId=local&generation=old&namespace=dev",
  );
  render(<AIOperations />);
  await settle();
  expect(body().getByRole("alert").textContent).toContain("cluster");
  expect(calls).toHaveLength(0);
});

const finding = {
  jobId: id,
  monitorId: "0c8f139d-c913-4f49-9a61-869584053da7",
  generation: "local",
  target,
  revision: 5,
  status: "complete",
  source: "alert",
  observedAt: "2026-01-01T00:00:00Z",
  expiresAt: "2099-01-01T00:00:00Z",
  finding: "Private evidence",
  prompt: "Private prompt",
  held: false,
  approved: false,
};
test("owner review opens a fresh scoped draft and never sends private text or writes", async () => {
  history.replaceState(null, "", `/ai/operations?finding=${id}`);
  const regular = globalThis.fetch;
  globalThis.fetch = (async (input: string, init: RequestInit) =>
    input.endsWith(`/findings/${id}`)
      ? json(finding)
      : regular(input, init)) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(body().getByText(finding.finding)).toBeTruthy();
  let detail: unknown;
  const listen = (e: Event) => {
    detail = (e as CustomEvent).detail;
  };
  window.addEventListener("kc:open-investigation", listen, { once: true });
  fireEvent.click(body().getByRole("button", { name: "Review proposal" }));
  expect(detail).toMatchObject({
    intent: "review-change",
    target: {
      namespace: "dev",
      name: "web",
      uid: "abc",
      clusterId: "local",
      generation: "local",
    },
  });
  expect(JSON.stringify(detail)).not.toContain("Private");
  expect(calls.some((c) => c.method !== "GET")).toBe(false);
  act(() => setAccessToken(null));
  expect(body().queryByText(finding.finding)).toBeNull();
});
test("late private responses after a cluster switch cannot populate the new page", async () => {
  history.replaceState(null, "", `/ai/operations?finding=${id}`);
  const regular = globalThis.fetch;
  const response = Promise.withResolvers<Response>();
  globalThis.fetch = (async (input: string, init: RequestInit) =>
    input.endsWith(`/findings/${id}`)
      ? response.promise
      : regular(input, init)) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  act(() => switchCluster("different", "new"));
  response.resolve(json(finding));
  await settle();
  expect(body().queryByText(finding.finding)).toBeNull();
});
test("global pause is explicit and distinguishes submitted installation writes from personal receipts", async () => {
  let paused = false;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    if (input.endsWith("/admin/pause") && init.method === "POST") {
      paused = true;
      return json({
        paused,
        canceled: 3,
        submittedWrites: [
          { id, state: "submitted", submittedAt: "2026-01-01T00:00:00Z" },
        ],
      });
    }
    return json({ ...overview, paused });
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  fireEvent.click(body().getByRole("button", { name: "Global pause" }));
  expect(paused).toBe(false);
  fireEvent.click(body().getByRole("button", { name: "Confirm pause" }));
  await settle();
  expect(paused).toBe(true);
  expect(body().getByText(/3 canceled/)).toBeTruthy();
  expect(body().getByText(id)).toBeTruthy();
  expect(body().getByText(/No submitted writes/)).toBeTruthy();
  expect(body().getByRole("button", { name: "Resume AI" })).toBeTruthy();
});
test("event link locks the exact target and does not list unrelated cluster activity", async () => {
  history.replaceState(
    null,
    "",
    "/ai/operations?clusterId=local&generation=local&namespace=dev&resource=deployments&name=web&uid=abc",
  );
  render(<AIOperations />);
  await settle();
  const input = body().getByLabelText("Target") as HTMLInputElement;
  expect(input.value).toBe(target);
  expect(input.readOnly).toBe(true);
  expect(body().queryByText("Audit activity")).toBeNull();
});

function mockHeldTransfer(getRevision: () => number) {
  const regular = globalThis.fetch;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    if (input.endsWith(`/findings/${id}`))
      return json({ ...finding, held: true, status: "waiting", finding: "" });
    if (input.endsWith(`/monitors/${finding.monitorId}`))
      return json({
        ownerId: "a",
        state: "active",
        id: finding.monitorId,
        revision: getRevision(),
        runs: [id],
        collectionStatus: { result: "sampled", nextAt: finding.expiresAt },
        clusterId: "local",
        preview: {
          prompt: "Monitor preview",
          routeId: "reviewed-route",
          routeRev: 4,
          model: "approved-model",
          profile: "balanced",
          targets: [target],
          requiresApproval: true,
          expiresAt: finding.expiresAt,
          calls: 1,
        },
        config: {
          target,
          source: "alert",
          fields: ["metadata", "output"],
          destinations: [],
          maintenance: [],
          budget: { outputTokens: 256 },
        },
      });
    if (input.endsWith("/approve")) {
      calls.push({
        method: "POST",
        path: input,
        body: JSON.parse(String(init.body)),
      });
      return json({ approved: true });
    }
    return regular(input, init);
  }) as unknown as typeof fetch;
}
test("held transfer needs current owner, matching revision and exact route before approval", async () => {
  history.replaceState(null, "", `/ai/operations?finding=${id}`);
  let revision = 6;
  mockHeldTransfer(() => revision);
  render(<AIOperations />);
  await settle();
  expect(body().queryByText("Approve this transfer")).toBeNull();
  expect(body().queryByText(finding.prompt)).toBeNull();
  revision = 5;
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(body().getByText(/reviewed-route/)).toBeTruthy();
  expect(body().getByText(finding.prompt)).toBeTruthy();
  fireEvent.click(
    body().getByRole("button", { name: "Approve this transfer" }),
  );
  await settle();
  const posts = calls.filter((c) => c.method === "POST");
  expect(posts).toHaveLength(1);
  expect(posts[0].path).toEndWith(
    `/monitors/${finding.monitorId}/runs/${id}/approve`,
  );
  expect(posts[0].body).toEqual({ revision: 5 });
});

test("the ninth monitor exposes held runs omitted from limited activity and rechecks consent", async () => {
  const monitors = Array.from({ length: 9 }, (_, i) => ({
    id: i === 8 ? finding.monitorId : id.slice(0, -1) + i,
    state: "active",
    revision: 5,
  }));
  globalThis.fetch = (async () =>
    json({
      ...overview,
      activityLimited: true,
      monitors,
    })) as unknown as typeof fetch;
  let reads = 0;
  mockHeldTransfer(() => {
    reads++;
    return 5;
  });
  render(<AIOperations />);
  await settle();
  fireEvent.click(
    body().getAllByRole("button", { name: "Inspect monitor" })[8],
  );
  await settle();
  expect(body().getByText(/sampled/)).toBeTruthy();
  expect(body().queryByText(finding.prompt)).toBeNull();
  fireEvent.click(body().getByRole("button", { name: `Open run ${id}` }));
  await settle();
  expect(reads).toBe(2);
  expect(body().getByText(finding.prompt)).toBeTruthy();
  fireEvent.click(
    body().getByRole("button", { name: "Approve this transfer" }),
  );
  await settle();
  expect(calls.at(-1)?.path).toEndWith(
    `/monitors/${finding.monitorId}/runs/${id}/approve`,
  );
  expect(body().queryByText(finding.prompt)).toBeNull();
});

test("pressure reports dispatch state during high samples and limited recovery", async () => {
  const pressure = {
    observedAt: finding.observedAt,
    lastWorkerAt: finding.observedAt,
    cpuBusy: 99,
    memoryAvailable: 1,
    processRSSBytes: 100,
    ioWait: 0,
    dbP95Ms: 2,
    paused: false,
    recovering: false,
    stale: false,
    unavailable: false,
    kubernetesPressure: false,
  };
  globalThis.fetch = (async () =>
    json({ ...overview, pressure })) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(body().getByText("Unthrottled")).toBeTruthy();
  pressure.paused = true;
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(body().getByText(/Background dispatch paused/)).toBeTruthy();
  Object.assign(pressure, {
    cpuBusy: 5,
    memoryAvailable: 80,
    recovering: true,
  });
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(body().getByText("Recovering")).toBeTruthy();
  expect(body().getByText(/Background dispatch limited/)).toBeTruthy();
  expect(body().queryByText(/Background dispatch paused/)).toBeNull();
});
