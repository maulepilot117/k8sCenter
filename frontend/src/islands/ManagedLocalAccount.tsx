import { type FormEvent, useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { api, getAccessToken } from "@/lib/api.ts";
import { failure } from "@/lib/managed-access.ts";
import type { EnrollmentLinkIssued, LocalUser } from "@/lib/user-types.ts";
import { WIZARD_INPUT_CLASS as field } from "@/lib/wizard-constants.ts";
import { EnrollmentLink } from "@/src/components/EnrollmentLink.tsx";

type Mode = "create" | "pending";
async function accountSettings(signal: AbortSignal) {
  const { data, metadata } = await api<LocalUser[]>("/v1/users", {
    managedAccess: true,
    signal,
  });
  if (
    !metadata ||
    !("passkeysAvailable" in metadata) ||
    typeof metadata.passkeysAvailable !== "boolean"
  ) {
    throw new Error("Sign-in settings unavailable");
  }
  return {
    passkeys: metadata.passkeysAvailable,
    pending: data.filter(
      (user) => user.id && user.signInMethod === "awaiting_enrollment",
    ),
  };
}

export default function ManagedLocalAccount() {
  const [mode, setMode] = useState<Mode>();
  return mode ? (
    <AccountForm
      key={mode}
      mode={mode}
      close={() => setMode(undefined)}
      recover={() => setMode("pending")}
    />
  ) : (
    <div className="flex flex-wrap gap-2">
      <Button size="sm" variant="secondary" onClick={() => setMode("create")}>
        Create local user
      </Button>
      <Button size="sm" variant="secondary" onClick={() => setMode("pending")}>
        Pending enrollments
      </Button>
    </div>
  );
}

function AccountForm({
  mode,
  close,
  recover,
}: {
  mode: Mode;
  close: () => void;
  recover: () => void;
}) {
  const [settings, setSettings] =
    useState<Awaited<ReturnType<typeof accountSettings>>>();
  const [created, setCreated] = useState<{
    username: string;
    enrollmentLink?: EnrollmentLinkIssued;
  }>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const pending = useRef<AbortController | null>(null);
  useEffect(() => {
    const ctrl = new AbortController();
    accountSettings(ctrl.signal)
      .then((result) => {
        if (!ctrl.signal.aborted) setSettings(result);
      })
      .catch(() => {
        if (!ctrl.signal.aborted)
          setError("Could not check sign-in settings. Cancel and try again.");
      });
    return () => {
      ctrl.abort();
      pending.current?.abort();
    };
  }, []);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (pending.current || !settings || created) return;
    const fields = new FormData(event.currentTarget);
    const selected =
      mode === "pending"
        ? settings.pending.find((u) => u.id === fields.get("user"))
        : undefined;
    if (mode === "pending" && (!settings.passkeys || !selected)) return;
    const username =
      selected?.username ?? String(fields.get("username")).trim();
    const password = settings.passkeys
      ? undefined
      : String(fields.get("password"));
    if (!settings.passkeys && password !== fields.get("confirm")) {
      setError("Passwords do not match.");
      return;
    }
    const ctrl = new AbortController();
    pending.current = ctrl;
    setBusy(true);
    setError("");
    try {
      if (mode === "pending" && selected) {
        // This endpoint also supports recovery of active accounts. Recheck
        // before requesting an onboarding link from a stale directory view.
        const token = getAccessToken();
        const current = await accountSettings(ctrl.signal);
        if (
          !token ||
          token !== getAccessToken() ||
          !current.passkeys ||
          !current.pending.some(
            (u) => u.id === selected.id && u.username === selected.username,
          )
        ) {
          setError(
            "Enrollment or session changed. Reopen pending enrollments.",
          );
          return;
        }
        const { data } = await api<EnrollmentLinkIssued>(
          `/v1/users/${encodeURIComponent(selected.id)}/enrollment-link?pendingOnly=1`,
          {
            method: "POST",
            managedAccess: true,
            signal: ctrl.signal,
          },
        );
        if (!ctrl.signal.aborted)
          setCreated({ username, enrollmentLink: data });
        return;
      }
      const { data } = await api<{ enrollmentLink?: EnrollmentLinkIssued }>(
        "/v1/users",
        {
          method: "POST",
          managedAccess: true,
          signal: ctrl.signal,
          body: JSON.stringify({ username, password }),
        },
      );
      if (!ctrl.signal.aborted)
        setCreated({ username, enrollmentLink: data.enrollmentLink });
    } catch (e) {
      if (!ctrl.signal.aborted) setError(failure(e));
    } finally {
      pending.current = null;
      if (!ctrl.signal.aborted) setBusy(false);
    }
  }
  const card =
    "space-y-3 rounded-lg border border-border-subtle bg-surface p-4";
  if (created)
    return (
      <div className={card}>
        <p role="status">
          {mode === "pending" ? "Issued a new link for" : "Created"}{" "}
          {created.username}. After their first sign-in, refresh the directory
          to add them to a group or assign cluster access.
        </p>
        {created.enrollmentLink && (
          <EnrollmentLink
            link={created.enrollmentLink}
            username={created.username}
          />
        )}
        <Button onClick={close}>Done</Button>
      </div>
    );
  return (
    <form className={card} onSubmit={submit}>
      <h4 className="font-semibold">
        {mode === "create" ? "Create local user" : "Pending enrollments"}
      </h4>
      {mode === "create" && (
        <p>
          New members start without cluster access or administrator privileges.
        </p>
      )}
      {!settings ? (
        !error && <p role="status">Checking sign-in settings…</p>
      ) : mode === "pending" ? (
        !settings.passkeys ? (
          <p>Passkey enrollment is unavailable.</p>
        ) : settings.pending.length === 0 ? (
          <p>No local users are waiting for a passkey.</p>
        ) : (
          <>
            <label className="block">
              Awaiting enrollment
              <select className={field} name="user" required disabled={busy}>
                <option value="">Select a user</option>
                {settings.pending.map((u) => (
                  <option key={u.id} value={u.id}>
                    {u.username}
                  </option>
                ))}
              </select>
            </label>
            <p>
              A new link immediately replaces the previous link for this user.
            </p>
          </>
        )
      ) : (
        <fieldset disabled={busy} className="grid gap-3 md:grid-cols-3">
          <label>
            Username
            <input
              className={field}
              name="username"
              autoComplete="off"
              maxLength={253}
              pattern="[a-zA-Z0-9][a-zA-Z0-9_.@\-]*"
              required
            />
          </label>
          {settings.passkeys ? (
            <p className="md:col-span-2">
              You’ll receive a one-time link to share with the user so they can
              register a passkey.
            </p>
          ) : (
            <>
              <label>
                Password
                <input
                  className={field}
                  name="password"
                  type="password"
                  autoComplete="new-password"
                  minLength={8}
                  maxLength={128}
                  required
                />
              </label>
              <label>
                Confirm password
                <input
                  className={field}
                  name="confirm"
                  type="password"
                  autoComplete="new-password"
                  minLength={8}
                  maxLength={128}
                  required
                />
              </label>
            </>
          )}
        </fieldset>
      )}
      {error && <p role="alert">{error}</p>}
      <div className="flex gap-2">
        <Button
          type="submit"
          disabled={
            !settings ||
            (mode === "pending" &&
              (!settings.passkeys || !settings.pending.length))
          }
          loading={busy}
        >
          {mode === "create" ? "Create account" : "Issue new link"}
        </Button>
        {mode === "create" && settings?.passkeys && error && (
          <Button variant="secondary" disabled={busy} onClick={recover}>
            Check pending enrollments
          </Button>
        )}
        <Button variant="secondary" disabled={busy} onClick={close}>
          Cancel
        </Button>
      </div>
    </form>
  );
}
