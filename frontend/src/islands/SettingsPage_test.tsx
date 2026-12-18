import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import type { UserInfo } from "@/lib/k8s-types.ts";
import {
  body,
  json,
  render,
  setBrowser,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: SettingsPage } = await import("./SettingsPage.tsx");
const { useAuth } = await import("@/lib/auth.ts");
const { resetRubrikStatusForTest } = await import("@/src/lib/rubrik-status.ts");

const admin: UserInfo = {
  id: "u1",
  username: "alice",
  provider: "local",
  kubernetesUsername: "alice",
  kubernetesGroups: [],
  roles: ["admin"],
};

interface Call {
  method: string;
  url: string;
}
let calls: Call[] = [];

beforeEach(() => {
  calls = [];
  setAccessToken("t");
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    calls.push({ method: init?.method ?? "GET", url });
    if (url.includes("/v1/rubrik/")) {
      return new Response(
        JSON.stringify({ error: { code: 404, message: "404 page not found" } }),
        { status: 404, headers: { "Content-Type": "application/json" } },
      );
    }
    return json({});
  }) as unknown as typeof globalThis.fetch;
});
afterEach(() => {
  globalThis.fetch = bunFetch;
  useAuth().user.value = null;
  resetRubrikStatusForTest();
  if (globalThis.location.hash) globalThis.location.hash = "";
});
afterAll(() => {
  globalThis.fetch = bunFetch;
});

async function renderLoaded() {
  render(<SettingsPage />);
  await settle();
}

test("renders nothing on the server pass", () => {
  setBrowser(false);
  try {
    const { container } = render(<SettingsPage />);
    expect(container.innerHTML).toBe("");
  } finally {
    setBrowser(true);
  }
});

// The Monitoring and Alerting sections were removed: they saved values the
// backend never reads and overwrote stored secrets with the masked "****".
test("the page saves no general settings and points alerting at its own page", async () => {
  await renderLoaded();
  expect(body().queryByText("Save Monitoring")).toBeNull();
  expect(body().queryByText("Save Alerting")).toBeNull();
  expect(calls.some((c) => c.url.endsWith("/v1/settings"))).toBe(false);
  const link = body().getByRole("link", { name: "Alerting settings" });
  expect(link.getAttribute("href")).toBe("/alerting/settings");
});

test("Rubrik is a section of the general settings page", async () => {
  useAuth().user.value = admin;
  await renderLoaded();
  const section = body().getByTestId("rubrik-settings");
  expect(section.closest("#rubrik")).not.toBeNull();
  body().getByText("Preview");
  // The provider is off in this harness, so the section says why.
  body().getByText(/The Rubrik provider is not enabled/);
  expect(calls.some((c) => c.url.endsWith("/v1/rubrik/status"))).toBe(true);
});

test("#rubrik scrolls to the Rubrik section once it mounts", async () => {
  globalThis.location.hash = "#rubrik";
  const scrolled: string[] = [];
  const real = Element.prototype.scrollIntoView;
  Element.prototype.scrollIntoView = function (this: Element) {
    scrolled.push(this.id);
  };
  try {
    await renderLoaded();
    expect(scrolled).toEqual(["rubrik"]);
  } finally {
    Element.prototype.scrollIntoView = real;
  }
});

test("without #rubrik nothing scrolls", async () => {
  const scrolled: string[] = [];
  const real = Element.prototype.scrollIntoView;
  Element.prototype.scrollIntoView = function (this: Element) {
    scrolled.push(this.id);
  };
  try {
    await renderLoaded();
    expect(scrolled).toEqual([]);
  } finally {
    Element.prototype.scrollIntoView = real;
  }
});
