import { afterEach, beforeEach, expect, test } from "bun:test";
import type { SimulationResult } from "@/lib/ai-api.ts";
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
test("Operations keeps both queues and the installation overview", async () => {
  render(<AIOperations />);
  await settle();
  for (const name of [
    "AI Operations",
    "Monitors",
    "Findings",
    "Approvals",
    "Audit activity",
  ])
    expect(body().getByRole("heading", { name })).toBeTruthy();
});

test("Monitors opens the editor alongside findings without unrelated activity", async () => {
  render(<AIOperations view="monitors" />);
  await settle();
  expect(body().getByRole("heading", { name: "AI Monitors" })).toBeTruthy();
  expect(body().getByRole("heading", { name: "Findings" })).toBeTruthy();
  expect(body().queryByText("Approvals")).toBeNull();
  expect(body().queryByText("Audit activity")).toBeNull();
  expect(body().queryByText("Global pause")).toBeNull();
  fireEvent.click(body().getByRole("button", { name: "New monitor" }));
  expect(body().getByRole("form", { name: "New monitor" })).toBeTruthy();
  expect(calls.map((call) => call.path)).toEqual(["operations"]);
});
test("Approvals rejects monitor editor links before reading cluster data", async () => {
  history.replaceState(
    null,
    "",
    "/ai/approvals?clusterId=local&generation=local&namespace=dev",
  );
  render(<AIOperations view="approvals" />);
  await settle();
  expect(
    body().getByRole("alert").querySelector("a")?.getAttribute("href"),
  ).toBe("/ai/approvals");
  expect(calls).toHaveLength(0);
});

test("remediation canary is optional and visible only to admins after opt-in", async () => {
  const canary = { requested: true, state: "running" };
  const auth = useAuth();
  const user = auth.user.value;
  if (!user) throw new Error("Missing test user");
  for (const { data, roles } of [
    { data: overview, roles: user.roles },
    { data: { ...overview, admin: false, canary }, roles: user.roles },
    {
      data: { ...overview, canary: { ...canary, requested: false } },
      roles: user.roles,
    },
    { data: { ...overview, canary }, roles: [] },
  ]) {
    auth.user.value = { ...user, roles };
    globalThis.fetch = (async () => json(data)) as unknown as typeof fetch;
    const view = render(<AIOperations />);
    await settle();
    expect(body().queryByText("Remediation canary")).toBeNull();
    expect(body().queryByText("Stop canary")).toBeNull();
    view.unmount();
  }
});

test("locked canary explains the independent review requirement without controls or extra reads", async () => {
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    calls.push({ path: input, method: init.method ?? "GET", body: init.body });
    return json({
      ...overview,
      canary: { requested: true, state: "locked", reason: "awaiting_review" },
    });
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(
    body().getByRole("heading", { name: "Remediation canary" }),
  ).toBeTruthy();
  expect(body().getByText("Locked")).toBeTruthy();
  expect(body().getByText(/Awaiting independent safety review/)).toBeTruthy();
  expect(body().queryByRole("button", { name: /canary/i })).toBeNull();
  expect(calls.map((c) => c.path)).toEqual(["/api/v1/ai/operations"]);
});

test("Stop stays available during a paused refresh and a late snapshot cannot undo it", async () => {
  const pending = Promise.withResolvers<Response>();
  const running = {
    ...overview,
    paused: true,
    canary: { requested: true, state: "running" },
  };
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    calls.push({ path: input, method: init.method ?? "GET", body: init.body });
    if (input.endsWith("/operations"))
      return calls.length === 1 ? json(running) : pending.promise;
    const headers = new Headers(init.headers);
    if (
      headers.get("X-Requested-With") !== "XMLHttpRequest" ||
      headers.get("X-Cluster-ID") !== "local"
    )
      return json({}, 403);
    return json({
      requested: true,
      state: "stopped",
      reason: "operator_stop",
      operationId: id,
    });
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(body().getByText("Running")).toBeTruthy();
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  fireEvent.click(body().getByRole("button", { name: "Stop canary" }));
  await settle();
  expect(calls.at(-1)).toEqual({
    method: "POST",
    path: "/api/v1/ai/admin/remediation/stop",
    body: "{}",
  });
  expect(body().getByText("Stopped")).toBeTruthy();
  pending.resolve(json(running));
  await settle();
  expect(body().getByText(/Stopped by an operator/)).toBeTruthy();
  expect(body().getByText(id)).toBeTruthy();
  expect(body().queryByRole("button", { name: /canary/i })).toBeNull();
  expect(body().getByRole("button", { name: "Resume AI" })).toBeTruthy();
});

