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
import {
  brotliCompressSync,
  brotliDecompressSync,
  gunzipSync,
  gzipSync,
} from "node:zlib";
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

test("build produces lossless sidecars only for hashed JS and CSS", async () => {
  const { precompress } = await import("./precompress.ts");
  precompress(assets);
  for (const file of [name, "test.aB-12_34.css"]) {
    expect(
      gunzipSync(readFileSync(join(assets, file + ".gz"))).toString(),
    ).toBe(code);
  }
  for (const file of ["plain.js", "test.ABCDefgh.html"]) {
    expect(existsSync(join(assets, file + ".gz"))).toBe(false);
    expect(existsSync(join(assets, file + ".br"))).toBe(false);
  }
  expect(
    brotliDecompressSync(readFileSync(join(assets, name + ".br"))).toString(),
  ).toBe(code);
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
    symlinkSync(join(dir, "outside"), join(assets, file + ".br"));
  } catch (e) {
    if ((e as NodeJS.ErrnoException).code === "EPERM") {
      console.warn("symlink creation unavailable");
      return;
    }
    throw e;
  }
  expect(head("gzip,br", "/_astro/" + file).encoding).toBeUndefined();
  const res = { statusCode: 0, end() {}, setHeader() {} };
  createStaticHandler(root, true)(
    {
      url: "/_astro/" + file,
      method: "HEAD",
      headers: { "accept-encoding": "br,gzip,identity;q=0" },
    } as never,
    res as never,
  );
  expect(res.statusCode).toBe(406);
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
  expect(head("gzip;q=1, gzip;q=0, br;q=0, *;q=1").encoding).toBeUndefined();
  expect(head("gzip ; q = 0.9,identity;q=0.1").encoding).toBe("gzip");
});

test("immutable image stores validated bytes and never exposes a compressed sibling", () => {
  const file = "cached.abcdefgh.js";
  writeFileSync(join(assets, file), code);
  writeFileSync(join(assets, file + ".gz"), gzipSync(code));
  writeFileSync(join(assets, file + ".br"), brotliCompressSync(code));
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
  expect(get("", "gzip,br")).toBe(true);
  expect(brotliDecompressSync(result.body as Buffer).toString()).toBe(code);
  expect(get(".br", "br")).toBe(true);
  expect(result.statusCode).toBe(404);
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

test("negotiates Brotli, gzip and identity by quality without exposing siblings", () => {
  const file = "rank.ABCd_987.js";
  const url = "/_astro/" + file;
  writeFileSync(join(assets, file), code);
  writeFileSync(join(assets, file + ".br"), brotliCompressSync(code));
  writeFileSync(join(assets, file + ".gz"), gzipSync(code));
  for (const accept of [
    "gzip, br",
    "*",
    "Br;q=0.8,gzip;q=0.2",
    "gzip;q=0,*;q=1",
  ])
    expect(head(accept, url).encoding).toBe("br");
  for (const accept of [
    "br;q=0,gzip",
    "br;q=0.2,gzip;q=0.8",
    "br,br;q=0,*;q=1",
  ])
    expect(head(accept, url).encoding).toBe("gzip");
  expect(head("br;q=0.5,identity", url).encoding).toBeUndefined();
  expect(head("br;q=bad,*;q=0", url).status).toBe(406);
  expect(head("br", "/./_astro/" + file + ".br").status).toBe(404);
  rmSync(join(assets, file + ".br"));
  expect(head("gzip,br", url).encoding).toBe("gzip");
  expect(head("br,identity;q=0", url).status).toBe(406);
});

test("build rejects stale siblings even when compression would be skipped", async () => {
  const { precompress } = await import("./precompress.ts");
  for (const suffix of [".br", ".gz"]) {
    const fixture = mkdtempSync(join(dir, "stale-"));
    const asset = join(fixture, name);
    writeFileSync(asset, "x");
    writeFileSync(asset + suffix, "old");
    expect(() => precompress(fixture)).toThrow();
    expect(readFileSync(asset + suffix, "utf8")).toBe("old");
  }
});
