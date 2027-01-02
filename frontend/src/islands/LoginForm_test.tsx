import { afterEach, beforeEach, expect, test } from "bun:test";
import { apiGet, PASSKEY_REQUIRED_PATH, setAccessToken } from "@/lib/api.ts";
import { fetchCurrentUser, logout, sessionIsEnrollOnly } from "@/lib/auth.ts";
import {
  selectedCluster,
  selectedClusterGeneration,
  switchCluster,
} from "@/lib/cluster.ts";
import {
  act,
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * Local login posts the credentials, loads the user and sends the browser to
 * the dashboard; a rejected login stays on the page with a message for the
 * status. A 401 on any later API call refreshes the token once and retries.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: LoginForm } = await import("./LoginForm.tsx");
const { default: AuthProviderButtons } = await import(
  "./AuthProviderButtons.tsx"
);

interface Call {
  method: string;
  url: string;
  body: string | null;
  auth: string | null;
  cluster: string | null;
}
let calls: Call[] = [];

type Responder = (call: Call) => Response;

function stubFetch(responder: Responder) {
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const headers = new Headers(init?.headers);
    const call: Call = {
      method: init?.method ?? "GET",
      url: String(input),
      body: typeof init?.body === "string" ? init.body : null,
      auth: headers.get("Authorization"),
      cluster: headers.get("X-Cluster-ID"),
    };
    calls.push(call);
    return responder(call);
  }) as unknown as typeof globalThis.fetch;
}

const data = (d: unknown, status = 200) =>
  new Response(JSON.stringify({ data: d }), {
    status,
    headers: { "Content-Type": "application/json" },
  });
const failure = (status: number, message: string) =>
  new Response(JSON.stringify({ error: { code: status, message } }), {
    status,
    headers: { "Content-Type": "application/json" },
  });

beforeEach(() => {
  calls = [];
  setAccessToken(null);
  history.pushState({}, "", "/login");
});
// A successful login stores the user in the shared auth store, which later
// test files read; sign out so they start from an unknown user.
afterEach(async () => {
  globalThis.fetch = (async () =>
    data({})) as unknown as typeof globalThis.fetch;
  await act(async () => {
    await logout();
  });
  globalThis.fetch = bunFetch;
  setAccessToken(null);
});

async function signIn(user: string, pass: string) {
  const view = body();
  fireEvent.input(view.getByLabelText("Username"), {
    target: { value: user },
  });
  fireEvent.input(view.getByLabelText("Password"), {
    target: { value: pass },
  });
  fireEvent.submit(view.getByRole("button", { name: /sign in/i }));
  await settle();
}

test("the login page submits the selected LDAP provider ID and preserves OIDC links", async () => {
  stubFetch((c) => {
    if (c.url.endsWith("/auth/providers"))
      return data([
        { type: "local", displayName: "Local accounts", id: "local" },
        { type: "ldap", displayName: "Development", id: "west" },
        { type: "ldap", displayName: "Directory", id: "east" },
        {
          type: "oidc",
          displayName: "Single sign-on",
          id: "sso",
          loginURL: "/api/v1/auth/oidc/sso/login",
        },
      ]);
    if (c.url.endsWith("/auth/login"))
      return data({ accessToken: "tok", expiresIn: 900 });
    return data({
      user: { id: "u1", username: "alice", provider: "ldap", roles: [] },
    });
  });
  render(<AuthProviderButtons includeLoginForm />);
  await settle();
  const picker = body().getByRole("combobox", {
    name: "Sign-in provider",
  }) as HTMLSelectElement;
  expect(picker.value).toBe("local");
  expect(Array.from(picker.options, (o) => o.textContent)).toEqual([
    "Local accounts",
    "Development",
    "Directory",
  ]);
  body().getByRole("button", { name: "Sign in with Single sign-on" });
  fireEvent.input(body().getByLabelText("Password"), {
    target: { value: "old" },
  });
  fireEvent.change(picker, { target: { value: "east" } });
  expect((body().getByLabelText("Password") as HTMLInputElement).value).toBe(
    "",
  );
  fireEvent.input(body().getByLabelText("Username"), {
    target: { value: "alice" },
  });
  fireEvent.input(body().getByLabelText("Password"), {
    target: { value: "new" },
  });
  fireEvent.submit(body().getByRole("button", { name: "Sign in" }));
  await settle();
  const post = calls.find((c) => c.url.endsWith("/auth/login"));
  expect(JSON.parse(post?.body ?? "{}")).toEqual({
    username: "alice",
    password: "new",
    provider: "east",
  });
});

