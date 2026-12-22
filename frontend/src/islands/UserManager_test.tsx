import { afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { setStepUpHandler } from "@/lib/step-up.ts";
import { toasts } from "@/src/lib/toast-store.ts";
import {
  act,
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * The local-user list loads on mount; Delete asks for the user's name first
 * and removes the row at once (restoring it if the request fails), a second
 * confirm while a request is in flight sends nothing, and Change Password
 * needs eight characters. The signed-in user cannot delete themselves.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: UserManager } = await import("./UserManager.tsx");

interface Call {
  method: string;
  url: string;
  body: string | null;
}
let calls: Call[] = [];
let release: (() => void) | null = null;
let failWrites = false;
let holdWrites = false;

const users = [
  {
    id: "u1",
    username: "alice",
    k8sUsername: "k-alice",
    k8sGroups: [],
    roles: ["admin"],
  },
  {
    id: "u2",
    username: "bob",
    k8sUsername: "k-bob",
    k8sGroups: [],
    roles: ["viewer"],
  },
];

const ok = (data: unknown) =>
  new Response(JSON.stringify({ data }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

beforeEach(() => {
  calls = [];
  toasts.value = [];
  release = null;
  failWrites = false;
  holdWrites = false;
  setAccessToken("t");
  // biome-ignore lint/suspicious/noExplicitAny: a partial user is enough here
  (useAuth().user as any).value = { id: "u1", username: "alice" };
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const method = init?.method ?? "GET";
    calls.push({
      method,
      url: String(input),
      body: typeof init?.body === "string" ? init.body : null,
    });
    if (method === "GET") return ok(users);
    if (holdWrites) await new Promise<void>((r) => (release = r));
    if (failWrites) {
      return new Response(
        JSON.stringify({ error: { code: 500, message: "boom" } }),
        { status: 500, headers: { "Content-Type": "application/json" } },
      );
    }
    return ok({});
  }) as unknown as typeof globalThis.fetch;
});
afterEach(() => {
  globalThis.fetch = bunFetch;
  setAccessToken(null);
  // biome-ignore lint/suspicious/noExplicitAny: reset the shared signal
  (useAuth().user as any).value = null;
});

const writes = () => calls.filter((c) => c.method !== "GET");

async function confirmDelete(name: string) {
  fireEvent.click(
    body().getAllByRole("button", { name: "Delete" })[name === "alice" ? 0 : 1],
  );
  fireEvent.input(body().getByPlaceholderText(name), {
    target: { value: name },
  });
  await act(async () => {
    fireEvent.click(
      body().getAllByRole("button", { name: "Delete" }).slice(-1)[0],
    );
  });
}

test("lists the users from the API and marks the signed-in one", async () => {
  render(<UserManager />);
  await settle();
  expect(calls[0].url).toBe("/api/v1/users");
  body().getByText("alice");
  body().getByText("k-bob");
  body().getByText("you");
  const own = body().getAllByRole("button", {
    name: "Delete",
  })[0] as HTMLButtonElement;
  expect(own.disabled).toBe(true);
  expect(own.title).toBe("You cannot delete your own account");
});

test("deleting a user removes the row and sends one DELETE", async () => {
  render(<UserManager />);
  await settle();
  await confirmDelete("bob");
  await settle();
  expect(writes().map((c) => `${c.method} ${c.url}`)).toEqual([
    "DELETE /api/v1/users/u2",
  ]);
  expect(body().queryByText("k-bob")).toBeNull();
  expect(
    toasts.value.some((t) => t.message.includes('Deleted user "bob"')),
  ).toBe(true);
});

test("a failed delete puts the row back and reports the error", async () => {
  failWrites = true;
  render(<UserManager />);
  await settle();
  await confirmDelete("bob");
  await settle();
  body().getByText("k-bob");
  expect(toasts.value.some((t) => t.type === "error")).toBe(true);
});

test("a cancelled identity confirmation puts the row back without an error", async () => {
  const previous = setStepUpHandler(() => Promise.resolve("cancelled"));
  const fetchWrites = globalThis.fetch;
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    if ((init?.method ?? "GET") === "GET") return fetchWrites(input, init);
    calls.push({ method: init?.method ?? "", url: String(input), body: null });
    return new Response(
      JSON.stringify({
        error: {
          code: 428,
          message: "confirm your identity to continue",
          reason: "step_up_required",
          extra: { methods: ["password"], windowSeconds: 600 },
        },
      }),
      { status: 428, headers: { "Content-Type": "application/json" } },
    );
  }) as unknown as typeof globalThis.fetch;
  try {
    render(<UserManager />);
    await settle();
    await confirmDelete("bob");
    await settle();
    body().getByText("k-bob");
    expect(toasts.value).toEqual([]);
    // The confirm dialog stays open, ready for another try.
    body().getByPlaceholderText("bob");
  } finally {
    setStepUpHandler(previous);
  }
});

