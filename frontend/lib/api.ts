/**
 * Client-only module — MUST NOT be imported in server-rendered components.
 * Module-level variables (accessToken, refreshPromise) are process-global
 * singletons in Deno; importing this server-side would leak auth state
 * across SSR requests.
 */
import { selectedCluster } from "@/lib/cluster.ts";
import type { APIError, APIResponse } from "@/lib/k8s-types.ts";
import type {
  LimitsStatus,
  NamespaceLimits,
  NamespaceSummary,
} from "@/lib/limits-types.ts";
import type {
  AppNotification,
  NotifChannel,
  NotifChannelInput,
  NotifListParams,
  NotifRule,
  NotifRuleInput,
} from "@/lib/notif-center-types.ts";
import {
  requestStepUp,
  STEP_UP_CANCELLED,
  type StepUpMethod,
  stepUpChallengeFromBody,
} from "@/lib/step-up.ts";

/** In-memory access token. Never stored in localStorage. */
let accessToken: string | null = null;
const tokenChecks = new Set<() => void>();

/** Recheck the session of an open response, including on refresh or step-up. */
export function onAccessTokenChange(check: () => void): () => void {
  tokenChecks.add(check);
  return () => tokenChecks.delete(check);
}

/** Track in-flight refresh to avoid concurrent refresh requests. */
let refreshPromise: Promise<boolean> | null = null;

/**
 * The reason on the 403 an enroll-only session gets outside the few routes it
 * may use (passkey plan KTD14): a password user signed in under the
 * require-passkeys policy, who must register a passkey first.
 */
export const PASSKEY_ENROLLMENT_REQUIRED = "passkey_enrollment_required";

/** Where an enroll-only session registers its first passkey. */
export const PASSKEY_REQUIRED_PATH = "/passkey-required";

/**
 * Sends the browser to the required-enrollment page, unless it is already
 * there or there is no page to send (tests, server rendering).
 */
export function goToPasskeyEnrollment(): void {
  if (typeof globalThis.document === "undefined") return;
  if (globalThis.location.pathname === PASSKEY_REQUIRED_PATH) return;
  globalThis.location.href = PASSKEY_REQUIRED_PATH;
}

/** Optional callback invoked on 403 responses — used by auth.ts to refresh permissions. */
let on403Callback: (() => void) | null = null;

/**
 * Register a callback for 403 responses (permission denied), replacing the
 * current one. Returns the callback it replaced, so a caller that swaps it
 * for a while (a test) can put it back.
 */
export function onForbidden(cb: (() => void) | null): (() => void) | null {
  const previous = on403Callback;
  on403Callback = cb;
  return previous;
}

type AIRequestGuard = (token: string | null) => boolean;
let bindAIRequest: (() => AIRequestGuard) | undefined;

/** auth.ts supplies the displayed identity without a circular import. */
export function onAIRequest(bind: () => AIRequestGuard): void {
  bindAIRequest = bind;
}

export function setAccessToken(token: string | null) {
  if (token === accessToken) return;
  accessToken = token;
  for (const check of tokenChecks) check();
}

export function getAccessToken(): string | null {
  return accessToken;
}

/**
 * The access token once a refresh already in flight (the one the page starts
 * on load, src/lib/session-boot.ts) has settled, so a stream opened during it
 * authenticates instead of reading null. Like `send`, it starts no refresh.
 */
export async function readyAccessToken(): Promise<string | null> {
  if (!accessToken && refreshPromise) await refreshPromise;
  return accessToken;
}

/** Typed API error class. */
export class ApiError extends Error {
  /**
   * Raw error response body when present. Carries the full error envelope —
   * `error.code`, `error.message`, `error.reason`, `error.extra`. Consumers
   * should prefer the typed `reason` field on this class and the
   * `errorExtra(err, key)` helper instead of reading `body.error` directly.
   */
  body?: {
    error?: {
      code?: number;
      message?: string;
      detail?: string;
      reason?: string;
      extra?: Record<string, unknown>;
    };
  };

