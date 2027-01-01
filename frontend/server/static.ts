import { createHash } from "node:crypto";
import {
  createReadStream,
  lstatSync,
  readdirSync,
  readFileSync,
  realpathSync,
  statSync,
} from "node:fs";
import type { IncomingMessage, ServerResponse } from "node:http";
import { extname, join, resolve, sep } from "node:path";
import { acceptedEncodings, hashedBundle } from "./asset-encoding.ts";

/**
 * Serves dist/client/ with path containment and cache headers equivalent to
 * Fresh's staticFiles() (R12, U5 step 3/4).
 *
 * The runtime image holds the compiled binary and bun.lock beside
 * dist/client/ (KTD6), so a containment slip here exposes them — hence the
 * belt-and-suspenders checks: reject the raw traversal signal before
 * normalising, resolve-and-prefix-check after normalising, and a realpath
 * check to defeat a symlink planted inside dist/client/ that points outside
 * it.
 */

const MIME_TYPES: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript",
  ".mjs": "text/javascript",
  ".css": "text/css",
  ".json": "application/json",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".gif": "image/gif",
  ".webp": "image/webp",
  ".avif": "image/avif",
  ".ico": "image/x-icon",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".ttf": "font/ttf",
  ".txt": "text/plain; charset=utf-8",
  ".map": "application/json",
  ".wasm": "application/wasm",
  ".xml": "application/xml",
};

export interface StaticResolution {
  status: 200 | 403 | 404;
  filePath?: string;
  immutable?: boolean;
  contentType?: string;
  size?: number;
}

/**
 * Memoised `realpathSync` for the client directory.
 *
 * Keyed by the input path so a test that points the handler at a temp
 * directory is not served another directory's cached answer.
 */
const realClientDirCache = new Map<string, string>();
function realClientDir(dir: string): string {
  const hit = realClientDirCache.get(dir);
  if (hit !== undefined) return hit;
  const resolvedReal = realpathSync(dir);
  realClientDirCache.set(dir, resolvedReal);
  return resolvedReal;
}

/**
 * Pure path-resolution + containment logic (no response I/O), so tests can
 * exercise it directly against a fixture directory.
 */
export function resolveStaticFile(
  clientDirAbs: string,
  rawUrlPath: string,
  sidecar = false,
): StaticResolution {
  const rawPath = (rawUrlPath ?? "/").split("?")[0] ?? "/";

  // Reject the raw traversal signal (and its backslash / %2e variants)
  // before any decoding or normalising touches the string — same posture
  // as the WS allowlist guard in ws-allowlist.ts.
  if (rawPath.includes("\\") || /\.\.|%2e/i.test(rawPath)) {
    return { status: 403 };
  }

  let decoded: string;
  try {
    decoded = decodeURIComponent(rawPath);
  } catch {
    return { status: 403 };
  }
  if (decoded.includes("\\") || decoded.includes("..")) {
    return { status: 403 };
  }

  const clientDirResolved = resolve(clientDirAbs);
  const target = resolve(join(clientDirResolved, decoded));
  if (
    target !== clientDirResolved &&
    !target.startsWith(clientDirResolved + sep)
  ) {
    return { status: 403 };
  }

  // A rollout can remove either file between requests. Only use the
  // metadata obtained during this resolution, never stat again outside
  // the error boundary. A compressed variant must itself be a regular file.
  let size: number;
  try {
    const stat = sidecar ? lstatSync(target) : statSync(target);
    if (!stat.isFile()) return { status: 404 };
    size = stat.size;
  } catch {
    return { status: 404 };
  }

  // Symlink-escape guard: the resolved path passed containment above, but a
  // symlink *inside* dist/client/ can still point outside it. realpath
  // follows symlinks; re-check containment against the followed path.
  let real: string;
  let clientDirReal: string;
  try {
    real = realpathSync(target);
    // The client directory's real path is fixed for the life of the process,
    // so it is resolved once and memoised rather than re-walked on every
    // static request. This sits on the per-navigation hot path: the built
    // site emits 200-odd hashed chunks and the chrome mounts eight islands.
    clientDirReal = realClientDir(clientDirResolved);
  } catch {
    return { status: 404 };
  }
  if (real !== clientDirReal && !real.startsWith(clientDirReal + sep)) {
    return { status: 403 };
  }

  const ext = extname(target);
  const contentType = MIME_TYPES[ext] ?? "application/octet-stream";

  // Build-hashed assets get a one-year immutable cache. Astro's
  // equivalent of Fresh's hashed `_fresh/js/<BUILD_ID>/` bucket is the
  // `_astro/` output directory — every filename in it already embeds a
  // content hash, so it is safe to cache forever.
  // Use the canonical URL target, so /./_astro/ and /_astro/ cannot
  // disagree about cache policy or whether a sidecar is public.
  const immutable =
    target.startsWith(join(clientDirResolved, "_astro") + sep) &&
    real.startsWith(join(clientDirReal, "_astro") + sep);

  return { status: 200, filePath: target, immutable, contentType, size };
}

