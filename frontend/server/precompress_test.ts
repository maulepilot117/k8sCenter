import { afterAll, beforeAll, expect, test } from "bun:test";
import {
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { gunzipSync, gzipSync } from "node:zlib";
import { createStaticHandler } from "./static.ts";

const dir = mkdtempSync(join(tmpdir(), "assets-"));
const root = join(dir, "client");
const assets = join(root, "_astro");
const code = "const value = 'hello';\n".repeat(150);
const name = "module.ABCd_987.js";

beforeAll(() => {
  mkdirSync(assets, { recursive: true });
  for (const file of [
    name,
    "test.aB-12_34.css",
    "plain.js",
    "test.ABCDefgh.html",
  ])
    writeFileSync(join(assets, file), code);
  writeFileSync(join(root, name), code);
});
afterAll(() => rmSync(dir, { force: true, recursive: true }));

function head(accept: string, url = "/_astro/" + name + "?v=1") {
  const headers = new Map<string, string>();
  const res = {
    statusCode: 0,
    setHeader: (key: string, value: string) => headers.set(key, value),
    end: () => {},
  };
  createStaticHandler(root)(
    { method: "HEAD", url, headers: { "accept-encoding": accept } } as never,
    res as never,
  );
  return {
    status: res.statusCode,
    headers,
    encoding: headers.get("Content-Encoding"),
  };
}

test("negotiates gzip only for immutable assets and rejects unavailable encodings", () => {
  const gzip = join(assets, name + ".gz");

  writeFileSync(gzip, gzipSync(code));
  const compressed = head("br, GZip");
  expect(compressed.encoding).toBe("gzip");
  expect(compressed.headers.get("Vary")).toBe("Accept-Encoding");
  expect(compressed.headers.get("Content-Type")).toBe("text/javascript");
  expect(compressed.headers.get("Content-Length")).toBe(
    String(readFileSync(gzip).length),
  );
  expect(compressed.headers.get("Cache-Control")).toContain("immutable");
  expect(head("*;q=1").encoding).toBe("gzip");
  for (const a of [
    "gzip;q=0, *;q=1",
    "br",
    "gzip;q=0.2, identity;q=0.8",
    "gzip;q=no",
    "",
  ]) {
    const plain = head(a);
    expect(plain.encoding).toBeUndefined();
    expect(plain.headers.get("Vary")).toBe("Accept-Encoding");
    expect(plain.headers.get("Content-Length")).toBe(String(code.length));
  }
  expect(head("identity;q=0, gzip;q=0").status).toBe(406);
  expect(head("*;q=0").status).toBe(406);
  expect(head("gzip", "/" + name).encoding).toBeUndefined();
  expect(head("gzip", "/_astro/" + name + ".gz").status).toBe(404);
  rmSync(gzip);
  expect(head("gzip").encoding).toBeUndefined();
  expect(head("gzip,identity;q=0").status).toBe(406);
});

test("build produces lossless gzip only for hashed JS and CSS", async () => {
  const { precompress } = await import("./precompress.ts");
  precompress(assets);
  for (const file of [name, "test.aB-12_34.css"]) {
    expect(
      gunzipSync(readFileSync(join(assets, file + ".gz"))).toString(),
    ).toBe(code);
  }
  for (const file of ["plain.js", "test.ABCDefgh.html"])
    expect(existsSync(join(assets, file + ".gz"))).toBe(false);
  expect(
    head("gzip", "/_astro/test.aB-12_34.css").headers.get("Content-Type"),
  ).toBe("text/css");
});

test("never follows an escaped compressed variant", () => {
  const file = "other.ABCd_987.js";
  writeFileSync(join(assets, file), code);
  writeFileSync(join(dir, "outside"), "private");
  try {
    symlinkSync(join(dir, "outside"), join(assets, file + ".gz"));
  } catch (e) {
    if ((e as NodeJS.ErrnoException).code === "EPERM") {
      console.warn("symlink creation unavailable");
      return;
    }
    throw e;
  }
  expect(head("gzip", "/_astro/" + file).encoding).toBeUndefined();
});

test("normalized asset aliases cannot serve the raw sidecar or skip negotiation", () => {
  const asset = "alias.BZa1cw8_.js";
  writeFileSync(join(assets, asset), code);
  writeFileSync(join(assets, asset + ".gz"), gzipSync(code));
  for (const prefix of ["/_astro/", "/./_astro/", "//_astro/"]) {
    expect(head("gzip", prefix + asset + ".gz").status).toBe(404);
    expect(head("gzip", prefix + asset).encoding).toBe("gzip");
  }
});

test("whitespace and duplicate quality values cannot override an explicit refusal", () => {
  expect(head("gzip;q=1, gzip;q=0, *;q=1").encoding).toBeUndefined();
  expect(head("gzip ; q = 0.9,identity;q=0.1").encoding).toBe("gzip");
});

test("immutable image stores validated bytes and never exposes a compressed sibling", () => {
  const file = "cached.abcdefgh.js";
  writeFileSync(join(assets, file), code);
  writeFileSync(join(assets, file + ".gz"), gzipSync(code));
  const serve = createStaticHandler(root, true);
  writeFileSync(join(assets, file), "later file");
  const result: {
    statusCode: number;
    body?: Buffer;
    end: (value?: Buffer) => void;
    setHeader: () => void;
  } = {
    statusCode: 0,
    end(value) {
      this.body = value;
    },
    setHeader() {},
  };
  const get = (suffix: string, accept: string) =>
    serve(
      {
        url: "/_astro/" + file + suffix,
        method: "GET",
        headers: { "accept-encoding": accept },
      } as never,
      result as never,
    );
  expect(get("?version=2", "identity")).toBe(true);
  expect(result.body?.toString()).toBe(code);
  expect(get("", "gzip")).toBe(true);
  expect(gunzipSync(result.body as Buffer).toString()).toBe(code);
  expect(get(".gz", "gzip")).toBe(true);
  expect(result.statusCode).toBe(404);
  expect(get("/../escape", "gzip")).toBe(true);
  expect(result.statusCode).toBe(403);
});

test("immutable discovery rejects an asset directory outside the client root", () => {
  const other = join(dir, "other");
  const client = join(dir, "alias-client");
  mkdirSync(other);
  mkdirSync(client);
  writeFileSync(join(other, "outside.abcdefgh.js"), code);
  symlinkSync(other, join(client, "_astro"), "junction");
  const serve = createStaticHandler(client, true);
  const res = { statusCode: 0, end() {}, setHeader() {} };
  serve(
    { url: "/_astro/outside.abcdefgh.js", method: "GET" } as never,
    res as never,
  );
  expect(res.statusCode).toBe(403);
});

test("an internal directory alias keeps its target's no-store policy", () => {
  const client = join(dir, "internal-client");
  const target = join(client, "mutable");
  mkdirSync(target, { recursive: true });
  writeFileSync(join(target, "app.abcdefgh.js"), code);
  writeFileSync(join(target, "app.abcdefgh.js.gz"), gzipSync(code));
  symlinkSync(target, join(client, "_astro"), "junction");
  const headers = new Headers();
  const res = { statusCode: 0, end() {}, setHeader: headers.set.bind(headers) };
  const serve = createStaticHandler(client, true);
  serve(
    { url: "/_astro/app.abcdefgh.js", method: "HEAD" } as never,
    res as never,
  );
  expect(res.statusCode).toBe(200);
  expect(headers.get("Cache-Control")).toContain("no-store");
  serve(
    { url: "/_astro/app.abcdefgh.js.gz", method: "HEAD" } as never,
    res as never,
  );
  expect(res.statusCode).toBe(404);
});
