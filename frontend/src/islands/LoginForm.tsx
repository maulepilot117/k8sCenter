import { type FormEvent, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { ApiError, PASSKEY_REQUIRED_PATH } from "@/lib/api.ts";
import { sessionIsEnrollOnly, useAuth } from "@/lib/auth.ts";
import { usePasskeysAvailable } from "@/lib/hooks/use-passkeys-available.ts";
import type { ProviderInfo } from "@/lib/k8s-types.ts";
import {
  abortConditional,
  conditionalAvailable,
  isPasskeyCancelled,
} from "@/lib/passkey.ts";
import {
  MAX_PASSWORD_LENGTH,
  MAX_USERNAME_LENGTH,
  WIZARD_INPUT_CLASS,
} from "@/lib/wizard-constants.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";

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

export default function LoginForm({
  providers = [],
}: {
  providers?: ProviderInfo[];
}) {
  const directories = providers.filter(
    (p) => p.type === "ldap" && p.id && p.id !== "local",
  );
  const [provider, setProvider] = useState("local");
  const { login, loginWithPasskey, loginWithPasskeyAutofill } = useAuth();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [passkeyLoading, setPasskeyLoading] = useState(false);
  // Passkeys are offered only when the install has them (R2) and this
  // browser can use them here (a secure context with WebAuthn). Both are
  // known only in the browser, so the first render never offers them.
  const offerPasskeys =
    usePasskeysAvailable({ inThisBrowser: true }).available === true &&
    provider === "local";
  // Starts the autofill request again once something ended it (a button
  // ceremony aborts it; a picked passkey uses it up). Set while mounted on a
  // browser with passkey autofill, null otherwise.
  const restartAutofill = useRef<(() => void) | null>(null);

  useEffect(() => {
    if (!offerPasskeys) return;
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
  }, [offerPasskeys, loginWithPasskeyAutofill]);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!IS_BROWSER) return;

    setError("");
    setLoading(true);

    try {
      await login(username, password, provider);
      // Under the require-passkeys policy a password sign-in may only
      // register a passkey (KTD14).
      globalThis.location.href = sessionIsEnrollOnly()
        ? PASSKEY_REQUIRED_PATH
        : "/";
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

      {directories.length > 0 && (
        <label className="block text-sm text-text-secondary">
          Sign-in provider
          <select
            className={WIZARD_INPUT_CLASS}
            value={provider}
            disabled={loading || passkeyLoading}
            onChange={(e) => {
              setProvider(e.target.value);
              setPassword("");
              setError("");
            }}
          >
            <option value="local">
              {providers.find((p) => p.type === "local")?.displayName ||
                "Local accounts"}
            </option>
            {directories.map((p) => (
              <option key={p.id} value={p.id}>
                {p.displayName || p.id}
              </option>
            ))}
          </select>
        </label>
      )}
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
