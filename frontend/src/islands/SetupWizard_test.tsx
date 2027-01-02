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

/**
 * The wizard creates the admin account, then shows the review. It keeps what
 * was typed when the user goes back to the account step.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: SetupWizard } = await import("./SetupWizard.tsx");

interface Call {
  method: string;
  url: string;
  body?: Record<string, unknown>;
}
let calls: Call[] = [];

beforeEach(() => {
  calls = [];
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
    return json(url.endsWith("/auth/login") ? { accessToken: "tok" } : {});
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

function click(el: Element) {
  fireEvent.click(el);
}

function stepButton(n: number, label: string) {
  return body().getByRole("button", {
    name: new RegExp(`^Step ${n}: ${label}`),
  });
}

function inputFor(label: string): HTMLInputElement {
  const el = body().getByText(label).parentElement?.querySelector("input");
  if (!el) throw new Error(`no input under label ${label}`);
  return el;
}

async function settleClick(el: Element) {
  await act(async () => {
    click(el);
  });
  await settle();
}

test("creating the account goes straight to the review and writes no settings", async () => {
  render(<SetupWizard />);
  click(body().getByRole("button", { name: "Get started" }));

  const text = document.body.querySelector<HTMLInputElement>(
    "input[type=text]",
  ) as HTMLInputElement;
  const pw = document.body.querySelectorAll<HTMLInputElement>(
    "input[type=password]",
  );
  type(text, "root-admin");
  type(pw[0], "password-1");
  type(pw[1], "password-1");
  type(pw[2], "tok-1");
  await settleClick(body().getByRole("button", { name: /Create account/ }));

  body().getByText("Setup complete");
  body().getByText("Created (root-admin)");
  body().getByText("k8scenter:users");
  body().getByText(/allow impersonation/);
  body().getByText(/RoleBinding for the user in one namespace/);
  expect(
    body()
      .getByRole("link", { name: "Alerting settings" })
      .getAttribute("href"),
  ).toBe("/alerting/settings");
  expect(calls.some((c) => c.url.endsWith("/v1/settings"))).toBe(false);

  // Back to the admin account: what was typed is still there.
  click(stepButton(2, "Admin account"));
  body().getByText("Create admin account");
  const text2 = document.body.querySelector<HTMLInputElement>(
    "input[type=text]",
  ) as HTMLInputElement;
  const pw2 = document.body.querySelectorAll<HTMLInputElement>(
    "input[type=password]",
  );
  expect(text2.value).toBe("root-admin");
  expect(pw2[0].value).toBe("password-1");
  expect(pw2[1].value).toBe("password-1");
  expect(pw2[2].value).toBe("tok-1");
});

// --- the passkey path (U13, R13, KTD19) ---------------------------------------

const CREATION = {
  publicKey: {
    challenge: "AQID",
    user: { id: "BAU", name: "root", displayName: "root" },
  },
};

/** Gives the page a secure context whose create() runs `create`. */
function installWebAuthn(
  create: () => Promise<unknown> = () =>
    Promise.resolve({ toJSON: () => ({ id: "first" }) }),
) {
  Object.defineProperty(globalThis, "isSecureContext", {
    value: true,
    configurable: true,
  });
  Object.defineProperty(globalThis, "PublicKeyCredential", {
    value: () => {},
    configurable: true,
  });
  Object.defineProperty(navigator, "credentials", {
    value: { create, get: () => Promise.reject(new Error("unused")) },
    configurable: true,
  });
}
afterEach(() => {
  for (const [target, key] of [
    [globalThis, "isSecureContext"],
    [globalThis, "PublicKeyCredential"],
    [navigator, "credentials"],
  ] as const) {
    delete (target as unknown as Record<string, unknown>)[key];
  }
});

