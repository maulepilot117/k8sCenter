import { expect, test } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("investigation deadline counts down through approval without reusing the model grant expiry", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  const now = Date.now();
  await page.clock.install({ time: new Date(now - 1_000) });
  await page.goto("/ai");
  await expect(page.getByRole("textbox", { name: "Message" })).toBeEnabled();
  await expect(page.getByRole("timer")).toHaveCount(0);
  await page.clock.pauseAt(new Date(now + 5_000));
  ai.scope.expiresAt = new Date(now + 70_000).toISOString();
  await page.getByRole("textbox", { name: "Message" }).fill("Check this deployment");
  await page.getByRole("button", { name: "Send" }).click();
  await expect(page.getByRole("button", { name: "Allow" })).toBeVisible();
  const timer = page.getByRole("timer", { name: "Investigation time remaining" });
  await expect(timer).toHaveText("1:05 left");
  await expect(page.getByText(/Time keeps running during approval/)).toBeVisible();
  await page.clock.fastForward(36_000);
  await expect(timer).toHaveText("0:29 left");
  await expect(page.getByText(/may not have time to finish/)).toBeVisible();
  await page.clock.fastForward(30_000);
  await expect(timer).toHaveCount(0);
  await expect(page.getByText(/This approval window has ended.*Check the latest thread and usage/)).toBeVisible();
  await expect(page.getByRole("button", { name: "Allow" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Start a new thread" })).toBeVisible();
  expect(ai.writes).toHaveLength(1);
});

test("an uncertain result keeps the usage warning when the investigation deadline has passed", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  ai.scope.expiresAt = new Date(Date.now() - 5_000).toISOString();
  await page.route(`**/ai/investigations/${ai.id}`, route => route.fulfill({
    json: { data: { id: ai.id, jobId: ai.firstJob, agentId: "sre", agentRev: 1, scope: ai.scope,
      state: "uncertain", messages: [], canFollowUp: false, temporary: false } },
  }));
  await page.goto(`/ai#${ai.id}`);
  await expect(page.getByText(/Investigation time limit reached.*Check usage/)).toBeVisible();
  await expect(page.getByRole("timer")).toHaveCount(0);
  expect(ai.writes).toHaveLength(0);
});
test("an interrupted stream keeps the deadline and the delivery warning after clearing the view", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  const now = Date.now();
  await page.clock.install({ time: new Date(now - 1_000) });
  await page.goto("/ai");
  await expect(page.getByRole("textbox", { name: "Message" })).toBeEnabled();
  await page.clock.pauseAt(new Date(now + 5_000));
  ai.scope.expiresAt = new Date(now + 85_000).toISOString();
  await page.getByRole("textbox", { name: "Message" }).fill("Review my deployment");
  await page.getByRole("button", { name: "Send" }).click();
  await expect(page.getByRole("timer")).toHaveText("1:20 left");
  await page.clock.fastForward(40_000);
  let finish!: () => void;
  const hold = new Promise<void>(resolve => { finish = resolve; });
  await page.route(`**/ai/investigations/${ai.id}/events?*`, async route => {
    await hold;
    await route.fulfill({status: 409, json:{error:"lost lease"}});
  });
  const events = page.waitForRequest(`**/ai/investigations/${ai.id}/events?*`);
  await page.getByRole("button", { name: "Allow" }).click();
  try {
    await events;
    await expect(page.getByRole("timer")).toHaveText("0:40 left");
    await page.clock.fastForward(41_000);
    await expect(page.getByText(/Waiting for the final status/)).toBeVisible();
  } finally {
    finish();
    await page.clock.resume();
  }
  await expect(page.getByRole("alert")).toContainText(/time limit.*Check usage/);
  await expect(page.getByText("Review my deployment")).toHaveCount(0);
  expect(ai.writes).toHaveLength(2);
});

