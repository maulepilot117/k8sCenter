import { useCallback, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Input } from "@/components/ui/Input.tsx";
import type { Column, Row } from "@/components/ui/ResourceTable.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { ApiError, apiDelete, apiGet, apiPost, apiPut } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { usePasskeysAvailable } from "@/lib/hooks/use-passkeys-available.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";
import type { EnrollmentLinkIssued, LocalUser } from "@/lib/user-types.ts";
import {
  EnrollmentLinkDialog,
  UserPasskeysDialog,
} from "@/src/components/UserPasskeyDialogs.tsx";
import UserWizard from "@/src/islands/UserWizard.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { useStateRef } from "@/src/lib/use-state-ref.ts";

type DialogState =
  | { kind: "idle" }
  | { kind: "confirmDelete"; user: LocalUser }
  | { kind: "changePassword"; user: LocalUser; password: string }
  | { kind: "passkeys"; user: LocalUser }
  | { kind: "enrollmentLink"; user: LocalUser; link: EnrollmentLinkIssued };

/** GET /users/passkey-health: what strands a passkey user under the current
 * configuration (passkey plan R3). */
interface PasskeyHealth {
  ok: boolean;
  warnings: string[];
}

/** The sign-in column's text for a user, or null when the server could not
 * read passkey usage. */
function signInLabel(user: LocalUser): string | null {
  switch (user.signInMethod) {
    case "passkey":
      return user.passkeyCount === 1
        ? "Passkey"
        : `Passkeys (${user.passkeyCount ?? 0})`;
    case "password":
      return "Password";
    case "awaiting_enrollment":
      return "Awaiting enrollment";
    default:
      return null;
  }
}

