import { expect, test } from "@playwright/test";

// Browser contract with controlled responses. The separate two-kind test
// checks these authorization boundaries against actual API servers.
test.use({ storageState: { cookies: [], origins: [] } });

for (const width of [390, 820, 1366]) {
  test(`managed member changes target and loses assignments at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 900 });
    const targets = ["dev", "prod"].map((id) => ({
      id, generation: id + "-1", revision: 5, namespaces: ["payments"], status: "ready",
    }));
    let revoked = false;
    const unexpected: string[] = [];
    await page.route("**/api/v1/**", async (route) => {
      const request = route.request();
      const path = new URL(request.url()).pathname.slice("/api/v1/".length);
      const respond = (data: unknown) => route.fulfill({ json: { data } });
      if (path === "auth/refresh") return respond({ accessToken: "fixture" });
      if (path === "auth/me") {
        if (!request.headers().authorization) return route.fulfill({ status: 401, json: {} });
        return respond({ managedAccess: true, user: { username: "member", provider: "oidc", roles: ["user"] } });
      }
      if (path === "access/targets") return respond(revoked ? [] : targets);
      const target = targets.find((t) => path.startsWith("access/targets/" + t.id + "/"));
      if (target && request.method() === "GET" &&
          request.headers()["x-cluster-id"] === target.id &&
          request.headers()["x-cluster-generation"] === target.generation) {
        if (path.endsWith("/permissions")) {
          const rules = [{ resource: "deployments", group: "apps", subresource: "", verbs: ["list"] }];
          if (target.id === "dev") rules.push({ resource: "deployments", group: "apps", subresource: "scale", verbs: ["update"] });
          return respond({ ...target, namespace: "payments", rules, complete: true });
        }
        if (path.endsWith("/namespaces/payments/deployments")) {
          return respond({ items: [{ metadata: { namespace: "payments", name: target.id + "-app", uid: target.id, resourceVersion: "5" }, spec: { replicas: 1 } }] });
        }
      }
      unexpected.push(path);
      return route.fulfill({ status: 403, json: {} });
    });
    await page.goto("/settings/access");
    const button = (name: RegExp) => page.getByRole("button", { name });
    await expect(button(/^dev ready/)).toBeEnabled();
    await expect(button(/^Assignments$/)).toHaveCount(0);
    for (const id of ["dev","prod"]) {
      await button(new RegExp("^" + id + " ready")).click();
      await expect(page.getByText("dev-app")).toHaveCount(0);
      await expect(button(/Scale from/)).toHaveCount(0);
      await page.getByRole("combobox", {name:"Resource"}).selectOption("deployments");
      await page.getByRole("combobox", {name:"Namespace"}).selectOption("payments");
      await expect(page.getByText(id + "-app")).toBeVisible();
      await expect(button(/Scale from/)).toHaveCount(id === "dev" ? 1 : 0);
      if (id === "dev") await button(/Scale from/).click();
      else await expect(page.getByText(/Replicas for dev/)).toHaveCount(0);
    }
    revoked = true;
    await button(/Refresh assignments/).click();
    await expect(page.getByText(/No clusters assigned/)).toBeVisible();
    await expect(page.getByText("prod-app")).toHaveCount(0);
    await page.reload();
    await expect(page.getByText(/No clusters assigned/)).toBeVisible();
    await expect(button(/^Account$/)).toBeVisible();
    expect(unexpected).toEqual([]);
  });
}
