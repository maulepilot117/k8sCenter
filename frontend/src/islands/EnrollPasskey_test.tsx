import { afterEach, beforeEach, expect, test } from "bun:test";
import { getAccessToken, setAccessToken } from "@/lib/api.ts";
import {
  act,
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * The enrollment page (passkey plan U13, R10–R12, KTD11): it reads the
 * link's token from the fragment, strips it from the URL, checks the link,
 * and registers a passkey that signs the holder in.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: EnrollPasskey } = await import("./EnrollPasskey.tsx");

interface Call {
  url: string;
  body: Record<string, unknown>;
}
let calls: Call[] = [];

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

const CREATION = {
  publicKey: {
    challenge: "AQID",
    user: { id: "BAU", name: "bob", displayName: "bob" },
  },
};
const LINK_INVALID =
  "this enrollment link is invalid or has expired; ask an administrator for a new one";

/**
 * The server. begin answers with ceremonies c1, c2, ... unless `begin`
 * overrides it; finish answers with `finish`.
 */
function stubServer(
  opts: {
    begin?: () => Response;
    finish?: () => Response;
    managed?: boolean;
  } = {},
) {
  let ceremonies = 0;
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    calls.push({
      url,
      body: typeof init?.body === "string" ? JSON.parse(init.body) : {},
    });
    if (url.endsWith("/enroll/begin")) {
      if (opts.begin) return opts.begin();
      ceremonies++;
      return data({ ceremonyId: `c${ceremonies}`, options: CREATION });
    }
    if (url.endsWith("/enroll/finish")) {
      return opts.finish
        ? opts.finish()
        : data({ accessToken: "enrolled", expiresIn: 900 });
    }
    if (url.endsWith("/auth/me/passkeys/accepted")) {
      return data({ rpId: "localhost", userId: "dQ", credentialIds: ["aw"] });
    }
    if (url.endsWith("/auth/me"))
      return data({
        user: { id: "member", roles: [] },
        managedAccess: opts.managed,
        rbac: null,
      });
    throw new Error(`unexpected ${url}`);
  }) as unknown as typeof globalThis.fetch;
}

/** What the page told the password manager it still accepts. */
let signalled: unknown[] = [];

const paths = () => calls.map((c) => new URL(c.url, "http://x").pathname);

/** A secure context whose create() runs `create`. */
function installWebAuthn(
  create: () => Promise<unknown> = () =>
    Promise.resolve({ toJSON: () => ({ id: "new" }) }),
) {
  Object.defineProperty(globalThis, "isSecureContext", {
    value: true,
    configurable: true,
  });
  Object.defineProperty(globalThis, "PublicKeyCredential", {
    value: Object.assign(() => {}, {
      signalAllAcceptedCredentials: (o: unknown) => {
        signalled.push(o);
        return Promise.resolve();
      },
    }),
    configurable: true,
  });
  Object.defineProperty(navigator, "credentials", {
    value: { create, get: () => Promise.reject(new Error("unused")) },
    configurable: true,
  });
}

beforeEach(() => {
  calls = [];
  signalled = [];
  setAccessToken(null);
});
afterEach(() => {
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

/** Opens /enroll with fragment and renders the page. */
async function open(fragment: string) {
  history.pushState({}, "", `/enroll${fragment}`);
  render(<EnrollPasskey />);
  await settle();
}

async function create() {
  fireEvent.submit(body().getByRole("button", { name: "Create passkey" }));
  await settle();
}

test("a link with no token says it is invalid and asks the server nothing", async () => {
  installWebAuthn();
  stubServer();
  await open("");
  body().getByText(/This enrollment link is invalid or has expired/);
  expect(calls).toEqual([]);
});

test("the token is read from the fragment, removed from the URL, and checked", async () => {
  installWebAuthn();
  stubServer();
  await open("#tok-123");
  expect(location.hash).toBe("");
  expect(location.href).not.toContain("tok-123");
  expect(paths()).toEqual(["/api/v1/auth/passkey/enroll/begin"]);
  expect(calls[0].body).toEqual({ token: "tok-123" });
  body().getByRole("button", { name: "Create passkey" });
  body().getByText(/signs in with passkeys only/);
});

/** A server whose begin answers by the link's token; finish is refused. */
function stubBeginByToken(
  answers: Record<string, () => Response | Promise<Response>>,
  finish: () => Response | Promise<Response> = () =>
    failure(400, "the passkey could not be verified"),
) {
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const body = typeof init?.body === "string" ? JSON.parse(init.body) : {};
    calls.push({ url: String(input), body });
    if (String(input).endsWith("/enroll/finish")) return finish();
    const answer = answers[body.token as string];
    if (!answer) throw new Error(`unexpected ${String(input)}`);
    return answer();
  }) as unknown as typeof globalThis.fetch;
}

