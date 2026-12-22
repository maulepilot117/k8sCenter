import { useCallback, useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Input } from "@/components/ui/Input.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { apiDelete, apiGet, apiPost, apiPut } from "@/lib/api.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { LOCAL_CLUSTER_ID, selectedCluster } from "@/src/lib/cluster.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

interface RuleSummary {
  name: string;
  namespace: string;
  rulesCount: number;
  createdAt: string;
  managedBy: string;
}

/** The backend deletes only rules that carry this managed-by label. */
const MANAGED_BY = "kubecenter";

const DEFAULT_RULE_JSON = JSON.stringify(
  {
    apiVersion: "monitoring.coreos.com/v1",
    kind: "PrometheusRule",
    metadata: {
      name: "kubecenter-example",
    },
    spec: {
      groups: [
        {
          name: "example.rules",
          rules: [
            {
              alert: "HighPodCPU",
              expr: 'sum(rate(container_cpu_usage_seconds_total{container!=""}[5m])) by (pod, namespace) > 0.8',
              for: "5m",
              labels: {
                severity: "warning",
              },
              annotations: {
                summary: "High CPU usage on {{ $labels.pod }}",
                description:
                  "Pod {{ $labels.pod }} in {{ $labels.namespace }} is using > 80% CPU for 5 minutes.",
              },
            },
          ],
        },
      ],
    },
  },
  null,
  2,
);

