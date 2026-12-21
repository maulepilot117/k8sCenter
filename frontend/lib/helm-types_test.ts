import { expect, test } from "bun:test";
import {
  helmReleaseHref,
  helmStatusExplanation,
  helmStatusTone,
  helmUnreachableLabel,
} from "./helm-types.ts";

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

test("helmStatusExplanation names the unreachable source and an unchecked release", () => {
  expect(helmStatusExplanation("unreachable", "repo")).toBe(
    "Repository unreachable.",
  );
  expect(helmStatusExplanation("unreachable", "artifacthub")).toBe(
    "Artifact Hub unreachable.",
  );
  expect(helmStatusExplanation("unreachable")).toBe(
    "Artifact Hub unreachable.",
  );
  expect(helmStatusExplanation("pending")).toBe("Not checked yet.");
});

test("helmReleaseHref names a remote cluster", () => {
  expect(helmReleaseHref("a", "web", "c-remote")).toBe(
    "/helm/a/web?cluster=c-remote",
  );
  expect(helmReleaseHref("a", "web", "local")).toBe("/helm/a/web");
  expect(helmReleaseHref("a", "web", "")).toBe("/helm/a/web");
});

test("helmUnreachableLabel names the repository for every kind but artifacthub", () => {
  expect(helmUnreachableLabel("repository")).toBe("Repository unreachable");
  expect(helmUnreachableLabel("oci")).toBe("Repository unreachable");
  expect(helmUnreachableLabel("artifacthub")).toBe("Artifact Hub unreachable");
});
