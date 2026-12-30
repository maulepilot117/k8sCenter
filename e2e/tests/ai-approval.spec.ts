import { mockAIInvestigation } from "../fixtures/ai-investigate.ts";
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

for (const mode of ["panel", "workspace"])
  test(
    "Scale approval recovers the original receipt from " + mode,
    async ({ page }) => {
      const ai = await mockAIInvestigation(page);
      const id = randomUUID(),
        jobId = randomUUID(),
        planID = randomUUID(),
        itemID = randomUUID();
      const target = "apps/v1/deployments/dev/web";
      const choice = {
        accessId: "choice",
        accessRev: 2,
        model: "local-sre",
        endpoint: "https://local.example/v1",
        billing: "shared_credential",
        dataScope: "summaries",
      };
      const expiresAt = new Date(Date.now() + 300000).toISOString();
      const plan = {
        id: planID,
        digest: "d".repeat(64),
        operationId: randomUUID(),
        clusterId: "local",
        generation: "local",
        revision: 1,
        policyRev: 1,
        agentId: "sre",
        agentRev: 1,
        expiresAt,
        approvalEligible: true,
        advisory: false,
        items: [
          {
            operationId: itemID,
            verb: "scale",
            target,
            uid: "local-deploy-uid",
            resourceVersion: "27",
            ownership: "unmanaged",
            scale: { current: 1, desired: 2 },
            request: { replicas: 2 },
            dryRun: { replicas: 2 },
            risks: ["Capacity may change."],
          },
        ],
      };
      const writes: string[] = [];
      let reads = 0;
      await page.route("**/api/v1/ai/me/models", (route) =>
        route.fulfill({
          json: {
            data: {
              models: [choice],
              defaultRevision: 4,
              defaultAccessId: "choice",
              defaultAccessRev: 2,
              governed: false,
            },
          },
        }),
      );
      await page.route("**/api/v1/ai/investigations", (route) => {
        if (route.request().method() === "GET")
          return route.fulfill({
            json: {
              data: [{ id, state: "complete", agentId: "sre", agentRev: 1 }],
            },
          });
        if (route.request().method() === "POST")
          return route.fulfill({ json: { data: { id } } });
        return route.fallback();
      });
      const thread = "**/api/v1/ai/investigations/" + id;
      await page.route(thread + "/events?*", (route) =>
        route.fulfill({ status: 204 }),
      );
      await page.route(thread, (route) =>
        route.fulfill({
          json: {
            data: {
              id,
              jobId,
              target: target + "/local-deploy-uid",
              state: "complete",
              intent: "investigate",
              agentId: "sre",
              agentRev: 1,
              level: 1,
              scalePreview: 1,
              canFollowUp: true,
              scope: {
                simple: true,
                clusterId: "local",
                generation: "local",
                namespaces: ["dev"],
                model: choice.model,
                expiresAt,
                tools: ["deployment-status"],
              },
              messages: [
                { role: "assistant", content: "Scale to 2 replicas." },
              ],
            },
          },
        }),
      );
      await page.route(thread + "/scale-preview", (route) => {
        const payload = route.request().postDataJSON();
        expect(payload).toEqual({
          jobId,
          threadRevision: 1,
          operationId: expect.any(String),
          draft: { replicas: 2 },
        });
        plan.operationId = payload.operationId;
        return route.fulfill({ json: { data: plan } });
      });
      await page.route("**/api/v1/ai/plans/" + planID, (route) =>
        route.fulfill({ json: { data: plan } }),
      );
      await page.route("**/api/v1/ai/plans/" + planID + "/approve", (route) => {
        const payload = route.request().postDataJSON();
        expect(payload).toEqual({
          digest: plan.digest,
          operationId: expect.any(String),
        });
        writes.push(payload.operationId);
        return route.abort();
      });
      await page.route("**/api/v1/ai/operations/**", (route) => {
        expect(route.request().method()).toBe("GET");
        const operationId = writes[0];
        const path = new URL(route.request().url()).pathname;
        if (path === "/api/v1/ai/operations/" + operationId + "/verify")
          return route.fulfill({
            json: {
              data: {
                operationId,
                items: [
                  {
                    operationId: itemID,
                    status: "healthy",
                    generation: 2,
                    desiredReplicas: 2,
                    availableReplicas: 2,
                  },
                ],
              },
            },
          });
        expect(path).toBe("/api/v1/ai/operations/" + operationId);
        reads++;
        return route.fulfill({
          json: {
            data: {
              operationId,
              planId: planID,
              clusterId: "local",
              generation: "local",
              items: [{ operationId: itemID, status: "succeeded" }],
            },
          },
        });
      });
      const button = (name: string) =>
        page.getByRole("button", { name, exact: true });
      if (mode === "panel") {
        await page.goto("/workloads/deployments/dev/web");
        await button("Investigate").click();
        await button("Send").click();
      } else await page.goto("/ai#" + id);
      await button("Preview scaling").click();
      await page.getByLabel("Desired replicas").fill("2");
      await button("Preview change").click();
      await expect(page.getByText("Replicas 1 → 2")).toBeVisible();
      expect(writes).toEqual([]);
      await button("Approve change").evaluate((el) => {
        (el as HTMLElement).click();
        (el as HTMLElement).click();
      });
      await expect(page.getByText("Rollout healthy")).toBeVisible();
      expect(writes).toHaveLength(1);
      expect(writes[0]).not.toBe(plan.operationId);
      expect(page.url()).toContain(writes[0] + "." + planID);
      const before = reads;
      await page.reload();
      await expect(page.getByText("Rollout healthy")).toBeVisible();
      expect(reads).toBeGreaterThan(before);
      await expect(button("Approve change")).toHaveCount(0);
      expect(writes).toHaveLength(1);
      expect(ai.unexpected).toEqual([]);
    },
  );
