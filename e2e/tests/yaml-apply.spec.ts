import { test, expect } from "../fixtures/base.ts";
import { fillYamlEditor } from "../helpers.ts";

test.describe("Apply YAML", () => {
  test.beforeEach(async ({ page }) => {
    await page.goto("/tools/yaml-apply");
    await expect(
      page.getByRole("heading", { name: "Apply YAML" }),
    ).toBeVisible();
  });

  test("validates valid YAML", async ({ page }) => {
    const yaml = [
      "apiVersion: v1",
      "kind: ConfigMap",
      "metadata:",
      "  name: e2e-validate-test",
      "  namespace: default",
      "data:",
      "  key: value",
    ].join("\n");

    // fillYamlEditor waits until the editor holds exactly this text.
    await fillYamlEditor(page, yaml);

    // Click Validate — button should be enabled now (content != placeholder)
    const validateBtn = page.getByRole("button", { name: /validate/i });
    await expect(validateBtn).toBeEnabled();
    await validateBtn.click();

    // Wait for validation to complete (button text changes back from "Validating...")
    await expect(validateBtn).toBeEnabled({ timeout: 10_000 });
  });
});
