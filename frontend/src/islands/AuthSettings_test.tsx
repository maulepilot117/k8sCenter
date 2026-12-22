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

test("the providers tab names each provider once", async () => {
  await renderLoaded();
  expect(calls[0].url).toContain("/v1/auth/providers");
  body().getByText("Local");
  body().getByText("Corp SSO");
  body().getByText("OIDC · corp");
  body().getByText("LDAP · dir");
  expect(body().queryByText(/local ·|^local$|^LOCAL$/)).toBeNull();
});

test("no providers shows the empty message", async () => {
  providers = [];
  await renderLoaded();
  body().getByText("No providers configured.");
});

test("a failed provider load says so, not that none are configured", async () => {
  failProviders = true;
  await renderLoaded();
  body().getByText("The sign-in providers could not be loaded.");
  expect(body().queryByText("No providers configured.")).toBeNull();
  failProviders = false;
  // Still failed until the retry answers: an empty list would be a claim.
  fireEvent.click(button("Retry"));
  expect(body().queryByText("No providers configured.")).toBeNull();
  await settle();
  body().getByText("Corp SSO");
});

test("the OIDC test needs an issuer, sends it and reports success", async () => {
  await renderLoaded();
  fireEvent.click(button("OIDC"));
  body().getByText("OIDC provider configuration");
  await click(button("Test discovery"));
  expect(calls.some((c) => c.url.includes("test-oidc"))).toBe(false);

  type(input("Test issuer URL"), "https://issuer.example");
  await click(button("Test discovery"));
  const call = calls.find((c) => c.url.endsWith("/settings/auth/test-oidc"));
  expect(call?.method).toBe("POST");
  expect(call?.body).toEqual({ issuerURL: "https://issuer.example" });
  body().getByText("OIDC discovery successful");
});

test("the OIDC test reports a failure", async () => {
  testFails = "unreachable";
  await renderLoaded();
  fireEvent.click(button("OIDC"));
  type(input("Test issuer URL"), "https://issuer.example");
  await click(button("Test discovery"));
  body().getByText("OIDC test failed: API error 502: unreachable");
});

test("the LDAP test needs all three fields and sends them", async () => {
  await renderLoaded();
  fireEvent.click(button("LDAP"));
  type(input("Test LDAP URL"), "ldaps://ldap.example:636");
  await click(button("Test connection"));
  expect(calls.some((c) => c.url.includes("test-ldap"))).toBe(false);

  type(input("Test bind DN"), "cn=ro,dc=example");
  await click(button("Test connection"));
  expect(calls.some((c) => c.url.includes("test-ldap"))).toBe(false);

  type(input("Test bind password"), "s3cret");
  await click(button("Test connection"));
  const call = calls.find((c) => c.url.endsWith("/settings/auth/test-ldap"));
  expect(call?.body).toEqual({
    url: "ldaps://ldap.example:636",
    bindDN: "cn=ro,dc=example",
    bindPassword: "s3cret",
  });
  body().getByText("LDAP connection successful");
});

