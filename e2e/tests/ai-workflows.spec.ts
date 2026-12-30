import { randomUUID } from "node:crypto";
import { test, expect } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";
import { mockAIOverview } from "../fixtures/ai-governance.ts";

test.use({ storageState: { cookies: [], origins: [] } });
test("Workflows preview mapped values and require fresh consent after a pause", async ({
  page,
}) => {
  test.setTimeout(90000);
  await mockAIWorkspace(page);
  const toolId = randomUUID(),
    digest = "a".repeat(64),
    endpoint = "https://metrics.example.test/mcp";
  const actors = ["alice"];
  const schema = (field: string) => ({
    type: "object",
    properties: { [field]: { type: "integer" } },
    required: [field],
    additionalProperties: false,
  });
  const tool = {
    id: toolId,
    digest,
    name: "status",
    serverName: "metrics",
    serverVersion: "1",
    protocol: "2026-07-28",
    state: "active",
    endpoint,
    toolActors: actors,
    serverActors: actors,
    definition: {
      name: "status",
      annotations: { readOnlyHint: true },
      inputSchema: schema("minutes"),
      outputSchema: schema("count"),
    },
  };
  const first = {
    id: "step-1",
    toolId,
    digest,
    timeout: 10,
    inputs: { minutes: { value: 15 } },
  };
  const second = {
    ...first,
    id: "step-2",
    inputs: { minutes: { from: first.id, field: "count" } },
  };
  const definition = {
    id: "check-metrics",
    actors,
    version: 1,
    budget: 30,
    steps: [first, second],
  };
  const revision = {
    ...definition,
    state: "active",
    reviewer: "alice",
    createdAt: new Date().toISOString(),
  };
  const run = {
    id: randomUUID(),
    workflowId: definition.id,
    version: 1,
    budget: 30,
    spent: 0,
    next: 0,
    epoch: 1,
    state: "ready",
    createdAt: new Date().toISOString(),
    expiresAt: new Date(Date.now() + 1800000).toISOString(),
  };
  const results: {
    step: string;
    toolId: string;
    digest: string;
    output: { count: number };
  }[] = [];
  let published = false,
    started = false,
    calls = 0,
    previews = 0,
    nonce = "";
  const path = "workflow-runs/" + run.id;
  await page.route("**/api/v1/ai/**", async (route) => {
    const req = route.request(),
      p = new URL(req.url()).pathname.split("/ai/")[1]!;
    const send = (data: unknown) => route.fulfill({ json: { data } });
    if (!p.startsWith("admin/") && !p.startsWith("workflow"))
      return route.fallback();
    expect(req.headers()["x-cluster-id"]).toBe("local");
    if (req.method() === "GET") {
      switch (p) {
        case "admin/models":
          return send({ gatewayOnly: false, capabilities: [] });
        case "admin/retention":
          return send({ days: 90, revision: 1 });
        case "admin/policies":
          return send({
            clusterId: "local",
            generation: "local",
            bindingId: "binding",
            revision: 1,
            grants: [],
          });
        case "admin/tools/mcp":
          return send([tool]);
        case "admin/workflows":
          return send(published ? [revision] : []);
        case "workflows":
          return send([{ ...revision, actors: null, reviewer: "" }]);
        case "workflow-runs":
          return send(
            started
              ? [
                  {
                    ...run,
                    results: results.map(({ step, toolId, digest }) => ({
                      step,
                      toolId,
                      digest,
                    })),
                  },
                ]
              : [],
          );
        case path:
          return send({ ...run, results });
        default:
          return send([]);
      }
    }
    const body = req.postDataJSON();
    if (p === "admin/workflows/test" || p === "admin/workflows") {
      expect(body).toEqual({
        bindingId: "binding",
        generation: "local",
        definition,
      });
      if (p.endsWith("/test"))
        return send({
          workflow: { ...definition, cost: 20, required: [toolId] },
          results: definition.steps.map((s) => ({
            step: s.id,
            toolId,
            digest,
            output: { count: 0 },
          })),
        });
      published = true;
      return send(revision);
    }
    if (p === "workflows/check-metrics/1/start") {
      expect(body).toEqual({});
      started = true;
      return send({ ...run, results });
    }
    if (p === path + "/invoke") {
      expect(body).toEqual({
        epoch: run.epoch,
        consent: true,
        nonce,
        digest: "b".repeat(64),
      });
      calls++;
      results.push({
        step: definition.steps[run.next]!.id,
        toolId,
        digest,
        output: { count: 42 },
      });
      run.next++;
      run.spent += 10;
      run.epoch += 2;
      return send({ ...run, results });
    }
    expect(body).toEqual({ epoch: run.epoch });
    if (p === path + "/preview") {
      nonce = randomUUID();
      previews++;
      const step = definition.steps[run.next]!;
      return send({
        step: step.id,
        definition: step,
        nonce,
        digest: "b".repeat(64),
        name: tool.name,
        endpoint,
        arguments: { minutes: run.next === 0 ? 15 : 42 },
        expiresAt: new Date(Date.now() + 120000).toISOString(),
      });
    }
    expect([path + "/pause", path + "/resume", path + "/cancel"]).toContain(p);
    run.epoch++;
    run.state = p.endsWith("/pause")
      ? "paused"
      : p.endsWith("/resume")
        ? "ready"
        : "cancelled";
    return send({ ...run, results: [] });
  });
  const button = (name: string) =>
    page.getByRole("button", { name, exact: true });
  const field = (name: string) => page.getByLabel(name, { exact: true });
  await mockAIOverview(page);
  await page.goto("/ai/operations#governance");
  await button("Show optional features").click();
  await page.getByRole("tab", { name: "Workflows", exact: true }).click();
  await button("New workflow").click();
  await field("Workflow ID").fill(definition.id);
  await field("Account IDs").fill("alice");
  const select = (name: string) =>
    page.getByRole("combobox", { name, exact: true });
  await select("Step 1 tool").selectOption(toolId);
  await field("Step 1 minutes").fill("15");
  await button("Add step").click();
  await select("Step 2 tool").selectOption(toolId);
  await select("Step 2 minutes source").selectOption("step-1.count");
  await button("Test workflow").click();
  await button("Publish workflow").click();
  await expect(
    page.locator("summary").filter({ hasText: definition.id }),
  ).toBeVisible();
  expect(calls).toBe(0);
  await page.goto("/ai");
  await button("Optional features").click();
  await button("Workflows").click();
  await button("Start run").click();
  await button("Preview step").click();
  const dialog = page.getByRole("dialog", { name: /Workflows/i });
  await expect(dialog).toContainText(endpoint);
  await expect(dialog).toContainText('"minutes": 15');
  expect(calls).toBe(0);
  await button("Send once").click();
  await expect(dialog).toContainText('"count": 42');
  await button("Preview step").click();
  await expect(dialog).toContainText('"minutes": 42');
  expect(calls).toBe(1);
  await button("Pause run").click();
  await button("Resume run").click();
  await expect(button("Preview step")).toBeEnabled();
  await expect(button("Send once")).toHaveCount(0);
  await button("Preview step").click();
  await expect(button("Send once")).toBeVisible();
  expect(previews).toBe(3);
  await button("Cancel run").click();
  await button("Confirm cancel").click();
  await expect(button("Send once")).toHaveCount(0);
  await expect.poll(() => run.state).toBe("cancelled");
  expect(calls).toBe(1);
});
