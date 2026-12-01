/**
 * Client-only module — MUST NOT be imported in server-rendered components.
 * Its module-level state (the registered handler, the request in flight)
 * is a process-global singleton under SSR.
 *
 * Step-up re-verification (passkey plan KTD5, KTD7): the backend refuses a
 * guarded action with 428 and reason `step_up_required` until the sign-in
 * session holds a short window. `api.ts` asks this module to open one, then
 * retries the request once. Every request that hits the 428 while a
 * confirmation is already open joins it, so the user sees one dialog.
 *
 * The dialog island registers itself as the handler. A page without it gets
 * "unavailable", and the caller sees the plain 428 error.
 *
 * This module must not import `api.ts`, which imports it.
 */
import { signal } from "@/src/lib/signals.ts";

/** APIError.reason of a refused guarded action (and the exec error frame). */
export const STEP_UP_REQUIRED = "step_up_required";
/** ApiError.reason when the user cancels the confirmation. */
export const STEP_UP_CANCELLED = "step_up_cancelled";

export const STEP_UP_METHODS = ["passkey", "password", "oidc"] as const;
export type StepUpMethod = (typeof STEP_UP_METHODS)[number];

/** Used when the server does not say how long a window lasts. */
export const DEFAULT_STEP_UP_WINDOW_SECONDS = 600;

/** What the server said when it asked for a confirmation. */
export interface StepUpChallenge {
  /** The methods the user can confirm with, strongest first. */
  methods: StepUpMethod[];
  windowSeconds: number;
}

/**
 * How a confirmation ended: a window is open, the user cancelled, or no
 * dialog is mounted to ask.
 */
export type StepUpOutcome = "granted" | "cancelled" | "unavailable";

/** Asks the user to confirm; resolves once a window is open or they cancel. */
export type StepUpHandler = (
  challenge: StepUpChallenge,
) => Promise<"granted" | "cancelled">;

let handler: StepUpHandler | null = null;
let inFlight: Promise<StepUpOutcome> | null = null;

/**
 * Bumped each time a window opens, so the elevated indicator re-reads the
 * window's status.
 */
export const stepUpGrants = signal(0);

/**
 * Registers the handler that asks the user to confirm, replacing the current
 * one, and returns the one it replaced (so a test, or an unmounting dialog,
 * can put it back).
 */
export function setStepUpHandler(
  next: StepUpHandler | null,
): StepUpHandler | null {
  const previous = handler;
  handler = next;
  return previous;
}

/**
 * Asks the user to confirm their identity, joining a confirmation already in
 * progress. A handler that throws counts as a cancellation.
 */
export function requestStepUp(
  challenge: StepUpChallenge,
): Promise<StepUpOutcome> {
  if (inFlight) return inFlight;
  const ask = handler;
  if (!ask) return Promise.resolve("unavailable");
  const request: Promise<StepUpOutcome> = ask(challenge)
    .then((outcome) => {
      if (outcome === "granted") stepUpGrants.value++;
      return outcome;
    })
    .catch(() => "cancelled" as const)
    .finally(() => {
      if (inFlight === request) inFlight = null;
    });
  inFlight = request;
  return request;
}

function isStepUpMethod(m: unknown): m is StepUpMethod {
  return (STEP_UP_METHODS as readonly unknown[]).includes(m);
}

/**
 * Builds a challenge from the fields the server sends (the 428 error's
 * `reason` and `extra`, or an exec error frame), or returns null when the
 * reason is not `step_up_required`. Unknown methods are dropped.
 */
export function parseStepUpChallenge(
  reason: unknown,
  methods: unknown,
  windowSeconds: unknown,
): StepUpChallenge | null {
  if (reason !== STEP_UP_REQUIRED) return null;
  return {
    methods: Array.isArray(methods) ? methods.filter(isStepUpMethod) : [],
    windowSeconds:
      typeof windowSeconds === "number" && windowSeconds > 0
        ? windowSeconds
        : DEFAULT_STEP_UP_WINDOW_SECONDS,
  };
}

/** The challenge in a 428 error envelope, or null when it is not one. */
export function stepUpChallengeFromBody(body: unknown): StepUpChallenge | null {
  const error = (
    body as {
      error?: {
        reason?: unknown;
        extra?: { methods?: unknown; windowSeconds?: unknown };
      };
    } | null
  )?.error;
  return parseStepUpChallenge(
    error?.reason,
    error?.extra?.methods,
    error?.extra?.windowSeconds,
  );
}
