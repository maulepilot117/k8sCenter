import {
  type FormEvent,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ApiError, apiPost, stepUpApi } from "@/lib/api.ts";
import {
  getPasskey,
  isPasskeyCancelled,
  type PasskeyCeremony,
  passkeysSupported,
} from "@/lib/passkey.ts";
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
 * A user with passkeys confirms with one (U13); a browser that cannot use
 * passkeys here is told so rather than offered a method that would fail.
 *
 * OIDC users confirm in a popup. The popup's window handle is kept only to
 * notice that it was blocked or closed: success is learned solely by polling
 * GET /auth/stepup, never from a message another window sends.
 */

/** Methods this build can confirm with, in the server's order. */
const SUPPORTED: ReadonlySet<StepUpMethod> = new Set([
  "passkey",
  "password",
  "oidc",
]);

const POPUP_NAME = "k8scenter-step-up";
const POPUP_FEATURES = "popup,width=520,height=680";

type OIDCState = "idle" | "starting" | "waiting" | "closed" | "blocked";

const WAITING_TEXT =
  "Waiting for you to sign in to your identity provider in the window that opened…";

/** What the OIDC method says in each state of the popup flow. */
const OIDC_STATUS_TEXT: Record<OIDCState, string> = {
  idle: "Sign in to your identity provider again in a new window.",
  starting: WAITING_TEXT,
  waiting: WAITING_TEXT,
  closed: "The sign-in window was closed before your identity was confirmed.",
  blocked:
    "Your browser blocked the sign-in window. You can confirm in this tab instead; you will come back to this page afterwards, and anything unsaved on it will be lost.",
};

interface Props {
  /** How often the OIDC wait polls the window's status, in ms. */
  pollMs?: number;
}