test("lost approval response after expiry warns about usage without resending", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  const now = Date.now();
  await page.clock.install({ time: new Date(now - 1_000) });
  await page.goto("/ai");
  const message = page.getByRole("textbox", { name: "Message" });
  await expect(message).toBeEnabled();
  await page.clock.pauseAt(new Date(now + 5_000));
  ai.scope.expiresAt = new Date(now + 10_000).toISOString();
  await message.fill("approval-response-canary");
  await page.getByRole("button", { name: "Send" }).click();
  await expect(page.getByRole("timer")).toHaveText("0:05 left");
  const path = `**/ai/investigations/${ai.id}/consents`;
  let posts = 0;
  await page.route(path, async route => {
    posts++;
    await page.clock.fastForward(6_000);
    await page.clock.resume();
    await route.abort("connectionreset");
  });
  await page.getByRole("button", { name: "Allow" }).click();
  await expect(page.getByRole("alert")).toContainText(/time limit.*Check usage/);
  await expect(page.getByText(/approval-response-canary/)).toHaveCount(0);
  expect(posts).toBe(1);
});

for (const status of [403, 502]) {
  test(`follow-up POST ${status} distinguishes rejection from unknown delivery`, async ({ page }) => {
    const ai = await mockAIWorkspace(page);
    await page.goto("/ai");
    const message = page.getByRole("textbox", { name: "Message" });
    await message.fill("Check the pod");
    await page.getByRole("button", { name: "Send" }).click();
    await page.getByRole("button", { name: "Allow" }).click();
    await expect(message).toBeEnabled();
    await page.route(`**/ai/investigations/${ai.id}/messages`, route =>
      route.fulfill({ status, json: { error: { code: status } } }),
    );
    await message.fill("Check again");
    await page.getByRole("button", { name: "Send" }).click();
    const alert = page.getByRole("alert");
    if (status === 403) {
      await expect(alert).toContainText("Access denied");
      await expect(alert).not.toContainText("Check usage");
    } else {
      await expect(alert).toContainText("Check usage");
      await expect(alert).not.toContainText("time limit");
    }
  });
}

