import { expect, test as setup } from "@playwright/test";
import {
  addVirtualAuthenticator,
  PASSKEY_ADMIN,
  PASSKEY_ADMIN_STATE,
  saveAdminPasskey,
} from "./virtual-authenticator.ts";

/**
 * Covers F1's first half and R13: on an install with passkeys, the setup
 * wizard registers the first admin with a passkey instead of a password,
 * behind the setup token, and signs them in. The passkey and the session are
 * saved for the passkey specs.
 */
setup("the first admin registers a passkey during setup", async ({ page }) => {
  const authenticator = await addVirtualAuthenticator(page);
  await page.goto("/setup");
  await page.getByRole("button", { name: "Get Started" }).click();

  // The wizard's labels are not tied to their inputs; find each input by
  // the label text above it.
  const field = (label: string) =>
    page
      .locator("label", { hasText: label })
      .locator("xpath=..")
      .locator("input");

  // The passkey path replaces the password fields.
  await expect(page.getByText("Passkey Name")).toBeVisible();
  await expect(field("Confirm Password")).toHaveCount(0);

  await field("Username").fill(PASSKEY_ADMIN);
  await field("Passkey Name").fill("Setup laptop");
  await field("Setup Token").fill("e2e-setup-token");
  await page
    .getByRole("button", { name: "Create Account with Passkey" })
    .click();

  // Signed in: the wizard moves on to the optional monitoring step.
  await expect(page.getByText("Monitoring (Optional)")).toBeVisible();

  const creds = await authenticator.credentials();
  expect(creds).toHaveLength(1);
  expect(creds[0].isResidentCredential).toBe(true);
  saveAdminPasskey(creds);
  await page.context().storageState({ path: PASSKEY_ADMIN_STATE });
});
