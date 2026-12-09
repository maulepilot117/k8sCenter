import { afterEach, expect, test } from "bun:test";
import { ApiError, setAccessToken } from "./api.ts";
import {
  abortConditional,
  type BrowserCredential,
  base64urlToBytes,
  bytesToBase64url,
  conditionalAvailable,
  creationOptions,
  credentialJSON,
  isPasskeyCancelled,
  type PasskeyEnv,
  passkeysSupported,
  postPublic,
  requestOptions,
  signalRemovedPasskey,
  signInWithAutofill,
  signInWithPasskey,
  syncAcceptedPasskeys,
} from "./passkey.ts";

// --- a fake fetch ---------------------------------------------------------

interface Call {
  path: string;
  method: string;
  headers: Headers;
  body: unknown;
}

let calls: Call[] = [];
const original = globalThis.fetch;

/** Answers each request from routes, keyed by "METHOD /api/path". */
function stubFetch(routes: Record<string, () => Response>) {
  calls = [];
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    calls.push({
      path,
      method,
      headers: new Headers(init?.headers),
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    });
    const route = routes[`${method} ${path}`];
    if (!route) throw new Error(`unexpected ${method} ${path}`);
    return Promise.resolve(route());
  }) as typeof globalThis.fetch;
}

/** The ApiError p rejects with; fails the test when p resolves. */
async function rejection(p: Promise<unknown>): Promise<ApiError> {
  try {
    await p;
  } catch (e) {
    return e as ApiError;
  }
  throw new Error("expected a rejection");
}

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

afterEach(() => {
  globalThis.fetch = original;
  abortConditional();
  setAccessToken(null);
});

// --- a fake browser -----------------------------------------------------------

const ASSERTION = {
  publicKey: {
    challenge: "AQID",
    rpId: "example.com",
    allowCredentials: [],
  },
};

/** A credential whose toJSON is recognisable. */
function credential(tag: string): BrowserCredential {
  return {
    id: tag,
    rawId: new ArrayBuffer(0),
    type: "public-key",
    response: { clientDataJSON: new ArrayBuffer(0) },
    toJSON: () => ({ id: tag }),
  };
}

interface FakeBrowser {
  env: PasskeyEnv;
  gets: Array<Record<string, unknown>>;
  unknown: unknown[];
  accepted: unknown[];
}

/**
 * A secure context with WebAuthn and the Signal API. A get() with
 * conditional mediation waits until its signal aborts; any other resolves
 * with a credential named for its order.
 */
function fakeBrowser(
  opts: { signalApi?: boolean; signalFails?: boolean } = {},
): FakeBrowser {
  const b: FakeBrowser = { env: {}, gets: [], unknown: [], accepted: [] };
  const statics = Object.assign(() => {}, {
    isConditionalMediationAvailable: () => Promise.resolve(true),
    ...(opts.signalApi === false
      ? {}
      : {
          signalUnknownCredential: (o: unknown) => {
            b.unknown.push(o);
            return opts.signalFails
              ? Promise.reject(new Error("denied"))
              : Promise.resolve();
          },
          signalAllAcceptedCredentials: (o: unknown) => {
            b.accepted.push(o);
            return opts.signalFails
              ? Promise.reject(new Error("denied"))
              : Promise.resolve();
          },
        }),
  });
  b.env = {
    isSecureContext: true,
    PublicKeyCredential: statics,
    navigator: {
      credentials: {
        create: () => Promise.resolve(credential("created")),
        get: (o: unknown) => {
          const options = o as Record<string, unknown>;
          b.gets.push(options);
          if (options.mediation === "conditional") {
            const signal = options.signal as AbortSignal;
            return new Promise((_, reject) => {
              signal.addEventListener("abort", () =>
                reject(new DOMException("aborted", "AbortError")),
              );
            });
          }
          return Promise.resolve(credential(`picked-${b.gets.length}`));
        },
      },
    },
  };
  return b;
}

const SIGN_IN = {
  "POST /api/v1/auth/passkey/login/begin": () =>
    json(200, { data: { ceremonyId: "c-1", options: ASSERTION } }),
  "POST /api/v1/auth/passkey/login/finish": () =>
    json(200, { data: { accessToken: "tok", expiresIn: 900 } }),
};

