import { randomBytes } from "node:crypto";
import {
  type APIRequestContext,
  type APIResponse,
  type Browser,
  type BrowserContext,
  expect,
  type Page,
  type PlaywrightWorkerArgs,
  test,
} from "@playwright/test";

/** Get the stored E2E access token from the browser context's localStorage */
export async function getAuthHeaders(
  page: Page,
): Promise<Record<string, string>> {
  const token = await page.evaluate(() =>
    localStorage.getItem("e2e_access_token")
  );
  return {
    "X-Requested-With": "XMLHttpRequest",
    "Content-Type": "application/json",
    ...(token ? { Authorization: `Bearer ${token}` } : {}),
  };
}

/**
 * Storage key the app restores its cluster target from: the tab's
 * sessionStorage first, else localStorage (readStartupTarget). Mirrors
 * TARGET_KEY in frontend/src/lib/cluster.ts (readPersistedTarget /
 * persistTarget); update both together if that storage contract changes.
 *
 * The legacy "k8scenter.selectedCluster" key is consulted only when this one
 * is absent, so a spec that writes the legacy key after the app has run once
 * stays on whatever this key holds and passes without ever switching.
 */
export const CLUSTER_TARGET_KEY = "k8scenter.clusterTarget";

/**
 * The JSON value stored under CLUSTER_TARGET_KEY for `clusterId`, in the
 * shape persistTarget writes. The local cluster's generation is the literal
 * "local"; a remote whose real generation the spec does not know is restored
 * under "unknown", which the app replaces once the cluster list resolves.
 */
export function clusterTargetValue(clusterId: string): string {
  return JSON.stringify({
    clusterId,
    generation: clusterId === "local" ? "local" : "unknown",
  });
}

/**
 * Select `clusterId` before the next load, the way ClusterSwitcher persists
 * it. An init script, so it runs on every later navigation in that page or
 * context too.
 */
export async function seedClusterTarget(
  target: Page | BrowserContext,
  clusterId: string,
): Promise<void> {
  // Serialized into the browser: it cannot close over this module, so the
  // key and value travel as arguments.
  // The app reads the tab's sessionStorage first and seeds a new tab from
  // localStorage, so set both.
  await target.addInitScript(
    ([key, value]: [string, string]) => {
      localStorage.setItem(key, value);
      sessionStorage.setItem(key, value);
    },
    [CLUSTER_TARGET_KEY, clusterTargetValue(clusterId)] as [string, string],
  );
}

/**
 * Select `clusterId` in an already-loaded page. Takes effect on the next
 * load; the running page keeps its current target until then.
 */
export async function setClusterTarget(
  page: Page,
  clusterId: string,
): Promise<void> {
  await page.evaluate(
    ([key, value]: [string, string]) => {
      localStorage.setItem(key, value);
      sessionStorage.setItem(key, value);
    },
    [CLUSTER_TARGET_KEY, clusterTargetValue(clusterId)] as [string, string],
  );
}

/**
 * Generate a unique E2E resource name (8-char random suffix). Some of these
 * name user accounts, so the suffix comes from the CSPRNG.
 */
export function e2eName(kind: string): string {
  const rand = randomBytes(4).toString("hex");
  return `e2e-${kind}-${rand}`;
}

/**
 * Delete a k8s resource through the resource API, as the admin `api` names.
 *
 * Takes a CleanupApi rather than the bare `request` fixture on purpose. The
 * fixture restores storageState's cookies, but the only cookie there is the
 * refresh token, and /api/v1/resources authenticates by Bearer header alone.
 * These helpers used to send the fixture with no Authorization header and
 * failOnStatusCode:false, so every cleanup answered 401 and nobody heard:
 * wizard-flows left a Deployment, ConfigMap, NetworkPolicy and Namespace
 * behind on every run, and the NetworkPolicies (podSelector: {}, Ingress
 * only) denied all ingress in `default` on the cluster they landed on.
 *
 * A 404 counts as done; any other failure throws.
 */
async function deleteResourceAt(
  api: CleanupApi,
  path: string,
  label: string,
): Promise<void> {
  const res = await api.request.delete(`/api/v1/resources/${path}`, {
    headers: api.headers,
    failOnStatusCode: false,
  });
  if (!res.ok() && res.status() !== 404) {
    throw new Error(
      `could not delete ${label}: ${res.status()} ${await res.text()}`,
    );
  }
}

/** Delete a namespaced k8s resource (see deleteResourceAt). */
export async function deleteResource(
  api: CleanupApi,
  kind: string,
  namespace: string,
  name: string,
): Promise<void> {
  await deleteResourceAt(
    api,
    `${kind}/${namespace}/${name}`,
    `${kind} ${namespace}/${name}`,
  );
}

