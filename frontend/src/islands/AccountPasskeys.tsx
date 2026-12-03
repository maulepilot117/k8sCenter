import { useCallback, useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { ApiError, api, apiPost, setAccessToken } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import {
  createPasskey,
  isPasskeyCancelled,
  type PasskeyCeremony,
  passkeysSupported,
  signalRemovedPasskey,
  syncAcceptedPasskeys,
} from "@/lib/passkey.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

/** A passkey as GET /v1/auth/me/passkeys lists it. */
export interface PasskeySummary {
  id: string;
  name: string;
  provider: string;
  synced: boolean;
  createdAt: string;
  lastUsedAt: string | null;
}

/** Tokens a passkey change returns when it moved the session epoch. */
interface SessionTokens {
  accessToken?: string;
  expiresIn?: number;
}

/** The longest passkey name the server accepts. */
const MAX_NAME = 64;

type Dialog =
  | { kind: "idle" }
  | { kind: "confirmFirst" }
  | { kind: "confirmRemove"; passkey: PasskeySummary };

/** Whether err needs no message: a dismissed prompt or step-up. */
function cancelled(err: unknown): boolean {
  return (
    isPasskeyCancelled(err) ||
    (err instanceof ApiError && err.reason === STEP_UP_CANCELLED)
  );
}

function message(err: unknown, fallback: string): string {
  return err instanceof ApiError ? (err.detail ?? fallback) : fallback;
}

function formatDate(iso: string): string {
  return new Date(iso).toLocaleDateString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
  });
}

/** Keeps the session going on the tokens a change returned, when it did. */
function continueSession(tokens: SessionTokens | undefined): void {
  if (tokens?.accessToken) setAccessToken(tokens.accessToken);
}

/**
 * The signed-in user's own passkeys (passkey plan U13, R8, R31, R33, R34;
 * F3): list them with their provider, synced or device-bound, added and last
 * used; add, rename and remove them. Adding and removing need a step-up
 * window, which api() asks for. The last passkey cannot be removed. Before
 * the first passkey the user is warned that it turns password sign-in off
 * and, for now, mobile sign-in with it.
 *
 * `required` is the enrollment page an enroll-only session is confined to
 * (the require-passkeys policy, R17, KTD14): it says why, offers sign-out,
 * and goes to the dashboard once the passkey is registered, on the full
 * session the server re-issued.
 */