/** Opens a link over the page: only the fragment changes, nothing reloads. */
async function openOver(fragment: string) {
  history.pushState({}, "", `/enroll${fragment}`);
  await act(async () => {
    globalThis.dispatchEvent(new Event("hashchange"));
  });
  await settle();
}

test("a link opened over the page is read too, and removed from the URL", async () => {
  installWebAuthn();
  stubBeginByToken({
    used: () => failure(400, LINK_INVALID),
    fresh: () => data({ ceremonyId: "c1", options: CREATION }),
  });
  await open("#used");
  body().getByText(/This enrollment link is invalid or has expired/);

  await openOver("#fresh");
  expect(location.hash).toBe("");
  expect(calls.map((c) => c.body)).toEqual([
    { token: "used" },
    { token: "fresh" },
  ]);
  body().getByRole("button", { name: "Create passkey" });
  expect(body().queryByText(/invalid or has expired/)).toBeNull();
});

test("an older link answering late does not replace the newer one", async () => {
  installWebAuthn();
  let answerOld: (res: Response) => void = () => {};
  stubBeginByToken({
    old: () => new Promise<Response>((resolve) => (answerOld = resolve)),
    fresh: () => data({ ceremonyId: "c1", options: CREATION }),
  });
  await open("#old");
  await openOver("#fresh");
  body().getByRole("button", { name: "Create passkey" });

  await act(async () => answerOld(failure(400, LINK_INVALID)));
  await settle();
  body().getByRole("button", { name: "Create passkey" });
  expect(body().queryByText(/invalid or has expired/)).toBeNull();
});

test("the passkey is created for the newer link even when the older one answers late", async () => {
  installWebAuthn();
  let answerOld: (res: Response) => void = () => {};
  stubBeginByToken({
    old: () => new Promise<Response>((resolve) => (answerOld = resolve)),
    fresh: () => data({ ceremonyId: "c-fresh", options: CREATION }),
  });
  await open("#old");
  await openOver("#fresh");
  await act(async () =>
    answerOld(data({ ceremonyId: "c-old", options: CREATION })),
  );
  await settle();

  await create();
  const [finish] = calls.filter((c) => c.url.endsWith("/enroll/finish"));
  expect(finish.body).toMatchObject({ token: "fresh", ceremonyId: "c-fresh" });
});

const createButton = () =>
  body().getByRole("button", { name: "Create passkey" }) as HTMLButtonElement;

test("an attempt on the older link stops when a newer link opens during its passkey prompt", async () => {
  let answerPrompt: (credential: unknown) => void = () => {};
  installWebAuthn(() => new Promise((resolve) => (answerPrompt = resolve)));
  stubBeginByToken({
    old: () => data({ ceremonyId: "c-old", options: CREATION }),
    fresh: () => data({ ceremonyId: "c-fresh", options: CREATION }),
  });
  await open("#old");
  await create();
  await openOver("#fresh");
  expect(createButton().disabled).toBe(false);

  await act(async () => answerPrompt({ toJSON: () => ({ id: "new" }) }));
  await settle();
  // The old link is neither finished nor redeemed into a session.
  expect(calls.some((c) => c.url.endsWith("/enroll/finish"))).toBe(false);
  expect(getAccessToken()).toBeNull();
  expect(location.pathname).toBe("/enroll");
  expect(createButton().disabled).toBe(false);
});

test("a failure on the older link after a newer one opened neither shows nor retries it", async () => {
  installWebAuthn();
  let answerFinish: (res: Response) => void = () => {};
  stubBeginByToken(
    {
      old: () => data({ ceremonyId: "c-old", options: CREATION }),
      fresh: () => data({ ceremonyId: "c-fresh", options: CREATION }),
    },
    () => new Promise<Response>((resolve) => (answerFinish = resolve)),
  );
  await open("#old");
  await create();
  await openOver("#fresh");

  await act(async () =>
    answerFinish(failure(400, "the passkey could not be verified")),
  );
  await settle();
  expect(
    calls.filter((c) => c.url.endsWith("/enroll/begin")).map((c) => c.body),
  ).toEqual([{ token: "old" }, { token: "fresh" }]);
  expect(body().queryByText("the passkey could not be verified")).toBeNull();
  expect(createButton().disabled).toBe(false);
});

test("the older link finishing after a newer one opened does not sign in with it", async () => {
  installWebAuthn();
  let answerFinish: (res: Response) => void = () => {};
  stubBeginByToken(
    {
      old: () => data({ ceremonyId: "c-old", options: CREATION }),
      fresh: () => data({ ceremonyId: "c-fresh", options: CREATION }),
    },
    () => new Promise<Response>((resolve) => (answerFinish = resolve)),
  );
  await open("#old");
  await create();
  await openOver("#fresh");

  await act(async () =>
    answerFinish(data({ accessToken: "old-session", expiresIn: 900 })),
  );
  await settle();
  expect(getAccessToken()).toBeNull();
  expect(location.pathname).toBe("/enroll");
  expect(createButton().disabled).toBe(false);
});

