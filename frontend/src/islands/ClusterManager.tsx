import { useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import Field from "@/components/ui/form/Field.tsx";
import TextField from "@/components/ui/form/TextField.tsx";
import Toggle from "@/components/ui/form/Toggle.tsx";
import StatusBadge, { type Tone } from "@/components/ui/glass/StatusBadge.tsx";
import type { Column, Row } from "@/components/ui/ResourceTable.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { ApiError, api, apiGet, apiPost } from "@/lib/api.ts";
import { STEP_UP_CANCELLED } from "@/lib/step-up.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import ComplianceIdentityForm, {
  type ComplianceIdentityState,
} from "@/src/islands/ComplianceIdentityForm.tsx";
import LokiBindingForm, {
  type LokiState,
} from "@/src/islands/LokiBindingForm.tsx";
import MetricsBindingForm, {
  type MetricsState,
} from "@/src/islands/MetricsBindingForm.tsx";
import {
  LOCAL_CLUSTER_ID,
  LOCAL_GENERATION,
  selectedCluster,
  switchCluster,
} from "@/src/lib/cluster.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { showToast } from "@/src/lib/toast-store.ts";

interface ClusterInfo {
  id: string;
  name: string;
  displayName: string;
  apiServerUrl: string;
  status: string;
  statusMessage: string;
  k8sVersion: string;
  nodeCount: number;
  isLocal: boolean;
  // F#10 — surface the operator-opted-in insecure TLS state in the cluster
  // list so admins can spot homelab-only registrations at a glance and so
  // any unexpected `true` (e.g. after a CA-less rolling-upgrade backfill)
  // gets noticed before it's used to send bearer tokens over an unverified
  // connection. Optional because older backend versions omit the field.
  allowInsecureTLS?: boolean;
  lastProbedAt?: string;
}

type WizardStep = "list" | "connect";

/** The prober's vocabulary (cluster_prober.go), plus the column default. */
function statusView(status: string): { label: string; tone: Tone } {
  if (status === "connected") return { label: "Connected", tone: "ok" };
  if (status === "unknown") return { label: "Not checked", tone: "neutral" };
  return {
    label: status.charAt(0).toUpperCase() + status.slice(1),
    tone: "crit",
  };
}

/** The prober stores 0 when it could not count, and lists at most 500. */
function nodeText(n: number): string {
  if (!n) return "—";
  return n >= 500 ? "500+" : String(n);
}

/**
 * Cluster management island — list clusters + add cluster wizard.
 */
