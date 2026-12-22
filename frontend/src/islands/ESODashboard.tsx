import { useCallback, useEffect, useState } from "react";
import RadialGauge from "@/components/charts/RadialGauge.tsx";
import {
  ProviderBadge,
  STATUS_LABELS,
  StatusBadge,
} from "@/components/eso/ESOBadges.tsx";
import { ESONotDetected } from "@/components/eso/ESONotDetected.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Card } from "@/components/ui/Card.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import type {
  ESOStatus,
  ExternalSecret,
  SecretStore,
  Status,
} from "@/lib/eso-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const FAILURE_TABLE_LIMIT = 50;

const FAILURE_SEVERITY: Record<Status, number> = {
  SyncFailed: 0,
  Stale: 1,
  Drifted: 2,
  Unknown: 3,
  Refreshing: 4,
  Synced: 5,
};

function SyncHealthRing({ synced, total }: { synced: number; total: number }) {
  return (
    <RadialGauge
      percent={total > 0 ? (synced / total) * 100 : 0}
      size={200}
      thickness={12}
      color="var(--success)"
      label={`${synced} of ${total} synced`}
    >
      <span
        className="font-medium text-text-primary tabular-nums"
        style={{
          fontSize: "32px",
          fontFamily: "var(--font-mono, monospace)",
        }}
      >
        {synced} / {total}
      </span>
      <span className="mt-1 text-xs" style={{ color: "var(--text-muted)" }}>
        synced
      </span>
    </RadialGauge>
  );
}

function StatCard({
  status,
  count,
  color,
  subText,
}: {
  status: Status;
  /** Null when the count could not be read. */
  count: number | null;
  color?: string;
  subText: string;
}) {
  const label = STATUS_LABELS[status];
  const inner = (
    <Card
      glass
      className="h-full flex flex-col"
      aria-label={`${label}: ${count ?? "not checked"}`}
    >
      <span className="text-xs text-text-muted">{label}</span>
      <span
        className="mt-2 font-mono text-2xl font-medium tabular-nums"
        style={{
          color: count && color ? color : "var(--text-primary)",
          lineHeight: 1.1,
        }}
      >
        {count ?? "—"}
      </span>
      <p className="m-0 mt-2 text-xs leading-snug text-text-muted">{subText}</p>
    </Card>
  );
  if (!count) return inner;
  return (
    <a
      href={`/external-secrets/external-secrets?status=${status}`}
      className="block transition-opacity hover:opacity-90"
    >
      {inner}
    </a>
  );
}

