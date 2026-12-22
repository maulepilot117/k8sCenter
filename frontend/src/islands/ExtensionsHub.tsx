import { useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Skeleton } from "@/components/ui/Skeleton.tsx";
import { ApiError, apiGet } from "@/lib/api.ts";
import type {
  CRDCountsResponse,
  CRDGroupedResponse,
  CRDInfo,
} from "@/lib/crd-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

/** The backend stops counting here (crd_discovery.go). */
const COUNT_CAP = 10000;
const GRID =
  "grid grid-cols-[minmax(0,1.2fr)_minmax(0,2fr)_96px_80px] gap-4 px-4";

function formatCount(n: number): string {
  return n >= COUNT_CAP ? "10,000+" : String(n);
}

export default function ExtensionsHub() {
  const isClient = useIsClient();
  const [crds, setCrds] = useState<CRDGroupedResponse>({});
  // null = the counts request failed. A missing key is an unknown count.
  const [counts, setCounts] = useState<CRDCountsResponse | null>({});
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [search, setSearch] = useState("");

  useEffect(() => {
    if (!IS_BROWSER) return;

    const fetchData = async () => {
      const [crdsRes, countsRes] = await Promise.allSettled([
        apiGet<CRDGroupedResponse>("/v1/extensions/crds"),
        apiGet<CRDCountsResponse>("/v1/extensions/crds/counts"),
      ]);
      if (crdsRes.status === "fulfilled") {
        setCrds(crdsRes.value.data ?? {});
      } else {
        const err = crdsRes.reason;
        setError(
          err instanceof ApiError && err.detail
            ? `Failed to load custom resource types: ${err.detail}`
            : "Failed to load custom resource types.",
        );
      }
      setCounts(
        countsRes.status === "fulfilled" ? (countsRes.value.data ?? {}) : null,
      );
      setLoading(false);
    };

    fetchData();
  }, []);

  if (!isClient) {
    return <div style={{ minHeight: "400px" }} />;
  }

  if (loading) {
    return (
      <div>
        <Skeleton className="h-7 w-40 mb-2" />
        <Skeleton className="h-4 w-64 mb-6" />
        <Skeleton className="h-10 w-full mb-4" />
        <Skeleton className="h-64 w-full rounded-lg" />
      </div>
    );
  }

  const query = search.toLowerCase().trim();
  const groups = Object.entries(crds)
    .map(([group, items]): [string, CRDInfo[]] => [
      group,
      query
        ? items.filter(
            (c) =>
              c.kind.toLowerCase().includes(query) ||
              `${c.resource}.${c.group}`.toLowerCase().includes(query),
          )
        : items,
    ])
    .filter(([, items]) => items.length > 0)
    .sort(([a], [b]) => a.localeCompare(b));
  const totalCRDs = groups.reduce((n, [, items]) => n + items.length, 0);

  const countOf = (info: CRDInfo): number | undefined =>
    counts?.[`${info.group}/${info.resource}`];

  /** " · 4 instances", or nothing when any count in the group is unknown. */
  const groupTotal = (items: CRDInfo[]): string => {
    let total = 0;
    let capped = false;
    for (const item of items) {
      const n = countOf(item);
      if (n === undefined) return "";
      total += n;
      capped ||= n >= COUNT_CAP;
    }
    return ` · ${total}${capped ? "+" : ""} instance${total !== 1 ? "s" : ""}`;
  };

  return (
    <div>
      <PageHeader
        title="Extensions"
        description={
          error
            ? undefined
            : `${totalCRDs} CRD${totalCRDs !== 1 ? "s" : ""} across ${groups.length} API group${groups.length !== 1 ? "s" : ""}`
        }
      />

      {error ? (
        <Alert>{error}</Alert>
      ) : (
        <>
          <div className="mb-4 max-w-[400px]">
            <SearchBar
              value={search}
              onInput={setSearch}
              placeholder="Search CRDs by kind or resource name…"
            />
          </div>

          {counts === null && (
            <Alert variant="warning" className="mb-4">
              Instance counts could not be loaded.
            </Alert>
          )}

          {groups.length === 0 ? (
            <p className="py-12 text-center text-[13px] text-text-muted">
              {query
                ? "No custom resource types match this search."
                : "No custom resource types found that you can list."}
            </p>
          ) : (
            <div className="overflow-x-auto rounded-2xl border border-border-primary bg-surface">
              <div className="min-w-[640px]">
                <div
                  className={`${GRID} py-3 text-xs font-medium text-text-muted`}
                >
                  <span>Kind</span>
                  <span>Resource</span>
                  <span>Scope</span>
                  <span
                    className="text-right"
                    title="Across the whole cluster, all namespaces"
                  >
                    Instances
                  </span>
                </div>
                {groups.map(([group, items]) => (
                  <section key={group}>
                    <div className="flex items-baseline justify-between gap-4 border-t border-border-primary bg-elevated px-4 py-2">
                      <h2 className="m-0 font-mono text-[13px] font-medium text-text-primary">
                        {group}
                      </h2>
                      <span className="text-[11px] tabular-nums text-text-muted">
                        {items.length} type{items.length !== 1 ? "s" : ""}
                        {groupTotal(items)}
                      </span>
                    </div>
                    {items.map((info) => {
                      const fullName = `${info.resource}.${info.group}`;
                      const n = countOf(info);
                      return (
                        <a
                          key={fullName}
                          href={`/extensions/${info.group}/${info.resource}`}
                          className={`${GRID} items-center border-t border-border-subtle py-2 text-[13px] no-underline hover:bg-hover`}
                        >
                          <span
                            className="truncate text-text-primary"
                            title={info.kind}
                          >
                            {info.kind}
                          </span>
                          <span
                            className="truncate font-mono text-xs text-text-muted"
                            title={fullName}
                          >
                            {fullName}
                          </span>
                          <span className="text-text-muted">{info.scope}</span>
                          <span
                            className="text-right tabular-nums text-text-secondary"
                            title={
                              n === undefined ? "Count unavailable" : undefined
                            }
                          >
                            {n === undefined ? "—" : formatCount(n)}
                          </span>
                        </a>
                      );
                    })}
                  </section>
                ))}
              </div>
            </div>
          )}
        </>
      )}
    </div>
  );
}