/** Delete a cluster-scoped k8s resource (see deleteResourceAt). */
export async function deleteClusterResource(
  api: CleanupApi,
  kind: string,
  name: string,
): Promise<void> {
  await deleteResourceAt(api, `${kind}/${name}`, `${kind} ${name}`);
}

/** Wait for the resource table to finish loading (data rows present) */
export async function waitForTableLoaded(page: Page) {
  await expect(page.getByRole("table")).toBeVisible();
  // The table marks itself aria-busy while its rows are placeholders. Its
  // refresh spinner animates with an inline style rather than .animate-spin,
  // so the check below alone passed while a header plus one placeholder row
  // was showing, and a count taken then read as a two-row table.
  await expect(page.locator('[role="table"][aria-busy="true"]')).toHaveCount(
    0,
  );
  await expect(page.locator(".animate-spin")).not.toBeVisible();
}

/**
 * Shape of a saved-view config, mirroring SavedViewConfig in
 * frontend/lib/preference-types.ts. Declared loosely on purpose: specs seed
 * values the UI would refuse (an unsupported sortKey, for instance) to prove
 * the restore path reports the degradation instead of hiding it.
 */
export type SavedViewConfigSeed = {
  schemaVersion: number;
  resourceKind: string;
  namespace: string;
  search: string;
  statusFilter: string;
  sortKey: string;
  sortDir: string;
};

/** The two preference collections, as they appear in the API path. */
type PreferenceKind = "views" | "pins";

/**
 * Create a preference record directly through the API and return its id.
 *
 * Goes through page.request so the call carries the page's own cluster and
 * identity, which is what makes a seeded record belong to the same user the
 * browser is logged in as.
 */
async function createPreferenceRecord(
  page: Page,
  kind: PreferenceKind,
  name: string,
  config: SavedViewConfigSeed | PinConfigSeed,
  clusterId?: string,
): Promise<string> {
  const headers = await getAuthHeaders(page);
  const res = await page.request.post(`/api/v1/preferences/${kind}`, {
    headers: clusterId ? { ...headers, "X-Cluster-ID": clusterId } : headers,
    data: { name, config },
  });
  if (!res.ok()) {
    throw new Error(
      `create ${kind} record "${name}" failed: ${res.status()} ${await res
        .text()}`,
    );
  }
  return (await res.json()).data.id as string;
}

/**
 * Remove every preference record of one kind the current user owns, on every
 * cluster.
 *
 * Exhaustive rather than scoped to the active cluster: a spec that seeds an
 * other-cluster record would otherwise leave it behind, and the per-user
 * ceilings would eventually start failing unrelated specs.
 *
 * Teardown failures throw rather than passing quietly. A cleanup that returns
 * on a failed list, or ignores a failed delete, lets the suite report success
 * while records survive into the next run -- and the symptom then appears in
 * some unrelated spec that trips a ceiling. A 404 on the delete is the one
 * tolerated outcome: the record is already gone, which is what was wanted.
 */
async function deleteAllPreferenceRecords(
  page: Page,
  kind: PreferenceKind,
): Promise<void> {
  const headers = await getAuthHeaders(page);
  const res = await page.request.get(`/api/v1/preferences/${kind}`, {
    headers,
  });
  if (!res.ok()) {
    throw new Error(
      `cleanup could not list ${kind}: ${res.status()} ${await res.text()}`,
    );
  }
  const body = await res.json();
  for (const record of body.data ?? []) {
    const del = await page.request.delete(
      `/api/v1/preferences/${kind}/${record.id}`,
      { headers, failOnStatusCode: false },
    );
    if (!del.ok() && del.status() !== 404) {
      throw new Error(
        `cleanup could not delete ${kind} ${record.id}: ${del.status()}`,
      );
    }
  }
}

/** Create a saved view directly through the API and return its record id. */
export async function createSavedView(
  page: Page,
  name: string,
  config: SavedViewConfigSeed,
  clusterId?: string,
): Promise<string> {
  return await createPreferenceRecord(page, "views", name, config, clusterId);
}

/** Remove every saved view the current user owns, on every cluster. */
export async function deleteAllSavedViews(page: Page): Promise<void> {
  await deleteAllPreferenceRecords(page, "views");
}

/**
 * Shape of a pin config, mirroring PinConfig in
 * frontend/lib/preference-types.ts. Loose for the same reason the saved-view
 * seed is: specs seed uids the UI would never write, to reach the replaced
 * and unverified classifications.
 */
export type PinConfigSeed = {
  schemaVersion: number;
  resourceKind: string;
  group: string;
  version: string;
  namespace: string;
  name: string;
  uid: string;
  displayKind: string;
};