test("a second confirm while the delete is in flight sends nothing", async () => {
  holdWrites = true;
  render(<UserManager />);
  await settle();
  fireEvent.click(body().getAllByRole("button", { name: "Delete" })[1]);
  fireEvent.input(body().getByPlaceholderText("bob"), {
    target: { value: "bob" },
  });
  const confirm = body()
    .getAllByRole("button", { name: "Delete" })
    .slice(-1)[0];
  await act(async () => {
    fireEvent.click(confirm);
    fireEvent.click(confirm);
  });
  expect(writes()).toHaveLength(1);
  await act(async () => release?.());
  await settle();
});

test("a password under eight characters cannot be saved; a valid one is PUT", async () => {
  render(<UserManager />);
  await settle();
  fireEvent.click(
    body().getAllByRole("button", { name: "Change password" })[1],
  );
  const input = body().getByPlaceholderText("Minimum 8 characters");
  fireEvent.input(input, { target: { value: "short" } });
  body().getByText("Password must be at least 8 characters");
  const save = body().getByRole("button", {
    name: "Update password",
  }) as HTMLButtonElement;
  expect(save.disabled).toBe(true);
  fireEvent.input(input, { target: { value: "longenough1" } });
  expect(
    (
      body().getByRole("button", {
        name: "Update password",
      }) as HTMLButtonElement
    ).disabled,
  ).toBe(false);
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Update password" }));
  });
  await settle();
  expect(writes()).toHaveLength(1);
  expect(writes()[0].method).toBe("PUT");
  expect(writes()[0].url).toBe("/api/v1/users/u2/password");
  expect(JSON.parse(writes()[0].body ?? "{}")).toEqual({
    password: "longenough1",
  });
  expect(body().queryByRole("dialog")).toBeNull();
});

test("Escape closes the password dialog", async () => {
  render(<UserManager />);
  await settle();
  fireEvent.click(
    body().getAllByRole("button", { name: "Change password" })[0],
  );
  body().getByRole("dialog");
  fireEvent.keyDown(globalThis as unknown as Window, { key: "Escape" });
  expect(body().queryByRole("dialog")).toBeNull();
});

test("a failed load shows the error", async () => {
  globalThis.fetch = (async () =>
    new Response(
      JSON.stringify({ error: { code: 500, message: "no users" } }),
      {
        status: 500,
        headers: { "Content-Type": "application/json" },
      },
    )) as unknown as typeof globalThis.fetch;
  render(<UserManager />);
  await settle();
  body().getByText(/no users|Failed to load users/);
  expect(body().queryByText("No local users found")).toBeNull();
});

test("Create user opens the wizard", async () => {
  render(<UserManager />);
  await settle();
  fireEvent.click(body().getByRole("button", { name: "Create user" }));
  await settle();
  expect(body().getAllByText("Create user").length).toBeGreaterThan(1);
});

// ------------------------------------------------- passkeys (passkey plan U16)

const LINK = "https://k8s.example.com/enroll#one-time-token";
const EXPIRES = "2026-12-04T12:00:00Z";

