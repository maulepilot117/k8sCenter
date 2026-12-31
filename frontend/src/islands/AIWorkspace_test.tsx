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

async function openThread(overrides: Record<string, unknown>) {
  respond = (url) =>
    url === `investigations/${thread.id}`
      ? json({ ...investigationDetail(), ...overrides })
      : json([]);
  render(<AIWorkspace />);
  act(() => {
    window.dispatchEvent(
      new CustomEvent("kc:expand-assistant", { detail: thread.id }),
    );
  });
  await act(async () => {
    await import("@/src/components/ai/Conversation.tsx");
  });
  await settle();
}

test("legacy filtered responses explain withholding without claiming a charge or retrying", async () => {
  await openThread({
    state: "denied",
    reason: "output_filtered",
    outputTokenLimit: 4096,
    error: "raw model output",
  });
  body().getByText(/data protection checks.*withheld.*short status summary/i);
  body().getByText(/may count toward usage/i);
  expect(
    body().queryByText(
      /delivery uncertain|output limit|raw model output|counted toward/i,
    ),
  ).toBeNull();
  expect(calls.every((call) => call.method === "GET")).toBe(true);
});

test.each([
  ["access_denied", "denied", /access denied.*permissions/i],
  ["provider_unreachable", "denied", /could not reach.*connection/i],
  ["active_timeout", "expired", /active time limit.*narrower/i],
  ["output_limit", "denied", /output limit.*narrower/i],
  ["unsafe_content", "denied", /data protection checks.*short status summary/i],
  ["answer_too_large", "denied", /answer was too large.*shorter/i],
  ["scope_expired", "expired", /authorization expired.*new thread/i],
  ["delivery_uncertain", "uncertain", /delivery is uncertain.*check usage/i],
] as const)(
  "shows a remedy and safe support details for %s",
  async (diagnosticCode, state, message) => {
    const requestId = crypto.randomUUID();
    await openThread({
      state,
      diagnosticCode,
      requestId,
      error: "private provider error",
      reason:
        diagnosticCode === "answer_too_large" ? "output_filtered" : undefined,
    });
    body().getByText(message);
    expect(document.body.textContent).not.toContain("private provider error");
    fireEvent.click(body().getByText("Support details"));
    const details = body().getByText(new RegExp(requestId)).textContent;
    expect(details).toContain(diagnosticCode);
    expect(calls.every((call) => call.method === "GET")).toBe(true);
  },
);

test("a settled refusal confirms the attempt without claiming a charge", async () => {
  await openThread({
    state: "denied",
    reason: "output_filtered",
    diagnosticCode: "unsafe_content",
    requestId: crypto.randomUUID(),
  });
  body().getByText(/request was recorded.*exact usage may be unavailable/i);
  expect(body().queryByText(/counted toward|charged/i)).toBeNull();
});

test("copying details excludes an invalid request ID and provider data", async () => {
  await openThread({
    state: "denied",
    diagnosticCode: "unsafe_content",
    requestId: `${crypto.randomUUID()} private value`,
    error: "private value",
  });
  expect(document.body.textContent).not.toContain("private value");
  fireEvent.click(body().getByText("Support details"));
  const original = Object.getOwnPropertyDescriptor(navigator, "clipboard");
  let copied = "";
  Object.defineProperty(navigator, "clipboard", {
    configurable: true,
    value: {
      writeText: async (text: string) => {
        copied = text;
      },
    },
  });
  try {
    fireEvent.click(body().getByRole("button", { name: "Copy details" }));
    await settle();
    expect(copied).toBe("Support code: unsafe_content");
  } finally {
    if (original) Object.defineProperty(navigator, "clipboard", original);
    else Reflect.deleteProperty(navigator, "clipboard");
  }
});

test.each(["private value", "constructor", "__proto__"])(
  "unknown diagnostic %s falls back to the legacy reason",
  async (diagnosticCode) => {
    await openThread({
      state: "denied",
      reason: "output_filtered",
      diagnosticCode,
      requestId: "private value",
    });
    body().getByText(/data protection checks/i);
    expect(document.body.textContent).not.toContain(diagnosticCode);
    expect(body().queryByText("Support details")).toBeNull();
  },
);

test.each(["active_timeout", "scope_expired"])(
  "a settled %s confirms recorded usage without claiming a charge",
  async (diagnosticCode) => {
    await openThread({
      state: "denied",
      reason:
        diagnosticCode === "active_timeout" ? "active_timeout" : undefined,
      diagnosticCode,
      requestId: crypto.randomUUID(),
    });
    body().getByText(/request was recorded.*exact usage may be unavailable/i);
    expect(body().queryByText(/delivery is uncertain|charged/i)).toBeNull();
  },
);

