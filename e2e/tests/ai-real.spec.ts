import { expect, test } from "@playwright/test";
import { getAuthHeaders } from "../helpers.ts";

// Registered only by the isolated launcher. No API routes or worker responses
// are intercepted here. The launcher also checks the inference count on exit.
const endpoint = process.env.E2E_AI_RECORDING;
if (endpoint && process.env.E2E_AI_ENABLED === "1" && process.env.CI === "true") {
  test.use({ trace: "off", video: "off", screenshot: "off" });
  test("connect once and investigate through the real worker", async ({
    page,
  }) => {
    test.setTimeout(120_000);
    const optionalReads: string[] = [];
    page.on("request", (req) => {
      const path = new URL(req.url()).pathname;
      if (/^\/api\/v1\/ai\/(?:admin\/(?:agents|policies|tools|workflows|budgets|audit)|monitors|memory|tools|workflows)(?:\/|$)/.test(path))
        optionalReads.push(path);
    });
    await page.goto("/settings/ai");
    const headers = await getAuthHeaders(page);
    await expect
      .poll(
        async () => {
          const response = await page.request.get("/api/v1/ai/admin/operations", {
            headers,
          });
          return response.ok() && (await response.json()).data?.workerRecent;
        },
        { timeout: 35_000 },
      )
      .toBe(true);

    await page.getByRole("button", { name: "Add connection" }).click();
    await expect(page.getByRole("tab", { name: "Cluster grants" })).toHaveCount(0);
    await page.getByRole("combobox", { name: "Provider", exact: true }).selectOption("lm-studio");
    await page.getByLabel("Endpoint", { exact: true }).fill(endpoint);
    await page.getByLabel("Trust reference (optional)").fill("internal");
    await page.getByLabel("API key", { exact: true }).fill("no-auth");
    await page.getByRole("button", { name: "Save connection" }).click();

    await page.getByLabel("Model ID", { exact: true }).fill("fixture-model");
    await page.getByRole("button", { name: "Use model", exact: true }).click();
    await page.getByRole("link", { name: "Open AI workspace" }).click();
    const conversation = page.getByRole("region", { name: "Conversation" });
    await expect(conversation).toContainText("fixture-model");
    await expect(conversation).toContainText(endpoint);
    const input = conversation.getByRole("textbox", { name: "Message" });
    await input.fill("What is a Pod?");
    await input.press("Enter");

    const screened = "Healthy. [Sensitive value removed]";
    await expect(conversation).toContainText(screened, { timeout: 45_000 });
    await expect(conversation).not.toContainText("synthetic-canary");
    await expect(page).toHaveURL(/\/ai\/?#[a-f0-9-]{36}$/);
    const id = new URL(page.url()).hash.slice(1);
    const reloaded = page.waitForResponse(
      (res) => new URL(res.url()).pathname === "/api/v1/ai/investigations/" + id,
    );
    await page.reload();
    const detail = await reloaded;
    await expect(conversation).toContainText(screened);
    await expect(conversation).not.toContainText("synthetic-canary");
    expect(detail.ok()).toBeTruthy();
    const body = await detail.text();
    expect(body).toContain("[Sensitive value removed]");
    expect(body).not.toContain("synthetic-canary");
    expect(optionalReads).toEqual([]);
  });
}