// --- feature detection ------------------------------------------------------

test("passkeys need a secure context and WebAuthn", () => {
  const { env } = fakeBrowser();
  expect(passkeysSupported(env)).toBe(true);
  expect(passkeysSupported({ ...env, isSecureContext: false })).toBe(false);
  expect(passkeysSupported({ ...env, PublicKeyCredential: undefined })).toBe(
    false,
  );
  expect(passkeysSupported({ ...env, navigator: {} })).toBe(false);
});

test("autofill is offered only where the browser supports it", async () => {
  const { env } = fakeBrowser();
  expect(await conditionalAvailable(env)).toBe(true);
  expect(await conditionalAvailable({ ...env, isSecureContext: false })).toBe(
    false,
  );
  const statics = Object.assign(() => {}, {
    isConditionalMediationAvailable: () => Promise.reject(new Error("no")),
  });
  expect(
    await conditionalAvailable({ ...env, PublicKeyCredential: statics }),
  ).toBe(false);
});

// --- encoding -----------------------------------------------------------

test("base64url round-trips every byte without padding", () => {
  const all = Uint8Array.from({ length: 256 }, (_, i) => i);
  for (const len of [0, 1, 2, 3, 4, 31, 32, 256]) {
    const bytes = all.slice(0, len);
    const enc = bytesToBase64url(bytes);
    expect(enc).not.toMatch(/[+/=]/);
    expect(Array.from(base64urlToBytes(enc))).toEqual(Array.from(bytes));
  }
  expect(bytesToBase64url(new Uint8Array([0xfb, 0xff]))).toBe("-_8");
});

test("options use the browser's JSON helpers when it has them", () => {
  const statics = Object.assign(() => {}, {
    parseCreationOptionsFromJSON: (j: unknown) => ({ parsed: j }),
    parseRequestOptionsFromJSON: (j: unknown) => ({ parsed: j }),
  });
  const env = { PublicKeyCredential: statics };
  expect(creationOptions({ a: 1 }, env)).toEqual({ parsed: { a: 1 } });
  expect(requestOptions({ b: 2 }, env)).toEqual({ parsed: { b: 2 } });
});

test("without the helpers, binary fields are decoded and the rest kept", () => {
  const created = creationOptions(
    {
      challenge: "AQID",
      user: { id: "BAU", name: "root" },
      excludeCredentials: [{ type: "public-key", id: "Bgc" }],
      timeout: 60000,
    },
    {},
  ) as Record<string, unknown>;
  expect(Array.from(created.challenge as Uint8Array)).toEqual([1, 2, 3]);
  const user = created.user as Record<string, unknown>;
  expect(Array.from(user.id as Uint8Array)).toEqual([4, 5]);
  expect(user.name).toBe("root");
  const excluded = created.excludeCredentials as Array<Record<string, unknown>>;
  expect(Array.from(excluded[0].id as Uint8Array)).toEqual([6, 7]);
  expect(excluded[0].type).toBe("public-key");
  expect(created.timeout).toBe(60000);

  const requested = requestOptions(
    {
      challenge: "AQID",
      allowCredentials: [{ type: "public-key", id: "CAk" }],
    },
    {},
  ) as Record<string, unknown>;
  const allowed = requested.allowCredentials as Array<Record<string, unknown>>;
  expect(Array.from(allowed[0].id as Uint8Array)).toEqual([8, 9]);
  expect(
    (requestOptions({ challenge: "AQID" }, {}) as Record<string, unknown>)
      .allowCredentials,
  ).toBeUndefined();
});

