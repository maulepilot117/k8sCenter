import {
  type FormEvent,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { ApiError, stepUpApi } from "@/lib/api.ts";
import {
  type StepUpChallenge,
  type StepUpHandler,
  type StepUpMethod,
  setStepUpHandler,
} from "@/lib/step-up.ts";

/**
 * Asks the user to confirm their identity when a guarded action is refused
 * with 428 step_up_required (passkey plan U5, KTD7, KTD9). Mounted once in
 * ChromeLayout; `api.ts` reaches it through `lib/step-up.ts`, and every
 * request refused while it is open waits on the same answer.
 *
 * It stacks above whatever dialog the action came from (a delete
 * confirmation stays mounted underneath and completes after the retry), so
 * it takes Escape in the capture phase and stops it there.
 *
 * OIDC users confirm in a popup. The popup's window handle is kept only to
 * notice that it was blocked or closed: success is learned solely by polling
 * GET /auth/stepup, never from a message another window sends.
 */

/** Methods this build can confirm with, in the server's order. Passkey is PR2. */
const SUPPORTED: ReadonlySet<StepUpMethod> = new Set(["password", "oidc"]);

const POPUP_NAME = "k8scenter-step-up";
const POPUP_FEATURES = "popup,width=520,height=680";

type OIDCState =
  | "idle"
  | "starting"
  | "waiting" // popup open, polling
  | "closed" // popup closed without a window opening
  | "blocked"; // the browser refused to open the popup

interface Props {
  /** How often the OIDC wait polls the window's status, in ms. */
  pollMs?: number;
}

function describeError(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 403) return "Incorrect password.";
    if (err.status === 429) {
      const retry = err.headers?.get("Retry-After");
      return retry
        ? `Too many attempts. Try again in ${retry} seconds.`
        : "Too many attempts. Try again in a minute.";
    }
    if (err.status === 503 && err.detail) return `${err.detail}.`;
  }
  return "Your identity could not be confirmed. Try again.";
}

