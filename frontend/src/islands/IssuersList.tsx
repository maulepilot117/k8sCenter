import { useEffect, useState } from "react";
import { IssuerTypeBadge } from "@/components/ui/CertificateBadges.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { apiGet } from "@/lib/api.ts";
import type { Issuer } from "@/lib/certmanager-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

export default function IssuersList() {
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [issuers, setIssuers] = useState<Issuer[]>([]);
  const isClient = useIsClient();

  useEffect(() => {
    if (!IS_BROWSER) return;

    Promise.all([
      apiGet<Issuer[]>("/v1/certificates/issuers"),
      apiGet<Issuer[]>("/v1/certificates/clusterissuers"),
    ])
      .then(([nsRes, clusterRes]) => {
        const ns = Array.isArray(nsRes.data) ? nsRes.data : [];
        const cl = Array.isArray(clusterRes.data) ? clusterRes.data : [];
        setIssuers([...ns, ...cl]);
      })
      .catch(() => {
        setError("Failed to load issuers");
      })
      .finally(() => {
        setLoading(false);
      });
  }, []);

  if (!isClient) return null;

  return (
    <div>
      <PageHeader
        title="Issuers"
        description="cert-manager Issuers and ClusterIssuers, which sign certificates"
      >
        <a
          href="/security/certificates/issuers/new"
          className="inline-flex items-center rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
        >
          Create Issuer
        </a>
        <a
          href="/security/certificates/cluster-issuers/new"
          className="inline-flex items-center rounded-md bg-brand px-4 py-2 text-sm font-medium hover:bg-brand/90"
          style={{ color: "var(--bg-base)" }}
        >
          Create ClusterIssuer
        </a>
      </PageHeader>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {error && <p className="text-sm text-danger py-4">{error}</p>}

      {!loading && !error && issuers.length > 0 && (
        <ResourceTable
          chevron={false}
          columns={[
            { key: "name", label: "Name", width: "1.4fr" },
            { key: "scope", label: "Scope", width: "104px" },
            { key: "namespace", label: "Namespace", width: "1fr" },
            { key: "type", label: "Type", width: "104px" },
            { key: "status", label: "Status", width: "104px" },
            { key: "details", label: "Details", width: "2fr" },
          ]}
          rows={issuers.map((iss) => {
            // A failing issuer's reason matters more than its server address.
            const details = iss.ready
              ? iss.acmeServer || iss.reason
              : iss.reason || iss.acmeServer;
            return {
              id: iss.uid,
              cells: {
                name: (
                  <span className="font-mono text-[13px] text-text-primary">
                    {iss.name}
                  </span>
                ),
                scope: <span className="text-text-secondary">{iss.scope}</span>,
                namespace: (
                  <span className="text-text-secondary">
                    {iss.namespace || "—"}
                  </span>
                ),
                type: <IssuerTypeBadge type={iss.type} />,
                status: (
                  <StatusBadge
                    label={iss.ready ? "Ready" : "Not ready"}
                    tone={iss.ready ? "ok" : "crit"}
                  />
                ),
                details: (
                  <span
                    className="line-clamp-2 text-xs text-text-secondary"
                    title={details}
                  >
                    {details || "—"}
                  </span>
                ),
              },
            };
          })}
        />
      )}

      {!loading && !error && issuers.length === 0 && (
        <div className="text-center py-12 rounded-lg border border-border-primary bg-elevated">
          <p className="text-text-muted">
            No Issuers or ClusterIssuers found. External issuers, such as
            step-issuer's StepClusterIssuer, are not listed here.
          </p>
        </div>
      )}
    </div>
  );
}
