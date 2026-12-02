import { expect, test } from "../../fixtures/base.ts";
import { bearerHeaders, deleteAccount, e2eName } from "../../helpers.ts";
import {
  addAdminPasskey,
  addVirtualAuthenticator,
  signInWithPasskey,
  stepUpWithPasskey,
} from "./virtual-authenticator.ts";

/**
 * Enrollment links (passkey plan U14; F2, R10, R11, AE1, AE3). While
 * passkeys are available, an admin creates a user without a password and
 * hands them a link; the user opens it on their own device and registers a
 * passkey there.
 */

const XRW = { "X-Requested-With": "XMLHttpRequest" };
const INVALID_LINK =
  "This enrollment link is invalid or has expired; ask an administrator for a new one.";

test("F2, AE3, AE1: a new user enrolls with the newest link, an older one is refused, and a password stops working", async ({
  page,
  browser,
}) => {
  await addAdminPasskey(page);
  const token = await signInWithPasskey(page);
  await stepUpWithPasskey(page, token);
  const api = { request: page.request, headers: bearerHeaders(token) };

  const username = e2eName("pk");
  const created = await page.request.post("/api/v1/users", {
    headers: api.headers,
    data: { username, roles: ["viewer"] },
  });
  expect(created.status()).toBe(201);
  const user = (await created.json()).data;
  const olderLink: string = user.enrollmentLink.url;

  try {
    // An account an admin gave a password before its owner enrolled: the
    // password signs in until the first passkey turns it off (AE1).
    const password = "e2e-pk-password-1";
    const set = await page.request.put(`/api/v1/users/${user.id}/password`, {
      headers: api.headers,
      data: { password },
    });
    expect(set.ok()).toBe(true);
    const signIn = () =>
      page.request.post("/api/v1/auth/login", {
        data: { username, password },
        headers: XRW,
        failOnStatusCode: false,
      });
    expect((await signIn()).status()).toBe(200);

    // A second link supersedes the first (AE3).
    const issued = await page.request.post(
      `/api/v1/users/${user.id}/enrollment-link`,
      { headers: api.headers },
    );
    expect(issued.status()).toBe(201);
    const newerLink: string = (await issued.json()).data.url;
    expect(newerLink).not.toBe(olderLink);

    // The user's own device: a fresh context with no session and its own
    // authenticator.
    const device = await browser.newContext();
    try {
      const userPage = await device.newPage();
      const authenticator = await addVirtualAuthenticator(userPage);

      await userPage.goto(olderLink);
      await expect(userPage.getByText(INVALID_LINK)).toBeVisible();

      await userPage.goto(newerLink);
      await userPage.getByLabel("Passkey name").fill("E2E phone");
      await userPage.getByRole("button", { name: "Create passkey" }).click();
      await userPage.waitForURL("/");
      await expect(
        userPage.getByRole("button", { name: "Account menu" }),
      ).toBeVisible();
      expect(await authenticator.credentials()).toHaveLength(1);

      // The link is used up.
      await userPage.goto(newerLink);
      await expect(userPage.getByText(INVALID_LINK)).toBeVisible();
    } finally {
      await device.close();
    }

    // The first passkey turned the password off (AE1).
    expect((await signIn()).status()).toBe(401);
  } finally {
    await deleteAccount(api, user.id, username);
  }
});
