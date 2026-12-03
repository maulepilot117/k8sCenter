import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: AuthSettings } = await import("./AuthSettings.tsx");

interface Call {
  method: string;
  url: string;
  body?: Record<string, unknown>;
}
let calls: Call[] = [];
let providers: unknown[] = [];
let failProviders = false;
let testFails: string | null = null;

beforeEach(() => {
  calls = [];
  failProviders = false;
  testFails = null;
  providers = [
    { id: "local", type: "local", displayName: "Local" },
    { id: "corp", type: "oidc", displayName: "Corp SSO" },
    { id: "dir", type: "ldap", displayName: "Directory" },
  ];
  setAccessToken("t");
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    calls.push({
      method: init?.method ?? "GET",
      url,
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    });
    if (url.includes("/settings/auth/test-")) {
      return testFails
        ? new Response(
            JSON.stringify({ error: { code: 502, message: testFails } }),
            { status: 502, headers: { "Content-Type": "application/json" } },
          )
        : json({});
    }
    if (failProviders) return new Response("x", { status: 500 });
    return json(providers);
  }) as unknown as typeof globalThis.fetch;
});
afterEach(() => {
  globalThis.fetch = bunFetch;
});
afterAll(() => {
  globalThis.fetch = bunFetch;
});

function type(el: Element, value: string) {
  fireEvent.input(el, { target: { value } });
}
function input(label: string) {
  return body().getByLabelText(label) as HTMLInputElement;
}
async function renderLoaded() {
  render(<AuthSettings />);
  await settle();
}
const button = (name: string) => body().getByRole("button", { name });
async function click(el: Element) {
  await act(async () => {
    fireEvent.click(el);
  });
  await settle();
}

test("the providers tab lists each provider with its type badge", async () => {
  await renderLoaded();
  expect(calls[0].url).toContain("/v1/auth/providers");
  body().getByText("Local");
  body().getByText("Corp SSO");
  body().getByText("oidc · corp");
  body().getByText("LOCAL");
  body().getByText("OIDC", { selector: "span" });
  body().getByText("LDAP", { selector: "span" });
});

test("no providers shows the empty message", async () => {
  providers = [];
  await renderLoaded();
  body().getByText("No providers configured.");
});

test("a failed provider load fails silently and shows the empty list", async () => {
  failProviders = true;
  await renderLoaded();
  body().getByText("Configured Providers");
  body().getByText("No providers configured.");
});

test("the OIDC test needs an issuer, sends it and reports success", async () => {
  await renderLoaded();
  fireEvent.click(button("OIDC"));
  body().getByText("OIDC Provider Configuration");
  await click(button("Test Discovery"));
  expect(calls.some((c) => c.url.includes("test-oidc"))).toBe(false);

  type(input("Test Issuer URL"), "https://issuer.example");
  await click(button("Test Discovery"));
  const call = calls.find((c) => c.url.endsWith("/settings/auth/test-oidc"));
  expect(call?.method).toBe("POST");
  expect(call?.body).toEqual({ issuerURL: "https://issuer.example" });
  body().getByText("OIDC discovery successful");
});

test("the OIDC test reports a failure", async () => {
  testFails = "unreachable";
  await renderLoaded();
  fireEvent.click(button("OIDC"));
  type(input("Test Issuer URL"), "https://issuer.example");
  await click(button("Test Discovery"));
  body().getByText("OIDC test failed: API error 502: unreachable");
});

test("the LDAP test needs both fields and sends them", async () => {
  await renderLoaded();
  fireEvent.click(button("LDAP"));
  type(input("Test LDAP URL"), "ldaps://ldap.example:636");
  await click(button("Test Connection"));
  expect(calls.some((c) => c.url.includes("test-ldap"))).toBe(false);

  type(input("Test Bind DN"), "cn=ro,dc=example");
  await click(button("Test Connection"));
  const call = calls.find((c) => c.url.endsWith("/settings/auth/test-ldap"));
  expect(call?.body).toEqual({
    url: "ldaps://ldap.example:636",
    bindDN: "cn=ro,dc=example",
  });
  body().getByText("LDAP connection successful");
});