interface PasskeyWorld {
  available?: boolean;
  health?: { ok: boolean; warnings: string[] };
  lastAdmin?: boolean;
}

/** A fetch for the passkey controls: three users (alice signed in with a
 * password, bob with two passkeys, carol awaiting enrollment), the
 * providers check, passkey health, bob's passkeys, link issue and revoke. */
function passkeyFetch(world: PasskeyWorld = {}) {
  const { available = true, health = { ok: true, warnings: [] } } = world;
  const json = (payload: unknown, status = 200) =>
    new Response(JSON.stringify(payload), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const method = init?.method ?? "GET";
    const url = String(input);
    calls.push({
      method,
      url,
      body: typeof init?.body === "string" ? init.body : null,
    });
    if (url === "/api/v1/users") {
      return json({
        data: [
          {
            ...users[0],
            signInMethod: "password",
            passkeyCount: 0,
            passkeyLastUsedAt: null,
          },
          {
            ...users[1],
            signInMethod: "passkey",
            passkeyCount: 2,
            passkeyLastUsedAt: "2026-12-01T09:00:00Z",
          },
          {
            id: "u3",
            username: "carol",
            k8sUsername: "k-carol",
            k8sGroups: [],
            roles: ["viewer"],
            signInMethod: "awaiting_enrollment",
            passkeyCount: 0,
            passkeyLastUsedAt: null,
          },
        ],
      });
    }
    if (url === "/api/v1/auth/providers") {
      return json({ data: [], metadata: { passkeysAvailable: available } });
    }
    if (url === "/api/v1/users/passkey-health") return json({ data: health });
    if (url === "/api/v1/users/u2/passkeys" && method === "GET") {
      return json({
        data: [
          {
            id: "pk1",
            name: "Laptop",
            provider: "iCloud Keychain",
            synced: true,
            createdAt: "2026-11-01T00:00:00Z",
            lastUsedAt: "2026-12-01T09:00:00Z",
          },
          {
            id: "pk2",
            name: "YubiKey",
            provider: "Yubico",
            synced: false,
            createdAt: "2026-11-02T00:00:00Z",
            lastUsedAt: null,
          },
        ],
      });
    }
    if (url.endsWith("/enrollment-link") && method === "POST") {
      return json({ data: { url: LINK, expiresAt: EXPIRES } }, 201);
    }
    if (method === "DELETE" && url.startsWith("/api/v1/users/u2/passkeys")) {
      if (world.lastAdmin) {
        return json(
          {
            error: {
              code: 409,
              message: "it would leave no admin able to sign in",
              reason: "last_admin_passkeys",
            },
          },
          409,
        );
      }
      return json({
        data: url.includes("enrollmentLink=1")
          ? { revoked: 2, enrollmentLink: { url: LINK, expiresAt: EXPIRES } }
          : { revoked: 1 },
      });
    }
    return json({ data: {} });
  }) as unknown as typeof globalThis.fetch;
}

const buttons = (name: string) => body().queryAllByRole("button", { name });

async function openBobsPasskeys() {
  render(<UserManager />);
  await settle();
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Passkeys" }));
  });
  await settle();
}

test("with passkeys available each user shows how they sign in, and a passkey user gets no password change", async () => {
  passkeyFetch();
  render(<UserManager />);
  await settle();
  body().getByText("Sign-in");
  body().getByText("Password");
  body().getByText("Passkeys (2)");
  body().getByText("Awaiting enrollment");
  // Not for alice herself: she enrolls from her account page.
  expect(buttons("Send enrollment link")).toHaveLength(2);
  expect(buttons("Passkeys")).toHaveLength(1);
  // alice and carol; bob signs in with a passkey (R14).
  expect(buttons("Change password")).toHaveLength(2);
});

test("AE4: with passkeys unavailable there is no sign-in column, link control or passkeys action", async () => {
  passkeyFetch({ available: false });
  render(<UserManager />);
  await settle();
  body().getByText("carol");
  expect(body().queryByText("Sign-in")).toBeNull();
  expect(body().queryByText("Awaiting enrollment")).toBeNull();
  expect(buttons("Send enrollment link")).toHaveLength(0);
  expect(buttons("Passkeys")).toHaveLength(0);
  expect(buttons("Change password")).toHaveLength(3);
});

