import { randomUUID } from "node:crypto";
import { expect, test } from "../fixtures/ai.ts";
import { bearerHeaders, getAuthHeaders } from "../helpers.ts";

test.setTimeout(90_000);

// The launch gate runs this pass against the enabled backend with real accounts.
// It intentionally has neither a provider credential nor a worker.
if (process.env.E2E_AI_ENABLED === "1") {
  test("AI Enabled operations stop admission across a burst", async ({
    page,
    ai,
  }) => {
    const root = "/api/v1/ai";
    const headers = await getAuthHeaders(page);
    const viewer = bearerHeaders(ai.viewer.token);
    for (const path of ["policies", "agents", "tools", "budgets", "audit", "connections"]) {
      const direct = await page.request.get(root + "/admin/" + path, { headers: viewer });
      expect(direct.status(), path).toBe(403);
    }
    const post = (path: string, auth = headers) =>
      page.request.post(root + path, { headers: auth, data: {} });
    expect((await post("/admin/pause", viewer)).status()).toBe(403);
    const res = await post("/admin/pause");
    expect(res.status()).toBe(200);
    try {
      const snapshot = await page.request.get(root + "/operations", {
        headers,
      });
      expect((await snapshot.json()).data).toMatchObject({
        admin: true,
        paused: true,
      });
      const burst = await Promise.all(
        Array.from({ length: 4 }, () => post("/investigations")),
      );
      for (const response of burst) {
        expect(response.status()).toBe(503);
        expect(await response.text()).toContain("ai_paused");
      }
      expect((await post("/admin/resume", viewer)).status()).toBe(403);
      expect(
        (
          await page.request.get("/api/v1/resources/namespaces", { headers })
        ).ok(),
      ).toBeTruthy();
    } finally {
      expect((await post("/admin/resume")).status()).toBe(200);
    }
  });
}

test("AI Operations validates collection, activates an event monitor and protects findings", async ({
  page,
  ai,
}) => {
  const id = randomUUID(),
    job = randomUUID(),
    grant = randomUUID();
  const target = "apps/v1/deployments/dev/web/uid";
  const canary = "private-readiness-finding";
  let paused = false,
    activated = false,
    drafts = 0,
    denied = 0,
    startedWhilePaused = 0;
  const status = { id, state: "active", revision: 2 };
  const at = new Date().toISOString();
  for (const p of [page, ai.viewer.page]) {
    const admin = p === page;
    let ownerId = "";
    await p.route("**/api/v1/auth/me*", async (route) => {
      const response = await route.fetch();
      const json = await response.json();
      json.data.user.aiEnabled = true;
      ownerId = json.data.user.id;
      await route.fulfill({ response, json });
    });
    await p.route("**/api/v1/ai/**", async (route) => {
      const req = route.request();
      const path = new URL(req.url()).pathname.split("/api/v1/ai/")[1];
      const reply = (data: unknown) => route.fulfill({ json: { data } });
      if (path === "operations")
        return reply({
          clusterId: "local",
          generation: "local",
          admin,
          paused,
          monitoring: true,
          jobs: [],
          approvals: [],
          audit: [],
          pressure: null,
          usage: null,
          providers: [],
          monitors: activated && admin ? [status] : [],
          findings: [],
          submittedWrites: [],
          backlog: paused ? 0 : 8,
          dropped: 0,
        });
      if (path === "findings/" + job) {
        if (!admin) {
          denied++;
          return route.fulfill({
            status: 404,
            json: { error: { code: 404, message: "Finding unavailable" } },
          });
        }
        return reply({
          jobId: job,
          monitorId: id,
          revision: 2,
          status: "completed",
          target,
          generation: "local",
          source: "alert",
          observedAt: at,
          finding: canary,
          held: false,
          approved: true,
        });
      }
      if (admin && path === "monitors" && req.method() === "POST") {
        drafts++;
        const config = req.postDataJSON();
        expect(config).toMatchObject({
          source: "alert",
          target,
          grantId: grant,
          unattended: false,
        });
        return reply({
          id,
          ownerId,
          clusterId: "local",
          state: "draft",
          revision: 1,
          config,
          preview: {
            targets: [target],
            agentId: "sre",
            agentRev: 1,
            routeId: "approved-route",
            routeRev: 1,
            policyRev: 1,
            model: "demo",
            profile: "balanced",
            expiresAt: "2099-01-01T00:00:00Z",
            requiresApproval: true,
            prompt: "Read deployment metadata.",
            calls: 1,
          },
        });
      }
      if (admin && path === "monitors/" + id) {
        if (req.method() === "PATCH") {
          expect(req.postDataJSON()).toEqual({
            action: "activate",
            revision: 1,
          });
          activated = true;
        }
        return reply({ ...status, clusterId: "local", ownerId });
      }
      if (admin && path === "admin/pause") {
        paused = true;
        return reply({ paused, canceled: 8, submittedWrites: [] });
      }
      if (paused && req.method() === "POST") startedWhilePaused++;
      return route.fallback();
    });
  }
  await page.goto("/ai/operations");
  const click = (name: string) =>
    page.getByRole("button", { name, exact: true }).click();
  await expect(page.getByRole("button", { name: "New monitor" })).toBeVisible();
  const headingColor = await page
    .getByRole("heading", { name: "AI Operations", exact: true })
    .evaluate((el) => getComputedStyle(el).color);
  await expect(
    page.getByRole("heading", { name: "Monitors", exact: true }),
  ).toHaveCSS("color", headingColor);
  await page.setViewportSize({ width: 390, height: 844 });
  await click("New monitor");
  const form = page.getByRole("form", { name: "New monitor" });
  await form
    .getByRole("combobox", { name: "Trigger" })
    .selectOption("continuous");
  await form
    .getByLabel("Target", { exact: true })
    .fill("core/v1/pods/dev/web/uid");
  await form.getByLabel("Background identity").fill("oncall");
  await form.getByLabel("Grant ID").fill(grant);
  await form.getByLabel("I authorize these fields and destinations").check();
  await click("Preview monitor");
  await expect(form.getByRole("alert")).toContainText(/limit|interval/i);
  expect(
    await page.evaluate(
      () => document.documentElement.scrollWidth <= window.innerWidth,
    ),
  ).toBeTruthy();
  await page.setViewportSize({ width: 1280, height: 900 });
  expect(drafts).toBe(0);
  await form.getByRole("combobox", { name: "Trigger" }).selectOption("alert");
  await form.getByLabel("Target", { exact: true }).fill(target);
  await click("Preview monitor");
  await expect(page.getByText(/Read deployment metadata/)).toBeVisible();
  await click("Activate monitor");
  await expect.poll(() => activated).toBe(true);
  await click("Global pause");
  await click("Confirm pause");
  await expect(page.getByRole("button", { name: "Resume AI" })).toBeVisible();
  expect(paused).toBe(true);
  const headers = await getAuthHeaders(page);
  expect(
    (await page.request.get("/api/v1/resources/namespaces", { headers })).ok(),
  ).toBeTruthy();
  await page.goto("/ai/operations?finding=" + job);
  await expect(page.getByText(canary)).toBeVisible();
  await ai.viewer.page.goto("/ai/operations?finding=" + job);
  await expect.poll(() => denied).toBeGreaterThan(0);
  await expect(ai.viewer.page.getByRole("alert").first()).toBeVisible();
  const privateEvidenceVisible = await ai.viewer.page
    .getByText(canary)
    .isVisible();
  expect([startedWhilePaused, privateEvidenceVisible]).toEqual([0, false]);
});