export function cacheControlFor(immutable: boolean): string {
  return immutable
    ? "public, max-age=31536000, immutable"
    : "no-cache, no-store, max-age=0, must-revalidate";
}

interface AssetSnapshot {
  resolution: StaticResolution;
  identity: Buffer;
  gzip?: Buffer;
  br?: Buffer;
  etag?: string;
}

// Production ships one immutable dist tree per process. Capture the actual
// bytes, never a path that could later be replaced by a symlink. Bound
// memory and keep the regular containment checks for misses and aliases.
function snapshotBundles(root: string) {
  const snapshots = new Map<string, AssetSnapshot>();
  let remaining = 8 * 1024 * 1024;
  // The only public, unversioned asset eligible for revalidation. Bind
  // its validator to the bytes we serve, even across same-size deploys.
  const icon = resolveStaticFile(root, "/favicon.svg", true);
  if (icon.filePath && icon.size !== undefined && icon.size <= 64 * 1024) {
    try {
      const identity = readFileSync(icon.filePath);
      if (identity.length === icon.size) {
        const etag = `"${createHash("sha256").update(identity).digest("base64url")}"`;
        snapshots.set("/favicon.svg", { resolution: icon, identity, etag });
        remaining -= identity.length;
      }
    } catch {
      // Fall back to the ordinary no-store path.
    }
  }
  // Resolve the immutable directory once. Only direct regular children
  // with plain basenames qualify, including compressed siblings. All other
  // paths still take the full resolveStaticFile path on demand.
  let directory: string;
  let entries: string[];
  try {
    const client = realClientDir(resolve(root));
    directory = realpathSync(join(client, "_astro"));
    // A directory alias (even an internal one) must use the cache policy
    // of its canonical target. Leave it on the ordinary resolution path.
    if (directory !== join(client, "_astro")) return snapshots;
    entries = readdirSync(directory);
  } catch {
    return snapshots;
  }
  const present = new Set(entries);
  function regular(name: string): StaticResolution {
    // A directory entry only rules out absent sidecars. Still lstat every
    // candidate before reading so aliases never enter the immutable cache.
    if (!present.has(name)) return { status: 404 };
    const filePath = join(directory, name);
    try {
      const stat = lstatSync(filePath);
      if (stat.isFile())
        return {
          status: 200,
          filePath,
          immutable: true,
          size: stat.size,
          contentType: MIME_TYPES[extname(name)],
        };
    } catch {
      // Missing sidecars are optional. A missing bundle stays uncached.
    }
    return { status: 404 };
  }
  for (const name of entries) {
    if (
      !hashedBundle.test(name) ||
      name.includes("..") ||
      !/^[a-zA-Z0-9_.-]+$/.test(name)
    )
      continue;
    const key = "/_astro/" + name;
    const resolution = regular(name);
    if (
      !resolution.filePath ||
      resolution.size === undefined ||
      resolution.size > remaining
    )
      continue;
    const gzFile = regular(name + ".gz");
    const brFile = regular(name + ".br");
    const total = resolution.size + (gzFile.size ?? 0) + (brFile.size ?? 0);
    if (total > remaining) continue;
    try {
      const identity = readFileSync(resolution.filePath);
      const gzip = gzFile.filePath ? readFileSync(gzFile.filePath) : undefined;
      const br = brFile.filePath ? readFileSync(brFile.filePath) : undefined;
      if (
        identity.length !== resolution.size ||
        gzip?.length !== gzFile.size ||
        br?.length !== brFile.size
      )
        continue;
      snapshots.set(key, { resolution, identity, gzip, br });
      remaining -= total;
    } catch {
      // A missing or unreadable file still takes the ordinary path.
    }
  }
  return snapshots;
}

