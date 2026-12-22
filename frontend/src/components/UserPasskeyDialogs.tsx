import { useCallback, useEffect, useId, useRef, useState } from "react";
import ModalDialogShell from "@/components/dashboard/ModalDialogShell.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { ApiError, api } from "@/lib/api.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";
import type { EnrollmentLinkIssued, LocalUser } from "@/lib/user-types.ts";
import { EnrollmentLink } from "@/src/components/EnrollmentLink.tsx";
import type { PasskeySummary } from "@/src/islands/AccountPasskeys.tsx";
import { showToast } from "@/src/lib/toast-store.ts";

/** The server's reason when revoking would leave no admin able to sign in
 * (passkey plan KTD17). */
const LAST_ADMIN = "last_admin_passkeys";

/** What a revocation returns: how many passkeys went, and the new link when
 * one was asked for. */
interface Revocation {
  revoked: number;
  enrollmentLink?: EnrollmentLinkIssued;
}

type Confirm =
  | { kind: "none" }
  | { kind: "one"; passkey: PasskeySummary }
  | { kind: "all" };

function errorText(err: unknown, fallback: string): string {
  return err instanceof ApiError ? (err.detail ?? fallback) : fallback;
}

function formatDate(iso: string): string {
  return new Date(iso).toLocaleDateString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
  });
}

/** Shows a freshly issued enrollment link (passkey plan F2). */
export function EnrollmentLinkDialog({
  user,
  link,
  onClose,
}: {
  user: LocalUser;
  link: EnrollmentLinkIssued;
  onClose: () => void;
}) {
  const titleId = useId();
  return (
    <ModalDialogShell
      titleId={titleId}
      title={`New enrollment link for ${user.username}`}
      testId="enrollment-link-dialog"
      closeTestId="enrollment-link-dialog-close"
      onClose={onClose}
    >
      <div className="space-y-3 overflow-y-auto px-4 py-4">
        <p className="text-sm text-text-secondary">
          Send this link to {user.username}. Opening it lets them register a
          passkey; any earlier link for this account no longer works.
        </p>
        <EnrollmentLink link={link} username={user.username} />
      </div>
    </ModalDialogShell>
  );
}

/**
 * An admin's view of one user's passkeys, to revoke one or all of them
 * (passkey plan R19, F5). Revoking ends the user's other sessions and alerts
 * them; revoking all can issue a new enrollment link in the same step, which
 * is the only way to revoke the last sign-in of the last admin (KTD17). The
 * server asks for step-up first; api.ts handles that.
 */
