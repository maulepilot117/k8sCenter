import { useEffect, useState } from "react";
import { StatusBadge } from "@/components/eso/ESOBadges.tsx";
import { Field } from "@/components/ui/Field.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import { type EvidenceTabKey, evidenceTabsFor } from "@/lib/eso-evidence.ts";
import type { ClusterExternalSecret } from "@/lib/eso-types.ts";
import ESOEvidencePanel from "@/src/islands/ESOEvidencePanel.tsx";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface Props {
  name: string;
}

type TabKey = "overview" | EvidenceTabKey | "chain";

// History is replaced by "Generated ExternalSecrets": a CES has no collector
// of its own, so it links to each child's history instead of claiming the
// children's attempts as its own (D5, R12).
const TABS: Array<{ key: TabKey; label: string }> = [
  { key: "overview", label: "Overview" },
  ...evidenceTabsFor("clusterexternalsecrets"),
  { key: "chain", label: "Chain" },
];

function isEvidenceTab(tab: TabKey): tab is EvidenceTabKey {
  return tab !== "overview" && tab !== "chain";
}

const EM_DASH = "—";

// Field breaks anywhere; prose should break between words.
const PROSE = "[overflow-wrap:anywhere] [word-break:normal]";

function storeHref(kind: string, name: string): string {
  if (kind === "ClusterSecretStore") {
    return `/external-secrets/cluster-stores/${encodeURIComponent(name)}`;
  }
  // Namespaced store referenced from a cluster-scoped resource — link to
  // the list view since we don't know the namespace at this point.
  return "/external-secrets/stores";
}

