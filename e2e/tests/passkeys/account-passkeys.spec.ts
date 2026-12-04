import { expect, test } from "../../fixtures/base.ts";
import {
  addAdminPasskey,
  signInWithPasskey,
  stepUpWithPasskey,
} from "./virtual-authenticator.ts";

/**
 * The account page's passkeys (passkey plan U14; R8, R9, AE2, AE10). The
 * admin registered "Setup laptop" during setup (passkey.setup.ts); this spec
 * adds a second passkey and removes it again, so the admin ends where it
 * started for the specs after it.
 */

const SETUP_PASSKEY = "Setup laptop";
const SECOND_PASSKEY = "E2E second key";

test("AE2, AE10: the last passkey cannot be removed, and removing one ends the account's other sessions", async ({
  page,
  browser,
}) => {
  const authenticator = await addAdminPasskey(page);
  const token = await signInWithPasskey(page);

  await page.goto("/account");
  // AE2: the only passkey cannot be removed.
  await expect(
    page.getByRole("button", { name: `Remove ${SETUP_PASSKEY}` }),
  ).toBeDisabled();
  await expect(
    page.getByText("Your last passkey cannot be removed. Add another one first."),
  ).toBeVisible();

  // Adding a passkey needs a step-up, and the server excludes the device's
  // existing passkey from the new one. Step up with that passkey first, then
  // take it off the virtual device so it can make a second one.
  await stepUpWithPasskey(page, token);
  const [setupCredential] = await authenticator.credentials();
  await authenticator.removeCredential(setupCredential.credentialId);

  await page.getByLabel("Passkey name").fill(SECOND_PASSKEY);
  await page.getByRole("button", { name: "Add passkey" }).click();
  const removeSecond = page.getByRole("button", {
    name: `Remove ${SECOND_PASSKEY}`,
  });
  await expect(removeSecond).toBeEnabled();
  // With two, either can go.
  await expect(
    page.getByRole("button", { name: `Remove ${SETUP_PASSKEY}` }),
  ).toBeEnabled();

  // Adding a passkey ends the account's other sessions, so the second one
  // signs in after the add: only the removal can end it.
  const other = await browser.newContext();
  try {
    const otherPage = await other.newPage();
    await addAdminPasskey(otherPage);
    await signInWithPasskey(otherPage);

    await removeSecond.click();
    await page
      .getByRole("dialog")
      .getByRole("button", { name: "Remove" })
      .click();
    await expect(removeSecond).toHaveCount(0);
    // This session carried on (KTD6).
    await expect(
      page.getByRole("button", { name: `Remove ${SETUP_PASSKEY}` }),
    ).toBeDisabled();

    // AE10: the other session ends on its next request. The page's own
    // background requests can get there first and send it to sign-in, which
    // aborts a reload already under way.
    await otherPage.reload().catch((err: Error) => {
      if (!/ERR_ABORTED|frame was detached/.test(err.message)) throw err;
    });
    await otherPage.waitForURL(/\/login/);
  } finally {
    await other.close();
  }
});