test("Send enrollment link issues one and shows it to copy", async () => {
  passkeyFetch();
  render(<UserManager />);
  await settle();
  await act(async () => {
    fireEvent.click(buttons("Send enrollment link")[1]);
  });
  await settle();
  expect(writes().map((c) => `${c.method} ${c.url}`)).toEqual([
    "POST /api/v1/users/u3/enrollment-link",
  ]);
  const shown = body().getByLabelText(
    "Enrollment link for carol",
  ) as HTMLInputElement;
  expect(shown.value).toBe(LINK);
  body().getByTestId("enrollment-link-dialog");
});

test("the passkeys dialog lists a user's passkeys and removes one after a confirm", async () => {
  passkeyFetch();
  await openBobsPasskeys();
  body().getByText("Laptop");
  body().getByText(/Yubico · this device only · never used/);
  fireEvent.click(buttons("Remove")[0]);
  body().getByText('Remove passkey "Laptop"');
  await act(async () => {
    fireEvent.click(buttons("Remove").slice(-1)[0]);
  });
  await settle();
  expect(writes().map((c) => `${c.method} ${c.url}`)).toEqual([
    "DELETE /api/v1/users/u2/passkeys/pk1",
  ]);
  expect(toasts.value.map((t) => t.message)).toContain(
    'Removed passkey "Laptop"',
  );
  // The list refreshes so bob's count follows the change.
  expect(calls.filter((c) => c.url === "/api/v1/users")).toHaveLength(2);
  expect(body().queryByText('Remove passkey "Laptop"')).toBeNull();
});

async function removeAll() {
  fireEvent.click(body().getByRole("button", { name: "Remove all passkeys" }));
  fireEvent.input(body().getByPlaceholderText("bob"), {
    target: { value: "bob" },
  });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Remove all" }));
  });
  await settle();
}

test("removing all passkeys issues a new enrollment link by default and shows it", async () => {
  passkeyFetch();
  await openBobsPasskeys();
  await removeAll();
  expect(writes().map((c) => `${c.method} ${c.url}`)).toEqual([
    "DELETE /api/v1/users/u2/passkeys?enrollmentLink=1",
  ]);
  const shown = body().getByLabelText(
    "Enrollment link for bob",
  ) as HTMLInputElement;
  expect(shown.value).toBe(LINK);
});

test("removing all passkeys without a link sends no link request", async () => {
  passkeyFetch();
  await openBobsPasskeys();
  fireEvent.click(body().getByLabelText("Issue a new enrollment link with it"));
  await removeAll();
  expect(writes().map((c) => `${c.method} ${c.url}`)).toEqual([
    "DELETE /api/v1/users/u2/passkeys",
  ]);
  expect(body().queryByLabelText("Enrollment link for bob")).toBeNull();
});

test("the last-admin refusal explains the way out", async () => {
  passkeyFetch({ lastAdmin: true });
  await openBobsPasskeys();
  fireEvent.click(body().getByLabelText("Issue a new enrollment link with it"));
  await removeAll();
  body().getByText(/bob is the only admin who can sign in/);
  expect(body().queryByLabelText("Enrollment link for bob")).toBeNull();
});

test("R3: the passkey health warnings show as a banner, even while passkeys are unavailable", async () => {
  const warning =
    "2 local account(s) have no password and can sign in only with a passkey.";
  passkeyFetch({
    available: false,
    health: { ok: false, warnings: [warning] },
  });
  render(<UserManager />);
  await settle();
  body().getByText("Some passkeys cannot be used");
  body().getByText(warning);
});

test("a healthy passkey configuration shows no banner", async () => {
  passkeyFetch();
  render(<UserManager />);
  await settle();
  body().getByText("carol");
  expect(body().queryByText("Some passkeys cannot be used")).toBeNull();
});
