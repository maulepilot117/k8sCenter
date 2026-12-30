import { randomUUID } from "node:crypto";
import { expect, test, type Page } from "@playwright/test";
import { mockAIWorkspace } from "../fixtures/ai-workspace.ts";

test.use({ storageState: { cookies: [], origins: [] } });

test("AI Collaboration keeps private instructions and partial evidence out of a viewer's workspace", async ({
  page: owner,
  browser,
  baseURL,
}) => {
  test.setTimeout(90_000);
  const ctx = await browser.newContext({
    baseURL,
    storageState: { cookies: [], origins: [] },
  });
  const viewer = await ctx.newPage();
  // HTTP homelabs have getRandomValues but no secure-context randomUUID.
  await owner.addInitScript(() => {
    Object.defineProperty(crypto, "randomUUID", { value: undefined });
  });
  const errors: string[][] = [[], []];
  [owner, viewer].forEach((page, i) => {
    page.on("pageerror", (e) => errors[i].push(e.message));
  });
  const alice = await mockAIWorkspace(owner);
  const bob = await mockAIWorkspace(viewer, "bob");
  const base = "/ai/investigations/" + alice.id;
  const button = (p: Page, name: string) =>
    p.getByRole("button", { name, exact: true });
  const make = (kind: string, content: string) => ({
    id: randomUUID(),
    ownerId: "alice",
    clusterId: "local",
    generation: "local",
    kind,
    content,
    audience: kind === "share" ? { groups: ["oncall"] } : {},
    revision: 1,
    observedAt: new Date().toISOString(),
    expiresAt: new Date(Date.now() + 3600_000).toISOString(),
    sourceIds: kind === "preference" ? [] : [alice.id],
  });
  const fact = make("fact", "Ingress uses port 80");
  const privateItem = make("preference", "private-instruction-canary");
  const mixed = make("share", "partial-evidence-canary");
  const items = [fact, privateItem, mixed];
  let member = true;
  let share: typeof fact | undefined;
  const comments: { authorId: string; content: string; createdAt: string }[] =
    [];
  const exports: string[] = [];
  let invitationKey = "";
  let viewerRequests = 0;
  let forgedResult = false;
  for (const p of [owner, viewer]) {
    const mine = p === owner;
    await p.route("**/api/v1/ai/**", async (route) => {
      const req = route.request();
      const url = new URL(req.url());
      const path = url.pathname.slice("/api/v1".length);
      if (
        (!path.startsWith("/ai/memory") && !path.startsWith(base + "/")) ||
        path === base + "/events" ||
        path === base + "/consents"
      )
        return route.fallback();
      const body = req.postData() ? req.postDataJSON() : {};
      const data = (data: unknown) => route.fulfill({ json: { data } });
      const denied = () =>
        route.fulfill({
          status: 404,
          json: { error: { message: "Item unavailable" } },
        });
      if (!mine) viewerRequests++;
      const visible = items.filter(
        (item) => mine || (member && item === share),
      );
      // Simulate an erroneous stale search hit from another account. The
      // browser must reject it before offering reuse in a new conversation.
      if (!mine && path === "/ai/memory/search" && body.query === "personal") {
        forgedResult = true;
        return data([privateItem]);
      }
      if (path === "/ai/memory" || path === "/ai/memory/search")
        return data(visible);
      if (path === "/ai/memory/owned")
        return data(
          mine ? items.map(({ id, revision }) => ({ id, revision })) : [],
        );
      if (mine && path === base + "/shares" && req.method() === "POST") {
        invitationKey = req.headers()["idempotency-key"];
        share = make("share", body.content);
        share.audience = body.audience;
        items.push(share);
        return data(share);
      }
      if (
        [base + "/timeline", base + "/annotations", base + "/exports"].includes(
          path,
        )
      ) {
        const id = url.searchParams.get("share") || body.shareId;
        if (!share || !visible.includes(share) || share.id !== id)
          return denied();
        if (req.method() === "POST" && body.revision !== share.revision)
          return denied();
        if (path.endsWith("/annotations")) {
          comments.push({
            authorId: mine ? "alice" : "bob",
            content: body.content,
            createdAt: new Date().toISOString(),
          });
          share.revision++;
        }
        if (path.endsWith("/exports")) exports.push(id);
        return data({
          share,
          evidence: [{ kind: "status", target: alice.target }],
          annotations: comments,
          ...(path.endsWith("/exports")
            ? { report: "Reviewed incident: " + share.content }
            : {}),
        });
      }
      const item = visible.find((i) => path.includes(i.id));
      if (!item) return denied();
      if (req.method() === "GET") {
        if (path.endsWith("/export")) exports.push(item.id);
        return data(item);
      }
      if (!mine || body.revision !== item.revision) return denied();
      if (req.method() === "PATCH") {
        item.content = body.content;
        item.revision++;
        return data(item);
      }
      if (req.method() === "DELETE") {
        items.splice(items.indexOf(item), 1);
        return data({ id: item.id });
      }
      return denied();
    });
  }
  try {
    await owner.goto("/ai");
    await button(owner, "Optional features").click();
    const mem = button(owner, "Memory");
    await mem.focus();
    await owner.keyboard.press("Enter");
    await owner.getByRole("button", { name: /Ingress uses port 80/ }).click();
    await button(owner, "Edit").click();
    await owner
      .getByRole("textbox", { name: "Content", exact: true })
      .fill("Ingress uses port 443");
    await button(owner, "Save changes").click();
    await expect.poll(() => fact.content).toBe("Ingress uses port 443");
    await button(owner, "Export").click();
    await expect.poll(() => exports).toContain(fact.id);
    await button(owner, "Forget").click();
    await button(owner, "Confirm forget").click();
    await expect.poll(() => items.includes(fact)).toBe(false);
    await owner.goto("/ai");
    await owner
      .getByRole("textbox", { name: "Message", exact: true })
      .fill("Check the web pod");
    await button(owner, "Send").click();
    await button(owner, "Allow").click();
    await expect(owner.getByText("prior-user-canary")).toBeVisible();
    await button(owner, "Optional features").click();
    await button(owner, "Share investigation").click();
    await owner
      .getByRole("textbox", { name: "Reviewed summary" })
      .fill("Web pod restarted");
    await owner
      .getByRole("textbox", { name: "Groups", exact: true })
      .fill("oncall");
    await button(owner, "Send invitation").click();
    await expect.poll(() => share?.audience.groups).toEqual(["oncall"]);
    expect(invitationKey).toMatch(/^\d{13}\.[a-f0-9-]{36}$/);
    await viewer.goto("/ai");
    await button(viewer, "Optional features").click();
    await button(viewer, "Memory").click();
    await viewer.getByRole("button", { name: /Web pod restarted/ }).click();
    await viewer
      .getByRole("textbox", { name: "Comment", exact: true })
      .fill("Rollout confirmed");
    await button(viewer, "Post comment").click();
    await expect(
      viewer.getByText("Rollout confirmed", { exact: true }),
    ).toBeVisible();
    await button(viewer, "Review report").click();
    await button(viewer, "Export report").click();
    await expect.poll(() => exports).toContain(share?.id);
    const viewerCanApprove = async () =>
      (await viewer
        .getByRole("button", { name: /^(Allow|Approve|Execute)$/ })
        .count()) > 0;
    const hidden = viewer.getByText(
      /partial-evidence-canary|private-instruction-canary|prior-user-canary/,
    );
    const hiddenCanaryHits = await hidden.count();
    expect([hiddenCanaryHits, await viewerCanApprove()]).toEqual([0, false]);
    member = false;
    const before = viewerRequests;
    await viewer.evaluate(() =>
      document.dispatchEvent(new Event("visibilitychange")),
    );
    await expect.poll(() => viewerRequests).toBeGreaterThan(before);
    await expect(
      viewer.getByText(/Web pod restarted|Rollout confirmed/),
    ).toHaveCount(0);
    await expect(button(viewer, "Export report")).toHaveCount(0);
    await viewer.goto("/ai");
    await button(viewer, "Optional features").click();
    await button(viewer, "Memory").click();
    await viewer
      .getByRole("searchbox", { name: "Search memory" })
      .fill("personal");
    await viewer
      .getByRole("searchbox", { name: "Search memory" })
      .press("Enter");
    await expect.poll(() => forgedResult).toBe(true);
    await expect(
      viewer.getByText(/Regenerate using evidence you can access/),
    ).toBeVisible();
    await expect(
      viewer.getByRole("button", { name: /private-instruction-canary/ }),
    ).toHaveCount(0);
    await expect(button(viewer, "Use in temporary chat")).toHaveCount(0);
    await owner.goto("/ai");
    await button(owner, "Optional features").click();
    await button(owner, "Memory").click();
    await owner.getByRole("button", { name: /Web pod restarted/ }).click();
    await button(owner, "Revoke access").click();
    await button(owner, "Confirm revocation").click();
    await expect.poll(() => items.some((i) => i.id === share?.id)).toBe(false);
    expect(bob.writes).toEqual([]);
    expect([alice.unexpected, bob.unexpected, ...errors]).toEqual([
      [],
      [],
      [],
      [],
    ]);
  } finally {
    await ctx.close();
  }
});
