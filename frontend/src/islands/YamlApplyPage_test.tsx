import { afterAll, afterEach, expect, mock, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import type { Capability, ReasonCode } from "@/lib/capability-types.ts";
import type { ValidateDocument } from "@/lib/yaml-apply.ts";
import { investigationEvent } from "@/src/lib/ai-context.ts";
import {
  currentTarget,
  LOCAL_CLUSTER_ID,
  switchCluster,
} from "@/src/lib/cluster.ts";
import { act, render, setupDom } from "@/src/test-utils/render.tsx";

/**
 * Render-level coverage for the Apply YAML page: what the operator sees for
 * each capability state, and how the Apply button and pinned-target label
 * follow the preview. The page runs against the real hook, capability client
 * and api() with fetch routed by URL, so the assertions cover the wiring the
 * hook-level tests cannot see.
 *
 * The editor island is replaced by a plain textarea that honours the same
 * value/onChange contract, so the test can type into it directly.
 */
const realYamlEditor = { ...(await import("./YamlEditor.tsx")) };
mock.module("./YamlEditor.tsx", () => ({
  default: (props: { value: string; onChange?: (v: string) => void }) => (
    <textarea
      data-testid="yaml"
      value={props.value}
      onInput={(e) =>
        props.onChange?.((e.currentTarget as HTMLTextAreaElement).value)
      }
    />
  ),
}));

const { default: YamlApplyPage } = await import("./YamlApplyPage.tsx");

// A real origin, so the page can read ?repairOf= and rewrite its own URL.
const PAGE_URL = "http://localhost/tools/yaml-apply";
setupDom({ browser: true });
(
  window as unknown as { happyDOM: { setURL(url: string): void } }
).happyDOM.setURL(PAGE_URL);
afterAll(() => {
  mock.module("./YamlEditor.tsx", () => realYamlEditor);
});

interface Call {
  url: string;
  clusterHeader: string | null;
}

let calls: Call[] = [];
let mounted: ReturnType<typeof render> | null = null;
let originalFetch: typeof globalThis.fetch | undefined;

afterEach(() => {
  if (mounted) {
    mounted.unmount();
    mounted = null;
  }
  if (originalFetch) globalThis.fetch = originalFetch;
  originalFetch = undefined;
  setAccessToken(null);
});

function row(operation: string, reasonCode: ReasonCode): Capability {
  return {
    operation: operation as Capability["operation"],
    label: operation === "yaml.apply" ? "Apply YAML" : "Validate YAML",
    platformSupported: reasonCode !== "unsupported_platform",
    discoveryPresent: null,
    reachable: reasonCode !== "unreachable",
    authorized: reasonCode !== "forbidden",
    observedAt: "2026-09-27T00:00:00Z",
    reasonCode,
  };
}

/**
 * Routes each request by URL. Validate echoes the X-Cluster-ID it was sent to,
 * which is exactly what the backend does with the resolved target.
 */
function stubFetch(
  applyReason: ReasonCode = "ok",
  applyWarnings?: string[],
  documents: ValidateDocument[] = [
    { index: 0, kind: "ConfigMap", name: "cm", valid: true },
  ],
) {
  calls = [];
  originalFetch = globalThis.fetch;
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    const clusterHeader = new Headers(init?.headers).get("X-Cluster-ID");
    calls.push({ url, clusterHeader });
    let data: unknown = {};
    const capMatch = url.match(/\/api\/v1\/capabilities\/(.+)$/);
    const clusterMatch = url.match(/\/api\/v1\/clusters\/(.+)$/);
    if (capMatch) {
      data = {
        clusterId: decodeURIComponent(capMatch[1]),
        capabilities: [
          row("yaml.validate", "ok"),
          row("yaml.apply", applyReason),
        ],
      };
    } else if (clusterMatch) {
      const id = decodeURIComponent(clusterMatch[1]);
      data = { id, name: `name-of-${id}` };
    } else if (url.startsWith("/api/v1/yaml/validate")) {
      data = {
        documents,
        valid: true,
        targetCluster: clusterHeader,
        targetGeneration: clusterHeader === LOCAL_CLUSTER_ID ? "local" : "gen",
      };
    } else if (url.startsWith("/api/v1/yaml/apply")) {
      data = {
        results: [
          {
            index: 0,
            kind: "ConfigMap",
            name: "cm",
            action: "created",
            warnings: applyWarnings,
          },
        ],
        summary: {
          total: 1,
          created: 1,
          configured: 0,
          unchanged: 0,
          failed: 0,
        },
      };
    }
    return Promise.resolve(
      new Response(JSON.stringify({ data }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
  }) as typeof globalThis.fetch;
}

const flush = () =>
  act(async () => {
    await new Promise((r) => setTimeout(r, 0));
  });

async function mount() {
  mounted = render(<YamlApplyPage />);
  await flush();
  return mounted.container as HTMLElement;
}

function button(root: HTMLElement, label: string): HTMLButtonElement {
  const found = [...root.querySelectorAll("button")].find(
    (b) => b.textContent?.trim() === label,
  );
  if (!found) throw new Error(`no "${label}" button`);
  return found;
}

async function click(el: HTMLElement) {
  await act(async () => {
    el.click();
    await new Promise((r) => setTimeout(r, 0));
  });
  // A preview starts follow-up requests from an effect (GitOps ownership);
  // let those settle too.
  await flush();
  await flush();
}

async function type(root: HTMLElement, text: string) {
  const editor = root.querySelector<HTMLTextAreaElement>("[data-testid=yaml]");
  if (!editor) throw new Error("editor stub not rendered");
  await act(async () => {
    editor.value = text;
    editor.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

/** Unique per test, so no earlier test's capability cache entry can answer. */
let n = 0;
function freshCluster() {
  const id = `cluster-${++n}`;
  switchCluster(id, `gen-${n}`);
  return id;
}

test("blocked, unsupported and unknown render as three different notices", async () => {
  const seen: Array<{ tone: string | null; text: string }> = [];
  for (const reason of [
    "forbidden",
    "unsupported_platform",
    "authz_namespace_scoped",
  ] as const) {
    freshCluster();
    stubFetch(reason);
    const root = await mount();
    const notice = root.querySelector("[data-tone]");
    seen.push({
      tone: notice?.getAttribute("data-tone") ?? null,
      text: notice?.textContent ?? "",
    });
    mounted?.unmount();
    mounted = null;
    if (originalFetch) globalThis.fetch = originalFetch;
  }

  expect(seen.map((s) => s.tone)).toEqual([
    "blocked",
    "unsupported",
    "unknown",
  ]);
  expect(seen[0].text).toContain("Blocked right now");
  expect(seen[1].text).toContain("Not supported");
  expect(seen[2].text).toContain("Could not confirm");
  // An outage or missing RBAC is never worded as something k8sCenter cannot do.
  expect(seen[0].text).not.toContain("Not supported");
});

test("an all-ok cluster shows no capability notice", async () => {
  freshCluster();
  stubFetch("ok");
  const root = await mount();

  expect(root.querySelector("[data-tone]")).toBeNull();
  expect(calls[0].url).toMatch(/\/api\/v1\/capabilities\/cluster-\d+$/);
});

test("Apply stays disabled until a preview pins a target, and editing unpins it", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubFetch();
  const root = await mount();

  await type(root, "kind: ConfigMap");
  expect(button(root, "Apply").disabled).toBe(true);
  expect(root.textContent).toContain("Validate to choose the cluster");

  await click(button(root, "Validate"));
  expect(button(root, "Apply").disabled).toBe(false);
  expect(root.textContent).toContain("Applies to the local cluster");
  expect(root.textContent).toContain("1 resource validated: all valid");

  await type(root, "kind: ConfigMap\n# edited");
  expect(button(root, "Apply").disabled).toBe(true);
  expect(root.textContent).not.toContain("Applies to");
  expect(root.textContent).not.toContain("all valid");
});

test("AI review requires a live, validated target and an edit unpins it", async () => {
  const { useAuth } = await import("@/lib/auth.ts");
  const auth = useAuth();
  const before = auth.user.value;
  const original = currentTarget();
  const label = "Review change with AI";
  const opened: unknown[] = [];
  const capture = (e: Event) => {
    opened.push((e as CustomEvent).detail);
  };
  window.addEventListener(investigationEvent, capture);
  try {
    switchCluster(LOCAL_CLUSTER_ID, "local");
    auth.user.value = {
      id: "alice",
      username: "alice",
      provider: "local",
      kubernetesUsername: "alice",
      kubernetesGroups: [],
      roles: [],
      aiEnabled: true,
    };
    const doc = {
      index: 0,
      kind: "Deployment",
      name: "web",
      valid: true,
      live: {
        apiVersion: "apps/v1",
        resource: "deployments",
        namespace: "default",
        uid: "existing-uid",
      },
    };
    stubFetch("ok", undefined, [doc]);
    const root = await mount();
    await type(root, "kind: Deployment\n# private draft");
    expect(root.textContent).not.toContain(label);
    await click(button(root, "Validate"));
    expect(button(root, label).disabled).toBe(false);
    await click(button(root, label));
    expect(opened).toEqual([
      {
        intent: "review-change",
        target: {
          clusterId: "local",
          generation: "local",
          group: "apps",
          version: "v1",
          resource: "deployments",
          namespace: "default",
          name: "web",
          uid: "existing-uid",
        },
      },
    ]);
    act(() => switchCluster("remote", "new-generation"));
    expect(button(root, label).disabled).toBe(true);
    act(() => switchCluster("local", "local"));
    await type(root, "kind: Deployment\n# edited");
    expect(root.textContent).not.toContain(label);
    doc.live.apiVersion = "example.com/v1";
    await click(button(root, "Validate"));
    expect(button(root, label).disabled).toBe(true);
    expect(calls.some((c) => c.url.includes("/ai/"))).toBe(false);
  } finally {
    window.removeEventListener(investigationEvent, capture);
    mounted?.unmount();
    mounted = null;
    auth.user.value = before;
    switchCluster(original.clusterId, original.generation);
  }
});

test("after a switch the page names both clusters and Apply stays pinned", async () => {
  const a = freshCluster();
  stubFetch();
  const root = await mount();
  await type(root, "kind: ConfigMap");
  await click(button(root, "Validate"));

  const b = `cluster-${++n}`;
  await act(async () => {
    switchCluster(b, `gen-${n}`);
    await new Promise((r) => setTimeout(r, 0));
  });
  await flush();

  expect(root.textContent).toContain(`You are now viewing name-of-${b}`);
  expect(root.textContent).toContain(`Apply still targets name-of-${a}`);

  await click(button(root, "Apply"));
  const apply = calls.find((c) => c.url.startsWith("/api/v1/yaml/apply"));
  expect(apply?.clusterHeader).toBe(a);
  expect(
    new URL(apply?.url ?? "", "http://x").searchParams.get("targetCluster"),
  ).toBe(a);
});

test("one click on Apply sends exactly one apply request", async () => {
  freshCluster();
  stubFetch();
  const root = await mount();
  await type(root, "kind: ConfigMap");
  await click(button(root, "Validate"));

  await click(button(root, "Apply"));

  const applies = calls.filter((c) => c.url.startsWith("/api/v1/yaml/apply"));
  expect(applies).toHaveLength(1);
});

test("an apply shows the API server's deprecation warnings under the document", async () => {
  freshCluster();
  stubFetch("ok", ["spec.externalIPs is deprecated"]);
  const root = await mount();
  await type(root, "kind: ConfigMap");
  await click(button(root, "Validate"));

  await click(button(root, "Apply"));

  expect(root.textContent).toContain("Warning: spec.externalIPs is deprecated");
});

test("Re-preview moves the pin to the cluster now on screen", async () => {
  freshCluster();
  stubFetch();
  const root = await mount();
  await type(root, "kind: ConfigMap");
  await click(button(root, "Validate"));

  const b = `cluster-${++n}`;
  await act(async () => {
    switchCluster(b, `gen-${n}`);
    await new Promise((r) => setTimeout(r, 0));
  });
  await flush();

  await click(button(root, `Re-preview on name-of-${b}`));

  expect(root.textContent).not.toContain("You are now viewing");
  expect(root.textContent).toContain(`Applies to name-of-${b}`);
  const validates = calls.filter((c) =>
    c.url.startsWith("/api/v1/yaml/validate"),
  );
  expect(validates.at(-1)?.clusterHeader).toBe(b);
});

// --- Tracked apply, ownership and repair (Release E U31) ---------------------

const OP_ID = "6f1d3c52-4b1e-4f0a-9c53-0d7a2b8e1f64";

interface Reply {
  status?: number;
  body: unknown;
}

interface Sent {
  url: string;
  method: string;
  body: string | null;
}

const ok = (data: unknown): Reply => ({ body: { data } });
const refused = (
  status: number,
  reason?: string,
  extra?: Record<string, unknown>,
): Reply => ({
  status,
  body: { error: { code: status, message: "refused", reason, extra } },
});

function tracking(over: Record<string, unknown> = {}) {
  return {
    operationId: OP_ID,
    receiptUrl: `/v1/changes/${OP_ID}`,
    state: "applied",
    clusterId: "local",
    clusterGeneration: "local",
    contentDigest: "sha256:abc",
    recordedThrough: 1,
    notAttempted: 0,
    unrecorded: 0,
    replayed: false,
    containsSecret: false,
    objects: [],
    verification: {
      state: "pending",
      url: `/v1/changes/${OP_ID}/verification`,
    },
    warnings: [],
    ...over,
  };
}

function applied(trackingBlock?: Record<string, unknown>): Reply {
  return ok({
    results: [{ index: 0, kind: "ConfigMap", name: "cm", action: "created" }],
    summary: { total: 1, created: 1, configured: 0, unchanged: 0, failed: 0 },
    ...(trackingBlock ? { tracking: trackingBlock } : {}),
  });
}

function confirmedOwnership() {
  return {
    object: {
      clusterId: "local",
      kind: "ConfigMap",
      namespace: "default",
      name: "cm",
    },
    controller: "argocd",
    confidence: "confirmed",
    reason: "confirmed-argo-status",
    apps: [
      {
        appId: "argo:argocd:shop",
        tool: "argocd",
        kind: "Application",
        namespace: "argocd",
        name: "shop",
        source: { repoURL: "https://git.example.com/shop.git" },
        suspended: false,
      },
    ],
    identityBasis: "group-kind-namespace-name",
    uidConfirmed: false,
    writableGitSource: false,
    observedAt: "2026-10-01T00:00:00Z",
  };
}

let sent: Sent[] = [];
/** While true, a stubTracked `validate` reply answers /yaml/validate. */
let failValidate = true;

/** Like stubFetch, plus the /v1/changes probe, ownership and a chosen apply reply. */
function stubTracked(
  opts: {
    changes?: Reply;
    /** A function answers each ownership request in turn, possibly late. */
    ownership?: Reply | ((n: number) => Promise<Reply>);
    /** "network" rejects the apply as a dropped connection would. */
    apply?: Reply | "network";
    /** Overrides the validated documents. */
    documents?: unknown[];
    /** Answers validate while `failValidate` is set. */
    validate?: Reply;
  } = {},
) {
  sent = [];
  originalFetch = globalThis.fetch;
  let ownershipCalls = 0;
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    if (url.startsWith("/api/v1/yaml/apply") && opts.apply === "network") {
      sent.push({ url, method: "POST", body: null });
      return Promise.reject(new TypeError("Failed to fetch"));
    }
    if (
      url.startsWith("/api/v1/changes/ownership") &&
      typeof opts.ownership === "function"
    ) {
      sent.push({
        url,
        method: "POST",
        body: typeof init?.body === "string" ? init.body : null,
      });
      return opts.ownership(ownershipCalls++).then(
        (reply) =>
          new Response(JSON.stringify(reply.body), {
            status: reply.status ?? 200,
            headers: { "Content-Type": "application/json" },
          }),
      );
    }
    const clusterHeader = new Headers(init?.headers).get("X-Cluster-ID");
    sent.push({
      url,
      method: init?.method ?? "GET",
      body: typeof init?.body === "string" ? init.body : null,
    });
    let reply: Reply = ok({});
    if (url.startsWith("/api/v1/capabilities/")) {
      reply = ok({
        clusterId: "local",
        capabilities: [row("yaml.validate", "ok"), row("yaml.apply", "ok")],
      });
    } else if (url.startsWith("/api/v1/clusters/")) {
      const id = decodeURIComponent(url.slice("/api/v1/clusters/".length));
      reply = ok({ id, name: `name-of-${id}` });
    } else if (url.startsWith("/api/v1/changes/ownership")) {
      reply =
        (opts.ownership as Reply | undefined) ??
        ok({ clusterId: "local", results: [] });
    } else if (url.startsWith("/api/v1/changes")) {
      reply = opts.changes ?? { body: { data: [], metadata: { total: 0 } } };
    } else if (
      url.startsWith("/api/v1/yaml/validate") &&
      opts.validate &&
      failValidate
    ) {
      reply = opts.validate;
    } else if (url.startsWith("/api/v1/yaml/validate")) {
      reply = ok({
        documents: opts.documents ?? [
          {
            index: 0,
            kind: "ConfigMap",
            name: "cm",
            namespace: "default",
            valid: true,
          },
        ],
        valid: true,
        targetCluster: clusterHeader,
        targetGeneration: "local",
      });
    } else if (url.startsWith("/api/v1/yaml/apply")) {
      reply = (opts.apply as Reply | undefined) ?? applied(tracking());
    }
    return Promise.resolve(
      new Response(JSON.stringify(reply.body), {
        status: reply.status ?? 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
  }) as typeof globalThis.fetch;
}

const CM_YAML =
  "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n  namespace: default\n";

function trackingBox(root: HTMLElement): HTMLInputElement {
  const label = [...root.querySelectorAll("label")].find((l) =>
    l.textContent?.includes("Keep a record of this change"),
  );
  const box = label?.querySelector("input");
  if (!box) throw new Error("no tracking checkbox");
  return box;
}

const applyUrl = () =>
  new URL(
    sent.find((s) => s.url.startsWith("/api/v1/yaml/apply"))?.url ?? "/",
    "http://x",
  );

async function validateAndApply(root: HTMLElement) {
  await type(root, CM_YAML);
  await click(button(root, "Validate"));
  await click(button(root, "Apply"));
}

test("tracking defaults on when change records are reachable and the apply is recorded", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked();
  const root = await mount();
  expect(trackingBox(root).checked).toBe(true);
  expect(trackingBox(root).disabled).toBe(false);

  await validateAndApply(root);

  expect(applyUrl().searchParams.get("trackedOperationId")).toMatch(
    /^[0-9a-f-]{36}$/,
  );
  const link = [...root.querySelectorAll("a")].find((a) =>
    a.textContent?.startsWith("View change receipt"),
  );
  expect(link?.getAttribute("href")).toBe(`/changes/${OP_ID}`);
  const panel = root.querySelector('[aria-label="Change record"]');
  expect(panel?.textContent).toContain("Applied");
  expect(panel?.textContent).toContain("Verification pending");
});

test("a 503 from change records disables tracking, explains it, and applies untracked", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ changes: refused(503), apply: applied() });
  const root = await mount();
  const box = trackingBox(root);
  expect(box.checked).toBe(false);
  expect(box.disabled).toBe(true);
  const note = root.querySelector(`#${box.getAttribute("aria-describedby")}`);
  expect(note?.textContent).toContain("Change records are unavailable");

  await validateAndApply(root);
  expect(applyUrl().searchParams.has("trackedOperationId")).toBe(false);
  expect(root.querySelector('[aria-label="Change record"]')).toBeNull();
});

test("a 404 from change records says the server does not keep them", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ changes: refused(404) });
  const root = await mount();
  expect(trackingBox(root).disabled).toBe(true);
  expect(root.textContent).toContain(
    "This server does not keep change records.",
  );
});

