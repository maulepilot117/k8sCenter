import { expect, test } from "bun:test";
import { act, body, render, setupDom } from "@/src/test-utils/render.tsx";

const originalFetch = globalThis.fetch;
setupDom({ browser: true });

const { useAuth } = await import("@/lib/auth.ts");
const { buildSearchIndex } = await import("./CommandPalette.tsx");
const { default: SecondaryNav } = await import("./SecondaryNav.tsx");

test("AI settings links follow role changes in navigation and search", () => {
  const auth = useAuth();
  const original = auth.user.value;
  globalThis.fetch = (async () =>
    Response.json({ data: [] })) as unknown as typeof fetch;
  const view = render(<SecondaryNav currentPath="/settings/ai" />);
  try {
    const hrefs = (admin: boolean, enabled = true) =>
      buildSearchIndex(admin, enabled).map((item) => item.href);
    expect(hrefs(true, false)).not.toContain("/settings/ai");
    expect(hrefs(true, false)).not.toContain("/settings/ai-preferences");
    expect(hrefs(true, false)).not.toContain("/ai");
    expect(hrefs(false)).toContain("/ai");
    expect(hrefs(false)).toContain("/settings/ai-preferences");
    expect(hrefs(false)).not.toContain("/settings/ai");
    expect(hrefs(true)).toContain("/settings/ai");
    const user = {
      id: "u1",
      username: "alice",
      roles: ["admin"],
      provider: "local",
      kubernetesUsername: "alice",
      kubernetesGroups: [],
    };
    act(() => {
      auth.user.value = user;
    });
    expect(body().queryByRole("link", { name: "AI Settings" })).toBeNull();
    expect(body().queryByRole("link", { name: "AI Preferences" })).toBeNull();
    expect(body().queryByRole("link", { name: "AI workspace" })).toBeNull();
    act(() => {
      auth.user.value = { ...user, aiEnabled: true };
    });
    expect(
      body().getByRole("link", { name: "AI Settings" }).getAttribute("href"),
    ).toBe("/settings/ai");
    act(() => {
      auth.user.value = { ...user, roles: ["user"], aiEnabled: true };
    });
    expect(body().queryByRole("link", { name: "AI Settings" })).toBeNull();
    expect(
      body().getByRole("link", { name: "AI workspace" }).getAttribute("href"),
    ).toBe("/ai");
    expect(
      body().getByRole("link", { name: "AI Preferences" }).getAttribute("href"),
    ).toBe("/settings/ai-preferences");
    act(() => {
      auth.user.value = null;
    });
    expect(body().queryByRole("link", { name: "AI workspace" })).toBeNull();
    expect(body().queryByRole("link", { name: "AI Preferences" })).toBeNull();
  } finally {
    view.unmount();
    globalThis.fetch = originalFetch;
    auth.user.value = original;
  }
});