function aggregateProviders(stores: SecretStore[]): Array<[string, number]> {
  const counts = new Map<string, number>();
  for (const s of stores) {
    const key = s.provider || "(none)";
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  return [...counts.entries()].sort((a, b) => b[1] - a[1]);
}

function resolveBillingProvider(s: SecretStore): string {
  switch (s.provider) {
    case "aws": {
      const svc = s.providerSpec?.service;
      if (typeof svc === "string" && svc.toLowerCase() === "parameterstore") {
        return "aws-parameter-store-advanced";
      }
      return "aws-secrets-manager";
    }
    case "gcpsm":
      return "gcp-secret-manager";
    case "azurekv":
      return "azure-key-vault";
    default:
      return "";
  }
}

const RATE_CARD_SNAPSHOT_DATE = "2026-04-30";

function ProviderCostCard({ stores }: { stores: SecretStore[] }) {
  const counts = new Map<string, number>();
  for (const s of stores) {
    const key = resolveBillingProvider(s);
    if (!key) continue;
    counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  const billingProviders = [...counts.entries()].sort((a, b) => b[1] - a[1]);

  return (
    <Card glass aria-label="Cost estimate">
      <h2
        className="mb-3"
        style={{
          fontSize: "14px",
          fontWeight: 500,
          color: "var(--text-primary)",
        }}
      >
        Stores with per-request cost
      </h2>
      {billingProviders.length === 0 ? (
        <p style={{ fontSize: "12px", color: "var(--text-muted)" }}>
          None. Self-hosted providers such as Vault and Kubernetes have no
          per-request charge.
        </p>
      ) : (
        <ul className="space-y-2">
          {billingProviders.map(([key, n]) => (
            <li key={key} className="flex items-center justify-between gap-3">
              <span
                style={{
                  fontSize: "12px",
                  fontFamily: "var(--font-mono, monospace)",
                  color: "var(--text-primary)",
                }}
              >
                {key}
              </span>
              <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
                {n} {n === 1 ? "store" : "stores"}
              </span>
            </li>
          ))}
        </ul>
      )}
      {billingProviders.length > 0 && (
        <p className="m-0 mt-3 text-xs leading-snug text-text-muted">
          Each store's page estimates its cost, using list prices from{" "}
          {RATE_CARD_SNAPSHOT_DATE}. Not connected to your billing.
        </p>
      )}
    </Card>
  );
}

export default function ESODashboard() {
  const isClient = useIsClient();
  const ns = useSignalValue(selectedNamespace);
  const [status, setStatus] = useState<ESOStatus | null>(null);
  const [externalSecrets, setExternalSecrets] = useState<ExternalSecret[]>([]);
  const [stores, setStores] = useState<SecretStore[]>([]);
  const [clusterStores, setClusterStores] = useState<SecretStore[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [refreshing, setRefreshing] = useState(false);

  const fetchData = useCallback(async () => {
    try {
      const [statusRes, esRes, storesRes, clusterStoresRes] = await Promise.all(
        [
          esoApi.status(),
          esoApi.listExternalSecrets(),
          esoApi.listStores(),
          esoApi.listClusterStores(),
        ],
      );
      setStatus(statusRes.data);
      setExternalSecrets(Array.isArray(esRes.data) ? esRes.data : []);
      setStores(Array.isArray(storesRes.data) ? storesRes.data : []);
      setClusterStores(
        Array.isArray(clusterStoresRes.data) ? clusterStoresRes.data : [],
      );
      setError(null);
    } catch {
      setError("Failed to load External Secrets data");
    }
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchData().then(() => {
      setLoading(false);
    });
  }, [fetchData]);

  async function handleRefresh() {
    setRefreshing(true);
    await fetchData();
    setRefreshing(false);
  }

  if (!isClient) return null;

  const allExternalSecrets = externalSecrets;
  const items = filterByNamespace(allExternalSecrets, ns);
  const total = items.length;
  const counts = {
    Synced: 0,
    SyncFailed: 0,
    Refreshing: 0,
    Stale: 0,
    Drifted: 0,
    Unknown: 0,
  } satisfies Record<Status, number>;
  for (const it of items) counts[it.status]++;

  // Remote lists carry drift as "Unknown": nothing there was compared, so a
  // zero is not a finding.
  const driftUnchecked =
    counts.Drifted === 0 &&
    items.some((i) => i.lastObservedDriftStatus === "Unknown");

  const filteredStores = filterByNamespace(stores, ns);
  const allStores = [...filteredStores, ...clusterStores];
  const providerCounts = aggregateProviders(allStores);

  const broken = items
    .filter((i) => i.status !== "Synced" && i.status !== "Refreshing")
    .sort((a, b) => {
      const sev = FAILURE_SEVERITY[a.status] - FAILURE_SEVERITY[b.status];
      if (sev !== 0) return sev;
      return `${a.namespace}/${a.name}`.localeCompare(
        `${b.namespace}/${b.name}`,
      );
    });
  const brokenDisplayed = broken.slice(0, FAILURE_TABLE_LIMIT);
  const brokenOverflow = broken.length - brokenDisplayed.length;

  const detected = status?.detected === true;

  return (
    <div>
      <PageHeader
        title="External Secrets"
        description="Whether each ExternalSecret is in sync with its provider, and which are not"
      >
        {!loading && (
          <Button variant="ghost" onClick={handleRefresh} disabled={refreshing}>
            {refreshing ? "Refreshing…" : "Refresh"}
          </Button>
        )}
      </PageHeader>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {error && (
        <p style={{ fontSize: "13px", color: "var(--error)" }} className="py-4">
          {error}
        </p>
      )}

      {!loading && !error && !detected && (
        <ESONotDetected reason={status?.reason} />
      )}

      {!loading && !error && detected && (
        <>
          {/* Hero — sync health ring in a glass card */}
          <Card glass className="mb-6 flex flex-col items-center">
            <SyncHealthRing synced={counts.Synced} total={total} />
            {total === 0 ? (
              <p
                className="mt-3"
                style={{ fontSize: "12px", color: "var(--text-muted)" }}
              >
                {ns !== "all" && ns
                  ? `No ExternalSecrets in namespace "${ns}".`
                  : "No ExternalSecrets visible yet."}
              </p>
            ) : ns !== "all" && ns ? (
              <p
                className="mt-1"
                style={{ fontSize: "12px", color: "var(--text-muted)" }}
              >
                {total} of {allExternalSecrets.length} ExternalSecrets are in{" "}
                {ns}
              </p>
            ) : null}
          </Card>

          {/* Secondary stat cards row */}
          <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4 mb-6">
            <StatCard
              status="SyncFailed"
              count={counts.SyncFailed}
              color="var(--error)"
              subText="The controller could not fetch or write the Secret"
            />
            <StatCard
              status="Stale"
              count={counts.Stale}
              color="var(--warning)"
              subText="Synced once, but not again within its freshness limit"
            />
            <StatCard
              status="Drifted"
              count={driftUnchecked ? null : counts.Drifted}
              color="var(--warning)"
              subText={
                driftUnchecked
                  ? "Not checked for every ExternalSecret here"
                  : "The Secret was edited after the last sync. Can lag by 90 seconds."
              }
            />
            <StatCard
              status="Unknown"
              count={counts.Unknown}
              subText="Not reconciled by the controller yet"
            />
          </div>

          {/* Tertiary row — providers + cost stub */}
          <div className="grid grid-cols-1 lg:grid-cols-2 gap-4 mb-6">
            <Card glass aria-label="Stores by provider">
              <h2
                className="mb-3"
                style={{
                  fontSize: "14px",
                  fontWeight: 500,
                  color: "var(--text-primary)",
                }}
              >
                Stores by provider
              </h2>
              {providerCounts.length === 0 ? (
                <p style={{ fontSize: "12px", color: "var(--text-muted)" }}>
                  No SecretStores or ClusterSecretStores visible.
                </p>
              ) : (
                <ul className="space-y-2">
                  {providerCounts.map(([provider, n]) => (
                    <li
                      key={provider}
                      className="flex items-center justify-between gap-3"
                    >
                      <ProviderBadge provider={provider} />
                      <span
                        style={{
                          fontSize: "12px",
                          fontFamily: "var(--font-mono, monospace)",
                          color: "var(--text-muted)",
                        }}
                      >
                        {n} {n === 1 ? "store" : "stores"}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
            </Card>

            <ProviderCostCard stores={allStores} />
          </div>

          <h2 className="m-0 mb-3 text-base font-medium text-text-primary">
            Needs attention
          </h2>

          {broken.length === 0 ? (
            <Card>
              <p className="m-0 text-center text-[13px] text-text-muted">
                {total === 0
                  ? "There are no ExternalSecrets to check."
                  : driftUnchecked
                    ? "No ExternalSecret has failed or gone stale. Drift could not be checked for all of them."
                    : "No ExternalSecret has failed, gone stale or drifted."}
              </p>
            </Card>
          ) : (
            <>
              <ResourceTable
                chevron={false}
                columns={[
                  { key: "name", label: "Name", width: "1.6fr" },
                  { key: "namespace", label: "Namespace", width: "1fr" },
                  { key: "status", label: "Status", width: "112px" },
                  { key: "reason", label: "Reason", width: "1.6fr" },
                  { key: "lastSync", label: "Last sync", width: "88px" },
                ]}
                rows={brokenDisplayed.map((es) => ({
                  id: es.uid,
                  cells: {
                    name: (
                      <a
                        href={`/external-secrets/external-secrets/${encodeURIComponent(
                          es.namespace,
                        )}/${encodeURIComponent(es.name)}`}
                        className="font-mono text-[13px] hover:underline"
                        style={{ color: "var(--accent)" }}
                      >
                        {es.name}
                      </a>
                    ),
                    namespace: (
                      <span className="text-text-secondary">
                        {es.namespace}
                      </span>
                    ),
                    status: <StatusBadge status={es.status} />,
                    reason: (
                      <span className="text-xs text-text-secondary">
                        {es.readyReason ?? "—"}
                      </span>
                    ),
                    lastSync: (
                      <span
                        className="text-xs tabular-nums text-text-secondary"
                        title={es.lastSyncTime}
                      >
                        {es.lastSyncTime ? timeAgo(es.lastSyncTime) : "Never"}
                      </span>
                    ),
                  },
                }))}
              />
              {brokenOverflow > 0 && (
                <p className="mt-2 text-xs text-text-muted">
                  {brokenOverflow} more in the{" "}
                  <a
                    href="/external-secrets/external-secrets"
                    className="text-brand hover:underline"
                  >
                    full list
                  </a>
                </p>
              )}
            </>
          )}
        </>
      )}
    </div>
  );
}