test("a local login posts the credentials, loads the user and goes to the dashboard", async () => {
  stubFetch((c) =>
    c.url.endsWith("/auth/login")
      ? data({ accessToken: "tok", expiresIn: 900 })
      : data({ user: { id: "u1", username: "admin", roles: [] } }),
  );
  render(<LoginForm />);
  await signIn("admin", "hunter2");
  expect(calls[0].method).toBe("POST");
  expect(calls[0].url).toBe("/api/v1/auth/login");
  expect(JSON.parse(calls[0].body ?? "{}")).toEqual({
    username: "admin",
    password: "hunter2",
  });
  expect(calls[1].url).toContain("/auth/me");
  expect(calls[1].auth).toBe("Bearer tok");
  expect(location.pathname).toBe("/");
});

for (const admin of [false, true]) {
  test(`sign-in checks the local account before ${admin ? "keeping" : "clearing"} a previous remote selection`, async () => {
    switchCluster("east", "generation-1");
    stubFetch((c) => {
      if (c.url.endsWith("/auth/login")) return data({ accessToken: "tok" });
      if (c.cluster !== "local" && !admin)
        return failure(403, "admin required");
      return data({ user: { id: "new-user", roles: admin ? ["admin"] : [] } });
    });
    render(<LoginForm />);
    await signIn("new-user", "password");
    expect(calls.find((c) => c.url.endsWith("/auth/me"))?.cluster).toBe(
      "local",
    );
    expect(location.pathname).toBe("/");
    expect(selectedCluster.peek()).toBe(admin ? "east" : "local");
    expect(selectedClusterGeneration.peek()).toBe(
      admin ? "generation-1" : "local",
    );
  });
}

for (const scope of ["", "enroll"]) {
  test(`managed password login uses its own landing page for scope ${scope || "full"}`, async () => {
    stubFetch((c) =>
      c.url.endsWith("/auth/login")
        ? data({ accessToken: "tok", expiresIn: 900 })
        : data({
            user: { id: "member", roles: [] },
            managedAccess: true,
            rbac: null,
            scope,
          }),
    );
    render(<LoginForm />);
    await signIn("member", "password");
    expect(location.pathname).toBe(
      scope ? PASSKEY_REQUIRED_PATH : "/settings/access",
    );
    expect(calls.map((c) => c.url)).toEqual([
      "/api/v1/auth/login",
      "/api/v1/auth/me",
    ]);
  });
}

test("a failed session lookup does not open the legacy dashboard", async () => {
  stubFetch((c) =>
    c.url.endsWith("/auth/login")
      ? data({ accessToken: "tok" })
      : failure(503, "unavailable"),
  );
  render(<LoginForm />);
  await signIn("member", "password");
  expect(location.pathname).toBe("/login");
});

test("a 401 shows the invalid-credentials message and stays on the page", async () => {
  stubFetch(() => failure(401, "bad"));
  render(<LoginForm />);
  await signIn("admin", "wrong");
  body().getByText("Invalid username or password");
  expect(location.pathname).toBe("/login");
});

test("a 429 asks the user to wait", async () => {
  stubFetch(() => failure(429, "slow down"));
  render(<LoginForm />);
  await signIn("admin", "x");
  body().getByText("Too many attempts. Please wait a minute.");
});

test("another status shows the server's message", async () => {
  stubFetch(() => failure(500, "database down"));
  render(<LoginForm />);
  await signIn("admin", "x");
  body().getByText(/database down|Login failed/);
});

test("a network failure says the server cannot be reached", async () => {
  stubFetch(() => {
    throw new TypeError("network");
  });
  render(<LoginForm />);
  await signIn("admin", "x");
  body().getByText("Unable to connect to the server");
});

test("a 401 from an API call refreshes the token once and retries", async () => {
  setAccessToken("stale");
  stubFetch((c) => {
    if (c.url.endsWith("/auth/refresh")) return data({ accessToken: "fresh" });
    return c.auth === "Bearer fresh" ? data({ ok: true }) : failure(401, "x");
  });
  const res = await apiGet<{ ok: boolean }>("/v1/things");
  expect(res.data.ok).toBe(true);
  expect(calls.map((c) => c.url)).toEqual([
    "/api/v1/things",
    "/api/v1/auth/refresh",
    "/api/v1/things",
  ]);
});