export default function UserManager() {
  const { user: currentUser } = useAuth();

  const [users, setUsers] = useState<LocalUser[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [dialog, setDialog] = useState<DialogState>({ kind: "idle" });
  const [actionLoading, setActionLoading, actionLoadingRef] =
    useStateRef(false);
  const [wizardOpen, setWizardOpen] = useState(false);
  const [health, setHealth] = useState<PasskeyHealth | null>(null);

  const fetchUsers = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await apiGet<LocalUser[]>("/v1/users");
      setUsers(Array.isArray(res.data) ? res.data : []);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load users");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchUsers();
  }, [fetchUsers]);

  // Passkey controls appear only while passkeys are available (AE4); the
  // health banner shows either way, since unavailability strands accounts.
  // Called after the users effect so the list is asked for first.
  const passkeys = usePasskeysAvailable().available === true;

  useEffect(() => {
    if (!IS_BROWSER) return;
    let active = true;
    apiGet<PasskeyHealth>("/v1/users/passkey-health")
      .then((res) => {
        if (active) setHealth(res.data);
      })
      .catch(() => {});
    return () => {
      active = false;
    };
  }, []);

  const handleSendLink = async (user: LocalUser) => {
    if (actionLoadingRef.current) return;
    setActionLoading(true);
    try {
      const res = await apiPost<EnrollmentLinkIssued>(
        `/v1/users/${encodeURIComponent(user.id)}/enrollment-link`,
      );
      setDialog({ kind: "enrollmentLink", user, link: res.data });
    } catch (err) {
      if (err instanceof ApiError && err.reason === STEP_UP_CANCELLED) return;
      const msg =
        err instanceof ApiError
          ? (err.detail ?? "Issuing the link failed")
          : "Issuing the link failed";
      showToast(msg, "error");
    } finally {
      setActionLoading(false);
    }
  };

  const handleDelete = async (user: LocalUser) => {
    if (actionLoadingRef.current) return;
    setActionLoading(true);
    // Optimistic removal
    const prev = users;
    setUsers(users.filter((u) => u.id !== user.id));
    try {
      await apiDelete(`/v1/users/${user.id}`);
      showToast(`Deleted user "${user.username}"`, "success");
      setDialog({ kind: "idle" });
    } catch (err) {
      // Restore on failure
      setUsers(prev);
      // A cancelled identity confirmation is the user's choice, not a
      // failure; the confirm dialog stays open to try again.
      if (err instanceof ApiError && err.reason === STEP_UP_CANCELLED) return;
      const msg = err instanceof Error ? err.message : "Delete failed";
      showToast(msg, "error");
    } finally {
      setActionLoading(false);
    }
  };

  const handleChangePassword = async (user: LocalUser, password: string) => {
    if (actionLoadingRef.current) return;
    setActionLoading(true);
    try {
      await apiPut(`/v1/users/${user.id}/password`, { password });
      showToast(`Password updated for "${user.username}"`, "success");
      setDialog({ kind: "idle" });
    } catch (err) {
      if (err instanceof ApiError && err.reason === STEP_UP_CANCELLED) return;
      const msg = err instanceof Error ? err.message : "Update failed";
      showToast(msg, "error");
    } finally {
      setActionLoading(false);
    }
  };

  const currentUserId = useSignalValue(currentUser)?.id;

  const columns: Column[] = [
    { key: "username", label: "Username", width: "2fr" },
    ...(passkeys
      ? [{ key: "signIn", label: "Sign-in", width: "1.5fr" } as Column]
      : []),
    { key: "k8sIdentity", label: "Kubernetes identity", width: "2fr" },
    { key: "roles", label: "Roles", width: "1.5fr" },
    {
      key: "actions",
      label: "",
      width: passkeys ? "340px" : "220px",
      align: "right",
    },
  ];

  const buildRows = (): Row[] => {
    if (loading && users.length === 0) {
      return [
        {
          id: "__loading__",
          cells: {
            username: (
              <span style={{ color: "var(--text-muted)", fontSize: "13px" }}>
                Loading users…
              </span>
            ),
            signIn: null,
            k8sIdentity: null,
            roles: null,
            actions: null,
          },
        },
      ];
    }
    if (users.length === 0) {
      return [
        {
          id: "__empty__",
          cells: {
            username: (
              <span style={{ color: "var(--text-muted)", fontSize: "13px" }}>
                No local users found
              </span>
            ),
            signIn: null,
            k8sIdentity: null,
            roles: null,
            actions: null,
          },
        },
      ];
    }
    return users.map((user) => {
      const isSelf = user.id === currentUserId;
      const method = signInLabel(user);
      // An account that signs in with a passkey cannot be given a password
      // while passkeys are available; the server refuses it (R14).
      const passwordAllowed = !(passkeys && user.signInMethod === "passkey");
      return {
        id: user.id,
        cells: {
          username: (
            <div
              style={{
                display: "flex",
                alignItems: "center",
                gap: "6px",
                fontSize: "13px",
                fontWeight: 500,
                color: "var(--text-primary)",
              }}
            >
              {user.username}
              {isSelf && (
                <span className="text-xs font-normal text-text-muted">you</span>
              )}
            </div>
          ),
          signIn: (
            <span
              title={
                user.passkeyLastUsedAt
                  ? `Passkey last used ${new Date(user.passkeyLastUsedAt).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}`
                  : undefined
              }
              style={{
                fontSize: "13px",
                color:
                  user.signInMethod === "awaiting_enrollment"
                    ? "var(--warning)"
                    : "var(--text-muted)",
              }}
            >
              {method ?? "—"}
            </span>
          ),
          k8sIdentity: (
            <span
              style={{
                fontSize: "13px",
                color: "var(--text-muted)",
                fontFamily: "var(--font-mono)",
              }}
            >
              {user.k8sUsername}
            </span>
          ),
          roles: (
            <span className="text-[13px] text-text-secondary">
              {user.roles.join(", ") || "—"}
            </span>
          ),
          actions: (
            <div
              style={{
                display: "flex",
                justifyContent: "flex-end",
                gap: "6px",
              }}
            >
              {passkeys && !isSelf && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="whitespace-nowrap"
                  disabled={actionLoading}
                  onClick={() => {
                    handleSendLink(user);
                  }}
                >
                  Send enrollment link
                </Button>
              )}
              {passkeys && !isSelf && (user.passkeyCount ?? 0) > 0 && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="whitespace-nowrap"
                  onClick={() => {
                    setDialog({ kind: "passkeys", user });
                  }}
                >
                  Passkeys
                </Button>
              )}
              {passwordAllowed && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="whitespace-nowrap"
                  onClick={() => {
                    setDialog({
                      kind: "changePassword",
                      user,
                      password: "",
                    });
                  }}
                >
                  Change password
                </Button>
              )}
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="whitespace-nowrap"
                disabled={isSelf}
                title={
                  isSelf ? "You cannot delete your own account" : undefined
                }
                onClick={() => {
                  setDialog({ kind: "confirmDelete", user });
                }}
              >
                Delete
              </Button>
            </div>
          ),
        },
      };
    });
  };

  return (
    <div style={{ display: "flex", flexDirection: "column", gap: "16px" }}>
      <div style={{ display: "flex", justifyContent: "flex-end" }}>
        <Button type="button" onClick={() => setWizardOpen(true)}>
          Create user
        </Button>
      </div>

      {/* Error */}
      {error && <ErrorBanner message={error} />}

      {/* Passkeys stranded by the configuration (R3) */}
      {health?.ok === false && (
        <Alert variant="warning">
          <p style={{ fontWeight: 500 }}>Some passkeys cannot be used</p>
          {(health.warnings ?? []).map((w) => (
            <p key={w} style={{ marginTop: "4px" }}>
              {w}
            </p>
          ))}
        </Alert>
      )}

      {/* A failed load is not an empty list */}
      {!(error && users.length === 0) && (
        <ResourceTable columns={columns} rows={buildRows()} chevron={false} />
      )}

      {/* Delete Confirm Dialog */}
      {dialog.kind === "confirmDelete" && (
        <ConfirmDialog
          title={`Delete ${dialog.user.username}`}
          message={`This will permanently delete the user "${dialog.user.username}" and revoke their access.`}
          confirmLabel="Delete"
          danger
          typeToConfirm={dialog.user.username}
          loading={actionLoading}
          onConfirm={() => {
            handleDelete(dialog.user);
          }}
          onCancel={() => {
            setDialog({ kind: "idle" });
          }}
        />
      )}

      {/* Change Password Dialog */}
      {dialog.kind === "changePassword" && (
        <PasswordDialog
          username={dialog.user.username}
          password={dialog.password}
          loading={actionLoading}
          onPasswordInput={(v) => {
            setDialog((d) =>
              d.kind === "changePassword" ? { ...d, password: v } : d,
            );
          }}
          onConfirm={() => {
            handleChangePassword(dialog.user, dialog.password);
          }}
          onCancel={() => {
            setDialog({ kind: "idle" });
          }}
        />
      )}

      {dialog.kind === "passkeys" && (
        <UserPasskeysDialog
          user={dialog.user}
          onClose={() => {
            setDialog({ kind: "idle" });
          }}
          onChanged={fetchUsers}
        />
      )}

      {dialog.kind === "enrollmentLink" && (
        <EnrollmentLinkDialog
          user={dialog.user}
          link={dialog.link}
          onClose={() => {
            setDialog({ kind: "idle" });
          }}
        />
      )}

      {/* Create User Wizard */}
      {wizardOpen && (
        <UserWizard
          onClose={() => {
            setWizardOpen(false);
            fetchUsers();
          }}
        />
      )}
    </div>
  );
}

