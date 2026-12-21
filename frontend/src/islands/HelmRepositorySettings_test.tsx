import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

setupDom({ browser: true });

const { default: HelmRepositorySettings } = await import(
  "./HelmRepositorySettings.tsx"
);
const { useAuth } = await import("@/lib/auth.ts");

const bunFetch = globalThis.fetch;
afterAll(() => {
  globalThis.fetch = bunFetch;
});

interface Call {
  method: string;
  path: string;
  body?: Record<string, unknown>;
}
let calls: Call[] = [];

// A rogue `password` in the fixture proves the list never renders one.
const REPOS = [
  {
    id: 7,
    name: "acme",
    kind: "http",
    url: "https://charts.acme.test",
    username: "deploy-bot",
    hasPassword: true,
    password: "hunter2-never-shown",
    createdBy: "alice",
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
  },
];

beforeEach(() => {
  calls = [];
  setAccessToken("t");
  useAuth().user.value = {
    id: "u1",
    username: "alice",
    provider: "local",
    kubernetesUsername: "alice",
    kubernetesGroups: [],
    roles: ["admin"],
  };
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    const path = String(input);
    calls.push({
      method,
      path,
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    });
    return method === "GET" ? json(REPOS) : json(REPOS[0]);
  }) as unknown as typeof fetch;
});

afterEach(() => {
  useAuth().user.value = null;
});

async function openEdit() {
  render(<HelmRepositorySettings />);
  const edit = await waitFor(() =>
    body().getByRole("button", { name: /Edit/ }),
  );
  fireEvent.click(edit);
  await waitFor(() => body().getByLabelText("URL"));
}

async function save() {
  const btn = await waitFor(() => {
    const b = body().getByRole("button", { name: "Save" }) as HTMLButtonElement;
    expect(b.disabled).toBe(false);
    return b;
  });
  await act(async () => {
    fireEvent.click(btn);
  });
  await waitFor(() => expect(calls.some((c) => c.method === "PUT")).toBe(true));
  return calls.find((c) => c.method === "PUT") as Call;
}

test("edit without touching the password omits it", async () => {
  await openEdit();
  const put = await save();
  expect(put.path).toContain("/v1/settings/helm-repositories/7");
  expect(put.body).toBeDefined();
  expect("password" in (put.body as object)).toBe(false);
  expect(put.body?.username).toBe("deploy-bot");
});

test("clear password sends an empty string", async () => {
  await openEdit();
  fireEvent.click(body().getByLabelText("Clear password"));
  const put = await save();
  expect(put.body?.password).toBe("");
});

test("the list never shows a password value", async () => {
  render(<HelmRepositorySettings />);
  await waitFor(() => body().getByText("acme"));
  const text = document.body.textContent ?? "";
  expect(text).toContain("set");
  expect(text).not.toContain("hunter2-never-shown");
  expect(text).not.toContain("deploy-bot");
});