test("missing temporary result before expiry keeps the usage warning", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  await page.goto("/ai");
  await page.getByRole("checkbox", { name: "Temporary thread" }).check();
  await page.getByRole("textbox", { name: "Message" }).fill("private-result-canary");
  await page.getByRole("button", { name: "Send" }).click();
  await page.route(`**/ai/investigations/${ai.id}/events?*`, route =>
    route.fulfill({ status: 404, json: { error: { code: 404 } } }),
  );
  await page.getByRole("button", { name: "Allow" }).click();
  await expect(page.getByRole("alert")).toContainText("Check usage");
  await expect(page.getByRole("alert")).not.toContainText("time limit");
  await expect(page.getByText(/private-result-canary/)).toHaveCount(0);
});
test("temporary expiry clears the preview and returns to a blank workspace", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  const now = Date.now();
  await page.clock.install({ time: new Date(now - 1_000) });
  await page.goto("/ai");
  await page.getByRole("checkbox", { name: "Temporary thread" }).check();
  await page.clock.pauseAt(new Date(now + 5_000));
  ai.scope.expiresAt = new Date(now + 10_000).toISOString();
  await page.getByRole("textbox", { name: "Message" }).fill("private-clock-canary");
  await page.getByRole("button", { name: "Send" }).click();
  await expect(page.getByRole("timer")).toHaveText("0:05 left");
  await page.clock.fastForward(5_100);
  await expect(page.getByText(/Temporary thread expired and was cleared/)).toBeVisible();
  await expect(page.getByRole("timer")).toHaveCount(0);
  await expect(page.getByText(/private-clock-canary/)).toHaveCount(0);
  await expect(page.getByRole("textbox", { name: "Message" })).toHaveValue("");
  expect(ai.writes).toHaveLength(1);
});
test("AI Workspace keeps one approved thread and detaches on cluster and account changes", async ({
  page,
}) => {
  const ai = await mockAIWorkspace(page);
  await page.goto("/settings/ai-preferences");
  await expect(page.getByRole("tablist", { name: "Personal AI" })).toBeVisible();
  await expect(page.getByRole("button", { name: "AI assistant", exact: true })).toBeVisible();
  await page.keyboard.press("Control+Shift+A");
  const panel = page.getByRole("dialog", { name: "AI assistant" });
  await expect(panel).toBeVisible();
  const message = page.getByRole("textbox", { name: "Message", exact: true });
  const send = page.getByRole("button", { name: "Send", exact: true });
  await message.fill("Why is web restarting?");
  await send.click();
  await expect(panel.getByText("Review the web pod.", { exact: true })).toBeVisible();
  await expect(panel.getByRole("button", { name: "Deny", exact: true })).toBeVisible();
  expect(ai.writes).toHaveLength(1);
  await panel.getByRole("button", { name: "Allow", exact: true }).click();
  await expect(panel.getByText("prior-user-canary")).toBeVisible();
  await expect(panel.locator('img[src*="tracker.invalid"]')).toHaveCount(0);

  await message.fill("What should I check next?");
  await send.click();
  await expect(panel.getByText("Check restart counts.")).toBeVisible();
  await panel.getByRole("button", { name: "Open workspace" }).click();
  await expect(page).toHaveURL(new RegExp(`/ai/?#${ai.id}$`));
  await expect(page.getByRole("heading", { name: "AI workspace" })).toBeVisible();
  await expect(page.getByText("Check restart counts.")).toBeVisible();
  const logs = page.getByRole("checkbox", { name: "Include pod logs" });
  await expect(logs).not.toBeChecked();
  await logs.check();
  await message.fill("Check the pod logs.");
  await send.click();
  try {
    await expect.poll(() => ai.readingLogs).toBe(true);
    await expect(page.getByText("prior-user-canary")).toBeVisible();
    await page.getByRole("button", { name: /Active cluster: local/ }).click();
    await page.getByRole("option", { name: /staging/ }).click();
    await expect(page.getByRole("button", { name: /Active cluster: staging/ })).toBeVisible();
    await expect(page.getByText("prior-user-canary")).toHaveCount(0);
  } finally {
    ai.finishLogs();
  }

  await page.getByRole("button", { name: "Account menu" }).click();
  await expect(page.getByText("alice", { exact: true })).toBeVisible();
  await expect(page.getByText("late-log-canary")).toHaveCount(0);
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page).toHaveURL(/\/login\/?$/);
  // The provider selector now hydrates the credential form inside its island.
  await expect(page.locator('astro-island[component-url*="AuthProviderButtons"]:not([ssr])').getByLabel("Username")).toBeEditable();
  await page.getByLabel("Username").fill("bob");
  await page.getByLabel("Password", { exact: true }).fill("test-only");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expect(page).toHaveURL(/\/$/);
  await page.goto("/ai");
  await expect(page.getByRole("heading", { name: "AI workspace" })).toBeVisible();
  await expect.poll(() => ai.loadedBobsHistory).toBe(true);
  await expect(message).toBeVisible();
  await expect(page.getByText("prior-user-canary")).toHaveCount(0);
  await expect(page.getByText("late-log-canary")).toHaveCount(0);
  await expect(page.getByText("Check the pod logs.")).toHaveCount(0);
  expect(ai.unexpected).toEqual([]);
  expect(ai.writes).toEqual([
    expect.objectContaining({
      grantId: ai.model.grantId,
      assignmentId: ai.model.assignmentId,
      operationId: expect.any(String),
      message: "Why is web restarting?",
    }),
    { operationId: expect.any(String), jobId: ai.firstJob, digest: ai.digest },
    { operationId: expect.any(String), jobId: ai.firstJob, message: "What should I check next?" },
    {
      operationId: expect.any(String),
      jobId: ai.firstJob,
      message: "Check the pod logs.",
      tool: "logs",
      target: ai.target,
    },
  ]);
  expect(ai.writes[0]).not.toHaveProperty("tool");
  expect(ai.writes[0]).not.toHaveProperty("target");
});

