/**
 * Client-only module — MUST NOT be imported in server-rendered components.
 * Module-level signals are process-global singletons in Deno; importing
 * this server-side would leak auth state across SSR requests.
 */

import {
  api,
  getAccessToken,
  goToPasskeyEnrollment,
  onAIRequest,
  onForbidden,
  PASSKEY_REQUIRED_PATH,
  setAccessToken,
} from "@/lib/api.ts";
import {
  LOCAL_CLUSTER_ID,
  LOCAL_GENERATION,
  switchCluster,
} from "@/lib/cluster.ts";
import { clearPendingCaptures } from "@/lib/incident-create.ts";
import type { RBACSummary, UserInfo } from "@/lib/k8s-types.ts";
import { selectedNamespace } from "@/lib/namespace.ts";
import {
  base64urlToBytes,
  type SessionTokens,
  signInWithAutofill,
  signInWithPasskey,
  syncAcceptedPasskeys,
} from "@/lib/passkey.ts";
import { clearPendingApplies } from "@/lib/pending-apply.ts";
import { computed, signal } from "@/src/lib/signals.ts";

/** Reactive user state. */
const userSignal = signal<UserInfo | null>(null);
const loadingSignal = signal(false);
/**
 * Whether a user load has started since the page loaded (or since logout).
 * Before the first one, "no user" means "not loaded yet", not "failed".
 */
const loadAttemptedSignal = signal(false);

/** RBAC permissions from /auth/me — keyed by namespace + cluster-scoped. */
const rbacSignal = signal<RBACSummary | null>(null);

/**
 * The session's scope from /auth/me: "enroll" for an enroll-only session (a
 * password user signed in under the require-passkeys policy, passkey plan
 * KTD14), null for a full one or when no user is loaded.
 */
const scopeSignal = signal<string | null>(null);
const ENROLL_SCOPE = "enroll";
const MANAGED_ACCESS_PATH = "/settings/access";

/** Whether the user is authenticated. */
const isAuthenticated = computed(() => userSignal.value !== null);

// Prevent replaying an AI request under a different account after refresh
// or step-up. The backend still verifies the signature and authorizes access.
onAIRequest(() => {
  const { id, provider } = userSignal.peek() ?? {};
  return (token) => {
    const current = userSignal.peek();
    if (
      !id ||
      !provider ||
      current?.id !== id ||
      current.provider !== provider ||
      !token ||
      !/^[\w-]+\.[\w-]+\.[\w-]+$/.test(token)
    )
      return false;
    try {
      const payload = base64urlToBytes(token.split(".")[1]);
      const claims = JSON.parse(
        new TextDecoder("utf-8", { fatal: true }).decode(payload),
      );
      return claims.sub === id && claims.provider === provider;
    } catch {
      return false;
    }
  };
});

// Self-correcting: on any 403, refresh RBAC permissions for the current namespace.
// This handles the case where permissions changed while the user was active.
onForbidden(() => {
  const ns = selectedNamespace.value;
  if (ns && ns !== "all") {
    refreshPermissions(ns);
  }
});

/**
 * Log in with username and password.
 * Stores the access token in memory and returns the session's landing page.
 * @param provider — optional provider ID (default: "local"). Use LDAP provider ID for LDAP login.
 */
export async function login(
  username: string,
  password: string,
  provider?: string,
): Promise<string> {
  const body: Record<string, string> = { username, password };
  if (provider && provider !== "local") {
    body.provider = provider;
  }

  const res = await api<{ accessToken: string; expiresIn: number }>(
    "/v1/auth/login",
    {
      method: "POST",
      body: JSON.stringify(body),
    },
  );
  setAccessToken(res.data.accessToken);
  // Backend login returns only the token — fetch user info separately
  return signInDestination();
}

/**
 * Starts the session a passkey sign-in returned, as login() does, then tells
 * the password manager which passkeys the server still accepts (R9).
 */
async function startPasskeySession(tokens: SessionTokens): Promise<string> {
  setAccessToken(tokens.accessToken);
  const destination = await signInDestination();
  await syncAcceptedPasskeys();
  return destination;
}

/** Signs in with a passkey the user picks from the browser's prompt. */
export async function loginWithPasskey(): Promise<string> {
  return startPasskeySession(await signInWithPasskey());
}

/**
 * Offers passkeys in the username field's autofill and signs in with the one
 * the user picks. Resolves false when the request was aborted (the user
 * pressed the passkey button instead, or left the page).
 */
export async function loginWithPasskeyAutofill(): Promise<string | false> {
  const tokens = await signInWithAutofill();
  if (!tokens) return false;
  return startPasskeySession(tokens);
}

/**
 * Handle the OIDC callback by exchanging the httpOnly cookie for an access token.
 * Called from the /auth/callback page after an OIDC redirect.
 */
export async function handleOIDCCallback(): Promise<string | false> {
  try {
    const res = await api<{ accessToken: string }>(
      "/auth/oidc-token-exchange",
      {
        method: "POST",
      },
    );
    if (res.data.accessToken) {
      setAccessToken(res.data.accessToken);
      return signInDestination();
    }
    return false;
  } catch {
    return false;
  }
}

/**
 * Whether the loaded session is enroll-only. A plain read for code outside a
 * component (it does not subscribe).
 */
export function sessionIsEnrollOnly(): boolean {
  return scopeSignal.peek() === ENROLL_SCOPE;
}

/**
 * The signed-in user's id, or null when no user is loaded. A plain read for
 * code outside a component (it does not subscribe).
 */
export function currentUserId(): string | null {
  return userSignal.peek()?.id ?? null;
}