function describeError(err: unknown, method?: StepUpMethod): string {
  if (err instanceof ApiError) {
    if (err.status === 403) {
      return method === "passkey"
        ? "That passkey could not confirm your identity. Try again."
        : "Incorrect password.";
    }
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
  // Whether this browser can use passkeys here; known only after mount.
  const [passkeyReady, setPasskeyReady] = useState(false);

  const answerRef = useRef<((o: "granted" | "cancelled") => void) | null>(null);
  const popupRef = useRef<Window | null>(null);
  const returnFocusRef = useRef<HTMLElement | null>(null);
  const dialogRef = useRef<HTMLDivElement>(null);
  // Numbers each challenge. finish() and a new challenge bump it, so an
  // answer still in flight from a cancelled challenge (a password check, an
  // OIDC start) is dropped instead of resolving or dirtying the next one.
  const attemptRef = useRef(0);

  const finish = useCallback((outcome: "granted" | "cancelled") => {
    attemptRef.current++;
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

  useEffect(() => {
    const handler: StepUpHandler = (next) =>
      new Promise((resolve) => {
        // A previous request still waiting is answered as cancelled; in
        // practice lib/step-up.ts never asks twice at once.
        answerRef.current?.("cancelled");
        answerRef.current = resolve;
        attemptRef.current++;
        const active = document.activeElement;
        returnFocusRef.current = active instanceof HTMLElement ? active : null;
        setPassword("");
        setBusy(false);
        setError(null);
        setOIDC("idle");
        setChallenge(next);
      });
    const previous = setStepUpHandler(handler);
    return () => {
      setStepUpHandler(previous);
      answerRef.current?.("cancelled");
      answerRef.current = null;
    };
  }, []);

  useEffect(() => {
    setPasskeyReady(passkeysSupported());
  }, []);

  const method =
    challenge?.methods.find(
      (m) => SUPPORTED.has(m) && (m !== "passkey" || passkeyReady),
    ) ?? undefined;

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
  // closing without one. Polling goes on after the popup reads as closed:
  // an IdP that sets Cross-Origin-Opener-Policy cuts the handle while the
  // user is still signing in, and the grant can still arrive. A tick is
  // skipped while the previous read is still outstanding, so a slow server
  // never has reads piling up.
  useEffect(() => {
    if (oidc !== "waiting" && oidc !== "closed") return;
    let stopped = false;
    let reading = false;
    const check = async () => {
      if (reading) return;
      reading = true;
      try {
        const popupClosed = popupRef.current?.closed ?? true;
        let active = false;
        try {
          active = (await stepUpApi.status()).data.active;
        } catch {
          // A failed read is retried on the next tick.
        }
        if (stopped) return;
        if (active) {
          finish("granted");
          return;
        }
        if (popupClosed) setOIDC("closed");
      } finally {
        reading = false;
      }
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
    const attempt = attemptRef.current;
    setBusy(true);
    setError(null);
    try {
      await stepUpApi.password(password);
      if (attempt !== attemptRef.current) return;
      finish("granted");
    } catch (err) {
      if (attempt !== attemptRef.current) return;
      setBusy(false);
      setPassword("");
      setError(describeError(err));
    }
  };

  const confirmWithPasskey = async () => {
    if (busy) return;
    const attempt = attemptRef.current;
    setBusy(true);
    setError(null);
    try {
      const begun = await apiPost<PasskeyCeremony>(
        "/v1/auth/stepup/passkey/begin",
      );
      if (attempt !== attemptRef.current) return;
      const credential = await getPasskey(begun.data.options);
      if (attempt !== attemptRef.current) return;
      await apiPost("/v1/auth/stepup/passkey/finish", {
        ceremonyId: begun.data.ceremonyId,
        credential,
      });
      if (attempt !== attemptRef.current) return;
      finish("granted");
    } catch (err) {
      if (attempt !== attemptRef.current) return;
      setBusy(false);
      if (!isPasskeyCancelled(err)) setError(describeError(err, "passkey"));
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
    const attempt = attemptRef.current;
    setOIDC("starting");
    try {
      const res = await stepUpApi.startOIDC();
      if (attempt !== attemptRef.current) {
        popup.close();
        return;
      }
      popup.location.href = res.data.authorizationUrl;
      setOIDC("waiting");
    } catch (err) {
      popup.close();
      if (attempt !== attemptRef.current) return;
      popupRef.current = null;
      setOIDC("idle");
      setError(describeError(err));
    }
  };

  // The popup was blocked: confirm in this tab and come back here.
  const continueInTab = async () => {
    const attempt = attemptRef.current;
    setError(null);
    setBusy(true);
    try {
      const here = globalThis.location.pathname + globalThis.location.search;
      const res = await stepUpApi.startOIDC(here);
      if (attempt !== attemptRef.current) return;
      globalThis.location.assign(res.data.authorizationUrl);
    } catch (err) {
      if (attempt !== attemptRef.current) return;
      setBusy(false);
      setError(describeError(err));
    }
  };

  if (!challenge) return null;

  const minutes = Math.round(challenge.windowSeconds / 60);
  const cancel = () => finish("cancelled");
  const errorText = error && (
    <p role="alert" className="mt-2 text-sm text-error">
      {error}
    </p>
  );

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

        {method === "passkey" && (
          <div className="mt-4">
            <p className="text-sm text-text-secondary">
              Confirm with your passkey.
            </p>
            {errorText}
            <div className="mt-6 flex justify-end gap-3">
              <Button
                variant="secondary"
                className="hover:bg-hover"
                onClick={cancel}
              >
                Cancel
              </Button>
              <Button
                data-autofocus
                disabled={busy}
                onClick={confirmWithPasskey}
              >
                {busy ? "Confirming..." : "Use passkey"}
              </Button>
            </div>
          </div>
        )}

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
            {errorText}
            <div className="mt-6 flex justify-end gap-3">
              <Button
                variant="secondary"
                className="hover:bg-hover"
                onClick={cancel}
              >
                Cancel
              </Button>
              <Button type="submit" disabled={!password || busy}>
                {busy ? "Confirming..." : "Confirm"}
              </Button>
            </div>
          </form>
        )}

        {method === "oidc" && (
          <div className="mt-4">
            <p
              className="text-sm text-text-secondary"
              aria-live={oidc === "idle" ? undefined : "polite"}
            >
              {OIDC_STATUS_TEXT[oidc]}
            </p>
            {errorText}
            <div className="mt-6 flex justify-end gap-3">
              <Button
                variant="secondary"
                className="hover:bg-hover"
                onClick={cancel}
              >
                Cancel
              </Button>
              {oidc === "blocked" ? (
                <Button data-autofocus disabled={busy} onClick={continueInTab}>
                  Continue in this tab
                </Button>
              ) : (
                <Button
                  data-autofocus
                  disabled={oidc === "starting"}
                  onClick={openSignIn}
                >
                  {oidc === "idle" ? "Sign in" : "Open sign-in again"}
                </Button>
              )}
            </div>
          </div>
        )}

        {!method && (
          <>
            <p className="mt-4 text-sm text-text-secondary">
              {challenge.methods.includes("passkey")
                ? "Your account confirms with a passkey, and this browser cannot use one here. Use an up-to-date browser on the address your administrator configured."
                : "Your account cannot confirm its identity here. Ask an administrator for help."}
            </p>
            <div className="mt-6 flex justify-end">
              <Button
                variant="secondary"
                className="hover:bg-hover"
                data-autofocus
                onClick={cancel}
              >
                Close
              </Button>
            </div>
          </>
        )}
      </div>
    </div>
  );
}