  /** Endpoint-specific reason code (e.g. "active_job_exists", "scope_changed"). */
  reason?: string;

  /**
   * The error response's headers (e.g. `Retry-After`), when the error came
   * from an HTTP response. Absent for errors raised before or without one.
   */
  headers?: Headers;

  constructor(
    public status: number,
    public code: number,
    public detail?: string,
    body?: {
      error?: {
        code?: number;
        message?: string;
        detail?: string;
        reason?: string;
        extra?: Record<string, unknown>;
      };
    },
  ) {
    super(`API error ${code}: ${detail ?? "Unknown error"}`);
    this.name = "ApiError";
    this.body = body;
    this.reason = body?.error?.reason;
  }
}

/**
 * Typed accessor for endpoint-specific error extras carried in `error.extra`.
 * Returns the stringified value or undefined. Avoids `as string` casts at
 * call sites. Pair with ApiError.reason for the full canonical envelope.
 */
export function errorExtra(err: ApiError, key: string): string | undefined {
  const v = err.body?.error?.extra?.[key];
  return typeof v === "string" ? v : undefined;
}

/**
 * Boolean counterpart of `errorExtra`: returns the extra only when it is a
 * JSON boolean, else undefined. (`errorExtra` returns only strings.)
 */
export function errorExtraFlag(
  err: ApiError,
  key: string,
): boolean | undefined {
  const v = err.body?.error?.extra?.[key];
  return typeof v === "boolean" ? v : undefined;
}

/**
 * How long a token refresh may take before it is abandoned.
 *
 * `refreshPromise` is a module-global singleton: every caller that takes a
 * 401 in the same window awaits that one promise, so a refresh that never
 * settles blocks all of them for the life of the page. The dashboard makes
 * that concrete -- each blocked caller is holding one of the six concurrency
 * slots in lib/dashboard/data.ts, and the per-request deadline there cannot
 * help, because it aborts its own fetch's signal and this call is not on it.
 * Bounding the refresh here is what makes that deadline's guarantee true.
 *
 * A timeout resolves false, which is the same answer a network error or a
 * non-OK response already produces, so it introduces no new outcome -- it
 * only stops "no answer" from being an answer the caller waits on forever.
 */
const REFRESH_TIMEOUT_MS = 10_000;

/**
 * Attempt to refresh the access token using the httpOnly refresh cookie.
 * Returns true if refresh succeeded.
 */
async function refreshAccessToken(): Promise<boolean> {
  const controller = new AbortController();
  const deadline = globalThis.setTimeout(() => {
    controller.abort(new DOMException("timed out", "TimeoutError"));
  }, REFRESH_TIMEOUT_MS);
  try {
    const res = await fetch("/api/v1/auth/refresh", {
      method: "POST",
      credentials: "include",
      headers: {
        "X-Requested-With": "XMLHttpRequest",
      },
      signal: controller.signal,
    });
    if (!res.ok) return false;

    const body = (await res.json()) as APIResponse<{ accessToken: string }>;
    if (body.data?.accessToken) {
      setAccessToken(body.data.accessToken);
      return true;
    }
    return false;
  } catch (e) {
    console.info("token refresh failed:", e);
    return false;
  } finally {
    globalThis.clearTimeout(deadline);
  }
}

/**
 * The request replacing this session's tokens, while it is in flight. The
 * server ends the old tokens before it answers, so until then the refresh
 * cookie is refused and a refresh would sign the user out.
 */
let sessionChange: Promise<void> | null = null;

/** Takes the tokens a `replacesSession` request answered with. */
async function adoptTokens(request: Promise<Response>): Promise<void> {
  try {
    const res = await request;
    if (!res.ok) return;
    const token = (await res.clone().json())?.data?.accessToken;
    if (token) setAccessToken(token);
  } catch {
    // The caller sees the failure; there is no token to take.
  }
}

async function refreshOrAdopt(): Promise<boolean> {
  if (sessionChange) {
    const before = accessToken;
    await sessionChange;
    if (accessToken && accessToken !== before) return true;
  }
  return await refreshAccessToken();
}

