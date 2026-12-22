import { afterEach, expect, test } from "bun:test";
import {
  ApiError,
  api,
  apiBlob,
  apiPost,
  goToPasskeyEnrollment,
  onForbidden,
  PASSKEY_ENROLLMENT_REQUIRED,
  PASSKEY_REQUIRED_PATH,
  refreshSession,
  setAccessToken,
  stepUpApi,
} from "./api.ts";
import {
  STEP_UP_CANCELLED,
  STEP_UP_REQUIRED,
  type StepUpChallenge,
  setStepUpHandler,
  stepUpGrants,
} from "./step-up.ts";

// apiBlob shares api()'s transport: the bearer token, X-Cluster-ID, the
// single 401 refresh-and-retry and ApiError parsing. It differs only in what
// a success returns (the body as a Blob, plus the response headers), which is
// what a file download needs.

interface Recorded {
  url: string;
  method: string;
  headers: Headers;
  body?: unknown;
}

let calls: Recorded[] = [];
let original: typeof globalThis.fetch | undefined;

function stubFetch(responses: Array<() => Response>) {
  calls = [];
  original = globalThis.fetch;
  let i = 0;
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    calls.push({
      url: String(input),
      method: init?.method ?? "GET",
      headers: new Headers(init?.headers),
      body: init?.body,
    });
    const make = responses[i++];
    return Promise.resolve(make ? make() : new Response("{}", { status: 500 }));
  }) as typeof globalThis.fetch;
}

afterEach(() => {
  if (original) globalThis.fetch = original;
  original = undefined;
  setAccessToken(null);
  setStepUpHandler(null);
});

const file = () =>
  new Response("# incident", {
    status: 200,
    headers: {
      "Content-Type": "text/markdown",
      "Content-Disposition": 'attachment; filename="x.md"',
    },
  });