/**
 * Returns a request handler that serves dist/client/ for GET/HEAD requests
 * whose path resolves to a real file under it. Returns a boolean from the
 * handler: true means "handled, stop here"; false means "not a static
 * asset, fall through to Astro" — which is what happens for "/" (Astro's
 * SSR route) and for any not-found path, so Astro's own 404 page renders
 * rather than a bare-text one.
 */
export function createStaticHandler(
  clientDirAbs: string,
  immutableImage = false,
) {
  const bundles = immutableImage ? snapshotBundles(clientDirAbs) : undefined;
  return function serveStatic(
    req: IncomingMessage,
    res: ServerResponse,
  ): boolean {
    const urlPath = req.url ?? "/";
    if (urlPath === "/" || urlPath.startsWith("/?")) {
      return false;
    }

    const cached = bundles?.get(urlPath.split("?")[0]);
    let content = cached?.identity;
    const resolved =
      cached?.resolution ?? resolveStaticFile(clientDirAbs, urlPath);

    if (resolved.status === 404) {
      return false;
    }
    if (resolved.status === 403) {
      res.statusCode = 403;
      res.end("Forbidden");
      return true;
    }

    if (req.method !== "GET" && req.method !== "HEAD") {
      res.statusCode = 405;
      res.end("Method Not Allowed");
      return true;
    }

    let filePath = resolved.filePath as string;
    let size = resolved.size;
    if (
      /\.(gz|br)$/i.test(filePath) &&
      hashedBundle.test(filePath.slice(0, -3)) &&
      filePath.startsWith(join(resolve(clientDirAbs), "_astro") + sep)
    ) {
      res.statusCode = 404;
      res.end();
      return true;
    }
    if (resolved.immutable && hashedBundle.test(filePath)) {
      res.setHeader("Vary", "Accept-Encoding");
      const { variants, allowIdentity } = acceptedEncodings(
        req.headers?.["accept-encoding"],
      );
      let compressed = false;
      for (const encoding of variants) {
        if (cached) {
          const bytes = cached[encoding];
          if (!bytes) continue;
          content = bytes;
          size = bytes.length;
        } else {
          // Apply the same containment and regular-file checks to each sibling.
          const suffix = encoding === "br" ? ".br" : ".gz";
          const variant = resolveStaticFile(
            clientDirAbs,
            urlPath.split("?")[0] + suffix,
            true,
          );
          if (variant.status !== 200 || variant.filePath !== filePath + suffix)
            continue;
          filePath = variant.filePath;
          size = variant.size;
        }
        compressed = true;
        res.setHeader("Content-Encoding", encoding);
        break;
      }
      if (!compressed && !allowIdentity) {
        res.statusCode = 406;
        res.setHeader("Cache-Control", "no-store");
        res.end();
        return true;
      }
    }
    res.setHeader("Content-Type", resolved.contentType as string);
    if (cached?.etag) {
      res.setHeader("Cache-Control", "public, no-cache, must-revalidate");
      res.setHeader("ETag", cached.etag);
      const tags = req.headers?.["if-none-match"];
      if (
        tags?.trim() === "*" ||
        tags
          ?.split(",")
          .some((tag) => tag.trim().replace(/^W\//, "") === cached.etag)
      ) {
        res.statusCode = 304;
        res.end();
        return true;
      }
    } else {
      res.setHeader(
        "Cache-Control",
        cacheControlFor(Boolean(resolved.immutable)),
      );
    }
    res.setHeader("Content-Length", String(size));
    res.statusCode = 200;

    if (req.method === "HEAD") {
      res.end();
      return true;
    }

    if (content) {
      res.end(content);
      return true;
    }

    // An 'error' listener is not optional here. The status line is already
    // written, so a read failure after this point (EACCES, EMFILE, a file
    // unlinked between statSync and open) has nowhere to be reported -- and
    // an unhandled stream 'error' is an uncaughtException on a non-request
    // stack, which ends the process for every user. Mirrors the rule this
    // repo already applies to background goroutines on the backend.
    const stream = createReadStream(filePath);
    stream.on("error", (err) => {
      console.error("[static] read failed after headers were sent:", err);
      res.destroy();
    });
    stream.pipe(res);
    return true;
  };
}
