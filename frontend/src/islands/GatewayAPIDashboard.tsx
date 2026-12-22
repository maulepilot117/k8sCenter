import { type ReactNode, useCallback, useEffect, useState } from "react";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { SourceCoverageNotice } from "@/components/ui/SourceCoverageNotice.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet } from "@/lib/api.ts";
import {
  GATEWAY_KIND_LABELS,
  type GatewayAPIStatus,
  type GatewayAPISummary,
  type GatewayClassSummary,
  type GatewayListData,
  type GatewayResourceKind,
  type GatewaySummary,
  type HTTPRouteSummary,
  type KindSummary,
} from "@/lib/gateway-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const SUMMARY_KEYS: Record<
  GatewayResourceKind,
  Exclude<keyof GatewayAPISummary, "coverage">
> = {
  gatewayclasses: "gatewayClasses",
  gateways: "gateways",
  httproutes: "httpRoutes",
  grpcroutes: "grpcRoutes",
  tcproutes: "tcpRoutes",
  tlsroutes: "tlsRoutes",
  udproutes: "udpRoutes",
};

function formatAge(ageStr: string): string {
  if (!ageStr) return "—";
  const date = new Date(ageStr);
  if (Number.isNaN(date.getTime())) {
    // Already a relative string like "2d" from the backend
    return ageStr;
  }
  const now = Date.now();
  const diffMs = now - date.getTime();
  if (diffMs < 0) return "0s";
  const seconds = Math.floor(diffMs / 1000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return `${hours}h`;
  const days = Math.floor(hours / 24);
  return `${days}d`;
}

/** An object whose controller has not reported yet is unknown, not failed. */
function GatewayStatusBadge({
  conditions,
}: {
  conditions?: { type: string; status: string }[];
}) {
  const reported = (conditions ?? []).filter(
    (c) => c.type === "Accepted" || c.type === "Programmed",
  );
  if (reported.some((c) => c.status === "False")) {
    return <StatusBadge label="Not ready" tone="crit" />;
  }
  return reported.length > 0 && reported.every((c) => c.status === "True") ? (
    <StatusBadge label="Accepted" tone="ok" />
  ) : (
    <StatusBadge label="Not reported" tone="neutral" />
  );
}

export default function GatewayAPIDashboard() {
  const isClient = useIsClient();
  const namespace = useSignalValue(selectedNamespace);
  const [status, setStatus] = useState<GatewayAPIStatus | null>(null);
  const [summary, setSummary] = useState<GatewayAPISummary | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [activeKind, setActiveKind] = useState<GatewayResourceKind | null>(
    null,
  );
  const [listData, setListData] = useState<GatewayListData | null>(null);
  const [listLoading, setListLoading] = useState(false);
  const [listError, setListError] = useState("");
  const [search, setSearch] = useState("");

  const fetchList = useCallback(async (kind: GatewayResourceKind) => {
    setListLoading(true);
    setListError("");
    try {
      let endpoint: string;
      switch (kind) {
        case "gatewayclasses":
          endpoint = "/v1/gateway/gatewayclasses";
          break;
        case "gateways":
          endpoint = "/v1/gateway/gateways";
          break;
        case "httproutes":
          endpoint = "/v1/gateway/httproutes";
          break;
        default:
          endpoint = `/v1/gateway/routes?kind=${kind}`;
          break;
      }
      const res = await apiGet<unknown[]>(endpoint);
      const items = Array.isArray(res.data) ? res.data : [];
      // The Fresh original suppressed this with a deno-lint-ignore
      // directive Biome cannot read. The cast is carried over verbatim
      // under the parity mandate; the suppression below must stay on the
      // line directly above the diagnostic for Biome to honour it.
      // biome-ignore lint/suspicious/noExplicitAny: ported verbatim from Fresh
      setListData({ kind, items } as any);
    } catch {
      // An empty list here would read as "none exist"; a remote cluster
      // that could not list this kind must say so instead (R-8 R8).
      setListData(null);
      setListError(`Failed to load ${GATEWAY_KIND_LABELS[kind]}`);
    }
    setListLoading(false);
  }, []);

  function handleCardClick(kind: GatewayResourceKind) {
    setActiveKind(kind);
    setSearch("");
    fetchList(kind);
  }

  // Initial load
  useEffect(() => {
    if (!IS_BROWSER) return;
    const params = new URLSearchParams(globalThis.location.search);
    const kindParam = params.get("kind") as GatewayResourceKind | null;

    Promise.all([
      apiGet<GatewayAPIStatus>("/v1/gateway/status"),
      apiGet<GatewayAPISummary>("/v1/gateway/summary"),
    ])
      .then(([statusRes, summaryRes]) => {
        const loadedStatus = statusRes.data ?? null;
        setStatus(loadedStatus);
        setSummary(summaryRes.data ?? null);

        if (
          kindParam &&
          loadedStatus?.available &&
          Object.keys(GATEWAY_KIND_LABELS).includes(kindParam)
        ) {
          setActiveKind(kindParam);
          fetchList(kindParam);
        }
        setLoading(false);
      })
      .catch(() => {
        setError("Failed to load Gateway API status");
        setLoading(false);
      });
  }, [fetchList]);

  // URL state sync. Declared after the initial load on purpose: effects run
  // in order, and this one clears `?kind=` while no kind is active, so it
  // must run after the initial load has read the deep-linked kind.
  useEffect(() => {
    if (!IS_BROWSER) return;
    if (activeKind) {
      const url = new URL(globalThis.location.href);
      url.searchParams.set("kind", activeKind);
      globalThis.history.replaceState(null, "", url.toString());
    } else {
      const url = new URL(globalThis.location.href);
      url.searchParams.delete("kind");
      globalThis.history.replaceState(null, "", url.toString());
    }
  }, [activeKind]);

  if (!isClient) return null;

  if (loading) {
    return (
      <div
        style={{ display: "flex", justifyContent: "center", padding: "48px 0" }}
      >
        <Spinner />
      </div>
    );
  }

  if (error) {
    return (
      <p style={{ fontSize: "14px", color: "var(--error)", padding: "16px 0" }}>
        {error}
      </p>
    );
  }

  if (!status?.available) {
    return (
      <WidgetShell style={{ textAlign: "center" }}>
        <h3
          style={{
            fontSize: "18px",
            fontWeight: 500,
            color: "var(--text-primary)",
            margin: "0 0 8px 0",
          }}
        >
          Gateway API not detected
        </h3>
        <p style={{ fontSize: "13px", color: "var(--text-muted)", margin: 0 }}>
          No Gateway API CRDs found in this cluster. Install Gateway API to
          manage Gateways, HTTPRoutes, and other resources.
        </p>
      </WidgetShell>
    );
  }

  // List mode
  if (activeKind) {
    return (
      <div>
        <button
          type="button"
          onClick={() => {
            setActiveKind(null);
            setListData(null);
            setListError("");
            setSearch("");
          }}
          style={{
            display: "inline-flex",
            alignItems: "center",
            gap: "4px",
            marginBottom: "16px",
            fontSize: "14px",
            color: "var(--text-muted)",
            background: "transparent",
            border: "none",
            cursor: "pointer",
            padding: 0,
            transition: "color 0.15s",
          }}
          onMouseEnter={(e) => {
            (e.currentTarget as HTMLButtonElement).style.color =
              "var(--text-primary)";
          }}
          onMouseLeave={(e) => {
            (e.currentTarget as HTMLButtonElement).style.color =
              "var(--text-muted)";
          }}
        >
          <svg
            style={{ width: "16px", height: "16px" }}
            viewBox="0 0 20 20"
            fill="currentColor"
          >
            <path
              fillRule="evenodd"
              d="M17 10a.75.75 0 01-.75.75H5.612l4.158 3.96a.75.75 0 11-1.04 1.08l-5.5-5.25a.75.75 0 010-1.08l5.5-5.25a.75.75 0 111.04 1.08L5.612 9.25H16.25A.75.75 0 0117 10z"
              clipRule="evenodd"
            />
          </svg>
          Back to overview
        </button>

        <h2
          style={{
            fontSize: "20px",
            fontWeight: 500,
            color: "var(--text-primary)",
            margin: "0 0 16px 0",
          }}
        >
          {GATEWAY_KIND_LABELS[activeKind]}
        </h2>

        <div
          style={{
            display: "flex",
            flexWrap: "wrap",
            alignItems: "center",
            gap: "16px",
            marginBottom: "16px",
          }}
        >
          <div style={{ flex: 1, maxWidth: "320px" }}>
            <SearchBar
              value={search}
              onInput={setSearch}
              placeholder="Filter by name or namespace..."
            />
          </div>
          {listData &&
            (() => {
              const ns = namespace;
              const totalItems = listData.items.length;
              const visibleCount =
                activeKind === "gatewayclasses"
                  ? totalItems
                  : filterByNamespace(
                      listData.items as { namespace?: string }[],
                      ns,
                    ).length;
              return (
                <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
                  {ns !== "all"
                    ? `${visibleCount} of ${totalItems} total`
                    : `${totalItems} total`}
                </span>
              );
            })()}
        </div>

        {listLoading && (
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

        {!listLoading && listError && (
          <p
            style={{
              fontSize: "14px",
              color: "var(--error)",
              padding: "16px 0",
            }}
          >
            {listError}
          </p>
        )}

        {!listLoading &&
          listData &&
          renderTable(activeKind, listData, search, namespace)}
      </div>
    );
  }

  // Overview mode
  const installedKinds = (status.installedKinds ?? []) as string[];
  const allKinds = Object.keys(GATEWAY_KIND_LABELS) as GatewayResourceKind[];
  const visibleKinds = allKinds.filter((k) => installedKinds.includes(k));

  if (visibleKinds.length === 0) {
    return (
      <WidgetShell style={{ textAlign: "center" }}>
        <h3
          style={{
            fontSize: "18px",
            fontWeight: 500,
            color: "var(--text-primary)",
            margin: "0 0 8px 0",
          }}
        >
          No Gateway API resources
        </h3>
        <p style={{ fontSize: "13px", color: "var(--text-muted)", margin: 0 }}>
          Gateway API CRDs are installed but no resource kinds were detected.
        </p>
      </WidgetShell>
    );
  }

  return (
    <>
      {/* A remote summary that could not list a kind still counts the
          rest; name the missing kind so its count is not read as zero. */}
      <SourceCoverageNotice
        coverage={summary?.coverage}
        labels={GATEWAY_KIND_LABELS}
      />
      <div
        style={{
          display: "grid",
          gridTemplateColumns: "repeat(auto-fill, minmax(200px, 1fr))",
          gap: "16px",
        }}
      >
        {visibleKinds.map((kind) => {
          const kindSummary: KindSummary = summary
            ? summary[SUMMARY_KEYS[kind]]
            : { total: 0, healthy: 0, degraded: 0 };
          return (
            <button
              type="button"
              key={kind}
              onClick={() => handleCardClick(kind)}
              style={{
                background: "transparent",
                border: "none",
                cursor: "pointer",
                width: "100%",
                padding: 0,
              }}
            >
              <WidgetShell
                title={GATEWAY_KIND_LABELS[kind]}
                style={{ textAlign: "left" }}
              >
                <div
                  style={{
                    fontSize: "24px",
                    fontWeight: 500,
                    color: "var(--text-primary)",
                    fontVariantNumeric: "tabular-nums",
                    fontFamily: "var(--font-mono)",
                    lineHeight: "32px",
                  }}
                >
                  {kindSummary.total}
                </div>
                <div
                  style={{
                    marginTop: "6px",
                    fontSize: "12px",
                    display: "flex",
                    gap: "8px",
                    flexWrap: "wrap",
                  }}
                >
                  {kindSummary.healthy > 0 && (
                    <span style={{ color: "var(--text-muted)" }}>
                      {kindSummary.healthy} healthy
                    </span>
                  )}
                  {kindSummary.degraded > 0 && (
                    <span style={{ color: "var(--error)" }}>
                      {kindSummary.degraded} degraded
                    </span>
                  )}
                  {kindSummary.healthy + kindSummary.degraded > 0 &&
                    kindSummary.total >
                      kindSummary.healthy + kindSummary.degraded && (
                      <span style={{ color: "var(--text-muted)" }}>
                        {kindSummary.total -
                          kindSummary.healthy -
                          kindSummary.degraded}{" "}
                        not reported
                      </span>
                    )}
                  {/* Every card keeps a status line, so a kind with nothing
                      to report ("None") lines up with its neighbours. */}
                  {kindSummary.healthy === 0 && kindSummary.degraded === 0 && (
                    <span style={{ color: "var(--text-muted)" }}>
                      {kindSummary.total > 0
                        ? `${kindSummary.total} total`
                        : "None"}
                    </span>
                  )}
                </div>
              </WidgetShell>
            </button>
          );
        })}
      </div>
    </>
  );
}

function filterBySearch<T extends { name: string; namespace?: string }>(
  items: T[],
  query: string,
): T[] {
  if (!query) return items;
  const q = query.toLowerCase();
  return items.filter(
    (item) =>
      item.name.toLowerCase().includes(q) ||
      item.namespace?.toLowerCase().includes(q),
  );
}

function getDetailHref(
  kind: GatewayResourceKind,
  item: { name: string; namespace?: string },
): string {
  switch (kind) {
    case "gatewayclasses":
      return `/networking/gateway-api/gatewayclasses/${item.name}`;
    case "gateways":
      return `/networking/gateway-api/gateways/${item.namespace}/${item.name}`;
    case "httproutes":
      return `/networking/gateway-api/httproutes/${item.namespace}/${item.name}`;
    default:
      return `/networking/gateway-api/${kind}/${item.namespace}/${item.name}`;
  }
}

const NAME: Column = { key: "name", label: "Name", width: "minmax(0, 2fr)" };
const NAMESPACE: Column = { key: "namespace", label: "Namespace" };
const STATUS: Column = { key: "status", label: "Status" };
const AGE: Column = { key: "age", label: "Age", width: "64px", align: "right" };
const numeric = (key: string, label: string): Column => ({
  key,
  label,
  width: "80px",
  align: "right",
});

const COLUMNS: Partial<Record<GatewayResourceKind, Column[]>> = {
  gatewayclasses: [
    NAME,
    { key: "controller", label: "Controller", width: "minmax(0, 2fr)" },
    { key: "description", label: "Description", width: "minmax(0, 2fr)" },
    STATUS,
    AGE,
  ],
  gateways: [
    NAME,
    NAMESPACE,
    { key: "class", label: "Class" },
    numeric("listeners", "Listeners"),
    { key: "addresses", label: "Addresses" },
    STATUS,
    AGE,
  ],
  httproutes: [
    NAME,
    NAMESPACE,
    { key: "hostnames", label: "Hostnames", width: "minmax(0, 2fr)" },
    numeric("parents", "Parents"),
    numeric("backends", "Backends"),
    STATUS,
    AGE,
  ],
};
/** gRPC, TCP, TLS and UDP routes share one summary shape. */
const ROUTE_COLUMNS: Column[] = [
  NAME,
  NAMESPACE,
  numeric("parents", "Parents"),
  STATUS,
  AGE,
];

/** Any kind's summary: the columns decide which fields a row shows. */
type GatewayListItem = { name: string; namespace?: string } & Partial<
  Omit<GatewayClassSummary, "name"> &
    Omit<GatewaySummary, "name" | "namespace"> &
    Omit<HTTPRouteSummary, "name" | "namespace">
>;

function text(value: ReactNode, mono = false) {
  return (
    <span
      style={{
        color: "var(--text-secondary)",
        ...(mono && { fontFamily: "var(--font-mono)", fontSize: "12px" }),
      }}
    >
      {value}
    </span>
  );
}

function renderTable(
  kind: GatewayResourceKind,
  data: GatewayListData,
  query: string,
  ns: string,
) {
  // Every kind but GatewayClass is namespaced.
  const all = data.items as GatewayListItem[];
  const items = filterBySearch(
    kind === "gatewayclasses" ? all : filterByNamespace(all, ns),
    query,
  );
  if (items.length === 0) {
    return (
      <WidgetShell style={{ textAlign: "center" }}>
        <p
          style={{
            margin: 0,
            padding: "24px 0",
            fontSize: "13px",
            color: "var(--text-muted)",
          }}
        >
          {data.items.length === 0
            ? `No ${GATEWAY_KIND_LABELS[kind]} that you can view`
            : `No ${GATEWAY_KIND_LABELS[kind]} match`}
        </p>
      </WidgetShell>
    );
  }
  return (
    <ResourceTable
      columns={COLUMNS[kind] ?? ROUTE_COLUMNS}
      rows={items.map((item) => {
        const href = getDetailHref(kind, item);
        return {
          id: `${item.namespace ?? ""}/${item.name}`,
          onClick: () => {
            globalThis.location.href = href;
          },
          cells: {
            name: (
              <a
                href={href}
                className="hover:underline"
                style={{
                  color: "var(--accent)",
                  fontWeight: 500,
                  fontFamily: "var(--font-mono)",
                }}
                onClick={(e) => e.stopPropagation()}
              >
                {item.name}
              </a>
            ),
            namespace: text(item.namespace, true),
            controller: text(item.controllerName, true),
            description: text(item.description || "—"),
            class: text(item.gatewayClassName, true),
            listeners: text(item.listeners?.length ?? 0, true),
            addresses: text((item.addresses ?? []).join(", ") || "—", true),
            hostnames: text((item.hostnames ?? []).join(", ") || "—", true),
            parents: text(item.parentRefs?.length ?? 0, true),
            backends: text(item.backendCount ?? 0, true),
            status: <GatewayStatusBadge conditions={item.conditions} />,
            age: text(formatAge(item.age ?? ""), true),
          },
        };
      })}
    />
  );
}
