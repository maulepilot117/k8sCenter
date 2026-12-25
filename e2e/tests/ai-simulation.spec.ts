import { randomUUID } from "node:crypto";
import { expect, test } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("AI Operations replays a scale-up and clears eligibility on missing evidence", async ({
  page,
}) => {
  test.setTimeout(90000);
  await mockAIWorkspace(page);
  const id = randomUUID();
  const monitor = { id, state: "active", revision: 2 };
  const target = "apps/v1/deployments/dev/web/uid1";
  const writes: string[] = [];
  const simulate = `admin/monitors/${id}/simulate`;
  await page.route("**/api/v1/ai/**", async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname.split("/api/v1/ai/")[1];
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    if (req.method() !== "GET") writes.push(path);
    if (path === "operations")
      return reply({
        clusterId: "local",
        generation: "local",
        admin: true,
        paused: false,
        monitoring: true,
        simulation: true,
        monitors: [monitor],
        jobs: [],
        approvals: [],
        audit: [],
        providers: [],
        findings: [],
        submittedWrites: [],
        backlog: 0,
        dropped: 0,
      });
    if (path === `monitors/${id}`)
      return reply({
        ...monitor,
        clusterId: "local",
        ownerId: "alice",
        runs: [],
        config: {
          target,
          identityId: "oncall",
          source: "alert",
          severity: "critical",
          fields: ["metadata", "output"],
          cooldownSeconds: 60,
          queueSeconds: 300,
          maintenance: [],
          audience: "owner",
          destinations: ["inbox"],
          budget: {
            bytes: 8192,
            inputTokens: 1024,
            outputTokens: 256,
            costMicros: 1000,
            currency: "USD",
          },
        },
        preview: {
          targets: [target],
          agentId: "sre",
          agentRev: 1,
          routeId: "team",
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
    if (path !== simulate) return route.fallback();
    expect(req.method()).toBe("POST");
    expect(req.headers()["x-cluster-id"]).toBe("local");
    const body = req.postDataJSON();
    expect(Object.keys(body).sort()).toEqual([
      "asOf",
      "generation",
      "limits",
      "observation",
      "revision",
    ]);
    expect(body).toMatchObject({
      generation: "local",
      revision: 2,
      limits: { effect: "scale-up", delta: 1 },
      observation: { uid: "uid1", replicas: 3 },
    });
    const { limits, observation, asOf } = body;
    const present = "cpuPercent" in observation;
    return reply({
      id: randomUUID(),
      trial: {
        asOf,
        observation,
        rule: {
          ...limits,
          namespace: "dev",
          name: "web",
          uid: "uid1",
          identityId: "oncall",
        },
        verdict: {
          outcome: present ? "eligible" : "blocked",
          targetReplicas: present ? 4 : 0,
          checks: [
            { name: "Deployment UID matches", passed: true },
            { name: "CPU reading valid", passed: present },
          ],
        },
      },
    });
  });
  await page.goto("/ai/operations");
  await page.getByRole("button", { name: "Inspect monitor" }).click();
  await page.getByText("Scale-up simulation", { exact: true }).click();
  const form = page.getByRole("form", { name: "Scale-up simulation" });
  const record = form.getByRole("button", { name: "Record simulation" });
  await record.click();
  await expect(form.getByText("Eligible in replay · 4 replicas")).toBeVisible();
  await expect(form.getByText(/No changes made or authorized/)).toBeVisible();
  await form.getByLabel("CPU (% of capacity)").fill("");
  await expect(form.getByText(/Eligible in replay/)).toHaveCount(0);
  await record.click();
  await expect(form.getByText("Blocked in replay")).toBeVisible();
  await expect(
    form.getByRole("listitem").filter({ hasText: "CPU reading valid" }),
  ).toContainText("Fail");
  expect(writes).toEqual([simulate, simulate]);
});