/**
 * Refreshes the access token, joining a refresh already in flight. Resolves
 * whether it succeeded. For callers that hold the token outside api(), such
 * as a WebSocket that must authenticate again after its token expired.
 */
export function refreshSession(): Promise<boolean> {
  if (!refreshPromise) {
    refreshPromise = refreshOrAdopt().finally(() => {
      refreshPromise = null;
    });
  }
  return refreshPromise;
}

/**
 * Per-request transport controls shared by `api()` and every convenience
 * wrapper below.
 */
export interface RequestTargeting {
  /**
   * Cooperative cancellation. Pass `AbortController.signal` to cancel an
   * in-flight request — for example when the cluster or route changes while a
   * response is still outstanding.
   */
  signal?: AbortSignal;
  /**
   * Cluster this request is addressed to, overriding the ambient
   * `selectedCluster` signal for this call only.
   *
   * Pass it whenever the target must not be whatever the operator happens to
   * be looking at when the request is issued: a YAML apply pinned to the
   * cluster whose preview was reviewed (D4), or a capability read whose URL
   * path already names a cluster and whose header must agree with it or the
   * handler 409s.
   */
  clusterId?: string;
  /** Apply managed session pinning on shared account routes such as /users. */
  managedAccess?: boolean;
  /**
   * Set on a request that ends the session's tokens and answers with new
   * ones (`data.accessToken`), such as adding a first passkey. The new token
   * is taken from the response, and refreshes wait for it.
   */
  replacesSession?: boolean;
}

/**
 * Normalizes the optional last argument of the convenience wrappers, which
 * accept either a bare AbortSignal (the original signature, still used by
 * existing call sites) or the fuller targeting object.
 */
function targeting(opts?: AbortSignal | RequestTargeting): RequestTargeting {
  if (!opts) return {};
  return opts instanceof AbortSignal ? { signal: opts } : opts;
}

/**
 * Typed fetch wrapper for the k8sCenter API.
 *
 * - Injects Bearer token and X-Cluster-ID header
 * - Auto-refreshes on 401 (single concurrent refresh, replays queued requests)
 * - Parses error responses into ApiError
 * - Accepts an optional `signal` for cooperative cancellation; pass
 *   `AbortController.signal` from the caller to cancel in-flight requests.
 *
 * The target cluster is decided **once, here**, and every attempt this call
 * makes carries that same decision. It used to be read from
 * `selectedCluster.value` inside `doFetch`, which is invoked a second time on
 * the 401-refresh path below: a cluster switch landing during a token refresh
 * silently retargeted the retry, so a request the operator issued against one
 * cluster completed against another (AE2). Capturing it outside the closure is
 * the whole fix — do not move this read back in.
 */
export async function api<T>(
  path: string,
  options: RequestInit & RequestTargeting = {},
): Promise<APIResponse<T>> {
  const res = await send(path, options);

  // 204 No Content has no body — return empty envelope instead of failing on res.json()
  if (res.status === 204) {
    return { data: undefined as unknown as T } as APIResponse<T>;
  }

  // A bare 202 (e.g. POST /helm/check) carries no body either.
  if (res.status === 202) {
    const text = await res.text();
    return (text ? JSON.parse(text) : { data: undefined }) as APIResponse<T>;
  }

  return await res.json();
}

/**
 * GET a non-envelope response (a file download) through the same transport
 * as `api()`: bearer token, X-Cluster-ID, the single 401 refresh-and-retry,
 * and ApiError parsing of an error envelope. A success returns the body as a
 * Blob with the response headers (e.g. Content-Disposition).
 */
export async function apiBlob(
  path: string,
  opts?: AbortSignal | RequestTargeting,
): Promise<{ blob: Blob; headers: Headers; status: number }> {
  const res = await send(path, { method: "GET", ...targeting(opts) });
  return { blob: await res.blob(), headers: res.headers, status: res.status };
}