/** The server: passkeys available or not, and the setup finish answer. */
function setupServer(available: boolean, finish?: () => Response) {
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
    if (url.endsWith("/auth/providers")) {
      return new Response(
        JSON.stringify({
          data: [],
          metadata: { total: 0, passkeysAvailable: available },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }
    if (url.endsWith("/passkey/setup/begin")) {
      return json({ ceremonyId: "c1", options: CREATION });
    }
    if (url.endsWith("/passkey/setup/finish")) {
      return finish ? finish() : json({ accessToken: "admin", expiresIn: 900 });
    }
    return json({});
  }) as unknown as typeof globalThis.fetch;
}

/** Renders the wizard and opens the admin step. */
async function openAdminStep() {
  render(<SetupWizard />);
  await settle();
  await settleClick(body().getByRole("button", { name: "Get started" }));
}

const passkeyButton = () =>
  body().queryByRole("button", { name: "Create account with passkey" });

test("setup offers the passkey path only when the install has passkeys", async () => {
  installWebAuthn();
  setupServer(false);
  await openAdminStep();
  expect(passkeyButton()).toBeNull();
  expect(inputFor("Password")).toBeTruthy();
});

test("setup keeps the password path in a browser that cannot use passkeys", async () => {
  setupServer(true);
  await openAdminStep();
  expect(passkeyButton()).toBeNull();
  expect(inputFor("Password")).toBeTruthy();
  expect(calls.some((c) => c.url.endsWith("/auth/providers"))).toBe(false);
});

test("with passkeys, the first admin registers one instead of a password and is signed in", async () => {
  installWebAuthn();
  setupServer(true);
  setAccessToken(null);
  await openAdminStep();
  expect(body().queryByText("Password")).toBeNull();
  body().getByText(/instead of a password/);

  type(inputFor("Username"), "root");
  type(inputFor("Passkey name"), "Laptop");
  type(inputFor("Setup token"), "tok-1");
  await settleClick(passkeyButton() as HTMLElement);

  const begin = calls.find((c) => c.url.endsWith("/passkey/setup/begin"));
  expect(begin?.body).toEqual({ username: "root", setupToken: "tok-1" });
  const finish = calls.find((c) => c.url.endsWith("/passkey/setup/finish"));
  expect(finish?.body).toEqual({
    username: "root",
    setupToken: "tok-1",
    ceremonyId: "c1",
    credential: { id: "first" },
    name: "Laptop",
  });
  expect(calls.some((c) => c.url.endsWith("/setup/init"))).toBe(false);
  expect((await import("@/lib/api.ts")).getAccessToken()).toBe("admin");
  body().getByText("Setup complete");
});

test("managed first sign-in continues to access after setup", async () => {
  installWebAuthn();
  setupServer(true);
  await openAdminStep();
  type(inputFor("Username"), "root");
  type(inputFor("Setup token"), "tok-1");
  await settleClick(passkeyButton() as HTMLElement);
  globalThis.fetch = (async () =>
    json({
      user: { id: "root", roles: ["admin"] },
      managedAccess: true,
      rbac: null,
    })) as unknown as typeof globalThis.fetch;
  await settleClick(body().getByRole("button", { name: "Go to dashboard" }));
  expect(location.pathname).toBe("/settings/access");
});

test("a refused passkey setup shows the server's message and stays on the step", async () => {
  installWebAuthn();
  setupServer(
    true,
    () =>
      new Response(
        JSON.stringify({
          error: { code: 410, message: "setup already completed" },
        }),
        { status: 410, headers: { "Content-Type": "application/json" } },
      ),
  );
  await openAdminStep();
  type(inputFor("Username"), "root");
  await settleClick(passkeyButton() as HTMLElement);
  body().getByText("setup already completed");
  expect(passkeyButton()).not.toBeNull();
});

test("a dismissed passkey prompt shows nothing", async () => {
  installWebAuthn(() =>
    Promise.reject(new DOMException("no", "NotAllowedError")),
  );
  setupServer(true);
  await openAdminStep();
  type(inputFor("Username"), "root");
  await settleClick(passkeyButton() as HTMLElement);
  expect(body().queryByText(/Could not|failed/i)).toBeNull();
  expect(calls.some((c) => c.url.endsWith("/passkey/setup/finish"))).toBe(
    false,
  );
});

test("a device that cannot create the passkey says so", async () => {
  installWebAuthn(() =>
    Promise.reject(new DOMException("bad", "InvalidStateError")),
  );
  setupServer(true);
  await openAdminStep();
  type(inputFor("Username"), "root");
  await settleClick(passkeyButton() as HTMLElement);
  body().getByText("Could not create a passkey on this device");
});