/**
 * Log out — invalidate refresh token, clear local state.
 */
export async function logout(): Promise<void> {
  try {
    await api("/v1/auth/logout", { method: "POST" });
  } catch {
    // Best-effort — clear local state regardless
  }
  setAccessToken(null);
  // Other tabs may still be displaying private data without making requests.
  // Never broadcast an identity, token or any content from this session.
  try {
    const channel = new window.BroadcastChannel("kc:sign-out");
    channel.postMessage(null);
    channel.close();
  } catch {
    // Restricted browser contexts must still complete local sign-out.
  }
  userSignal.value = null;
  rbacSignal.value = null;
  scopeSignal.value = null;
  loadAttemptedSignal.value = false;
  // An unknown-outcome apply id, and a pending capture-to-incident key or
  // incident, belong to the session that recorded them.
  clearPendingApplies();
  clearPendingCaptures();
  // The selected cluster is persisted per browser profile, not per session,
  // so without this the next identity on this machine inherits the previous
  // operator's target -- and if they are not an admin, every request 403s.
  switchCluster(LOCAL_CLUSTER_ID, LOCAL_GENERATION);
}

/**
 * Fetch current user info and RBAC permissions from /auth/me.
 * Optionally scoped to a single namespace for efficiency.
 */
export async function fetchCurrentUser(
  namespace?: string,
): Promise<UserInfo | null> {
  return (await loadSession(namespace, false))?.user ?? null;
}

type SessionInfo = {
  user: UserInfo;
  rbac: RBACSummary | null;
  scope?: string;
  managedAccess?: boolean;
};

// The sign-in page owns navigation. Resolve its destination from this
// session's response, before a legacy dashboard or its requests can start.
export async function signInDestination(): Promise<string> {
  const session = await loadSession(undefined, true);
  if (!session) return "/login";
  // An expired session can leave another operator's remote target behind.
  // Keep the selection only for an administrator allowed to use it.
  if (!session.user?.roles?.includes("admin")) {
    switchCluster(LOCAL_CLUSTER_ID, LOCAL_GENERATION);
  }
  if (session.scope === ENROLL_SCOPE) return PASSKEY_REQUIRED_PATH;
  return session.managedAccess ? MANAGED_ACCESS_PATH : "/";
}

async function loadSession(
  namespace: string | undefined,
  signingIn: boolean,
): Promise<SessionInfo | null> {
  // Don't bail on missing token — api() will attempt a refresh via
  // the httpOnly cookie on 401, then retry the request.
  try {
    loadAttemptedSignal.value = true;
    loadingSignal.value = true;
    const params = namespace
      ? `?namespace=${encodeURIComponent(namespace)}`
      : "";
    const res = await api<SessionInfo>(`/v1/auth/me${params}`, {
      method: "GET",
      // Discover this account before trusting a previous session's target.
      clusterId: signingIn ? LOCAL_CLUSTER_ID : undefined,
    });
    // The pilot has an independent shell. Do not expose a null RBAC summary
    // to legacy controls that interpret it as an optimistic loading state.
    if (
      !signingIn &&
      res.data.managedAccess &&
      res.data.scope !== ENROLL_SCOPE &&
      !["/login", MANAGED_ACCESS_PATH, `${MANAGED_ACCESS_PATH}/`].includes(
        globalThis.location.pathname,
      )
    ) {
      globalThis.location.replace(MANAGED_ACCESS_PATH);
      return null;
    }
    userSignal.value = res.data.user;
    rbacSignal.value = res.data.rbac;
    scopeSignal.value = res.data.scope ?? null;
    // Every page loads the user, so this is the guard that keeps an
    // enroll-only session on the enrollment page.
    if (!signingIn && res.data.scope === ENROLL_SCOPE) goToPasskeyEnrollment();
    return res.data;
  } catch (e) {
    console.info("fetchCurrentUser failed:", e);
    userSignal.value = null;
    rbacSignal.value = null;
    scopeSignal.value = null;
    return null;
  } finally {
    loadingSignal.value = false;
  }
}

/**
 * Re-fetch RBAC permissions for a specific namespace.
 * Called when the namespace selector changes.
 */
/**
 * Guards against re-entry while a permission refresh is in flight.
 *
 * `onForbidden` fires on every 403, and this function's own request can 403,
 * so without the guard a single failing identity fans out one request per
 * round-trip. api.ts additionally refuses to invoke the callback for
 * /v1/auth/* at all; this is the second line of defence, and it also collapses
 * the burst when many islands 403 at the same moment.
 */
let refreshingPermissions = false;

export async function refreshPermissions(namespace: string): Promise<void> {
  if (!getAccessToken()) return;
  if (refreshingPermissions) return;
  refreshingPermissions = true;
  try {
    const res = await api<{ user: UserInfo; rbac: RBACSummary }>(
      `/v1/auth/me?namespace=${encodeURIComponent(namespace)}`,
      { method: "GET" },
    );
    rbacSignal.value = res.data.rbac;
  } catch (e) {
    console.info("refreshPermissions failed:", e);
    // null = optimistic (allow all actions until permissions load)
    rbacSignal.value = null;
  } finally {
    refreshingPermissions = false;
  }
}

/**
 * Reactive auth state for use in islands.
 */
export function useAuth() {
  return {
    user: userSignal,
    rbac: rbacSignal,
    isAuthenticated,
    loading: loadingSignal,
    loadAttempted: loadAttemptedSignal,
    login,
    loginWithPasskey,
    loginWithPasskeyAutofill,
    logout,
    fetchCurrentUser,
    refreshPermissions,
  };
}