test("delivery remains uncertain after an active timeout", async () => {
  await openThread({
    state: "uncertain",
    reason: "active_timeout",
    diagnosticCode: "delivery_uncertain",
  });
  body().getByText(/active time limit.*delivery is uncertain.*check usage/i);
  expect(body().queryByText(/try a narrower question/i)).toBeNull();
});

test("a late response cannot expose support details after sign-out", async () => {
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => {
    finish = resolve;
  });
  const path = `investigations/${thread.id}`;
  respond = (url) => (url === path ? pending : json([]));
  render(<AIWorkspace />);
  act(() => {
    window.dispatchEvent(
      new CustomEvent("kc:expand-assistant", { detail: thread.id }),
    );
  });
  await settle();
  expect(calls.some((call) => call.path === path)).toBe(true);
  act(() => {
    useAuth().user.value = null;
  });
  const requestId = crypto.randomUUID();
  finish(
    json({
      ...investigationDetail(),
      state: "denied",
      diagnosticCode: "unsafe_content",
      requestId,
    }),
  );
  await settle();
  expect(document.body.textContent).not.toContain(requestId);
  expect(body().queryByText("Support details")).toBeNull();
});

test("omitted context leaves prior text visible until the session ends", async () => {
  const content =
    "Metadata: <b>Check for missing ConfigMaps or Secrets.</b> Check readiness.";
  await openThread({
    messages: [{ role: "assistant", content }],
    contextOmitted: true,
    temporary: true,
  });
  body().getByText(content);
  body().getByText(/earlier messages.*not sent.*data protection/i);
  act(() => {
    useAuth().user.value = null;
  });
  expect(body().queryByText(content)).toBeNull();
  expect(body().queryByText(/earlier messages/i)).toBeNull();
});

test("an expired temporary thread clears text and support details", async () => {
  const requestId = crypto.randomUUID();
  await openThread({
    state: "expired",
    temporary: true,
    diagnosticCode: "scope_expired",
    requestId,
    scope: {
      ...investigationDetail().scope,
      expiresAt: new Date(0).toISOString(),
    },
    messages: [{ role: "assistant", content: "private answer" }],
  });
  expect(document.body.textContent).not.toContain("private answer");
  expect(document.body.textContent).not.toContain(requestId);
});

test.each([undefined, -2, 2.5, "private text"])(
  "an output denial without a valid cap (%p) still explains how to retry",
  async (outputTokenLimit) => {
    await openThread({
      state: "denied",
      reason: "output_limit",
      outputTokenLimit,
    });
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

test("a saved chat model sends only its pinned choice and offers temporary history on quota", async () => {
  history.replaceState(null, "", "/ai");
  const model = {
    accessId: "access",
    accessRev: 3,
    model: "shared chat",
    endpoint: "https://local.example/v1",
    billing: "shared_credential",
    dataScope: "chat",
  };
  respond = (path) =>
    path === "me/models"
      ? json({
          governed: false,
          models: [model],
          defaultAccessId: model.accessId,
          defaultAccessRev: 3,
          defaultRevision: 5,
        })
      : calls.at(-1)?.method === "POST"
        ? new Response(
            JSON.stringify({
              error: { code: 507, message: "full", reason: "ai_thread_quota" },
            }),
            { status: 507 },
          )
        : json([]);
  render(<AIWorkspace />);
  await settle();
  expect(document.body.textContent).toContain(model.endpoint);
  fireEvent.change(body().getByLabelText("Message"), {
    target: { value: "What is a Pod?" },
  });
  fireEvent.submit(
    body().getByLabelText("Message").closest("form") as HTMLFormElement,
  );
  await settle();
  const post = calls.find((c) => c.method === "POST")?.body;
  expect(post).toMatchObject({
    accessId: "access",
    accessRev: 3,
    defaultRevision: 5,
    intent: "chat",
    temporary: false,
  });
  expect(post).not.toHaveProperty("grantId");
  expect(document.body.textContent).toContain("100 private threads");
  expect(document.body.textContent).not.toContain("unconfirmed");
  expect(calls.filter((c) => c.method === "POST")).toHaveLength(1);
});

test("optional features stay dormant until requested in a governed workspace", async () => {
  await openThread({});
  const count = calls.length;
  for (const name of ["Memory", "Remote tools", "Workflows"])
    expect(body().queryByRole("button", { name })).toBeNull();
  fireEvent.click(body().getByRole("button", { name: "Optional features" }));
  await settle();
  for (const name of ["Memory", "Remote tools", "Workflows"])
    expect(body().getByRole("button", { name })).toBeTruthy();
  expect(
    body().getByRole("link", { name: "All workflows" }).getAttribute("href"),
  ).toBe("/ai/workflows");
  expect(calls).toHaveLength(count);
  act(() => {
    useAuth().user.value = null;
  });
  expect(body().queryByRole("button", { name: "Memory" })).toBeNull();
});
