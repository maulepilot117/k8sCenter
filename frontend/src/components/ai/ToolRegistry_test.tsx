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
const { ToolRegistry } = await import("./ToolRegistry.tsx");
const { RemoteTools } = await import("./RemoteTools.tsx");
const { useAIScope } = await import("@/src/lib/ai-session.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { switchCluster, currentTarget } = await import("@/lib/cluster.ts");
const original = currentTarget();
const savedFetch = globalThis.fetch;
const root = "tools/mcp";
const actor = {
  id: "alice",
  username: "alice",
  provider: "local",
  aiEnabled: true,
  kubernetesUsername: "alice",
  kubernetesGroups: [],
  roles: ["admin"],
};
const definition = {
  name: "status",
  annotations: { readOnlyHint: true },
  inputSchema: {
    type: "object",
    properties: { minutes: { type: "integer" }, live: { type: "boolean" } },
    required: ["minutes", "live"],
    additionalProperties: false,
  },
  outputSchema: {
    type: "object",
    properties: { healthy: { type: "boolean" } },
    required: ["healthy"],
    additionalProperties: false,
  },
};
const tool = {
  name: definition.name,
  definition,
  id: crypto.randomUUID(),
  endpoint: "https://example.org/mcp",
  protocol: "2026-07-28",
  serverName: "metrics",
  serverVersion: "1",
  digest: "a".repeat(64),
  state: "active",
  credentialVersion: 1,
  reviewedAt: new Date().toISOString(),
  reviewer: "alice",
  serverReview: "Verified origin",
  toolReview: "Checked read path",
  serverActors: ["alice", "bob"],
  toolActors: ["alice"],
};
const args = { minutes: 15, live: false };
const token = "dedicated_example_only";
const preview = {
  arguments: args,
  endpoint: tool.endpoint,
  name: tool.name,
  nonce: crypto.randomUUID(),
  digest: "b".repeat(64),
  expiresAt: new Date(Date.now() + 120000).toISOString(),
};
type Call = {
  path: string;
  method?: string;
  body: unknown;
  cluster: string | null;
  signal?: AbortSignal | null;
};
const calls: Call[] = [];
let respond: (call: Call) => Response | Promise<Response>;
function session(sid: string) {
  setAccessToken(
    `eyJhbGciOiJIUzI1NiJ9.${btoa(JSON.stringify({ sub: "alice", provider: "local", sid })).replaceAll("=", "")}.c2ln`,
  );
}
beforeEach(() => {
  switchCluster("local", "local");
  useAuth().user.value = actor;
  session("session");
  calls.length = 0;
  respond = ({ path }) =>
    path.endsWith("/preview")
      ? json(preview)
      : path.endsWith("/invoke")
        ? json({
            toolId: tool.id,
            digest: tool.digest,
            result: { healthy: true },
          })
        : json([tool]);
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const call = {
      path: String(input).split("/api/v1/ai/")[1],
      method: init.method,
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
  return scope ? <RemoteTools key={scope.key} scope={scope} /> : null;
}
async function click(name: string) {
  fireEvent.click(body().getByRole("button", { name }));
  await settle();
}
function fill(name: string, value: string) {
  fireEvent.change(body().getByLabelText(name), { target: { value } });
}
async function open() {
  render(<Harness />);
  expect(calls).toHaveLength(0);
  await click("Remote tools");
  expect(calls.map((c) => c.path)).toEqual([`${root}?offset=0`]);
}
async function review() {
  await open();
  fill("minutes", "15");
  fill("live", "false");
  await click("Preview request");
}
test("preview and consent send only the approved typed fields once, keeping evidence local", async () => {
  await review();
  expect(calls.at(-1)).toMatchObject({
    path: `${root}/${tool.id}/preview`,
    body: { arguments: args },
    cluster: "local",
  });
  expect(calls).toHaveLength(2);
  expect(document.body.textContent).toContain(tool.endpoint);
  await click("Send once");
  expect(calls.at(-1)?.body).toEqual({
    nonce: preview.nonce,
    digest: preview.digest,
    arguments: args,
    consent: true,
  });
  expect(calls.map((c) => c.path)).toEqual([
    `${root}?offset=0`,
    `${root}/${tool.id}/preview`,
    `${root}/${tool.id}/invoke`,
  ]);
  expect(document.body.textContent).toContain('"healthy": true');
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
  await click("Close remote tools");
  expect(document.body.textContent).not.toContain("healthy");
});
test("credential is write-only and revocation invalidates the outstanding preview", async () => {
  let credentialVersion = 0;
  respond = ({ path, method }) => {
    if (path.endsWith("/credential")) {
      credentialVersion = method === "POST" ? 1 : 0;
      return json({ id: tool.id });
    }
    if (path.endsWith("/preview")) return json(preview);
    return json([{ ...tool, credentialVersion }]);
  };
  await open();
  fill("Dedicated bearer token", token);
  await click("Save credential");
  expect(calls[1]?.body).toEqual({
    endpoint: tool.endpoint,
    token,
    credentialVersion: 0,
  });
  expect(
    (body().getByLabelText("Dedicated bearer token") as HTMLInputElement).value,
  ).toBe("");
  fill("minutes", "15");
  fill("live", "false");
  await click("Preview request");
  await click("Revoke credential");
  await click("Confirm revocation");
  expect(calls.find((c) => c.method === "DELETE")?.path).toBe(
    `${root}/${tool.id}/credential`,
  );
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
  expect(
    calls.filter((c) => JSON.stringify(c.body ?? {}).includes(token)),
  ).toHaveLength(1);
});
test("re-enrollment sends the revocation revision without enabling use", async () => {
  respond = ({ path }) =>
    path.endsWith("/credential")
      ? json({}, 409)
      : json([{ ...tool, credentialVersion: 0, credentialRevision: 17 }]);
  await open();
  fill("Dedicated bearer token", token);
  await click("Save credential");
  expect(calls[1]?.body).toEqual({
    endpoint: tool.endpoint,
    token,
    credentialVersion: 17,
  });
});
test("a stale replacement sends the displayed version and discards the draft on conflict", async () => {
  respond = ({ path }) =>
    path.endsWith("/credential")
      ? json({}, 409)
      : json([{ ...tool, credentialVersion: 42 }]);
  await open();
  fill("Dedicated bearer token", token);
  await click("Replace credential");
  expect(calls[1]?.body).toEqual({
    endpoint: tool.endpoint,
    token,
    credentialVersion: 42,
  });
  expect(body().getByRole("alert").textContent).toContain("changed");
  expect(body().queryByLabelText("Dedicated bearer token")).toBeNull();
  expect(calls).toHaveLength(2);
});
test("session replacement clears previews and drafts for the same account", async () => {
  await review();
  fill("Dedicated bearer token", token);
  act(() => session("next"));
  expect(body().queryByRole("dialog")).toBeNull();
  expect(body().queryByLabelText("Dedicated bearer token")).toBeNull();
});
test("a cluster switch aborts a late preview", async () => {
  let finish!: (response: Response) => void;
  respond = ({ path }) =>
    path.endsWith("/preview")
      ? new Promise((resolve) => {
          finish = resolve;
        })
      : json([tool]);
  await review();
  const signal = calls.at(-1)?.signal;
  act(() => switchCluster("second", "new-generation"));
  expect(signal?.aborted).toBe(true);
  finish(json(preview));
  await settle();
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
});
test("a mismatched preview never reaches consent", async () => {
  respond = ({ path }) =>
    path.endsWith("/preview")
      ? json({ ...preview, arguments: { ...args, minutes: 90 } })
      : json([tool]);
  await review();
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
  expect(body().getByRole("alert")).toBeTruthy();
});
test("unauthorized invocation clears the credential form and cannot be retried", async () => {
  await review();
  respond = () => json({}, 404);
  await click("Send once");
  expect(body().queryByLabelText("Dedicated bearer token")).toBeNull();
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
  expect(body().getByRole("alert")).toBeTruthy();
});
const policies = {
  clusterId: "local",
  generation: "local",
  bindingId: "review-registration",
  revision: 4,
  grants: [],
};
test("registration changes discard admin drafts and missing or stale policy blocks approval", async () => {
  const view = render(<ToolRegistry policies={policies} />);
  await settle();
  await click("Review new tool");
  fill("Server name", "stale draft");
  view.rerender(<ToolRegistry policies={{ ...policies, bindingId: "new" }} />);
  await settle();
  expect(body().queryByLabelText("Server name")).toBeNull();
  for (const policy of [
    null,
    { ...policies, clusterId: "remote" },
    { ...policies, generation: "old" },
    { ...policies, bindingId: " " },
  ]) {
    view.rerender(<ToolRegistry policies={policy} />);
    await settle();
    expect(
      (
        body().getByRole("button", {
          name: "Review new tool",
        }) as HTMLButtonElement
      ).disabled,
    ).toBe(true);
    expect(body().getByRole("alert").textContent).toContain("registration");
    expect(
      body().getByRole("heading", { name: "Approval history" }),
    ).toBeTruthy();
  }
  expect(calls.some((c) => c.method === "POST")).toBe(false);
});
test("review records both audiences and evidence, and disabling needs confirmation", async () => {
  let state = "active";
  respond = ({ path, method }) => {
    if (path.endsWith("/disable")) {
      state = "disabled";
      return json({ id: tool.id });
    }
    return method === "POST" ? json(tool) : json([{ ...tool, state }]);
  };
  render(<ToolRegistry policies={policies} />);
  await settle();
  await click("Review new tool");
  expect(document.querySelector("form")?.textContent).toContain(
    "review-registration",
  );
  expect(document.querySelector("form")?.textContent).toContain(
    "Generation local",
  );
  fill("HTTPS endpoint", tool.endpoint);
  fill("Server name", tool.serverName);
  fill("Server version", tool.serverVersion);
  fill("Server account IDs", "alice\nbob");
  fill("Tool account IDs", "alice");
  fill("Server review", tool.serverReview);
  fill("Tool review", tool.toolReview);
  fill("Tool definition (JSON)", JSON.stringify(definition));
  fireEvent.click(
    body().getByLabelText("I verified this server and tool are read-only"),
  );
  await click("Approve tool");
  expect(calls[1]?.path).toBe(`admin/${root}`);
  expect(calls[1]?.body).toEqual({
    bindingId: policies.bindingId,
    generation: policies.generation,
    endpoint: tool.endpoint,
    serverName: "metrics",
    serverVersion: "1",
    serverActors: ["alice", "bob"],
    toolActors: ["alice"],
    serverReview: tool.serverReview,
    toolReview: tool.toolReview,
    definition,
    readOnly: true,
    protocol: tool.protocol,
  });
  expect(document.body.textContent).toContain(tool.serverReview);
  fireEvent.click(document.querySelector("summary") as HTMLElement);
  await click("Disable tool");
  expect(calls.some((c) => c.path.endsWith("/disable"))).toBe(false);
  await click("Confirm disable");
  expect(calls.some((c) => c.path === `admin/${root}/${tool.id}/disable`)).toBe(
    true,
  );
  expect(body().queryByRole("button", { name: "Disable tool" })).toBeNull();
});
test("an idle approval refresh keeps the selected destination and evicts revoked previews", async () => {
  await review();
  const other = {
    ...tool,
    id: crypto.randomUUID(),
    endpoint: "https://new.example.org/mcp",
  };
  respond = () => json([other, tool]);
  fireEvent(document, new Event("visibilitychange"));
  await settle();
  expect((body().getByLabelText("Tool") as HTMLSelectElement).value).toBe(
    tool.id,
  );
  expect(body().queryByRole("button", { name: "Send once" })).toBeTruthy();
  respond = () => json([]);
  fireEvent(document, new Event("visibilitychange"));
  await settle();
  expect(body().queryByRole("button", { name: "Send once" })).toBeNull();
  expect(body().queryByLabelText("Dedicated bearer token")).toBeNull();
  expect(document.body.textContent).not.toContain(tool.endpoint);
});
test("a replacement token draft never previews using the old credential", async () => {
  await open();
  fill("Dedicated bearer token", token);
  fill("minutes", "15");
  fill("live", "false");
  await click("Preview request");
  expect(calls).toHaveLength(1);
  expect(body().getByRole("alert").textContent).toContain("credential");
});
test("unreviewed result fields are never rendered", async () => {
  await review();
  respond = () =>
    json({
      toolId: tool.id,
      digest: tool.digest,
      result: { healthy: true, text: "unexpected evidence" },
    });
  await click("Send once");
  expect(document.body.textContent).not.toContain("unexpected evidence");
  expect(body().queryByRole("heading", { name: "Tool result" })).toBeNull();
  expect(body().getByRole("alert")).toBeTruthy();
});
