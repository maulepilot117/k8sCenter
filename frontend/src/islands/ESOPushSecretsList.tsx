import { useCallback, useEffect, useRef, useState } from "react";
import { StatusBadge } from "@/components/eso/ESOBadges.tsx";
import { ESONotDetected } from "@/components/eso/ESONotDetected.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Card } from "@/components/ui/Card.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import type { PushSecret } from "@/lib/eso-types.ts";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { useStateRef } from "@/src/lib/use-state-ref.ts";

const NAMESPACE_DEBOUNCE_MS = 300;

export default function ESOPushSecretsList() {
  const isClient = useIsClient();
  const globalNamespace = useSignalValue(selectedNamespace);
  const [items, setItems] = useState<PushSecret[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [namespace, setNamespace, namespaceRef] = useStateRef("");
  const [search, setSearch] = useState("");
  const [detected, setDetected] = useState<boolean | null>(null);
  const [notDetectedReason, setNotDetectedReason] = useState<string>();

  const fetchSeq = useRef(0);
  const debounceHandle = useRef<ReturnType<typeof setTimeout> | null>(null);

  const fetchData = useCallback(async () => {
    const seq = ++fetchSeq.current;
    try {
      const ns = namespaceRef.current.trim() || undefined;
      const res = await esoApi.listPushSecrets(ns);
      if (seq !== fetchSeq.current) return;
      setItems(Array.isArray(res.data) ? res.data : []);
      setError(null);
    } catch {
      if (seq !== fetchSeq.current) return;
      setError("Failed to load PushSecrets");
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
        <PageHeader title="PushSecrets" />
        <ESONotDetected reason={notDetectedReason} />
      </div>
    );
  }

  const byNamespace = filterByNamespace(items, globalNamespace);
  const filtered = byNamespace.filter((p) => {
    if (!search) return true;
    const q = search.toLowerCase();
    return (
      p.name.toLowerCase().includes(q) ||
      p.namespace.toLowerCase().includes(q) ||
      (p.sourceSecretName ?? "").toLowerCase().includes(q)
    );
  });

  return (
    <div>
      <PageHeader
        title="PushSecrets"
        description="PushSecrets push Kubernetes Secrets out to a remote backend (the reverse direction of ExternalSecrets)."
      />

      <div className="mb-4 flex flex-wrap items-center gap-3">
        <label className="block min-w-48 max-w-xs flex-1">
          <span className="sr-only">Search</span>
          <SearchBar
            value={search}
            onInput={setSearch}
            placeholder="Filter by name, source…"
          />
        </label>
        <input
          id="eso-ps-ns"
          type="text"
          className="w-44 rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          placeholder="All namespaces"
          aria-label="Namespace"
          aria-describedby="eso-ps-ns-hint"
          value={namespace}
          onChange={(e) => handleNamespaceChange(e.currentTarget.value)}
        />
        <span id="eso-ps-ns-hint" className="sr-only">
          Filter PushSecrets by namespace; updates after a brief pause.
        </span>
        {!loading && !error && (
          <span className="text-xs tabular-nums text-text-muted">
            {filtered.length} of {byNamespace.length} PushSecrets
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
            { key: "sourceSecret", label: "Source secret", width: "1fr" },
            { key: "stores", label: "Stores", width: "70px", align: "right" },
          ]}
          rows={filtered.map((p) => {
            const href = `/external-secrets/push-secrets/${encodeURIComponent(
              p.namespace,
            )}/${encodeURIComponent(p.name)}`;
            return {
              id: p.uid,
              cells: {
                name: (
                  <a
                    href={href}
                    className="font-mono font-medium text-accent hover:underline"
                    onClick={(e) => e.stopPropagation()}
                  >
                    {p.name}
                  </a>
                ),
                namespace: (
                  <span className="font-mono text-xs text-text-secondary">
                    {p.namespace}
                  </span>
                ),
                status: <StatusBadge status={p.status} />,
                sourceSecret: (
                  <span className="font-mono text-xs text-text-secondary">
                    {p.sourceSecretName ?? "—"}
                  </span>
                ),
                stores: (
                  <span className="tabular-nums text-text-secondary">
                    {(p.storeRefs ?? []).length}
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
              ? "No PushSecrets visible. None exist, or you do not have permission to see them."
              : "No PushSecrets match these filters."}
          </p>
        </Card>
      )}
    </div>
  );
}