test("AI Workspace expands from its own page and restores keyboard focus on close", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  await page.goto("/ai");
  const button = page.getByRole("button", { name: "AI assistant", exact: true });
  const panel = page.getByRole("dialog", { name: "AI assistant" });
  await button.click();
  await expect(panel.getByRole("textbox", { name: "Message" })).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(button).toBeFocused();
  await button.click();
  await panel.getByRole("textbox", { name: "Message" }).fill("Check this thread");
  await panel.getByRole("button", { name: "Send" }).click();
  await expect(panel.getByRole("button", { name: "Allow" })).toBeVisible();
  await panel.getByRole("button", { name: "Open workspace" }).click();
  await expect(page).toHaveURL(new RegExp(`/ai/?#${ai.id}$`));
  await expect(panel).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Deny" })).toBeVisible();
  await page.getByRole("button", { name: "Deny" }).click();
  await expect(page.getByText("This thread is closed.")).toBeVisible();
  expect(ai.stopped).toBe(true);
  const search = page.getByRole("searchbox", { name: "Search history" });
  await search.fill("Check this");
  await search.press("Enter");
  await expect.poll(() => ai.search).toBe("Check this");
  await button.click();
  await expect(panel.getByText("Check this thread")).toBeVisible();
  await page.getByRole("button", { name: /Delete thread/ }).click();
  await page.getByRole("button", { name: "Delete", exact: true }).click();
  await expect(page.getByText("Check this thread")).toHaveCount(0);
  expect(ai.deleted).toBe(true);
  await expect(page).toHaveURL(/\/ai\/?$/);
  await expect(panel).toHaveCount(0);
  await button.click();
  await expect(panel.getByRole("checkbox", { name: "Temporary thread" })).toBeVisible();
  expect(ai.unexpected).toEqual([]);
});

test("AI Workspace stops a temporary investigation while the opening detail is blocked", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  await page.goto("/ai");
  await page.getByRole("checkbox", { name: "Temporary thread" }).check();
  await page.getByRole("textbox", { name: "Message" }).fill("Stop before detail");
  const detail = `**/ai/investigations/${ai.id}`;
  let release!: () => void;
  const held = new Promise<void>((resolve) => { release = resolve; });
  await page.route(detail, async (route) => {
    await held;
    await route.fallback();
  }, { times: 1 });
  const opening = page.waitForRequest(detail);
  await page.getByRole("button", { name: "Send" }).click();
  await opening;
  try {
    await page.getByRole("button", { name: "Stop", exact: true }).click();
    await expect.poll(() => ai.stopped).toBe(true);
  } finally {
    release();
  }
  await expect(page.getByRole("heading", { name: "New investigation" })).toBeVisible();
  await expect(page.getByText("Stop before detail")).toHaveCount(0);
  expect(ai.unexpected).toEqual([]);
});

test("AI Workspace resumes only the job shown in the paused investigation", async ({ page }) => {
  const ai = await mockAIWorkspace(page);
  ai.pauseOnOpen = true;
  await page.goto("/ai");
  await page.getByRole("textbox", { name: "Message" }).fill("Review before resume");
  await page.getByRole("button", { name: "Send" }).click();
  await page.getByRole("button", { name: "Resume" }).click();
  await expect(page.getByRole("button", { name: "Allow" })).toBeVisible();
  expect(ai.writes[1]).toEqual({ operationId: expect.any(String), jobId: ai.firstJob, resume: true });
  expect(ai.unexpected).toEqual([]);
});

test("AI Workspace revalidates the session and clears drafts on a persisted restoration", async ({ page }) => {
  await mockAIWorkspace(page);
  await page.goto("/ai");
  const message = page.getByRole("textbox", { name: "Message" });
  await message.fill("cached-draft-canary");
  const refreshed = page.waitForResponse("**/auth/me");
  await page.evaluate(() => {
    window.dispatchEvent(new PageTransitionEvent("pagehide", { persisted: true }));
    window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true }));
  });
  await refreshed;
  await expect(message).toBeEnabled();
  await expect(message).toHaveValue("");
  await page.getByRole("button", { name: "AI assistant", exact: true }).click();
  await expect(page.getByRole("dialog", { name: "AI assistant" })).toBeVisible();
});