// --- passkeys (U13, R2, R4) ------------------------------------------------

const ASSERTION = { publicKey: { challenge: "AQID", rpId: "localhost" } };

interface FakeWebAuthn {
  gets: Array<Record<string, unknown>>;
  accepted: unknown[];
}

/**
 * Gives the page a secure context with WebAuthn. A conditional get() waits
 * for its signal, except that with `pickFromAutofill` the first one answers
 * at once, as a user picking a saved passkey does; a modal get() runs
 * `modal`.
 */
function installWebAuthn(
  opts: { pickFromAutofill?: boolean; modal?: () => Promise<unknown> } = {},
): FakeWebAuthn {
  const fake: FakeWebAuthn = { gets: [], accepted: [] };
  let picked = false;
  const credential = (id: string) => ({ toJSON: () => ({ id }) });
  Object.defineProperty(globalThis, "isSecureContext", {
    value: true,
    configurable: true,
  });
  Object.defineProperty(globalThis, "PublicKeyCredential", {
    value: Object.assign(() => {}, {
      isConditionalMediationAvailable: () => Promise.resolve(true),
      signalAllAcceptedCredentials: (o: unknown) => {
        fake.accepted.push(o);
        return Promise.resolve();
      },
    }),
    configurable: true,
  });
  Object.defineProperty(navigator, "credentials", {
    value: {
      create: () => Promise.reject(new Error("unused")),
      get: (o: Record<string, unknown>) => {
        fake.gets.push(o);
        if (o.mediation === "conditional") {
          if (opts.pickFromAutofill && !picked) {
            picked = true;
            return Promise.resolve(credential("auto"));
          }
          return new Promise((_, reject) =>
            (o.signal as AbortSignal).addEventListener("abort", () =>
              reject(new DOMException("aborted", "AbortError")),
            ),
          );
        }
        return opts.modal ? opts.modal() : Promise.resolve(credential("btn"));
      },
    },
    configurable: true,
  });
  return fake;
}

/** installWebAuthn for a browser without passkey autofill. */
function installWithoutAutofill(): FakeWebAuthn {
  const fake = installWebAuthn();
  Object.assign(
    (globalThis as unknown as { PublicKeyCredential: object })
      .PublicKeyCredential,
    { isConditionalMediationAvailable: () => Promise.resolve(false) },
  );
  return fake;
}

function removeWebAuthn() {
  for (const [target, key] of [
    [globalThis, "isSecureContext"],
    [globalThis, "PublicKeyCredential"],
    [navigator, "credentials"],
  ] as const) {
    delete (target as unknown as Record<string, unknown>)[key];
  }
}
afterEach(removeWebAuthn);