/** GET through the authenticated transport without buffering the body. */
export function apiStream(
  path: string,
  options: { clusterId: string; signal: AbortSignal; headers?: HeadersInit },
): Promise<Response> {
  return send(path, { ...options, method: "GET", cache: "no-store" });
}

/**
 * The shared transport behind `api()`, `apiStream()` and `apiBlob()`: returns the OK
 * response, or throws ApiError (with the response's headers) for any other.
 */
async function send(
  path: string,
  options: RequestInit & RequestTargeting,
): Promise<Response> {
  const { clusterId, managedAccess, replacesSession, ...init } = options;
  const targetCluster = clusterId ?? selectedCluster.value;
  const managed =
    managedAccess ||
    path.startsWith("/v1/access/") ||
    path.startsWith("/v1/admin/access/");
  const managedWrite = managed && !!init.method && init.method !== "GET";
  const originalToken = accessToken;
  // Pin the account before awaiting even an in-flight refresh. Another tab
  // can replace the refresh cookie while this page still displays its owner.
  const isAI = path.startsWith("/v1/ai/");
  const matchesAccount = isAI ? bindAIRequest?.() : undefined;

  const doFetch = async (): Promise<Response> => {
    // A refresh finishing later would put the old session's token back.
    if (replacesSession && refreshPromise) await refreshPromise;
    // A refresh can change the stream's session even for the same account.
    if (isAI) init.signal?.throwIfAborted();
    const headers = new Headers(init.headers);
    if (managedWrite && (!originalToken || originalToken !== accessToken)) {
      throw new ApiError(401, 401, "Session changed. Reload and review again.");
    }
    if (isAI && !matchesAccount?.(accessToken)) {
      throw new ApiError(401, 401, "AI account changed. Sign in again.");
    }
    if (accessToken) {
      headers.set("Authorization", `Bearer ${accessToken}`);
    }
    if (!managed || clusterId) headers.set("X-Cluster-ID", targetCluster);
    if (!headers.has("Content-Type") && init.body) {
      headers.set("Content-Type", "application/json");
    }
    // CSRF protection for state-changing requests
    if (init.method && init.method !== "GET") {
      headers.set("X-Requested-With", "XMLHttpRequest");
    }

    const request = fetch(`/api${path}`, {
      ...init,
      headers,
      credentials: "include",
      signal: init.signal,
    });
    if (replacesSession) {
      sessionChange = adoptTokens(request).finally(() => {
        sessionChange = null;
      });
      await sessionChange;
    }
    return await request;
  };

  let joined: boolean | undefined;
  if (!accessToken && refreshPromise) {
    joined = await refreshPromise;
  }

  // On 401, attempt a single token refresh and retry.
  // Check even when accessToken is null — after a full page reload the
  // in-memory token is gone but the httpOnly refresh cookie may still exist.
  const fetchWithRefresh = async (): Promise<Response> => {
    const sent = accessToken;
    const first = await doFetch();
    if (first.status !== 401) return first;
    // Never replay a managed write with credentials from a refreshed session.
    if (managedWrite) return first;
    // The token was replaced while this was in flight: retry with the new one.
    if (accessToken !== null && accessToken !== sent) return await doFetch();
    const refreshed = joined === false ? false : await refreshSession();
    if (refreshed) return await doFetch();
    // Refresh failed — clear token and redirect to login
    setAccessToken(null);
    if (typeof globalThis.document !== "undefined") {
      globalThis.location.href = "/login";
    }
    throw new ApiError(401, 401, "Session expired");
  };

  let res = await fetchWithRefresh();

  // On 428 step_up_required, ask the user to confirm their identity (joining
  // a confirmation already open) and retry once. The retry goes through the
  // 401 path again: the access token can expire while the dialog is open.
  // With no dialog mounted the 428 falls through as an ordinary ApiError.
  if (res.status === 428) {
    const challenge = stepUpChallengeFromBody(
      await res
        .clone()
        .json()
        .catch(() => undefined),
    );
    if (challenge) {
      const outcome = await requestStepUp(challenge);
      if (outcome === "cancelled") {
        const message = "Identity confirmation was cancelled";
        throw new ApiError(428, 428, message, {
          error: { code: 428, message, reason: STEP_UP_CANCELLED },
        });
      }
      if (outcome === "granted") {
        joined = undefined;
        res = await fetchWithRefresh();
      }
    }
  }

  if (!res.ok) {
    let errorBody: APIError | undefined;
    try {
      errorBody = await res.json();
    } catch {
      // Response wasn't JSON
    }
    // An enroll-only session reaching past enrollment goes to enrollment;
    // refreshing permissions cannot help it.
    const enrollmentRequired =
      res.status === 403 &&
      (errorBody?.error as { reason?: string } | undefined)?.reason ===
        PASSKEY_ENROLLMENT_REQUIRED;
    if (enrollmentRequired) goToPasskeyEnrollment();
    // On 403, notify auth layer to refresh permissions (self-correcting mechanism).
    //
    // Never for /v1/auth/* — the callback's own endpoint cannot be repaired by
    // re-calling it. `refreshPermissions` re-issues GET /v1/auth/me, which is
    // inside the backend's ClusterContext group and therefore 403s for a
    // non-admin carrying a non-local X-Cluster-ID. Without this guard that is
    // a self-feeding loop: one unthrottled request per round-trip, forever,
    // against an endpoint with no rate limit.
    if (
      res.status === 403 &&
      !enrollmentRequired &&
      on403Callback &&
      !path.startsWith("/v1/auth/")
    ) {
      on403Callback();
    }
    const err = new ApiError(
      res.status,
      errorBody?.error?.code ?? res.status,
      errorBody?.error?.message ?? res.statusText,
      errorBody as { error?: Record<string, unknown> } | undefined,
    );
    err.headers = res.headers;
    throw err;
  }

  return res;
}