test("credentials are sent in the toJSON form, built by hand when missing", () => {
  expect(credentialJSON(credential("x"))).toEqual({ id: "x" });

  const bytes = (...b: number[]) => new Uint8Array(b).buffer;
  expect(
    credentialJSON({
      id: "AQ",
      rawId: bytes(1),
      type: "public-key",
      authenticatorAttachment: "platform",
      response: {
        clientDataJSON: bytes(2),
        attestationObject: bytes(3),
        getTransports: () => ["internal"],
      },
      getClientExtensionResults: () => ({ credProps: { rk: true } }),
    }),
  ).toEqual({
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    authenticatorAttachment: "platform",
    clientExtensionResults: { credProps: { rk: true } },
    response: {
      clientDataJSON: "Ag",
      attestationObject: "Aw",
      transports: ["internal"],
    },
  });
  expect(
    credentialJSON({
      id: "AQ",
      rawId: bytes(1),
      type: "public-key",
      response: {
        clientDataJSON: bytes(2),
        authenticatorData: bytes(4),
        signature: bytes(5),
        userHandle: bytes(6),
      },
    }),
  ).toEqual({
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    authenticatorAttachment: undefined,
    clientExtensionResults: {},
    response: {
      clientDataJSON: "Ag",
      authenticatorData: "BA",
      signature: "BQ",
      userHandle: "Bg",
    },
  });
});

test("a toJSON form that is already base64url text is sent unchanged", () => {
  // Chrome's own passkeys: every binary field is text, so nothing moves.
  const registration = {
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    authenticatorAttachment: "platform",
    clientExtensionResults: { credProps: { rk: true } },
    response: {
      clientDataJSON: "Ag",
      attestationObject: "Aw",
      authenticatorData: "BA",
      publicKey: "BQ",
      publicKeyAlgorithm: -7,
      transports: ["internal"],
    },
  };
  const assertion = {
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    clientExtensionResults: {},
    response: {
      clientDataJSON: "Ag",
      authenticatorData: "BA",
      signature: "BQ",
      userHandle: null,
    },
  };
  for (const json of [registration, assertion]) {
    const cred = {
      ...credential("AQ"),
      toJSON: () => structuredClone(json),
    } as BrowserCredential;
    expect(credentialJSON(cred)).toEqual(json);
  }
});

test("a toJSON form with raw bytes is sent as base64url text", () => {
  // A password manager that creates the passkey can hand back its own
  // credential, whose toJSON() leaves binary fields as bytes.
  const cred = {
    id: "AQ",
    rawId: new Uint8Array([1]).buffer,
    type: "public-key",
    response: { clientDataJSON: new Uint8Array([2]).buffer },
    toJSON: () => ({
      id: "AQ",
      rawId: new Uint8Array([1]).buffer,
      type: "public-key",
      response: {
        clientDataJSON: new Uint8Array([9, 2, 9]).subarray(1, 2),
        attestationObject: [3],
        authenticatorData: new DataView(new Uint8Array([4]).buffer),
        publicKey: "+/8=",
        transports: ["internal"],
      },
    }),
  } as BrowserCredential;
  expect(credentialJSON(cred)).toEqual({
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    response: {
      clientDataJSON: "Ag",
      attestationObject: "Aw",
      authenticatorData: "BA",
      publicKey: "-_8",
      transports: ["internal"],
    },
  });
});

test("an unreadable toJSON field is read again from the credential", () => {
  const unreadable = { length: 1 };
  const json = () => ({
    id: "AQ",
    rawId: unreadable,
    type: "public-key",
    response: {
      clientDataJSON: unreadable,
      attestationObject: unreadable,
      authenticatorData: unreadable,
      publicKey: unreadable,
    },
  });
  const bytes = (b: number) => new Uint8Array([b]).buffer;
  const withGetters = {
    id: "AQ",
    rawId: bytes(1),
    type: "public-key",
    response: {
      clientDataJSON: bytes(2),
      attestationObject: bytes(3),
      getAuthenticatorData: () => bytes(4),
      getPublicKey: () => bytes(5),
    },
    toJSON: json,
  } as BrowserCredential;
  expect(credentialJSON(withGetters)).toEqual({
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    response: {
      clientDataJSON: "Ag",
      attestationObject: "Aw",
      authenticatorData: "BA",
      publicKey: "BQ",
    },
  });

  // Without the getters, the two registration fields the server never
  // checks are left out rather than sent unreadable.
  const withoutGetters = {
    ...withGetters,
    response: { clientDataJSON: bytes(2), attestationObject: bytes(3) },
  } as BrowserCredential;
  expect(credentialJSON(withoutGetters)).toEqual({
    id: "AQ",
    rawId: "AQ",
    type: "public-key",
    response: { clientDataJSON: "Ag", attestationObject: "Aw" },
  });

  // A sign-in's signature is checked, so an unreadable one is sent as it
  // came for the server to refuse, never dropped.
  const signIn = {
    id: "AQ",
    rawId: bytes(1),
    type: "public-key",
    response: { clientDataJSON: bytes(2), authenticatorData: bytes(4) },
    toJSON: () => ({
      id: "AQ",
      rawId: "AQ",
      type: "public-key",
      response: {
        clientDataJSON: "Ag",
        authenticatorData: "BA",
        signature: unreadable,
      },
    }),
  } as BrowserCredential;
  expect(
    (credentialJSON(signIn) as { response: Record<string, unknown> }).response
      .signature,
  ).toEqual(unreadable);
});