/** Create a pin directly through the API and return its record id. */
export async function createPin(
  page: Page,
  name: string,
  config: PinConfigSeed,
  clusterId?: string,
): Promise<string> {
  return await createPreferenceRecord(page, "pins", name, config, clusterId);
}

/** Remove every pin the current user owns, on every cluster. */
export async function deleteAllPins(page: Page): Promise<void> {
  await deleteAllPreferenceRecords(page, "pins");
}

/**
 * Apply the Bearer-token fetch injection that fixtures/base.ts applies.
 *
 * A context created with browser.newContext() does NOT get the base fixture,
 * so its requests go out anonymous even though storageState restored the
 * cookie and the stored token: the app bounces to /login, and API calls answer
 * 401 before any ownership check runs. Any spec that opens its own context has
 * to re-apply this, or it is testing the login page.
 *
 * Pass `token` to authenticate as somebody other than the stored user;
 * omit it to use whatever the context's storageState carries.
 */
export async function attachAuthInjection(
  page: Page,
  token?: string,
): Promise<void> {
  await page.addInitScript((injected: string | null) => {
    const t = injected ?? localStorage.getItem("e2e_access_token");
    if (!t) return;
    if (injected) localStorage.setItem("e2e_access_token", injected);
    const originalFetch = globalThis.fetch;
    globalThis.fetch = (input, init) => {
      const url = typeof input === "string"
        ? input
        : input instanceof URL
        ? input.href
        : (input as Request).url;
      if (url.includes("/api/") || url.includes("/ws/")) {
        init = init || {};
        const h = new Headers(init.headers);
        if (!h.has("Authorization")) h.set("Authorization", `Bearer ${t}`);
        init.headers = h;
      }
      return originalFetch(input, init);
    };
  }, token ?? null);
}

/**
 * Log in through the API and return the access token.
 *
 * The page must belong to the identity being logged in: the login answers
 * with an httpOnly refresh cookie that lands in the page's cookie jar. To
 * sign in as a second user, use createSecondUser, which logs in from that
 * user's own context.
 */
export async function loginViaApi(
  page: Page,
  username: string,
  password: string,
): Promise<string> {
  const res = await page.request.post("/api/v1/auth/login", {
    headers: {
      "Content-Type": "application/json",
      "X-Requested-With": "XMLHttpRequest",
    },
    data: { username, password },
  });
  if (!res.ok()) {
    throw new Error(
      `loginViaApi(${username}) failed: ${res.status()} ${await res.text()}`,
    );
  }
  return (await res.json()).data.accessToken as string;
}

/**
 * Bearer headers for a specific token, for asserting what another identity
 * can reach. Distinct from getAuthHeaders, which reads the page's own token.
 */
export function bearerHeaders(token: string): Record<string, string> {
  return {
    "X-Requested-With": "XMLHttpRequest",
    "Content-Type": "application/json",
    Authorization: `Bearer ${token}`,
  };
}

/**
 * POSTs, waiting out 429s from the shared 5-per-minute auth bucket with
 * backoff (honouring Retry-After). Fails loudly if the bucket never clears,
 * rather than skipping: a skipped isolation test looks like a passing one.
 *
 * For the requests a second-identity spec makes against that bucket:
 * creating the user (`POST /api/v1/users`) and logging it in
 * (`POST /api/v1/auth/login`). createSecondUser makes both.
 *
 * The page/context must belong to the identity being logged in.
 * `page.request` shares its context's cookie jar, and a login answers with
 * the httpOnly refresh cookie, so logging user B in through user A's page
 * replaces A's refresh cookie with B's: A's next token refresh then silently
 * turns that page into B (in incidents.spec.ts the owner's revoke failed as
 * "only the incident owner may revoke its grants"). Create the account
 * through the admin's page, but log it in through a page of its own.
 */
export async function postWithBackoff(
  page: Page,
  url: string,
  what: string,
  init: { headers: Record<string, string>; data: unknown },
): Promise<APIResponse> {
  const deadline = Date.now() + 130_000;
  for (let attempt = 1; ; attempt++) {
    const res = await page.request.post(url, {
      ...init,
      failOnStatusCode: false,
    });
    if (res.status() !== 429) return res;
    if (Date.now() > deadline) {
      throw new Error(
        `${what}: still rate limited (429) after ${attempt} attempts; the shared auth bucket never cleared, so cross-user isolation was NOT checked`,
      );
    }
    await waitOutRateLimit(page, res.headers(), attempt);
  }
}

/**
 * Sleep for a 429's Retry-After (or an exponential fallback), capped at 30s.
 *
 * When a test is running, the wait is added to its timeout first, so a spec with the
 * default 30s budget is not killed while it is waiting the window out. A test
 * that is never throttled keeps its normal timeout.
 */
