import { afterEach, beforeEach, expect, test } from "bun:test";
import { getAccessToken, setAccessToken } from "@/lib/api.ts";
import { fetchCurrentUser, logout } from "@/lib/auth.ts";
import { setStepUpHandler } from "@/lib/step-up.ts";
import {
  act,
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * The account page's passkeys (passkey plan U13, R8, R9, R31, R33, R34):
 * listing, adding (with the first-passkey warning), renaming and removing,
 * and the last passkey kept.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: AccountPasskeys } = await import("./AccountPasskeys.tsx");

interface Call {
  method: string;
  path: string;
  body: Record<string, unknown> | null;
}
let calls: Call[] = [];

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
const data = (d: unknown) => json(200, { data: d });
const failure = (status: number, message: string, reason?: string) =>
  json(status, { error: { code: status, message, reason } });

const PHONE = {
  id: "pk-1",
  name: "Phone",
  provider: "Google Password Manager",
  synced: true,
  createdAt: "2026-11-01T09:00:00Z",
  lastUsedAt: "2026-11-30T18:30:00Z",
};
const KEY = {
  id: "pk-2",
  name: "Desk key",
  provider: "YubiKey 5",
  synced: false,
  createdAt: "2026-11-02T09:00:00Z",
  lastUsedAt: null,
};
const CREATION = {
  publicKey: {
    challenge: "AQID",
    user: { id: "BAU", name: "alice", displayName: "alice" },
  },
};

/**
 * The server. `list` is what GET /me/passkeys returns (it may change between
 * calls); `routes` overrides any "METHOD path".
 */
function stubServer(
  opts: {
    available?: boolean;
    list?: () => unknown[];
    routes?: Record<string, () => Response>;
  } = {},
) {
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const path = new URL(String(input), "http://x").pathname;
    const method = init?.method ?? "GET";
    calls.push({
      method,
      path,
      body: typeof init?.body === "string" ? JSON.parse(init.body) : null,
    });
    const override = opts.routes?.[`${method} ${path}`];
    if (override) return override();
    switch (`${method} ${path}`) {
      case "GET /api/v1/auth/providers":
        return json(200, {
          data: [],
          metadata: { total: 0, passkeysAvailable: opts.available ?? true },
        });
      case "GET /api/v1/auth/me/passkeys":
        return data(opts.list ? opts.list() : [PHONE, KEY]);
      case "GET /api/v1/auth/me/passkeys/accepted":
        return data({ rpId: "localhost", userId: "dQ", credentialIds: ["aw"] });
      case "POST /api/v1/auth/me/passkeys/begin":
        return data({ ceremonyId: "c1", options: CREATION });
      case "POST /api/v1/auth/me/passkeys/finish":
        return json(201, {
          data: {
            passkey: { id: "pk-3" },
            accessToken: "next",
            expiresIn: 900,
          },
        });
      default:
        return data({});
    }
  }) as unknown as typeof globalThis.fetch;
}

const callsTo = (method: string, path: string) =>
  calls.filter((c) => c.method === method && c.path === path);

interface Signals {
  unknown: unknown[];
  accepted: unknown[];
  creates: number;
}
let signals: Signals;

/** A secure context with WebAuthn, and the Signal API unless `signalApi` is false. */
function installWebAuthn(
  opts: { signalApi?: boolean; create?: () => Promise<unknown> } = {},
) {
  Object.defineProperty(globalThis, "isSecureContext", {
    value: true,
    configurable: true,
  });
  const statics =
    opts.signalApi === false
      ? {}
      : {
          signalUnknownCredential: (o: unknown) => {
            signals.unknown.push(o);
            return Promise.resolve();
          },
          signalAllAcceptedCredentials: (o: unknown) => {
            signals.accepted.push(o);
            return Promise.resolve();
          },
        };
  Object.defineProperty(globalThis, "PublicKeyCredential", {
    value: Object.assign(() => {}, statics),
    configurable: true,
  });
  Object.defineProperty(navigator, "credentials", {
    value: {
      create: () => {
        signals.creates++;
        return opts.create
          ? opts.create()
          : Promise.resolve({ toJSON: () => ({ id: "made" }) });
      },
      get: () => Promise.reject(new Error("unused")),
    },
    configurable: true,
  });
}

