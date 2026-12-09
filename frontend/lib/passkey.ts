/**
 * Client-only module: browser passkey (WebAuthn) ceremonies for sign-in,
 * enrollment, setup, the account page and step-up (passkey plan U13, KTD1).
 *
 * The server speaks go-webauthn's JSON: creation options arrive as
 * `{ publicKey: {...} }` with base64url binary fields, and it reads the
 * credential's `toJSON()` form back. The browser's own JSON helpers do the
 * conversion where they exist; a small fallback covers browsers without
 * them.
 *
 * Public passkey endpoints (sign-in, enrollment, setup) go through
 * `postPublic`, not `api()`: a 401 there means the ceremony failed, not that
 * a session expired, so it must not trigger api()'s refresh-and-redirect.
 *
 * Every browser global is read through a `PasskeyEnv`, which tests replace.
 */

import { ApiError, api } from "@/lib/api.ts";
import type { APIResponse } from "@/lib/k8s-types.ts";

/** A credential as navigator.credentials returns it. */
export interface BrowserCredential {
  id: string;
  rawId: ArrayBuffer;
  type: string;
  authenticatorAttachment?: string | null;
  response: {
    clientDataJSON: ArrayBuffer;
    attestationObject?: ArrayBuffer;
    getTransports?: () => string[];
    authenticatorData?: ArrayBuffer;
    getAuthenticatorData?: () => ArrayBuffer;
    getPublicKey?: () => ArrayBuffer | null;
    signature?: ArrayBuffer;
    userHandle?: ArrayBuffer | null;
  };
  getClientExtensionResults?: () => Record<string, unknown>;
  toJSON?: () => unknown;
}

/** The PublicKeyCredential statics the helpers use; all but the class itself are optional. */
export interface PublicKeyCredentialStatics {
  parseCreationOptionsFromJSON?: (json: unknown) => unknown;
  parseRequestOptionsFromJSON?: (json: unknown) => unknown;
  isConditionalMediationAvailable?: () => Promise<boolean>;
  signalUnknownCredential?: (o: {
    rpId: string;
    credentialId: string;
  }) => Promise<void>;
  signalAllAcceptedCredentials?: (o: {
    rpId: string;
    userId: string;
    allAcceptedCredentialIds: string[];
  }) => Promise<void>;
}

/** The browser globals the helpers read. */
export interface PasskeyEnv {
  isSecureContext?: boolean;
  PublicKeyCredential?: PublicKeyCredentialStatics;
  navigator?: {
    credentials?: {
      create(options: unknown): Promise<unknown>;
      get(options: unknown): Promise<unknown>;
    };
  };
}

function browserEnv(): PasskeyEnv {
  return globalThis as unknown as PasskeyEnv;
}

/**
 * Whether this browser can use passkeys here: a secure context (HTTPS, or
 * localhost) with WebAuthn. Whether the install offers them is a separate
 * question, answered by /auth/providers' `passkeysAvailable`.
 */
export function passkeysSupported(env: PasskeyEnv = browserEnv()): boolean {
  return (
    env.isSecureContext === true &&
    typeof env.PublicKeyCredential === "function" &&
    typeof env.navigator?.credentials?.create === "function" &&
    typeof env.navigator?.credentials?.get === "function"
  );
}

// --- base64url ---------------------------------------------------------