export default function ClusterManager() {
  const [clusters, setClusters] = useState<ClusterInfo[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [removing, setRemoving] = useState<ClusterInfo | null>(null);
  const [step, setStep] = useState<WizardStep>("list");
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);

  // Wizard form state
  const [name, setName] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [apiServerUrl, setApiServerUrl] = useState("");
  const [token, setToken] = useState("");
  const [caCert, setCaCert] = useState("");
  // F#2 — admin-only opt-in for unverified TLS. Bearer tokens travel over
  // the connection, so default-false. Backend re-validates admin role and
  // rejects registrations missing both CA and this opt-in.
  const [allowInsecureTLS, setAllowInsecureTLS] = useState(false);

  // Per-cluster metrics binding form (one open at a time); the form owns its
  // fields, this island keeps which cluster is open and each cluster's badge.
  const [metricsFor, setMetricsFor] = useState<string | null>(null);
  const [metricsState, setMetricsStates] = useState<
    Record<string, MetricsState>
  >({});
  // Same shape for the optional Loki binding form.
  const [logsFor, setLogsFor] = useState<string | null>(null);
  const [logsState, setLogsStates] = useState<Record<string, LokiState>>({});
  // Same shape for the compliance-history identity form.
  const [identityFor, setIdentityFor] = useState<string | null>(null);
  const [identityState, setIdentityStates] = useState<
    Record<string, ComplianceIdentityState>
  >({});

  // biome-ignore lint/correctness/useExhaustiveDependencies: loads once on mount; `loadClusters` is recreated every render
  useEffect(() => {
    if (!IS_BROWSER) return;
    loadClusters();
  }, []);

  // The binding forms report after their own requests finish, so these merge
  // into the latest map rather than the one from the render that opened them.
  function setMetricsState(id: string, state: MetricsState) {
    setMetricsStates((prev) => ({ ...prev, [id]: state }));
  }

  function setLogsState(id: string, state: LokiState) {
    setLogsStates((prev) => ({ ...prev, [id]: state }));
  }

  function setIdentityState(id: string, state: ComplianceIdentityState) {
    setIdentityStates((prev) => ({ ...prev, [id]: state }));
  }

  function toggleIdentity(id: string) {
    setIdentityFor((cur) => (cur === id ? null : id));
  }

  function toggleMetrics(id: string) {
    setMetricsFor((cur) => (cur === id ? null : id));
  }

  function toggleLogs(id: string) {
    setLogsFor((cur) => (cur === id ? null : id));
  }

  async function loadClusters(quiet = false) {
    // A quiet reload keeps the table, and any open binding form, mounted.
    if (!quiet) setLoading(true);
    try {
      const res = await apiGet<ClusterInfo[]>("/v1/clusters");
      setClusters(Array.isArray(res.data) ? res.data : []);
      setLoadError("");
    } catch (err) {
      setLoadError(
        (err instanceof ApiError && err.detail) ||
          "The cluster list could not be loaded.",
      );
    } finally {
      setLoading(false);
    }
  }

  async function addCluster() {
    setError("");
    setSaving(true);
    try {
      await api("/v1/clusters", {
        method: "POST",
        body: JSON.stringify({
          name,
          displayName,
          apiServerUrl,
          token,
          caCert,
          allowInsecureTLS,
        }),
      });
      // Reset wizard and reload
      setStep("list");
      setName("");
      setDisplayName("");
      setApiServerUrl("");
      setToken("");
      setCaCert("");
      setAllowInsecureTLS(false);
      await loadClusters();
    } catch (err) {
      setError(
        err instanceof Error ? err.message : "Failed to register cluster",
      );
    } finally {
      setSaving(false);
    }
  }

  async function deleteCluster(id: string) {
    setRemoving(null);
    try {
      await api(`/v1/clusters/${id}`, { method: "DELETE" });
      // Deleting the cluster you are currently on must not leave the whole
      // app addressing a cluster the registry no longer knows. Handling it
      // here, at the source, is why the switcher's mount-time reconcile does
      // not need to silently retarget an unknown selection.
      if (selectedCluster.peek() === id) {
        switchCluster(LOCAL_CLUSTER_ID, LOCAL_GENERATION);
      }
      await loadClusters();
    } catch (err) {
      if (err instanceof ApiError && err.reason === STEP_UP_CANCELLED) return;
      showToast(
        (err instanceof ApiError && err.detail) ||
          "The cluster could not be removed.",
        "error",
      );
    }
  }

  if (loading) {
    return (
      <div
        style={{ display: "flex", justifyContent: "center", padding: "48px 0" }}
      >
        <Spinner className="text-accent" />
      </div>
    );
  }

  // Add Cluster Wizard
  if (step === "connect") {
    return (
      <WidgetShell title="Add cluster">
        <div className="flex max-w-2xl flex-col gap-4">
          {error && <ErrorBanner message={error} />}

          <Field label="Cluster name">
            <TextField
              value={name}
              onInput={(v) => {
                setName(v);
              }}
              placeholder="production-us-east"
            />
          </Field>

          <Field label="Display name" hint="Optional human-readable label">
            <TextField
              value={displayName}
              onInput={(v) => {
                setDisplayName(v);
              }}
              placeholder="Production US East"
            />
          </Field>

          <Field label="API Server URL">
            <TextField
              value={apiServerUrl}
              onInput={(v) => {
                setApiServerUrl(v);
              }}
              placeholder="https://k8s-api.example.com:6443"
            />
          </Field>

          <div className="space-y-1">
            <label
              htmlFor="cluster-token"
              className="block text-sm font-medium text-text-secondary"
            >
              Service account token
            </label>
            <textarea
              id="cluster-token"
              value={token}
              onChange={(e) => {
                setToken(e.currentTarget.value);
              }}
              rows={3}
              placeholder="eyJhbGciOiJSUzI1NiIs..."
              className={`${FORM_CONTROL_CLASS} font-mono`}
            />
          </div>

          <div className="space-y-1">
            <label
              htmlFor="cluster-ca"
              className="block text-sm font-medium text-text-secondary"
            >
              CA certificate
            </label>
            <textarea
              id="cluster-ca"
              aria-describedby="cluster-ca-hint"
              value={caCert}
              onChange={(e) => {
                setCaCert(e.currentTarget.value);
              }}
              rows={3}
              placeholder="-----BEGIN CERTIFICATE-----"
              className={`${FORM_CONTROL_CLASS} font-mono`}
            />
            <p id="cluster-ca-hint" className="text-xs text-text-muted">
              Optional when insecure TLS opt-in is enabled below
            </p>
          </div>

          {/* F#2 — admin-only opt-in for unverified TLS. Default-off. */}
          <div
            style={{
              borderRadius: "9px",
              border: "1px solid var(--warning)",
              background: "var(--warning-dim)",
              padding: "12px",
            }}
          >
            <label
              style={{
                display: "flex",
                alignItems: "flex-start",
                gap: "10px",
                cursor: "pointer",
              }}
            >
              <Toggle
                checked={allowInsecureTLS}
                onChange={(v) => {
                  setAllowInsecureTLS(v);
                }}
              />
              <span>
                <span
                  style={{
                    display: "block",
                    fontSize: "13px",
                    fontWeight: 500,
                    color: "var(--text-primary)",
                  }}
                >
                  Allow insecure TLS (self-signed CA, homelab only)
                </span>
                <span
                  style={{
                    display: "block",
                    marginTop: "4px",
                    fontSize: "12px",
                    color: "var(--warning)",
                  }}
                >
                  Bearer tokens will be sent over an unverified TLS connection.
                  Only enable for trusted homelab self-signed certs. Admin role
                  required.
                </span>
              </span>
            </label>
          </div>

          {(!name ||
            !apiServerUrl ||
            !token ||
            (!caCert && !allowInsecureTLS)) && (
            <p className="m-0 text-xs text-text-muted">
              Registering needs a cluster name, API server URL, token, and a CA
              certificate or the insecure TLS opt-in.
            </p>
          )}

          <div style={{ display: "flex", gap: "12px", paddingTop: "4px" }}>
            <Button
              type="button"
              variant="primary"
              loading={saving}
              onClick={addCluster}
              disabled={
                !name ||
                !apiServerUrl ||
                !token ||
                (!caCert && !allowInsecureTLS)
              }
            >
              Register cluster
            </Button>
            <Button
              type="button"
              variant="ghost"
              onClick={() => {
                setStep("list");
              }}
            >
              Cancel
            </Button>
          </div>
        </div>
      </WidgetShell>
    );
  }

  // Cluster List
  const columns: Column[] = [
    { key: "name", label: "Cluster", width: "2fr" },
    { key: "version", label: "Version", width: "120px" },
    { key: "nodes", label: "Nodes", width: "80px", align: "right" },
    { key: "status", label: "Status", width: "140px" },
    { key: "actions", label: "", width: "280px", align: "right" },
  ];

  const rows: Row[] = clusters.map((c) => ({
    id: c.id,
    cells: {
      name: (
        <div>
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
            {c.displayName || c.name}
            {c.isLocal && !/local/i.test(c.displayName || c.name) && (
              <span className="text-xs font-normal text-text-muted">local</span>
            )}
            {c.allowInsecureTLS && !c.isLocal && (
              <span
                style={{
                  borderRadius: "6px",
                  padding: "1px 6px",
                  fontSize: "11px",
                  background: "var(--error-dim)",
                  color: "var(--error)",
                }}
                title="TLS verification disabled — bearer tokens are sent over an unverified connection"
              >
                Insecure TLS
              </span>
            )}
          </div>
          <div
            style={{
              marginTop: "2px",
              fontSize: "12px",
              color: "var(--text-muted)",
            }}
          >
            {c.apiServerUrl || c.id}
            {c.lastProbedAt && (
              <span title={c.lastProbedAt}>
                {` · checked ${timeAgo(c.lastProbedAt)}`}
              </span>
            )}
          </div>
          {!c.isLocal && metricsState[c.id] && (
            <div style={{ marginTop: "4px" }}>
              <StatusBadge
                label={
                  metricsState[c.id] === "configured"
                    ? "Metrics: configured"
                    : "Metrics: not configured"
                }
                tone={metricsState[c.id] === "configured" ? "neutral" : "warn"}
              />
            </div>
          )}
          {!c.isLocal && logsState[c.id] && (
            <div style={{ marginTop: "4px" }}>
              <StatusBadge
                label={
                  logsState[c.id] === "configured"
                    ? "Logs: configured Loki URL"
                    : "Logs: in-cluster Loki"
                }
                tone="neutral"
              />
            </div>
          )}
          {!c.isLocal && identityState[c.id] && (
            <div style={{ marginTop: "4px" }}>
              <StatusBadge
                label={
                  identityState[c.id] === "configured"
                    ? "Compliance history: configured"
                    : "Compliance history: not configured"
                }
                tone={identityState[c.id] === "configured" ? "neutral" : "warn"}
              />
            </div>
          )}
          {!c.isLocal && identityFor === c.id && (
            <ComplianceIdentityForm
              key={c.id}
              clusterId={c.id}
              onIdentity={setIdentityState}
            />
          )}
          {!c.isLocal && metricsFor === c.id && (
            <MetricsBindingForm
              key={c.id}
              clusterId={c.id}
              onBinding={setMetricsState}
            />
          )}
          {!c.isLocal && logsFor === c.id && (
            <LokiBindingForm
              key={c.id}
              clusterId={c.id}
              onBinding={setLogsState}
            />
          )}
          {c.status !== "connected" && c.statusMessage && (
            <div
              style={{
                marginTop: "2px",
                fontSize: "12px",
                color: "var(--error)",
              }}
            >
              {c.statusMessage}
            </div>
          )}
        </div>
      ),
      version: (
        <span
          style={{
            fontSize: "13px",
            color: "var(--text-muted)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {c.k8sVersion || "—"}
        </span>
      ),
      nodes: (
        <span
          style={{
            fontSize: "13px",
            color: "var(--text-primary)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {nodeText(c.nodeCount)}
        </span>
      ),
      status: <StatusBadge {...statusView(c.status)} />,
      actions: !c.isLocal ? (
        <div
          style={{
            display: "flex",
            justifyContent: "flex-end",
            flexWrap: "wrap",
            gap: "8px",
          }}
        >
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={async () => {
              try {
                const res = await apiPost<ClusterInfo>(
                  `/v1/clusters/${c.id}/test`,
                );
                setClusters((prev) =>
                  prev.map((cl) =>
                    cl.id === c.id ? { ...cl, ...res.data } : cl,
                  ),
                );
                showToast(
                  res.data.status === "connected"
                    ? "Connection successful"
                    : "Connection failed",
                  res.data.status === "connected" ? "success" : "error",
                );
              } catch {
                showToast("Test failed", "error");
                // A failed probe still records the new status.
                await loadClusters(true);
              }
            }}
          >
            Test
          </Button>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => toggleMetrics(c.id)}
          >
            Metrics
          </Button>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => toggleLogs(c.id)}
          >
            Logs
          </Button>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => toggleIdentity(c.id)}
          >
            Compliance identity
          </Button>
          <Button
            type="button"
            variant="danger"
            size="sm"
            onClick={() => setRemoving(c)}
          >
            Remove
          </Button>
        </div>
      ) : null,
    },
  }));

  return (
    <div style={{ display: "flex", flexDirection: "column", gap: "16px" }}>
      <div
        style={{
          display: "flex",
          alignItems: "center",
          justifyContent: "space-between",
        }}
      >
        <span style={{ fontSize: "13px", color: "var(--text-muted)" }}>
          {!loadError &&
            `${clusters.length} cluster${clusters.length !== 1 ? "s" : ""} registered`}
        </span>
        <Button
          type="button"
          variant="primary"
          onClick={() => {
            setStep("connect");
          }}
        >
          Add cluster
        </Button>
      </div>

      {loadError && (
        <div className="flex flex-col items-start gap-2">
          <Alert variant="error">{loadError}</Alert>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => void loadClusters()}
          >
            Retry
          </Button>
        </div>
      )}

      {clusters.length === 0 ? (
        !loadError && (
          <div className="rounded-2xl border border-border-primary bg-surface p-12 text-center text-[13px] text-text-muted">
            No clusters registered. Add a cluster to get started.
          </div>
        )
      ) : (
        <ResourceTable columns={columns} rows={rows} chevron={false} />
      )}
      {removing && (
        <ConfirmDialog
          title={`Remove ${removing.displayName || removing.name}?`}
          message="Removes this cluster from k8sCenter, with its stored credentials, metrics and logs bindings, compliance identity and history, and Rubrik mapping. Nothing on the cluster itself is changed."
          confirmLabel="Remove cluster"
          danger
          onConfirm={() => void deleteCluster(removing.id)}
          onCancel={() => setRemoving(null)}
        />
      )}
    </div>
  );
}