test("AI Workspace clears the panel without reloading unrelated form state on restore", async ({ page }) => {
  await mockAIWorkspace(page);
  await page.goto("/settings/ai-preferences");
  await expect(page.getByRole("tablist", { name: "Personal AI" })).toBeVisible();
  const filter = page.getByLabel("Filter in this section");
  await filter.fill("Preferences");
  const button = page.getByRole("button", { name: "AI assistant", exact: true });
  await button.click();
  const panel = page.getByRole("dialog", { name: "AI assistant" });
  const message = panel.getByRole("textbox", { name: "Message" });
  await message.fill("cached-panel-draft");
  await page.evaluate(() => {
    window.dispatchEvent(new PageTransitionEvent("pagehide", { persisted: true }));
    window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true }));
  });
  await expect(panel).toHaveCount(0);
  const settings = page.waitForResponse("**/ai/me/settings");
  await button.click();
  await settings;
  await expect(message).toBeEnabled();
  await expect(message).toHaveValue("");
  await expect(filter).toHaveValue("Preferences", { timeout: 1200 });
});

test("AI Workspace clears a temporary conversation when another tab signs out", async ({ page, context }) => {
  const ai = await mockAIWorkspace(page);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/ai");
  await page.getByRole("checkbox", { name: "Temporary thread" }).check();
  await page.getByRole("textbox", { name: "Message" }).fill("Only in this session");
  await page.getByRole("button", { name: "Send" }).click();
  await expect(page.getByText("Time range")).toBeVisible();
  await page.getByRole("button", { name: "Allow" }).click();
  await expect(page.getByText("prior-user-canary")).toBeVisible();
  expect(ai.writes[0]).toMatchObject({ temporary: true });
  await page.getByRole("button", { name: "Thread history" }).click();
  await expect(page.getByText("Saved investigations will appear here.")).toBeVisible();
  await page.getByRole("button", { name: "Thread history" }).click();
  const other = await context.newPage();
  await mockAIWorkspace(other);
  await other.goto("/ai");
  await other.getByRole("button", { name: "Account menu" }).click();
  await other.getByRole("button", { name: "Sign out" }).click();
  await expect(other).toHaveURL(/\/login\/?$/);
  await expect(page.getByText("prior-user-canary")).toHaveCount(0);
  await expect(page.getByText("Only in this session")).toHaveCount(0);
  expect(ai.unexpected).toEqual([]);
});

test("shared chat-only model requires an explicit first selection and never switches to a stale alternative", async ({page})=>{
  await mockAIWorkspace(page,"bob");
  const choice={accessId:"shared",accessRev:1,model:"shared-chat",endpoint:"https://chat.example/v1",billing:"shared_credential",dataScope:"chat"};
  let revision=0;
  const writes:object[]=[];
  await page.route("**/api/v1/ai/me/models",route=>route.fulfill({json:{data:{governed:false,defaultRevision:revision,models:[choice]}}}));
  await page.route("**/api/v1/ai/me/default-model",route=>{
    writes.push(route.request().postDataJSON());
    return route.fulfill({json:{data:{revision:++revision}}});
  });
  await page.goto("/ai");
  const input=page.getByRole("textbox",{name:"Message"});
  await expect(page.getByText(/The connection owner pays/)).toBeVisible();
  await expect(page.getByText(/No cluster data/)).toBeVisible();
  await expect(input).toBeDisabled();
  await page.getByRole("button",{name:"Use model"}).press("Enter");
  await expect(input).toBeEnabled();
  expect(writes).toEqual([{revision:0,accessId:"shared",accessRev:1,operationId:expect.any(String)}]);
  await page.reload();
  await expect(page.getByText(/previous model is unavailable/)).toBeVisible();
  await expect(input).toBeDisabled();
  expect(writes).toHaveLength(1);
});
