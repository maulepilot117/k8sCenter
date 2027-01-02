import { useCallback, useEffect, useRef, useState } from "react";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { usePasskeysAvailable } from "@/lib/hooks/use-passkeys-available.ts";
import type { EnrollmentLinkIssued } from "@/lib/user-types.ts";
import { EnrollmentLink } from "@/src/components/EnrollmentLink.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import { useLatest } from "@/src/lib/use-latest.ts";

interface UserFormState {
  username: string;
  password: string;
  confirmPassword: string;
  k8sUsername: string;
  k8sGroups: string;
  roles: string[];
  showAdvanced: boolean;
}

const PASSWORD_STEPS: WizardStep[] = [
  { label: "Account", sub: "Username and password" },
  { label: "Review", sub: "Confirm and create" },
];

// While passkeys are available a new account has no password: its owner
// registers a passkey through the enrollment link (passkey plan R10).
const PASSKEY_STEPS: WizardStep[] = [
  { label: "Account", sub: "Username and role" },
  { label: "Review", sub: "Confirm and create" },
];

function initialState(): UserFormState {
  return {
    username: "",
    password: "",
    confirmPassword: "",
    k8sUsername: "",
    k8sGroups: "",
    roles: [],
    showAdvanced: false,
  };
}

export default function UserWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<UserFormState>(initialState);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [created, setCreated] = useState(false);
  const [createdGroups, setCreatedGroups] = useState<string[]>([]);
  const [link, setLink] = useState<EnrollmentLinkIssued | null>(null);
  // Password sign-in until /auth/providers says passkeys are available; a
  // failed check keeps asking for a password, as before passkeys (AE4).
  const passkeys = usePasskeysAvailable().available === true;
  const [dirty, setDirty] = useState(false);
  const usernameRef = useRef<HTMLInputElement>(null);
  const formRef = useLatest(form);
  // A second click must be refused before the next render shows "submitting".
  const submittingRef = useRef(false);

  useEffect(() => {
    usernameRef.current?.focus();
  }, []);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const validateStep = (step: number): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (step === 0) {
      if (!f.username || !/^[a-zA-Z0-9][a-zA-Z0-9_.@-]*$/.test(f.username)) {
        errs.username =
          "Must start with alphanumeric, can contain letters, numbers, _, ., @, -";
      }
      if (f.username.length > 253) {
        errs.username = "Must be 253 characters or less";
      }
      if (!passkeys && (f.password.length < 8 || f.password.length > 128)) {
        errs.password = "Must be 8-128 characters";
      }
      if (!passkeys && f.password !== f.confirmPassword) {
        errs.confirmPassword = "Passwords do not match";
      }
      // Validate k8s identity (always, not just when advanced is open)
      const k8sUser = f.k8sUsername || f.username;
      if (k8sUser.startsWith("system:")) {
        errs.k8sUsername =
          "Cannot start with 'system:' (reserved by Kubernetes)";
      }
      if (f.k8sGroups) {
        const groups = f.k8sGroups
          .split(",")
          .map((g) => g.trim())
          .filter(Boolean);
        if (groups.includes("system:masters")) {
          errs.k8sGroups =
            "Cannot include 'system:masters' (bypasses all RBAC)";
        }
      }
    }

    setErrors(errs);
    // An error inside the closed section would otherwise block unseen.
    if (errs.k8sUsername || errs.k8sGroups) {
      setForm((prev) => ({ ...prev, showAdvanced: true }));
    }
    return Object.keys(errs).length === 0;
  };

  const goNext = () => {
    if (!validateStep(currentStep)) return;
    setCurrentStep(currentStep + 1);
  };

  const goBack = () => {
    if (currentStep > 0) {
      setCurrentStep(currentStep - 1);
    }
  };

  const handleSubmit = async () => {
    if (submittingRef.current) return;
    submittingRef.current = true;
    setSubmitError(null);

    const f = formRef.current;
    const k8sGroups =
      f.showAdvanced && f.k8sGroups
        ? f.k8sGroups
            .split(",")
            .map((g) => g.trim())
            .filter(Boolean)
        : undefined;

    const payload: Record<string, unknown> = {
      username: f.username,
      roles: f.roles,
    };
    if (!passkeys) {
      payload.password = f.password;
    }
    if (f.showAdvanced && f.k8sUsername) {
      payload.k8sUsername = f.k8sUsername;
    }
    if (k8sGroups && k8sGroups.length > 0) {
      payload.k8sGroups = k8sGroups;
    }

    try {
      const res = await apiPost<{
        enrollmentLink?: EnrollmentLinkIssued;
        k8sGroups?: string[];
      }>("/v1/users", payload);
      setCreatedGroups(res.data?.k8sGroups ?? []);
      setLink(res.data?.enrollmentLink ?? null);
      setDirty(false);
      setCreated(true);
    } catch (err) {
      if (err instanceof Error) {
        setSubmitError(err.message);
      } else {
        setSubmitError("Failed to create user");
      }
    } finally {
      submittingRef.current = false;
    }
  };

  const f = form;
  // Mirrors the payload: a closed Advanced section sends neither field.
  const effectiveK8sUser = (f.showAdvanced && f.k8sUsername) || f.username;
  const effectiveK8sGroups =
    (f.showAdvanced &&
      f.k8sGroups
        .split(",")
        .map((g) => g.trim())
        .filter(Boolean)
        .join(", ")) ||
    "Server default (system:authenticated until the operator approves k8scenter:users)";

  return (
    <WizardShell
      title="Create user"
      subtitle="Local account"
      steps={passkeys ? PASSKEY_STEPS : PASSWORD_STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={created ? close : currentStep === 0 ? goNext : handleSubmit}
      nextLabel={
        created ? "Done" : currentStep === 0 ? "Continue" : "Create user"
      }
    >
      {created ? (
        <div className="max-w-2xl">
          <div className="rounded-lg border border-border-primary bg-surface p-6">
            <h2 className="text-lg font-medium text-text-primary">
              User created
            </h2>
            <p className="mt-2 text-sm text-text-secondary">
              User "{f.username}" was created.
              {link
                ? ` They sign in with a passkey: send them this link to register one.`
                : ""}
            </p>
            <p className="mt-2 break-words text-sm text-text-secondary">
              For legacy cluster access, the operator must allow impersonation
              of <code>{effectiveK8sUser}</code> and every mapped group
              {createdGroups.length > 0 && (
                <>
                  {" "}
                  (<code>{createdGroups.join(", ")}</code>)
                </>
              )}
              . Review existing grants before adding a RoleBinding for the user
              in a namespace.
            </p>
            {createdGroups.includes("system:authenticated") && (
              <p className="mt-2 text-sm text-text-secondary">
                The Helm chart blocks impersonation of system:authenticated. Ask
                the operator to review this legacy mapping before using the
                cluster.
              </p>
            )}
            {link && (
              <div className="mt-4">
                <EnrollmentLink link={link} username={f.username} />
              </div>
            )}
            <div className="mt-4 flex gap-3">
              <a
                href="/rbac/rolebindings/new"
                className="inline-flex items-center rounded-md bg-brand px-4 py-2 text-sm font-medium hover:bg-brand/90"
                style={{ color: "var(--bg-base)" }}
              >
                Create namespace RoleBinding
              </a>
              <button
                type="button"
                onClick={close}
                className="inline-flex items-center rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
              >
                Close
              </button>
            </div>
          </div>
        </div>
      ) : (
        <div className="max-w-2xl">
          {/* Step 1: Account */}
          {currentStep === 0 && (
            <div className="space-y-4">
              <Input
                ref={usernameRef}
                id="new-user-username"
                label="Username"
                required
                type="text"
                value={f.username}
                onChange={(e) => updateField("username", e.currentTarget.value)}
                placeholder="e.g. john.doe"
                error={errors.username}
              />

              {passkeys ? (
                <p className="text-sm text-text-muted">
                  This user will sign in with a passkey. Once the account is
                  created you get a one-time link to send them, which they open
                  to register their passkey.
                </p>
              ) : (
                <>
                  <Input
                    id="new-user-password"
                    label="Password"
                    required
                    type="password"
                    value={f.password}
                    onChange={(e) =>
                      updateField("password", e.currentTarget.value)
                    }
                    placeholder="Minimum 8 characters"
                    error={errors.password}
                  />
                  <Input
                    id="new-user-confirm-password"
                    label="Confirm password"
                    required
                    type="password"
                    value={f.confirmPassword}
                    onChange={(e) =>
                      updateField("confirmPassword", e.currentTarget.value)
                    }
                    placeholder="Re-enter password"
                    error={errors.confirmPassword}
                  />
                </>
              )}

              {/* Admin role toggle */}
              <div className="flex items-center gap-3">
                <input
                  type="checkbox"
                  id="admin-role"
                  checked={f.roles.includes("admin")}
                  onChange={(e) => {
                    const checked = e.currentTarget.checked;
                    updateField("roles", checked ? ["admin"] : []);
                  }}
                  className="h-4 w-4 rounded border-border-primary text-brand focus:ring-brand"
                />
                <label
                  htmlFor="admin-role"
                  className="text-sm font-medium text-text-secondary"
                >
                  Admin role
                </label>
                <span className="text-xs text-text-muted">
                  Grants access to user management, settings, and audit logs
                </span>
              </div>

              {/* Collapsible Advanced section */}
              <div className="rounded-md border border-border-primary">
                <button
                  type="button"
                  onClick={() => updateField("showAdvanced", !f.showAdvanced)}
                  className="flex w-full items-center justify-between px-4 py-3 text-sm font-medium text-text-secondary hover:bg-hover"
                >
                  <span>Advanced: Kubernetes identity</span>
                  <svg
                    className={`h-4 w-4 transition-transform ${
                      f.showAdvanced ? "rotate-180" : ""
                    }`}
                    fill="none"
                    viewBox="0 0 24 24"
                    stroke="currentColor"
                    strokeWidth="2"
                  >
                    <path
                      strokeLinecap="round"
                      strokeLinejoin="round"
                      d="M19 9l-7 7-7-7"
                    />
                  </svg>
                </button>

                {f.showAdvanced && (
                  <div className="space-y-4 border-t border-border-primary px-4 py-4">
                    <Input
                      id="new-user-k8s-username"
                      label="Kubernetes username"
                      type="text"
                      value={f.k8sUsername}
                      onChange={(e) =>
                        updateField("k8sUsername", e.currentTarget.value)
                      }
                      placeholder={f.username || "Defaults to local username"}
                      description="The username used for Kubernetes RBAC impersonation. Defaults to the local username."
                      error={errors.k8sUsername}
                    />
                    <Input
                      id="new-user-k8s-groups"
                      label="Kubernetes groups"
                      type="text"
                      value={f.k8sGroups}
                      onChange={(e) =>
                        updateField("k8sGroups", e.currentTarget.value)
                      }
                      placeholder="e.g. team-a, operators"
                      description="Separate groups with commas. Leave blank for the server default. Check existing grants before assigning a group."
                      error={errors.k8sGroups}
                    />
                  </div>
                )}
              </div>
            </div>
          )}

          {/* Step 2: Review */}
          {currentStep === 1 && (
            <div className="space-y-4">
              <div className="rounded-lg border border-border-primary bg-surface p-4">
                <h3 className="text-sm font-medium text-text-primary">
                  Summary
                </h3>
                <dl className="mt-3 space-y-2 text-sm">
                  <div className="flex justify-between gap-4">
                    <dt className="text-text-muted">Username</dt>
                    <dd className="break-all text-right font-medium text-text-primary">
                      {f.username}
                    </dd>
                  </div>
                  <div className="flex justify-between gap-4">
                    <dt className="text-text-muted">Kubernetes username</dt>
                    <dd className="break-all text-right font-medium text-text-primary">
                      {effectiveK8sUser}
                    </dd>
                  </div>
                  <div className="flex justify-between gap-4">
                    <dt className="text-text-muted">Kubernetes groups</dt>
                    <dd className="break-all text-right font-medium text-text-primary">
                      {effectiveK8sGroups}
                    </dd>
                  </div>
                  <div className="flex justify-between gap-4">
                    <dt className="text-text-muted">Roles</dt>
                    <dd className="break-all text-right font-medium text-text-primary">
                      {f.roles.length > 0 ? f.roles.join(", ") : "none"}
                    </dd>
                  </div>
                </dl>
              </div>

              {submitError && <ErrorBanner message={submitError} />}
            </div>
          )}
        </div>
      )}
    </WizardShell>
  );
}