export async function waitOutRateLimit(
  page: Page,
  headers: Record<string, string>,
  attempt: number,
): Promise<void> {
  const retryAfter = Number(headers["retry-after"]);
  const waitS = Number.isFinite(retryAfter) && retryAfter > 0
    ? Math.min(retryAfter, 30)
    : Math.min(5 * 2 ** (attempt - 1), 30);
  // test.info() throws outside a test or hook (a worker fixture, say), where
  // there is no test timeout to extend.
  try {
    const info = test.info();
    info.setTimeout(info.timeout + waitS * 1000);
  } catch {
    // No running test: nothing to extend.
  }
  await page.waitForTimeout(waitS * 1000);
}

/**
 * A unique name backed by crypto.randomUUID rather than Math.random.
 *
 * e2eName is fine for k8s object names, but a value that becomes an account
 * identity is a security context, and CodeQL flags Math.random there --
 * correctly, since a predictable identity is a weakness even in a test.
 */
export function e2eSecureName(kind: string): string {
  return `e2e${kind}${crypto.randomUUID().replace(/-/g, "").slice(0, 12)}`;
}

/** One teardown action; it may return nothing or a promise of anything. */
export type Cleanup = () => unknown;

/**
 * Runs every cleanup in order, each one whether or not an earlier one threw,
 * then throws if any failed. A teardown that stopped at its first failure
 * would leave the rest behind for an unrelated later spec to trip over.
 */
export async function runCleanups(cleanups: readonly Cleanup[]): Promise<void> {
  const failures: unknown[] = [];
  for (const cleanup of cleanups) {
    try {
      await cleanup();
    } catch (err) {
      failures.push(err);
    }
  }
  if (failures.length === 1) throw failures[0];
  if (failures.length > 1) {
    throw new AggregateError(
      failures,
      `${failures.length} cleanups failed: ${failures.map(String).join("; ")}`,
    );
  }
}

/**
 * Runs `body`, then every cleanup (see runCleanups), whatever happened.
 *
 * A cleanup failure never masks the test's own failure: when `body` threw,
 * that error is the one rethrown and the cleanup failures are logged beside
 * it. A bare `finally` that throws would replace the test's error with the
 * teardown's, and the report would blame the wrong thing.
 *
 * Put everything that creates server state inside `body`, so a failure part
 * way through setup is still cleaned up. Cleanups run after `body`, so they
 * can read variables `body` assigned.
 */
export async function withCleanup(
  body: () => Promise<void>,
  cleanups: readonly Cleanup[],
): Promise<void> {
  try {
    await body();
  } catch (err) {
    try {
      await runCleanups(cleanups);
    } catch (cleanupErr) {
      console.error("cleanup also failed after the test failed:", cleanupErr);
    }
    throw err;
  }
  await runCleanups(cleanups);
}

/**
 * What an API-level cleanup needs: a request context and the admin's headers.
 * Deliberately not a Page, so the same action works from a test body and from
 * a test.afterAll hook, where the aborted test's page is already gone.
 */
export interface CleanupApi {
  request: APIRequestContext;
  headers: Record<string, string>;
}

/** The CleanupApi for an admin page that is still open. */
export async function pageCleanupApi(page: Page): Promise<CleanupApi> {
  return { request: page.request, headers: await getAuthHeaders(page) };
}

/**
 * Deletes a local account through the admin API. A 404 counts as done, so it
 * is safe to run after the in-test cleanup already removed the account.
 */
export async function deleteAccount(
  api: CleanupApi,
  id: string,
  label: string,
): Promise<void> {
  const remove = () =>
    api.request.delete(`/api/v1/users/${id}`, {
      headers: api.headers,
      failOnStatusCode: false,
    });
  let res = await remove();
  // Deleting a user is a guarded action, and a cleanup can run after the
  // window the test opened has closed: open one and try once more.
  if (res.status() === 428) {
    await ensureStepUp(api);
    res = await remove();
  }
  if (!res.ok() && res.status() !== 404) {
    throw new Error(`could not delete ${label} (${id}): ${res.status()}`);
  }
}

/** How much of a step-up window must be left for ensureStepUp to reuse it. */
const STEP_UP_MIN_REMAINING_S = 120;