/** Simple password change modal. */
function PasswordDialog({
  username,
  password,
  loading,
  onPasswordInput,
  onConfirm,
  onCancel,
}: {
  username: string;
  password: string;
  loading: boolean;
  onPasswordInput: (v: string) => void;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const isValid = password.length >= 8;
  const inputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    const handler = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCancel();
    };
    globalThis.addEventListener("keydown", handler);
    inputRef.current?.focus();
    return () => globalThis.removeEventListener("keydown", handler);
  }, [onCancel]);

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center glass-scrim"
      onClick={onCancel}
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby="password-dialog-title"
        className="w-full max-w-sm glass-elevated rounded-2xl p-6"
        onClick={(e) => e.stopPropagation()}
      >
        <h3
          id="password-dialog-title"
          className="m-0 text-lg font-medium text-text-primary"
        >
          Change password for {username}
        </h3>
        <div className="mt-4">
          <Input
            ref={inputRef}
            id="change-password"
            label="New password"
            type="password"
            value={password}
            onChange={(e) => onPasswordInput(e.currentTarget.value)}
            placeholder="Minimum 8 characters"
            error={
              password.length > 0 && !isValid
                ? "Password must be at least 8 characters"
                : undefined
            }
          />
        </div>
        <div
          style={{
            marginTop: "24px",
            display: "flex",
            justifyContent: "flex-end",
            gap: "8px",
          }}
        >
          <Button type="button" variant="ghost" onClick={onCancel}>
            Cancel
          </Button>
          <Button
            type="button"
            variant="primary"
            disabled={!isValid || loading}
            onClick={onConfirm}
          >
            {loading ? "…" : "Update password"}
          </Button>
        </div>
      </div>
    </div>
  );
}
