import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { RemoteRefreshHint } from "@/components/ui/LiveBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import {
  ActionBadge,
  EngineBadge,
  SeverityBadge,
} from "@/components/ui/PolicyBadges.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet } from "@/lib/api.ts";
import { resourceHref } from "@/lib/k8s-links.ts";
import type { NormalizedViolation } from "@/lib/policy-types.ts";
import { useWsRefetch } from "@/lib/useWsRefetch.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const PAGE_SIZE = 100;

function getUrlParam(name: string): string {
  if (!IS_BROWSER) return "all";
  return new URLSearchParams(globalThis.location.search).get(name) ?? "all";
}

interface ViolationBrowserProps {
  /** The page's `?policy=` parameter, read by the server. */
  policy?: string;
}

export default function ViolationBrowser({ policy }: ViolationBrowserProps) {
  const [violations, setViolations] = useState<NormalizedViolation[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  // An exact match, so the list agrees with the count that linked here.
  const [policyFilter, setPolicyFilter] = useState(
    policy && policy !== "all" ? policy : "",
  );
  const [filterSeverity, setFilterSeverity] = useState<string>("all");
  const [filterEngine, setFilterEngine] = useState<string>("all");
  const [page, setPage] = useState(1);
  const [refreshing, setRefreshing] = useState(false);
  const isClient = useIsClient();
  const globalNs = useSignalValue(selectedNamespace);

  const fetchData = useCallback(async () => {
    try {
      const res = await apiGet<NormalizedViolation[]>(
        "/v1/policies/violations",
      );
      setViolations(Array.isArray(res.data) ? res.data : []);
      setError(null);
    } catch {
      setError("Failed to load violations");
    }
  }, []);

  // The namespace filter is the global picker, so it reads the same here as
  // in the top bar. A link such as the compliance page's ?namespace= selects
  // that namespace on arrival.
  useEffect(() => {
    if (!IS_BROWSER) return;
    const linked = getUrlParam("namespace");
    if (linked !== "all") selectedNamespace.value = linked;
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchData().then(() => {
      setLoading(false);
    });
  }, [fetchData]);

  useWsRefetch(
    fetchData,
    [
      ["violations-policyreports", "policyreports", ""],
      ["violations-clusterpolicyreports", "clusterpolicyreports", ""],
    ],
    2000,
  );

  async function handleRefresh() {
    setRefreshing(true);
    await fetchData();
    setRefreshing(false);
  }

  if (!isClient) return null;

  // The selected namespace stays an option even with no violations in it, so
  // the select never renders blank.
  const namespaces = [
    ...new Set([
      ...violations.map((v) => v.namespace).filter((ns): ns is string => !!ns),
      ...(globalNs !== "all" ? [globalNs] : []),
    ]),
  ].sort();

  const filtered = violations.filter((v) => {
    // Global namespace picker — cluster-scoped violations (no namespace) pass
    // through regardless so they remain visible for any namespace selection.
    if (globalNs !== "all" && v.namespace && v.namespace !== globalNs) {
      return false;
    }
    if (filterSeverity !== "all" && v.severity !== filterSeverity) {
      return false;
    }
    if (filterEngine !== "all" && v.engine !== filterEngine) {
      return false;
    }
    if (policyFilter && v.policy !== policyFilter) return false;
    if (search) {
      const q = search.toLowerCase();
      return (
        v.policy.toLowerCase().includes(q) ||
        v.name.toLowerCase().includes(q) ||
        v.kind.toLowerCase().includes(q) ||
        v.message.toLowerCase().includes(q)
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
        title="Violations"
        description="Resources that break a policy, whether it blocks them or only reports them"
      >
        <RemoteRefreshHint />
        {!loading && (
          <Button variant="ghost" onClick={handleRefresh} disabled={refreshing}>
            {refreshing ? "Refreshing…" : "Refresh"}
          </Button>
        )}
      </PageHeader>

      {/* Filters */}
      <div className="mb-4 flex flex-wrap items-center gap-3">
        <div className="max-w-xs flex-1">
          <SearchBar
            value={search}
            onInput={(v) => {
              setSearch(v);
              setPage(1);
            }}
            placeholder="Filter by policy, resource, message…"
          />
        </div>
        <select
          aria-label="Namespace"
          className="rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          value={globalNs}
          onChange={(e) => {
            selectedNamespace.value = e.currentTarget.value;
            setPage(1);
          }}
        >
          <option value="all">All namespaces</option>
          {namespaces.map((ns) => (
            <option key={ns} value={ns}>
              {ns}
            </option>
          ))}
        </select>
        <select
          aria-label="Severity"
          className="rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          value={filterSeverity}
          onChange={(e) => {
            setFilterSeverity(e.currentTarget.value);
            setPage(1);
          }}
        >
          <option value="all">All severities</option>
          <option value="critical">Critical</option>
          <option value="high">High</option>
          <option value="medium">Medium</option>
          <option value="low">Low</option>
        </select>
        <select
          aria-label="Engine"
          className="rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          value={filterEngine}
          onChange={(e) => {
            setFilterEngine(e.currentTarget.value);
            setPage(1);
          }}
        >
          <option value="all">All engines</option>
          <option value="kyverno">Kyverno</option>
          <option value="gatekeeper">Gatekeeper</option>
        </select>
        {policyFilter && (
          <Button
            variant="secondary"
            title="Show violations of every policy"
            onClick={() => {
              setPolicyFilter("");
              setPage(1);
            }}
          >
            Clear policy filter: {policyFilter}
          </Button>
        )}
        <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
          {filtered.length} of {violations.length} violations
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
            { key: "resource", label: "Resource", width: "1.5fr" },
            { key: "namespace", label: "Namespace", width: "112px" },
            { key: "policy", label: "Policy", width: "1.4fr" },
            { key: "severity", label: "Severity", width: "72px" },
            { key: "message", label: "Message", width: "2.2fr" },
            { key: "action", label: "Result", width: "56px" },
            { key: "engine", label: "Engine", width: "80px" },
          ]}
          rows={displayed.map((v, i) => {
            const href = resourceHref(v.kind, v.namespace, v.name);
            return {
              // A violation has no unique id, and the same policy can hit one
              // resource name twice.
              id: `${v.policy}-${v.name}-${i}`,
              cells: {
                resource: href ? (
                  <a
                    href={href}
                    className="font-mono text-[13px] hover:underline"
                    style={{ color: "var(--accent)" }}
                  >
                    {v.kind}/{v.name}
                  </a>
                ) : (
                  <span className="font-mono text-[13px] text-text-secondary">
                    {v.kind}/{v.name}
                  </span>
                ),
                namespace: (
                  <span className="text-text-secondary">
                    {v.namespace ?? "(cluster)"}
                  </span>
                ),
                policy: (
                  <>
                    <div className="text-text-primary">{v.policy}</div>
                    {v.rule && (
                      <div className="text-xs text-text-muted">{v.rule}</div>
                    )}
                  </>
                ),
                severity: <SeverityBadge severity={v.severity} />,
                message: (
                  <span
                    className="line-clamp-2 text-xs text-text-secondary"
                    title={v.message}
                  >
                    {v.message || "—"}
                  </span>
                ),
                action: <ActionBadge action={v.action} />,
                engine: <EngineBadge engine={v.engine} />,
              },
            };
          })}
        />
      )}

      {/* Pagination */}
      {!loading && !error && filtered.length > PAGE_SIZE && (
        <div className="mt-4 flex items-center justify-between">
          <p style={{ fontSize: "13px", color: "var(--text-muted)" }}>
            {filtered.length} violations &middot; Page {currentPage} of{" "}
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

      {/* Empty state — glass card */}
      {!loading && !error && filtered.length === 0 && (
        <WidgetShell>
          <div style={{ textAlign: "center", padding: "48px 24px" }}>
            <p
              style={{
                margin: 0,
                color: "var(--text-muted)",
                fontSize: "14px",
              }}
            >
              {violations.length === 0
                ? "No violations reported. This also reads empty when no policy engine is installed."
                : "No violations match your filters."}
            </p>
          </div>
        </WidgetShell>
      )}
    </div>
  );
}
