import { expect, test } from "../../fixtures/base.ts";
import {
  addVirtualAuthenticator,
  signInWithPasskey,
} from "../passkeys/virtual-authenticator.ts";

/**
 * Passkeys with no deployment preset (E2E_PASSKEYS=settings): the backend
 * starts without auth.passkeys.rpid, so nothing works until an admin
 * confirms the hostname under Settings > Authentication. This is the path
 * every install without the Helm preset takes, end to end: the card's
 * prefill, the step-up the save needs, a passkey registered on the saved
 * hostname, and a sign-in with it.
 *
 * Saving a hostname turns passkeys on for the whole backend (new users get
 * no password, a first passkey removes the account's password), so this
 * spec runs in its own CI leg with its own database, never beside the
 * password-based suite.
 */

// One pass through a one-time install: the first attempt runs setup and the
// first passkey takes the password away, so a retry can only fail on that
// state, never show the original failure again.
test.describe.configure({ retries: 0 });

const ADMIN = "admin";
const PASSWORD = "admin123-settings";
const PASSKEY_NAME = "Settings laptop";

test("an admin saves the passkey hostname in Settings, then registers and signs in with a passkey", async ({
  page,
  request,
}) => {
  const init = await request.post("/api/v1/setup/init", {
    data: { username: ADMIN, password: PASSWORD, setupToken: "e2e-setup-token" },
    headers: { "X-Requested-With": "XMLHttpRequest" },
    failOnStatusCode: false,
  });
  expect(init.ok()).toBe(true);

  await page.goto("/login");
  await page.getByLabel("Username").fill(ADMIN);
  await page.getByLabel("Password").fill(PASSWORD);
  // The dashboard refreshes its session as it loads, and a refresh cookie
  // works once: leaving before the answer arrives would sign the page out.
  const refreshed = page.waitForResponse(
    (res) => res.url().endsWith("/api/v1/auth/refresh") && res.ok(),
  );
  await page.getByRole("button", { name: /sign in/i }).click();
  await page.waitForURL("/");
  await refreshed;

  // Until a hostname is saved, the account page says where to set it up.
  await page.goto("/account");
  await expect(page.getByText(/Passkeys are not set up yet/)).toBeVisible();

  // The card is open for editing and prefilled from this page's address:
  // localhost is allowed over plain HTTP, so nothing is moved to https.
  await page.goto("/settings/auth");
  const origin = new URL(page.url()).origin;
  await expect(page.getByLabel("Hostname")).toHaveValue("localhost");
  await expect(page.getByLabel("Addresses")).toHaveValue(origin);

  // Saving needs a step-up; the password account confirms with its password
  // and the save goes through.
  await page.getByRole("button", { name: "Save hostname" }).click();
  const stepUp = page.getByRole("dialog", { name: "Confirm it's you" });
  await stepUp.getByLabel("Password").fill(PASSWORD);
  await stepUp.getByRole("button", { name: "Confirm" }).click();
  await expect(page.getByText(/Passkeys are bound to/)).toContainText(
    `localhost, used from ${origin}`,
  );

  // A passkey registered now is bound to the saved hostname. The step-up
  // window from the save covers the add.
  const authenticator = await addVirtualAuthenticator(page);
  await page.goto("/account");
  await page.getByLabel("Passkey name").fill(PASSKEY_NAME);
  await page.getByRole("button", { name: "Add passkey" }).click();
  // The account has a password: its first passkey replaces it, after asking.
  await page
    .getByRole("dialog", { name: "Switch to passkeys" })
    .getByRole("button", { name: "Continue" })
    .click();
  await expect(
    page.getByRole("button", { name: `Remove ${PASSKEY_NAME}` }),
  ).toBeVisible();
  const creds = await authenticator.credentials();
  expect(creds).toHaveLength(1);
  expect(creds[0].rpId).toBe("localhost");

  // Signed out, the admin signs in with that passkey; the first passkey took
  // the account's password away.
  await page.context().clearCookies();
  const token = await signInWithPasskey(page);
  const passwordLogin = await page.request.post("/api/v1/auth/login", {
    data: { username: ADMIN, password: PASSWORD },
    headers: { "X-Requested-With": "XMLHttpRequest" },
    failOnStatusCode: false,
  });
  expect(passwordLogin.ok()).toBe(false);

  // The hostname in force is the saved one, not a preset.
  const view = await page.request.get("/api/v1/settings/passkeys", {
    headers: {
      Authorization: `Bearer ${token}`,
      "X-Requested-With": "XMLHttpRequest",
    },
  });
  expect(view.ok()).toBe(true);
  expect((await view.json()).data).toEqual({
    rpId: "localhost",
    origins: [origin],
    preset: false,
    configured: true,
  });
});
