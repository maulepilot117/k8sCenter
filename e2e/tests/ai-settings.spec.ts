import { randomUUID } from "node:crypto";
import type { Page } from "@playwright/test";
import { expect, gateway, keys, test } from "../fixtures/ai.ts";
import { bearerHeaders, getAuthHeaders } from "../helpers.ts";

async function expectCleanAIStorage(page: Page) {
  const storage = await page.context().storageState({ indexedDB: true });
  const session = await page.evaluate(() => JSON.stringify(sessionStorage));
  const content = await page.content();
  for (const key of Object.values(keys)) {
    // Never print the auth cookies or access token on failure.
    expect(JSON.stringify(storage).includes(key) || session.includes(key) || content.includes(key)).toBe(
      false,
    );
  }
}

test.setTimeout(90_000);

test("AI Settings isolates personal keys and restricts administration", async ({ page, ai }) => {
  await expect(page.getByRole("heading", { name: "AI Settings", exact: true })).toBeVisible();
  const add = page.getByRole("button", { name: "Add connection" });
  const save = page.getByRole("button", { name: "Save connection" });
  const key = page.getByLabel("API key", { exact: true });
  await add.click();
  await page.getByRole("combobox", { name: "Provider", exact: true }).selectOption("litellm");
  await page.getByLabel("Endpoint", { exact: true }).fill(gateway);
  await key.fill(keys.shared);
  await page.getByLabel("Allow personal keys").check();
  await save.click();
  await expect(page.getByText(gateway, { exact: true })).toBeVisible();
  await expectCleanAIStorage(page);

  await page.goto("/settings/ai-preferences");
  await expect(page.getByRole("heading", { name: "AI Preferences" })).toBeVisible();
  await page.getByRole("button", { name: "Add personal key" }).click();
  await page.getByRole("combobox", { name: "Gateway", exact: true }).selectOption(ai.templateId);
  await key.fill(keys.original);
  await save.click();
  const rotate = page.getByRole("button", { name: "Rotate key" });
  await rotate.click();
  await expect(key).toHaveValue("");
  await key.fill(keys.rotated);
  await save.click();
  await expect(save).toBeHidden();
  await expect(rotate).toBeVisible();
  await expectCleanAIStorage(page);

  await page.goto("/settings/ai");
  await expect(page.getByRole("tab", { name: "Agents" })).toHaveCount(0);
  await page.getByRole("link", { name: "Governance", exact: true }).click();
  await expect(page.getByRole("tab", { name: "Cluster grants" })).toBeVisible();
  await page.getByRole("button", { name: "Show optional features" }).click();
  await page.getByRole("tab", { name: "Agents" }).click();
  const published = page.getByRole("row").filter({ hasText: /published/i });
  await published.getByRole("button", { name: "Clone" }).click();
  const draft = page.getByRole("row").filter({ hasText: /draft/i });
  await expect(draft).toContainText("SRE");
  await draft.getByRole("button", { name: "Edit" }).click();
  await expect(page.getByRole("heading", { name: "Effective tools" })).toBeVisible();
  await expect(page.getByRole("checkbox", { name: /deployment-status v1/ })).toBeChecked();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();

  const viewer = ai.viewer.page;
  await viewer.goto("/settings/ai-preferences");
  await viewer.getByRole("tab", { name: "Preferences" }).click();
  const option = viewer
    .getByRole("combobox", { name: "Allowed model", exact: true })
    .getByRole("option", { name: /incident-review/ });
  await expect(option).toHaveCount(1);

  // A new clone is an unpublished draft. Disable the active source revision.
  await published.getByRole("button", { name: "Disable", exact: true }).click();
  await page.getByRole("button", { name: "Confirm disable" }).click();
  await expect(page.getByRole("row").filter({ hasText: /disabled/i })).toContainText("SRE");
  await expect(published).toHaveCount(0);
  expect(ai.counts).toEqual({ writes: 5, denied: 0, audit: 10, provider: 0, leaks: 0 });

  await viewer.goto("/settings/ai");
  await expect(viewer.getByText("Only administrators can manage AI settings.")).toBeVisible();
  await expect(viewer.getByRole("button", { name: /Add connection|Clone|Disable/ })).toHaveCount(0);
  const adminReads: string[] = [];
  viewer.on("request", (req) => {
    if (req.method() === "GET" && req.url().includes("/api/v1/ai/admin/")) adminReads.push(req.url());
  });
  await viewer.goto("/ai/operations#governance");
  await expect(viewer.getByText("Your usage across clusters")).toBeVisible();
  await expect(viewer.getByRole("button", { name: "Governance" })).toHaveCount(0);
  expect(adminReads).toEqual([]);

  const path = "/api/v1/ai/admin/connections";
  const data = { operationId: randomUUID(), kind: "litellm", endpoint: gateway, allowPersonal: true };
  const status = await viewer.evaluate(
    async ({ path, data }) => {
      const response = await fetch(path, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-Requested-With": "XMLHttpRequest" },
        body: JSON.stringify(data),
      });
      return response.status;
    },
    { path, data },
  );
  expect(status).toBe(403);

  // APIRequestContext bypasses browser routes. With AI off the server does
  // not mount AI at all. With AI on RequireAdmin must precede availability.
  const adminRead = await page.request.get(path, { headers: await getAuthHeaders(page) });
  expect([200, 404, 503]).toContain(adminRead.status());
  const denied = await viewer.request.post(path, { headers: bearerHeaders(ai.viewer.token), data });
  expect(denied.status()).toBe(adminRead.status() === 404 ? 404 : 403);

  const document = await viewer.goto("/settings/ai-preferences");
  await expect(viewer.getByRole("button", { name: "Add personal key" })).toBeVisible();
  await expect(viewer.getByRole("button", { name: "Rotate key" })).toHaveCount(0);
  await expect(viewer.getByText("other-user-key-canary")).toHaveCount(0);
  await viewer.getByRole("tab", { name: "Preferences" }).click();
  await expect(viewer.getByText("No models are available for this cluster.")).toBeVisible();
  await expect(option).toHaveCount(0);
  if (!document?.ok()) throw new Error("Failed to load AI preferences");
  const html = await document.text();
  for (const secret of [...Object.values(keys), ai.personalId]) expect(html.includes(secret)).toBe(false);
  await expectCleanAIStorage(viewer);
  expect(ai.counts).toEqual({ writes: 6, denied: 1, audit: 10, provider: 0, leaks: 0 });
});
