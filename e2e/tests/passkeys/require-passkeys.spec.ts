import { expect, test } from "../../fixtures/base.ts";
import {
  bearerHeaders,
  deleteAccount,
  e2eName,
  waitOutRateLimit,
} from "../../helpers.ts";
import {
  addAdminPasskey,
  addVirtualAuthenticator,
  signInWithPasskey,
  stepUpWithPasskey,
} from "./virtual-authenticator.ts";

/**
 * The require-passkeys policy (passkey plan U16; R17, KTD14, AE5). With the
 * policy on, a local password user's sign-in gives an enroll-only session:
 * the enrollment page is the only page it opens, and registering a passkey
 * there upgrades it to a full session. The policy is global, so this spec
 * turns it off again whatever happens.
 */

test("AE5: with passkeys required, a password user opens nothing until they register one", async ({
  page,
  browser,
}) => {
  await addAdminPasskey(page);
  const token = await signInWithPasskey(page);
  await stepUpWithPasskey(page, token);
  const headers = bearerHeaders(token);
  const api = { request: page.request, headers };
  const setPolicy = (on: boolean) =>
    page.request.put("/api/v1/settings", {
      headers,
      data: { requirePasskeys: on },
    });

  // While passkeys are available a user is created without a password; the
  // admin then sets one, as for an account whose owner has not enrolled.
  const username = e2eName("req");
  const password = "e2e-req-password-1";
  const created = await page.request.post("/api/v1/users", {
    headers,
    data: { username, roles: ["viewer"] },
  });
  expect(created.status()).toBe(201);
  const user = (await created.json()).data;

  try {
    const set = await page.request.put(`/api/v1/users/${user.id}/password`, {
      headers,
      data: { password },
    });
    expect(set.ok()).toBe(true);

    expect((await setPolicy(true)).ok()).toBe(true);
    await page.goto("/settings/auth");
    await expect(
      page.getByLabel("Require passkeys for local accounts"),
    ).toBeChecked();

    // The user's own device: no session, its own authenticator.
    const device = await browser.newContext();
    try {
      const userPage = await device.newPage();
      const authenticator = await addVirtualAuthenticator(userPage);
      await userPage.goto("/login");
      // Password sign-in shares the per-IP 5-a-minute bucket with the
      // shard's other sign-ins and refreshes: wait out a 429 and retry, as
      // loginThroughUI does.
      const deadline = Date.now() + 130_000;
      for (let attempt = 1; ; attempt++) {
        await userPage.getByLabel("Username").fill(username);
        await userPage.getByLabel("Password").fill(password);
        const [res] = await Promise.all([
          userPage.waitForResponse(
            (r) =>
              r.request().method() === "POST" &&
              new URL(r.url()).pathname === "/api/v1/auth/login",
          ),
          userPage.getByRole("button", { name: "Sign in", exact: true }).click(),
        ]);
        if (res.status() !== 429) break;
        if (Date.now() > deadline) {
          throw new Error(`signing in: still rate limited after ${attempt} attempts`);
        }
        await waitOutRateLimit(userPage, res.headers(), attempt);
      }
      await userPage.waitForURL("/passkey-required");
      await expect(
        userPage.getByText("Your administrator requires a passkey"),
      ).toBeVisible();

      // Any other page sends the session back to enrollment.
      await userPage.goto("/workloads/pods");
      await userPage.waitForURL("/passkey-required");

      // Adding the first passkey asks for the password again (step-up).
      await userPage.getByLabel("Passkey name").fill("E2E required key");
      await userPage.getByRole("button", { name: "Add passkey" }).click();
      await userPage.getByRole("button", { name: "Continue" }).click();
      await userPage.getByLabel("Password").fill(password);
      await userPage.getByRole("button", { name: "Confirm" }).click();

      // A full session: the app opens.
      await userPage.waitForURL("/");
      await expect(
        userPage.getByRole("button", { name: "Account menu" }),
      ).toBeVisible();
      expect(await authenticator.credentials()).toHaveLength(1);
      await userPage.goto("/workloads/pods");
      await expect(userPage).toHaveURL(/\/workloads\/pods$/);
    } finally {
      await device.close();
    }
  } finally {
    expect((await setPolicy(false)).ok()).toBe(true);
    await deleteAccount(api, user.id, username);
  }
});
