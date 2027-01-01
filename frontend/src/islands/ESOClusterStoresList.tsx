import { useEffect, useState } from "react";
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
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { wizardIntent } from "@/src/lib/wizard-intent.ts";

const loadSecretStoreWizard = () =>
  import("@/src/islands/SecretStoreWizard.tsx");

export default function ESOClusterStoresList() {
  const isClient = useIsClient();
  const [items, setItems] = useState<SecretStore[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [detected, setDetected] = useState<boolean | null>(null);
  const [notDetectedReason, setNotDetectedReason] = useState<string>();
  const [wizardOpen, setWizardOpen] = useState(false);

  useEffect(() => {
    if (!IS_BROWSER) return;
    async function fetchData() {
      try {
        const res = await esoApi.listClusterStores();
        setItems(Array.isArray(res.data) ? res.data : []);
        setError(null);
      } catch {
        setError("Failed to load ClusterSecretStores");
      }
    }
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

  useEffect(() => {
    if (!IS_BROWSER) return;
    const params = new URLSearchParams(globalThis.location.search);
    if (params.get("action") === "create") setWizardOpen(true);
  }, []);

  if (!isClient) return null;

  if (!loading && detected === false) {
    return (
      <div>
        <PageHeader title="ClusterSecretStores" />
        <ESONotDetected reason={notDetectedReason} />
      </div>
    );
  }

  const filtered = items.filter((s) => {
    if (!search) return true;
    const q = search.toLowerCase();
    return (
      s.name.toLowerCase().includes(q) ||
      (s.provider ?? "").toLowerCase().includes(q)
    );
  });

  return (
    <div>
      <PageHeader
        title="ClusterSecretStores"
        description="Cluster-scoped SecretStores accessible to ExternalSecrets in any namespace."
      >
        <Button
          {...wizardIntent(loadSecretStoreWizard)}
          onClick={() => setWizardOpen(true)}
        >
          New ClusterSecretStore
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
        {!loading && !error && (
          <span className="text-xs tabular-nums text-text-muted">
            {filtered.length} of {items.length} ClusterSecretStores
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
            { key: "status", label: "Status", width: "110px" },
            { key: "provider", label: "Provider", width: "1fr" },
          ]}
          rows={filtered.map((s) => {
            const href = `/external-secrets/cluster-stores/${encodeURIComponent(s.name)}`;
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
            {items.length === 0
              ? "No ClusterSecretStores visible. None exist, or you do not have permission to see them."
              : "No ClusterSecretStores match these filters."}
          </p>
        </Card>
      )}

      {wizardOpen && (
        <DeferredPanel
          label="creation wizard"
          load={loadSecretStoreWizard}
          panelProps={{
            scope: "cluster" as const,
            onClose: () => setWizardOpen(false),
          }}
          onDismiss={() => setWizardOpen(false)}
        />
      )}
    </div>
  );
}
