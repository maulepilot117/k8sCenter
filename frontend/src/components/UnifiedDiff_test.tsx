import { afterAll, expect, test } from "bun:test";
import { body, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { UnifiedDiff } = await import("./UnifiedDiff.tsx");
afterAll(() => {});

test("added and removed lines get their tones; headers and context do not", () => {
  render(
    <UnifiedDiff
      diff={"--- a\n+++ b\n@@ -1 +1 @@\n-b\n+a\n same"}
      truncated={false}
    />,
  );
  expect(body().getByText("+a").className).toContain("text-success");
  expect(body().getByText("-b").className).toContain("text-danger");
  expect(body().getByText("@@ -1 +1 @@").className).toContain(
    "text-text-muted",
  );
  expect(body().getByText("+++ b").className).not.toContain("text-success");
  expect(body().getByText("--- a").className).not.toContain("text-danger");
  expect(body().queryByText("Diff cut at 1 MiB")).toBeNull();
});

test("an empty diff says No changes; truncated says so", () => {
  render(<UnifiedDiff diff="" truncated />);
  body().getByText("No changes");
  body().getByText("Diff cut at 1 MiB");
});

test("after the first hunk, --- and +++ lines are removed and added lines", () => {
  render(
    <UnifiedDiff
      diff={"--- a\n+++ b\n@@ -1,2 +1,2 @@\n----\n+++++\n same"}
      truncated={false}
    />,
  );
  expect(body().getByText("----").className).toContain("text-danger");
  expect(body().getByText("+++++").className).toContain("text-success");
  expect(body().getByText("--- a").className).not.toContain("text-danger");
});