test("a rate-limited overview refresh cannot abort a pending Stop", async () => {
  const pending = Promise.withResolvers<Response>();
  let stopping = false;
  let signal: AbortSignal | null | undefined;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    if (input.endsWith("/operations"))
      return stopping
        ? json({}, 429)
        : json({ ...overview, canary: { requested: true, state: "running" } });
    signal = init.signal;
    stopping = true;
    return pending.promise;
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  fireEvent.click(body().getByRole("button", { name: "Stop canary" }));
  await settle();
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(signal?.aborted).toBe(false);
  pending.resolve(
    json({ requested: true, state: "stopped", reason: "operator_stop" }),
  );
  await settle();
  expect(body().getByText(/Stopped by an operator/)).toBeTruthy();
});

test("a transient overview outage preserves Stop until access is denied", async () => {
  let status = 200;
  const running = {
    ...overview,
    canary: { requested: true, state: "running" },
  };
  globalThis.fetch = (async () =>
    json(status === 200 ? running : {}, status)) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(body().getByText("Running")).toBeTruthy();
  status = 503;
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(body().getByText(/Current status unavailable/)).toBeTruthy();
  expect(body().queryByText("Running")).toBeNull();
  expect(body().getByRole("button", { name: "Stop canary" })).toBeTruthy();
  status = 403;
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(body().queryByText("Remediation canary")).toBeNull();
});