test("a tracked apply without a tracking block says it was not recorded", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: applied() });
  const root = await mount();
  await validateAndApply(root);
  expect(root.textContent).toContain(
    "This apply was not recorded: the server returned no change record.",
  );
});

test("a confirmed controller is warned about before apply, with no Git write", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    ownership: ok({ clusterId: "local", results: [confirmedOwnership()] }),
  });
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));

  const ownershipCall = sent.find((s) => s.url === "/api/v1/changes/ownership");
  expect(JSON.parse(ownershipCall?.body ?? "{}")).toEqual({
    clusterId: "local",
    objects: [
      { kind: "ConfigMap", name: "cm", namespace: "default", version: "v1" },
    ],
  });
  const text = root.textContent ?? "";
  expect(text).toContain(
    "1 of these objects is managed by a GitOps controller",
  );
  expect(text).toContain(
    "Managed by Argo CD application argo:argocd:shop. Applying here changes the live object; the controller may revert it on its next sync.",
  );
  expect(text.toLowerCase()).not.toContain("pull request");
  expect(text).not.toContain("git.example.com");
});

test("a failed ownership check is never shown as unmanaged", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ ownership: refused(504) });
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));
  expect(root.textContent).toContain(
    "Checking GitOps ownership timed out, so it is unknown.",
  );
  expect(root.textContent).not.toContain("managed by a GitOps controller");
});