/**
 * Convenience methods.
 *
 * The trailing options argument accepts either a bare AbortSignal or a
 * `RequestTargeting` object. The bare form is the pre-existing signature and
 * stays supported so the two call sites that use it keep working unchanged;
 * new call sites should pass the object, which can also pin `clusterId`.
 */
export const apiGet = <T>(
  path: string,
  opts?: AbortSignal | RequestTargeting,
) => api<T>(path, { method: "GET", ...targeting(opts) });

export const apiPost = <T>(
  path: string,
  body?: unknown,
  opts?: AbortSignal | RequestTargeting,
) =>
  api<T>(path, {
    method: "POST",
    body: body ? JSON.stringify(body) : undefined,
    ...targeting(opts),
  });

export const apiPut = <T>(
  path: string,
  body: unknown,
  opts?: AbortSignal | RequestTargeting,
) =>
  api<T>(path, {
    method: "PUT",
    body: JSON.stringify(body),
    ...targeting(opts),
  });

export async function apiDelete(
  path: string,
  opts?: AbortSignal | RequestTargeting,
): Promise<void> {
  await api<unknown>(path, { method: "DELETE", ...targeting(opts) });
}

/**
 * POST with a raw string body (e.g., YAML content).
 *
 * Cancellable and pinnable: the YAML flow issues a preview and an apply
 * against a target the operator reviewed, and must be able to both abandon an
 * in-flight preview when the operator switches clusters and address the apply
 * to the reviewed cluster rather than the current one.
 */
export const apiPostRaw = <T>(
  path: string,
  body: string,
  contentType = "text/yaml",
  opts?: AbortSignal | RequestTargeting,
) =>
  api<T>(path, {
    method: "POST",
    body,
    headers: { "Content-Type": contentType },
    ...targeting(opts),
  });

// --- Notification Center API ---

