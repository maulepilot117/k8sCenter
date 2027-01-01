import { expect, test } from "bun:test";
import { getActiveDomain } from "@/lib/constants.ts";
import { act, body, render, setupDom } from "@/src/test-utils/render.tsx";

const originalFetch = globalThis.fetch;
setupDom({ browser: true });

const { useAuth } = await import("@/lib/auth.ts");
const { buildSearchIndex } = await import("../lib/command-index.ts");
const { default: SecondaryNav } = await import("./SecondaryNav.tsx");
const { default: IconRail } = await import("./IconRail.tsx");

const destinations = [
  ["Workspace", "/ai"],
  ["Investigations", "/ai/investigations"],
  ["Operations", "/ai/operations"],
  ["Approvals", "/ai/approvals"],
  ["My Preferences", "/settings/ai-preferences"],
  ["AI Settings", "/settings/ai"],
] as const;

test("AI owns the workspace, focused views and existing configuration links", () => {
  for (const [, path] of destinations) {
    expect(getActiveDomain(path)).toBe("ai");
    expect(getActiveDomain(`${path}/`)).toBe("ai");
  }
  for (const path of ["/ai/monitors", "/ai/workflows/"])
    expect(getActiveDomain(path)).toBe("ai");
  expect(getActiveDomain("/air")).not.toBe("ai");
  expect(getActiveDomain("/settings/ai-extra")).toBe("settings");
  expect(getActiveDomain("/settings/general")).toBe("settings");
});

test("search has one authorized result per destination with AI labels", () => {
  for (const admin of [true, false]) {
    for (const enabled of [true, false]) {
      const index = buildSearchIndex(admin, enabled);
      expect(
        index.some(
          (item) =>
            item.href === "/ai/monitors" || item.href === "/ai/workflows",
        ),
      ).toBe(false);
      for (const [, path] of destinations) {
        const matches = index.filter((item) => item.href === path);
        const visible = enabled && (admin || path !== "/settings/ai");
        expect(matches).toHaveLength(visible ? 1 : 0);
        if (visible) expect(matches[0].label).toMatch(/^AI /);
      }
    }
  }
});

test("rail and menu react to access changes and highlight only the current page", () => {
  const auth = useAuth();
  const original = auth.user.value;
  globalThis.fetch = (async () =>
    Response.json({ data: [] })) as unknown as typeof fetch;
  const user = {
    id: "u1",
    username: "alice",
    roles: ["admin"],
    provider: "local",
    kubernetesUsername: "alice",
    kubernetesGroups: [],
  };
  const menu = (path: string) => (
    <>
      <IconRail currentPath={path} />
      <SecondaryNav currentPath={path} />
    </>
  );
  const view = render(menu("/ai"));
  const link = (name: string) =>
    body().queryByRole("link", { name, exact: true });
  function expectHidden() {
    expect(link("AI")).toBeNull();
    for (const [label] of destinations) expect(link(label)).toBeNull();
  }
  try {
    act(() => {
      auth.user.value = user;
    });
    expectHidden();
    act(() => {
      auth.user.value = { ...user, aiEnabled: true };
    });
    expect(link("AI")?.getAttribute("href")).toBe("/ai");
    for (const [label, path] of destinations) {
      view.rerender(menu(path));
      expect(link("AI")?.getAttribute("aria-current")).toBe("page");
      expect(link(label)?.getAttribute("href")).toBe(path);
      expect(link(label)?.getAttribute("aria-current")).toBe("page");
      expect(document.querySelectorAll('a[aria-current="page"]')).toHaveLength(
        2,
      );
    }
    view.rerender(menu("/settings/general"));
    expect(link("Settings")?.getAttribute("aria-current")).toBe("page");
    for (const [label] of destinations) expect(link(label)).toBeNull();
    view.rerender(menu("/ai/monitors/"));
    act(() => {
      auth.user.value = { ...user, roles: ["user"], aiEnabled: true };
    });
    expect(link("AI Settings")).toBeNull();
    expect(link("Monitors")).toBeNull();
    expect(link("Operations")?.getAttribute("aria-current")).toBe("page");
    view.rerender(menu("/ai/workflows"));
    expect(link("Workflows")).toBeNull();
    expect(link("Workspace")?.getAttribute("aria-current")).toBe("page");
    expect(link("My Preferences")?.getAttribute("href")).toBe(
      "/settings/ai-preferences",
    );
    act(() => {
      auth.user.value = { ...user, aiEnabled: false };
    });
    expectHidden();
    act(() => {
      auth.user.value = null;
    });
    expectHidden();
  } finally {
    view.unmount();
    globalThis.fetch = originalFetch;
    auth.user.value = original;
  }
});