test("ownership from a different cluster than the preview is discarded", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    ownership: ok({ clusterId: "elsewhere", results: [confirmedOwnership()] }),
  });
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));
  expect(root.textContent).toContain("different cluster than the preview");
  expect(root.textContent).not.toContain("argo:argocd:shop");
});

test("an unknown outcome explains itself and offers no retry button", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    apply: applied(
      tracking({ state: "unknown", unrecorded: 2, notAttempted: 1 }),
    ),
  });
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));
  const before = root.querySelectorAll("button").length;
  await click(button(root, "Apply"));

  const panel = root.querySelector('[aria-label="Change record"]');
  expect(panel?.textContent).toContain("Outcome unknown");
  expect(panel?.textContent).toContain("no one-click retry");
  expect(panel?.textContent).toContain("2 documents have no recorded outcome");
  expect(panel?.textContent).toContain("1 document was not attempted");
  expect(panel?.querySelectorAll("button")).toHaveLength(0);
  expect(root.querySelectorAll("button").length).toBe(before);
});

test("a replayed response says nothing was applied twice", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: applied(tracking({ replayed: true })) });
  const root = await mount();
  await validateAndApply(root);
  expect(root.textContent).toContain("Nothing was applied a second time.");
});

test("an in-flight refusal links to the running change's receipt", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    apply: refused(409, "operation_in_flight", { receiptId: OP_ID }),
  });
  const root = await mount();
  await validateAndApply(root);
  expect(root.querySelector('[role="alert"]')?.textContent).toContain(
    "This apply is still running",
  );
  const link = [...root.querySelectorAll("a")].find((a) =>
    a.textContent?.includes("still running"),
  );
  expect(link?.getAttribute("href")).toBe(`/changes/${OP_ID}`);
});