const unauthorized = () => new Response("{}", { status: 401 });
const refreshed = () =>
  new Response(JSON.stringify({ data: { accessToken: "fresh" } }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

test("apiBlob sends the bearer token and cluster, and returns body and headers", async () => {
  setAccessToken("tok");
  stubFetch([file]);
  const res = await apiBlob("/v1/things/1/export", { clusterId: "local" });
  expect(calls).toHaveLength(1);
  expect(calls[0].url).toBe("/api/v1/things/1/export");
  expect(calls[0].method).toBe("GET");
  expect(calls[0].headers.get("Authorization")).toBe("Bearer tok");
  expect(calls[0].headers.get("X-Cluster-ID")).toBe("local");
  expect(res.status).toBe(200);
  expect(res.headers.get("Content-Disposition")).toBe(
    'attachment; filename="x.md"',
  );
  expect(await res.blob.text()).toBe("# incident");
});

test("apiBlob refreshes the token once on a 401 and retries with the new one", async () => {
  setAccessToken("stale");
  stubFetch([unauthorized, refreshed, file]);
  const res = await apiBlob("/v1/things/1/export");
  expect(calls.map((c) => c.url)).toEqual([
    "/api/v1/things/1/export",
    "/api/v1/auth/refresh",
    "/api/v1/things/1/export",
  ]);
  expect(calls[0].headers.get("Authorization")).toBe("Bearer stale");
  expect(calls[2].headers.get("Authorization")).toBe("Bearer fresh");
  expect(await res.blob.text()).toBe("# incident");
});

test("apiBlob does not loop: a second 401 after a refresh is an ApiError 401", async () => {
  setAccessToken("stale");
  stubFetch([unauthorized, refreshed, unauthorized, file]);
  const err = await apiBlob("/v1/things/1/export").catch((e) => e);
  expect(err).toBeInstanceOf(ApiError);
  expect((err as ApiError).status).toBe(401);
  expect(calls).toHaveLength(3);
});

test("apiBlob parses an error envelope into ApiError with reason, extra and headers", async () => {
  stubFetch([
    () =>
      new Response(
        JSON.stringify({
          error: {
            code: 503,
            message: "too many exports in progress; retry shortly",
            reason: "incident_busy",
            extra: { max: 2 },
          },
        }),
        {
          status: 503,
          headers: { "Content-Type": "application/json", "Retry-After": "3" },
        },
      ),
  ]);
  const err = (await apiBlob("/v1/things/1/export").catch(
    (e) => e,
  )) as ApiError;
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(503);
  expect(err.reason).toBe("incident_busy");
  expect(err.detail).toBe("too many exports in progress; retry shortly");
  expect(err.body?.error?.extra).toEqual({ max: 2 });
  expect(err.headers?.get("Retry-After")).toBe("3");
});

// api() now runs over the same send(); these pin what it kept.

// Adding a first passkey ends every older token and answers with a new one,
// while requests sent with the old token are still in flight.
test("a 401 for a token already replaced retries with the new one, without a refresh", async () => {
  setAccessToken("old");
  stubFetch([
    () => {
      setAccessToken("new");
      return unauthorized();
    },
    file,
  ]);
  await apiBlob("/v1/things");
  expect(calls.map((c) => c.url)).toEqual(["/api/v1/things", "/api/v1/things"]);
  expect(calls[1].headers.get("Authorization")).toBe("Bearer new");
});

test("a refresh waits for the request that is replacing the session", async () => {
  setAccessToken("old");
  let answer: (r: Response) => void = () => {};
  stubFetch([]);
  globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
    const headers = new Headers(init?.headers);
    calls.push({ url: String(input), method: init?.method ?? "GET", headers });
    if (String(input).endsWith("/finish")) {
      return new Promise<Response>((resolve) => {
        answer = resolve;
      });
    }
    return Promise.resolve(
      headers.get("Authorization") === "Bearer new" ? file() : unauthorized(),
    );
  }) as typeof globalThis.fetch;

  const change = apiPost("/v1/finish", {}, { replacesSession: true });
  const other = apiBlob("/v1/things");
  await new Promise((r) => setTimeout(r, 5));
  answer(
    new Response(JSON.stringify({ data: { accessToken: "new" } }), {
      status: 201,
    }),
  );
  await change;
  expect((await other).status).toBe(200);
  expect(calls.map((c) => c.url)).not.toContain("/api/v1/auth/refresh");
});

test("a session-replacing request whose own token expired still refreshes", async () => {
  setAccessToken("old");
  stubFetch([
    unauthorized,
    refreshed,
    () => new Response(null, { status: 204 }),
  ]);
  await apiPost("/v1/finish", {}, { replacesSession: true });
  expect(calls[2].headers.get("Authorization")).toBe("Bearer fresh");
});

test("api() answers a 204 with an empty envelope", async () => {
  stubFetch([() => new Response(null, { status: 204 })]);
  const res = await api("/v1/things/1", { method: "DELETE" });
  expect(res).toEqual({ data: undefined } as unknown as typeof res);
  expect(calls[0].headers.get("X-Requested-With")).toBe("XMLHttpRequest");
});

test("api() resolves a 202 with an empty body", async () => {
  stubFetch([() => new Response(null, { status: 202 })]);
  const res = await api("/v1/helm/check", { method: "POST" });
  expect(res).toEqual({ data: undefined } as unknown as typeof res);
});

test("api() still parses a 202 with a JSON body", async () => {
  stubFetch([
    () => new Response(JSON.stringify({ data: { id: "x" } }), { status: 202 }),
  ]);
  const res = await api<{ id: string }>("/v1/things", { method: "POST" });
  expect(res.data.id).toBe("x");
});

test("api() turns a non-JSON error body into an ApiError with the status text", async () => {
  stubFetch([
    () =>
      new Response("<html>bad gateway</html>", {
        status: 502,
        statusText: "Bad Gateway",
        headers: { "Content-Type": "text/html" },
      }),
  ]);
  const err = (await api("/v1/things").catch((e) => e)) as ApiError;
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(502);
  expect(err.code).toBe(502);
  expect(err.detail).toBe("Bad Gateway");
  expect(err.reason).toBeUndefined();
});

