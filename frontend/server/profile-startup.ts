import { once } from "node:events";
import { createServer } from "node:http";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { createStaticHandler } from "./static.ts";

// Run from frontend/ after building. Keep instrumentation and its HTTP
// client out of the production launcher. Time the same disk import and
// immutable asset capture, then isolate a local listener and static read.
export async function profileStartup(root: string) {
  const entry = pathToFileURL(join(root, "dist/server/entry.mjs"));
  const start = performance.now();
  const { handler } = await import(entry.href);
  if (typeof handler !== "function") throw new Error("Missing Astro handler");
  const imported = performance.now();
  const serveStatic = createStaticHandler(join(root, "dist/client"), true);
  const captured = performance.now();
  const server = createServer((req, res) => {
    if (
      req.method === "GET" &&
      req.url === "/favicon.svg" &&
      serveStatic(req, res)
    )
      return;
    res.writeHead(404).end();
  });
  try {
    const ready = once(server, "listening");
    server.listen(0, "127.0.0.1");
    await ready;
    const listening = performance.now();
    const address = server.address();
    if (!address || typeof address === "string")
      throw new Error("Missing loopback port");
    const response = await fetch(
      `http://127.0.0.1:${address.port}/favicon.svg`,
      {
        redirect: "error",
        signal: AbortSignal.timeout(5000),
      },
    );
    const body = await response.arrayBuffer();
    if (
      response.status !== 200 ||
      !body.byteLength ||
      !response.headers.has("etag")
    )
      throw new Error("Expected a cached favicon");
    return {
      importMs: imported - start,
      assetsMs: captured - imported,
      listenerMs: listening - captured,
      firstReadMs: performance.now() - listening,
    };
  } finally {
    server.close();
  }
}

if (import.meta.main)
  console.log(JSON.stringify(await profileStartup(process.cwd())));