beforeEach(() => {
  calls = [];
  signals = { unknown: [], accepted: [], creates: 0 };
  setAccessToken("tok");
});
afterEach(async () => {
  setStepUpHandler(null);
  globalThis.fetch = (async () =>
    data({})) as unknown as typeof globalThis.fetch;
  await act(async () => {
    await logout();
  });
  globalThis.fetch = bunFetch;
  setAccessToken(null);
  for (const [target, key] of [
    [globalThis, "isSecureContext"],
    [globalThis, "PublicKeyCredential"],
    [navigator, "credentials"],
  ] as const) {
    delete (target as unknown as Record<string, unknown>)[key];
  }
});

async function show() {
  render(<AccountPasskeys />);
  await settle();
}

const button = (name: string) => body().getByRole("button", { name });

async function click(name: string) {
  fireEvent.click(button(name));
  await settle();
}

test("each passkey shows its provider, synced or device-bound, added and last used (R33, R34)", async () => {
  installWebAuthn();
  stubServer();
  await show();
  body().getByText("Phone");
  body().getByText(/Google Password Manager · Synced · Added/);
  body().getByText(/YubiKey 5 · This device only · Added/);
  body().getByText(/Never used/);
  body().getByText(/Last used/);
  expect(button("Remove Phone").hasAttribute("disabled")).toBe(false);
});

test("loading the page tells the password manager which passkeys still work (R9)", async () => {
  installWebAuthn();
  stubServer();
  await show();
  expect(signals.accepted).toEqual([
    { rpId: "localhost", userId: "dQ", allAcceptedCredentialIds: ["aw"] },
  ]);
});

test("the last passkey cannot be removed (R8, AE2)", async () => {
  installWebAuthn();
  stubServer({ list: () => [PHONE] });
  await show();
  expect(button("Remove Phone").hasAttribute("disabled")).toBe(true);
  body().getByText(/Your last passkey cannot be removed/);
});

test("without passkeys on the install the page shows no passkey controls (R2)", async () => {
  installWebAuthn();
  stubServer({ available: false });
  await show();
  expect(body().queryByRole("button", { name: "Add passkey" })).toBeNull();
  expect(body().queryByText("Phone")).toBeNull();
  body().getByText(/Passkeys are not set up yet/);
  expect(body().queryByText(/Passkeys let you sign in/)).toBeNull();
});

test('a failed availability check is an error, not "not set up"', async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "GET /api/v1/auth/providers": () => failure(503, "backend unavailable"),
    },
  });
  await show();
  body().getByText("backend unavailable");
  expect(body().queryByText(/not set up/)).toBeNull();
  expect(body().queryByRole("button", { name: "Add passkey" })).toBeNull();
});

test("nothing is offered until the install says it has passkeys", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "GET /api/v1/auth/providers": () =>
        new Promise<Response>(() => {}) as unknown as Response,
    },
  });
  await show();
  body().getByText(/Loading passkeys/);
  expect(body().queryByRole("button", { name: "Add passkey" })).toBeNull();
  expect(body().queryByText("Phone")).toBeNull();
});

test("a list that cannot be loaded is an error", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "GET /api/v1/auth/me/passkeys": () =>
        failure(503, "could not read your passkeys; try again"),
    },
  });
  await show();
  body().getByText("could not read your passkeys; try again");
});

test("an account that is not local is told where its passkeys live", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "GET /api/v1/auth/me": () =>
        data({
          user: { id: "o1", username: "carol", provider: "oidc", roles: [] },
          rbac: {},
        }),
    },
  });
  await act(async () => {
    await fetchCurrentUser();
  });
  await show();
  body().getByText(/signs in through oidc/);
  expect(body().queryByRole("button", { name: "Add passkey" })).toBeNull();
});

test("a browser that cannot create passkeys is told so", async () => {
  stubServer();
  await show();
  body().getByText(/This browser cannot create a passkey here/);
  expect(body().queryByRole("button", { name: "Add passkey" })).toBeNull();
});

test("the first passkey shows the mobile warning before any ceremony (R31, F3)", async () => {
  installWebAuthn();
  let list: unknown[] = [];
  stubServer({ list: () => list });
  await show();
  body().getByText(/You have no passkeys yet/);

  await click("Add passkey");
  body().getByText(/cannot sign in with a passkey yet/);
  body().getByText(/turns off password sign-in/);
  expect(callsTo("POST", "/api/v1/auth/me/passkeys/begin")).toHaveLength(0);
  expect(signals.creates).toBe(0);

  list = [PHONE];
  await click("Continue");
  expect(signals.creates).toBe(1);
  expect(callsTo("POST", "/api/v1/auth/me/passkeys/finish")[0].body).toEqual({
    ceremonyId: "c1",
    credential: { id: "made" },
    name: "My passkey",
  });
  // The first passkey ended the old session; the page keeps the new one.
  expect(getAccessToken()).toBe("next");
  body().getByText("Phone");
});

