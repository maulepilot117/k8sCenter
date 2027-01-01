import { useCallback, useEffect, useRef, useState } from "react";
import { StoreStatusBadge } from "@/components/eso/ESOBadges.tsx";
import { ESONotDetected } from "@/components/eso/ESONotDetected.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Card } from "@/components/ui/Card.tsx";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import type { SecretStore } from "@/lib/eso-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { useStateRef } from "@/src/lib/use-state-ref.ts";
import { wizardIntent } from "@/src/lib/wizard-intent.ts";

const loadSecretStoreWizard = () =>
  import("@/src/islands/SecretStoreWizard.tsx");

const NAMESPACE_DEBOUNCE_MS = 300;

export default function ESOStoresList() {
  const isClient = useIsClient();
  const nsByGlobal = useSignalValue(selectedNamespace);
  const [items, setItems] = useState<SecretStore[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  // The debounced refetch reads the box through the ref, not a captured value.
  const [namespace, setNamespace, namespaceRef] = useStateRef("");
  const [search, setSearch] = useState("");
  const [detected, setDetected] = useState<boolean | null>(null);
  const [notDetectedReason, setNotDetectedReason] = useState<string>();
  const [wizardOpen, setWizardOpen] = useState(false);

  const fetchSeq = useRef(0);
  const debounceHandle = useRef<ReturnType<typeof setTimeout> | null>(null);

  const fetchData = useCallback(async () => {
    const seq = ++fetchSeq.current;
    try {
      const ns = namespaceRef.current.trim() || undefined;
      const res = await esoApi.listStores(ns);
      if (seq !== fetchSeq.current) return;
      setItems(Array.isArray(res.data) ? res.data : []);
      setError(null);
    } catch {
      if (seq !== fetchSeq.current) return;
      setError("Failed to load SecretStores");
    }
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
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
    if (!IS_BROWSER) return;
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
        <PageHeader title="SecretStores" />
        <ESONotDetected reason={notDetectedReason} />
      </div>
    );
  }

  const byNamespace = filterByNamespace(items, nsByGlobal);
  const filtered = byNamespace.filter((s) => {
    if (!search) return true;
    const q = search.toLowerCase();
    return (
      s.name.toLowerCase().includes(q) ||
      (s.namespace ?? "").toLowerCase().includes(q) ||
      (s.provider ?? "").toLowerCase().includes(q)
    );
  });

  return (
    <div>
      <PageHeader
        title="SecretStores"
        description="Namespaced SecretStores describe how ESO talks to a secret backend."
      >
        <Button
          {...wizardIntent(loadSecretStoreWizard)}
          onClick={() => setWizardOpen(true)}
        >
          New SecretStore
        </Button>
      </PageHeader>

      <div className="mb-4 flex flex-wrap items-center gap-3">
        <label className="block min-w-48 max-w-xs flex-1">
          <span className="sr-only">Search</span>
          <SearchBar
            value={search}
            onInput={setSearch}
            placeholder="Filter by name, provider…"
          />
        </label>
        <input
          id="eso-stores-ns"
          type="text"
          className="w-44 rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          placeholder="All namespaces"
          aria-label="Namespace"
          aria-describedby="eso-stores-ns-hint"
          value={namespace}
          onChange={(e) => handleNamespaceChange(e.currentTarget.value)}
        />
        <span id="eso-stores-ns-hint" className="sr-only">
          Filter SecretStores by namespace; updates after a brief pause.
        </span>
        {!loading && !error && (
          <span className="text-xs tabular-nums text-text-muted">
            {filtered.length} of {byNamespace.length} SecretStores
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
            { key: "status", label: "Status", width: "110px" },
            { key: "provider", label: "Provider", width: "1fr" },
          ]}
          rows={filtered.map((s) => {
            const href = `/external-secrets/stores/${encodeURIComponent(
              s.namespace ?? "",
            )}/${encodeURIComponent(s.name)}`;
            return {
              id: s.uid,
              cells: {
                name: (
                  <a
                    href={href}
                    className="font-mono font-medium text-accent hover:underline"
                    onClick={(e) => e.stopPropagation()}
                  >
                    {s.name}
                  </a>
                ),
                namespace: (
                  <span className="font-mono text-xs text-text-secondary">
                    {s.namespace ?? "—"}
                  </span>
                ),
                status: <StoreStatusBadge status={s.status} />,
                provider: (
                  <span className="text-text-secondary">
                    {s.provider || "—"}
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
              ? "No SecretStores visible. None exist, or you do not have permission to see them."
              : "No SecretStores match these filters."}
          </p>
        </Card>
      )}

      {wizardOpen && (
        <DeferredPanel
          label="creation wizard"
          load={loadSecretStoreWizard}
          panelProps={{
            scope: "namespaced" as const,
            onClose: () => setWizardOpen(false),
          }}
          onDismiss={() => setWizardOpen(false)}
        />
      )}
    </div>
  );
}
