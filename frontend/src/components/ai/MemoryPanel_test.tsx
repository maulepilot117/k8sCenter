import { afterEach, beforeEach, expect, test } from "bun:test";
import type { EligibleModel } from "@/lib/ai-api.ts";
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
const { MemoryPanel } = await import("./MemoryPanel.tsx");
const { useAIScope } = await import("@/src/lib/ai-session.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { switchCluster, currentTarget } = await import("@/lib/cluster.ts");
const { investigationAPI, replaceGrants } = await import("@/lib/ai-api.ts");
const prior = currentTarget();
const fetchBefore = globalThis.fetch;
const itemId = crypto.randomUUID();
const thread = crypto.randomUUID();
const item = {
  id: itemId,
  clusterId: "local",
  generation: "local",
  kind: "share",
  sourceIds: [thread],
  ownerId: "alice",
  content: "Review cart health",
  audience: { groups: ["team"] },
  observedAt: "2026-01-01T00:00:00Z",
  expiresAt: "2099-01-01T00:00:00Z",
  revision: 1,
};
const actor = {
  id: "alice",
  username: "alice",
  provider: "local",
  aiEnabled: true,
  kubernetesUsername: "alice",
  kubernetesGroups: ["team"],
  roles: [],
};
const calls: {
  path: string;
  body: Record<string, unknown>;
  headers: Headers;
  method?: string;
}[] = [];
let respond: (path: string) => Response | Promise<Response>;
beforeEach(() => {
  switchCluster("local", "local");
  useAuth().user.value = actor;
  setAccessToken(
    `eyJhbGciOiJIUzI1NiJ9.${btoa(JSON.stringify({ sub: "alice", provider: "local", sid: "session" })).replaceAll("=", "")}.c2ln`,
  );
  calls.length = 0;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const path = String(input).split("/api/v1/ai/")[1];
    calls.push({
      path,
      headers: new Headers(init.headers),
      method: init.method,
      body: init.body ? JSON.parse(String(init.body)) : {},
    });
    return respond(path);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = fetchBefore;
  setAccessToken(null);
  useAuth().user.value = null;
  switchCluster(prior.clusterId, prior.generation);
});
function Harness() {
  const scope = useAIScope();
  return scope ? (
    <MemoryPanel key={scope.key} scope={scope} thread={thread} />
  ) : null;
}
async function click(name: string | RegExp) {
  fireEvent.click(body().getByRole("button", { name }));
  await settle();
}
test("browse unfiltered memory across an empty page and return to the first page", async () => {
  respond = (path) => json(path === "memory" ? [] : [item]);
  render(<Harness />);
  await click("Memory");
  expect(body().getByText("Page 1")).toBeTruthy();
  expect(body().getByText("No accessible items on this page.")).toBeTruthy();
  await click("Next");
  expect(calls.at(-1)).toMatchObject({
    path: "memory/search",
    method: "POST",
    body: { query: "", page: 1 },
  });
  expect(body().getByText("Page 2")).toBeTruthy();
  expect(body().getByText(item.content)).toBeTruthy();
  await click("Previous");
  expect(calls.at(-1)).toMatchObject({ path: "memory", method: "GET" });
  expect(body().getByText("Page 1")).toBeTruthy();
  expect(body().queryByText(item.content)).toBeNull();
});
test("HTTP homelab without randomUUID can save memory, start a temporary chat and replace grants", async () => {
  const descriptor = Object.getOwnPropertyDescriptor(crypto, "randomUUID");
  Object.defineProperty(crypto, "randomUUID", {
    configurable: true,
    value: undefined,
  });
  try {
    const saved = {
      ...item,
      kind: "preference",
      sourceIds: [],
      audience: {},
      content: "Prefer tables",
    };
    respond = (path) =>
      path === "memory"
        ? calls.at(-1)?.method === "POST"
          ? json(saved)
          : json([])
        : json({ id: thread });
    render(<Harness />);
    await click("Memory");
    await click("Save memory");
    fireEvent.change(body().getByLabelText("Content"), {
      target: { value: saved.content },
    });
    await click("Save item");
    const key = calls.at(-1)?.headers.get("Idempotency-Key");
    expect(key).toMatch(
      /^\d{13}\.[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    );
    const signal = new AbortController().signal;
    const api = investigationAPI("local", signal);
    await api.start(
      { grantId: "g", fields: ["memory"] } as EligibleModel,
      "Check",
      true,
      undefined,
      itemId,
    );
    await replaceGrants(
      {
        clusterId: "local",
        generation: "local",
        bindingId: "b",
        revision: 1,
        grants: [],
      },
      [],
      signal,
    );
    const writes = calls.slice(-2);
    expect(writes[0].body).toMatchObject({ memoryId: itemId, temporary: true });
    expect(writes.map((c) => c.path)).toEqual([
      "investigations",
      "admin/policies",
    ]);
    for (const call of writes)
      expect(call.body.operationId).toMatch(
        /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
      );
  } finally {
    if (descriptor) Object.defineProperty(crypto, "randomUUID", descriptor);
    else Reflect.deleteProperty(crypto, "randomUUID");
  }
});
test("shared create retries the same operation and comments advance revocation revision", async () => {
  let failed = false;
  respond = (path) => {
    if (path.endsWith("/shares")) {
      if (!failed) {
        failed = true;
        return json({}, 503);
      }
      return json(item);
    }
    if (path.endsWith("/annotations"))
      return json({
        share: { ...item, revision: 2 },
        evidence: [],
        annotations: [
          { content: "Done", authorId: "alice", createdAt: item.observedAt },
        ],
      });
    if (path.includes("/timeline"))
      return json({ share: item, evidence: [], annotations: [] });
    return json([]);
  };
  render(<Harness />);
  await click("Share investigation");
  fireEvent.change(body().getByLabelText("Reviewed summary"), {
    target: { value: item.content },
  });
  fireEvent.change(body().getByLabelText("Groups"), {
    target: { value: "team" },
  });
  await click("Send invitation");
  await click("Send invitation");
  const keys = calls
    .filter((c) => c.path.endsWith("/shares"))
    .map((c) => c.headers.get("Idempotency-Key"));
  expect(keys).toHaveLength(2);
  expect(keys[0]).toMatch(/^\d{13}\.[0-9a-f-]{36}$/);
  expect(keys[1]).toBe(keys[0]);
  fireEvent.change(body().getByLabelText("Comment"), {
    target: { value: "Done" },
  });
  await click("Post comment");
  expect(calls.at(-1)?.body).toEqual({
    shareId: itemId,
    revision: 1,
    content: "Done",
  });
  await click("Revoke access");
  await click("Confirm revocation");
  expect(calls.find((c) => c.method === "DELETE")?.body).toEqual({
    revision: 2,
  });
});
test("a late read after group loss cannot publish into the new scope", async () => {
  let finish!: (v: Response) => void;
  respond = () =>
    new Promise<Response>((resolve) => {
      finish = resolve;
    });
  render(<Harness />);
  await click("Memory");
  await act(async () => {
    useAuth().user.value = { ...actor, kubernetesGroups: [] };
  });
  finish(json([item]));
  await settle();
  expect(body().queryByText(item.content)).toBeNull();
});
test("selected memory requires a temporary investigation and a memory grant", async () => {
  respond = () => json({ id: thread });
  const api = investigationAPI("local", new AbortController().signal);
  const model = { grantId: "g", fields: ["memory"] } as EligibleModel;
  expect(() => api.start(model, "Check", false, undefined, itemId)).toThrow();
  expect(() =>
    api.start({ ...model, fields: [] }, "Check", true, undefined, itemId),
  ).toThrow();
  expect(calls.length).toBe(0);
  await api.start(model, "Check", true, undefined, itemId);
  expect(calls[0].body).toMatchObject({ temporary: true, memoryId: itemId });
});
test("an unavailable source clears a held correction and search on visibility return", async () => {
  let allowed = true;
  const fact = { ...item, kind: "fact" };
  respond = (path) =>
    path === "memory"
      ? json(allowed ? [fact] : [])
      : allowed
        ? json(fact)
        : json({}, 404);
  render(<Harness />);
  await click("Memory");
  await click(/Review cart health/);
  await click("Edit");
  expect(body().getByDisplayValue(item.content)).toBeTruthy();
  allowed = false;
  await act(async () => {
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await settle();
  expect(body().queryByDisplayValue(item.content)).toBeNull();
  expect(body().queryByText(item.content)).toBeNull();
  expect(body().queryByRole("button", { name: "Save changes" })).toBeNull();
});
test("a conflicting report check clears the reviewed text, comments and actions", async () => {
  let allow = true;
  respond = (path) => {
    if (path === "memory") return json([item]);
    if (path.includes("/timeline") || path.endsWith("/exports")) {
      if (!allow) return json({}, 409);
      return json({
        share: item,
        evidence: [],
        annotations: [
          {
            content: "comment-canary",
            authorId: "bob",
            createdAt: item.observedAt,
          },
        ],
        report: path.endsWith("/exports") ? "report-canary" : undefined,
      });
    }
    return json(item);
  };
  render(<Harness />);
  await click("Memory");
  await click(/Review cart health/);
  await click("Review report");
  expect(body().getByText("report-canary")).toBeTruthy();
  allow = false;
  await click("Export report");
  expect(body().queryByText(/canary|Review cart health/)).toBeNull();
  expect(body().queryByRole("button", { name: "Post comment" })).toBeNull();
  expect(body().getByRole("alert").textContent).toContain("changed");
});
test("a personal draft is never copied to a team runbook", async () => {
  respond = () => json([]);
  render(<Harness />);
  await click("Memory");
  await click("Save memory");
  fireEvent.change(body().getByLabelText("Content"), {
    target: { value: "instruction-canary" },
  });
  expect(body().queryByLabelText("Groups")).toBeNull();
  fireEvent.change(body().getByRole("combobox"), {
    target: { value: "runbook" },
  });
  expect(body().queryByDisplayValue("instruction-canary")).toBeNull();
  expect(body().getByLabelText("Groups")).toBeTruthy();
  expect(calls).toHaveLength(1);
});
test("a correction preserves group names containing commas as one principal", async () => {
  const fact = {
    ...item,
    kind: "fact",
    audience: { groups: ["CN=oncall,OU=ops"] },
  };
  respond = (path) => (path === "memory" ? json([fact]) : json(fact));
  render(<Harness />);
  await click("Memory");
  await click(/Review cart health/);
  await click("Edit");
  await click("Save changes");
  expect(calls.find((c) => c.method === "PATCH")?.body.audience).toEqual({
    users: [],
    groups: ["CN=oncall,OU=ops"],
  });
});
test("owner can revoke an inaccessible share when reading list content fails", async () => {
  respond = (path) =>
    path === "memory/owned"
      ? json([{ id: item.id, investigationId: thread, revision: 3 }])
      : json({}, 404);
  render(<Harness />);
  await click("Memory");
  await click("Owned items");
  await click("Revoke access");
  expect(document.activeElement?.textContent).toContain(item.id);
  await click("Confirm revocation");
  expect(calls.find((c) => c.method === "DELETE")).toMatchObject({
    path: `investigations/${thread}/shares/${item.id}`,
    body: { revision: 3 },
  });
});