/**
 * Makes sure the sign-in session `api.headers` authenticates holds an open
 * step-up window (passkey plan KTD7), so guarded actions -- creating or
 * deleting users and clusters, saving settings, revealing a Secret, opening
 * a pod terminal -- run instead of answering 428 step_up_required.
 *
 * It reads GET /auth/stepup first and re-verifies only when no window is open
 * or less than two minutes of one is left. Every worker shares the stored
 * admin token, so every worker shares one sign-in session and one window: in
 * a run this re-verifies about once per window, not once per call, which
 * keeps it inside the step-up allowance (5 attempts a minute per user,
 * separate from the login bucket). A 429 is waited out and retried.
 *
 * `password` must be the password of the user the headers belong to; the
 * default is the stored admin's. Use it before a guarded call, including
 * in cleanups, which can run long after the window the test body opened.
 */
export async function ensureStepUp(
  api: CleanupApi,
  password: string = E2E_PASSWORD,
): Promise<void> {
  const status = await api.request.get("/api/v1/auth/stepup", {
    headers: api.headers,
    failOnStatusCode: false,
  });
  if (status.ok()) {
    const data = (await status.json().catch(() => null))?.data;
    if (data?.active && data.remainingSeconds >= STEP_UP_MIN_REMAINING_S) {
      return;
    }
  }

  for (let attempt = 1; attempt <= 4; attempt++) {
    const res = await api.request.post("/api/v1/auth/stepup/password", {
      headers: {
        ...api.headers,
        "Content-Type": "application/json",
        "X-Requested-With": "XMLHttpRequest",
      },
      data: { password },
      failOnStatusCode: false,
    });
    if (res.ok()) return;
    if (res.status() !== 429) {
      throw new Error(`step-up failed: ${res.status()} ${await res.text()}`);
    }
    const retryAfter = Number(res.headers()["retry-after"]);
    const waitS = Number.isFinite(retryAfter) && retryAfter > 0
      ? Math.min(retryAfter, 30)
      : Math.min(5 * 2 ** (attempt - 1), 30);
    // test.info() throws outside a test or hook, where there is no timeout
    // to extend.
    try {
      const info = test.info();
      info.setTimeout(info.timeout + waitS * 1000);
    } catch {
      // No running test: nothing to extend.
    }
    await new Promise((resolve) => setTimeout(resolve, waitS * 1000));
  }
  throw new Error("step-up still rate limited after 4 attempts");
}

/**
 * A per-file safety net for in-test cleanups.
 *
 * withCleanup runs inside the test body, so a test timeout (Playwright aborts
 * the body and closes the page) can leave its resources behind. A spec makes
 * one backstop at file level, tracks each resource's teardown, and drains it
 * from test.afterAll:
 *
 *   const backstop = new CleanupBackstop();
 *   test.afterAll(({ playwright }, info) =>
 *     backstop.drain(playwright, info.project.use.baseURL));
 *   ...
 *   await backstop.adopt(page);   // once the page is on the app origin
 *   await withCleanup(body, [
 *     backstop.track((api) => deleteIncident(api, id), "incident"),
 *   ]);
 *
 * The contract: a tracked action is the ONLY thing that marks an entry done,
 * and the in-test cleanup `track` returns runs that very action (through the
 * adopted page), so it cannot report success without doing the work. If the
 * page is dead the action throws, the entry stays pending, and drain runs it
 * again through a fresh request context. Actions must be idempotent (a 404 is
 * success) and may return early when their handle is unset, but only when
 * there is genuinely nothing to delete: record ids at the earliest moment
 * they exist (see createSecondUser's onAccount), never after a slow step.
 * Do not put a handle-dependent teardown (closing a browser context) in a
 * tracked action; leave it as a plain untracked cleanup beside it.
 *
 * Token lifetime: adopt() reads e2e_access_token, which auth.setup.ts minted
 * once at suite start as a 15-minute access token, so the window counts from
 * setup, not from adopt(). Near that mark drain's deletes answer 401 and
 * afterAll fails loudly, naming the leaked entries. Refreshing here would
 * mean replaying the setup's login (spending the shared 5-per-minute auth
 * bucket the specs already contend for) for a case that also breaks every
 * test body using the same token, so the limit is documented, not worked
 * around.
 */
export class CleanupBackstop {
  private readonly entries: {
    label: string;
    action: (api: CleanupApi) => unknown;
    done: boolean;
  }[] = [];
  private page: Page | undefined;
  private headers: Record<string, string> | undefined;

  /** Captures the admin page and identity; call once the page is on the app origin. */
  async adopt(page: Page): Promise<void> {
    this.page = page;
    this.headers = await getAuthHeaders(page);
  }

  /**
   * Registers `action` and returns the in-test cleanup that runs it through
   * the adopted page. Only a completed action marks the entry done.
   */
  track(action: (api: CleanupApi) => unknown, label = "cleanup"): Cleanup {
    const entry = { label, action, done: false };
    this.entries.push(entry);
    return async () => {
      if (!this.page || !this.headers) {
        throw new Error(`${label}: adopt(page) was never called`);
      }
      // The headers captured at adopt(), not re-read from the page: by
      // teardown the page may sit on a document whose localStorage is denied
      // (the namespace wizard ends on one), and drain uses these same headers.
      await entry.action({ request: this.page.request, headers: this.headers });
      entry.done = true;
    };
  }