/** The server: passkeys available or not, and the sign-in answers. */
function passkeyServer(
  available: boolean,
  finish: () => Response = () => data({ accessToken: "pk", expiresIn: 900 }),
): Responder {
  return (c) => {
    if (c.url.endsWith("/auth/providers")) {
      return new Response(
        JSON.stringify({
          data: [],
          metadata: { total: 0, passkeysAvailable: available },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }
    if (c.url.endsWith("/passkey/login/begin")) {
      return data({ ceremonyId: "c1", options: ASSERTION });
    }
    if (c.url.endsWith("/passkey/login/finish")) return finish();
    if (c.url.endsWith("/auth/me/passkeys/accepted")) {
      return data({ rpId: "localhost", userId: "dQ", credentialIds: ["aw"] });
    }
    return data({ user: { id: "u1", username: "admin", roles: [] } });
  };
}

const passkeyButton = () =>
  body().queryByRole("button", { name: "Sign in with passkey" });
const usernameAutocomplete = () =>
  body().getByLabelText("Username").getAttribute("autocomplete");

test("passkeys are not offered when the install has none", async () => {
  installWebAuthn();
  stubFetch(passkeyServer(false));
  render(<LoginForm />);
  await settle();
  expect(calls.map((c) => c.url)).toEqual(["/api/v1/auth/providers"]);
  expect(passkeyButton()).toBeNull();
  expect(usernameAutocomplete()).toBe("username");
});

test("passkeys are not offered where the browser cannot use them", async () => {
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  expect(calls).toEqual([]);
  expect(passkeyButton()).toBeNull();
  expect(usernameAutocomplete()).toBe("username");
});

test("with passkeys available, the button and autofill are offered beside the password form", async () => {
  const fake = installWebAuthn();
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  expect(passkeyButton()).not.toBeNull();
  expect(usernameAutocomplete()).toBe("username webauthn");
  // The password form keeps its accessible names.
  body().getByRole("button", { name: "Sign in" });
  body().getByLabelText("Password");
  expect(fake.gets).toHaveLength(1);
  expect(fake.gets[0].mediation).toBe("conditional");
});

test("the passkey button aborts the autofill request, signs in and syncs the password manager", async () => {
  const fake = installWebAuthn();
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  const pending = fake.gets[0].signal as AbortSignal;

  fireEvent.click(passkeyButton() as HTMLElement);
  await settle();
  expect(pending.aborted).toBe(true);
  expect(fake.gets[1].mediation).toBeUndefined();
  const finish = calls.find((c) => c.url.endsWith("/passkey/login/finish"));
  expect(JSON.parse(finish?.body ?? "{}")).toEqual({
    ceremonyId: "c1",
    credential: { id: "btn" },
  });
  const me = calls.find(
    (c) => c.url.includes("/auth/me?") || c.url.endsWith("/auth/me"),
  );
  expect(me?.auth).toBe("Bearer pk");
  expect(fake.accepted).toEqual([
    { rpId: "localhost", userId: "dQ", allAcceptedCredentialIds: ["aw"] },
  ]);
  expect(location.pathname).toBe("/");
});

for (const pickFromAutofill of [true, false]) {
  test(`managed passkey login via ${pickFromAutofill ? "autofill" : "button"} opens access directly`, async () => {
    installWebAuthn({ pickFromAutofill });
    const server = passkeyServer(true);
    stubFetch((c) =>
      c.url.endsWith("/auth/me")
        ? data({
            user: { id: "member", roles: [] },
            managedAccess: true,
            rbac: null,
          })
        : server(c),
    );
    render(<LoginForm />);
    await settle();
    if (!pickFromAutofill) {
      fireEvent.click(passkeyButton() as HTMLElement);
      await settle();
    }
    expect(location.pathname).toBe("/settings/access");
    expect(calls.filter((c) => c.url.endsWith("/auth/me"))).toHaveLength(1);
  });
}

test("a passkey picked from autofill signs in", async () => {
  installWebAuthn({ pickFromAutofill: true });
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  const finish = calls.find((c) => c.url.endsWith("/passkey/login/finish"));
  expect(JSON.parse(finish?.body ?? "{}").credential).toEqual({ id: "auto" });
  expect(location.pathname).toBe("/");
});

test("a dismissed passkey prompt shows nothing", async () => {
  installWebAuthn({
    modal: () => Promise.reject(new DOMException("no", "NotAllowedError")),
  });
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  fireEvent.click(passkeyButton() as HTMLElement);
  await settle();
  // Alert has no role; look for any of the passkey messages.
  expect(body().queryByText(/passkey could not|sign-in failed/i)).toBeNull();
  expect(location.pathname).toBe("/login");
});

test("a passkey the server refuses shows a message and stays on the page", async () => {
  installWebAuthn();
  stubFetch(passkeyServer(true, () => failure(401, "passkey sign-in failed")));
  render(<LoginForm />);
  await settle();
  fireEvent.click(passkeyButton() as HTMLElement);
  await settle();
  body().getByText(/That passkey could not sign you in/);
  expect(location.pathname).toBe("/login");
});

test("a passkey picked from autofill that the server refuses shows the message", async () => {
  installWebAuthn({ pickFromAutofill: true });
  stubFetch(passkeyServer(true, () => failure(401, "passkey sign-in failed")));
  render(<LoginForm />);
  await settle();
  body().getByText(/That passkey could not sign you in/);
  expect(location.pathname).toBe("/login");
});

/** The autofill requests not aborted (none in these tests was answered). */
const pendingAutofill = (fake: FakeWebAuthn) =>
  fake.gets.filter(
    (g) => g.mediation === "conditional" && !(g.signal as AbortSignal).aborted,
  );

test("after a dismissed passkey prompt, saved passkeys are offered in autofill again", async () => {
  const fake = installWebAuthn({
    modal: () => Promise.reject(new DOMException("no", "NotAllowedError")),
  });
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  fireEvent.click(passkeyButton() as HTMLElement);
  await settle();
  expect(fake.gets.map((g) => g.mediation)).toEqual([
    "conditional",
    undefined,
    "conditional",
  ]);
  expect(pendingAutofill(fake)).toHaveLength(1);
});

test("after an autofill passkey the server refuses, saved passkeys are offered again", async () => {
  const fake = installWebAuthn({ pickFromAutofill: true });
  stubFetch(passkeyServer(true, () => failure(401, "passkey sign-in failed")));
  render(<LoginForm />);
  await settle();
  body().getByText(/That passkey could not sign you in/);
  // The first request was answered by the pick; a second one waits.
  expect(fake.gets.map((g) => g.mediation)).toEqual([
    "conditional",
    "conditional",
  ]);
  expect((fake.gets[1].signal as AbortSignal).aborted).toBe(false);
});

test("too many passkey attempts asks the user to wait", async () => {
  installWebAuthn();
  stubFetch(passkeyServer(true, () => failure(429, "slow")));
  render(<LoginForm />);
  await settle();
  fireEvent.click(passkeyButton() as HTMLElement);
  await settle();
  body().getByText("Too many attempts. Please wait a minute.");
});

test("without passkey autofill the button is still offered and no autofill request starts", async () => {
  const fake = installWithoutAutofill();
  stubFetch(passkeyServer(true));
  render(<LoginForm />);
  await settle();
  expect(passkeyButton()).not.toBeNull();
  expect(fake.gets).toEqual([]);
});

test("an aborted autofill request is not a sign-in", async () => {
  installWebAuthn();
  stubFetch(passkeyServer(true));
  const { loginWithPasskeyAutofill } = await import("@/lib/auth.ts");
  const { abortConditional } = await import("@/lib/passkey.ts");
  const pending = loginWithPasskeyAutofill();
  await settle();
  abortConditional();
  expect(await pending).toBe(false);
  expect(calls.some((c) => c.url.includes("/auth/me"))).toBe(false);
});

// Under the require-passkeys policy (passkey plan KTD14) a password sign-in
// is enroll-only: /auth/me says so, and the browser goes to the enrollment
// page instead of the dashboard.
test("an enroll-only password login goes to the enrollment page", async () => {
  stubFetch((c) =>
    c.url.endsWith("/auth/login")
      ? data({ accessToken: "tok", expiresIn: 900 })
      : data({
          user: { id: "u2", username: "bob", roles: [] },
          rbac: null,
          scope: "enroll",
        }),
  );
  render(<LoginForm />);
  await signIn("bob", "hunter2");
  expect(location.pathname).toBe(PASSKEY_REQUIRED_PATH);
  expect(sessionIsEnrollOnly()).toBe(true);
});

// Every page loads the user; an enroll-only session loading it anywhere else
// is sent to enrollment, and signing out forgets the scope.
test("loading an enroll-only user away from enrollment goes to enrollment", async () => {
  history.pushState({}, "", "/workloads/pods");
  stubFetch(() =>
    data({
      user: { id: "u2", username: "bob", roles: [] },
      rbac: null,
      scope: "enroll",
    }),
  );
  await act(async () => {
    await fetchCurrentUser();
  });
  expect(location.pathname).toBe(PASSKEY_REQUIRED_PATH);
  expect(sessionIsEnrollOnly()).toBe(true);

  globalThis.fetch = (async () =>
    data({})) as unknown as typeof globalThis.fetch;
  await act(async () => {
    await logout();
  });
  expect(sessionIsEnrollOnly()).toBe(false);
});

test("a full session loading the user stays where it is", async () => {
  history.pushState({}, "", "/workloads/pods");
  stubFetch(() =>
    data({ user: { id: "u1", username: "admin", roles: [] }, rbac: null }),
  );
  await act(async () => {
    await fetchCurrentUser();
  });
  expect(location.pathname).toBe("/workloads/pods");
  expect(sessionIsEnrollOnly()).toBe(false);
});

test("a user load that fails forgets the enroll-only scope", async () => {
  history.pushState({}, "", PASSKEY_REQUIRED_PATH);
  stubFetch(() =>
    data({
      user: { id: "u2", username: "bob", roles: [] },
      rbac: null,
      scope: "enroll",
    }),
  );
  await act(async () => {
    await fetchCurrentUser();
  });
  expect(sessionIsEnrollOnly()).toBe(true);

  stubFetch(() => failure(500, "down"));
  await act(async () => {
    await fetchCurrentUser();
  });
  expect(sessionIsEnrollOnly()).toBe(false);
});
