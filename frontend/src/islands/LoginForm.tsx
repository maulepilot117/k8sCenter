import { type FormEvent, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { ApiError, api } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import {
  abortConditional,
  conditionalAvailable,
  isPasskeyCancelled,
  passkeysSupported,
} from "@/lib/passkey.ts";
import {
  MAX_PASSWORD_LENGTH,
  MAX_USERNAME_LENGTH,
} from "@/lib/wizard-constants.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";

/** /auth/providers' metadata: whether this install offers passkeys. */
interface ProvidersMetadata {
  passkeysAvailable?: boolean;
}

/** The message for a passkey sign-in that did not complete. */
function passkeyError(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 401) {
      return "That passkey could not sign you in. Try another, or use your password.";
    }
    if (err.status === 429) return "Too many attempts. Please wait a minute.";
    return err.detail ?? "Passkey sign-in failed";
  }
  return "Passkey sign-in failed";
}

export default function LoginForm() {
  const { login, loginWithPasskey, loginWithPasskeyAutofill } = useAuth();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [passkeyLoading, setPasskeyLoading] = useState(false);
  // Passkeys are offered only when the install has them (R2) and this
  // browser can use them here (a secure context with WebAuthn). Both are
  // known only in the browser, so the first render never offers them.
  const [offerPasskeys, setOfferPasskeys] = useState(false);
  // Starts the autofill request again once something ended it (a button
  // ceremony aborts it; a picked passkey uses it up). Set while mounted on a
  // browser with passkey autofill, null otherwise.
  const restartAutofill = useRef<(() => void) | null>(null);

  useEffect(() => {
    if (!IS_BROWSER || !passkeysSupported()) return;
    let active = true;
    // Saved passkeys appear in the username field's autofill (R4).
    async function startAutofill() {
      try {
        if (await loginWithPasskeyAutofill()) globalThis.location.href = "/";
      } catch (err) {
        // A passkey picked from autofill that failed is worth a message,
        // and the other saved passkeys are offered again; anything before
        // the user picked one (the ceremony's start) leaves the password
        // form as it is.
        if (active && err instanceof ApiError && err.status === 401) {
          setError(passkeyError(err));
          void startAutofill();
        } else if (!isPasskeyCancelled(err)) {
          console.info("passkey autofill unavailable:", err);
        }
      }
    }
    (async () => {
      try {
        const res = await api<unknown>("/v1/auth/providers", { method: "GET" });
        const meta = res.metadata as ProvidersMetadata | undefined;
        if (!active || meta?.passkeysAvailable !== true) return;
        setOfferPasskeys(true);
        if (!(await conditionalAvailable()) || !active) return;
      } catch (err) {
        console.info("passkey autofill unavailable:", err);
        return;
      }
      restartAutofill.current = () => {
        if (active) void startAutofill();
      };
      await startAutofill();
    })();
    return () => {
      active = false;
      restartAutofill.current = null;
      abortConditional();
    };
  }, [loginWithPasskeyAutofill]);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!IS_BROWSER) return;

    setError("");
    setLoading(true);

    try {
      await login(username, password);
      globalThis.location.href = "/";
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.status === 401) {
          setError("Invalid username or password");
        } else if (err.status === 429) {
          setError("Too many attempts. Please wait a minute.");
        } else {
          setError(err.detail ?? "Login failed");
        }
      } else {
        setError("Unable to connect to the server");
      }
    } finally {
      setLoading(false);
    }
  }

  async function handlePasskey() {
    setError("");
    setPasskeyLoading(true);
    try {
      await loginWithPasskey();
      globalThis.location.href = "/";
    } catch (err) {
      if (!isPasskeyCancelled(err)) setError(passkeyError(err));
      // The button's ceremony aborted the autofill request; offer saved
      // passkeys in the username field again.
      restartAutofill.current?.();
    } finally {
      setPasskeyLoading(false);
    }
  }

  return (
    <form onSubmit={handleSubmit} className="space-y-5">
      {error && <Alert variant="error">{error}</Alert>}

      <Input
        label="Username"
        type="text"
        value={username}
        onChange={(e) => setUsername(e.currentTarget.value)}
        required
        autoComplete={offerPasskeys ? "username webauthn" : "username"}
        autoFocus
        maxLength={MAX_USERNAME_LENGTH}
      />

      <Input
        label="Password"
        type="password"
        value={password}
        onChange={(e) => setPassword(e.currentTarget.value)}
        required
        autoComplete="current-password"
        maxLength={MAX_PASSWORD_LENGTH}
      />

      <Button
        type="submit"
        variant="primary"
        size="lg"
        loading={loading}
        className="w-full"
      >
        Sign in
      </Button>

      {offerPasskeys && (
        <Button
          type="button"
          variant="secondary"
          size="lg"
          loading={passkeyLoading}
          className="w-full"
          onClick={handlePasskey}
        >
          Sign in with passkey
        </Button>
      )}
    </form>
  );
}