export default function StepUpDialog({ pollMs = 1500 }: Props) {
  const [challenge, setChallenge] = useState<StepUpChallenge | null>(null);
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [oidc, setOIDC] = useState<OIDCState>("idle");

  const answerRef = useRef<((o: "granted" | "cancelled") => void) | null>(null);
  const popupRef = useRef<Window | null>(null);
  const returnFocusRef = useRef<HTMLElement | null>(null);
  const dialogRef = useRef<HTMLDivElement>(null);

  const finish = useCallback((outcome: "granted" | "cancelled") => {
    const popup = popupRef.current;
    popupRef.current = null;
    if (popup && !popup.closed) popup.close();
    const answer = answerRef.current;
    answerRef.current = null;
    setChallenge(null);
    setPassword("");
    setBusy(false);
    setError(null);
    setOIDC("idle");
    returnFocusRef.current?.focus();
    returnFocusRef.current = null;
    answer?.(outcome);
  }, []);

  // Become the page's step-up handler while mounted.
  useEffect(() => {
    const handler: StepUpHandler = (next) =>
      new Promise((resolve) => {
        // A previous request still waiting is answered as cancelled; in
        // practice lib/step-up.ts never asks twice at once.
        answerRef.current?.("cancelled");
        answerRef.current = resolve;
        const active = document.activeElement;
        returnFocusRef.current = active instanceof HTMLElement ? active : null;
        setChallenge(next);
      });
    const previous = setStepUpHandler(handler);
    return () => {
      setStepUpHandler(previous);
      answerRef.current?.("cancelled");
      answerRef.current = null;
    };
  }, []);

  const method = challenge?.methods.find((m) => SUPPORTED.has(m)) ?? undefined;

  // Escape cancels this dialog only, not the one underneath it.
  useEffect(() => {
    if (!challenge) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.stopPropagation();
      finish("cancelled");
    };
    globalThis.addEventListener("keydown", onKey, true);
    dialogRef.current?.querySelector<HTMLElement>("[data-autofocus]")?.focus();
    return () => globalThis.removeEventListener("keydown", onKey, true);
  }, [challenge, finish]);

  // While the popup is open, poll for the window and watch for the popup
  // closing without one.
  useEffect(() => {
    if (oidc !== "waiting") return;
    let stopped = false;
    const check = async () => {
      const popupClosed = popupRef.current?.closed ?? true;
      try {
        const status = await stepUpApi.status();
        if (stopped) return;
        if (status.data.active) {
          finish("granted");
          return;
        }
      } catch {
        // A failed poll is retried on the next tick.
      }
      if (!stopped && popupClosed) setOIDC("closed");
    };
    const timer = setInterval(check, pollMs);
    return () => {
      stopped = true;
      clearInterval(timer);
    };
  }, [oidc, pollMs, finish]);

  const submitPassword = async (e: FormEvent) => {
    e.preventDefault();
    if (!password || busy) return;
    setBusy(true);
    setError(null);
    try {
      await stepUpApi.password(password);
      finish("granted");
    } catch (err) {
      setBusy(false);
      setPassword("");
      setError(describeError(err));
    }
  };

  // Opens the popup inside the click, before any await, so the browser
  // treats it as user-initiated; it is pointed at the IdP once the server
  // has started the flow.
  const openSignIn = async () => {
    setError(null);
    const popup = globalThis.open("", POPUP_NAME, POPUP_FEATURES);
    if (!popup) {
      setOIDC("blocked");
      return;
    }
    // The IdP page must not reach back into this one.
    popup.opener = null;
    popupRef.current = popup;
    setOIDC("starting");
    try {
      const res = await stepUpApi.startOIDC();
      popup.location.href = res.data.authorizationUrl;
      setOIDC("waiting");
    } catch (err) {
      popup.close();
      popupRef.current = null;
      setOIDC("idle");
      setError(describeError(err));
    }
  };

  // The popup was blocked: confirm in this tab and come back here.
  const continueInTab = async () => {
    setError(null);
    setBusy(true);
    try {
      const here = globalThis.location.pathname + globalThis.location.search;
      const res = await stepUpApi.startOIDC(here);
      globalThis.location.assign(res.data.authorizationUrl);
    } catch (err) {
      setBusy(false);
      setError(describeError(err));
    }
  };

  if (!challenge) return null;

  const minutes = Math.round(challenge.windowSeconds / 60);

  return (
    <div className="glass-scrim fixed inset-0 z-[60] flex items-center justify-center">
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby="step-up-title"
        aria-describedby="step-up-desc"
        className="glass-elevated w-full max-w-md rounded-2xl p-6"
      >
        <h3
          id="step-up-title"
          className="text-lg font-semibold text-text-primary"
        >
          Confirm it's you
        </h3>
        <p id="step-up-desc" className="mt-2 text-sm text-text-secondary">
          This action needs a fresh confirmation of your identity. Sensitive
          actions stay unlocked for {minutes} minutes.
        </p>

        {method === "password" && (
          <form className="mt-4" onSubmit={submitPassword}>
            <label
              htmlFor="step-up-password"
              className="block text-sm text-text-secondary"
            >
              Password
            </label>
            <input
              id="step-up-password"
              data-autofocus
              type="password"
              autoComplete="current-password"
              value={password}
              disabled={busy}
              onChange={(e) => setPassword(e.currentTarget.value)}
              className="mt-1 w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
            />
            {error && (
              <p role="alert" className="mt-2 text-sm text-error">
                {error}
              </p>
            )}
            <div className="mt-6 flex justify-end gap-3">
              <button
                type="button"
                onClick={() => finish("cancelled")}
                className="rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
              >
                Cancel
              </button>
              <button
                type="submit"
                disabled={!password || busy}
                className="cursor-pointer rounded-md bg-brand px-4 py-2 text-sm font-medium hover:bg-brand/90 disabled:opacity-50"
                style={{ color: "var(--bg-base)" }}
              >
                {busy ? "Confirming..." : "Confirm"}
              </button>
            </div>
          </form>
        )}

        {method === "oidc" && (
          <div className="mt-4">
            {oidc === "waiting" || oidc === "starting" ? (
              <p className="text-sm text-text-secondary" aria-live="polite">
                Waiting for you to sign in to your identity provider in the
                window that opened…
              </p>
            ) : oidc === "closed" ? (
              <p className="text-sm text-text-secondary" aria-live="polite">
                The sign-in window was closed before your identity was
                confirmed.
              </p>
            ) : oidc === "blocked" ? (
              <p className="text-sm text-text-secondary" aria-live="polite">
                Your browser blocked the sign-in window. You can confirm in this
                tab instead; you will come back to this page afterwards, and
                anything unsaved on it will be lost.
              </p>
            ) : (
              <p className="text-sm text-text-secondary">
                Sign in to your identity provider again in a new window.
              </p>
            )}
            {error && (
              <p role="alert" className="mt-2 text-sm text-error">
                {error}
              </p>
            )}
            <div className="mt-6 flex justify-end gap-3">
              <button
                type="button"
                onClick={() => finish("cancelled")}
                className="rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
              >
                Cancel
              </button>
              {oidc === "blocked" ? (
                <button
                  type="button"
                  data-autofocus
                  disabled={busy}
                  onClick={continueInTab}
                  className="cursor-pointer rounded-md bg-brand px-4 py-2 text-sm font-medium hover:bg-brand/90 disabled:opacity-50"
                  style={{ color: "var(--bg-base)" }}
                >
                  Continue in this tab
                </button>
              ) : (
                <button
                  type="button"
                  data-autofocus
                  disabled={oidc === "starting"}
                  onClick={openSignIn}
                  className="cursor-pointer rounded-md bg-brand px-4 py-2 text-sm font-medium hover:bg-brand/90 disabled:opacity-50"
                  style={{ color: "var(--bg-base)" }}
                >
                  {oidc === "idle" ? "Sign in" : "Open sign-in again"}
                </button>
              )}
            </div>
          </div>
        )}

        {!method && (
          <>
            <p className="mt-4 text-sm text-text-secondary">
              Your account cannot confirm its identity here. Ask an
              administrator for help.
            </p>
            <div className="mt-6 flex justify-end">
              <button
                type="button"
                data-autofocus
                onClick={() => finish("cancelled")}
                className="rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
              >
                Close
              </button>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