test("a repair link never prefills content and travels with the tracked apply", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  history.replaceState(null, "", `/tools/yaml-apply?repairOf=${OP_ID}`);
  try {
    stubTracked();
    const root = await mount();
    expect(root.textContent).toContain("Repairing change 6f1d3c52.");
    expect(root.textContent).toContain(
      "k8sCenter does not store applied content",
    );
    // Nothing was loaded from the receipt: no receipt read, editor untouched.
    expect(sent.some((s) => s.url.startsWith(`/api/v1/changes/${OP_ID}`))).toBe(
      false,
    );
    const editor =
      root.querySelector<HTMLTextAreaElement>("[data-testid=yaml]");
    expect(editor?.value.startsWith("# Paste or type")).toBe(true);

    await validateAndApply(root);
    expect(applyUrl().searchParams.get("repairOf")).toBe(OP_ID);

    await click(button(root, "Stop repairing"));
    expect(root.textContent).not.toContain("Repairing change");
    expect(location.search).toBe("");
  } finally {
    history.replaceState(null, "", "/tools/yaml-apply");
  }
});

test("an unconfirmed probe leaves tracking off but available, and says so", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ changes: refused(500) });
  const root = await mount();
  const box = trackingBox(root);
  expect(box.checked).toBe(false);
  expect(box.disabled).toBe(false);
  expect(
    root.querySelector(`#${box.getAttribute("aria-describedby")}`)?.textContent,
  ).toContain("Could not confirm that change records are available");

  await act(async () => {
    box.click();
  });
  expect(trackingBox(root).checked).toBe(true);
  await validateAndApply(root);
  expect(applyUrl().searchParams.get("trackedOperationId")).toMatch(
    /^[0-9a-f-]{36}$/,
  );
});