test("api() errors carry the response headers too", async () => {
  stubFetch([
    () =>
      new Response(
        JSON.stringify({
          error: { code: 503, message: "busy", reason: "incident_busy" },
        }),
        { status: 503, headers: { "Retry-After": "2" } },
      ),
  ]);
  const err = (await api("/v1/things").catch((e) => e)) as ApiError;
  expect(err.reason).toBe("incident_busy");
  expect(err.headers?.get("Retry-After")).toBe("2");
});

const ok = () =>
  new Response(JSON.stringify({ data: [] }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

test("with no token, a request waits on the refresh in flight and is sent once, with the token", async () => {
  stubFetch([refreshed, ok, ok]);
  const boot = refreshSession();
  await Promise.all([api("/v1/resources/pods"), api("/v1/namespaces")]);
  expect(await boot).toBe(true);
  expect(calls.map((c) => c.url)).toEqual([
    "/api/v1/auth/refresh",
    "/api/v1/resources/pods",
    "/api/v1/namespaces",
  ]);
  expect(calls[1].headers.get("Authorization")).toBe("Bearer fresh");
  expect(calls[2].headers.get("Authorization")).toBe("Bearer fresh");
});

test("with no refresh in flight, a request is sent as before", async () => {
  stubFetch([ok]);
  await api("/v1/resources/pods");
  expect(calls.map((c) => c.url)).toEqual(["/api/v1/resources/pods"]);
});

test("a joined refresh that failed is not tried again on the 401", async () => {
  stubFetch([unauthorized, unauthorized]);
  const boot = refreshSession();
  await expect(api("/v1/resources/pods")).rejects.toBeInstanceOf(ApiError);
  expect(await boot).toBe(false);
  expect(calls.map((c) => c.url)).toEqual([
    "/api/v1/auth/refresh",
    "/api/v1/resources/pods",
  ]);
});

// --- Step-up (428 step_up_required) ---

const stepUpRequired = () =>
  new Response(
    JSON.stringify({
      error: {
        code: 428,
        message: "confirm your identity to continue",
        reason: STEP_UP_REQUIRED,
        extra: { methods: ["password", "bogus"], windowSeconds: 600 },
      },
    }),
    { status: 428, headers: { "Content-Type": "application/json" } },
  );

/** A handler whose answer the test gives later, recording each challenge. */
function deferredHandler() {
  const challenges: StepUpChallenge[] = [];
  let answer: (outcome: "granted" | "cancelled") => void = () => {};
  const asked = new Promise<void>((resolveAsked) => {
    setStepUpHandler((challenge) => {
      challenges.push(challenge);
      resolveAsked();
      return new Promise((resolve) => {
        answer = resolve;
      });
    });
  });
  return {
    challenges,
    asked,
    answer: (o: "granted" | "cancelled") => answer(o),
  };
}

test("a 428 step_up_required asks to confirm, then retries the request once with its body", async () => {
  setAccessToken("tok");
  stubFetch([stepUpRequired, ok]);
  const h = deferredHandler();
  const grantsBefore = stepUpGrants.value;

  const pending = apiPost("/v1/users", { username: "bob" });
  await h.asked;
  expect(h.challenges).toEqual([{ methods: ["password"], windowSeconds: 600 }]);
  h.answer("granted");

  expect(await pending).toEqual({ data: [] } as unknown as Awaited<
    typeof pending
  >);
  expect(calls.map((c) => [c.method, c.url, c.body])).toEqual([
    ["POST", "/api/v1/users", '{"username":"bob"}'],
    ["POST", "/api/v1/users", '{"username":"bob"}'],
  ]);
  expect(stepUpGrants.value).toBe(grantsBefore + 1);
});

test("two requests refused at once share one confirmation and both retry", async () => {
  stubFetch([stepUpRequired, stepUpRequired, ok, ok]);
  const h = deferredHandler();

  const both = Promise.all([
    api("/v1/a", { method: "DELETE" }),
    api("/v1/b", { method: "DELETE" }),
  ]);
  await h.asked;
  // Let the second request reach its 428 and join the open confirmation.
  await new Promise((r) => setTimeout(r, 0));
  h.answer("granted");
  await both;

  expect(h.challenges).toHaveLength(1);
  expect(calls.map((c) => c.url).sort()).toEqual([
    "/api/v1/a",
    "/api/v1/a",
    "/api/v1/b",
    "/api/v1/b",
  ]);
});

test("cancelling rejects the request with a step_up_cancelled ApiError and does not retry", async () => {
  stubFetch([stepUpRequired, ok]);
  const h = deferredHandler();
  const pending = api("/v1/users/1", { method: "DELETE" }).catch((e) => e);
  await h.asked;
  h.answer("cancelled");

  const err = (await pending) as ApiError;
  expect(err).toBeInstanceOf(ApiError);
  expect(err.status).toBe(428);
  expect(err.reason).toBe(STEP_UP_CANCELLED);
  expect(calls).toHaveLength(1);
});

test("a handler that throws counts as a cancellation", async () => {
  stubFetch([stepUpRequired, ok]);
  setStepUpHandler(() => Promise.reject(new Error("dialog crashed")));
  const err = (await api("/v1/x", { method: "POST" }).catch(
    (e) => e,
  )) as ApiError;
  expect(err.reason).toBe(STEP_UP_CANCELLED);
  expect(calls).toHaveLength(1);
});

test("a 428 with another reason is not intercepted", async () => {
  let asked = false;
  setStepUpHandler(async () => {
    asked = true;
    return "granted";
  });
  stubFetch([
    () =>
      new Response(
        JSON.stringify({
          error: { code: 428, message: "precondition", reason: "other" },
        }),
        {
          status: 428,
        },
      ),
  ]);
  const err = (await api("/v1/x").catch((e) => e)) as ApiError;
  expect(err.status).toBe(428);
  expect(err.reason).toBe("other");
  expect(asked).toBe(false);
  expect(calls).toHaveLength(1);
});

test("with no dialog mounted, the 428 surfaces as an ApiError without a retry", async () => {
  stubFetch([stepUpRequired, ok]);
  const err = (await api("/v1/x").catch((e) => e)) as ApiError;
  expect(err.status).toBe(428);
  expect(err.reason).toBe(STEP_UP_REQUIRED);
  expect(calls).toHaveLength(1);
});

test("the retry refreshes the token when it expired while the dialog was open", async () => {
  setAccessToken("stale");
  stubFetch([stepUpRequired, unauthorized, refreshed, ok]);
  setStepUpHandler(async () => "granted");
  await api("/v1/x", { method: "POST" });
  expect(calls.map((c) => c.url)).toEqual([
    "/api/v1/x",
    "/api/v1/x",
    "/api/v1/auth/refresh",
    "/api/v1/x",
  ]);
  expect(calls[3].headers.get("Authorization")).toBe("Bearer fresh");
});

test("a retry refused again is an ApiError, not a second confirmation", async () => {
  stubFetch([stepUpRequired, stepUpRequired, ok]);
  let asks = 0;
  setStepUpHandler(async () => {
    asks++;
    return "granted";
  });
  const err = (await api("/v1/x", { method: "POST" }).catch(
    (e) => e,
  )) as ApiError;
  expect(err.status).toBe(428);
  expect(asks).toBe(1);
  expect(calls).toHaveLength(2);
});

test("a wrong step-up password (403 under /v1/auth/) does not refresh permissions", async () => {
  let forbidden = 0;
  const previous = onForbidden(() => {
    forbidden++;
  });
  try {
    stubFetch([
      () =>
        new Response(
          JSON.stringify({
            error: {
              code: 403,
              message: "incorrect password",
              reason: "step_up_failed",
            },
          }),
          { status: 403 },
        ),
    ]);
    const err = (await stepUpApi.password("nope").catch((e) => e)) as ApiError;
    expect(err.status).toBe(403);
    expect(err.reason).toBe("step_up_failed");
    expect(forbidden).toBe(0);
    expect(calls.map((c) => c.url)).toEqual(["/api/v1/auth/stepup/password"]);
  } finally {
    onForbidden(previous);
  }
});

test("stepUpApi.startOIDC asks for a popup, or a full redirect with a return path", async () => {
  const started = () =>
    new Response(
      JSON.stringify({ data: { authorizationUrl: "https://idp/a" } }),
      { status: 200 },
    );
  stubFetch([started, started]);
  await stepUpApi.startOIDC();
  await stepUpApi.startOIDC("/settings");
  expect(calls.map((c) => c.body)).toEqual([
    "{}",
    '{"redirect":true,"returnPath":"/settings"}',
  ]);
});

// An enroll-only session (passkey plan KTD14) is sent to the enrollment page
// on the first request it may not make, and a 403 that only means "go
// enroll" does not trigger a permissions refresh.
const enrollmentRequired = () =>
  new Response(
    JSON.stringify({
      error: {
        code: 403,
        message: "register a passkey to continue",
        reason: PASSKEY_ENROLLMENT_REQUIRED,
      },
    }),
    { status: 403 },
  );

/**
 * Runs fn with a stand-in page at pathname; returns where the page ended up
 * and how many times something navigated it.
 */
async function onPage(pathname: string, fn: () => Promise<void>) {
  const g = globalThis as Record<string, unknown>;
  const saved = { document: g.document, location: g.location };
  let href = pathname;
  let navigations = 0;
  g.document = {};
  g.location = {
    pathname,
    get href() {
      return href;
    },
    set href(to: string) {
      navigations++;
      href = to;
    },
  };
  try {
    await fn();
  } finally {
    g.document = saved.document;
    g.location = saved.location;
  }
  return { href, navigations };
}

test("a 403 naming passkey enrollment sends the page to enrollment, without a permissions refresh", async () => {
  let forbidden = 0;
  const previous = onForbidden(() => {
    forbidden++;
  });
  try {
    stubFetch([enrollmentRequired]);
    let err: ApiError | undefined;
    const page = await onPage("/workloads/pods", async () => {
      err = (await api("/v1/resources/pods").catch((e) => e)) as ApiError;
    });
    expect(err?.status).toBe(403);
    expect(err?.reason).toBe(PASSKEY_ENROLLMENT_REQUIRED);
    expect(page).toEqual({ href: PASSKEY_REQUIRED_PATH, navigations: 1 });
    expect(forbidden).toBe(0);
  } finally {
    onForbidden(previous);
  }
});

test("on the enrollment page itself, a 403 naming enrollment does not navigate", async () => {
  stubFetch([enrollmentRequired]);
  const page = await onPage(PASSKEY_REQUIRED_PATH, async () => {
    await api("/v1/resources/pods").catch(() => undefined);
  });
  expect(page).toEqual({ href: PASSKEY_REQUIRED_PATH, navigations: 0 });
});

test("any other 403 refreshes permissions and stays on the page", async () => {
  let forbidden = 0;
  const previous = onForbidden(() => {
    forbidden++;
  });
  try {
    stubFetch([
      () =>
        new Response(
          JSON.stringify({ error: { code: 403, message: "forbidden" } }),
          { status: 403 },
        ),
    ]);
    const page = await onPage("/workloads/pods", async () => {
      await api("/v1/resources/pods").catch(() => undefined);
    });
    expect(page).toEqual({ href: "/workloads/pods", navigations: 0 });
    expect(forbidden).toBe(1);
  } finally {
    onForbidden(previous);
  }
});

test("without a page, goToPasskeyEnrollment does nothing", () => {
  expect(() => goToPasskeyEnrollment()).not.toThrow();
});