test("a dismissed or aborted ceremony is a cancellation", () => {
  expect(isPasskeyCancelled(new DOMException("x", "NotAllowedError"))).toBe(
    true,
  );
  expect(isPasskeyCancelled(new DOMException("x", "AbortError"))).toBe(true);
  expect(isPasskeyCancelled(new DOMException("x", "SecurityError"))).toBe(
    false,
  );
  expect(isPasskeyCancelled(null)).toBe(false);
});

// --- public endpoints -----------------------------------------------------------

test("public calls send the passkey headers and report the server's message", async () => {
  stubFetch({
    "POST /api/v1/auth/passkey/enroll/begin": () =>
      json(400, { error: { code: 400, message: "this link is invalid" } }),
  });
  const err = await rejection(
    postPublic("/v1/auth/passkey/enroll/begin", {
      token: "t",
    }),
  );
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(400);
  expect(err.detail).toBe("this link is invalid");
  expect(calls).toHaveLength(1);
  expect(calls[0].headers.get("X-Requested-With")).toBe("XMLHttpRequest");
  expect(calls[0].headers.get("Content-Type")).toBe("application/json");
  expect(calls[0].body).toEqual({ token: "t" });

  // A failed sign-in is not a session to refresh.
  stubFetch({
    "POST /api/v1/auth/passkey/login/finish": () =>
      json(401, { error: { code: 401, message: "passkey sign-in failed" } }),
  });
  const failed = await rejection(
    postPublic("/v1/auth/passkey/login/finish", {}),
  );
  expect(failed.status).toBe(401);
  expect(calls.map((c) => c.path)).toEqual([
    "/api/v1/auth/passkey/login/finish",
  ]);

  stubFetch({
    "POST /api/v1/x": () =>
      new Response("<html>bad gateway</html>", { status: 502 }),
  });
  expect((await rejection(postPublic("/v1/x", {}))).status).toBe(502);
});

// --- sign-in -----------------------------------------------------------------

test("the button sign-in sends the chosen passkey to finish", async () => {
  const b = fakeBrowser();
  stubFetch(SIGN_IN);
  expect(await signInWithPasskey(b.env)).toEqual({
    accessToken: "tok",
    expiresIn: 900,
  });
  expect(calls[1].body).toEqual({
    ceremonyId: "c-1",
    credential: { id: "picked-1" },
  });
  expect(b.gets[0].mediation).toBeUndefined();
});

test("starting the button ceremony aborts a pending autofill request", async () => {
  const b = fakeBrowser();
  stubFetch(SIGN_IN);
  const autofill = signInWithAutofill(b.env);
  // Let the autofill request reach the browser.
  while (b.gets.length === 0) await Promise.resolve();
  expect(b.gets[0].mediation).toBe("conditional");
  const pending = b.gets[0].signal as AbortSignal;

  const tokens = await signInWithPasskey(b.env);
  expect(pending.aborted).toBe(true);
  expect(await autofill).toBeNull();
  expect(tokens.accessToken).toBe("tok");
  expect(b.gets[1].mediation).toBeUndefined();
  // Only the button ceremony finished.
  expect(calls.filter((c) => c.path.endsWith("/finish"))).toHaveLength(1);
});

