import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  ExpiryBadge,
  StatusBadge,
} from "@/components/ui/CertificateBadges.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet } from "@/lib/api.ts";
import type { Certificate } from "@/lib/certmanager-types.ts";
import CertificateWizard from "@/src/islands/CertificateWizard.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

const PAGE_SIZE = 100;

export default function CertificatesList() {
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [certs, setCerts] = useState<Certificate[]>([]);
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(1);
  const [wizardOpen, setWizardOpen] = useState(false);
  const isClient = useIsClient();

  // Check URL param for pre-filter
  const expiringOnly =
    isClient &&
    new URLSearchParams(globalThis.location.search).get("status") ===
      "expiring";

  // Auto-open wizard when navigated with ?action=create (e.g. from CommandPalette)
  useEffect(() => {
    if (!IS_BROWSER) return;
    const params = new URLSearchParams(globalThis.location.search);
    if (params.get("action") === "create") setWizardOpen(true);
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    (async () => {
      try {
        const res = await apiGet<Certificate[]>(
          "/v1/certificates/certificates",
        );
        setCerts(Array.isArray(res.data) ? res.data : []);
        setError(null);
      } catch {
        setError("Failed to load certificates");
      }
      setLoading(false);
    })();
  }, []);

  if (!isClient) return null;

  const filtered = certs.filter((c) => {
    if (expiringOnly && c.status !== "Expiring" && c.status !== "Expired") {
      return false;
    }
    if (search) {
      const q = search.toLowerCase();
      return (
        c.name.toLowerCase().includes(q) ||
        c.namespace.toLowerCase().includes(q) ||
        c.issuerRef.name.toLowerCase().includes(q)
      );
    }
    return true;
  });

  const totalPages = Math.ceil(filtered.length / PAGE_SIZE) || 1;
  const currentPage = Math.min(page, totalPages);
  if (page > totalPages) setPage(totalPages);
  const displayed = filtered.slice(
    (currentPage - 1) * PAGE_SIZE,
    currentPage * PAGE_SIZE,
  );

  return (
    <div>
      <PageHeader
        title="Certificates"
        description={
          expiringOnly
            ? "cert-manager certificates that are expiring or expired"
            : "cert-manager certificates in all namespaces"
        }
      >
        <Button onClick={() => setWizardOpen(true)}>Create certificate</Button>
      </PageHeader>

      {wizardOpen && <CertificateWizard onClose={() => setWizardOpen(false)} />}

      {/* Filters */}
      <div className="mb-4 flex flex-wrap items-center gap-3">
        <div className="max-w-xs flex-1">
          <SearchBar
            value={search}
            onInput={(v) => {
              setSearch(v);
              setPage(1);
            }}
            placeholder="Filter by name, namespace, issuer…"
          />
        </div>
        <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
          {filtered.length} of {certs.length} certificates
        </span>
      </div>

      {loading && (
        <div
          style={{
            display: "flex",
            justifyContent: "center",
            padding: "48px 0",
          }}
        >
          <Spinner className="text-brand" />
        </div>
      )}

      {error && (
        <p
          style={{ fontSize: "13px", color: "var(--error)", padding: "16px 0" }}
        >
          {error}
        </p>
      )}

      {!loading && !error && filtered.length > 0 && (
        <ResourceTable
          chevron={false}
          columns={[
            { key: "name", label: "Name", width: "1.4fr" },
            { key: "namespace", label: "Namespace", width: "1fr" },
            { key: "status", label: "Status", width: "96px" },
            { key: "issuer", label: "Issuer", width: "1fr" },
            { key: "dns", label: "DNS names", width: "1.6fr" },
            { key: "expires", label: "Expires", width: "88px" },
          ]}
          rows={displayed.map((c) => {
            const dns = (c.dnsNames ?? []).join(", ");
            return {
              id: c.uid,
              cells: {
                name: (
                  <a
                    href={`/security/certificates/${c.namespace}/${c.name}`}
                    className="font-mono text-[13px] hover:underline"
                    style={{ color: "var(--accent)" }}
                  >
                    {c.name}
                  </a>
                ),
                namespace: (
                  <span className="text-text-secondary">{c.namespace}</span>
                ),
                status: <StatusBadge status={c.status} />,
                issuer: (
                  <span className="text-text-secondary">
                    {c.issuerRef.name}
                  </span>
                ),
                dns: (
                  <span
                    className="line-clamp-2 text-xs text-text-secondary"
                    title={dns}
                  >
                    {dns || "—"}
                  </span>
                ),
                expires: (
                  <ExpiryBadge
                    daysRemaining={c.daysRemaining}
                    criticalDays={c.criticalThresholdDays}
                  />
                ),
              },
            };
          })}
        />
      )}

      {/* Pagination */}
      {!loading && !error && filtered.length > PAGE_SIZE && (
        <div className="mt-4 flex items-center justify-between">
          <p className="text-sm text-text-muted">
            {filtered.length} certificates &middot; Page {currentPage} of{" "}
            {totalPages}
          </p>
          <div style={{ display: "flex", gap: "8px" }}>
            <Button
              type="button"
              variant="ghost"
              onClick={() => {
                setPage(currentPage - 1);
              }}
              disabled={currentPage <= 1}
            >
              Previous
            </Button>
            <Button
              type="button"
              variant="ghost"
              onClick={() => {
                setPage(currentPage + 1);
              }}
              disabled={currentPage >= totalPages}
            >
              Next
            </Button>
          </div>
        </div>
      )}

      {/* Empty state */}
      {!loading && !error && filtered.length === 0 && (
        <WidgetShell>
          <div style={{ textAlign: "center", padding: "48px 24px" }}>
            <p
              style={{
                color: "var(--text-muted)",
                fontSize: "14px",
                margin: 0,
              }}
            >
              {certs.length === 0
                ? "No certificates yet. They appear here once cert-manager issues them."
                : expiringOnly && !search
                  ? "No certificates are expiring or expired."
                  : "No certificates match your filters."}
            </p>
          </div>
        </WidgetShell>
      )}
    </div>
  );
}
