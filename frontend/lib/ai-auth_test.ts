import { afterEach, beforeEach, expect, test } from "bun:test";
import { api, apiPost, setAccessToken } from "./api.ts";
import { useAuth as authSignals } from "./auth.ts";
import { bytesToBase64url } from "./passkey.ts";
import { STEP_UP_REQUIRED, setStepUpHandler } from "./step-up.ts";

const originalFetch = globalThis.fetch;
const user = authSignals().user;
const alice = {
  id: "alice-東京",
  username: "alice",
  provider: "local",
  roles: [],
  kubernetesUsername: "alice",
  kubernetesGroups: [],
};
const bob = { ...alice, id: "bob", username: "bob" };
const path = "/v1/ai/me/connections";
const body = { credential: "alice-key-canary" };
const calls: { path: string; auth: string | null; body: unknown }[] = [];
const responses: (() => Response)[] = [];

function token(account = alice, version = 1) {
  const payload = JSON.stringify({
    sub: account.id,
    provider: account.provider,
    version,
  });
  return `eyJhbGciOiJIUzI1NiJ9.${bytesToBase64url(new TextEncoder().encode(payload))}.c2ln`;
}
function unauthorized() {
  return new Response("{}", { status: 401 });
}

beforeEach(() => {
  setAccessToken(token());
  user.value = alice;
  calls.length = responses.length = 0;
  globalThis.fetch = ((url: string, init?: RequestInit) => {
    calls.push({
      path: String(url),
      auth: new Headers(init?.headers).get("Authorization"),
      body: init?.body,
    });
    return Promise.resolve(
      responses.shift()?.() ?? Response.json({ data: {} }),
    );
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = originalFetch;
  setAccessToken(null);
  user.value = null;
  setStepUpHandler(null);
});

test("AI credentials never follow another account's refresh cookie", async () => {
  responses.push(unauthorized, () =>
    Response.json({ data: { accessToken: token(bob) } }),
  );
  await expect(apiPost(path, body)).rejects.toMatchObject({ status: 401 });
  expect(calls).toEqual([
    {
      path: `/api${path}`,
      auth: `Bearer ${token()}`,
      body: JSON.stringify(body),
    },
    { path: "/api/v1/auth/refresh", auth: null, body: undefined },
  ]);
});

test("AI retries preserve the body for a new token of the same account", async () => {
  responses.push(unauthorized, () =>
    Response.json({ data: { accessToken: token(alice, 2) } }),
  );
  await apiPost(path, body);
  expect(calls).toHaveLength(3);
  expect(calls[2]).toEqual({ ...calls[0], auth: `Bearer ${token(alice, 2)}` });
});

test("AI reads and writes reject a stale identity, changed provider, malformed token or missing account before fetch", async () => {
  for (const bearer of [
    null,
    "",
    "bad",
    "a.%%.b",
    "eyJhbGciOiJIUzI1NiJ9.bm90LWpzb24.c2ln",
    "e30.e30.c2ln",
    token(bob),
    token({ ...alice, provider: "ldap" }),
  ]) {
    setAccessToken(bearer);
    await expect(apiPost(path, body)).rejects.toMatchObject({ status: 401 });
    await expect(api("/v1/ai/admin/models")).rejects.toMatchObject({
      status: 401,
    });
  }
  setAccessToken(token());
  user.value = null;
  await expect(api(path)).rejects.toMatchObject({ status: 401 });
  expect(calls).toHaveLength(0);
});

test("AI rejects a token replaced while a request was in flight even if the displayed user also changed", async () => {
  responses.push(() => {
    setAccessToken(token(bob));
    user.value = bob;
    return unauthorized();
  });
  await expect(apiPost(path, body)).rejects.toMatchObject({ status: 401 });
  expect(calls).toHaveLength(1);
});

test("AI step-up retries recheck the displayed provider and account", async () => {
  responses.push(() =>
    Response.json(
      {
        error: {
          code: 428,
          reason: STEP_UP_REQUIRED,
          extra: { methods: ["password"], windowSeconds: 600 },
        },
      },
      { status: 428 },
    ),
  );
  let confirmations = 0;
  setStepUpHandler(async () => {
    confirmations++;
    setAccessToken(token({ ...alice, provider: "ldap" }));
    return "granted";
  });
  await expect(apiPost(path, body)).rejects.toMatchObject({ status: 401 });
  expect(confirmations).toBe(1);
  expect(calls).toHaveLength(1);
});
