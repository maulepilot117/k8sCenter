import { expect, test } from "bun:test";
import { rejects } from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { profileStartup } from "./profile-startup.ts";

test("startup probe requires a captured asset and times only the local read", async () => {
  const root = mkdtempSync(join(tmpdir(), "startup-profile-"));
  try {
    mkdirSync(join(root, "dist/server"), { recursive: true });
    mkdirSync(join(root, "dist/client"));
    writeFileSync(
      join(root, "dist/server/entry.mjs"),
      "export function handler() { throw new Error('unexpected SSR request') }",
    );
    await rejects(profileStartup(root), /Expected a cached favicon/);
    writeFileSync(join(root, "dist/client/favicon.svg"), "<svg/>");
    const timings = await profileStartup(root);
    for (const ms of Object.values(timings)) {
      expect(Number.isFinite(ms)).toBe(true);
      expect(ms).toBeGreaterThanOrEqual(0);
    }
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
