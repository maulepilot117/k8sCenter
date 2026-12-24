import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import { LiveBadge } from "@/components/ui/LiveBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import {
  BlockingBadge,
  EngineBadge,
  SeverityBadge,
} from "@/components/ui/PolicyBadges.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet } from "@/lib/api.ts";
import type { EngineStatus, NormalizedPolicy } from "@/lib/policy-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { useWsRefetch } from "@/lib/useWsRefetch.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

const PAGE_SIZE = 100;

/**
 * The name violations are reported under. `name` is a display title, so a link
 * built from it matches nothing. The reported name ends every id, as in
 * kyverno::name, kyverno:ValidatingPolicy:name, kyverno:ns/name or
 * gatekeeper::Kind/name.
 */
function violationKey(p: NormalizedPolicy): string {
  return p.id.slice(p.id.lastIndexOf(":") + 1);
}

export default function PolicyDashboard() {
  const [status, setStatus] = useState<EngineStatus | null>(null);
  const [policies, setPolicies] = useState<NormalizedPolicy[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [filterEngine, setFilterEngine] = useState<string>("all");
  const [filterSeverity, setFilterSeverity] = useState<string>("all");
  const [filterBlocking, setFilterBlocking] = useState<string>("all");
  const [page, setPage] = useState(1);
  const [refreshing, setRefreshing] = useState(false);
  const isClient = useIsClient();

  const fetchData = useCallback(async () => {
    try {
      const [statusRes, policiesRes] = await Promise.all([
        apiGet<EngineStatus>("/v1/policies/status"),
        apiGet<NormalizedPolicy[]>("/v1/policies"),
      ]);
      setStatus(statusRes.data);
      setPolicies(Array.isArray(policiesRes.data) ? policiesRes.data : []);
      setError(null);
    } catch {
      setError("Failed to load policy data");
    }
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
      ["policy-clusterpolicies", "clusterpolicies", ""],
      ["policy-policies", "policies", ""],
      ["policy-vpol", "validatingpolicies", ""],
      ["policy-nvpol", "namespacedvalidatingpolicies", ""],
      ["policy-ivpol", "imagevalidatingpolicies", ""],
      ["policy-nivpol", "namespacedimagevalidatingpolicies", ""],
    ],
    2000,
  );

  async function handleRefresh() {
    setRefreshing(true);
    await fetchData();
    setRefreshing(false);
  }

  if (!isClient) return null;

  const noEngine = status && !status.detected;

  const filtered = policies.filter((p) => {
    if (filterEngine !== "all" && p.engine !== filterEngine) {
      return false;
    }
    if (filterSeverity !== "all" && p.severity !== filterSeverity) {
      return false;
    }
    if (filterBlocking !== "all") {
      const wantBlocking = filterBlocking === "blocking";
      if (p.blocking !== wantBlocking) return false;
    }
    if (search) {
      const q = search.toLowerCase();
      return (
        p.name.toLowerCase().includes(q) ||
        p.kind.toLowerCase().includes(q) ||
        (p.category ?? "").toLowerCase().includes(q) ||
        (p.description ?? "").toLowerCase().includes(q)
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
        title="Policies"
        description="Kyverno and OPA Gatekeeper policies, and how many violations each one has"
        badge={<LiveBadge />}
      >
        {!loading && (
          <>
            <Button
              variant="ghost"
              onClick={handleRefresh}
              disabled={refreshing}
            >
              {refreshing ? "Refreshing…" : "Refresh"}
            </Button>
            {!noEngine && (
              <a
                href="/security/create-policy"
                className="inline-flex items-center rounded-md bg-brand px-4 py-2 text-sm font-medium hover:bg-brand/90"
                style={{ color: "var(--bg-base)" }}
              >
                Create policy
              </a>
            )}
          </>
        )}
      </PageHeader>

      {/* No engine state */}
      {noEngine && !loading && (
        <WidgetShell>
          <div style={{ textAlign: "center", padding: "16px 0" }}>
            <p
              style={{
                fontSize: "16px",
                fontWeight: 500,
                color: "var(--text-primary)",
                margin: "0 0 8px",
              }}
            >
              No policy engine detected
            </p>
            <p
              style={{
                fontSize: "13px",
                color: "var(--text-muted)",
                margin: "0 0 16px",
              }}
            >
              Install Kyverno or OPA Gatekeeper to enable policy management.
            </p>
            <div
              style={{ display: "flex", justifyContent: "center", gap: "16px" }}
            >
              <a
                href="https://kyverno.io/docs/installation/"
                target="_blank"
                rel="noopener noreferrer"
                style={{
                  fontSize: "13px",
                  color: "var(--accent)",
                  textDecoration: "none",
                }}
                className="hover:underline"
              >
                Install Kyverno
              </a>
              <a
                href="https://open-policy-agent.github.io/gatekeeper/website/docs/install/"
                target="_blank"
                rel="noopener noreferrer"
                style={{
                  fontSize: "13px",
                  color: "var(--accent)",
                  textDecoration: "none",
                }}
                className="hover:underline"
              >
                Install Gatekeeper
              </a>
            </div>
          </div>
        </WidgetShell>
      )}

      {/* Filters */}
      <div className="mb-4 flex flex-wrap items-center gap-3">
        <div className="max-w-xs flex-1">
          <SearchBar
            value={search}
            onInput={(v) => {
              setSearch(v);
              setPage(1);
            }}
            placeholder="Filter by name, kind, category…"
          />
        </div>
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
          aria-label="Mode"
          className="rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
          value={filterBlocking}
          onChange={(e) => {
            setFilterBlocking(e.currentTarget.value);
            setPage(1);
          }}
        >
          <option value="all">All modes</option>
          <option value="blocking">Enforce</option>
          <option value="audit">Audit</option>
        </select>
        <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
          {filtered.length} of {policies.length} policies
        </span>
        {status && !noEngine && (
          <span
            className="ml-auto text-xs text-text-muted"
            title={status.lastChecked}
          >
            {status.detected === "both"
              ? "Kyverno and Gatekeeper"
              : status.detected === "kyverno"
                ? "Kyverno"
                : "Gatekeeper"}{" "}
            detected, checked {timeAgo(status.lastChecked)}
          </span>
        )}
      </div>

      {loading && (
        <div className="flex justify-center py-12">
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
            { key: "name", label: "Name", width: "3fr" },
            { key: "engine", label: "Engine", width: "88px" },
            { key: "mode", label: "Mode", width: "64px" },
            { key: "severity", label: "Severity", width: "80px" },
            { key: "targets", label: "Targets", width: "1fr" },
            { key: "status", label: "Status", width: "96px" },
            {
              key: "violations",
              label: "Violations",
              width: "72px",
              align: "right",
            },
          ]}
          rows={displayed.map((p) => ({
            id: p.id,
            cells: {
              name: (
                <>
                  <div className="font-medium text-text-primary">{p.name}</div>
                  {p.namespace && (
                    <div className="text-xs text-text-muted">{p.namespace}</div>
                  )}
                  {p.description && (
                    <div
                      className="truncate text-xs text-text-muted"
                      title={p.description}
                    >
                      {p.description}
                    </div>
                  )}
                </>
              ),
              engine: <EngineBadge engine={p.engine} />,
              mode: <BlockingBadge blocking={p.blocking} />,
              severity: <SeverityBadge severity={p.severity} />,
              targets: (
                <span className="text-xs text-text-secondary">
                  {(p.targetKinds ?? []).join(", ") || "—"}
                </span>
              ),
              status: (
                <StatusBadge
                  label={p.ready ? "Ready" : "Not ready"}
                  tone={p.ready ? "ok" : "warn"}
                />
              ),
              violations:
                p.violationCount > 0 ? (
                  <a
                    href={`/security/violations?policy=${encodeURIComponent(
                      violationKey(p),
                    )}`}
                    className="font-mono text-xs tabular-nums text-danger hover:underline"
                  >
                    {p.violationCount}
                  </a>
                ) : (
                  <span className="font-mono text-xs tabular-nums text-text-muted">
                    0
                  </span>
                ),
            },
          }))}
        />
      )}

      {/* Pagination */}
      {!loading && !error && filtered.length > PAGE_SIZE && (
        <div className="mt-4 flex items-center justify-between">
          <p className="text-sm text-text-muted">
            {filtered.length} policies &middot; Page {currentPage} of{" "}
            {totalPages}
          </p>
          <div className="flex gap-2">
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
      {!loading && !error && filtered.length === 0 && !noEngine && (
        <WidgetShell>
          <p
            style={{
              textAlign: "center",
              color: "var(--text-muted)",
              padding: "32px 0",
              margin: 0,
            }}
          >
            {policies.length === 0
              ? "This cluster has no policies yet."
              : "No policies match your filters."}
          </p>
        </WidgetShell>
      )}
    </div>
  );
}