export function bytesToBase64url(buf: ArrayBuffer | Uint8Array): string {
  const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

export function base64urlToBytes(s: string): Uint8Array<ArrayBuffer> {
  const b64 = s.replaceAll("-", "+").replaceAll("_", "/");
  const bin = atob(b64 + "=".repeat((4 - (b64.length % 4)) % 4));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// --- options and credentials -------------------------------------------

/** go-webauthn's wire form of creation or request options. */
export interface ServerOptions {
  publicKey: Record<string, unknown>;
  mediation?: string;
}

type Descriptor = { id: string } & Record<string, unknown>;

function decodeDescriptors(list: unknown): unknown {
  if (!Array.isArray(list)) return list;
  return list.map((d: Descriptor) => ({ ...d, id: base64urlToBytes(d.id) }));
}

/** Creation options for navigator.credentials.create's `publicKey`. */
export function creationOptions(
  json: Record<string, unknown>,
  env: PasskeyEnv = browserEnv(),
): unknown {
  const parse = env.PublicKeyCredential?.parseCreationOptionsFromJSON;
  if (parse) return parse(json);
  const user = json.user as Record<string, unknown>;
  return {
    ...json,
    challenge: base64urlToBytes(json.challenge as string),
    user: { ...user, id: base64urlToBytes(user.id as string) },
    excludeCredentials: decodeDescriptors(json.excludeCredentials),
  };
}

/** Request options for navigator.credentials.get's `publicKey`. */
export function requestOptions(
  json: Record<string, unknown>,
  env: PasskeyEnv = browserEnv(),
): unknown {
  const parse = env.PublicKeyCredential?.parseRequestOptionsFromJSON;
  if (parse) return parse(json);
  return {
    ...json,
    challenge: base64urlToBytes(json.challenge as string),
    allowCredentials: decodeDescriptors(json.allowCredentials),
  };
}

/**
 * The response fields go-webauthn decodes as base64url text. One that holds
 * anything else fails the whole ceremony with "expected a JSON string".
 */
const RESPONSE_BYTES = [
  "clientDataJSON",
  "attestationObject",
  "authenticatorData",
  "publicKey",
  "signature",
  "userHandle",
] as const;
type ResponseBytes = (typeof RESPONSE_BYTES)[number];

/**
 * Registration fields go-webauthn decodes but never checks (it reads the
 * attestation object instead), so one that cannot be read is left out
 * rather than sent unreadable.
 */
const UNCHECKED_REGISTRATION_BYTES = new Set<ResponseBytes>([
  "authenticatorData",
  "publicKey",
]);

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isByte(value: unknown): boolean {
  return (
    Number.isInteger(value) &&
    (value as number) >= 0 &&
    (value as number) <= 255
  );
}

/**
 * value as base64url text: a string as given (standard base64 rewritten to
 * the URL alphabet), bytes encoded, or undefined when it holds neither.
 */
function asBase64url(value: unknown): string | undefined {
  if (typeof value === "string") {
    return value.replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
  }
  if (ArrayBuffer.isView(value)) {
    return bytesToBase64url(
      new Uint8Array(value.buffer, value.byteOffset, value.byteLength),
    );
  }
  // Checked by tag, not instanceof: an extension's buffer may come from
  // another realm.
  if (Object.prototype.toString.call(value) === "[object ArrayBuffer]") {
    return bytesToBase64url(new Uint8Array(value as ArrayBuffer));
  }
  if (Array.isArray(value) && value.every(isByte)) {
    return bytesToBase64url(new Uint8Array(value));
  }
  return undefined;
}

/** The bytes behind a response field, read from the credential itself. */
function rawResponseBytes(cred: BrowserCredential, field: ResponseBytes) {
  const r = cred.response;
  try {
    if (field === "publicKey") return r.getPublicKey?.();
    if (field === "authenticatorData") {
      return r.authenticatorData ?? r.getAuthenticatorData?.();
    }
    return r[field];
  } catch {
    return undefined;
  }
}

/**
 * The browser's toJSON() form with every binary field as base64url text.
 * Chrome's own passkeys already send that; a password manager that creates
 * the passkey can hand back raw bytes instead. A field that is not text is
 * encoded, or read again from the credential when it holds no bytes either.
 */
function normalizeCredentialJSON(
  json: unknown,
  cred: BrowserCredential,
): unknown {
  if (!isRecord(json)) return json;
  const out: Record<string, unknown> = { ...json };
  if (out.rawId != null) {
    out.rawId = asBase64url(out.rawId) ?? asBase64url(cred.rawId) ?? out.rawId;
  }
  if (!isRecord(out.response)) return out;
  const response: Record<string, unknown> = { ...out.response };
  const registration = response.attestationObject != null;
  for (const field of RESPONSE_BYTES) {
    if (response[field] == null) continue;
    const text =
      asBase64url(response[field]) ??
      asBase64url(rawResponseBytes(cred, field));
    if (text !== undefined) response[field] = text;
    else if (registration && UNCHECKED_REGISTRATION_BYTES.has(field)) {
      delete response[field];
    }
  }
  out.response = response;
  return out;
}

/** The credential in the JSON form the server reads. */
export function credentialJSON(cred: BrowserCredential): unknown {
  if (typeof cred.toJSON === "function") {
    return normalizeCredentialJSON(cred.toJSON(), cred);
  }
  const r = cred.response;
  const response = r.attestationObject
    ? {
        clientDataJSON: bytesToBase64url(r.clientDataJSON),
        attestationObject: bytesToBase64url(r.attestationObject),
        transports: r.getTransports?.() ?? [],
      }
    : {
        clientDataJSON: bytesToBase64url(r.clientDataJSON),
        authenticatorData: bytesToBase64url(
          r.authenticatorData ?? new ArrayBuffer(0),
        ),
        signature: bytesToBase64url(r.signature ?? new ArrayBuffer(0)),
        userHandle: r.userHandle ? bytesToBase64url(r.userHandle) : undefined,
      };
  return {
    id: cred.id,
    rawId: bytesToBase64url(cred.rawId),
    type: cred.type,
    authenticatorAttachment: cred.authenticatorAttachment ?? undefined,
    clientExtensionResults: cred.getClientExtensionResults?.() ?? {},
    response,
  };
}

/**
 * Whether err is the browser's answer to a ceremony the user dismissed, or
 * one aborted: nothing to report as a failure.
 */
export function isPasskeyCancelled(err: unknown): boolean {
  const name = (err as { name?: unknown } | null)?.name;
  return name === "NotAllowedError" || name === "AbortError";
}

/** Runs a registration ceremony and returns the credential's JSON. */
export async function createPasskey(
  options: ServerOptions,
  env: PasskeyEnv = browserEnv(),
): Promise<unknown> {
  const credentials = env.navigator?.credentials;
  if (!credentials) throw new Error("passkeys are not supported here");
  const cred = await credentials.create({
    publicKey: creationOptions(options.publicKey, env),
  });
  if (!cred) throw new Error("no passkey was created");
  return credentialJSON(cred as BrowserCredential);
}

/**
 * Runs an authentication ceremony and returns the credential's JSON.
 * `conditional` asks for autofill (conditional mediation) instead of a
 * modal prompt.
 */
export async function getPasskey(
  options: ServerOptions,
  opts: { conditional?: boolean; signal?: AbortSignal } = {},
  env: PasskeyEnv = browserEnv(),
): Promise<unknown> {
  const credentials = env.navigator?.credentials;
  if (!credentials) throw new Error("passkeys are not supported here");
  const cred = await credentials.get({
    publicKey: requestOptions(options.publicKey, env),
    ...(opts.conditional ? { mediation: "conditional" } : {}),
    ...(opts.signal ? { signal: opts.signal } : {}),
  });
  if (!cred) throw new Error("no passkey was chosen");
  return credentialJSON(cred as BrowserCredential);
}

// --- public endpoints ----------------------------------------------------

/** A begun ceremony, as every passkey begin endpoint returns it. */
export interface PasskeyCeremony {
  ceremonyId: string;
  options: ServerOptions;
}

/** The tokens a passkey sign-in, enrollment or setup returns. */
export interface SessionTokens {
  accessToken: string;
  expiresIn: number;
}

/**
 * POSTs body as JSON to a public passkey endpoint (`/v1/auth/passkey/...`)
 * and returns its data. A failure is an ApiError carrying the server's
 * message as `detail`; it never refreshes or redirects.
 */
export async function postPublic<T>(path: string, body: unknown): Promise<T> {
  const res = await fetch(`/api${path}`, {
    method: "POST",
    credentials: "include",
    headers: {
      "Content-Type": "application/json",
      "X-Requested-With": "XMLHttpRequest",
    },
    body: JSON.stringify(body),
  });
  let parsed: (APIResponse<T> & { error?: { message?: string } }) | null = null;
  try {
    parsed = await res.json();
  } catch {
    // A body that is not JSON is reported by status alone.
  }
  if (!res.ok || !parsed) {
    throw new ApiError(
      res.status,
      res.status,
      parsed?.error?.message,
      parsed ?? undefined,
    );
  }
  return parsed.data;
}

// --- sign-in -------------------------------------------------------------

/** The pending autofill request, aborted before any button ceremony. */
let conditional: AbortController | null = null;

/** Aborts a pending autofill request, if any. */
export function abortConditional(): void {
  conditional?.abort();
  conditional = null;
}

/** Whether the browser offers passkeys from the username field's autofill. */
export async function conditionalAvailable(
  env: PasskeyEnv = browserEnv(),
): Promise<boolean> {
  try {
    return (
      passkeysSupported(env) &&
      (await env.PublicKeyCredential?.isConditionalMediationAvailable?.()) ===
        true
    );
  } catch {
    return false;
  }
}

async function signIn(
  opts: { conditional?: boolean; signal?: AbortSignal },
  env: PasskeyEnv,
): Promise<SessionTokens> {
  const begun = await postPublic<PasskeyCeremony>(
    "/v1/auth/passkey/login/begin",
    {},
  );
  const credential = await getPasskey(begun.options, opts, env);
  return await postPublic<SessionTokens>("/v1/auth/passkey/login/finish", {
    ceremonyId: begun.ceremonyId,
    credential,
  });
}

/**
 * Signs in with a passkey the user picks from a browser prompt (the
 * "Sign in with passkey" button). A pending autofill request is aborted
 * first, since a browser runs one ceremony at a time.
 */
export function signInWithPasskey(
  env: PasskeyEnv = browserEnv(),
): Promise<SessionTokens> {
  abortConditional();
  return signIn({}, env);
}

/**
 * Offers passkeys in the username field's autofill and signs in with the
 * one the user picks. Resolves null when the request was aborted, which
 * happens when a button ceremony starts.
 */
export async function signInWithAutofill(
  env: PasskeyEnv = browserEnv(),
): Promise<SessionTokens | null> {
  abortConditional();
  const controller = new AbortController();
  conditional = controller;
  try {
    return await signIn({ conditional: true, signal: controller.signal }, env);
  } catch (err) {
    if (controller.signal.aborted) return null;
    throw err;
  } finally {
    if (conditional === controller) conditional = null;
  }
}

// --- the Signal API (R9) ---------------------------------------------------

/** GET /v1/auth/me/passkeys/accepted. */
export interface AcceptedPasskeys {
  rpId: string;
  userId: string;
  credentialIds: string[];
}

/** The signed-in user's accepted passkeys, or null when they cannot be read. */
async function acceptedPasskeys(): Promise<AcceptedPasskeys | null> {
  try {
    const { data } = await api<AcceptedPasskeys>(
      "/v1/auth/me/passkeys/accepted",
    );
    return data;
  } catch (err) {
    console.info("passkey signal failed:", err);
    return null;
  }
}

/** Signals data as the full accepted list, unless it is empty. */
async function signalAccepted(
  data: AcceptedPasskeys,
  env: PasskeyEnv,
): Promise<void> {
  const signal = env.PublicKeyCredential?.signalAllAcceptedCredentials;
  if (!signal || !data.userId || data.credentialIds.length === 0) return;
  try {
    await signal.call(env.PublicKeyCredential, {
      rpId: data.rpId,
      userId: data.userId,
      allAcceptedCredentialIds: data.credentialIds,
    });
  } catch (err) {
    console.info("passkey signal failed:", err);
  }
}

/**
 * Tells the password manager which of the signed-in user's passkeys the
 * server still accepts, so one removed or revoked elsewhere stops being
 * offered. Called after every passkey sign-in and when the account page
 * loads. It never signals an empty list, and it never throws: it only
 * tidies the password manager.
 */
export async function syncAcceptedPasskeys(
  env: PasskeyEnv = browserEnv(),
): Promise<void> {
  if (!env.PublicKeyCredential?.signalAllAcceptedCredentials) return;
  const data = await acceptedPasskeys();
  if (data) await signalAccepted(data, env);
}

/**
 * Tells the password manager that the signed-in user's passkey with
 * credentialId (base64url, as the removal returned it) is gone, then
 * signals the ones still accepted. Like syncAcceptedPasskeys, it never
 * throws.
 */
export async function signalRemovedPasskey(
  credentialId: string,
  env: PasskeyEnv = browserEnv(),
): Promise<void> {
  const unknown = env.PublicKeyCredential?.signalUnknownCredential;
  if (!unknown && !env.PublicKeyCredential?.signalAllAcceptedCredentials) {
    return;
  }
  const data = await acceptedPasskeys();
  if (!data) return;
  if (unknown && credentialId) {
    try {
      await unknown.call(env.PublicKeyCredential, {
        rpId: data.rpId,
        credentialId,
      });
    } catch (err) {
      console.info("passkey signal failed:", err);
    }
  }
  await signalAccepted(data, env);
}