const ATTEMPT_LINK = "This attempt may have changed the cluster";

function attemptLink(root: HTMLElement): HTMLAnchorElement | undefined {
  return [...root.querySelectorAll("a")].find((a) =>
    a.textContent?.startsWith("change receipt"),
  );
}

test("a store failure that applied nothing under a fresh id says so, with no receipt link", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    apply: refused(503, "receipt_store_unavailable", {
      applied: false,
      retrySameOperationId: false,
    }),
  });
  const root = await mount();
  await validateAndApply(root);
  const alert = root.querySelector('[role="alert"]')?.textContent ?? "";
  expect(alert).toContain("Nothing was applied by this request.");
  expect(alert).toContain("The next apply starts a new change.");
  expect(root.textContent).not.toContain(ATTEMPT_LINK);
});

test("applied:false with retrySameOperationId still points at the receipt: an earlier send may have applied", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    apply: refused(503, "receipt_store_unavailable", {
      applied: false,
      retrySameOperationId: true,
    }),
  });
  const root = await mount();
  await validateAndApply(root);
  const alert = root.querySelector('[role="alert"]')?.textContent ?? "";
  expect(alert).toContain("Nothing was applied by this request.");
  expect(alert).toContain(
    "An earlier attempt with this operation id may already have applied",
  );
  const sentId = applyUrl().searchParams.get("trackedOperationId");
  expect(attemptLink(root)?.getAttribute("href")).toBe(`/changes/${sentId}`);
});

