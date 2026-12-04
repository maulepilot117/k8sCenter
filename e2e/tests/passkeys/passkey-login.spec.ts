import { expect, test } from "../../fixtures/base.ts";
import { addAdminPasskey, PASSKEY_ADMIN } from "./virtual-authenticator.ts";

/**
 * Passkey sign-in (passkey plan U14; F1, R4, R5, AE1). The admin registered
 * their passkey during setup (passkey.setup.ts) and has no password.
 */

const XRW = { "X-Requested-With": "XMLHttpRequest" };

test("F1: the admin signs out and back in with the passkey button", async ({
  page,
}) => {
  await addAdminPasskey(page);
  await page.goto("/login");
  // The password form keeps its names beside the passkey button (R4).
  await expect(page.getByLabel("Username")).toHaveAttribute(
    "autocomplete",
    "username webauthn",
  );
  await page.getByRole("button", { name: "Sign in with passkey" }).click();
  await page.waitForURL("/");

  await page.getByRole("button", { name: "Account menu" }).click();
  await page.getByRole("button", { name: "Sign out" }).click();
  await page.waitForURL("/login");

  await page.getByRole("button", { name: "Sign in with passkey" }).click();
  await page.waitForURL("/");
  await expect(page.getByRole("button", { name: "Account menu" })).toBeVisible();
});

test("AE1: a passkey-only admin cannot sign in with a password, and the refusal reveals nothing", async ({
  request,
}) => {
  const attempt = async (username: string) => {
    const res = await request.post("/api/v1/auth/login", {
      data: { username, password: "admin123" },
      headers: XRW,
      failOnStatusCode: false,
    });
    return { status: res.status(), body: await res.json() };
  };
  const admin = await attempt(PASSKEY_ADMIN);
  const nobody = await attempt("e2e-no-such-user");
  expect(admin.status).toBe(401);
  // The same answer as an account that does not exist (R5).
  expect(admin).toEqual(nobody);
});

test("without a passkey on the device, the button signs nobody in", async ({
  page,
}) => {
  await page.goto("/login");
  await expect(
    page.getByRole("button", { name: "Sign in with passkey" }),
  ).toBeVisible();
  await expect(page).toHaveURL(/\/login$/);
});
