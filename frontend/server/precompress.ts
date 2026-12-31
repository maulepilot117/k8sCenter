import { readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { gzipSync } from "node:zlib";
import { hashedBundle } from "./asset-encoding.ts";

// Called once on Astro's fresh output. Fail on collisions instead of
// following or overwriting a pre-existing sidecar.
export function precompress(dir: string) {
  for (const file of readdirSync(dir, { withFileTypes: true })) {
    if (!file.isFile() || !hashedBundle.test(file.name)) continue;
    const path = join(dir, file.name);
    const bytes = readFileSync(path);
    const compressed = gzipSync(bytes, { level: 9 });
    if (compressed.length < bytes.length) {
      writeFileSync(path + ".gz", compressed, { flag: "wx" });
    }
  }
}
if (import.meta.main)
  precompress(join(import.meta.dir, "../dist/client/_astro"));
