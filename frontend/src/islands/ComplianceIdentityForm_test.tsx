import { afterAll, afterEach, beforeEach, expect, mock, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { act, fireEvent, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom();

const toasts: Array<{ message: string; type: string }> = [];
// bun shares modules across test files, so the real module is kept and put
// back in afterAll; ToastProvider_test.tsx uses the real one.
const realToastStore = {
  ...(await import("@/src/lib/toast-store.ts")),
};
mock.module("@/src/lib/toast-store.ts", () => ({
  ...realToastStore,
  showToast: (message: string, type = "info") => {
    toasts.push({ message, type });
  },
}));

const { default: ComplianceIdentityForm } = await import(
  "./ComplianceIdentityForm.tsx"
);

afterAll(() => {
  mock.module("@/src/lib/toast-store.ts", () => realToastStore);
});

interface Call {
  method: string;
  body: Record<string, unknown> | null;
}

type Reply = { status: number; body?: unknown };

// putGate, when set, holds every PUT until it resolves, so a test can act
// while a save is in flight.
let putGate: Promise<void> | null = null;

let view: ReturnType<typeof render> | null = null;
let originalFetch: typeof globalThis.fetch | undefined;
let calls: Call[] = [];
let replies: Record<string, Reply> = {};
let badges: Array<[string, string]> = [];

const IDENTITY = {
  username: "system:serviceaccount:kubecenter:compliance",
  groups: ["auditors", "ops"],
  revision: 1,
  updatedAt: "2026-10-10T00:00:00Z",
};

beforeEach(() => {
  toasts.length = 0;
  calls = [];
  replies = {};
  badges = [];
  putGate = null;
  originalFetch = globalThis.fetch;
  globalThis.fetch = (async (_input: RequestInfo | URL, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    calls.push({
      method,
      body: init?.body ? JSON.parse(String(init.body)) : null,
    });
    if (method === "PUT" && putGate) await putGate;
    const reply = replies[method] ?? { status: 500, body: {} };
    if (reply.status === 204) return new Response(null, { status: 204 });
    return new Response(JSON.stringify(reply.body ?? {}), {
      status: reply.status,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof globalThis.fetch;
  setAccessToken("test-token");
});

afterEach(() => {
  view = null;
  if (originalFetch) globalThis.fetch = originalFetch;
  setAccessToken(null);
});

async function settle() {
  for (let i = 0; i < 5; i++) {
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  }
}

const dialog = (root: HTMLElement) =>
  root.querySelector('[role="dialog"]') as HTMLElement;

/** Presses the form's button, then the confirming button of its dialog. */
async function confirmed(root: HTMLElement) {
  await click(button(root, "Clear identity"));
  await click(button(dialog(root), "Clear"));
}

async function mount() {
  view = render(
    <ComplianceIdentityForm
      clusterId="c1"
      onIdentity={(id, state) => badges.push([id, state])}
    />,
  );
  await settle();
  return view.container;
}

/** The control a visible label names, through the label's `for`. */
function byLabel(root: HTMLElement, text: string): HTMLInputElement {
  const label = Array.from(root.querySelectorAll("label")).find(
    (l) => l.textContent?.trim() === text,
  );
  const id = label?.getAttribute("for");
  const el = id
    ? root.querySelector(`[id="${id}"]`)
    : label?.querySelector("input");
  if (!el) throw new Error(`no control labelled ${text}`);
  return el as HTMLInputElement;
}

function button(root: HTMLElement, label: string): HTMLButtonElement {
  const b = Array.from(root.querySelectorAll("button")).find(
    (el) => el.textContent?.trim() === label,
  );
  if (!b) throw new Error(`no button ${label}`);
  return b as HTMLButtonElement;
}

async function click(el: HTMLElement) {
  await act(async () => {
    el.click();
  });
  await settle();
}

async function type(el: HTMLInputElement, value: string) {
  await act(async () => {
    fireEvent.change(el, { target: { value } });
  });
  await settle();
}

const USER = "Compliance identity username";
const GROUPS = "Compliance identity groups";

function puts() {
  return calls.filter((c) => c.method === "PUT");
}

function errReply(status: number, reason: string, message = "x") {
  return { status, body: { error: { code: status, message, reason } } };
}

test("a cluster with a stored identity fills the form and badges configured", async () => {
  replies.GET = { status: 200, body: { data: IDENTITY } };
  const root = await mount();
  expect(byLabel(root, USER).value).toBe(IDENTITY.username);
  expect(byLabel(root, GROUPS).value).toBe(
    ["auditors", "ops"].join(String.fromCharCode(10)),
  );
  expect(badges.at(-1)).toEqual(["c1", "configured"]);
  expect(root.textContent).toContain("taken as this identity");
});

test("a 404 compliance_history_not_configured badges not configured without an error toast", async () => {
  replies.GET = errReply(404, "compliance_history_not_configured");
  const root = await mount();
  expect(badges.at(-1)).toEqual(["c1", "not-configured"]);
  expect(toasts.length).toBe(0);
  expect(root.textContent).not.toContain("Clear identity");
});

test("saving sends the trimmed username and groups (lines or commas, blanks dropped) and badges configured", async () => {
  replies.GET = errReply(404, "compliance_history_not_configured");
  replies.PUT = { status: 200, body: { data: IDENTITY } };
  const root = await mount();
  await type(byLabel(root, USER), "  alice  ");
  await type(
    byLabel(root, GROUPS),
    ["auditors, ops", "", "  dev  ", ","].join(String.fromCharCode(10)),
  );
  await click(button(root, "Save"));
  expect(puts()[0].body).toEqual({
    username: "alice",
    groups: ["auditors", "ops", "dev"],
  });
  expect(badges.at(-1)).toEqual(["c1", "configured"]);
  expect(toasts.at(-1)?.type).toBe("success");
  expect(root.textContent).toContain("Clear identity");
});

test("an impersonation_denied answer shows the grant message and keeps the input", async () => {
  replies.GET = errReply(404, "compliance_history_not_configured");
  replies.PUT = errReply(422, "impersonation_denied");
  const root = await mount();
  await type(byLabel(root, USER), "alice");
  await type(byLabel(root, GROUPS), "auditors");
  await click(button(root, "Save"));
  expect(toasts.at(-1)?.type).toBe("error");
  expect(toasts.at(-1)?.message).toContain("impersonate");
  expect(byLabel(root, USER).value).toBe("alice");
  expect(byLabel(root, GROUPS).value).toBe("auditors");
  expect(badges.at(-1)).toEqual(["c1", "not-configured"]);
});

test("a cluster_unknown answer offers a reload", async () => {
  replies.GET = errReply(404, "compliance_history_not_configured");
  replies.PUT = errReply(404, "cluster_unknown");
  const root = await mount();
  await type(byLabel(root, USER), "alice");
  await click(button(root, "Save"));
  expect(toasts.at(-1)?.message).toContain("Reload");
});

test("a blank username cannot be saved", async () => {
  replies.GET = errReply(404, "compliance_history_not_configured");
  const root = await mount();
  expect(button(root, "Save").disabled).toBe(true);
  await type(byLabel(root, USER), "   ");
  expect(button(root, "Save").disabled).toBe(true);
  await type(byLabel(root, USER), "alice");
  expect(button(root, "Save").disabled).toBe(false);
  expect(puts().length).toBe(0);
});

test("clear asks for confirmation, sends DELETE, and badges not configured", async () => {
  replies.GET = { status: 200, body: { data: IDENTITY } };
  replies.DELETE = { status: 204 };
  const root = await mount();
  await click(button(root, "Clear identity"));
  const asked = dialog(root).textContent;
  await click(button(dialog(root), "Clear"));
  expect(asked).toContain("Clear this compliance identity");
  expect(calls.some((c) => c.method === "DELETE")).toBe(true);
  expect(badges.at(-1)).toEqual(["c1", "not-configured"]);
  expect(byLabel(root, USER).value).toBe("");
  expect(root.textContent).not.toContain("Clear identity");
});

test("declining the clear confirmation sends nothing", async () => {
  replies.GET = { status: 200, body: { data: IDENTITY } };
  const root = await mount();
  await click(button(root, "Clear identity"));
  await click(button(dialog(root), "Cancel"));
  expect(calls.some((c) => c.method === "DELETE")).toBe(false);
  expect(badges.at(-1)).toEqual(["c1", "configured"]);
});

/** Unmounts the current form, as closing it on the cluster manager does. */
async function unmount() {
  view?.unmount();
  view = null;
  await settle();
}

test("a save still in flight when the form closes badges configured once it lands", async () => {
  replies.GET = { status: 200, body: { data: IDENTITY } };
  replies.PUT = { status: 200, body: { data: IDENTITY } };
  let release = () => {};
  putGate = new Promise<void>((r) => {
    release = r;
  });
  const root = await mount();
  await click(button(root, "Save"));
  await unmount();
  badges = [];
  release();
  await settle();
  expect(badges).toEqual([["c1", "configured"]]);
});

test("a late save answer does not undo a clear made after it (review #2)", async () => {
  replies.GET = { status: 200, body: { data: IDENTITY } };
  replies.PUT = { status: 200, body: { data: IDENTITY } };
  replies.DELETE = { status: 204 };
  let release = () => {};
  putGate = new Promise<void>((r) => {
    release = r;
  });
  // Form A saves; its answer is held. The operator closes it, reopens the
  // cluster's form and clears the identity.
  const first = await mount();
  await click(button(first, "Save"));
  await unmount();
  const second = await mount();
  await confirmed(second);
  expect(badges.at(-1)).toEqual(["c1", "not-configured"]);
  release();
  await settle();
  expect(badges.at(-1)).toEqual(["c1", "not-configured"]);
});

test("after a failed load, Save stays off so stored values are not replaced", async () => {
  replies.GET = { status: 500, body: {} };
  const root = await mount();
  await type(byLabel(root, USER), "someone");
  expect(button(root, "Save").disabled).toBe(true);
  expect(root.textContent).toContain("could not be loaded");
});