test("a late Stop response cannot replace a fresh lock or expose a previous receipt", async () => {
  const pending = Promise.withResolvers<Response>();
  let posts = 0;
  globalThis.fetch = (async (input: string) => {
    if (input.endsWith("/operations"))
      return json({
        ...overview,
        canary: { requested: true, state: posts ? "locked" : "ready" },
      });
    posts++;
    return pending.promise;
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  const stop = body().getByRole("button", { name: "Stop canary" });
  fireEvent.click(stop);
  fireEvent.click(stop);
  fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  await settle();
  expect(posts).toBe(1);
  expect(body().getByText("Locked")).toBeTruthy();
  pending.resolve(json({ requested: true, state: "stopped", operationId: id }));
  await settle();
  expect(body().queryByText(id)).toBeNull();
  expect(body().getByText("Locked")).toBeTruthy();
});

test("failed or unconfirmed Stop leaves the ready canary stoppable and discards a late result after switching", async () => {
  const pending = Promise.withResolvers<Response>();
  let posts = 0;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    if (input.endsWith("/operations")) {
      const cluster = new Headers(init.headers).get("X-Cluster-ID");
      return cluster === "local"
        ? json({ ...overview, canary: { requested: true, state: "ready" } })
        : json({ ...overview, clusterId: cluster, generation: "new" });
    }
    posts++;
    if (posts === 1) return json({}, 503);
    if (posts === 2) return json({ requested: true, state: "running" });
    return pending.promise;
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(body().getByText("Ready")).toBeTruthy();
  for (const pass of [1, 2]) {
    fireEvent.click(body().getByRole("button", { name: "Stop canary" }));
    await settle();
    expect(posts).toBe(pass);
    expect(body().getByRole("alert").textContent).toContain(
      "Could not confirm the stop.",
    );
  }
  fireEvent.click(body().getByRole("button", { name: "Stop canary" }));
  await settle();
  expect(posts).toBe(3);
  act(() => switchCluster("different", "new"));
  pending.resolve(json({ requested: true, state: "stopped", operationId: id }));
  await settle();
  expect(body().queryByText(id)).toBeNull();
  expect(body().queryByText("Remediation canary")).toBeNull();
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
test("Approvals links to workspace reviews and opens monitor consent in place", async () => {
  mockHeldTransfer(() => 5);
  const regular = globalThis.fetch;
  globalThis.fetch = (async (input: string, init: RequestInit) =>
    input.endsWith("/operations")
      ? json({
          ...overview,
          admin: false,
          approvals: [
            { id, kind: "monitor", expiresAt: finding.expiresAt },
            {
              id: finding.monitorId,
              kind: "plan",
              expiresAt: finding.expiresAt,
            },
          ],
        })
      : regular(input, init)) as unknown as typeof fetch;
  render(<AIOperations view="approvals" />);
  await settle();
  expect(body().getByRole("heading", { name: "AI Approvals" })).toBeTruthy();
  expect(body().queryByText("New monitor")).toBeNull();
  expect(body().queryByText("Audit activity")).toBeNull();
  expect(
    body().getByRole("link", { name: "Review plan" }).getAttribute("href"),
  ).toBe(`/ai#plan-${finding.monitorId}`);
  fireEvent.click(body().getByRole("button", { name: "Review transfer" }));
  await settle();
  expect(body().getByText(finding.prompt)).toBeTruthy();
  expect(
    body().getByRole("button", { name: "Approve this transfer" }),
  ).toBeTruthy();
  expect(calls.filter((c) => c.method === "POST")).toHaveLength(0);
});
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

async function inspectForSimulation(
  flags: { admin?: boolean; simulation?: boolean; paused?: boolean } = {
    simulation: true,
  },
  monitor = { target, ownerId: "a", state: "active" },
  respond?: (result: SimulationResult) => Response | Promise<Response>,
) {
  const status = { id, revision: 5, state: monitor.state };
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const path = input.split("/v1/ai/")[1];
    const payload = JSON.parse(String(init.body ?? "null"));
    calls.push({ path, method: init.method ?? "GET", body: payload });
    if (path === "operations")
      return json({ ...overview, ...flags, monitors: [status] });
    if (path === `monitors/${id}`)
      return json({
        ...status,
        clusterId: "local",
        ownerId: monitor.ownerId,
        config: monitor.target
          ? {
              target: monitor.target,
              identityId: "oncall",
              source: "rollout",
              fields: [],
              maintenance: [],
              destinations: [],
              budget: {},
            }
          : undefined,
        preview: {
          targets: [monitor.target],
          calls: 1,
          routeId: "route",
          model: "demo",
          prompt: "Preview",
          requiresApproval: true,
          expiresAt: finding.expiresAt,
        },
      });
    if (path !== `admin/monitors/${id}/simulate`) return json({}, 404);
    const result: SimulationResult = {
      id: finding.monitorId,
      trial: {
        asOf: payload.asOf,
        observation: payload.observation,
        rule: {
          ...payload.limits,
          namespace: "dev",
          name: "web",
          uid: "abc",
          identityId: "oncall",
        },
        verdict: {
          outcome: "eligible",
          targetReplicas: 4,
          checks: [
            { name: "Deployment UID matches", passed: true },
            { name: "No active operations", passed: true },
          ],
        },
      },
    };
    return respond ? respond(result) : json(result);
  }) as unknown as typeof fetch;
  render(<AIOperations />);
  await settle();
  expect(body().queryByText("Scale-up simulation")).toBeNull();
  fireEvent.click(body().getByRole("button", { name: "Inspect monitor" }));
  await settle();
}

for (const [reason, flags, override] of [
  ["disabled", {}, {}],
  ["non-admin", { simulation: true, admin: false }, {}],
  ["paused", { simulation: true, paused: true }, {}],
  ["redacted", { simulation: true }, { target: "" }],
  ["another owner", { simulation: true }, { ownerId: "other" }],
  ["a draft", { simulation: true }, { state: "draft" }],
  ["a Pod", { simulation: true }, { target: "core/v1/pods/dev/web/abc" }],
] as const)
  test(`simulation is unavailable for ${reason}`, async () => {
    await inspectForSimulation(flags, {
      target,
      state: "active",
      ownerId: "a",
      ...override,
    });
    expect(body().queryByText("Scale-up simulation")).toBeNull();
    expect(calls.map((c) => c.method)).toEqual(["GET", "GET"]);
  });

test("simulation sends only structured replay inputs and displays the server checks until edited", async () => {
  await inspectForSimulation();
  fireEvent.click(body().getByText("Scale-up simulation"));
  const form = body().getByRole("form", { name: "Scale-up simulation" });
  expect(calls.map((c) => c.method)).toEqual(["GET", "GET"]);
  fireEvent.change(body().getByLabelText("Replay at (UTC)"), {
    target: { value: "2026-01-01T12:00" },
  });
  fireEvent.submit(form);
  await settle();
  expect(calls.slice(2)).toEqual([
    {
      method: "POST",
      path: `admin/monitors/${id}/simulate`,
      body: {
        generation: "local",
        revision: 5,
        asOf: "2026-01-01T12:00:00.000Z",
        limits: {
          effect: "scale-up",
          minReplicas: 1,
          maxReplicas: 10,
          delta: 1,
          cpuThreshold: 80,
          cooldownSeconds: 300,
          maxAttempts: 3,
          healthDeadlineSeconds: 60,
          windowStart: expect.stringContaining("Z"),
          windowEnd: expect.stringContaining("Z"),
          expiresAt: expect.stringContaining("Z"),
        },
        observation: {
          uid: "abc",
          resourceVersion: "12345",
          health: "degraded",
          controller: "none",
          observedAt: expect.stringContaining("Z"),
          replicas: 3,
          cpuPercent: 90,
          attempts: 0,
          activeOperations: 0,
        },
      },
    },
  ]);
  expect(body().getByText(/Eligible in replay · 4 replicas/)).toBeTruthy();
  expect(body().getByText("Deployment UID matches")).toBeTruthy();
  expect(body().getByText("No active operations")).toBeTruthy();
  fireEvent.change(body().getByLabelText("Health"), {
    target: { value: "healthy" },
  });
  expect(body().queryByText(/Eligible in replay/)).toBeNull();
  expect(body().queryByText("Deployment UID matches")).toBeNull();
});

test("simulation cannot show a late verdict after a scope change", async () => {
  const pending = Promise.withResolvers<Response>();
  let result: unknown;
  await inspectForSimulation(undefined, undefined, (r) => {
    result = r;
    return pending.promise;
  });
  fireEvent.click(body().getByText("Scale-up simulation"));
  const form = body().getByRole("form", { name: "Scale-up simulation" });
  fireEvent.submit(form);
  fireEvent.submit(form);
  await settle();
  expect(calls.filter((c) => c.method === "POST")).toHaveLength(1);
  act(() => switchCluster("different", "new"));
  pending.resolve(json(result));
  await settle();
  expect(body().queryByText("Scale-up simulation")).toBeNull();
  expect(body().queryByText("Deployment UID matches")).toBeNull();
});

test("simulation records missing CPU separately from zero and shows blocked and no-op traces", async () => {
  await inspectForSimulation(undefined, undefined, (result) => {
    const missing = result.trial.observation.cpuPercent === undefined;
    result.trial.verdict = {
      outcome: missing ? "blocked" : "no-op",
      targetReplicas: 0,
      checks: [
        { name: "CPU reading valid", passed: !missing },
        { name: "CPU at threshold", passed: false },
      ],
    };
    return json(result);
  });
  fireEvent.click(body().getByText("Scale-up simulation"));
  const form = body().getByRole("form", { name: "Scale-up simulation" });
  for (const [value, verdict] of [
    ["", "Blocked"],
    ["0", "No-op"],
  ]) {
    fireEvent.change(body().getByLabelText("CPU (% of capacity)"), {
      target: { value },
    });
    fireEvent.submit(form);
    await settle();
    expect(body().getByText(`${verdict} in replay`)).toBeTruthy();
    expect(
      body().getByText("CPU at threshold").parentElement?.textContent,
    ).toContain("Fail");
  }
});

test("simulation rejects future replay locally and clears results on a stale monitor response", async () => {
  let attempt = 0;
  await inspectForSimulation(undefined, undefined, (result) => {
    if (++attempt === 1) result.trial.rule.uid = "different";
    return attempt === 3 ? json({}, 409) : json(result);
  });
  fireEvent.click(body().getByText("Scale-up simulation"));
  const form = body().getByRole("form", { name: "Scale-up simulation" });
  const replay = body().getByLabelText("Replay at (UTC)") as HTMLInputElement;
  const initial = replay.value;
  fireEvent.change(replay, { target: { value: "2099-01-01T12:00" } });
  fireEvent.submit(form);
  await settle();
  expect(body().getByRole("alert").textContent).toContain("past");
  expect(calls.map((c) => c.method)).toEqual(["GET", "GET"]);
  fireEvent.change(replay, { target: { value: initial } });
  fireEvent.submit(form);
  await settle();
  expect(body().getByRole("alert").textContent).toContain("verify");
  expect(body().queryByText(/Eligible in replay/)).toBeNull();
  fireEvent.submit(form);
  await settle();
  expect(body().getByText(/Eligible in replay/)).toBeTruthy();
  fireEvent.submit(form);
  await settle();
  expect(body().queryByText(/Eligible in replay/)).toBeNull();
  expect(body().getByRole("alert").textContent).toContain(
    "registration changed",
  );
});

test("optional governance needs both admin checks even on a deep link", async () => {
  history.replaceState(null, "", "/ai/operations#governance");
  const auth = useAuth();
  const user = auth.user.value;
  if (!user) throw new Error("Missing test user");
  for (const [admin, roles] of [
    [false, ["admin"]],
    [true, []],
  ] as const) {
    auth.user.value = { ...user, roles: [...roles] };
    const paths: string[] = [];
    globalThis.fetch = (async (input: string) => {
      paths.push(String(input).split("/v1/ai/")[1]);
      return json({ ...overview, admin });
    }) as unknown as typeof fetch;
    const view = render(<AIOperations />);
    await settle();
    body().getByText("Your usage across clusters");
    expect(paths).toEqual(["operations"]);
    expect(body().queryByText("Governance")).toBeNull();
    expect(body().queryByText("Global pause")).toBeNull();
    view.unmount();
  }
});
test("optional governance waits for an admin to open it and follows hash changes", async () => {
  history.replaceState(null, "", "/ai/operations");
  const view = render(<AIOperations />);
  await settle();
  const toggle = body().getByRole("button", { name: "Governance" });
  expect(toggle.getAttribute("aria-expanded")).toBe("false");
  expect(calls.map((c) => c.path)).toEqual(["operations"]);
  expect(
    body().getByRole("link", { name: "Monitors" }).getAttribute("href"),
  ).toBe("/ai/monitors");
  act(() => {
    fireEvent.click(toggle);
  });
  expect(toggle.getAttribute("aria-expanded")).toBe("true");
  expect(location.hash).toBe("#governance");
  await settle();
  act(() => {
    history.replaceState(null, "", "/ai/operations");
    window.dispatchEvent(new Event("hashchange"));
  });
  expect(toggle.getAttribute("aria-expanded")).toBe("false");
  view.unmount();
});
test("disabled monitoring hides monitor controls and skips linked finding reads", async () => {
  const paths: string[] = [];
  globalThis.fetch = (async (input: string) => {
    paths.push(String(input).split("/v1/ai/")[1]);
    return json({
      ...overview,
      monitoring: false,
      activityLimited: true,
      approvals: [{ id, kind: "monitor" }],
    });
  }) as unknown as typeof fetch;
  const view = render(<AIOperations />);
  await settle();
  body().getByText("Your usage across clusters");
  expect(document.body.textContent).not.toMatch(
    /monitor|findings|review transfer/i,
  );
  view.unmount();
  history.replaceState(null, "", `/ai/monitors?finding=${id}`);
  render(<AIOperations view="monitors" />);
  await settle();
  body().getByText(/Monitoring unavailable/);
  expect(paths).toEqual(["operations", "operations"]);
});

test("an admin governance deep link loads on demand and closes on role loss", async () => {
  history.replaceState(null, "", "/ai/operations#governance");
  const auth = useAuth();
  const user = auth.user.value;
  if (!user) throw new Error("Missing test user");
  render(<AIOperations />);
  await settle();
  expect(
    body()
      .getByRole("button", { name: "Governance" })
      .getAttribute("aria-expanded"),
  ).toBe("true");
  await settle();
  body().getByText(/Model access could not be checked/);
  expect(calls.map((c) => c.path)).toEqual(["operations", "me/models"]);
  act(() => {
    auth.user.value = { ...user, roles: [] };
  });
  await settle();
  expect(body().queryByText(/Model access could not be checked/)).toBeNull();
  expect(body().queryByText("Governance")).toBeNull();
});

function markGovernanceEdited() {
  // Exercise the same dirty-form contract as the real editors, independent of which tab loads.
  const panel = document.createElement("div");
  panel.id = "ai-panel";
  const form = document.createElement("form");
  form.dataset.edited = "true";
  panel.append(form);
  document.getElementById("governance")?.append(panel);
}

test("dirty governance survives canceled collapse, hash navigation and overview refresh", async () => {
  const previous = window.confirm;
  const auth = useAuth();
  const user = auth.user.value;
  if (!user) throw new Error("Missing test user");
  let prompts = 0;
  let discard = false;
  window.confirm = () => {
    prompts++;
    return discard;
  };
  history.replaceState(null, "", "/ai/operations#governance");
  const view = render(<AIOperations />);
  try {
    await settle();
    await settle();
    const toggle = body().getByRole("button", { name: "Governance" });
    markGovernanceEdited();
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(location.hash).toBe("#governance");
    act(() => {
      history.replaceState(null, "", "/ai/operations#other");
      window.dispatchEvent(new Event("hashchange"));
    });
    expect(location.hash).toBe("#governance");
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(body().getByRole("button", { name: "Refresh" }));
    await settle();
    expect(calls.filter((c) => c.path === "operations")).toHaveLength(1);
    expect(prompts).toBe(3);
    discard = true;
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(location.hash).toBe("");
    expect(prompts).toBe(4);
    fireEvent.click(toggle);
    act(() => {
      auth.user.value = { ...user, roles: [] };
    });
    await settle();
    expect(prompts).toBe(4);
    expect(body().queryByText("Governance")).toBeNull();
  } finally {
    view.unmount();
    window.confirm = previous;
  }
});

test("dirty governance cannot block emergency Stop or global pause", async () => {
  const previous = window.confirm;
  let prompts = 0;
  window.confirm = () => {
    prompts++;
    return false;
  };
  const posts: string[] = [];
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    if (init.method === "POST") posts.push(input);
    if (input.endsWith("/operations"))
      return json({
        ...overview,
        canary: { requested: true, state: "running" },
      });
    if (input.endsWith("/stop"))
      return json({
        requested: true,
        state: "stopped",
        reason: "operator_stop",
      });
    if (input.endsWith("/pause"))
      return json({ paused: true, canceled: 1, submittedWrites: [] });
    return json({}, 404);
  }) as unknown as typeof fetch;
  history.replaceState(null, "", "/ai/operations#governance");
  const view = render(<AIOperations />);
  try {
    await settle();
    await settle();
    markGovernanceEdited();
    fireEvent.click(body().getByRole("button", { name: "Stop canary" }));
    await settle();
    fireEvent.click(body().getByRole("button", { name: "Global pause" }));
    fireEvent.click(body().getByRole("button", { name: "Confirm pause" }));
    await settle();
    expect(posts).toEqual([
      "/api/v1/ai/admin/remediation/stop",
      "/api/v1/ai/admin/pause",
    ]);
    expect(prompts).toBe(0);
  } finally {
    view.unmount();
    window.confirm = previous;
  }
});
