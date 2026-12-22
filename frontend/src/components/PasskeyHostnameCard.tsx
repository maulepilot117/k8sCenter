import { useEffect, useId, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { Input } from "@/components/ui/Input.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { ApiError, api, apiGet, errorExtraFlag } from "@/lib/api.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";

/** GET/PUT /v1/settings/passkeys. */
export interface PasskeyHostname {
  rpId: string;
  origins: string[];
  /** Set by the deployment (auth.passkeys.rpid), read-only here. */
  preset: boolean;
  /** A hostname is in force, so passkeys work. */
  configured: boolean;
  /**
   * Why the saved hostname fails validation (it was edited outside
   * k8sCenter). rpId and origins are then the stored values, not in force.
   */
  invalid?: string;
}

/** Why a browser would refuse passkeys at the address this page is on. */
export type BrowserLimit = "ip" | "http" | null;

/**
 * Browsers allow passkeys only on a DNS name, over HTTPS (plain HTTP only on
 * localhost). An IP address or a plain-HTTP address cannot be the hostname.
 */
export function browserLimit(hostname: string, protocol: string): BrowserLimit {
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(hostname) || hostname.startsWith("[")) {
    return "ip";
  }
  const local = hostname === "localhost" || hostname.endsWith(".localhost");
  return protocol === "http:" && !local ? "http" : null;
}

/** The hostname and address to suggest for the page's own location. */
export function suggestion(
  hostname: string,
  protocol: string,
  port: string,
): { rpId: string; origins: string } {
  switch (browserLimit(hostname, protocol)) {
    case "ip":
      return { rpId: "", origins: "" };
    case "http":
      return { rpId: hostname, origins: `https://${hostname}` };
    default:
      return {
        rpId: hostname,
        origins: `${protocol}//${hostname}${port ? `:${port}` : ""}`,
      };
  }
}

const SAVE_FAILED = "Could not save the passkey hostname";

/** The confirmations a save can need, by the 409 reason that asks for each. */
const CONFIRM_REASONS = {
  passkeys_would_strand: "strand",
  passkey_origin_unlisted: "origin",
} as const;

export type Confirmation =
  (typeof CONFIRM_REASONS)[keyof typeof CONFIRM_REASONS];

/** The confirmation an error asks for, or null when it asks for none. */
export function confirmationFor(
  reason: string | undefined,
): Confirmation | null {
  return reason && Object.hasOwn(CONFIRM_REASONS, reason)
    ? CONFIRM_REASONS[reason as keyof typeof CONFIRM_REASONS]
    : null;
}

/**
 * The PUT body. pageOrigin is the address the admin saves from, so the
 * backend can ask before saving a list that leaves it out. Confirmations
 * already given stay set when a later one is asked for.
 */
export function saveRequest(
  rpId: string,
  origins: string,
  pageOrigin: string,
  confirmed: ReadonlySet<Confirmation>,
) {
  return {
    rpId: rpId.trim(),
    origins: origins.split(/[\s,]+/).filter(Boolean),
    pageOrigin,
    confirmStrand: confirmed.has("strand"),
    confirmOrigin: confirmed.has("origin"),
  };
}

/** The strand dialog's title: louder when the admin's own passkeys stop too. */
export function strandTitle(includesYou: boolean): string {
  return includesYou
    ? "This change stops your own passkeys working"
    : "Change the passkey hostname";
}

/** The dialog for a confirmation the backend asked for. */
export function confirmTitle(kind: Confirmation, includesYou: boolean): string {
  return kind === "origin"
    ? "Passkeys will not work at this address"
    : strandTitle(includesYou);
}

/**
 * The hostname passkeys are bound to (Settings > Authentication). Passkeys
 * are always on; until a hostname is saved no one can register one. The
 * form is prefilled from the address this page is on, and explains when a
 * browser would refuse passkeys there (an IP address or plain HTTP) rather
 * than hiding. A hostname the deployment presets is shown read-only.
 */