test("switching tabs clears the result and keeps the typed test values", async () => {
  await renderLoaded();
  fireEvent.click(button("OIDC"));
  type(input("Test issuer URL"), "https://issuer.example");
  await click(button("Test discovery"));
  body().getByText("OIDC discovery successful");
  fireEvent.click(button("LDAP"));
  expect(body().queryByText("OIDC discovery successful")).toBeNull();
  fireEvent.click(button("OIDC"));
  expect(body().queryByText("OIDC discovery successful")).toBeNull();
  expect(input("Test issuer URL").value).toBe("https://issuer.example");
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
    if (url.endsWith("/v1/settings/passkeys")) {
      const configured = world.available ?? true;
      return reply({
        data: {
          rpId: configured ? "k8s.example.com" : "",
          origins: configured ? ["https://k8s.example.com"] : [],
          preset: false,
          configured,
        },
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
  body().getByText(/Passkeys are not set up yet, so they cannot be required/);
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

// ------------------------------------------------ passkey hostname (always on)

interface HostnameWorld {
  saved?: { rpId: string; origins: string[] };
  preset?: boolean;
  /** The first unconfirmed save would strand passkeys (409). */
  strand?: boolean;
  refuse?: string;
  failLoad?: boolean;
  /** The saved hostname fails validation: GET reports why until a save. */
  invalid?: string;
}

/** A fetch for the hostname card: GET/PUT /v1/settings/passkeys, and
 * providers whose passkey flag follows the saved hostname. */
function hostnameFetch(world: HostnameWorld = {}) {
  let saved = world.saved ?? null;
  let invalid = world.invalid;
  const reply = (payload: unknown, status = 200) =>
    new Response(JSON.stringify(payload), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  const view = () => ({
    rpId: saved?.rpId ?? "",
    origins: saved?.origins ?? [],
    preset: world.preset ?? false,
    configured: saved !== null && invalid === undefined,
    invalid,
  });
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    const sent = init?.body ? JSON.parse(String(init.body)) : undefined;
    calls.push({ method, url, body: sent });
    if (url.endsWith("/v1/auth/providers")) {
      return reply({
        data: providers,
        metadata: { passkeysAvailable: saved !== null },
      });
    }
    if (url.endsWith("/v1/settings/passkeys")) {
      if (method === "GET") {
        return world.failLoad
          ? reply({ error: { code: 503, message: "down" } }, 503)
          : reply({ data: view() });
      }
      if (world.refuse) {
        return reply({ error: { code: 400, message: world.refuse } }, 400);
      }
      // As the backend: saving from an address the list leaves out asks.
      if (
        sent.pageOrigin &&
        !sent.origins.includes(sent.pageOrigin) &&
        !sent.confirmOrigin
      ) {
        return reply(
          {
            error: {
              code: 409,
              message: `you are saving this from ${sent.pageOrigin}, which is not one of the addresses listed`,
              reason: "passkey_origin_unlisted",
              extra: { origin: sent.pageOrigin },
            },
          },
          409,
        );
      }
      if (world.strand && !sent.confirmStrand) {
        return reply(
          {
            error: {
              code: 409,
              message: "2 registered passkey(s) are bound to old.example.com",
              reason: "passkeys_would_strand",
              extra: { passkeys: 2, rpIds: ["old.example.com"] },
            },
          },
          409,
        );
      }
      saved = { rpId: sent.rpId, origins: sent.origins };
      invalid = undefined;
      return reply({ data: view() });
    }
    if (url.endsWith("/v1/settings")) {
      return reply({ data: { requirePasskeys: false } });
    }
    return reply({ data: {} });
  }) as unknown as typeof globalThis.fetch;
}

const hostnamePuts = () =>
  calls.filter(
    (c) => c.method === "PUT" && c.url.endsWith("/settings/passkeys"),
  );

test("with no hostname saved, the form is prefilled from this page's address and saving turns passkeys on", async () => {
  hostnameFetch();
  await renderLoaded();
  body().getByText(/Passkeys are on\. Confirm the hostname/);
  expect(input("Hostname").value).toBe("localhost");
  expect(
    (body().getByLabelText("Addresses") as HTMLTextAreaElement).value,
  ).toBe("http://localhost");
  // The policy cannot be required yet.
  body().getByText(/Passkeys are not set up yet, so they cannot be required/);

  await click(button("Save hostname"));
  expect(hostnamePuts().map((c) => c.body)).toEqual([
    {
      rpId: "localhost",
      origins: ["http://localhost"],
      pageOrigin: "http://localhost",
      confirmStrand: false,
      confirmOrigin: false,
    },
  ]);
  body().getByText(/Passkeys are bound to/);
  expect(body().queryByLabelText("Hostname")).toBeNull();
  // The policy card follows: passkeys now work.
  expect(policy()?.checked).toBe(false);
});

test("a saved hostname is shown and can be changed, asking first when passkeys would stop working", async () => {
  hostnameFetch({
    saved: { rpId: "old.example.com", origins: ["https://old.example.com"] },
    strand: true,
  });
  await renderLoaded();
  body().getByText("old.example.com");
  await click(button("Change"));
  body().getByText(/stop working on a new one/);
  expect(input("Hostname").value).toBe("old.example.com");

  type(input("Hostname"), "k8s.example.com");
  // Keeps this page's address, so only the strand question is asked.
  type(
    body().getByLabelText("Addresses"),
    "https://k8s.example.com\nhttp://localhost",
  );
  await click(button("Save hostname"));
  body().getByText(/2 registered passkey\(s\) are bound to old\.example\.com/);
  await click(button("Save anyway"));
  expect(hostnamePuts().map((c) => c.body?.confirmStrand)).toEqual([
    false,
    true,
  ]);
  body().getByText("k8s.example.com");
});

test("saving a list without this page's address asks, and that answer holds through the strand question", async () => {
  hostnameFetch({
    saved: { rpId: "old.example.com", origins: ["https://old.example.com"] },
    strand: true,
  });
  await renderLoaded();
  await click(button("Change"));
  type(input("Hostname"), "k8s.example.com");
  type(body().getByLabelText("Addresses"), "https://k8s.example.com");
  await click(button("Save hostname"));
  body().getByText("Passkeys will not work at this address");
  body().getByText(/you are saving this from http:\/\/localhost/);
  await click(button("Save anyway"));
  body().getByText(/2 registered passkey\(s\) are bound to old\.example\.com/);
  await click(button("Save anyway"));
  expect(
    hostnamePuts().map((c) => [c.body?.confirmOrigin, c.body?.confirmStrand]),
  ).toEqual([
    [false, false],
    [true, false],
    [true, true],
  ]);
  body().getByText("k8s.example.com");

  // A new save starts with nothing confirmed.
  await click(button("Change"));
  await click(button("Save hostname"));
  expect(hostnamePuts()[3].body?.confirmOrigin).toBe(false);
});

test("a saved hostname that fails validation opens with the stored values and the reason", async () => {
  hostnameFetch({
    saved: { rpId: "k8s example", origins: ["https://k8s example"] },
    invalid:
      'the saved passkey hostname is not valid: hostname "k8s example" is not a DNS name',
  });
  await renderLoaded();
  body().getByText(/Passkeys are not working: the saved passkey hostname/);
  expect(input("Hostname").value).toBe("k8s example");
  expect(
    (body().getByLabelText("Addresses") as HTMLTextAreaElement).value,
  ).toBe("https://k8s example");

  type(input("Hostname"), "localhost");
  type(body().getByLabelText("Addresses"), "http://localhost");
  await click(button("Save hostname"));
  body().getByText(/Passkeys are bound to/);
  expect(body().queryByText(/Passkeys are not working/)).toBeNull();
});

test("cancelling the strand warning saves nothing", async () => {
  hostnameFetch({
    saved: { rpId: "old.example.com", origins: ["https://old.example.com"] },
    strand: true,
  });
  await renderLoaded();
  await click(button("Change"));
  type(input("Hostname"), "k8s.example.com");
  type(
    body().getByLabelText("Addresses"),
    "https://k8s.example.com\nhttp://localhost",
  );
  await click(button("Save hostname"));
  // Two Cancel buttons: the dialog's comes last.
  const cancels = body().getAllByRole("button", { name: "Cancel" });
  await click(cancels[cancels.length - 1]);
  expect(hostnamePuts()).toHaveLength(1);
  expect(input("Hostname").value).toBe("k8s.example.com");
});

test("a refused hostname shows the server's reason and keeps the form", async () => {
  hostnameFetch({ refuse: 'hostname "10.0.0.5" is an IP address' });
  await renderLoaded();
  type(input("Hostname"), "10.0.0.5");
  await click(button("Save hostname"));
  body().getByText('hostname "10.0.0.5" is an IP address');
  expect(input("Hostname").value).toBe("10.0.0.5");
});

test("a preset hostname is read-only", async () => {
  hostnameFetch({
    saved: { rpId: "k8s.example.com", origins: ["https://k8s.example.com"] },
    preset: true,
  });
  await renderLoaded();
  body().getByText(/Set by the deployment/);
  expect(body().queryByRole("button", { name: "Change" })).toBeNull();
});

test("a failed hostname read says so", async () => {
  hostnameFetch({ failLoad: true });
  await renderLoaded();
  body().getByText("Could not read the passkey hostname.");
  expect(body().queryByLabelText("Hostname")).toBeNull();
});