test("a definite refusal (pin mismatch 409) shows no attempt receipt link", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    apply: refused(409, "cluster_pin_mismatch", {
      pinnedClusterId: "local",
      requestClusterId: "other",
    }),
  });
  const root = await mount();
  await validateAndApply(root);
  expect(root.querySelector('[role="alert"]')?.textContent).toContain(
    "Apply refused",
  );
  expect(root.textContent).not.toContain(ATTEMPT_LINK);
  expect(attemptLink(root)).toBeUndefined();
});

for (const status of [400, 403, 413]) {
  test(`a ${status} refusal shows no attempt receipt link`, async () => {
    switchCluster(LOCAL_CLUSTER_ID, "local");
    stubTracked({ apply: refused(status) });
    const root = await mount();
    await validateAndApply(root);
    expect(root.querySelector('[role="alert"]')).not.toBeNull();
    expect(attemptLink(root)).toBeUndefined();
  });
}

test("a later failed validation clears the attempt receipt link", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: "network", validate: refused(500) });
  const root = await mount();
  // Validate succeeds the first time only.
  await type(root, CM_YAML);
  failValidate = false;
  await click(button(root, "Validate"));
  await click(button(root, "Apply"));
  expect(attemptLink(root)).toBeDefined();

  failValidate = true;
  await click(button(root, "Validate"));
  expect(root.querySelector('[role="alert"]')).not.toBeNull();
  expect(attemptLink(root)).toBeUndefined();
  expect(root.textContent).not.toContain(ATTEMPT_LINK);
});

test("a successful tracked apply then a failed validation shows no attempt link", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ validate: refused(500) });
  const root = await mount();
  await type(root, CM_YAML);
  failValidate = false;
  await click(button(root, "Validate"));
  await click(button(root, "Apply"));
  failValidate = true;
  await click(button(root, "Validate"));
  expect(root.querySelector('[role="alert"]')).not.toBeNull();
  expect(attemptLink(root)).toBeUndefined();
});

test("a store failure that did not confirm the outcome points at the attempt's receipt", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    apply: refused(503, "receipt_store_unavailable", {
      retrySameOperationId: true,
    }),
  });
  const root = await mount();
  await validateAndApply(root);
  const alert = root.querySelector('[role="alert"]')?.textContent ?? "";
  expect(alert).not.toContain("nothing was applied");
  expect(alert).toContain("did not confirm whether anything was applied");
  const sentId = applyUrl().searchParams.get("trackedOperationId");
  const link = [...root.querySelectorAll("a")].find((a) =>
    a.textContent?.startsWith("change receipt"),
  );
  expect(link?.getAttribute("href")).toBe(`/changes/${sentId}`);
});

test("a dropped connection points at the attempt's receipt", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: "network" });
  const root = await mount();
  await validateAndApply(root);
  const sentId = applyUrl().searchParams.get("trackedOperationId");
  expect(root.textContent).toContain(ATTEMPT_LINK);
  const link = [...root.querySelectorAll("a")].find((a) =>
    a.textContent?.startsWith("change receipt"),
  );
  expect(link?.getAttribute("href")).toBe(`/changes/${sentId}`);
});

