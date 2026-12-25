import { expect, test } from "../fixtures/ai.ts";
import { getAuthHeaders } from "../helpers.ts";

test.setTimeout(90_000);

// The shared AI fixture creates two real users and watches both contexts for
// page errors. Only the AI-on endpoints are synthetic. APIRequestContext
// bypasses page routing for the off switch and ordinary Kubernetes reads.
test("AI Launch keeps ordinary reads available through worker, provider and audit outages", async ({
  page,
  ai,
}) => {
  const headers = await getAuthHeaders(page);
  const off = await page.request.get("/api/v1/ai/admin/operations", {
    headers,
  });
  expect(off.status()).toBe(404);
  const me = await page.request.get("/api/v1/auth/me?namespace=default", {
    headers,
  });
  expect(me.ok()).toBeTruthy();
  expect((await me.json()).data.user.aiEnabled).toBeFalsy();
  await expect(
    page.getByRole("link", { name: "AI workspace", exact: true }),
  ).toHaveCount(0);
  let disableRequests = 0,
    duplicateWrites = 0,
    ordinaryReadsFailed = 0,
    reads = 0;
  const ordinary = async () => {
    for (const suffix of ["", "/default"]) {
      const res = await page.request.get(
        "/api/v1/resources/namespaces" + suffix,
        { headers },
      );
      reads++;
      if (!res.ok() || !(await res.json()).data) ordinaryReadsFailed++;
    }
  };
  await ordinary();
  let mode = "healthy",
    observations = 0;
  page.on("request", (req) => {
    if (
      req.method() === "POST" &&
      new URL(req.url()).pathname === "/api/v1/ai/admin/agents/sre/disable" &&
      ++disableRequests === 1
    )
      return;
    if (
      req.method() !== "GET" &&
      /\/api\/v1\/(ai\/|resources\/|yaml\/)/.test(req.url())
    )
      duplicateWrites++;
  });
  await page.route("**/api/v1/ai/admin/operations", (route) => {
    observations++;
    if (mode === "audit")
      return route.fulfill({
        status: 503,
        json: { error: { code: 503, message: "CANARY-audit-unavailable" } },
      });
    return route.fulfill({
      json: {
        data: {
          pressure: {
            stale: mode === "stale",
            unavailable: false,
            paused: mode === "stale",
            recovering: false,
            cpuBusy: 22,
            memoryAvailable: 60,
            ioWait: 1,
            dbP95Ms: 17,
            processRSSBytes: 10485760,
            observedAt: new Date().toISOString(),
          },
          workerRecent: mode !== "worker",
          workerEnabled: true,
          queued: mode === "burst" ? 1 : 0,
          running: 0,
          waiting: 0,
          retainedBytes: 1,
          limitBytes: 268435456,
          providerFailures: mode === "provider" ? 1 : 0,
          poolInUse: 1,
          poolMax: 3,
        },
      },
    });
  });
  const panel = page.getByRole("tabpanel");
  await page.getByRole("tab", { name: "Operations" }).click({ timeout: 6000 });
  await expect(panel).toContainText("Pressure normal · recent worker poll");
  for (const [scenario, expected] of [
    ["worker", "No recent worker poll"],
    ["provider", "1 recent provider failure"],
    ["burst", "1 queued"],
    ["stale", "Pressure data stale"],
    ["audit", "Operations unavailable"],
    ["healthy", "Pressure normal · recent worker poll"],
  ]) {
    mode = scenario;
    await page.getByRole("button", { name: "Refresh operations" }).click();
    await expect(panel).toContainText(expected);
    await expect(panel).not.toContainText("CANARY");
    if (scenario === "provider") {
      // An operator can still disable the agent during a simulated outage.
      await page.getByRole("tab", { name: "Agents" }).click();
      await page.getByRole("button", { name: "Disable", exact: true }).click();
      await page.getByRole("button", { name: "Confirm disable" }).click();
      await expect(
        page.getByRole("row").filter({ hasText: /disabled/i }),
      ).toContainText("SRE");
      await page.getByRole("tab", { name: "Operations" }).click();
      await expect(panel).toContainText(expected);
    }
    await ordinary();
  }
  expect(observations).toBe(8);
  expect(disableRequests).toBe(1);
  expect(reads).toBe(14);
  expect([duplicateWrites, ordinaryReadsFailed]).toEqual([0, 0]);
  await ai.viewer.page.goto("/settings/ai");
  await expect(
    ai.viewer.page.getByText("Only administrators can manage AI settings."),
  ).toBeVisible();
  await expect(
    ai.viewer.page.getByRole("tab", { name: "Operations" }),
  ).toHaveCount(0);
});
