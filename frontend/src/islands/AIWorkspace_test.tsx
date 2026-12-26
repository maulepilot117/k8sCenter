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
const { default: AIWorkspace } = await import("./AIWorkspace.tsx");
const { useAuth } = await import("@/lib/auth.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { currentTarget, switchCluster } = await import("@/lib/cluster.ts");
const original = currentTarget();
const savedFetch = globalThis.fetch;
const actor = {
  id: "alice",
  username: "alice",
  provider: "local",
  aiEnabled: true,
  kubernetesUsername: "alice",
  kubernetesGroups: [],
  roles: [],
};
const thread = {
  id: crypto.randomUUID(),
  agentId: "sre",
  agentRev: 2,
  state: "complete",
};
const calls: {
  path: string;
  cluster: string | null;
  method: string;
  body: unknown;
}[] = [];
let respond: (path: string) => Response | Promise<Response>;
beforeEach(() => {
  switchCluster("local", "local");
  useAuth().user.value = actor;
  setAccessToken(
    `head.${btoa(JSON.stringify({ sub: "alice", provider: "local", sid: "session" })).replaceAll("=", "")}.sig`,
  );
  calls.length = 0;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    // A cluster switch can trigger the sidebar's debounced counts request
    // when another test file has already loaded the shared browser store.
    if (/^\/api\/v1\/resources\/counts(?:\?|$)/.test(input)) return json({});
    const path = String(input).split("/v1/ai/")[1];
    calls.push({
      path,
      cluster: new Headers(init.headers).get("X-Cluster-ID"),
      method: init.method ?? "GET",
      body: init.body ? JSON.parse(String(init.body)) : undefined,
    });
    return respond(path);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = savedFetch;
  act(() => {
    useAuth().user.value = null;
    setAccessToken(null);
    switchCluster(original.clusterId, original.generation);
  });
});

function investigationDetail() {
  return {
    ...thread,
    jobId: crypto.randomUUID(),
    scope: {
      clusterId: "local",
      generation: "local",
      namespaces: ["default"],
      model: "test",
      routeId: "local",
      expiresAt: new Date(Date.now() + 60000).toISOString(),
    },
  };
}

test("filtered responses explain the settled call without exposing provider details or retrying", async () => {
  respond = (url) =>
    url === `investigations/${thread.id}`
      ? json({
          ...investigationDetail(),
          state: "denied",
          reason: "output_filtered",
          outputTokenLimit: 4096,
          error: "raw model output",
        })
      : json([]);
  render(<AIWorkspace />);
  act(() => {
    window.dispatchEvent(
      new CustomEvent("kc:expand-assistant", { detail: thread.id }),
    );
  });
  await settle();
  body().getByText(
    /model responded.*data protection checks.*withheld.*budget.*short status summary/i,
  );
  expect(
    body().queryByText(/delivery uncertain|output limit|raw model output/i),
  ).toBeNull();
  expect(calls.every((call) => call.method === "GET")).toBe(true);
});

test.each([undefined, -2, 2.5, "private text"])(
  "an output denial without a valid cap (%p) still explains how to retry",
  async (outputTokenLimit) => {
    respond = (url) =>
      url === `investigations/${thread.id}`
        ? json({
            ...investigationDetail(),
            state: "denied",
            reason: "output_limit",
            outputTokenLimit,
          })
        : json([]);
    render(<AIWorkspace />);
    act(() => {
      window.dispatchEvent(
        new CustomEvent("kc:expand-assistant", { detail: thread.id }),
      );
    });
    await settle();
    body().getByText(
      /output limit before finishing.*partial answer was withheld.*narrower question/i,
    );
  },
);

test("stream phases follow the investigation and a truncated answer explains the effective limit", async () => {
  const detail = investigationDetail();
  let sequence = 0;
  let stream!: ReadableStreamDefaultController<Uint8Array>;
  const response = new Response(
    new ReadableStream({
      start(controller) {
        stream = controller;
      },
    }),
    { headers: { "Content-Type": "application/x-ndjson" } },
  );
  const path = `investigations/${thread.id}`;
  respond = (url) => {
    if (url === path) {
      return sequence
        ? json({
            ...detail,
            state: "denied",
            reason: "output_limit",
            outputTokenLimit: 2048,
          })
        : json({ ...detail, state: "queued" });
    }
    if (url === `${path}/events?after=0`) return response;
    if (url === `${path}/events?after=4`)
      return new Response(null, { status: 204 });
    return json([]);
  };
  render(<AIWorkspace />);
  act(() => {
    window.dispatchEvent(
      new CustomEvent("kc:expand-assistant", { detail: thread.id }),
    );
  });
  await settle();
  body().getByText("Queued");
  const emit = (state: string) => {
    const event = {
      jobId: detail.jobId,
      cursor: "a".repeat(64),
      sequence: ++sequence,
      kind: state === "denied" ? "terminal" : "state",
      payload: { state, text: "private model output" },
    };
    stream.enqueue(new TextEncoder().encode(`${JSON.stringify(event)}\n`));
  };
  for (const [state, label] of [
    ["collecting", "Collecting evidence"],
    ["running", "Generating answer"],
    ["preparing", "Preparing final answer"],
  ]) {
    emit(state);
    await settle();
    body().getByText(label);
    expect(body().queryByText("private model output")).toBeNull();
  }
  emit("denied");
  stream.close();
  await settle();
  body().getByText(/output limit of 2,048 tokens.*narrower question/i);
  expect(body().queryByText(/Request denied/)).toBeNull();
  expect(body().queryByText("private model output")).toBeNull();
});

test("history opens only valid threads, searches privately and resets on cluster switch", async () => {
  respond = (path) =>
    path === "investigations"
      ? json([
          { ...thread, messages: [{ content: "private content" }] },
          { ...thread, id: "bad" },
        ])
      : json([]);
  render(<AIWorkspace page="investigations" />);
  await settle();
  expect(
    body()
      .getByRole("link", { name: "New investigation" })
      .getAttribute("href"),
  ).toBe("/ai");
  expect(body().getByRole("link", { name: /v2/ }).getAttribute("href")).toBe(
    `/ai#${thread.id}`,
  );
  expect(body().getAllByRole("link")).toHaveLength(2);
  expect(body().queryByText("private content")).toBeNull();
  fireEvent.change(body().getByRole("searchbox"), {
    target: { value: " private query " },
  });
  fireEvent.click(body().getByRole("button", { name: "Search" }));
  await settle();
  expect(calls.at(-1)).toEqual({
    path: "investigations/search",
    cluster: "local",
    method: "POST",
    body: { query: "private query" },
  });
  expect(body().getByText("No matching threads.")).toBeTruthy();
  respond = () => json([]);
  act(() => switchCluster("second", "new"));
  await settle();
  expect(calls.at(-1)).toMatchObject({
    path: "investigations",
    cluster: "second",
  });
  expect(body().queryByDisplayValue(" private query ")).toBeNull();
});

test("history cannot reopen an investigation while its deletion is in flight", async () => {
  let finish!: (response: Response) => void;
  const deleted = new Promise<Response>((resolve) => {
    finish = resolve;
  });
  respond = (path) => (path === "investigations" ? json([thread]) : deleted);
  render(<AIWorkspace page="investigations" />);
  await settle();
  const link = body().getByRole("link", { name: /v2/ });
  const remove = body().getByRole("button", { name: /Delete thread/ });
  fireEvent.click(remove);
  fireEvent.click(body().getByRole("button", { name: "Delete", exact: true }));
  await settle();
  expect(calls.at(-1)).toMatchObject({
    method: "DELETE",
    path: `investigations/${thread.id}`,
  });
  expect(link.hasAttribute("href")).toBe(false);
  expect(link.getAttribute("aria-disabled")).toBe("true");
  expect(remove.hasAttribute("disabled")).toBe(true);
  finish(json(null));
  await settle();
  expect(
    body().getByText("Saved investigations will appear here."),
  ).toBeTruthy();
});

test("standalone workflows start an active version and wait for step review", async () => {
  const revision = {
    id: "checks",
    version: 1,
    state: "active",
    budget: 30,
    steps: [{ id: "read", timeout: 5, inputs: {} }],
  };
  respond = (path) => {
    if (path === "workflows?offset=0")
      return json([revision, { ...revision, id: "old", state: "disabled" }]);
    if (path === "workflow-runs?offset=0") return json([]);
    if (path === "workflows/checks/1/start")
      return json({
        id: crypto.randomUUID(),
        workflowId: "checks",
        version: 1,
        epoch: 1,
        state: "ready",
        budget: 30,
        spent: 0,
        next: 0,
        expiresAt: new Date(Date.now() + 60000).toISOString(),
      });
    return json({}, 404);
  };
  render(<AIWorkspace page="workflows" />);
  await settle();
  expect(body().queryByRole("dialog")).toBeNull();
  expect(body().getAllByRole("option")).toHaveLength(1);
  fireEvent.click(body().getByRole("button", { name: "Start run" }));
  await settle();
  expect(calls.at(-1)).toMatchObject({
    path: "workflows/checks/1/start",
    method: "POST",
    cluster: "local",
  });
  expect(body().getByRole("button", { name: "Preview step" })).toBeTruthy();
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
  Object.defineProperty(document, "hidden", {
    configurable: true,
    value: true,
  });
  try {
    fireEvent(document, new Event("visibilitychange"));
    expect(body().queryByRole("button", { name: "Preview step" })).toBeNull();
  } finally {
    Reflect.deleteProperty(document, "hidden");
  }
  fireEvent(document, new Event("visibilitychange"));
  await settle();
  expect(body().getByRole("button", { name: "Start run" })).toBeTruthy();
  expect(body().queryByRole("button", { name: "Preview step" })).toBeNull();
  act(() => {
    useAuth().user.value = null;
  });
  expect(body().queryByRole("button", { name: "Start run" })).toBeNull();
});

test("direct visits without AI access issue no private requests", async () => {
  useAuth().user.value = { ...actor, aiEnabled: false };
  for (const page of ["investigations", "workflows"] as const) {
    const view = render(<AIWorkspace page={page} />);
    await settle();
    view.unmount();
  }
  expect(calls).toHaveLength(0);
});