test("a record naming a different operation id is flagged; case alone is not", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  const other = "11111111-2222-4333-8444-555555555555";
  stubTracked({ apply: applied(tracking({ operationId: other })) });
  let root = await mount();
  await validateAndApply(root);
  expect(root.textContent).toContain(
    "This record names a different operation id than this apply sent.",
  );
  mounted?.unmount();
  mounted = null;
  if (originalFetch) globalThis.fetch = originalFetch;

  // Same id, upper-cased by the server: the same operation.
  let echoed = "";
  stubTracked();
  const inner = globalThis.fetch;
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    if (url.startsWith("/api/v1/yaml/apply")) {
      echoed = (
        new URL(url, "http://x").searchParams.get("trackedOperationId") ?? ""
      ).toUpperCase();
      sent.push({ url, method: "POST", body: null });
      return Promise.resolve(
        new Response(
          JSON.stringify(applied(tracking({ operationId: echoed })).body),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    }
    return inner(input, init);
  }) as typeof globalThis.fetch;
  root = await mount();
  await validateAndApply(root);
  expect(echoed).not.toBe("");
  expect(root.textContent).not.toContain("names a different operation id");
});

test("a late ownership answer for a superseded preview is discarded", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  let releaseFirst: (r: Reply) => void = () => {};
  stubTracked({
    ownership: (n) =>
      n === 0
        ? new Promise<Reply>((resolve) => {
            releaseFirst = resolve;
          })
        : Promise.resolve(
            ok({
              clusterId: "local",
              results: [
                {
                  ...confirmedOwnership(),
                  controller: "none",
                  confidence: "unknown",
                  reason: "no-evidence",
                  apps: [],
                },
              ],
            }),
          ),
  });
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));
  // A second preview supersedes the first before its ownership answers.
  await click(button(root, "Validate"));
  await act(async () => {
    releaseFirst(ok({ clusterId: "local", results: [confirmedOwnership()] }));
    await new Promise((r) => setTimeout(r, 0));
  });
  await flush();

  expect(root.textContent).toContain(
    "No Argo CD or Flux CD application you can see claims this object.",
  );
  expect(root.textContent).not.toContain("argo:argocd:shop");
  expect(root.textContent).not.toContain("managed by a GitOps controller");
});

test("a document whose API group cannot be read is shown as not checked", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({
    documents: [
      {
        index: 0,
        kind: "Deployment",
        name: "api",
        namespace: "web",
        valid: true,
      },
    ],
  });
  const root = await mount();
  // The YAML disagrees with what the server validated, so its group is not
  // trusted; nothing is sent group-less.
  await type(
    root,
    "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n",
  );
  await click(button(root, "Validate"));
  expect(sent.some((s) => s.url === "/api/v1/changes/ownership")).toBe(false);
  const list = root.querySelector('[aria-label="GitOps ownership"]');
  expect(list?.textContent).toContain("Not checked");
  expect(list?.textContent).toContain("Ownership is unknown.");
  expect(list?.textContent).not.toContain("Not managed");
});

test("a repair for a change on another cluster warns before validating", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  history.replaceState(
    null,
    "",
    `/tools/yaml-apply?repairOf=${OP_ID}&cluster=remote-a`,
  );
  try {
    stubTracked();
    const root = await mount();
    expect(root.textContent).toContain(
      "The original change was applied to name-of-remote-a",
    );
    expect(root.textContent).toContain("you are viewing the local cluster");
  } finally {
    history.replaceState(null, "", "/tools/yaml-apply");
  }
});

test("a repair on the cluster it came from does not warn", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  history.replaceState(
    null,
    "",
    `/tools/yaml-apply?repairOf=${OP_ID}&cluster=local`,
  );
  try {
    stubTracked();
    const root = await mount();
    expect(root.textContent).toContain("Repairing change");
    expect(root.textContent).not.toContain(
      "The original change was applied to",
    );
  } finally {
    history.replaceState(null, "", "/tools/yaml-apply");
  }
});

test("a malformed repair link is refused rather than sent", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  history.replaceState(null, "", "/tools/yaml-apply?repairOf=not-a-uuid");
  try {
    stubTracked();
    const root = await mount();
    expect(root.textContent).toContain("does not name a valid change");
    await validateAndApply(root);
    expect(applyUrl().searchParams.has("repairOf")).toBe(false);
  } finally {
    history.replaceState(null, "", "/tools/yaml-apply");
  }
});

// --- Page-owned apply options -------------------------------------------------
// The page owns the force, tracked and repairOf inputs the hook reads at apply
// time. These pin down that each press reads what is on screen at that moment.

function labelledBox(root: HTMLElement, text: string): HTMLInputElement {
  const label = [...root.querySelectorAll("label")].find((l) =>
    l.textContent?.includes(text),
  );
  const box = label?.querySelector("input");
  if (!box) throw new Error(`no "${text}" checkbox`);
  return box;
}

const applyUrls = () =>
  sent
    .filter((s) => s.url.startsWith("/api/v1/yaml/apply"))
    .map((s) => new URL(s.url, "http://x"));