export function UserPasskeysDialog({
  user,
  onClose,
  onChanged,
}: {
  user: LocalUser;
  onClose: () => void;
  /** Called after any revocation, so the user list can refresh. */
  onChanged: () => void;
}) {
  const titleId = useId();
  const linkCheckboxId = useId();
  const [passkeys, setPasskeys] = useState<PasskeySummary[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [error, setError] = useState("");
  const [confirm, setConfirm] = useState<Confirm>({ kind: "none" });
  const [issueLink, setIssueLink] = useState(true);
  const [link, setLink] = useState<EnrollmentLinkIssued | null>(null);
  const [busy, setBusy] = useState(false);
  // A second confirm must be refused before the next render shows "busy".
  const busyRef = useRef(false);
  const base = `/v1/users/${encodeURIComponent(user.id)}/passkeys`;

  const load = useCallback(async () => {
    try {
      const res = await api<PasskeySummary[]>(base);
      setPasskeys(Array.isArray(res.data) ? res.data : []);
      setLoadError("");
    } catch (err) {
      setLoadError(errorText(err, "Could not load the user's passkeys"));
    }
  }, [base]);

  useEffect(() => {
    void load();
  }, [load]);

  async function revoke(target: PasskeySummary | null) {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    setError("");
    const path =
      target === null
        ? `${base}${issueLink ? "?enrollmentLink=1" : ""}`
        : `${base}/${encodeURIComponent(target.id)}`;
    try {
      const res = await api<Revocation>(path, { method: "DELETE" });
      showToast(
        target === null
          ? `Removed ${user.username}'s passkeys`
          : `Removed passkey "${target.name}"`,
        "success",
      );
      setLink(res.data?.enrollmentLink ?? null);
      onChanged();
      await load();
    } catch (err) {
      if (err instanceof ApiError && err.reason === STEP_UP_CANCELLED) return;
      setError(
        err instanceof ApiError && err.reason === LAST_ADMIN
          ? `${user.username} is the only admin who can sign in. Remove all their passkeys together with a new enrollment link, so they can register another.`
          : errorText(err, "Could not remove the passkey"),
      );
    } finally {
      busyRef.current = false;
      setBusy(false);
      setConfirm({ kind: "none" });
    }
  }

  return (
    <>
      <ModalDialogShell
        titleId={titleId}
        title={`Passkeys for ${user.username}`}
        testId="user-passkeys-dialog"
        closeTestId="user-passkeys-dialog-close"
        onClose={onClose}
      >
        <div className="space-y-3 overflow-y-auto px-4 py-4">
          {error && <Alert>{error}</Alert>}
          {loadError && <Alert>{loadError}</Alert>}
          {passkeys === null && !loadError && (
            <p className="text-sm text-text-muted">Loading passkeys…</p>
          )}
          {passkeys?.length === 0 && (
            <p className="text-sm text-text-muted">
              {user.username} has no passkeys.
            </p>
          )}
          {passkeys && passkeys.length > 0 && (
            <ul className="divide-y divide-border-subtle">
              {passkeys.map((p) => (
                <li
                  key={p.id}
                  className="flex items-center justify-between gap-3 py-2"
                >
                  <div className="min-w-0">
                    <p className="truncate text-sm font-medium text-text-primary">
                      {p.name}
                    </p>
                    <p className="text-xs text-text-muted">
                      {p.provider} · {p.synced ? "synced" : "this device only"}{" "}
                      ·{" "}
                      {p.lastUsedAt
                        ? `last used ${formatDate(p.lastUsedAt)}`
                        : "never used"}
                    </p>
                  </div>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    disabled={busy}
                    onClick={() => setConfirm({ kind: "one", passkey: p })}
                  >
                    Remove
                  </Button>
                </li>
              ))}
            </ul>
          )}
          {passkeys && passkeys.length > 0 && (
            <div className="space-y-2 border-t border-border-subtle pt-3">
              <div className="flex items-center gap-2">
                <input
                  type="checkbox"
                  id={linkCheckboxId}
                  checked={issueLink}
                  onChange={(e) => setIssueLink(e.currentTarget.checked)}
                  className="h-4 w-4 rounded border-border-primary text-brand focus:ring-brand"
                />
                <label
                  htmlFor={linkCheckboxId}
                  className="text-sm text-text-secondary"
                >
                  Issue a new enrollment link with it
                </label>
              </div>
              <Button
                type="button"
                variant="secondary"
                size="sm"
                disabled={busy}
                onClick={() => setConfirm({ kind: "all" })}
              >
                Remove all passkeys
              </Button>
            </div>
          )}
          {link && <EnrollmentLink link={link} username={user.username} />}
        </div>
      </ModalDialogShell>

      {confirm.kind === "one" && (
        <ConfirmDialog
          title={`Remove passkey "${confirm.passkey.name}"`}
          message={`${user.username} can no longer sign in with it, and their other sessions end.`}
          confirmLabel="Remove"
          danger
          loading={busy}
          onConfirm={() => void revoke(confirm.passkey)}
          onCancel={() => setConfirm({ kind: "none" })}
        />
      )}
      {confirm.kind === "all" && (
        <ConfirmDialog
          title={`Remove all of ${user.username}'s passkeys`}
          message={
            issueLink
              ? `${user.username} is signed out everywhere and gets a new enrollment link to register a passkey again.`
              : `${user.username} is signed out everywhere and cannot sign in with a passkey until they get a new enrollment link.`
          }
          confirmLabel="Remove all"
          danger
          typeToConfirm={user.username}
          loading={busy}
          onConfirm={() => void revoke(null)}
          onCancel={() => setConfirm({ kind: "none" })}
        />
      )}
    </>
  );
}
