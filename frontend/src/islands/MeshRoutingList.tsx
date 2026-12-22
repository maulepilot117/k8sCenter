import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { KIND_LABELS, MeshBadge } from "@/components/ui/MeshBadges.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { meshApi } from "@/lib/mesh-api.ts";
import type { RoutingResponse, TrafficRoute } from "@/lib/mesh-types.ts";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const PAGE_SIZE = 100;

/** Warning-level error keys (metric / truncation issues). All other keys
 *  (`pods`, `policies`, per-CRD fetch failures like `istio/VirtualService`)
 *  render as error-level. Mirrors the classification in `MTLSPosture.tsx`. */
const WARN_KEYS = new Set(["prometheus-cross-check", "truncated"]);

const COLUMNS: Column[] = [
  { key: "name", label: "Name", width: "minmax(0, 2fr)" },
  { key: "mesh", label: "Mesh", width: "96px" },
  { key: "kind", label: "Kind" },
  { key: "namespace", label: "Namespace" },
  { key: "hosts", label: "Hosts", width: "minmax(0, 2fr)" },
  { key: "destinations", label: "Destinations", width: "88px", align: "right" },
];

export default function MeshRoutingList() {
  const isClient = useIsClient();
  const globalNs = useSignalValue(selectedNamespace);
  const [routes, setRoutes] = useState<TrafficRoute[]>([]);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [filterMesh, setFilterMesh] = useState<"all" | "istio" | "linkerd">(
    "all",
  );
  const [filterNamespace, setFilterNamespace] = useState("");
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(1);
  const [refreshing, setRefreshing] = useState(false);

  const fetchData = useCallback(async () => {
    try {
      // Namespace filter is applied client-side as a substring match below.
      // Server-side `?namespace=` is exact-match only and would change UX;
      // upgrading to a hybrid (exact -> server, otherwise client) is tracked
      // for Phase D alongside the topology overlay.
      const res = await meshApi.routes();
      const data = res.data as RoutingResponse;
      setRoutes(Array.isArray(data.routes) ? data.routes : []);
      setErrors(data.errors ?? {});
      setError(null);
    } catch {
      setError("Failed to load mesh routing data");
    }
  }, []);

  useEffect(() => {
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

  const filtered = filterByNamespace(routes, globalNs).filter((r) => {
    if (filterMesh !== "all" && r.mesh !== filterMesh) return false;
    if (
      filterNamespace &&
      !(r.namespace ?? "").toLowerCase().includes(filterNamespace.toLowerCase())
    ) {
      return false;
    }
    if (search) {
      const q = search.toLowerCase();
      return (
        r.name.toLowerCase().includes(q) ||
        (r.namespace ?? "").toLowerCase().includes(q) ||
        r.kind.toLowerCase().includes(q)
      );
    }
    return true;
  });

  const totalPages = Math.ceil(filtered.length / PAGE_SIZE) || 1;
  const currentPage = Math.min(page, totalPages);
  const displayed = filtered.slice(
    (currentPage - 1) * PAGE_SIZE,
    currentPage * PAGE_SIZE,
  );

  const istioCount = routes.filter((r) => r.mesh === "istio").length;
  const linkerdCount = routes.filter((r) => r.mesh === "linkerd").length;
  const totalCount = routes.length;

  const errorKeys = Object.keys(errors);

  return (
    <div>
      <div
        style={{
          display: "flex",
          alignItems: "center",
          justifyContent: "space-between",
          marginBottom: "4px",
        }}
      >
        <h1
          style={{
            fontSize: "24px",
            fontWeight: 500,
            color: "var(--text-primary)",
            margin: 0,
          }}
        >
          Mesh routing
        </h1>
        {!loading && (
          <Button
            type="button"
            variant="ghost"
            onClick={handleRefresh}
            disabled={refreshing}
          >
            {refreshing ? "Refreshing..." : "Refresh"}
          </Button>
        )}
      </div>
      <p
        style={{
          fontSize: "13px",
          color: "var(--text-muted)",
          marginTop: "4px",
          marginBottom: "24px",
        }}
      >
        Istio and Linkerd resources that route traffic
      </p>

      {/* Partial-failure banners — non-dismissible. Severity-classified to
          match the plan and `MTLSPosture.tsx`: prometheus-cross-check /
          truncated render as warnings; pods / policies / per-CRD fetch
          failures (`istio/VirtualService`, etc.) render as errors. */}
      {!loading && errorKeys.length > 0 && (
        <div
          style={{
            marginBottom: "16px",
            display: "flex",
            flexDirection: "column",
            gap: "8px",
          }}
        >
          {errorKeys.map((key) => {
            const isWarn = WARN_KEYS.has(key);
            const color = isWarn ? "var(--warning)" : "var(--error)";
            return (
              <div
                key={key}
                style={{
                  borderRadius: "9px",
                  padding: "12px 16px",
                  fontSize: "13px",
                  display: "flex",
                  alignItems: "flex-start",
                  gap: "12px",
                  backgroundColor: `color-mix(in srgb, ${color} 12%, transparent)`,
                  border: `1px solid color-mix(in srgb, ${color} 30%, transparent)`,
                }}
              >
                <span style={{ color, fontWeight: 500, flexShrink: 0 }}>
                  {isWarn ? "Notice" : "Error"}
                </span>
                <span style={{ color: "var(--text-primary)" }}>
                  <span style={{ fontWeight: 500 }}>{key}:</span> {errors[key]}
                </span>
              </div>
            );
          })}
        </div>
      )}

      {/* Summary count strip */}
      {!loading && !error && routes.length > 0 && (
        <div
          style={{
            marginBottom: "16px",
            display: "flex",
            flexWrap: "wrap",
            gap: "12px",
          }}
        >
          <SummaryChip label="Istio" count={istioCount} />
          <SummaryChip label="Linkerd" count={linkerdCount} />
          <SummaryChip label="Total" count={totalCount} />
        </div>
      )}

      {/* Filter row */}
      <div
        style={{
          marginBottom: "16px",
          display: "flex",
          flexWrap: "wrap",
          alignItems: "center",
          gap: "16px",
        }}
      >
        <div style={{ flex: 1, maxWidth: "320px" }}>
          <SearchBar
            value={search}
            onInput={(v) => {
              setSearch(v);
              setPage(1);
            }}
            placeholder="Filter by name, namespace, kind..."
          />
        </div>
        <select
          style={{
            borderRadius: "9px",
            border: "1px solid var(--border-primary)",
            background: "var(--bg-surface)",
            padding: "6px 12px",
            fontSize: "13px",
            color: "var(--text-primary)",
            fontFamily: "inherit",
          }}
          value={filterMesh}
          onChange={(e) => {
            setFilterMesh(e.currentTarget.value as "all" | "istio" | "linkerd");
            setPage(1);
          }}
        >
          <option value="all">All meshes</option>
          <option value="istio">Istio</option>
          <option value="linkerd">Linkerd</option>
        </select>
        <input
          type="text"
          style={{
            borderRadius: "9px",
            border: "1px solid var(--border-primary)",
            background: "var(--bg-surface)",
            padding: "6px 12px",
            fontSize: "13px",
            color: "var(--text-primary)",
            fontFamily: "inherit",
            width: "144px",
          }}
          placeholder="Namespace..."
          value={filterNamespace}
          onChange={(e) => {
            setFilterNamespace(e.currentTarget.value);
            setPage(1);
          }}
        />
        <span style={{ fontSize: "11px", color: "var(--text-muted)" }}>
          {filtered.length} of {totalCount} routes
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
          <Spinner />
        </div>
      )}

      {error && (
        <p
          style={{ fontSize: "13px", color: "var(--error)", padding: "16px 0" }}
        >
          {error}
        </p>
      )}

      {/* Table */}
      {!loading && !error && filtered.length > 0 && (
        <ResourceTable
          columns={COLUMNS}
          rows={displayed.map((r) => {
            const hosts = r.hosts ?? [];
            const href = `/networking/mesh/routing/${encodeURIComponent(r.id)}`;
            return {
              id: r.id,
              onClick: () => {
                globalThis.location.href = href;
              },
              cells: {
                name: (
                  <a
                    href={href}
                    className="font-mono font-medium text-accent hover:underline"
                    onClick={(e) => e.stopPropagation()}
                  >
                    {r.name}
                  </a>
                ),
                mesh: <MeshBadge mesh={r.mesh} />,
                kind: (
                  <span className="text-text-secondary">
                    {KIND_LABELS[r.kind.toLowerCase()] ?? r.kind}
                  </span>
                ),
                namespace: (
                  <span className="font-mono text-xs text-text-secondary">
                    {r.namespace ?? "—"}
                  </span>
                ),
                hosts: (
                  <span
                    className="font-mono text-xs text-text-secondary"
                    title={hosts.join(", ")}
                  >
                    {hosts.length > 2
                      ? `${hosts.slice(0, 2).join(", ")} +${hosts.length - 2} more`
                      : hosts.join(", ") || "—"}
                  </span>
                ),
                destinations: (
                  <span className="font-mono text-xs tabular-nums text-text-secondary">
                    {(r.destinations ?? []).length}
                  </span>
                ),
              },
            };
          })}
        />
      )}

      {/* Pagination */}
      {!loading && !error && filtered.length > PAGE_SIZE && (
        <div
          style={{
            marginTop: "16px",
            display: "flex",
            alignItems: "center",
            justifyContent: "space-between",
          }}
        >
          <p
            style={{
              fontSize: "13px",
              color: "var(--text-muted)",
              fontVariantNumeric: "tabular-nums",
            }}
          >
            {filtered.length} routes &middot; Page {currentPage} of {totalPages}
          </p>
          <div style={{ display: "flex", gap: "8px" }}>
            <Button
              type="button"
              variant="ghost"
              onClick={() => {
                if (currentPage > 1) setPage(currentPage - 1);
              }}
              disabled={currentPage <= 1}
            >
              Previous
            </Button>
            <Button
              type="button"
              variant="ghost"
              onClick={() => {
                if (currentPage < totalPages) setPage(currentPage + 1);
              }}
              disabled={currentPage >= totalPages}
            >
              Next
            </Button>
          </div>
        </div>
      )}

      {/* Empty states */}
      {!loading && !error && filtered.length === 0 && (
        <WidgetShell>
          <div style={{ textAlign: "center", padding: "48px 24px" }}>
            <p style={{ color: "var(--text-muted)", fontSize: "13px" }}>
              {routes.length === 0
                ? errorKeys.length > 0
                  ? "No routing resources could be read"
                  : "No routing resources that you can view"
                : "No routes match these filters"}
            </p>
          </div>
        </WidgetShell>
      )}
    </div>
  );
}

function SummaryChip({ label, count }: { label: string; count: number }) {
  return (
    <span
      style={{
        display: "inline-flex",
        alignItems: "center",
        gap: "6px",
        padding: "6px 12px",
        borderRadius: "9px",
        border: "1px solid var(--border-primary)",
        background: "transparent",
        color: "var(--text-muted)",
        fontSize: "13px",
      }}
    >
      <span
        style={{
          color: "var(--text-primary)",
          fontWeight: 500,
          fontVariantNumeric: "tabular-nums",
        }}
      >
        {count}
      </span>
      {label}
    </span>
  );
}
