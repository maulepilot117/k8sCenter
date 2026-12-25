import { randomUUID } from "node:crypto";
import { expect, test } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";

test("remediation stays locked without review and Stop is available during global pause", async ({
  page,
}) => {
  test.setTimeout(90000);
  await mockAIWorkspace(page);
  const operationId = randomUUID();
  let canary = {
    requested: true,
    state: "locked",
    reason: "awaiting_review",
    operationId: "",
  };
  const writes: unknown[] = [];
  await page.route("**/api/v1/ai/**", async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname.split("/api/v1/ai/")[1];
    const reply = (data: unknown) => route.fulfill({ json: { data } });
    if (req.method() !== "GET")
      writes.push([req.method(), path, req.postDataJSON()]);
    if (path === "operations")
      return reply({
        clusterId: "local",
        generation: "local",
        admin: true,
        paused: true,
        monitoring: true,
        canary,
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
    if (path !== "admin/remediation/stop") return route.fallback();
    canary = {
      requested: true,
      state: "stopped",
      reason: "operator_stop",
      operationId,
    };
    return reply(canary);
  });

  await page.goto("/ai/operations");
  const stop = page.getByRole("button", { name: "Stop canary" });
  await expect(
    page.getByText("Awaiting independent safety review."),
  ).toBeVisible();
  await expect(stop).toHaveCount(0);
  canary = { requested: true, state: "running", reason: "", operationId };
  await page.reload();
  await expect(
    page.getByText(/AI is paused across all clusters/),
  ).toBeVisible();
  await stop.click();
  await expect(page.getByText("Stopped by an operator.")).toBeVisible();
  await expect(page.getByText(`Operation ID ${operationId}`)).toBeVisible();
  await expect(stop).toHaveCount(0);
  await page.reload();
  await expect(
    page.getByText(/A new canary requires fresh independent review/),
  ).toBeVisible();
  await expect(page.getByRole("button", { name: /canary/i })).toHaveCount(0);
  expect(writes).toEqual([["POST", "admin/remediation/stop", {}]]);
});