  /** Labels of tracked entries whose action has not completed. */
  get pending(): string[] {
    return this.entries.filter((e) => !e.done).map((e) => e.label);
  }

  /**
   * Runs every not-yet-done action through a fresh request context. Throws
   * listing the leaked labels if any failed (or if there was work but no
   * captured admin identity), so a leak is reported, not silently left.
   */
  async drain(
    playwright: PlaywrightWorkerArgs["playwright"],
    baseURL: string | undefined,
  ): Promise<void> {
    const todo = this.entries.filter((e) => !e.done);
    if (todo.length === 0) return;
    const headers = this.headers;
    if (!headers || !baseURL) {
      throw new Error(
        `cleanup backstop: no admin identity captured; leaked: ${todo.map((e) => e.label).join(", ")}`,
      );
    }
    const request = await playwright.request.newContext({ baseURL });
    try {
      const failed: string[] = [];
      for (const e of todo) {
        try {
          await e.action({ request, headers });
          e.done = true;
        } catch (err) {
          failed.push(`${e.label} (${String(err)})`);
        }
      }
      if (failed.length > 0) {
        throw new Error(`cleanup backstop: leaked: ${failed.join("; ")}`);
      }
    } finally {
      await request.dispose();
    }
  }
}

/**
 * A second local user, signed in from a browser context of its own.
 *
 * `token` authenticates its API calls (with bearerHeaders); `page` is in its
 * own context with the auth injection applied, so its UI runs as this user
 * alone. `remove` closes that context and deletes the account.
 */
export interface SecondUser {
  id: string;
  username: string;
  token: string;
  context: BrowserContext;
  page: Page;
  remove: () => Promise<void>;
}

/**
 * Creates a local viewer with no Kubernetes RBAC, logs it in, and returns it
 * (see SecondUser). `label` names it in failure messages ("the collaborator").
 *
 * The admin's page creates the account; the LOGIN, and every later call the
 * user makes, goes through the user's own fresh context, never the admin's
 * (see postWithBackoff for the refresh-cookie swap the other way invites).
 * The context starts from an empty storage state, so the admin's refresh
 * cookie and stored token never reach it either.
 *
 * Both POSTs spend the shared 5-per-minute auth bucket, so a caller should
 * allow for postWithBackoff's waits in its timeout. The id comes from
 * /auth/me, which is the identity grants and ownership are keyed on.
 *
 * `onAccount` is called with the new account's id as soon as it exists, before
 * the (slow) login, for callers that track it in a CleanupBackstop.
 *
 * `remove` reads the admin page's token when it runs rather than reusing
 * headers captured at creation, so it authenticates with whatever token that
 * page holds at teardown.
 */
export async function createSecondUser(
  adminPage: Page,
  browser: Browser,
  label: string,
  onAccount?: (id: string) => void,
): Promise<SecondUser> {
  const username = e2eSecureName("user");
  const password = `e2e-${crypto.randomUUID()}`;
  const context = await browser.newContext({
    storageState: { cookies: [], origins: [] },
  });
  let accountId: string | undefined;
  const remove = () =>
    runCleanups([
      () => context.close(),
      async () => {
        if (!accountId) return;
        await deleteAccount(await pageCleanupApi(adminPage), accountId, label);
      },
    ]);
  try {
    // Creating a user is a guarded action.
    await ensureStepUp(await pageCleanupApi(adminPage));
    const created = await postWithBackoff(
      adminPage,
      "/api/v1/users",
      `create ${label}`,
      {
        headers: await getAuthHeaders(adminPage),
        data: {
          username,
          password,
          k8sUsername: username,
          k8sGroups: [],
          roles: ["viewer"],
        },
      },
    );
    if (!created.ok()) {
      throw new Error(
        `creating ${label} failed: ${created.status()} ${await created.text()}`,
      );
    }
    accountId = (await created.json())?.data?.id as string | undefined;
    if (!accountId) {
      throw new Error(`created ${label}, but the response carried no id to delete it by`);
    }
    // Reported at once, so a caller's afterAll backstop can delete the account
    // even when the login below outlasts the test's timeout.
    onAccount?.(accountId);
    const page = await context.newPage();
    const login = await postWithBackoff(
      page,
      "/api/v1/auth/login",
      `log in as ${label}`,
      {
        headers: {
          "Content-Type": "application/json",
          "X-Requested-With": "XMLHttpRequest",
        },
        data: { username, password },
      },
    );
    if (!login.ok()) {
      throw new Error(
        `${label} login failed: ${login.status()} ${await login.text()}`,
      );
    }
    const token = (await login.json()).data.accessToken as string;
    // The namespace selects /auth/me's one-namespace fast path; only the id
    // is used, and `default` always exists.
    const me = await page.request.get("/api/v1/auth/me?namespace=default", {
      headers: bearerHeaders(token),
      failOnStatusCode: false,
    });
    const id = (await me.json().catch(() => null))?.data?.user?.id as
      | string
      | undefined;
    if (!me.ok() || !id) {
      throw new Error(`/auth/me returned no user id for ${label}: ${me.status()}`);
    }
    await attachAuthInjection(page, token);
    return { id, username, token, context, page, remove };
  } catch (err) {
    try {
      await remove();
    } catch (cleanupErr) {
      console.error(`removing ${label} also failed:`, cleanupErr);
    }
    throw err;
  }
}