test("an autofill failure that is not an abort is reported", async () => {
  const b = fakeBrowser();
  stubFetch({
    "POST /api/v1/auth/passkey/login/begin": () =>
      json(429, { error: { code: 429, message: "too many" } }),
  });
  const err = await rejection(signInWithAutofill(b.env));
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(429);
});

// --- the Signal API ---------------------------------------------------------------

const ACCEPTED = {
  rpId: "example.com",
  userId: "dXNlcg",
  credentialIds: ["a2V5MQ", "a2V5Mg"],
};

test("after sign-in the password manager gets exactly the server's current passkeys", async () => {
  const b = fakeBrowser();
  setAccessToken("tok");
  stubFetch({
    "GET /api/v1/auth/me/passkeys/accepted": () =>
      json(200, { data: ACCEPTED }),
  });
  await syncAcceptedPasskeys(b.env);
  expect(b.accepted).toEqual([
    {
      rpId: "example.com",
      userId: "dXNlcg",
      allAcceptedCredentialIds: ["a2V5MQ", "a2V5Mg"],
    },
  ]);
});

test("an empty list is never signalled", async () => {
  const b = fakeBrowser();
  setAccessToken("tok");
  for (const data of [
    { ...ACCEPTED, credentialIds: [] },
    { ...ACCEPTED, userId: "" },
  ]) {
    stubFetch({
      "GET /api/v1/auth/me/passkeys/accepted": () => json(200, { data }),
    });
    await syncAcceptedPasskeys(b.env);
  }
  expect(b.accepted).toEqual([]);
});

test("without the Signal API nothing is fetched or signalled", async () => {
  const b = fakeBrowser({ signalApi: false });
  stubFetch({});
  await syncAcceptedPasskeys(b.env);
  await signalRemovedPasskey("a2V5MQ", b.env);
  expect(calls).toEqual([]);
});

test("signalling never throws", async () => {
  const b = fakeBrowser({ signalFails: true });
  setAccessToken("tok");
  stubFetch({
    "GET /api/v1/auth/me/passkeys/accepted": () =>
      json(503, { error: { code: 503, message: "down" } }),
  });
  await syncAcceptedPasskeys(b.env);
  stubFetch({
    "GET /api/v1/auth/me/passkeys/accepted": () =>
      json(200, { data: ACCEPTED }),
  });
  await signalRemovedPasskey("a2V5Mw", b.env);
  expect(b.unknown).toHaveLength(1);
  expect(b.accepted).toHaveLength(1);
});

test("removing a passkey names it to the password manager, then re-syncs", async () => {
  const b = fakeBrowser();
  setAccessToken("tok");
  stubFetch({
    "GET /api/v1/auth/me/passkeys/accepted": () =>
      json(200, { data: ACCEPTED }),
  });
  await signalRemovedPasskey("a2V5Mw", b.env);
  expect(b.unknown).toEqual([{ rpId: "example.com", credentialId: "a2V5Mw" }]);
  expect(b.accepted).toHaveLength(1);
});

test("a removal whose accepted list cannot be read signals nothing and does not throw", async () => {
  const b = fakeBrowser();
  setAccessToken("tok");
  stubFetch({
    "GET /api/v1/auth/me/passkeys/accepted": () =>
      json(503, { error: { code: 503, message: "down" } }),
  });
  await signalRemovedPasskey("a2V5Mw", b.env);
  expect(b.unknown).toEqual([]);
  expect(b.accepted).toEqual([]);
});

test("a browser with only signalUnknownCredential still names the removed passkey", async () => {
  const b = fakeBrowser();
  const statics = b.env.PublicKeyCredential as Record<string, unknown>;
  delete statics.signalAllAcceptedCredentials;
  setAccessToken("tok");
  stubFetch({
    "GET /api/v1/auth/me/passkeys/accepted": () =>
      json(200, { data: ACCEPTED }),
  });
  await signalRemovedPasskey("a2V5Mw", b.env);
  expect(b.unknown).toEqual([{ rpId: "example.com", credentialId: "a2V5Mw" }]);
});
