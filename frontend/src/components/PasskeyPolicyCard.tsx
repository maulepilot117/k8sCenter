import { useEffect, useId, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { ApiError, api, apiGet } from "@/lib/api.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";

/** The part of GET/PUT /v1/settings this card reads. */
interface PolicySettings {
  requirePasskeys?: boolean;
}

const SAVE_FAILED = "Could not change the require-passkeys policy";

/**
 * The require-passkeys policy (passkey plan KTD14, R12). While passkeys are
 * unavailable there is no switch to turn it on (AE4; the server refuses
 * that too), only an explanation, plus a way to turn off a policy left on
 * from before, which then has no effect. Turning it on asks first, since
 * it changes how every local password user signs in.
 */
export function PasskeyPolicyCard({ available }: { available: boolean }) {
  const id = useId();
  const [required, setRequired] = useState<boolean | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [confirming, setConfirming] = useState(false);
  // A second change must be refused before the next render shows "saving".
  const savingRef = useRef(false);

  useEffect(() => {
    let active = true;
    apiGet<PolicySettings>("/v1/settings")
      .then((res) => {
        if (active) setRequired(res.data?.requirePasskeys === true);
      })
      .catch(() => {
        if (active) setLoadFailed(true);
      });
    return () => {
      active = false;
    };
  }, []);

  async function save(next: boolean) {
    if (savingRef.current) return;
    savingRef.current = true;
    setSaving(true);
    setError("");
    try {
      const res = await api<PolicySettings>("/v1/settings", {
        method: "PUT",
        body: JSON.stringify({ requirePasskeys: next }),
      });
      const saved = res.data?.requirePasskeys;
      setRequired(typeof saved === "boolean" ? saved : next);
    } catch (err) {
      if (!(err instanceof ApiError && err.reason === STEP_UP_CANCELLED)) {
        setError(
          err instanceof ApiError ? (err.detail ?? SAVE_FAILED) : SAVE_FAILED,
        );
      }
    } finally {
      savingRef.current = false;
      setSaving(false);
      setConfirming(false);
    }
  }

  return (
    <WidgetShell title="Passkeys">
      <div className="flex flex-col gap-3">
        {!available && (
          <p className="text-sm text-text-muted">
            Passkeys are not configured on this installation, so they cannot be
            required. Set auth.passkeys.rpid to the hostname people use to reach
            k8sCenter to turn them on.
          </p>
        )}
        {loadFailed && (
          <Alert>Could not read the require-passkeys policy.</Alert>
        )}
        {required !== null && (available || required) && (
          <div className="flex items-start gap-3">
            <input
              type="checkbox"
              id={id}
              checked={required}
              disabled={saving}
              onChange={(e) => {
                if (e.currentTarget.checked) setConfirming(true);
                else void save(false);
              }}
              className="mt-0.5 h-4 w-4 rounded border-border-primary text-brand focus:ring-brand"
            />
            <div>
              <label
                htmlFor={id}
                className="text-sm font-medium text-text-primary"
              >
                Require passkeys for local accounts
              </label>
              <p className="mt-0.5 text-xs text-text-muted">
                {available
                  ? "A local account without a passkey must register one before it can do anything else. OIDC and LDAP accounts are not affected."
                  : "The policy is on but has no effect while passkeys are not configured. Turn it off, or configure passkeys."}
              </p>
            </div>
          </div>
        )}
        {error && <Alert>{error}</Alert>}
      </div>
      {confirming && (
        <ConfirmDialog
          title="Require passkeys"
          message="Every local account without a passkey, yours included, must register one before it can do anything else. Sessions already open switch over within 15 minutes."
          confirmLabel="Require passkeys"
          loading={saving}
          onConfirm={() => void save(true)}
          onCancel={() => setConfirming(false)}
        />
      )}
    </WidgetShell>
  );
}
