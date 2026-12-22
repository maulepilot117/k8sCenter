import { useEffect, useState } from "react";
import { StatusBadge } from "@/components/eso/ESOBadges.tsx";
import { ESONotDetected } from "@/components/eso/ESONotDetected.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Card } from "@/components/ui/Card.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import type { ClusterExternalSecret } from "@/lib/eso-types.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

export default function ESOClusterExternalSecretsList() {
  const isClient = useIsClient();
  const [items, setItems] = useState<ClusterExternalSecret[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [detected, setDetected] = useState<boolean | null>(null);
  const [notDetectedReason, setNotDetectedReason] = useState<string>();

  useEffect(() => {
    const fetchData = async () => {
      try {
        const res = await esoApi.listClusterExternalSecrets();
        setItems(Array.isArray(res.data) ? res.data : []);
        setError(null);
      } catch {
        setError("Failed to load ClusterExternalSecrets");
      }
    };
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
  }, []);

  if (!isClient) return null;

  if (!loading && detected === false) {
    return (
      <div>
        <PageHeader title="ClusterExternalSecrets" />
        <ESONotDetected reason={notDetectedReason} />
      </div>
    );
  }

  const filtered = items.filter((ces) => {
    if (!search) return true;
    const q = search.toLowerCase();
    return (
      ces.name.toLowerCase().includes(q) ||
      ces.storeRef.name.toLowerCase().includes(q) ||
      (ces.targetSecretName ?? "").toLowerCase().includes(q)
    );
  });

  return (
    <div>
      <PageHeader
        title="ClusterExternalSecrets"
        description="Cluster-scoped resources that fan out the same Secret to multiple namespaces."
      />

      <div className="mb-4 flex flex-wrap items-center gap-3">
        <label className="block min-w-48 max-w-xs flex-1">
          <span className="sr-only">Search</span>
          <SearchBar
            value={search}
            onInput={setSearch}
            placeholder="Filter by name, store, target…"
          />
        </label>
        {!loading && !error && (
          <span className="text-xs tabular-nums text-text-muted">
            {filtered.length} of {items.length} ClusterExternalSecrets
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
            { key: "status", label: "Status", width: "120px" },
            { key: "store", label: "Store", width: "1fr" },
            { key: "target", label: "Target secret", width: "1fr" },
            {
              key: "provisioned",
              label: "Provisioned",
              width: "90px",
              align: "right",
            },
            { key: "failed", label: "Failed", width: "70px", align: "right" },
          ]}
          rows={filtered.map((ces) => {
            const href = `/external-secrets/cluster-external-secrets/${encodeURIComponent(
              ces.name,
            )}`;
            return {
              id: ces.uid,
              cells: {
                name: (
                  <a
                    href={href}
                    className="font-mono font-medium text-accent hover:underline"
                    onClick={(e) => e.stopPropagation()}
                  >
                    {ces.name}
                  </a>
                ),
                status: <StatusBadge status={ces.status} />,
                store: (
                  <span className="font-mono text-xs text-text-secondary">
                    {ces.storeRef.name}
                  </span>
                ),
                target: (
                  <span className="font-mono text-xs text-text-secondary">
                    {ces.targetSecretName ?? "—"}
                  </span>
                ),
                provisioned: (
                  <span className="tabular-nums text-text-secondary">
                    {(ces.provisionedNamespaces ?? []).length}
                  </span>
                ),
                failed: (
                  <span className="tabular-nums text-text-secondary">
                    {(ces.failedNamespaces ?? []).length}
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
            {items.length === 0
              ? "No ClusterExternalSecrets visible. None exist, or you do not have permission to see them."
              : "No ClusterExternalSecrets match these filters."}
          </p>
        </Card>
      )}
    </div>
  );
}
