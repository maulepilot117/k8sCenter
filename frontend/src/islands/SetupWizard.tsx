import { useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import StepRail from "@/components/wizard/StepRail.tsx";
import { ApiError, setAccessToken } from "@/lib/api.ts";
import { signInDestination } from "@/lib/auth.ts";
import { usePasskeysAvailable } from "@/lib/hooks/use-passkeys-available.ts";
import {
  createPasskey,
  isPasskeyCancelled,
  type PasskeyCeremony,
  postPublic,
  type SessionTokens,
  syncAcceptedPasskeys,
} from "@/lib/passkey.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { Logo } from "@/src/components/ui/Logo.tsx";
import { useIsClient } from "@/src/lib/use-is-client.ts";

const STEPS = [
  { label: "Welcome" },
  { label: "Admin account" },
  { label: "Review" },
];

export default function SetupWizard() {
  const isClient = useIsClient();
  const [step, setStep] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  // Set synchronously so a second click before the next render is ignored.
  const submitting = useRef(false);

  // Form state
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [setupToken, setSetupToken] = useState("");
  // The first admin registers a passkey instead of a password when the
  // install offers passkeys and this browser can use them (R13, KTD19).
  const passkeyPath =
    usePasskeysAvailable({ inThisBrowser: true }).available === true;
  const [passkeyName, setPasskeyName] = useState("My passkey");

  const [adminCreated, setAdminCreated] = useState(false);

  const createAdminWithPasskey = async () => {
    if (submitting.current) return; // guard against double-click
    submitting.current = true;
    setLoading(true);
    setError("");
    try {
      const begun = await postPublic<PasskeyCeremony>(
        "/v1/auth/passkey/setup/begin",
        { username, setupToken },
      );
      const credential = await createPasskey(begun.options);
      const tokens = await postPublic<SessionTokens>(
        "/v1/auth/passkey/setup/finish",
        {
          username,
          setupToken,
          ceremonyId: begun.ceremonyId,
          credential,
          name: passkeyName,
        },
      );
      setAccessToken(tokens.accessToken);
      await syncAcceptedPasskeys();
      setAdminCreated(true);
      setStep(2);
    } catch (err) {
      if (!isPasskeyCancelled(err)) {
        setError(
          err instanceof ApiError
            ? (err.detail ?? "Setup failed")
            : "Could not create a passkey on this device",
        );
      }
    } finally {
      submitting.current = false;
      setLoading(false);
    }
  };

  const createAdmin = async () => {
    if (submitting.current) return; // guard against double-click
    if (password !== confirmPassword) {
      setError("Passwords do not match");
      return;
    }
    if (password.length < 8) {
      setError("Password must be at least 8 characters");
      return;
    }

    submitting.current = true;
    setLoading(true);
    setError("");

    try {
      // Create admin
      const createRes = await fetch("/api/v1/setup/init", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-Requested-With": "XMLHttpRequest",
        },
        body: JSON.stringify({
          username,
          password,
          setupToken,
        }),
      });

      if (!createRes.ok) {
        const body = await createRes.json();
        throw new Error(body.error?.message ?? "Failed to create admin");
      }

      // Auto-login with the just-created credentials
      const loginRes = await fetch("/api/v1/auth/login", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-Requested-With": "XMLHttpRequest",
        },
        credentials: "include",
        body: JSON.stringify({
          username,
          password,
        }),
      });

      if (!loginRes.ok) {
        throw new Error(
          "Admin created but auto-login failed. Please login manually.",
        );
      }

      const loginBody = await loginRes.json();
      if (loginBody.data?.accessToken) {
        setAccessToken(loginBody.data.accessToken);
      }

      setAdminCreated(true);
      setStep(2);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Setup failed");
    } finally {
      submitting.current = false;
      setLoading(false);
    }
  };

  if (!isClient) return null;

  return (
    <div className="mx-auto flex min-h-screen w-full max-w-2xl flex-col justify-center px-4 py-12">
      <StepRail
        steps={STEPS}
        current={step}
        onStep={(s) => {
          if (s < step) setStep(s);
        }}
        orientation="horizontal"
      />

      {error && (
        <div className="mb-4">
          <ErrorBanner message={error} />
        </div>
      )}

      {/* Step 0: Welcome */}
      {step === 0 && (
        <div className="text-center">
          <Logo size={48} className="mx-auto mb-4 text-brand" />
          <h1 className="text-2xl font-medium text-text-primary">
            Welcome to k8sCenter
          </h1>
          <p className="mt-3 text-text-secondary">
            Create the first administrator account for this install. Signing in
            lets you manage k8sCenter. Kubernetes checks workload access
            separately.
          </p>
          <div className="mt-8">
            <Button variant="primary" onClick={() => setStep(1)}>
              Get started
            </Button>
          </div>
        </div>
      )}

      {/* Step 1: Admin Account */}
      {step === 1 && (
        <div className="mx-auto w-full max-w-md space-y-4">
          <h2 className="text-lg font-medium text-text-primary">
            Create admin account
          </h2>
          <div>
            <label
              htmlFor="setup-username"
              className="mb-1 block text-sm font-medium text-text-secondary"
            >
              Username
            </label>
            <input
              type="text"
              id="setup-username"
              value={username}
              onChange={(e) => setUsername(e.currentTarget.value)}
              className={FORM_CONTROL_CLASS}
            />
          </div>
          {passkeyPath ? (
            <div>
              <label
                htmlFor="setup-passkey-name"
                className="mb-1 block text-sm font-medium text-text-secondary"
              >
                Passkey name
              </label>
              <input
                type="text"
                id="setup-passkey-name"
                value={passkeyName}
                maxLength={64}
                onChange={(e) => setPasskeyName(e.currentTarget.value)}
                className={FORM_CONTROL_CLASS}
              />
              <p className="mt-1 text-xs text-text-muted">
                You will sign in with this passkey instead of a password. The
                k8sCenter mobile app cannot sign in with a passkey yet.
              </p>
            </div>
          ) : (
            <>
              <div>
                <label
                  htmlFor="setup-password"
                  className="mb-1 block text-sm font-medium text-text-secondary"
                >
                  Password
                </label>
                <input
                  type="password"
                  id="setup-password"
                  value={password}
                  onChange={(e) => setPassword(e.currentTarget.value)}
                  className={FORM_CONTROL_CLASS}
                />
              </div>
              <div>
                <label
                  htmlFor="setup-confirm-password"
                  className="mb-1 block text-sm font-medium text-text-secondary"
                >
                  Confirm password
                </label>
                <input
                  type="password"
                  id="setup-confirm-password"
                  value={confirmPassword}
                  onChange={(e) => setConfirmPassword(e.currentTarget.value)}
                  className={FORM_CONTROL_CLASS}
                />
              </div>
            </>
          )}
          <div>
            <label
              htmlFor="setup-token"
              className="mb-1 block text-sm font-medium text-text-secondary"
            >
              Setup token
              <span className="ml-1 text-xs text-text-muted">
                (if configured)
              </span>
            </label>
            <input
              type="password"
              id="setup-token"
              value={setupToken}
              onChange={(e) => setSetupToken(e.currentTarget.value)}
              placeholder="Leave empty if not required"
              className={FORM_CONTROL_CLASS}
            />
          </div>
          <div className="flex justify-end pt-2">
            {passkeyPath ? (
              <Button
                variant="primary"
                onClick={createAdminWithPasskey}
                loading={loading}
                disabled={!username || !passkeyName.trim()}
              >
                Create account with passkey
              </Button>
            ) : (
              <Button
                variant="primary"
                onClick={createAdmin}
                loading={loading}
                disabled={!username || !password}
              >
                Create account
              </Button>
            )}
          </div>
        </div>
      )}

      {/* Step 2: Review */}
      {step === 2 && (
        <div className="mx-auto w-full max-w-md space-y-4">
          <h2 className="text-lg font-medium text-text-primary">
            Setup complete
          </h2>
          <div className="rounded-lg border border-border-primary bg-surface p-4">
            <dl className="space-y-3 text-sm">
              <div className="flex justify-between">
                <dt className="text-text-muted">Admin account</dt>
                <dd className="break-all font-medium text-text-primary">
                  {adminCreated ? `Created (${username})` : "—"}
                </dd>
              </div>
            </dl>
          </div>
          <div className="space-y-2 text-sm text-text-secondary">
            <h3 className="font-medium text-text-primary">Kubernetes access</h3>
            <p>
              For legacy cluster access, ask the operator to allow impersonation
              of <code className="break-all">{username}</code> and the group{" "}
              <code>k8scenter:users</code>. Kubernetes checks both before
              authorizing a workload request.
            </p>
            <p>
              Review existing grants first. If this account needs workload
              access, start with a RoleBinding for the user in one namespace.
            </p>
          </div>
          <p className="text-sm text-text-muted">
            Prometheus and Grafana are found automatically when they run in the
            cluster. Email alerts are set up under{" "}
            <a
              href="/alerting/settings"
              className="text-accent hover:underline"
            >
              Alerting settings
            </a>
            .
          </p>
          <div className="flex justify-end pt-2">
            <Button
              variant="primary"
              onClick={async () => {
                globalThis.location.href = await signInDestination();
              }}
            >
              Go to dashboard
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