test("cancelling the warning adds nothing", async () => {
  installWebAuthn();
  stubServer({ list: () => [] });
  await show();
  await click("Add passkey");
  await click("Cancel");
  expect(signals.creates).toBe(0);
  expect(calls.some((c) => c.method === "POST")).toBe(false);
});

test("another passkey is added straight away under the chosen name", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "POST /api/v1/auth/me/passkeys/finish": () =>
        json(201, { data: { passkey: { id: "pk-3" } } }),
    },
  });
  await show();
  fireEvent.input(body().getByLabelText("Passkey name"), {
    target: { value: "Tablet" },
  });
  await click("Add passkey");
  expect(callsTo("POST", "/api/v1/auth/me/passkeys/finish")[0].body?.name).toBe(
    "Tablet",
  );
  // No new tokens: the session was not moved.
  expect(getAccessToken()).toBe("tok");
  expect(callsTo("GET", "/api/v1/auth/me/passkeys")).toHaveLength(2);
});

test("a dismissed passkey prompt or step-up shows nothing", async () => {
  installWebAuthn({
    create: () => Promise.reject(new DOMException("no", "NotAllowedError")),
  });
  stubServer();
  await show();
  await click("Add passkey");
  expect(body().queryByText(/Could not/)).toBeNull();

  setStepUpHandler(async () => "cancelled");
  stubServer({
    routes: {
      "POST /api/v1/auth/me/passkeys/begin": () =>
        failure(428, "step-up required", "step_up_required"),
    },
  });
  await click("Add passkey");
  expect(body().queryByText(/Could not|cancelled|required/)).toBeNull();
});

test("a passkey the server refuses shows its message", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "POST /api/v1/auth/me/passkeys/finish": () =>
        failure(409, "this passkey is already registered"),
    },
  });
  await show();
  await click("Add passkey");
  body().getByText("this passkey is already registered");
});

test("renaming sends the new name and reloads the list", async () => {
  installWebAuthn();
  stubServer();
  await show();
  await click("Rename Phone");
  fireEvent.input(body().getByLabelText("New name for Phone"), {
    target: { value: "Pixel" },
  });
  await click("Save");
  const patch = callsTo("PATCH", "/api/v1/auth/me/passkeys/pk-1");
  expect(patch).toHaveLength(1);
  expect(patch[0].body).toEqual({ name: "Pixel" });
  expect(body().queryByLabelText("New name for Phone")).toBeNull();
});

test("a refused rename shows the server's message and keeps the editor open", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "PATCH /api/v1/auth/me/passkeys/pk-1": () =>
        failure(400, "passkey name must be 1-64 characters"),
    },
  });
  await show();
  await click("Rename Phone");
  await click("Save");
  body().getByText("passkey name must be 1-64 characters");
  body().getByLabelText("New name for Phone");
});

test("removing a passkey confirms, keeps the session and names it to the password manager (R9)", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "DELETE /api/v1/auth/me/passkeys/pk-1": () =>
        data({ credentialId: "cGhvbmU", accessToken: "after", expiresIn: 900 }),
    },
  });
  await show();
  await click("Remove Phone");
  body().getByText(/signed out on every other device/);
  expect(callsTo("DELETE", "/api/v1/auth/me/passkeys/pk-1")).toHaveLength(0);

  await click("Remove");
  expect(callsTo("DELETE", "/api/v1/auth/me/passkeys/pk-1")).toHaveLength(1);
  expect(getAccessToken()).toBe("after");
  expect(signals.unknown).toEqual([
    { rpId: "localhost", credentialId: "cGhvbmU" },
  ]);
});

test("without the Signal API a removal still works and signals nothing", async () => {
  installWebAuthn({ signalApi: false });
  stubServer({
    routes: {
      "DELETE /api/v1/auth/me/passkeys/pk-1": () =>
        data({ credentialId: "cGhvbmU", accessToken: "after", expiresIn: 900 }),
    },
  });
  await show();
  await click("Remove Phone");
  await click("Remove");
  expect(getAccessToken()).toBe("after");
  expect(signals.unknown).toEqual([]);
  expect(callsTo("GET", "/api/v1/auth/me/passkeys/accepted")).toHaveLength(0);
});