/**
 * The credentials fixtures/auth.setup.ts provisions. Kept beside the helpers
 * that need them so a spec never has to restate them.
 */
export const E2E_USERNAME = "admin";
export const E2E_PASSWORD = "admin123";

/**
 * Sign in through the real login form, in a context that has NOT had the
 * fixture's token injection applied.
 *
 * Websocket specs need this; ordinary specs do not. The access token lives in
 * a module-level closure in frontend/lib/api.ts, and frontend/lib/ws.ts reads
 * that same closure to authenticate the socket. The fixture's injection puts
 * an Authorization header on outgoing fetches but never populates that
 * closure, so the socket opens, finds no token, closes, and backs off -- live
 * updates then appear to be broken when only the harness is.
 *
 * The obvious alternative, dropping the injection globally so the app
 * refreshes its own token, does not work: refresh tokens rotate
 * (auth/session.go Rotate), storageState carries exactly one refresh cookie,
 * and the first spec to spend it logs out every spec that follows. A real
 * login mints a fresh session instead of consuming the shared one, so it
 * costs nothing the other specs depend on.
 *
 * Use it with a context of your own:
 *
 *     const context = await browser.newContext();
 *     const page = await context.newPage();
 *     await loginThroughUI(page);
 */
export async function loginThroughUI(page: Page): Promise<void> {
  await page.goto("/login");
  // Login shares the per-IP auth bucket with every other spec's logins and
  // refreshes, so a sign-in can be refused with a 429. Wait out the server's
  // Retry-After and sign in again, as postWithBackoff does for API logins;
  // giving up at once failed this spec on every retry, because each retry
  // lands inside the same window.
  const deadline = Date.now() + 130_000;
  for (let attempt = 1; ; attempt++) {
    await page.getByLabel("Username").fill(E2E_USERNAME);
    await page.getByLabel("Password").fill(E2E_PASSWORD);
    const [res] = await Promise.all([
      page.waitForResponse((r) =>
        r.request().method() === "POST" &&
        new URL(r.url()).pathname === "/api/v1/auth/login"
      ),
      page.getByRole("button", { name: /sign in/i }).click(),
    ]);
    if (res.status() !== 429) break;
    if (Date.now() > deadline) {
      throw new Error(
        `signing in through the UI: still rate limited (429) after ${attempt} attempts`,
      );
    }
    await waitOutRateLimit(page, res.headers(), attempt);
  }
  // Landing on the dashboard is what proves the token is in memory.
  await page.waitForURL((url) => url.pathname === "/");

  // Mint a second token and stash it under the key getAuthHeaders reads, so
  // the API helpers in this file work in this context as they do everywhere
  // else. This does NOT reinstate the fixture's injection -- that is an init
  // script and nothing here installs one -- so the app keeps authenticating
  // its socket with the in-memory token the login above minted, which is the
  // entire reason for logging in.
  const login = await postWithBackoff(page, "/api/v1/auth/login", "minting the API token", {
    headers: {
      "Content-Type": "application/json",
      "X-Requested-With": "XMLHttpRequest",
    },
    data: { username: E2E_USERNAME, password: E2E_PASSWORD },
  });
  if (!login.ok()) {
    throw new Error(`minting the API token failed: ${login.status()} ${await login.text()}`);
  }
  const token = (await login.json()).data.accessToken as string;
  await page.evaluate(
    (t: string) => localStorage.setItem("e2e_access_token", t),
    token,
  );
}

/**
 * Start watching for the resource socket's subscribe acknowledgement.
 *
 * Call BEFORE navigating, then await the returned check before publishing the
 * event under test. The page's socket connects a beat after hydration, and an
 * event published before the subscription exists is delivered to nobody -- a
 * spec that skips this is asserting against an event the server never sent to
 * it, which is the actual reason these tests were called "timing-sensitive".
 *
 *     const subscribed = watchForSubscription(page, "configmaps");
 *     await page.goto(...);
 *     await expect.poll(subscribed, { timeout: 20_000 }).toBe(true);
 */
