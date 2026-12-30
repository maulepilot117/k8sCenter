import { expect, test, type Page } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";

test.use({ storageState: { cookies: [], origins: [] } });

async function setup(page: Page) {
  await mockAIWorkspace(page);
  await page.route("**/api/v1/ai/**", async (route) => {
    const path = new URL(route.request().url()).pathname.slice("/api/v1/ai/".length);
    const data = (data: unknown) => route.fulfill({ json: { data } });
    if (path === "workflows" || path === "workflow-runs") return data([]);
    if (path === "operations")
      return data({
        clusterId: "local",
        generation: "local",
        admin: true,
        paused: false,
        monitoring: true,
        monitors: [],
        jobs: [],
        approvals: [],
        audit: [],
        providers: [],
        findings: [],
        submittedWrites: [],
        backlog: 0,
        dropped: 0,
      });
    return route.fallback();
  });
  const drawer = page.locator("#nav-drawer");
  return (name: string) => drawer.getByRole("link", { name, exact: true });
}

test("AI rail opens Workspace and keeps the active link on each destination", async ({ page }) => {
  const link = await setup(page);
  await page.goto("/settings/general");
  await expect(link("AI Settings")).toHaveCount(0);
  await link("AI").click();
  await expect(page.getByRole("heading", { name: "AI workspace" })).toBeVisible();
  await expect(link("Workspace")).toHaveAttribute("aria-current", "page");
  await expect(link("AI Settings")).toHaveAttribute("href", "/settings/ai");
  await expect(link("Monitors")).toHaveCount(0);
  await expect(link("Workflows")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Memory", exact: true })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Remote tools" })).toHaveCount(0);
  await page.getByRole("button", { name: "Optional features" }).click();
  await expect(page.getByRole("link", { name: "All workflows" })).toHaveAttribute("href", "/ai/workflows");
  await expect(page.getByRole("button", { name: "AI assistant", exact: true })).toBeVisible();

  for (const [name, heading] of [
    ["Investigations", "AI Investigations"],
    ["Operations", "AI Operations"],
    ["Approvals", "AI Approvals"],
    ["My Preferences", "AI Preferences"],
  ]) {
    await link(name).click();
    await expect(page.getByRole("heading", { name: heading, exact: true })).toBeVisible();
    await expect(link("AI")).toHaveAttribute("aria-current", "page");
    await expect(link(name)).toHaveAttribute("aria-current", "page");
    await expect(link("Workspace")).not.toHaveAttribute("aria-current", "page");
    await expect(page.locator('#nav-drawer a[aria-current="page"]')).toHaveCount(2);
  }
});

test("a cancelled Governance close keeps the connection draft and its deep link", async ({ page }) => {
  await setup(page);
  await page.route("**/api/v1/ai/admin/**", (route) => {
    const name = new URL(route.request().url()).pathname.split("/admin/")[1];
    const data: Record<string, unknown> = {
      models: { capabilities: [] },
      policies: { clusterId: "local", generation: "local", revision: 1, grants: [] },
    };
    return route.fulfill({ json: { data: data[name] ?? [] } });
  });
  await page.goto("/ai/operations#governance");
  const panel = page.getByRole("tabpanel");
  await panel.getByRole("button", { name: "Add connection" }).click();
  const provider = panel.getByRole("combobox", { name: "Provider", exact: true });
  await provider.selectOption("litellm");
  const toggle = page.getByRole("button", { name: "Governance", exact: true });
  page.once("dialog", (dialog) => dialog.dismiss());
  await toggle.click();
  await expect(provider).toHaveValue("litellm");
  await expect(page).toHaveURL(/#governance$/);
  page.once("dialog", (dialog) => dialog.accept());
  await toggle.click();
  await expect(panel).toHaveCount(0);
  await expect(page).toHaveURL(/\/ai\/operations$/);
});

test("mobile drawer opens on AI for bookmarked preferences", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const link = await setup(page);
  await page.goto("/settings/ai-preferences");
  await expect(page.getByRole("tablist", { name: "Personal AI" })).toBeVisible();
  await page.getByRole("button", { name: "Toggle navigation panel" }).click();
  await expect(link("AI")).toHaveAttribute("aria-current", "page");
  await expect(link("My Preferences")).toHaveAttribute("aria-current", "page");
  await link("Operations").click();
  await page.getByRole("link", { name: "Monitors", exact: true }).click();
  await expect(page.getByRole("heading", { name: "AI Monitors" })).toBeVisible();
  await page.goto("/ai/workflows");
  await expect(page.getByText("No workflows available for this account.")).toBeVisible();
  await expect(page.locator("#nav-drawer")).toBeHidden();
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});