test("a newer link clears the message an attempt on the older one left", async () => {
  installWebAuthn();
  stubBeginByToken({
    first: () => data({ ceremonyId: "c1", options: CREATION }),
    second: () => data({ ceremonyId: "c2", options: CREATION }),
  });
  await open("#first");
  await create();
  body().getByText("the passkey could not be verified");

  await openOver("#second");
  body().getByRole("button", { name: "Create passkey" });
  expect(body().queryByText("the passkey could not be verified")).toBeNull();
});

test("a link the server refuses says it is invalid", async () => {
  installWebAuthn();
  stubServer({ begin: () => failure(400, LINK_INVALID) });
  await open("#used");
  body().getByText(/This enrollment link is invalid or has expired/);
  expect(body().queryByRole("button", { name: "Create passkey" })).toBeNull();
});

test("a link that cannot be checked says so rather than calling it invalid", async () => {
  installWebAuthn();
  // Only a 400 means the link itself was refused.
  stubServer({
    begin: () => failure(503, "could not read the enrollment link; try again"),
  });
  await open("#tok");
  body().getByText(/Could not check this enrollment link/);
});

test("a browser that cannot create passkeys is told so, and the token is still removed", async () => {
  stubServer();
  await open("#tok");
  body().getByText(/This browser cannot create a passkey here/);
  expect(location.hash).toBe("");
  expect(calls).toEqual([]);
});

test("creating the passkey sends it with the token and name, signs in and syncs", async () => {
  installWebAuthn();
  stubServer();
  await open("#tok");
  fireEvent.input(body().getByLabelText("Passkey name"), {
    target: { value: "Work laptop" },
  });
  await create();
  const finish = calls.find((c) => c.url.endsWith("/enroll/finish"));
  expect(finish?.body).toEqual({
    token: "tok",
    ceremonyId: "c1",
    credential: { id: "new" },
    name: "Work laptop",
  });
  expect(getAccessToken()).toBe("enrolled");
  expect(signalled).toEqual([
    { rpId: "localhost", userId: "dQ", allAcceptedCredentialIds: ["aw"] },
  ]);
  expect(location.pathname).toBe("/");
});

test("enrollment links open the managed access page for managed sessions", async () => {
  installWebAuthn();
  stubServer({ managed: true });
  await open("#tok");
  await create();
  expect(location.pathname).toBe("/settings/access");
});

test("a dismissed prompt shows nothing and keeps the same ceremony", async () => {
  let attempts = 0;
  installWebAuthn(() =>
    ++attempts === 1
      ? Promise.reject(new DOMException("no", "NotAllowedError"))
      : Promise.resolve({ toJSON: () => ({ id: "new" }) }),
  );
  stubServer();
  await open("#tok");
  await create();
  expect(body().queryByText(/Could not/)).toBeNull();
  expect(paths()).toEqual(["/api/v1/auth/passkey/enroll/begin"]);

  await create();
  const finish = calls.find((c) => c.url.endsWith("/enroll/finish"));
  expect(finish?.body.ceremonyId).toBe("c1");
});

test("a passkey the server refuses shows its message and starts a fresh ceremony", async () => {
  installWebAuthn();
  stubServer({
    finish: () => failure(400, "the passkey could not be verified"),
  });
  await open("#tok");
  await create();
  body().getByText("the passkey could not be verified");
  expect(paths().filter((p) => p.endsWith("/enroll/begin"))).toHaveLength(2);
  expect(location.pathname).toBe("/enroll");

  // The next attempt uses the fresh ceremony.
  await create();
  const finishes = calls.filter((c) => c.url.endsWith("/enroll/finish"));
  expect(finishes.map((f) => f.body.ceremonyId)).toEqual(["c1", "c2"]);
});

test("a link used or replaced in the meantime says it is invalid", async () => {
  installWebAuthn();
  stubServer({ finish: () => failure(400, LINK_INVALID) });
  await open("#tok");
  await create();
  body().getByText(/This enrollment link is invalid or has expired/);
  expect(body().queryByRole("button", { name: "Create passkey" })).toBeNull();
});

test("a device that cannot create the passkey says so", async () => {
  installWebAuthn(() =>
    Promise.reject(new DOMException("bad", "InvalidStateError")),
  );
  stubServer();
  await open("#tok");
  await create();
  body().getByText("Could not create a passkey on this device");
});