test("switching tabs clears the result and keeps the typed test values", async () => {
  await renderLoaded();
  fireEvent.click(button("OIDC"));
  type(input("Test Issuer URL"), "https://issuer.example");
  await click(button("Test Discovery"));
  body().getByText("OIDC discovery successful");
  fireEvent.click(button("LDAP"));
  expect(body().queryByText("OIDC discovery successful")).toBeNull();
  fireEvent.click(button("OIDC"));
  expect(body().queryByText("OIDC discovery successful")).toBeNull();
  expect(input("Test Issuer URL").value).toBe("https://issuer.example");
});

// ------------------------------------- require-passkeys policy (passkey plan U16)

interface PolicyWorld {
  available?: boolean;
  required?: boolean;
  failSettings?: boolean;
  refuse?: string;
}

/** A fetch for the policy card: providers with passkey availability, and
 * GET/PUT /v1/settings holding requirePasskeys. */
function policyFetch(world: PolicyWorld = {}) {
  let required = world.required ?? false;
  const reply = (payload: unknown, status = 200) =>
    new Response(JSON.stringify(payload), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    calls.push({
      method,
      url,
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    });
    if (url.endsWith("/v1/auth/providers")) {
      return reply({
        data: providers,
        metadata: { passkeysAvailable: world.available ?? true },
      });
    }
    if (url.endsWith("/v1/settings")) {
      if (method === "PUT") {
        if (world.refuse) {
          return reply({ error: { code: 400, message: world.refuse } }, 400);
        }
        required = JSON.parse(String(init?.body)).requirePasskeys;
        return reply({ data: { requirePasskeys: required } });
      }
      if (world.failSettings) {
        return reply({ error: { code: 500, message: "down" } }, 500);
      }
      return reply({ data: { requirePasskeys: required } });
    }
    return reply({ data: {} });
  }) as unknown as typeof globalThis.fetch;
}

const policy = () =>
  body().queryByLabelText(
    "Require passkeys for local accounts",
  ) as HTMLInputElement | null;
const puts = () => calls.filter((c) => c.method === "PUT");

test("turning the policy on asks first, then saves it", async () => {
  policyFetch();
  await renderLoaded();
  expect(policy()?.checked).toBe(false);
  await click(policy() as HTMLInputElement);
  body().getByText(/yours included/);
  expect(puts()).toHaveLength(0);
  await click(button("Require passkeys"));
  expect(puts().map((c) => [c.url, c.body])).toEqual([
    ["/api/v1/settings", { requirePasskeys: true }],
  ]);
  expect(policy()?.checked).toBe(true);
  expect(body().queryByText(/yours included/)).toBeNull();
});

test("cancelling the confirm leaves the policy off", async () => {
  policyFetch();
  await renderLoaded();
  await click(policy() as HTMLInputElement);
  await click(button("Cancel"));
  expect(puts()).toHaveLength(0);
  expect(policy()?.checked).toBe(false);
});

test("turning the policy off saves at once", async () => {
  policyFetch({ required: true });
  await renderLoaded();
  expect(policy()?.checked).toBe(true);
  await click(policy() as HTMLInputElement);
  expect(puts().map((c) => c.body)).toEqual([{ requirePasskeys: false }]);
  expect(policy()?.checked).toBe(false);
});

test("AE4: with passkeys unavailable there is no switch, only the reason", async () => {
  policyFetch({ available: false });
  await renderLoaded();
  body().getByText(/Passkeys are not configured on this installation/);
  expect(policy()).toBeNull();
});

test("a policy left on while passkeys are unavailable can be turned off", async () => {
  policyFetch({ available: false, required: true });
  await renderLoaded();
  body().getByText(/has no effect/);
  expect(policy()?.checked).toBe(true);
  await click(policy() as HTMLInputElement);
  expect(puts().map((c) => c.body)).toEqual([{ requirePasskeys: false }]);
  expect(policy()).toBeNull();
});

test("a refused change shows the server's reason and keeps the policy as it was", async () => {
  policyFetch({ required: true, refuse: "settings are read-only" });
  await renderLoaded();
  await click(policy() as HTMLInputElement);
  body().getByText("settings are read-only");
  expect(policy()?.checked).toBe(true);
});

test("a failed policy read shows an error and no switch", async () => {
  policyFetch({ failSettings: true });
  await renderLoaded();
  body().getByText("Could not read the require-passkeys policy.");
  expect(policy()).toBeNull();
});
