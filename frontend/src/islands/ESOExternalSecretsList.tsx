import { useCallback, useEffect, useRef, useState } from "react";
import { STATUS_LABELS, StatusBadge } from "@/components/eso/ESOBadges.tsx";
import { ESONotDetected } from "@/components/eso/ESONotDetected.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Card } from "@/components/ui/Card.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import type { ExternalSecret } from "@/lib/eso-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import ESOBulkRefreshDialog from "@/src/islands/ESOBulkRefreshDialog.tsx";
import ExternalSecretWizard from "@/src/islands/ExternalSecretWizard.tsx";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { useStateRef } from "@/src/lib/use-state-ref.ts";

const NAMESPACE_DEBOUNCE_MS = 300;

export default function ESOExternalSecretsList({
  status,
}: {
  /** `?status=` from the URL; unknown values are ignored. */
  status?: string;
}) {
  const isClient = useIsClient();
  const globalNamespace = useSignalValue(selectedNamespace);
  const [items, setItems] = useState<ExternalSecret[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [namespace, setNamespace, namespaceRef] = useStateRef("");
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState(
    status && Object.hasOwn(STATUS_LABELS, status) ? status : "",
  );
  const [detected, setDetected] = useState<boolean | null>(null);
  const [notDetectedReason, setNotDetectedReason] = useState<string>();
  const [showRefreshDialog, setShowRefreshDialog] = useState(false);
  const [wizardOpen, setWizardOpen] = useState(false);

  const fetchSeq = useRef(0);
  const debounceHandle = useRef<ReturnType<typeof setTimeout> | null>(null);

  const fetchData = useCallback(async () => {
    const seq = ++fetchSeq.current;
    try {
      const ns = namespaceRef.current.trim() || undefined;
      const res = await esoApi.listExternalSecrets(ns);
      if (seq !== fetchSeq.current) return;
      setItems(Array.isArray(res.data) ? res.data : []);
      setError(null);
    } catch {
      if (seq !== fetchSeq.current) return;
      setError("Failed to load ExternalSecrets");
    }
  }, []);

  useEffect(() => {
    (async () => {
      try {
        const statusRes = await esoApi.status();
        const present = statusRes.data?.detected !== false;
        setDetected(present);
        setNotDetectedReason(statusRes.data?.reason);
        if (present) await fetchData();
      } catch {
        setDetected(true);
        await fetchData();
      } finally {
        setLoading(false);
      }
    })();
    return () => {
      if (debounceHandle.current !== null) {
        clearTimeout(debounceHandle.current);
        debounceHandle.current = null;
      }
    };
  }, [fetchData]);

  useEffect(() => {
    const params = new URLSearchParams(globalThis.location.search);
    if (params.get("action") === "create") setWizardOpen(true);
  }, []);

  function handleNamespaceChange(value: string) {
    setNamespace(value);
    if (debounceHandle.current !== null) clearTimeout(debounceHandle.current);
    debounceHandle.current = setTimeout(() => {
      debounceHandle.current = null;
      fetchData();
    }, NAMESPACE_DEBOUNCE_MS);
  }

  if (!isClient) return null;

  if (!loading && detected === false) {
    return (
      <div>
        <PageHeader title="ExternalSecrets" />
        <ESONotDetected reason={notDetectedReason} />
      </div>
    );
  }

  const byNamespace = filterByNamespace(items, globalNamespace);
  // Remote lists carry drift as "Unknown", so "Drifted" can never match there.
  const driftUnchecked =
    statusFilter === "Drifted" &&
    byNamespace.some((es) => es.lastObservedDriftStatus === "Unknown");
  const filtered = byNamespace.filter((es) => {
    if (statusFilter && es.status !== statusFilter) return false;
    if (!search) return true;
    const q = search.toLowerCase();
    return (
      es.name.toLowerCase().includes(q) ||
      es.namespace.toLowerCase().includes(q) ||
      es.storeRef.name.toLowerCase().includes(q) ||
      (es.targetSecretName ?? "").toLowerCase().includes(q)
    );
  });

  return (
    <div>
      <PageHeader
        title="ExternalSecrets"
        description="ExternalSecrets sync data from a SecretStore into a Kubernetes Secret."
      >
        {namespace.trim() !== "" && (
          <Button
            variant="secondary"
            onClick={() => setShowRefreshDialog(true)}
          >
            Refresh namespace
          </Button>
        )}
        <Button onClick={() => setWizardOpen(true)}>New ExternalSecret</Button>
      </PageHeader>

      {showRefreshDialog && (
        <ESOBulkRefreshDialog
          action="refresh_namespace"
          target={{ namespace: namespace.trim() }}
          onClose={() => setShowRefreshDialog(false)}
        />
      )}

      <div className="mb-4 flex flex-wrap items-center gap-3">
        <label className="block min-w-48 max-w-xs flex-1">
          <span className="sr-only">Search</span>
          <SearchBar
            value={search}
            onInput={setSearch}
            placeholder="Filter by name, store, target…"
          />
        </label>
        <input
          id="eso-es-ns"
          type="text"
          className="w-44 rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          placeholder="All namespaces"
          aria-label="Namespace"
          aria-describedby="eso-es-ns-hint"
          value={namespace}
          onChange={(e) => handleNamespaceChange(e.currentTarget.value)}
        />
        <span id="eso-es-ns-hint" className="sr-only">
          Filter ExternalSecrets by namespace; updates after a brief pause.
        </span>
        <select
          aria-label="Status"
          className="rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          value={statusFilter}
          onChange={(e) => setStatusFilter(e.currentTarget.value)}
        >
          <option value="">All statuses</option>
          {Object.entries(STATUS_LABELS).map(([value, label]) => (
            <option key={value} value={value}>
              {label}
            </option>
          ))}
        </select>
        {!loading && !error && (
          <span className="text-xs tabular-nums text-text-muted">
            {filtered.length} of {byNamespace.length} ExternalSecrets
            {byNamespace.length < items.length && ` (${items.length} total)`}
          </span>
        )}
      </div>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {!loading && error && <Alert>{error}</Alert>}

      {!loading && !error && filtered.length > 0 && (
        <ResourceTable
          columns={[
            { key: "name", label: "Name", width: "1.6fr" },
            { key: "namespace", label: "Namespace", width: "120px" },
            { key: "status", label: "Status", width: "120px" },
            { key: "store", label: "Store", width: "1fr" },
            { key: "targetSecret", label: "Target secret", width: "1fr" },
            { key: "lastSync", label: "Last sync", width: "90px" },
          ]}
          rows={filtered.map((es) => {
            const href = `/external-secrets/external-secrets/${encodeURIComponent(
              es.namespace,
            )}/${encodeURIComponent(es.name)}`;
            return {
              id: es.uid,
              cells: {
                name: (
                  <a
                    href={href}
                    className="font-mono font-medium text-accent hover:underline"
                    onClick={(e) => e.stopPropagation()}
                  >
                    {es.name}
                  </a>
                ),
                namespace: (
                  <span className="font-mono text-xs text-text-secondary">
                    {es.namespace}
                  </span>
                ),
                status: <StatusBadge status={es.status} />,
                store: (
                  <span className="font-mono text-xs text-text-secondary">
                    {es.storeRef.name}
                  </span>
                ),
                targetSecret: (
                  <span className="font-mono text-xs text-text-secondary">
                    {es.targetSecretName ?? "—"}
                  </span>
                ),
                lastSync: (
                  <span
                    className="text-xs tabular-nums text-text-muted"
                    title={es.lastSyncTime}
                  >
                    {es.lastSyncTime ? timeAgo(es.lastSyncTime) : "—"}
                  </span>
                ),
              },
              onClick: () => {
                globalThis.location.href = href;
              },
            };
          })}
        />
      )}

      {!loading && !error && filtered.length === 0 && (
        <Card className="text-center">
          <p className="m-0 text-[13px] text-text-muted">
            {items.length === 0 && !namespace.trim()
              ? "No ExternalSecrets visible. None exist, or you do not have permission to see them."
              : driftUnchecked
                ? "Drift is not checked for this list. Open an ExternalSecret to see its drift."
                : "No ExternalSecrets match these filters."}
          </p>
        </Card>
      )}

      {wizardOpen && (
        <ExternalSecretWizard onClose={() => setWizardOpen(false)} />
      )}
    </div>
  );
}
