import { useEffect, useId, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { ApiError, api, apiGet } from "@/lib/api.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";

/** GET/PUT /v1/settings/client-ip-proxies. */
export interface ClientIpProxies {
  cidrs: string[];
  /** Set by the deployment (server.clientIPProxyCIDRs), read-only here. */
  preset: boolean;
}

/** A response as the card shows it; a missing list reads as empty. */
export function proxiesView(data: Partial<ClientIpProxies>): ClientIpProxies {
  return { cidrs: data.cidrs ?? [], preset: data.preset === true };
}

/** The textarea's entries: one per line or comma, blanks dropped. */
export function parseProxyList(text: string): string[] {
  return text.split(/[\s,]+/).filter(Boolean);
}

const SAVE_FAILED = "Could not save the proxy list";

/**
 * The proxies k8sCenter takes a browser's address from (Settings >
 * Authentication). Sign-in rate limits and the audit log key on that
 * address, and only a real proxy may say what it is. Until a list is saved,
 * any private address counts as a proxy, which a NodePort or LoadBalancer
 * install cannot rely on. A list the deployment presets is shown read-only.
 */
export function ClientIpProxiesCard() {
  const listId = useId();
  const [view, setView] = useState<ClientIpProxies | null>(null);
  const [loadFailed, setLoadFailed] = useState(false);
  const [editing, setEditing] = useState(false);
  const [text, setText] = useState("");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    let active = true;
    apiGet<ClientIpProxies>("/v1/settings/client-ip-proxies")
      .then((res) => {
        if (active && res.data) setView(proxiesView(res.data));
      })
      .catch(() => {
        if (active) setLoadFailed(true);
      });
    return () => {
      active = false;
    };
  }, []);

  async function save() {
    setSaving(true);
    setError("");
    try {
      const res = await api<ClientIpProxies>("/v1/settings/client-ip-proxies", {
        method: "PUT",
        body: JSON.stringify({ cidrs: parseProxyList(text) }),
      });
      if (res.data) setView(proxiesView(res.data));
      setEditing(false);
    } catch (err) {
      if (!(err instanceof ApiError && err.reason === STEP_UP_CANCELLED)) {
        setError(
          err instanceof ApiError ? (err.detail ?? SAVE_FAILED) : SAVE_FAILED,
        );
      }
    } finally {
      setSaving(false);
    }
  }

  return (
    <WidgetShell title="Client address proxies">
      <div className="flex flex-col gap-3">
        <p className="text-sm text-text-secondary">
          Sign-in rate limits and the audit log record each browser's address.
          Behind an ingress or load balancer, only that proxy knows it, so
          k8sCenter believes the address a proxy reports only from the ranges
          listed here.
        </p>
        {loadFailed && <Alert>Could not read the proxy list.</Alert>}
        {view && !editing && (
          <div className="flex items-start justify-between gap-4">
            <div className="text-sm text-text-secondary">
              {view.cidrs.length > 0 ? (
                <p>
                  Trusted proxies:{" "}
                  <span className="font-mono text-text-primary">
                    {view.cidrs.join(", ")}
                  </span>
                </p>
              ) : (
                <p>
                  No proxies listed, so any private address is trusted. Behind a
                  NodePort or LoadBalancer that rewrites the source address, a
                  client can then choose the address recorded for it: list your
                  ingress or load balancer's range.
                </p>
              )}
              {view.preset && (
                <p className="mt-1 text-xs text-text-muted">
                  Set by the deployment (server.clientIPProxyCIDRs), so it is
                  changed there, not here.
                </p>
              )}
            </div>
            {!view.preset && (
              <Button
                type="button"
                variant="secondary"
                onClick={() => {
                  setText(view.cidrs.join("\n"));
                  setError("");
                  setEditing(true);
                }}
              >
                Change proxies
              </Button>
            )}
          </div>
        )}
        {view && editing && (
          <>
            <div className="space-y-1">
              <label
                htmlFor={listId}
                className="block text-sm font-medium text-text-secondary"
              >
                Proxy address ranges
              </label>
              <textarea
                id={listId}
                rows={3}
                value={text}
                onChange={(e) => setText(e.currentTarget.value)}
                className="block w-full rounded-md border border-border-primary bg-surface px-3 py-2 font-mono text-sm text-text-primary shadow-sm transition-colors focus:border-brand focus:outline-none focus:ring-2 focus:ring-brand/50"
              />
              <p className="text-xs text-text-muted">
                CIDR blocks, one per line, such as 10.42.5.0/24. Leave empty to
                trust any private address again.
              </p>
            </div>
            {error && <Alert>{error}</Alert>}
            <div className="flex gap-2">
              <Button
                type="button"
                loading={saving}
                onClick={() => void save()}
              >
                Save proxies
              </Button>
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
            </div>
          </>
        )}
      </div>
    </WidgetShell>
  );
}
