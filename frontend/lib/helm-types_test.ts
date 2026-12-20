import { expect, test } from "bun:test";
import { helmReleaseHref, helmStatusTone } from "./helm-types.ts";

test("helmStatusTone maps Helm statuses to status tones", () => {
  expect(helmStatusTone("deployed")).toBe("success");
  expect(helmStatusTone("failed")).toBe("error");
  for (const s of [
    "pending-install",
    "pending-upgrade",
    "pending-rollback",
    "uninstalling",
  ]) {
    expect(helmStatusTone(s), s).toBe("info");
  }
  for (const s of ["superseded", "unknown", ""]) {
    expect(helmStatusTone(s), s).toBe("neutral");
  }
});

test("helmReleaseHref encodes namespace and name", () => {
  expect(helmReleaseHref("kube-system", "a b")).toBe("/helm/kube-system/a%20b");
});