export default function AccountPasskeys({
  required = false,
}: {
  required?: boolean;
}) {
  const { user: userSignal, logout } = useAuth();
  const user = useSignalValue(userSignal);
  const [available, setAvailable] = useState<boolean | null>(null);
  const [supported, setSupported] = useState(false);
  const [passkeys, setPasskeys] = useState<PasskeySummary[] | null>(null);
  const [loadError, setLoadError] = useState("");
  // Kept apart from loadError: a list load that succeeds clears that one.
  const [checkError, setCheckError] = useState("");
  const [error, setError] = useState("");
  const [newName, setNewName] = useState("My passkey");
  const [adding, setAdding] = useState(false);
  const [renaming, setRenaming] = useState<{ id: string; name: string } | null>(
    null,
  );
  const [dialog, setDialog] = useState<Dialog>({ kind: "idle" });
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await api<PasskeySummary[]>("/v1/auth/me/passkeys");
      setPasskeys(res.data);
      setLoadError("");
    } catch (err) {
      setLoadError(message(err, "Could not load your passkeys"));
    }
  }, []);

  useEffect(() => {
    setSupported(passkeysSupported());
    api<unknown>("/v1/auth/providers")
      .then((res) => {
        const meta = res.metadata as { passkeysAvailable?: boolean };
        setAvailable(meta?.passkeysAvailable === true);
      })
      .catch((err) =>
        setCheckError(
          message(err, "Could not check whether passkeys are available"),
        ),
      );
    void load();
    // A passkey removed elsewhere stops being offered (R9).
    void syncAcceptedPasskeys();
  }, [load]);

  async function add() {
    setDialog({ kind: "idle" });
    setError("");
    setAdding(true);
    try {
      const begun = await apiPost<PasskeyCeremony>(
        "/v1/auth/me/passkeys/begin",
      );
      const credential = await createPasskey(begun.data.options);
      const finished = await apiPost<SessionTokens>(
        "/v1/auth/me/passkeys/finish",
        { ceremonyId: begun.data.ceremonyId, credential, name: newName },
      );
      continueSession(finished.data);
      if (required) {
        // The server re-issued a full session: enrollment is done.
        await syncAcceptedPasskeys();
        globalThis.location.href = "/";
        return;
      }
      await load();
      await syncAcceptedPasskeys();
    } catch (err) {
      if (!cancelled(err)) setError(message(err, "Could not add the passkey"));
    } finally {
      setAdding(false);
    }
  }

  async function signOut() {
    await logout();
    globalThis.location.href = "/login";
  }

  async function rename(id: string, name: string) {
    setError("");
    setBusy(true);
    try {
      await api(`/v1/auth/me/passkeys/${encodeURIComponent(id)}`, {
        method: "PATCH",
        body: JSON.stringify({ name }),
      });
      setRenaming(null);
      await load();
    } catch (err) {
      setError(message(err, "Could not rename the passkey"));
    } finally {
      setBusy(false);
    }
  }

  async function remove(passkey: PasskeySummary) {
    setError("");
    setBusy(true);
    try {
      const res = await api<SessionTokens & { credentialId?: string }>(
        `/v1/auth/me/passkeys/${encodeURIComponent(passkey.id)}`,
        { method: "DELETE" },
      );
      continueSession(res.data);
      setDialog({ kind: "idle" });
      await load();
      if (res.data?.credentialId) {
        await signalRemovedPasskey(res.data.credentialId);
      }
    } catch (err) {
      setDialog({ kind: "idle" });
      if (!cancelled(err)) {
        setError(message(err, "Could not remove the passkey"));
      }
    } finally {
      setBusy(false);
    }
  }

  if (user && user.provider !== "local") {
    return (
      <p className="text-sm text-text-secondary">
        Your account signs in through {user.provider}. Passkeys for it are
        managed there.
      </p>
    );
  }
  // The enrollment page confines an enroll-only session, so whatever it shows
  // keeps the way out.
  const signOutRow = required && (
    <div className="flex justify-end">
      <Button variant="ghost" onClick={() => void signOut()}>
        Sign out
      </Button>
    </div>
  );

  if (checkError || loadError) {
    return (
      <div className="space-y-5">
        <Alert variant="error">{checkError || loadError}</Alert>
        {signOutRow}
      </div>
    );
  }
  if (available === false) {
    // Passkeys are not configured on this install (R2): no controls.
    return (
      <div className="space-y-5">
        <p className="text-sm text-text-secondary">
          Passkeys are not set up on this installation.
        </p>
        {signOutRow}
      </div>
    );
  }
  if (available === null || passkeys === null) {
    return (
      <div className="space-y-5">
        <p className="text-sm text-text-secondary">Loading passkeys…</p>
        {signOutRow}
      </div>
    );
  }

  const list = passkeys ?? [];
  const last = list.length === 1;

  return (
    <div className="space-y-5">
      {required ? (
        <Alert variant="info">
          Your administrator requires a passkey for your account. Register one
          to continue: after that you sign in with it, and your password stops
          working.
        </Alert>
      ) : (
        <p className="text-sm text-text-secondary">
          Passkeys let you sign in with your fingerprint, face, screen lock or a
          security key instead of a password.
        </p>
      )}
      {error && <Alert variant="error">{error}</Alert>}

      {list.length === 0 ? (
        <p className="text-sm text-text-secondary">
          You have no passkeys yet. You sign in with your password.
        </p>
      ) : (
        <ul className="divide-y divide-border-subtle rounded-lg border border-border-primary">
          {list.map((p) => (
            <li
              key={p.id}
              className="flex flex-wrap items-center gap-3 px-4 py-3"
            >
              <div className="min-w-0 flex-1">
                {renaming?.id === p.id ? (
                  <Input
                    label={`New name for ${p.name}`}
                    type="text"
                    value={renaming.name}
                    maxLength={MAX_NAME}
                    onChange={(e) =>
                      setRenaming({ id: p.id, name: e.currentTarget.value })
                    }
                  />
                ) : (
                  <div className="font-medium text-text-primary">{p.name}</div>
                )}
                <div className="mt-1 text-xs text-text-muted">
                  {p.provider} · {p.synced ? "Synced" : "This device only"} ·
                  Added {formatDate(p.createdAt)} ·{" "}
                  {p.lastUsedAt
                    ? `Last used ${formatDate(p.lastUsedAt)}`
                    : "Never used"}
                </div>
              </div>
              {renaming?.id === p.id ? (
                <div className="flex gap-2">
                  <Button
                    size="sm"
                    variant="primary"
                    loading={busy}
                    onClick={() => rename(p.id, renaming.name)}
                  >
                    Save
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={() => setRenaming(null)}
                  >
                    Cancel
                  </Button>
                </div>
              ) : (
                <div className="flex gap-2">
                  <Button
                    size="sm"
                    variant="secondary"
                    aria-label={`Rename ${p.name}`}
                    onClick={() => setRenaming({ id: p.id, name: p.name })}
                  >
                    Rename
                  </Button>
                  <Button
                    size="sm"
                    variant="danger"
                    aria-label={`Remove ${p.name}`}
                    disabled={last}
                    title={
                      last
                        ? "Add another passkey before removing your last one"
                        : undefined
                    }
                    onClick={() =>
                      setDialog({ kind: "confirmRemove", passkey: p })
                    }
                  >
                    Remove
                  </Button>
                </div>
              )}
            </li>
          ))}
        </ul>
      )}
      {last && (
        <p className="text-xs text-text-muted">
          Your last passkey cannot be removed. Add another one first.
        </p>
      )}

      {supported ? (
        <div className="flex flex-wrap items-end gap-3">
          <div className="min-w-48 flex-1">
            <Input
              label="Passkey name"
              type="text"
              value={newName}
              maxLength={MAX_NAME}
              onChange={(e) => setNewName(e.currentTarget.value)}
            />
          </div>
          <Button
            variant="primary"
            loading={adding}
            disabled={newName.trim() === ""}
            onClick={() =>
              list.length === 0 ? setDialog({ kind: "confirmFirst" }) : add()
            }
          >
            Add passkey
          </Button>
        </div>
      ) : (
        <Alert variant="warning">
          This browser cannot create a passkey here. Use an up-to-date browser
          on the address your administrator configured.
        </Alert>
      )}

      {signOutRow}

      {dialog.kind === "confirmFirst" && (
        <ConfirmDialog
          title="Switch to passkeys"
          message={
            <div className="space-y-2">
              <p>
                Adding a passkey turns off password sign-in for your account and
                signs you out on every other device.
              </p>
              <p>
                The k8sCenter mobile app cannot sign in with a passkey yet, so
                you will not be able to sign in on mobile until it can.
              </p>
            </div>
          }
          confirmLabel="Continue"
          onConfirm={() => {
            void add();
          }}
          onCancel={() => setDialog({ kind: "idle" })}
        />
      )}

      {dialog.kind === "confirmRemove" && (
        <ConfirmDialog
          title={`Remove ${dialog.passkey.name}`}
          message="You will no longer be able to sign in with this passkey, and you will be signed out on every other device."
          confirmLabel="Remove"
          danger
          loading={busy}
          onConfirm={() => {
            void remove(dialog.passkey);
          }}
          onCancel={() => setDialog({ kind: "idle" })}
        />
      )}
    </div>
  );
}