test("a removal the server refuses shows its message", async () => {
  installWebAuthn();
  stubServer({
    routes: {
      "DELETE /api/v1/auth/me/passkeys/pk-1": () =>
        failure(
          409,
          "this is your last passkey; add another before removing it",
        ),
    },
  });
  await show();
  await click("Remove Phone");
  await click("Remove");
  body().getByText(/this is your last passkey/);
  expect(signals.unknown).toEqual([]);
});

// The require-passkeys policy's enrollment page (R17, KTD14, AE5): an
// enroll-only session is told why, can sign out, and goes to the dashboard
// on the full session the server re-issues once its passkey is registered.
async function showRequired() {
  const view = render(<AccountPasskeys required />);
  await settle();
  return view;
}

test("the required page says why and offers sign-out; the account page does neither", async () => {
  installWebAuthn();
  stubServer({ list: () => [] });
  const view = await showRequired();
  body().getByText(/Your administrator requires a passkey/);
  button("Sign out");
  view.unmount();

  stubServer({ list: () => [] });
  await show();
  expect(
    body().queryByText(/Your administrator requires a passkey/),
  ).toBeNull();
  expect(body().queryByRole("button", { name: "Sign out" })).toBeNull();
});

test("registering the required passkey continues to the dashboard on the new session", async () => {
  installWebAuthn();
  history.pushState({}, "", "/passkey-required");
  stubServer({ list: () => [] });
  await showRequired();
  await click("Add passkey");
  // The same warning as the account page: the password stops working.
  body().getByText(/turns off password sign-in/);
  await click("Continue");
  expect(signals.creates).toBe(1);
  expect(getAccessToken()).toBe("next");
  expect(location.pathname).toBe("/");
  // The password manager learns the new passkey; the list is not reloaded.
  expect(signals.accepted).toHaveLength(2);
  expect(callsTo("GET", "/api/v1/auth/me/passkeys")).toHaveLength(1);
});

test("required enrollment checks the replacement session before opening managed access", async () => {
  installWebAuthn();
  history.pushState({}, "", "/passkey-required");
  stubServer({
    list: () => [],
    routes: {
      "GET /api/v1/auth/me": () =>
        data({
          user: { id: "member", roles: [] },
          managedAccess: true,
          rbac: null,
        }),
    },
  });
  await showRequired();
  await click("Add passkey");
  await click("Continue");
  expect(location.pathname).toBe("/settings/access");
});

test("a dismissed prompt on the required page stays there", async () => {
  installWebAuthn({
    create: () => Promise.reject(new DOMException("no", "NotAllowedError")),
  });
  history.pushState({}, "", "/passkey-required");
  stubServer({ list: () => [] });
  await showRequired();
  await click("Add passkey");
  await click("Continue");
  expect(location.pathname).toBe("/passkey-required");
  expect(callsTo("POST", "/api/v1/auth/me/passkeys/finish")).toHaveLength(0);
});

test("signing out from the required page ends the session and goes to sign-in", async () => {
  installWebAuthn();
  history.pushState({}, "", "/passkey-required");
  stubServer({ list: () => [] });
  await showRequired();
  await click("Sign out");
  expect(callsTo("POST", "/api/v1/auth/logout")).toHaveLength(1);
  expect(getAccessToken()).toBeNull();
  expect(location.pathname).toBe("/login");
});

// The enrollment page is the only page an enroll-only session can use, so a
// failed load, an install without passkeys and the wait for the list each
// keep the way out; the account page shows them without it.
test("the required page offers sign-out when it cannot show the passkeys", async () => {
  installWebAuthn();
  const pending = () => new Promise<Response>(() => {}) as unknown as Response;
  for (const [what, opts] of [
    [
      /Could not load/,
      {
        routes: {
          "GET /api/v1/auth/me/passkeys": () => failure(500, "Could not load"),
        },
      },
    ],
    [/Passkeys are not set up yet/, { available: false }],
    [
      /Loading passkeys/,
      { routes: { "GET /api/v1/auth/me/passkeys": pending } },
    ],
  ] as const) {
    stubServer(opts);
    const required = await showRequired();
    body().getByText(what);
    button("Sign out");
    required.unmount();

    stubServer(opts);
    const account = render(<AccountPasskeys />);
    await settle();
    body().getByText(what);
    expect(body().queryByRole("button", { name: "Sign out" })).toBeNull();
    account.unmount();
  }

  history.pushState({}, "", "/passkey-required");
  stubServer({ available: false });
  await showRequired();
  await click("Sign out");
  expect(callsTo("POST", "/api/v1/auth/logout")).toHaveLength(1);
  expect(location.pathname).toBe("/login");
});
