import { randomUUID } from "node:crypto";
import { expect, test } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";
import { mockAIOverview } from "../fixtures/ai-governance.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("Remote tools require two reviews and explicit consent for the exact request", async ({
  page,
}) => {
  test.setTimeout(90000);
  await mockAIWorkspace(page);
  const id = randomUUID(),
    nonce = randomUUID(),
    digest = "a".repeat(64),
    callDigest = "b".repeat(64);
  const endpoint = "https://metrics.example.test/mcp",
    token = "fixture_mcp_only_credential";
  const definition = {
    name: "status",
    annotations: { readOnlyHint: true },
    inputSchema: {
      type: "object",
      properties: { minutes: { type: "integer" } },
      required: ["minutes"],
      additionalProperties: false,
    },
    outputSchema: {
      type: "object",
      properties: { healthy: { type: "boolean" } },
      required: ["healthy"],
      additionalProperties: false,
    },
  };
  const review = {
    endpoint,
    serverName: "metrics",
    serverVersion: "1",
    serverActors: ["alice", "bob"],
    toolActors: ["alice"],
    serverReview: "Verified origin",
    toolReview: "Checked read path",
    definition,
    protocol: "2026-07-28",
  };
  const args = { minutes: 15 };
  let state = "",
    saved = false,
    direct = 0;
  const calls: unknown[] = [];
  await page.route(endpoint, (route) => {
    direct++;
    return route.abort();
  });
  await page.route("**/api/v1/ai/**", async (route) => {
    const req = route.request(),
      path = new URL(req.url()).pathname.split("/ai/")[1]!,
      method = req.method();
    const send = (data: unknown) => route.fulfill({ json: { data } });
    if (!path.includes("tools/mcp")) {
      if (!path.startsWith("admin/")) return route.fallback();
      if (path === "admin/models")
        return send({ gatewayOnly: false, capabilities: [] });
      if (path === "admin/retention") return send({ days: 90, revision: 1 });
      if (path === "admin/policies")
        return send({
          clusterId: "local",
          generation: "local",
          bindingId: "binding",
          revision: 1,
          grants: [],
        });
      return send([]);
    }
    expect(req.headers()["x-cluster-id"]).toBe("local");
    const tool = {
      ...review,
      id,
      digest,
      name: definition.name,
      state,
      reviewer: "alice",
      reviewedAt: new Date().toISOString(),
      credentialVersion: saved ? 1 : 0,
    };
    if (method === "GET") return send(state ? [tool] : []);
    if (path === "admin/tools/mcp") {
      expect(req.postDataJSON()).toEqual({
        ...review,
        readOnly: true,
        bindingId: "binding",
        generation: "local",
      });
      state = "active";
      return send({ ...tool, state });
    }
    if (path === "admin/tools/mcp/" + id + "/disable") {
      state = "disabled";
      return send({ id });
    }
    const prefix = "tools/mcp/" + id;
    if (path === prefix + "/credential") {
      saved = method === "POST";
      if (saved)
        expect(req.postDataJSON()).toEqual({
          endpoint,
          token,
          credentialVersion: 0,
        });
      else expect(method).toBe("DELETE");
      return send({ id });
    }
    if (path === prefix + "/preview") {
      expect(req.postDataJSON()).toEqual({ arguments: args });
      return send({
        endpoint,
        name: tool.name,
        arguments: args,
        digest: callDigest,
        nonce,
        expiresAt: new Date(Date.now() + 120000).toISOString(),
      });
    }
    expect(path).toBe(prefix + "/invoke");
    calls.push(req.postDataJSON());
    return send({ digest, toolId: id, result: { healthy: true } });
  });
  const button = (name: string) =>
    page.getByRole("button", { name, exact: true });
  const field = (name: string) => page.getByLabel(name, { exact: true });
  await mockAIOverview(page);
  const settings = async () => {
    await page.goto("/ai/operations#governance");
    await button("Show optional features").click();
    await page.getByRole("tab", { name: "Tools", exact: true }).click();
  };
  await settings();
  await button("Review new tool").click();
  for (const [name, value] of Object.entries({
    "HTTPS endpoint": endpoint,
    "Server name": review.serverName,
    "Server version": review.serverVersion,
    "Server account IDs": "alice\nbob",
    "Tool account IDs": "alice",
    "Server review": review.serverReview,
    "Tool review": review.toolReview,
    "Tool definition (JSON)": JSON.stringify(definition),
  }))
    await field(name).fill(value);
  await field("I verified this server and tool are read-only").check();
  await button("Approve tool").click();
  const history = page.locator("summary").filter({ hasText: "status" });
  await expect(history).toContainText(/active/i);
  await page.goto("/ai");
  await button("Optional features").click();
  await button("Remote tools").click();
  await field("Dedicated bearer token").fill(token);
  await button("Save credential").click();
  await field("minutes").fill("15");
  await button("Preview request").click();
  const dialog = page.getByRole("dialog", { name: "Remote tools" });
  await expect(button("Send once")).toBeVisible();
  await expect(dialog).toContainText(endpoint);
  await expect(dialog).toContainText("15");
  expect(calls).toEqual([]);
  await button("Send once").click();
  await expect(dialog.getByText("Tool result", { exact: true })).toBeVisible();
  await expect(dialog).toContainText("healthy");
  expect(calls).toEqual([
    { nonce, digest: callDigest, arguments: args, consent: true },
  ]);
  await button("Revoke credential").click();
  await button("Confirm revocation").click();
  await expect(field("minutes")).toHaveCount(0);
  expect(saved).toBe(false);
  expect(
    await page.evaluate(
      (value) =>
        JSON.stringify([
          localStorage,
          sessionStorage,
          document.body.innerHTML,
        ]).includes(value),
      token,
    ),
  ).toBe(false);
  await settings();
  await history.click();
  await button("Disable tool").click();
  await button("Confirm disable").click();
  await expect(history).toContainText(/disabled/i);
  expect(direct).toBe(0);
});