export default function AlertRulesPage() {
  const [rules, setRules] = useState<RuleSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<string | null>(null); // "new" or "{namespace}/{name}"
  const [editorContent, setEditorContent] = useState("");
  const [editorNamespace, setEditorNamespace] = useState("default");
  const [saving, setSaving] = useState(false);
  const [installed, setInstalled] = useState(true);
  const [deleting, setDeleting] = useState<RuleSummary | null>(null);
  const selected = useSignalValue(selectedCluster);
  // The selection is restored from localStorage, which the server cannot
  // read, so the remote-cluster notice waits for hydration.
  const isClient = useIsClient();

  const fetchRules = useCallback(() => {
    setLoading(true);
    apiGet<RuleSummary[]>("/v1/alerts/rules")
      .then((res) => {
        setRules(res.data ?? []);
        setInstalled(
          (res.metadata as { available?: boolean } | undefined)?.available !==
            false,
        );
        setError(null);
      })
      .catch((err) => {
        setError(err.message ?? "Failed to fetch alert rules");
      })
      .finally(() => {
        setLoading(false);
      });
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchRules();
  }, [fetchRules]);

  function closeEditor() {
    setEditing(null);
    setError(null);
  }

  function handleNew() {
    setError(null);
    setEditing("new");
    setEditorContent(DEFAULT_RULE_JSON);
  }

  function handleEdit(ns: string, name: string) {
    setLoading(true);
    apiGet<Record<string, unknown>>(`/v1/alerts/rules/${ns}/${name}`)
      .then((res) => {
        setEditorContent(JSON.stringify(res.data, null, 2));
        setEditing(`${ns}/${name}`);
        setEditorNamespace(ns);
      })
      .catch((err) => {
        setError(err.message ?? "Failed to fetch rule");
      })
      .finally(() => {
        setLoading(false);
      });
  }

  function handleSave() {
    setSaving(true);
    setError(null);

    let content: Record<string, unknown>;
    try {
      content = JSON.parse(editorContent);
    } catch {
      setError("Invalid JSON content");
      setSaving(false);
      return;
    }

    const isNew = editing === "new";
    const promise = isNew
      ? apiPost("/v1/alerts/rules", {
          namespace: editorNamespace,
          content,
        })
      : apiPut(`/v1/alerts/rules/${editing}`, content);

    promise
      .then(() => {
        setEditing(null);
        fetchRules();
      })
      .catch((err) => {
        setError(err.message ?? "Failed to save rule");
      })
      .finally(() => {
        setSaving(false);
      });
  }

  function handleDelete(ns: string, name: string) {
    setDeleting(null);
    apiDelete(`/v1/alerts/rules/${ns}/${name}`)
      .then(() => fetchRules())
      .catch((err) => {
        setError(err.message ?? "Failed to delete rule");
      });
  }

  if (editing) {
    return (
      <div className="space-y-4">
        <PageHeader
          title={editing === "new" ? "Create alert rule" : `Edit ${editing}`}
          description="A PrometheusRule, as JSON"
        />
        {editing === "new" && (
          <div className="max-w-64">
            <Input
              label="Namespace"
              value={editorNamespace}
              onChange={(e) => setEditorNamespace(e.currentTarget.value)}
            />
          </div>
        )}

        {error && <ErrorBanner message={error} />}

        <textarea
          aria-label="PrometheusRule JSON"
          value={editorContent}
          onChange={(e) => setEditorContent(e.currentTarget.value)}
          spellCheck={false}
          className="h-96 w-full resize-y rounded-lg border border-border-primary bg-surface px-4 py-3 font-mono text-[13px] text-text-primary focus:border-brand focus:outline-none focus:ring-1 focus:ring-brand"
        />

        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={closeEditor}>
            Cancel
          </Button>
          <Button onClick={handleSave} disabled={saving}>
            {saving ? "Saving…" : "Save"}
          </Button>
        </div>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <PageHeader
        title="Alert rules"
        description="PrometheusRule resources, which tell Prometheus when to raise an alert"
      >
        <Button onClick={handleNew} disabled={!installed}>
          Create rule
        </Button>
      </PageHeader>
      {/* The rules listed here are the remote cluster's PrometheusRules, but
          the firing and history feeds always read the local Alertmanager
          (R-8 KTD13). Say so, or a quiet local feed reads as remote rules
          that are not firing. */}
      {isClient && selected !== LOCAL_CLUSTER_ID && (
        <Alert variant="info">
          These are the selected remote cluster's alert rules. Whether they fire
          depends on that cluster running prometheus-operator; the firing alerts
          on the Alerts page come from the local cluster's Alertmanager.
        </Alert>
      )}

      {error && <ErrorBanner message={error} />}

      {loading ? (
        <p className="py-12 text-center text-sm text-text-muted">Loading…</p>
      ) : rules.length > 0 ? (
        <ResourceTable
          chevron={false}
          columns={[
            { key: "name", label: "Name", width: "minmax(0, 2fr)" },
            { key: "namespace", label: "Namespace" },
            { key: "rules", label: "Rules", width: "64px", align: "right" },
            { key: "created", label: "Created", width: "112px" },
            { key: "actions", label: "", width: "144px", align: "right" },
          ]}
          rows={rules.map((rule) => ({
            id: `${rule.namespace}/${rule.name}`,
            cells: {
              name: (
                <span className="font-mono font-medium text-text-primary">
                  {rule.name}
                </span>
              ),
              namespace: (
                <span className="text-text-secondary">{rule.namespace}</span>
              ),
              rules: (
                <span className="font-mono tabular-nums text-text-secondary">
                  {rule.rulesCount}
                </span>
              ),
              created: (
                <span
                  className="text-text-muted"
                  title={new Date(rule.createdAt).toLocaleString()}
                >
                  {timeAgo(rule.createdAt)}
                </span>
              ),
              actions: (
                <span className="inline-flex gap-1">
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => handleEdit(rule.namespace, rule.name)}
                  >
                    Edit
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    disabled={rule.managedBy !== MANAGED_BY}
                    title={
                      rule.managedBy !== MANAGED_BY
                        ? "Only rules created in k8sCenter can be deleted here"
                        : undefined
                    }
                    onClick={() => setDeleting(rule)}
                  >
                    Delete
                  </Button>
                </span>
              ),
            },
          }))}
        />
      ) : (
        !error && (
          <div className="rounded-lg border border-border-primary bg-surface px-5 py-12 text-center">
            <p className="text-sm font-medium text-text-primary">
              {installed
                ? "No alert rules"
                : "Prometheus Operator is not installed on this cluster"}
            </p>
            <p className="mt-1 text-sm text-text-muted">
              {installed
                ? "Create a PrometheusRule to define when an alert is raised."
                : "Alert rules need its PrometheusRule resource type."}
            </p>
          </div>
        )
      )}

      {deleting && (
        <ConfirmDialog
          title="Delete this alert rule?"
          message={
            <>
              This deletes the PrometheusRule{" "}
              <span className="font-medium text-text-primary">
                {deleting.name}
              </span>{" "}
              in {deleting.namespace}. Its alerts stop being raised.
            </>
          }
          confirmLabel="Delete rule"
          danger
          onConfirm={() => handleDelete(deleting.namespace, deleting.name)}
          onCancel={() => setDeleting(null)}
        />
      )}
    </div>
  );
}