export function watchForSubscription(page: Page, kind: string): () => boolean {
  let seen = false;
  page.on("websocket", (ws) => {
    if (!ws.url().includes("/ws/")) return;
    ws.on("framereceived", (frame) => {
      const payload = String(frame.payload);
      if (payload.includes('"subscribed"') && payload.includes(kind)) {
        seen = true;
      }
    });
  });
  return () => seen;
}

/**
 * What `document.activeElement` is, named the way the dashboard grid names
 * things: its instance id, else its test id, else its tag, else `"none"`.
 *
 * Shared rather than copied into each spec because the fallback chain is the
 * assertion. A spec that read only `data-instance-id` would report `"none"`
 * for the remove button and the toolbar alike, and a keyboard order that
 * skipped one of them would still look right.
 */
export function focusedElementName(page: Page): Promise<string> {
  return page.evaluate(() => {
    const el = document.activeElement;
    return (
      el?.getAttribute("data-instance-id") ??
      el?.getAttribute("data-testid") ??
      el?.tagName ??
      "none"
    );
  });
}

// Pages a spec opens in a browser context of its own (browser.newContext) are
// not watched for page errors.

export interface PageErrorEntry {
  kind: "pageerror" | "console";
  text: string;
  url: string;
}

/**
 * Console messages that mean hydration went wrong. Other console errors
 * (failed requests, an island's own logging) are not failures here.
 */
const REPORTED_CONSOLE = [
  // Astro: an island's module failed to load or threw while hydrating.
  /\[astro-island\] Error hydrating/,
  // React's message for an error no boundary caught.
  /An error occurred in the <[^>]+> component/,
  // React, development and production builds.
  /Hydration failed/,
  /hydrated but some attributes of the server rendered HTML didn't match/,
  /There was an error while hydrating/,
  /Minified React error #(418|419|421|422|423|425)\b/,
];

export function isReportedConsoleMessage(text: string): boolean {
  return REPORTED_CONSOLE.some((pattern) => pattern.test(text));
}

/**
 * Collects page errors and reported console messages from every page in a
 * browser context, including pages opened after it starts.
 */
export class PageErrorWatcher {
  readonly entries: PageErrorEntry[] = [];
  private readonly watched = new WeakSet<Page>();

  constructor(
    context: BrowserContext,
    private readonly allow: readonly RegExp[] = [],
  ) {
    for (const page of context.pages()) this.watch(page);
    context.on("page", (page) => this.watch(page));
  }

  private watch(page: Page): void {
    if (this.watched.has(page)) return;
    this.watched.add(page);
    page.on("pageerror", (error) => {
      this.entries.push({
        kind: "pageerror",
        text: error.stack || `${error.name}: ${error.message}`,
        url: page.url(),
      });
    });
    page.on("console", (message) => {
      const type = message.type();
      if (type !== "error" && type !== "warning") return;
      const text = message.text();
      if (!isReportedConsoleMessage(text)) return;
      this.entries.push({ kind: "console", text, url: page.url() });
    });
  }

  unexpected(): PageErrorEntry[] {
    return this.entries.filter(
      ({ text }) => !this.allow.some((pattern) => pattern.test(text)),
    );
  }

  clear(): void {
    this.entries.length = 0;
  }

  static describe(entries: readonly PageErrorEntry[]): string {
    const lines = entries.map(
      ({ kind, text, url }) => `- [${kind}] ${url}\n  ${text.replace(/\n/g, "\n  ")}`,
    );
    return `${entries.length} page error(s) during the test:\n${lines.join("\n")}`;
  }
}

/**
 * Replaces the YAML editor's text the way a paste does. A paste lands
 * verbatim; typed newlines would pick up the editor's auto-indent.
 */
export async function fillYamlEditor(page: Page, text: string): Promise<void> {
  const content = page.locator(".cm-content");
  await content.click();
  await content.press("ControlOrMeta+a");
  await content.evaluate((el, value) => {
    const data = new DataTransfer();
    data.setData("text/plain", value);
    el.dispatchEvent(
      new ClipboardEvent("paste", { clipboardData: data, bubbles: true, cancelable: true }),
    );
  }, text);
  await expect.poll(() => yamlEditorText(page)).toBe(text);
}

/** The YAML editor's text, one rendered line per line (short documents only). */
export async function yamlEditorText(page: Page): Promise<string> {
  return (await page.locator(".cm-line").allTextContents()).join("\n");
}