function notifQueryString(params: NotifListParams): string {
  const p = new URLSearchParams();
  if (params.source) p.set("source", params.source);
  if (params.severity) p.set("severity", params.severity);
  if (params.read) p.set("read", params.read);
  if (params.since) p.set("since", params.since);
  if (params.until) p.set("until", params.until);
  if (params.limit !== undefined) p.set("limit", String(params.limit));
  if (params.cursor !== undefined) p.set("cursor", params.cursor);
  else if (params.offset !== undefined) p.set("offset", String(params.offset));
  const qs = p.toString();
  return qs ? `?${qs}` : "";
}

// Every notification endpoint answers with a single `{ data }` envelope
// (the feed adds `metadata.total`), which `apiGet`/`apiPost` return as-is, so
// each type parameter is the payload itself, read as `res.data`.
export const notifApi = {
  // Feed
  list: (params: NotifListParams = {}, opts?: RequestTargeting) =>
    apiGet<AppNotification[] | null>(
      `/v1/notifications${notifQueryString(params)}`,
      opts,
    ),
  unreadCount: () =>
    apiGet<{ count: number }>("/v1/notifications/unread-count"),
  markRead: (id: string) => apiPost<void>(`/v1/notifications/${id}/read`),
  /** Fire-and-forget markRead that survives page navigation. */
  markReadQuiet: (id: string) =>
    api<void>(`/v1/notifications/${id}/read`, {
      method: "POST",
      keepalive: true,
    }),
  markAllRead: () => apiPost<void>("/v1/notifications/read-all"),

  // Channels (admin)
  listChannels: () =>
    apiGet<NotifChannel[] | null>("/v1/notifications/channels"),
  createChannel: (ch: NotifChannelInput) =>
    apiPost<{ id: string }>("/v1/notifications/channels", ch),
  updateChannel: (id: string, ch: NotifChannelInput) =>
    apiPut<void>(`/v1/notifications/channels/${id}`, ch),
  deleteChannel: (id: string) => apiDelete(`/v1/notifications/channels/${id}`),
  testChannel: (id: string) =>
    apiPost<{ status: string }>(`/v1/notifications/channels/${id}/test`),

  // Rules (admin)
  listRules: () => apiGet<NotifRule[] | null>("/v1/notifications/rules"),
  createRule: (rule: NotifRuleInput) =>
    apiPost<{ id: string }>("/v1/notifications/rules", rule),
  updateRule: (id: string, rule: NotifRuleInput) =>
    apiPut<void>(`/v1/notifications/rules/${id}`, rule),
  deleteRule: (id: string) => apiDelete(`/v1/notifications/rules/${id}`),
};

// Namespace limits API (ResourceQuota + LimitRange management)
export const limitsApi = {
  status: () => apiGet<LimitsStatus>("/v1/limits/status"),
  list: () => apiGet<NamespaceSummary[]>("/v1/limits/namespaces"),
  get: (namespace: string) =>
    apiGet<NamespaceLimits>(`/v1/limits/namespaces/${namespace}`),
};

/** GET /v1/auth/stepup: the caller's step-up window. */
export interface StepUpStatus {
  active: boolean;
  /** How the open window was opened; absent when inactive. */
  method?: StepUpMethod;
  expiresAt?: string;
  remainingSeconds: number;
  /** Methods the caller can confirm with, strongest first. */
  methods: StepUpMethod[];
  windowSeconds: number;
}

// Step-up re-verification API (passkey plan U3-U5). None of these can
// return the 428 they exist to clear.
export const stepUpApi = {
  status: () => apiGet<StepUpStatus>("/v1/auth/stepup"),
  end: () => apiDelete("/v1/auth/stepup"),
  /** Opens a window by re-entering the password (local, LDAP). */
  password: (password: string) =>
    apiPost<StepUpStatus>("/v1/auth/stepup/password", { password }),
  /**
   * Starts an OIDC re-sign-in. A popup flow passes nothing; the full-redirect
   * fallback passes the path to come back to.
   */
  startOIDC: (returnPath?: string) =>
    apiPost<{ authorizationUrl: string }>(
      "/v1/auth/stepup/oidc/start",
      returnPath === undefined ? {} : { redirect: true, returnPath },
    ),
};
