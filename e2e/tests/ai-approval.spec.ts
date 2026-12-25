import { randomUUID } from "node:crypto";
import { expect, test, type Page } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("AI Approval invalidates an edited preview in two tabs and reports failed rollout", async ({
  page,
  context,
}) => {
  const grantId = randomUUID();
  const approved: string[] = [];
  let release!: () => void;
  const response = new Promise<void>((resolve) => {
    release = resolve;
  });
  let staleSubmits = 0,
    implicitRollbacks = 0;
  const plans = new Map<string, ReturnType<typeof plan>>();
  let operationId = "",
    accepted: ReturnType<typeof plan> | undefined;
  function plan(yaml: string, previewID: string) {
    const image = yaml.includes("demo/web:2") ? "demo/web:2" : "demo/web:1";
    const request = {
      apiVersion: "apps/v1",
      kind: "Deployment",
      metadata: { name: "web", namespace: "dev" },
      spec: {
        replicas: 1,
        template: { spec: { containers: [{ name: "web", image }] } },
      },
    };
    const item = {
      operationId: randomUUID(),
      verb: "create",
      target: "apps/v1/deployments/dev/web",
      expectedAbsence: true,
      ownership: "new",
      request,
      dryRun: {
        ...request,
        spec: { ...request.spec, revisionHistoryLimit: 10 },
      },
      diff: request,
      risks: ["Admission may change."],
    };
    return {
      id: randomUUID(),
      operationId: previewID,
      revision: 1,
      digest: (image.endsWith(":1") ? "a" : "b").repeat(64),
      clusterId: "local",
      generation: "local",
      agentId: "deployment",
      agentRev: 1,
      policyRev: 2,
      createdAt: new Date().toISOString(),
      expiresAt: new Date(Date.now() + 300000).toISOString(),
      advisory: false,
      approvalEligible: true,
      items: [item],
      observations: ["Dependency coverage is incomplete."],
      predictions: ["The Deployment may replace Pods."],
    };
  }
  async function stub(p: Page) {
    await mockAIWorkspace(p);
    await p.route("**/api/**", async (route) => {
      const r = route.request(),
        path = new URL(r.url()).pathname.replace(/^\/api\/v1/, "");
      const ok = (data: unknown) => route.fulfill({ json: { data } });
      if (path === "/ai/workloads")
        return ok({
          choices: [
            {
              grantId,
              level: 3,
              model: "local-review",
              workload: {
                deployment: "web",
                namespace: "dev",
                serviceAccount: "runner",
                images: ["demo/web:1", "demo/web:2"],
                ports: [8080],
                maxReplicas: 2,
                maxCpuMillis: 200,
                maxMemoryBytes: 134217728,
              },
            },
          ],
          generation: "local",
          incomplete: false,
        });
      if (path.startsWith("/ai/plans")) {
        expect(r.headers()["x-cluster-id"]).toBe("local");
        if (path === "/ai/plans") {
          const body = r.postDataJSON();
          expect(body).toMatchObject({ generation: "local", grantId });
          expect(body.yaml).toContain("Deployment");
          const saved = plan(body.yaml, body.operationId);
          plans.set(saved.id, saved);
          return ok(saved);
        }
        const [, , , id, action] = path.split("/");
        const saved = plans.get(id);
        if (!saved) {
          if (action === "approve") staleSubmits++;
          return route.fulfill({
            status: 409,
            json: { error: { code: 409, message: "stale" } },
          });
        }
        if (!action && r.method() === "GET") return ok(saved);
        expect(r.postDataJSON().digest).toBe(saved.digest);
        plans.delete(id);
        if (action === "reject") return ok({ id, status: "rejected" });
        expect(action).toBe("approve");
        expect(Object.keys(r.postDataJSON()).sort()).toEqual([
          "digest",
          "operationId",
        ]);
        approved.push(id);
        operationId = r.postDataJSON().operationId;
        accepted = saved;
        // Hold the response until a reload has interrupted this request.
        await response;
        return route.abort();
      }
      if (accepted && path.startsWith("/ai/operations/")) {
        expect(r.method()).toBe("GET");
        expect(r.headers()["x-cluster-id"]).toBe("local");
        const item = { operationId: accepted.items[0].operationId };
        if (path === "/ai/operations/" + operationId + "/verify")
          return ok({
            operationId,
            items: [
              {
                ...item,
                status: "failed",
                desiredReplicas: 1,
                availableReplicas: 0,
                generation: 2,
                observedGeneration: 2,
              },
            ],
          });
        expect(path).toBe("/ai/operations/" + operationId);
        return ok({
          operationId,
          planId: accepted.id,
          clusterId: "local",
          generation: "local",
          items: [{ ...item, status: "succeeded" }],
        });
      }
      if (
        path.includes("rollback") ||
        path.includes("/apply") ||
        path.startsWith("/wizards/")
      ) {
        implicitRollbacks++;
        return route.abort();
      }
      return route.fallback();
    });
  }
  await stub(page);
  await page.goto("/ai");
  const button = (p: Page, name: string) =>
    p.getByRole("button", { name, exact: true });
  const thread = randomUUID();
  await button(page, "Review workload").waitFor();
  await page.evaluate(
    (id) => history.replaceState(history.state, "", "#" + id),
    thread,
  );
  await button(page, "Review workload").click();
  await button(page, "Generate Deployment").click();
  await button(page, "Preview change").click();
  await button(page, "Reject").click();
  await expect.poll(() => new URL(page.url()).hash).toBe("#" + thread);
  await button(page, "Review workload").click();
  await button(page, "Generate Deployment").click();
  const editor = page.getByRole("textbox", { name: "Workload YAML" });
  await expect(editor).toHaveValue(/demo\/web:1/);
  await button(page, "Preview change").click();
  await expect(button(page, "Approve change")).toBeEnabled();
  await expect(
    page.getByText("Submitted request", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByText("Admitted dry run", { exact: true }),
  ).toBeVisible();
  const old = page.url();
  expect(old).toContain("#plan-");
  const other = await context.newPage();
  await stub(other);
  await other.goto(old);
  await expect(button(other, "Approve change")).toBeEnabled();
  await button(page, "Edit draft").click();
  await editor.fill(
    (await editor.inputValue()).replace("demo/web:1", "demo/web:2"),
  );
  await expect.poll(() => plans.size).toBe(0);
  await expect(button(other, "Approve change")).not.toBeEnabled();
  await other.reload();
  await expect(
    other.getByText(/stale|no longer available|unavailable|expired/i).first(),
  ).toBeVisible();
  await expect(button(other, "Approve change")).toHaveCount(0);
  await button(page, "Preview change").click();
  await expect(button(page, "Approve change")).toBeEnabled();
  const next = page.url().split("#plan-")[1];
  expect(old).not.toContain(next);
  await button(page, "Approve change").click();
  try {
    await expect.poll(() => approved).toEqual([next]);
    expect(new URL(page.url()).hash).toBe(`#operation-${operationId}.${next}`);
    await page.reload();
  } finally {
    release();
  }
  await expect(
    page.getByText("Rollout failed", { exact: true }).first(),
  ).toBeVisible();
  await expect(button(page, "Approve change")).toHaveCount(0);
  await expect(button(page, "Reject")).toHaveCount(0);
  expect(approved).toEqual([next]);
  expect(
    accepted?.items[0].request.spec.template.spec.containers[0].image,
  ).toBe("demo/web:2");
  expect([staleSubmits, implicitRollbacks]).toEqual([0, 0]);
});
