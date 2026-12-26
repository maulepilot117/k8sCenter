import { test, expect } from "@playwright/test";
import { mockAIInvestigation } from "../fixtures/ai-investigate.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("Local model setup stays on the approved revision without provider requests", async ({ page }) => {
  await mockAIInvestigation(page);
  const connection = {
    id: "local-route",
    kind: "lm-studio",
    revision: 3,
    shared: true,
    hasCredential: true,
    endpoint: "https://models.example/v1",
    trustRef: "internal",
  };
  const report = {
    routeId: connection.id, routeRev: 3, model: "org/demo", streaming: true, contextLimit: 8192,
  };
  const posts: string[] = [];
  await page.route("**/api/v1/ai/admin/**", async (req) => {
    const path = new URL(req.request().url()).pathname.split("/admin/")[1];
    if (req.request().method() !== "GET") posts.push(path);
    const data: Record<string, unknown> = {
      connections: [connection],
      policies: { clusterId: "local", bindingId: "b", generation: "local", revision: 1, grants: [] },
      models: { capabilities: [report, { ...report, routeRev: 2, model: "retired" }] },
    };
    await req.fulfill({ json: { data: data[path] ?? [] } });
  });
  await page.goto("/settings/ai");
  await page.getByRole("button", { name: "Change model" }).click();
  await expect(page.getByLabel("Verified models")).toHaveValue("org/demo");
  await expect(page.getByLabel("Verified models")).not.toContainText("retired");
  await page.getByLabel("Enter model ID manually").fill("org\\custom");
  await expect(page.getByText(/forward slash/)).toBeVisible();
  await expect(page.getByRole("button", { name: "Use this model" })).toBeDisabled();
  await page.getByLabel("Enter model ID manually").fill("org/custom");
  await page.getByRole("button", { name: "Use this model" }).click();
  await page.getByText(/Operator instructions for org\/custom/).click();
  await expect(page.getByLabel("Model report template")).toContainText('"connectionRevision": 3');
  await expect(page.getByLabel("Provider approval template")).toContainText('"model": "org/custom"');
  await expect(page.getByText(/import-ai-model/)).toBeVisible();
  // Real text insertion exercises browser truncation, unlike a synthetic change event.
  const manual = page.getByLabel("Enter model ID manually");
  const tagged = "demo:" + "a".repeat(251);
  await manual.focus();
  await page.keyboard.insertText(tagged);
  await expect(manual).toHaveValue(tagged);
  await page.keyboard.insertText("b");
  await expect(page.getByText(/at most 256 characters/)).toBeVisible();
  await expect(page.getByRole("button", { name: "Use this model" })).toBeDisabled();
  await manual.press("Backspace");
  await page.getByRole("button", { name: "Use this model" }).click();
  await expect(page.getByLabel("Model report template")).toContainText(`"model": "${tagged}"`);
  await expect(page.getByLabel("Provider approval template")).toContainText(`"model": "${tagged}"`);
  expect(posts).toEqual([]);
});
for (const review of [false, true]) {
  test(
    "Saved Anthropic connection to " + (review ? "change review" : "investigation") + " preview",
    async ({ page }) => {
      const ai = await mockAIInvestigation(page);
      const selected = review ? ai.reviewer : ai.sre;
      const level = review ? 2 : 1;
      if (review) selected.agentId = "deployment";
      const route = {
        id: "r",
        kind: "anthropic",
        shared: true,
        revision: 1,
        hasCredential: true,
        endpoint: "https://api.anthropic.com",
      };
      const policy = {
        clusterId: "local",
        generation: "local",
        bindingId: "b",
        revision: 1,
        grants: [],
      };
      const resource = { metadata: { name: "web", namespace: "dev", uid: "local-deploy-uid" } };
      const agent = {
        id: "sre",
        revision: 1,
        activeRev: 1,
        state: "published",
        config: {
          name: "SRE",
          maxLevel: 1,
          tools: ["dependency-graph", "deployment-status"].map((id) => ({ id, version: 1 })),
        },
      };
      const model = {
        model: "fixture-model",
        routeId: "r",
        routeRev: 1,
        streaming: true,
        contextLimit: 8192,
        observedAt: new Date().toISOString(),
        tools: null,
        usageSupport: true,
        structuredOutput: null,
      };
      let verified = false;
      let tests = 0;
      let inCatalog = false;
      let bytes = "1";
      const budgets: unknown[] = [];
      const verify = "/ai/admin/models/verify";
      await page.route("**/api/v1/**", async (req) => {
        const request = req.request();
        const path = new URL(request.url()).pathname.slice("/api/v1".length);
        const data = (data: unknown) => req.fulfill({ json: { data } });
        if (path === "/resources/namespaces") return data([{ metadata: { name: "dev" } }]);
        if (path === "/resources/deployments/dev") return data([resource]);
        if (path === "/ai/operations")
          return data({
            admin: true,
            paused: false,
            clusterId: "local",
            generation: "local",
            pressure: {
              lastWorkerAt: new Date().toISOString(),
              lastInteractiveWorkerAt: new Date().toISOString(),
            },
          });
        if (!path.startsWith("/ai/admin/")) return req.fallback();
        const body = request.postDataJSON();
        switch (path) {
          case "/ai/admin/connections":
            return data([route]);
          case "/ai/admin/policies":
            if (body) {
              policy.grants = body.grants;
              policy.revision++;
              Object.assign(selected, {
                grantId: body.grants[0].id,
                assignmentId: body.grants[0].assignments[0].id,
                routeId: route.id,
                model: model.model,
                strict: true,
                profile: "restricted",
              });
            }
            return data(policy);
          case "/ai/admin/budgets":
            if (body) budgets.push(body);
            return data(budgets);
          case "/ai/admin/agents":
            return data([
              agent,
              {
                ...agent,
                id: "deployment",
                config: { ...agent.config, name: "Deployment", maxLevel: 2 },
              },
            ]);
          case "/ai/admin/models":
            return data({ capabilities: verified ? [model] : [], gatewayOnly: false });
          case "/ai/admin/models/discover":
            return data({ models: [model], manual: false, partial: false });
          case verify:
            if (!body.confirmation)
              return data({
                confirmation: "single-use",
                destination: "api.anthropic.com",
                prompt: "Reply with exactly OK.",
                inputTokens: 512,
                outputTokens: 32,
                bytes: 1024,
                expiresAt: new Date(Date.now() + 60000).toISOString(),
              });
            expect(body.confirmation).toBe("single-use");
            tests++;
            verified = true;
            return data({ verified: true, usageKnown: !review });
          case "/ai/admin/models/readiness":
            return data({
              providerBound: true,
              minimumBytes: 500,
              inCatalog,
              level,
              model,
              agentId: selected.agentId,
              agentRev: 1,
              fields: selected.fields,
              tools: selected.tools,
              targets: ["apps/v1/deployments/dev/web/local-deploy-uid"],
              expiresAt: new Date(Date.now() + 60000).toISOString(),
              capacity: { tokens: "8200", calls: "3", bytes, requiresPrice: false },
              byteCeiling: 1048576,
            });
          default:
            return data([]);
        }
      });
      await page.goto("/settings/ai");
      const click = (name: string) => page.getByRole("button", { name, exact: true }).click();
      await expect(page.getByText("Key saved", { exact: true })).toBeVisible();
      await click("Find models");
      await click("Fetch models");
      await page.getByLabel("Discovered models").selectOption(model.model);
      await click("Set limits");
      await click("Fill in example limits");
      await click("Create budget");
      await expect(page.getByText("Window active")).toBeVisible();
      await click("Choose access");
      await expect(page.getByLabel("Model", { exact: true })).toHaveValue(model.model);
      if (review) await page.getByLabel("Purpose").selectOption("change");
      await click("Browse namespaces");
      await page.getByRole("combobox", { name: "Namespace", exact: true }).selectOption("dev");
      await page.getByLabel("Deployment dev/web").check();
      await click("Save grant");
      await expect(page.getByText("Review before test", { exact: true })).toBeVisible();
      expect(policy.grants[0]).toMatchObject({
        routeId: "r",
        rules: [
          {
            actorIds: ["alice"],
            maxLevel: level,
            strict: true,
            targets: ["apps/v1/deployments/dev/web/local-deploy-uid"],
          },
        ],
      });
      await page.reload();
      await click("Verify model");
      await click("Review test");
      await click("Cancel test");
      expect(tests).toBe(0);
      await click("Review test");
      await click("Approve and run once");
      await expect(page.getByText("Streaming verified", { exact: true })).toBeVisible();
      if (review) await expect(page.getByText(/provider did not report usage/)).toBeVisible();
      const openDeployment = page.getByRole("button", { name: "Open deployment" });
      await click("Check access");
      await expect(page.getByText(/outside the model picker/)).toBeVisible();
      await expect(openDeployment).toHaveCount(0);
      inCatalog = true;
      await click("Check access");
      await expect(page.getByText(/remaining budget cannot cover/)).toBeVisible();
      await expect(openDeployment).toHaveCount(0);
      bytes = "2000000";
      await click("Check access");
      await expect(openDeployment).toBeVisible();
      expect(tests).toBe(1);
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(
        true,
      );
      await click("Open deployment");
      await click(review ? "Review change with AI" : "Investigate with SRE");
      const panel = page.getByRole("dialog", { name: "AI assistant" });
      expect(ai.starts).toHaveLength(0);
      await panel.getByRole("button", { name: "Send", exact: true }).click();
      await expect(panel.getByRole("region", { name: "Review transfer" })).toContainText(
        "apps/v1/deployments/dev/web/local-deploy-uid",
      );
      expect(ai.starts).toMatchObject([
        {
          assignmentId: selected.assignmentId,
          grantId: selected.grantId,
          tool: review ? "deployment-status" : "dependency-graph",
        },
      ]);
      expect(ai.approved).toEqual([]);
    },
  );
}
