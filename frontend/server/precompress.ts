import { lstatSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";
import { hashedBundle } from "./asset-encoding.ts";

// Called once on Astro's fresh output. Fail on collisions instead of
// following or overwriting a pre-existing sidecar.
export function precompress(dir: string) {
  if (!lstatSync(dir).isDirectory())
    throw new Error("Expected a real asset directory");
  const entries = readdirSync(dir, { withFileTypes: true });
  // Even a bundle too small to compress must not inherit a stale variant.
  // Keep exclusive creation below for files appearing after this listing.
  for (const { name } of entries) {
    if (/\.(?:br|gz)$/i.test(name) && hashedBundle.test(name.slice(0, -3)))
      throw new Error("Unexpected compressed asset: " + name);
  }
  for (const file of entries) {
    if (!file.isFile() || !hashedBundle.test(file.name)) continue;
    const path = join(dir, file.name);
    const bytes = readFileSync(path);
    const compressed = gzipSync(bytes, { level: 9 });
    if (compressed.length < bytes.length) {
      writeFileSync(path + ".gz", compressed, { flag: "wx" });
    }
    const br = brotliCompressSync(bytes, {
      params: { [constants.BROTLI_PARAM_QUALITY]: 9 },
    });
    if (br.length < Math.min(bytes.length, compressed.length)) {
      writeFileSync(path + ".br", br, { flag: "wx" });
    }
  }
}
if (import.meta.main)
  precompress(join(import.meta.dir, "../dist/client/_astro"));
