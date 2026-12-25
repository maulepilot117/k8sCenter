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

setupDom({ browser: true });
const { WorkflowEditor } = await import("./WorkflowEditor.tsx");
const { Workflows } = await import("./Workflows.tsx");
const { useAIScope } = await import("@/src/lib/ai-session.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { switchCluster, currentTarget } = await import("@/lib/cluster.ts");
const original = currentTarget();
const savedFetch = globalThis.fetch;
const policies = {
  clusterId: "local",
  generation: "local",
  bindingId: "binding",
  revision: 1,
  grants: [],
};
const tool = {
  id: crypto.randomUUID(),
  name: "status",
  state: "active",
  endpoint: "https://example.org/mcp",
  digest: "a".repeat(64),
  protocol: "2026-07-28",
  serverName: "metrics",
  serverVersion: "1",
  serverActors: ["alice"],
  toolActors: ["alice"],
  definition: {
    inputSchema: {
      properties: { minutes: { type: "integer" }, live: { type: "boolean" } },
    },
    outputSchema: { properties: { healthy: { type: "boolean" } } },
  },
};
const step = {
  id: "step-1",
  toolId: tool.id,
  digest: tool.digest,
  timeout: 10,
  inputs: { minutes: { value: 0 }, live: { value: false } },
};
const second = {
  ...step,
  id: "step-2",
  inputs: { minutes: { value: 7 }, live: { from: step.id, field: "healthy" } },
};
const definition = {
  id: "checks",
  version: 1,
  budget: 30,
  actors: ["alice"],
  steps: [step, second],
};
const revision = {
  ...definition,
  state: "active",
  reviewer: "alice",
  createdAt: new Date().toISOString(),
};
const run = {
  id: crypto.randomUUID(),
  workflowId: definition.id,
  version: 1,
  budget: 30,
  spent: 0,
  next: 0,
  epoch: 1,
  state: "ready",
  results: null,
  createdAt: new Date().toISOString(),
  expiresAt: new Date(Date.now() + 1800000).toISOString(),
};
const preview = {
  definition: step,
  name: tool.name,
  endpoint: tool.endpoint,
  nonce: crypto.randomUUID(),
  digest: "b".repeat(64),
  expiresAt: new Date(Date.now() + 120000).toISOString(),
  arguments: { minutes: 0, live: false },
  step: step.id,
};
const result = {
  step: step.id,
  toolId: tool.id,
  digest: tool.digest,
  output: { healthy: true },
};
type Call = {
  path: string;
  body?: unknown;
  cluster: string | null;
  signal?: AbortSignal | null;
};
const calls: Call[] = [];
let respond: (call: Call) => Promise<Response> | Response;
function session(sid: string) {
  setAccessToken(
    `eyJhbGciOiJIUzI1NiJ9.${btoa(JSON.stringify({ sub: "alice", provider: "local", sid })).replaceAll("=", "")}.c2ln`,
  );
}
beforeEach(() => {
  switchCluster("local", "local");
  useAuth().user.value = {
    id: "alice",
    username: "alice",
    provider: "local",
    aiEnabled: true,
    kubernetesUsername: "alice",
    kubernetesGroups: [],
    roles: ["admin"],
  };
  session("session");
  calls.length = 0;
  respond = ({ path }) => {
    if (path.endsWith("/preview")) return json(preview);
    if (path.endsWith("/start")) return json(run);
    if (path.startsWith("workflow-runs?")) return json(null);
    if (path.startsWith("workflows?")) return json([revision]);
    throw new Error(path);
  };
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    // Cluster changes can schedule an unrelated sidebar read in the shared
    // test process. Keep every workflow request in the control sequence.
    if (/^\/api\/v1\/resources\/counts(?:\?|$)/.test(input)) return json({});
    const call = {
      path: String(input).split("/api/v1/ai/")[1],
      body: init.body ? JSON.parse(String(init.body)) : undefined,
      cluster: new Headers(init.headers).get("X-Cluster-ID"),
      signal: init.signal,
    };
    calls.push(call);
    return respond(call);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = savedFetch;
  setAccessToken(null);
  useAuth().user.value = null;
  switchCluster(original.clusterId, original.generation);
});
function Harness() {
  const scope = useAIScope();
  return scope ? <Workflows key={scope.key} scope={scope} /> : null;
}
async function click(name: string) {
  fireEvent.click(body().getByRole("button", { name }));
  await settle();
}
function fill(name: string, value: string) {
  fireEvent.change(body().getByLabelText(name), { target: { value } });
}
function send() {
  return body().queryByRole("button", { name: "Send once" });
}
async function start() {
  render(<Harness />);
  expect(calls).toHaveLength(0);
  await click("Workflows");
  await click("Start run");
}
test("test and publish the same pinned, typed definition, then reuse and disable a revision", async () => {
  let published = false;
  respond = ({ path }) => {
    if (path.startsWith("admin/tools/mcp?"))
      return json([
        tool,
        {
          ...tool,
          id: crypto.randomUUID(),
          name: "unsafe",
          state: "quarantined",
        },
      ]);
    if (path === "admin/workflows/test")
      return json({
        workflow: { ...definition, cost: 20, required: [tool.id] },
        results: [result],
      });
    if (path === "admin/workflows") {
      published = true;
      return json(revision);
    }
    if (path.endsWith("/disable")) return json({ id: revision.id });
    return json(published ? [revision] : null);
  };
  render(<WorkflowEditor policies={policies} />);
  await settle();
  await click("New workflow");
  fill("Workflow ID", "checks");
  fill("Account IDs", "alice");
  fill("Step 1 tool", tool.id);
  expect(document.body.textContent).not.toContain("unsafe");
  expect(document.body.textContent).toContain(tool.endpoint);
  expect(document.body.textContent).toContain(tool.digest);
  fill("Step 1 minutes", "0");
  fill("Step 1 live", "false");
  await click("Add step");
  fill("Step 2 tool", tool.id);
  fill("Step 2 minutes", "7");
  expect(body().queryByRole("option", { name: "step-1.healthy" })).toBeTruthy();
  fill("Step 2 live source", "step-1.healthy");
  await click("Test workflow");
  const payload = { bindingId: "binding", generation: "local", definition };
  expect(calls.at(-1)).toMatchObject({
    path: "admin/workflows/test",
    cluster: "local",
    body: payload,
  });
  expect(document.body.textContent).toContain('"healthy": true');
  fill("Step 2 minutes", "8");
  expect(document.body.textContent).not.toContain('"healthy": true');
  fill("Step 2 minutes", "7");
  await click("Test workflow");
  await click("Publish workflow");
  expect(calls.find((c) => c.path === "admin/workflows")?.body).toEqual(
    payload,
  );
  fireEvent.click(document.querySelector("summary") as HTMLElement);
  await click("Reuse revision");
  expect((body().getByLabelText("Version") as HTMLInputElement).value).toBe(
    "2",
  );
  expect(
    (body().getByLabelText("Step 2 live source") as HTMLSelectElement).value,
  ).toBe("step-1.healthy");
  await click("Discard draft");
  await click("Disable workflow");
  expect(calls.some((c) => c.path.endsWith("/disable"))).toBe(false);
  await click("Confirm disable");
  expect(calls.some((c) => c.path === "admin/workflows/checks/1/disable")).toBe(
    true,
  );
});
test("reusing an older page uses the next version across all pages", async () => {
  respond = ({ path }) => {
    if (path.startsWith("admin/tools/mcp")) return json([tool]);
    if (path === "admin/workflows?offset=25")
      return json([{ ...revision, state: "superseded", nextVersion: 27 }]);
    return json(
      Array.from({ length: 25 }, (_, i) => ({
        ...revision,
        version: 26 - i,
        nextVersion: 27,
      })),
    );
  };
  render(<WorkflowEditor policies={policies} />);
  await settle();
  await click("Next");
  fireEvent.click(document.querySelector("summary") as HTMLElement);
  await click("Reuse revision");
  expect((body().getByLabelText("Version") as HTMLInputElement).value).toBe(
    "27",
  );
});
test("missing cluster registration blocks publication and registration changes clear drafts", async () => {
  respond = () => json([]);
  const view = render(<WorkflowEditor policies={policies} />);
  await settle();
  await click("New workflow");
  fill("Workflow ID", "private");
  view.rerender(
    <WorkflowEditor policies={{ ...policies, generation: "other" }} />,
  );
  await settle();
  expect(body().queryByLabelText("Workflow ID")).toBeNull();
  expect(body().getByRole("alert").textContent).toContain("registration");
  expect(
    (body().getByRole("button", { name: "New workflow" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
});
test("a reviewed run sends just one step and rejects a later mismatched mapped preview", async () => {
  await start();
  expect(calls.at(-1)).toMatchObject({
    path: "workflows/checks/1/start",
    body: {},
    cluster: "local",
  });
  await click("Preview step");
  expect(calls.at(-1)).toMatchObject({
    path: `workflow-runs/${run.id}/preview`,
    body: { epoch: 1 },
  });
  expect(document.body.textContent).toContain(tool.endpoint);
  expect(document.body.textContent).toContain('"live": false');
  respond = () =>
    json({ ...run, next: 1, spent: 10, epoch: 3, results: [result] });
  await click("Send once");
  expect(calls.at(-1)).toMatchObject({
    path: `workflow-runs/${run.id}/invoke`,
    body: {
      epoch: 1,
      consent: true,
      digest: preview.digest,
      nonce: preview.nonce,
    },
  });
  expect(send()).toBeNull();
  expect(document.body.textContent).toContain('"healthy": true');
  respond = () =>
    json({
      ...preview,
      definition: second,
      step: second.id,
      arguments: { live: false, minutes: 7 },
    });
  await click("Preview step");
  expect(send()).toBeNull();
  expect(body().getByRole("alert")).toBeTruthy();
});
test("pause clears consent, resume requires fresh approval, cancel requires confirmation", async () => {
  await start();
  await click("Preview step");
  respond = () => json({ ...run, state: "paused", epoch: 2 });
  await click("Pause run");
  expect(send()).toBeNull();
  expect(calls.at(-1)?.body).toEqual({ epoch: 1 });
  respond = () => json({ ...run, epoch: 3 });
  await click("Resume run");
  expect(send()).toBeNull();
  expect(calls.at(-1)?.body).toEqual({ epoch: 2 });
  await click("Cancel run");
  expect(calls.some((c) => c.path.endsWith("/cancel"))).toBe(false);
  respond = () => json({ ...run, state: "cancelled", epoch: 4 });
  await click("Confirm cancel");
  expect(calls.at(-1)).toMatchObject({
    path: `workflow-runs/${run.id}/cancel`,
    body: { epoch: 3 },
  });
  expect(body().queryByRole("button", { name: "Preview step" })).toBeNull();
});
test("a late preview cannot be used after a cluster change", async () => {
  await start();
  let finish!: (response: Response) => void;
  respond = () =>
    new Promise((resolve) => {
      finish = resolve;
    });
  await click("Preview step");
  const signal = calls.at(-1)?.signal;
  act(() => switchCluster("second", "gen"));
  expect(signal?.aborted).toBe(true);
  finish(json(preview));
  await settle();
  expect(send()).toBeNull();
});
test("session replacement clears the active run", async () => {
  await start();
  await click("Preview step");
  act(() => session("new"));
  expect(body().queryByRole("dialog")).toBeNull();
});
const running = { ...run, state: "running", spent: 10, epoch: 2 };
const runPath = `workflow-runs/${run.id}`;
async function pendingStep() {
  await start();
  await click("Preview step");
  const pending = Promise.withResolvers<Response>();
  const sent = Promise.withResolvers<AbortSignal>();
  respond = ({ path, signal }) => {
    if (path !== `${runPath}/invoke` || !signal)
      throw new Error("Expected invocation with a signal");
    signal.throwIfAborted();
    sent.resolve(signal);
    return pending.promise;
  };
  await click("Send once");
  return {
    signal: await sent.promise,
    finish: pending.resolve,
    offset: calls.length,
  };
}
test.each(["pause", "cancel"])(
  "%s retries only the control when the step is claimed before it lands",
  async (action) => {
    const { signal, finish, offset } = await pendingStep();
    const control = `${runPath}/${action}`;
    const state = action === "pause" ? "paused" : "cancelled";
    const accepted = Promise.withResolvers<Response>();
    const aborted = new Promise<void>((resolve) => {
      signal.addEventListener("abort", () => resolve(), { once: true });
    });
    let attempts = 0;
    respond = ({ path }) => {
      if (path === runPath) return json(running);
      if (++attempts === 1) return json({}, 409);
      return accepted.promise;
    };
    if (action === "cancel") await click("Cancel run");
    await click(action === "pause" ? "Pause run" : "Confirm cancel");
    expect(calls.slice(offset).map(({ path, body }) => [path, body])).toEqual([
      [control, { epoch: 1 }],
      [runPath, undefined],
      [control, { epoch: 2 }],
    ]);
    // Keep the control response pending to check the transport remains
    // connected until the server actually confirms the intervention.
    expect(signal.aborted).toBe(false);
    await act(async () => {
      accepted.resolve(json({ ...running, state, epoch: 3 }));
      await aborted;
    });
    finish(json({ ...run, epoch: 3, next: 1, results: [result] }));
    await settle();
    expect(
      body().getByRole("heading", { name: new RegExp(state) }),
    ).toBeTruthy();
    expect(document.body.textContent).not.toContain('"healthy": true');
  },
);
test("pause can land before the claim without reading the run", async () => {
  const { signal, finish, offset } = await pendingStep();
  respond = () => json({ ...run, state: "paused", epoch: 2 });
  await click("Pause run");
  expect(calls.slice(offset)).toMatchObject([
    { path: `${runPath}/pause`, body: { epoch: 1 } },
  ]);
  expect(signal.aborted).toBe(true);
  finish(json({}, 409));
  await settle();
  expect(body().getByRole("button", { name: "Resume run" })).toBeTruthy();
});
test.each([
  { id: crypto.randomUUID() },
  { workflowId: "different" },
  { version: 2 },
  { next: 1 },
  { epoch: 4 },
  { state: "paused" },
])("pause refuses a changed run after a conflict (%j)", async (change) => {
  const { signal, finish, offset } = await pendingStep();
  respond = ({ path }) =>
    path === runPath ? json({ ...running, ...change }) : json({}, 409);
  await click("Pause run");
  expect(calls.slice(offset).map((call) => call.path)).toEqual([
    `${runPath}/pause`,
    runPath,
  ]);
  expect(signal.aborted).toBe(false);
  expect(body().getByRole("alert").textContent).toMatch(
    /may still be running.*history/i,
  );
  finish(json({ ...run, epoch: 3, next: 1, results: [result] }));
  await settle();
  expect(document.body.textContent).not.toContain('"healthy": true');
});
const cancelPath = `${runPath}/cancel`;
test.each([
  { failure: "denied", expected: [cancelPath] },
  { failure: "detail conflict", expected: [cancelPath, runPath] },
  { failure: "retry conflict", expected: [cancelPath, runPath, cancelPath] },
])(
  "cancel stops after a failed control or conflicting detail (%j)",
  async ({ failure, expected }) => {
    const { signal, finish, offset } = await pendingStep();
    respond = ({ path }) => {
      if (failure === "denied") return json({}, 403);
      if (path === runPath && failure === "retry conflict")
        return json(running);
      return json({}, 409);
    };
    await click("Cancel run");
    await click("Confirm cancel");
    expect(calls.slice(offset).map((call) => call.path)).toEqual([...expected]);
    expect(signal.aborted).toBe(false);
    expect(body().getByRole("alert").textContent).toMatch(
      /may still be running.*history/i,
    );
    finish(json({}, 409));
    await settle();
  },
);
test("history hides output until a detail request and resumes with fresh mapped inputs", async () => {
  const paused = {
    ...run,
    epoch: 4,
    next: 1,
    spent: 10,
    state: "paused",
    results: [result],
  };
  let resumed = false;
  respond = ({ path }) => {
    if (path.startsWith("workflows?")) return json(null);
    if (path.startsWith("workflow-runs?")) return json([paused]);
    if (path.endsWith("/resume")) {
      resumed = true;
      return json({ ...paused, state: "ready", epoch: 5, results: null });
    }
    if (path.endsWith("/preview"))
      return json({
        ...preview,
        step: second.id,
        definition: second,
        arguments: { live: true, minutes: 7 },
      });
    return json(resumed ? { ...paused, state: "ready", epoch: 5 } : paused);
  };
  render(<Harness />);
  await click("Workflows");
  expect(document.body.textContent).not.toContain('"healthy": true');
  await click("Open run");
  expect(document.body.textContent).toContain('"healthy": true');
  await click("Resume run");
  expect(calls.at(-1)?.path).toBe(`workflow-runs/${run.id}`);
  await click("Preview step");
  expect(calls.at(-1)?.body).toEqual({ epoch: 5 });
  expect(send()).toBeTruthy();
  await click("Refresh history");
  expect(send()).toBeNull();
  expect(document.body.textContent).not.toContain('"healthy": true');
});
test("hiding the page destroys the consent UI", async () => {
  await start();
  await click("Preview step");
  expect(send()).toBeTruthy();
  Object.defineProperty(document, "hidden", {
    configurable: true,
    value: true,
  });
  try {
    fireEvent(document, new Event("visibilitychange"));
    expect(body().queryByRole("dialog")).toBeNull();
    expect(send()).toBeNull();
  } finally {
    Reflect.deleteProperty(document, "hidden");
  }
});
test("paused runs with insufficient budget can be cancelled directly from history", async () => {
  const paused = { ...run, state: "paused", epoch: 3, spent: 25 };
  respond = ({ path }) => {
    if (path.startsWith("workflows?")) return json([revision]);
    if (path.startsWith("workflow-runs?")) return json([paused]);
    if (path.endsWith("/cancel"))
      return json({ ...paused, state: "cancelled", epoch: 4 });
    return json({}, 403);
  };
  render(<Harness />);
  await click("Workflows");
  await click("Manage run");
  expect(calls.some((c) => c.path === `workflow-runs/${run.id}`)).toBe(false);
  expect(document.body.textContent).toContain("start a new run");
  expect(body().queryByRole("button", { name: "Resume run" })).toBeNull();
  await click("Cancel run");
  await click("Confirm cancel");
  expect(calls.at(-1)).toMatchObject({
    path: `workflow-runs/${run.id}/cancel`,
    body: { epoch: 3 },
  });
});
test("exhausted ready run cannot preview and server exhaustion still permits cancellation", async () => {
  await start();
  respond = () => json({}, 422);
  await click("Preview step");
  expect(body().getByRole("alert").textContent).toContain("start a new run");
  expect(body().getByRole("button", { name: "Cancel run" })).toBeTruthy();
  expect(body().queryByRole("button", { name: "Preview step" })).toBeNull();
  expect(send()).toBeNull();
});