export default function ESOClusterExternalSecretDetail({ name }: Props) {
  const isClient = useIsClient();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [data, setData] = useState<ClusterExternalSecret | null>(null);
  const [activeTab, setActiveTab] = useState<TabKey>("overview");
  // The last evidence tab opened; the panel stays mounted once opened.
  const [evidenceTab, setEvidenceTab] = useState<EvidenceTabKey | null>(null);

  useEffect(() => {
    let cancelled = false;
    (async () => {
      setLoading(true);
      setError(null);
      try {
        const res = await esoApi.getClusterExternalSecret(name);
        if (!cancelled) setData(res.data ?? null);
      } catch {
        if (!cancelled) setError("Failed to load ClusterExternalSecret");
      } finally {
        if (!cancelled) setLoading(false);
      }
    })();
    return () => {
      cancelled = true;
    };
  }, [name]);

  if (!isClient) return null;

  if (loading) {
    return (
      <div className="flex justify-center py-12">
        <Spinner className="text-brand" />
      </div>
    );
  }

  if (error) {
    return <p className="text-sm text-danger">{error}</p>;
  }

  if (!data) return null;

  const ces = data;
  const showMessage =
    ces.status === "SyncFailed" ||
    (ces.readyMessage && ces.readyMessage.length > 0);

  return (
    <div className="space-y-6">
      <PageHeader
        title={ces.name}
        badge={<StatusBadge status={ces.status} />}
      />

      {/* Tab strip */}
      <div role="tablist" className="flex gap-1 border-b border-border-primary">
        {TABS.map(({ key, label }) => {
          const active = activeTab === key;
          return (
            <button
              key={key}
              type="button"
              role="tab"
              aria-selected={active}
              onClick={() => {
                setActiveTab(key);
                if (isEvidenceTab(key)) setEvidenceTab(key);
              }}
              className={`px-3 py-2 text-sm border-b-2 -mb-px transition-colors ${
                active
                  ? "border-brand text-text-primary"
                  : "border-transparent text-text-muted hover:text-text-primary"
              }`}
            >
              {label}
            </button>
          );
        })}
      </div>

      {activeTab === "overview" && (
        <div role="tabpanel" className="space-y-4">
          <div className="rounded-lg border border-border-primary bg-elevated p-5">
            <h2 className="mb-4 text-sm font-medium text-text-primary">
              Details
            </h2>
            <dl className="grid grid-cols-1 gap-x-8 gap-y-3 sm:grid-cols-2">
              <Field label="Scope" value={"Cluster"} />
              <Field
                label="Store"
                value={
                  ces.storeRef.name ? (
                    <a
                      href={storeHref(ces.storeRef.kind, ces.storeRef.name)}
                      className="text-brand hover:underline"
                    >
                      {ces.storeRef.kind}/{ces.storeRef.name}
                    </a>
                  ) : (
                    EM_DASH
                  )
                }
              />
              <Field
                label="Target secret"
                value={ces.targetSecretName || EM_DASH}
              />
              <Field
                label="Refresh interval"
                value={ces.refreshInterval || EM_DASH}
              />
              <Field
                label="ExternalSecret base name"
                value={ces.externalSecretBaseName || EM_DASH}
              />
              {ces.readyReason && (
                <div className="sm:col-span-2">
                  <Field
                    label="Ready reason"
                    value={<span className={PROSE}>{ces.readyReason}</span>}
                  />
                </div>
              )}
              {showMessage && (
                <div className="sm:col-span-2">
                  <Field
                    label="Message"
                    value={
                      <span className={PROSE}>
                        {ces.readyMessage || EM_DASH}
                      </span>
                    }
                  />
                </div>
              )}
              <div className="sm:col-span-2">
                <Field label="UID" mono value={ces.uid || EM_DASH} />
              </div>
            </dl>
          </div>

          {/* Namespace selectors */}
          <div className="rounded-lg border border-border-primary bg-elevated p-5">
            <h2 className="text-sm font-medium text-text-primary mb-3">
              Namespace selectors
            </h2>
            {ces.namespaceSelectors && ces.namespaceSelectors.length > 0 ? (
              <div className="flex flex-wrap gap-1.5">
                {ces.namespaceSelectors.map((s) => (
                  <span
                    key={s}
                    className="inline-flex items-center px-2 py-0.5 rounded text-xs font-mono text-text-primary bg-base border border-border-subtle"
                  >
                    {s}
                  </span>
                ))}
              </div>
            ) : (
              <p className="text-sm text-text-muted">
                {ces.namespaces?.length
                  ? "No selectors set. Using the static namespace list."
                  : "No selectors or namespaces set."}
              </p>
            )}
            {ces.namespaces && ces.namespaces.length > 0 && (
              <div className="mt-4">
                <h3 className="text-xs font-medium text-text-muted mb-2">
                  Static namespace list
                </h3>
                <ul className="text-sm text-text-primary list-disc list-inside space-y-0.5">
                  {ces.namespaces.map((ns) => (
                    <li key={ns}>{ns}</li>
                  ))}
                </ul>
              </div>
            )}
          </div>

          {/* Provisioned / failed namespaces */}
          <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
            <div className="rounded-lg border border-border-primary bg-elevated p-5">
              <h2 className="text-sm font-medium text-text-primary mb-3">
                Provisioned namespaces (
                {(ces.provisionedNamespaces ?? []).length})
              </h2>
              {ces.provisionedNamespaces &&
              ces.provisionedNamespaces.length > 0 ? (
                <ul className="text-sm text-text-primary list-disc list-inside space-y-0.5">
                  {ces.provisionedNamespaces.map((ns) => (
                    <li key={ns}>{ns}</li>
                  ))}
                </ul>
              ) : (
                <p className="text-sm text-text-muted">None.</p>
              )}
            </div>
            <div className="rounded-lg border border-border-primary bg-elevated p-5">
              <h2 className="text-sm font-medium text-text-primary mb-3">
                Failed namespaces ({(ces.failedNamespaces ?? []).length})
              </h2>
              {ces.failedNamespaces && ces.failedNamespaces.length > 0 ? (
                <ul className="text-sm text-danger list-disc list-inside space-y-0.5">
                  {ces.failedNamespaces.map((ns) => (
                    <li key={ns}>{ns}</li>
                  ))}
                </ul>
              ) : (
                <p className="text-sm text-text-muted">None.</p>
              )}
            </div>
          </div>
        </div>
      )}

      {evidenceTab && (
        <div hidden={!isEvidenceTab(activeTab)}>
          <ESOEvidencePanel
            kind="clusterexternalsecrets"
            namespace={null}
            name={name}
            uid={ces.uid}
            activeTab={evidenceTab}
            clusterExternalSecret={ces}
          />
        </div>
      )}

      {activeTab === "chain" && (
        <div
          role="tabpanel"
          className="rounded-lg border border-border-primary bg-elevated p-5 text-sm text-text-muted"
        >
          The chain view is not available for ClusterExternalSecrets.
        </div>
      )}
    </div>
  );
}