export function PasskeyHostnameCard({
  onChange,
}: {
  /** Called with whether passkeys work after a load or a save. */
  onChange?: (configured: boolean) => void;
}) {
  const originsId = useId();
  const [view, setView] = useState<PasskeyHostname | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [limit, setLimit] = useState<{
    kind: BrowserLimit;
    host: string;
  } | null>(null);
  const [suggested, setSuggested] = useState({ rpId: "", origins: "" });
  const [editing, setEditing] = useState(false);
  const [rpId, setRpId] = useState("");
  const [origins, setOrigins] = useState("");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [ask, setAsk] = useState<{
    kind: Confirmation;
    message: string;
    includesYou: boolean;
  } | null>(null);
  const confirmedRef = useRef(new Set<Confirmation>());
  const savingRef = useRef(false);
  const onChangeRef = useRef(onChange);
  onChangeRef.current = onChange;

  useEffect(() => {
    const { hostname, protocol, port } = window.location;
    const here = suggestion(hostname, protocol, port);
    setLimit({ kind: browserLimit(hostname, protocol), host: hostname });
    setSuggested(here);
    let active = true;
    apiGet<PasskeyHostname>("/v1/settings/passkeys")
      .then((res) => {
        if (!active || !res.data) return;
        setView(res.data);
        onChangeRef.current?.(res.data.configured);
        if (!res.data.configured && !res.data.preset) {
          // A saved hostname that fails validation is corrected from what
          // is stored, not replaced by this page's address.
          const stored = res.data.invalid !== undefined;
          setRpId(stored ? res.data.rpId : here.rpId);
          setOrigins(stored ? res.data.origins.join("\n") : here.origins);
          setEditing(true);
        }
      })
      .catch(() => {
        if (active) setLoadFailed(true);
      });
    return () => {
      active = false;
    };
  }, []);

  function startEditing() {
    if (!view) return;
    setRpId(view.rpId || suggested.rpId);
    setOrigins(
      view.origins.length ? view.origins.join("\n") : suggested.origins,
    );
    setError("");
    setEditing(true);
  }

  /**
   * Saves the form. A fresh save (no argument) starts with nothing
   * confirmed; confirming a dialog resends with that confirmation added to
   * those already given, so the strand and unlisted-address questions can
   * each be answered once, in either order.
   */
  async function save(confirm?: Confirmation) {
    if (savingRef.current) return;
    savingRef.current = true;
    setSaving(true);
    setError("");
    const confirmed = confirm
      ? new Set([...confirmedRef.current, confirm])
      : new Set<Confirmation>();
    confirmedRef.current = confirmed;
    try {
      const res = await api<PasskeyHostname>("/v1/settings/passkeys", {
        method: "PUT",
        body: JSON.stringify(
          saveRequest(rpId, origins, window.location.origin, confirmed),
        ),
      });
      if (res.data) {
        setView(res.data);
        onChangeRef.current?.(res.data.configured);
      }
      setEditing(false);
      setAsk(null);
    } catch (err) {
      const kind = err instanceof ApiError ? confirmationFor(err.reason) : null;
      if (kind && err instanceof ApiError) {
        setAsk({
          kind,
          message:
            err.detail ??
            (kind === "origin"
              ? "The addresses listed leave out the one you are using."
              : "Registered passkeys stop working on this hostname."),
          includesYou: errorExtraFlag(err, "includesYou") === true,
        });
      } else if (
        !(err instanceof ApiError && err.reason === STEP_UP_CANCELLED)
      ) {
        setAsk(null);
        setError(
          err instanceof ApiError ? (err.detail ?? SAVE_FAILED) : SAVE_FAILED,
        );
      }
    } finally {
      savingRef.current = false;
      setSaving(false);
    }
  }

  return (
    <WidgetShell title="Passkey hostname">
      <div className="flex flex-col gap-3">
        {loadFailed && <Alert>Could not read the passkey hostname.</Alert>}
        {view && !editing && view.configured && (
          <div className="flex items-start justify-between gap-4">
            <div className="text-sm text-text-secondary">
              <p>
                Passkeys are bound to{" "}
                <span className="font-medium text-text-primary">
                  {view.rpId}
                </span>
                , used from {view.origins.join(", ")}.
              </p>
              {view.preset && (
                <p className="mt-1 text-xs text-text-muted">
                  Set by the deployment (auth.passkeys.rpid), so it is changed
                  there, not here.
                </p>
              )}
            </div>
            {!view.preset && (
              <Button type="button" variant="secondary" onClick={startEditing}>
                Change
              </Button>
            )}
          </div>
        )}
        {view && editing && (
          <>
            <p className="text-sm text-text-secondary">
              {view.configured
                ? "Every passkey is bound to the hostname it was registered on: passkeys registered on the current hostname stop working on a new one."
                : "Passkeys are on. Confirm the hostname people use to reach k8sCenter, and everyone can register one: every passkey is bound to it."}
            </p>
            {view.invalid !== undefined && (
              <Alert>
                Passkeys are not working: {view.invalid}. It is shown below as
                stored; correct it and save.
              </Alert>
            )}
            {limit?.kind === "ip" && (
              <Alert variant="info">
                You are reaching k8sCenter at {limit.host}, an IP address.
                Browsers allow passkeys only on a hostname (a DNS name) served
                over HTTPS, so they cannot work at this address. Enter the
                hostname people use, such as k8s.example.com.
              </Alert>
            )}
            {limit?.kind === "http" && (
              <Alert variant="info">
                This page is served over plain HTTP. Browsers allow passkeys
                only over HTTPS (or on localhost), so the address below uses
                https://. Passkeys work once k8sCenter is reached that way.
              </Alert>
            )}
            <Input
              label="Hostname"
              description="The DNS name passkeys are bound to, such as k8s.example.com."
              value={rpId}
              onChange={(e) => setRpId(e.currentTarget.value)}
            />
            <div className="space-y-1">
              <label
                htmlFor={originsId}
                className="block text-sm font-medium text-text-secondary"
              >
                Addresses
              </label>
              <textarea
                id={originsId}
                rows={2}
                value={origins}
                onChange={(e) => setOrigins(e.currentTarget.value)}
                className={`${FORM_CONTROL_CLASS} font-mono`}
              />
              <p className="text-xs text-text-muted">
                The exact addresses people sign in from, one per line, such as
                https://k8s.example.com.
              </p>
            </div>
            {error && <Alert>{error}</Alert>}
            {(!rpId.trim() || !origins.trim()) && (
              <p className="text-xs text-text-muted">
                Enter a hostname and at least one address to save.
              </p>
            )}
            <div className="flex gap-2">
              <Button
                type="button"
                loading={saving}
                disabled={!rpId.trim() || !origins.trim()}
                onClick={() => void save()}
              >
                Save hostname
              </Button>
              {view.configured && (
                <Button
                  type="button"
                  variant="ghost"
                  onClick={() => {
                    setEditing(false);
                    setError("");
                  }}
                >
                  Cancel
                </Button>
              )}
            </div>
          </>
        )}
      </div>
      {ask && (
        <ConfirmDialog
          title={confirmTitle(ask.kind, ask.includesYou)}
          message={ask.message}
          confirmLabel="Save anyway"
          loading={saving}
          onConfirm={() => void save(ask.kind)}
          onCancel={() => setAsk(null)}
        />
      )}
    </WidgetShell>
  );
}
