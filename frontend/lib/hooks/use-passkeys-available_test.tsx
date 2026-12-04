import { afterEach, beforeEach, expect, test } from "bun:test";
import { render, settle, setupDom } from "@/src/test-utils/render.tsx";

/**
 * usePasskeysAvailable asks /auth/providers once, starts out still checking,
 * and keeps a failed check apart from a "no". With inThisBrowser it answers
 * no, without asking, in a browser that cannot use passkeys.
 */
setupDom({ browser: true });

const { passkeysAvailableFrom, usePasskeysAvailable } = await import(
  "./use-passkeys-available.ts"
);
const { ApiError, setAccessToken } = await import("@/lib/api.ts");

const realFetch = globalThis.fetch;
let urls: string[] = [];
let respond: () => Response;

const providers = (metadata: unknown) =>
  new Response(JSON.stringify({ data: [], metadata }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

beforeEach(() => {
  urls = [];
  setAccessToken("test-token");
  globalThis.fetch = (async (input: string | URL | Request) => {
    urls.push(String(input));
    return respond();
  }) as unknown as typeof fetch;
});

afterEach(() => {
  globalThis.fetch = realFetch;
  setAccessToken(null);
  for (const [target, key] of [
    [globalThis, "isSecureContext"],
    [globalThis, "PublicKeyCredential"],
    [navigator, "credentials"],
  ] as const) {
    delete (target as unknown as Record<string, unknown>)[key];
  }
});

function installWebAuthn() {
  Object.defineProperty(globalThis, "isSecureContext", {
    value: true,
    configurable: true,
  });
  Object.defineProperty(globalThis, "PublicKeyCredential", {
    value: () => {},
    configurable: true,
  });
  Object.defineProperty(navigator, "credentials", {
    value: { create: () => {}, get: () => {} },
    configurable: true,
  });
}

let latest: ReturnType<typeof usePasskeysAvailable> | null = null;
function Probe({ inThisBrowser }: { inThisBrowser?: boolean }) {
  latest = usePasskeysAvailable({ inThisBrowser });
  return <span>{String(latest.available)}</span>;
}

test("starts out checking, then says the install offers passkeys", async () => {
  respond = () => providers({ total: 0, passkeysAvailable: true });
  const view = render(<Probe />);
  expect(view.container.textContent).toBe("null");
  await settle();
  expect(latest).toEqual({ available: true, error: null });
  expect(urls).toEqual(["/api/v1/auth/providers"]);
});

test("an install without passkeys answers no", async () => {
  respond = () => providers({ total: 0, passkeysAvailable: false });
  render(<Probe />);
  await settle();
  expect(latest).toEqual({ available: false, error: null });
});

test("a failed check is not a no: it stays unknown and keeps the error", async () => {
  respond = () =>
    new Response(JSON.stringify({ error: { code: 503, message: "down" } }), {
      status: 503,
      headers: { "Content-Type": "application/json" },
    });
  render(<Probe />);
  await settle();
  expect(latest?.available).toBeNull();
  expect(latest?.error).toBeInstanceOf(ApiError);
});

test("inThisBrowser answers no without asking when the browser cannot use passkeys", async () => {
  respond = () => providers({ passkeysAvailable: true });
  render(<Probe inThisBrowser />);
  await settle();
  expect(latest).toEqual({ available: false, error: null });
  expect(urls).toEqual([]);
});

test("inThisBrowser asks the install when the browser can use passkeys", async () => {
  installWebAuthn();
  respond = () => providers({ passkeysAvailable: true });
  render(<Probe inThisBrowser />);
  await settle();
  expect(latest).toEqual({ available: true, error: null });
  expect(urls).toEqual(["/api/v1/auth/providers"]);
});

test("only a literal true in the metadata offers passkeys", () => {
  expect(passkeysAvailableFrom({ passkeysAvailable: true })).toBe(true);
  for (const metadata of [
    undefined,
    null,
    {},
    { passkeysAvailable: "true" },
    { passkeysAvailable: 1 },
    { passkeysAvailable: false },
  ]) {
    expect(passkeysAvailableFrom(metadata)).toBe(false);
  }
});