test("Force conflicts adds force=true to the apply only while it is ticked", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: applied() });
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));

  await click(labelledBox(root, "Force conflicts"));
  expect(labelledBox(root, "Force conflicts").checked).toBe(true);
  await click(button(root, "Apply"));
  await click(labelledBox(root, "Force conflicts"));
  await click(button(root, "Apply"));

  const [forced, plain] = applyUrls();
  expect(forced.searchParams.get("force")).toBe("true");
  expect(forced.searchParams.get("targetCluster")).toBe(LOCAL_CLUSTER_ID);
  expect(plain.searchParams.has("force")).toBe(false);
});

test("unticking Keep a record sends the next apply untracked", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: applied() });
  const root = await mount();
  expect(trackingBox(root).checked).toBe(true);

  await click(trackingBox(root));
  expect(trackingBox(root).checked).toBe(false);
  await validateAndApply(root);

  expect(applyUrl().searchParams.has("trackedOperationId")).toBe(false);
  expect(applyUrl().searchParams.has("repairOf")).toBe(false);
});

test("after Stop repairing the next tracked apply carries no repairOf", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  history.replaceState(null, "", `/tools/yaml-apply?repairOf=${OP_ID}`);
  try {
    stubTracked();
    const root = await mount();
    await click(button(root, "Stop repairing"));
    await validateAndApply(root);

    const url = applyUrl();
    expect(url.searchParams.get("trackedOperationId")).toMatch(
      /^[0-9a-f-]{36}$/,
    );
    expect(url.searchParams.has("repairOf")).toBe(false);
  } finally {
    history.replaceState(null, "", "/tools/yaml-apply");
  }
});

// --- Editor edits and file upload ---------------------------------------------

function editor(root: HTMLElement): HTMLTextAreaElement {
  const found = root.querySelector<HTMLTextAreaElement>("[data-testid=yaml]");
  if (!found) throw new Error("editor stub not rendered");
  return found;
}

test("an editor echo of the current text keeps the pin", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked();
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));
  expect(root.textContent).toContain("Applies to");

  await type(root, CM_YAML);

  expect(root.textContent).toContain("Applies to");
  expect(button(root, "Apply").disabled).toBe(false);
});

test("two edits before a render keep the text the editor ends on", async () => {
  // A -> B -> A inside one task: the second change returns to the text the
  // page last rendered. It must still count as an edit of the live text, or
  // the pending B would be rendered back over the editor's A.
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked();
  const root = await mount();
  await type(root, CM_YAML);
  await click(button(root, "Validate"));

  const box = editor(root);
  await act(async () => {
    box.value = "kind: Secret";
    box.dispatchEvent(new Event("input", { bubbles: true }));
    box.value = CM_YAML;
    box.dispatchEvent(new Event("input", { bubbles: true }));
  });

  expect(editor(root).value).toBe(CM_YAML);
  // The edit in between still invalidated the preview.
  expect(root.textContent).toContain("Validate to choose the cluster");
});

/** A picked file, as the upload handler reads it. */
interface PickedFile {
  size: number;
  text: () => Promise<string>;
}

/** Presses Upload file and picks `file` in the dialog it opens. */
async function upload(root: HTMLElement, file: PickedFile) {
  const realClick = HTMLInputElement.prototype.click;
  let picker: HTMLInputElement | undefined;
  HTMLInputElement.prototype.click = function (this: HTMLInputElement) {
    if (this.type === "file") {
      picker = this;
      return;
    }
    realClick.call(this);
  };
  try {
    await click(button(root, "Upload file"));
  } finally {
    HTMLInputElement.prototype.click = realClick;
  }
  const opened = picker;
  if (!opened) throw new Error("Upload file opened no file picker");
  Object.defineProperty(opened, "files", { value: [file] });
  await act(async () => {
    await opened.onchange?.call(opened, new Event("change"));
  });
  await flush();
}

test("a file over 2 MB is refused, and a later good file clears the refusal", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked();
  const root = await mount();

  await upload(root, {
    size: 3 * 1024 * 1024,
    text: () => Promise.reject(new Error("an oversize file is never read")),
  });
  expect(root.textContent).toContain(
    "File is too large (3.0 MB). Maximum size is 2 MB.",
  );
  expect(editor(root).value.startsWith("# Paste or type")).toBe(true);

  await upload(root, { size: 20, text: () => Promise.resolve(CM_YAML) });
  expect(root.textContent).not.toContain("File is too large");
  expect(editor(root).value).toBe(CM_YAML);
});

test("an uploaded file replaces the text and clears the last result and pin", async () => {
  switchCluster(LOCAL_CLUSTER_ID, "local");
  stubTracked({ apply: applied() });
  const root = await mount();
  await validateAndApply(root);
  expect(root.textContent).toContain("1 resource processed");
  expect(root.textContent).toContain("Applies to");

  const next = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\n";
  await upload(root, { size: next.length, text: () => Promise.resolve(next) });

  expect(editor(root).value).toBe(next);
  expect(root.textContent).not.toContain("resource processed");
  expect(root.textContent).toContain("Validate to choose the cluster");
  expect(button(root, "Apply").disabled).toBe(true);
});
