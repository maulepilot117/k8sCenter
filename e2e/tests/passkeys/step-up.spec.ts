import { expect, test } from "../../fixtures/base.ts";
import { bearerHeaders, deleteResource, e2eName } from "../../helpers.ts";
import { addAdminPasskey, signInWithPasskey } from "./virtual-authenticator.ts";

/**
 * Step-up with a passkey (passkey plan U14; F4, R7). Revealing a Secret's
 * value is a guarded action: the step-up dialog offers the passkey, and the
 * reveal completes once it confirms.
 */

const NS = "e2e-test";

test("F4: revealing a Secret prompts for a passkey and completes", async ({
  page,
}) => {
  await addAdminPasskey(page);
  const token = await signInWithPasskey(page);
  const api = { request: page.request, headers: bearerHeaders(token) };

  const name = e2eName("pk-secret");
  const value = `e2e-${Math.random().toString(36).slice(2, 12)}`;
  const yaml = [
    "apiVersion: v1",
    "kind: Secret",
    "metadata:",
    `  name: ${name}`,
    `  namespace: ${NS}`,
    "  labels:",
    '    e2e: "true"',
    "stringData:",
    `  token: ${value}`,
  ].join("\n");
  const applied = await page.request.post("/api/v1/yaml/apply", {
    headers: { ...api.headers, "Content-Type": "text/yaml" },
    data: yaml,
  });
  expect(applied.ok()).toBe(true);

  try {
    await page.goto(`/config/secrets/${NS}/${name}`);
    await page.getByRole("button", { name: "Reveal token" }).click();

    const dialog = page.getByRole("dialog", { name: "Confirm it's you" });
    await expect(dialog.getByText("Confirm with your passkey.")).toBeVisible();
    await dialog.getByRole("button", { name: "Use passkey" }).click();

    await expect(dialog).toHaveCount(0);
    await expect(page.getByText(value)).toBeVisible();
    await expect(page.getByRole("button", { name: "Hide token" })).toBeVisible();
  } finally {
    await deleteResource(api, "secrets", NS, name);
  }
});
