import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  HealthStatusBadge,
  SyncStatusBadge,
  ToolBadge,
} from "@/components/ui/GitOpsBadges.tsx";
import { LiveBadge } from "@/components/ui/LiveBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { SourceCoverageNotice } from "@/components/ui/SourceCoverageNotice.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { apiGet } from "@/lib/api.ts";
import {
  type AppListResponse,
  GITOPS_SOURCE_LABELS,
  type GitOpsStatus,
  type NormalizedApp,
} from "@/lib/gitops-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { useWsRefetch } from "@/lib/useWsRefetch.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { filterByNamespace, selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const PAGE_SIZE = 100;

const RT_COLUMNS: Column[] = [
  { key: "name", label: "Name", width: "minmax(0, 2fr)" },
  { key: "tool", label: "Tool", width: "72px" },
  { key: "sync", label: "Sync", width: "110px" },
  { key: "health", label: "Health", width: "110px" },
  { key: "source", label: "Source", width: "minmax(0, 1.5fr)" },
  { key: "revision", label: "Revision", width: "72px" },
  { key: "destns", label: "Destination", width: "120px" },
  { key: "resources", label: "Resources", width: "72px", align: "right" },
];

/** The last two path segments of a repository URL, such as owner/repo. */
function repoTail(url: string): string {
  return url
    .replace(/^[a-z+]+:\/\//i, "")
    .replace(/(\.git)?\/*$/, "")
    .split(/[/:]/)
    .filter(Boolean)
    .slice(-2)
    .join("/");
}

/**
 * One count per filter value, so clicking a count lists exactly that many
 * rows. `color` marks a count that needs attention once it is above zero.
 */
const COUNTS: {
  label: string;
  field: "sync" | "health";
  value: string;
  color?: string;
  /** Shown only above zero. */
  optional?: boolean;
}[] = [
  { label: "Synced", field: "sync", value: "synced" },
  {
    label: "Out of sync",
    field: "sync",
    value: "outofsync",
    color: "var(--error)",
  },
  {
    label: "Failed",
    field: "sync",
    value: "failed",
    color: "var(--error)",
    optional: true,
  },
  {
    label: "Stalled",
    field: "sync",
    value: "stalled",
    color: "var(--warning)",
    optional: true,
  },
  { label: "Sync progressing", field: "sync", value: "progressing" },
  {
    label: "Degraded",
    field: "health",
    value: "degraded",
    color: "var(--error)",
  },
  { label: "Suspended", field: "health", value: "suspended" },
];

export default function GitOpsApplications() {
  const isClient = useIsClient();
  const namespace = useSignalValue(selectedNamespace);
  const [status, setStatus] = useState<GitOpsStatus | null>(null);
  const [applications, setApplications] = useState<NormalizedApp[]>([]);
  const [coverage, setCoverage] = useState<AppListResponse["coverage"]>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [filterTool, setFilterTool] = useState("all");
  const [filterSync, setFilterSync] = useState("all");
  const [filterHealth, setFilterHealth] = useState("all");
  const [page, setPage] = useState(1);
  const [refreshing, setRefreshing] = useState(false);

  const fetchData = useCallback(async () => {
    try {
      const [statusRes, appsRes] = await Promise.all([
        apiGet<GitOpsStatus>("/v1/gitops/status"),
        apiGet<AppListResponse>("/v1/gitops/applications"),
      ]);
      setStatus(statusRes.data);
      setApplications(
        Array.isArray(appsRes.data.applications)
          ? appsRes.data.applications
          : [],
      );
      setCoverage(appsRes.data.coverage);
      setError(null);
    } catch {
      setError("Failed to load GitOps data");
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
      ["gitops-applications", "applications", ""],
      ["gitops-kustomizations", "kustomizations", ""],
      ["gitops-helmreleases", "helmreleases", ""],
    ],
    1000,
  );

  async function handleRefresh() {
    setRefreshing(true);
    await fetchData();
    setRefreshing(false);
  }

  if (!isClient) return null;

  // A remote cluster whose discovery could not be read also reports no tool;
  // only a definite absence may say nothing is installed.
  const reason = (status as { reason?: string } | null)?.reason;
  const noEngine =
    status && !status.detected && (!reason || reason === "discovery_missing");

  const nsByNs = filterByNamespace(applications, namespace);
  const scoped = nsByNs.filter((app) => {
    if (filterTool !== "all" && app.tool !== filterTool) {
      return false;
    }
    if (search) {
      const q = search.toLowerCase();
      return (
        app.name.toLowerCase().includes(q) ||
        app.namespace.toLowerCase().includes(q) ||
        app.kind.toLowerCase().includes(q) ||
        (app.source.repoURL ?? "").toLowerCase().includes(q) ||
        (app.source.chartName ?? "").toLowerCase().includes(q)
      );
    }
    return true;
  });
  const filtered = scoped.filter(
    (app) =>
      (filterSync === "all" || app.syncStatus === filterSync) &&
      (filterHealth === "all" || app.healthStatus === filterHealth),
  );

  const tools = [
    (status?.detected === "argocd" || status?.detected === "both") && "Argo CD",
    (status?.detected === "fluxcd" || status?.detected === "both") && "Flux",
  ].filter(Boolean);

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
        title="Applications"
        badge={<LiveBadge />}
        description={
          !loading && !error ? (
            <>
              {filtered.length} of {applications.length} applications
              {tools.length > 0 && status && (
                <>
                  {" · "}
                  {tools.join(" and ")} detected,{" "}
                  <span title={status.lastChecked}>
                    checked {timeAgo(status.lastChecked)}
                  </span>
                </>
              )}
            </>
          ) : undefined
        }
      >
        {!loading && (
          <Button
            type="button"
            variant="ghost"
            onClick={handleRefresh}
            disabled={refreshing}
          >
            {refreshing ? "Refreshing…" : "Refresh"}
          </Button>
        )}
      </PageHeader>

      {/* A remote list that could not load one source still lists the
          rest; name the missing source so it is not read as empty. */}
      {!loading && !error && (
        <SourceCoverageNotice
          coverage={coverage}
          labels={GITOPS_SOURCE_LABELS}
        />
      )}

      {!noEngine && !loading && !error && (
        <div className="mb-4 flex flex-wrap gap-x-4 gap-y-2 text-sm">
          {COUNTS.map((c) => {
            const count = scoped.filter(
              (app) =>
                (c.field === "sync" ? app.syncStatus : app.healthStatus) ===
                c.value,
            ).length;
            const active =
              (c.field === "sync" ? filterSync : filterHealth) === c.value;
            if (c.optional && count === 0 && !active) return null;
            return (
              <button
                key={c.label}
                type="button"
                aria-pressed={active}
                onClick={() => {
                  const next = active ? "all" : c.value;
                  setFilterSync(c.field === "sync" ? next : "all");
                  setFilterHealth(c.field === "health" ? next : "all");
                  setPage(1);
                }}
                className={`cursor-pointer text-text-secondary hover:underline ${
                  active ? "underline" : ""
                }`}
                style={count > 0 && c.color ? { color: c.color } : undefined}
              >
                <span className="font-medium tabular-nums">{count}</span>{" "}
                {c.label}
              </button>
            );
          })}
        </div>
      )}

      {/* No engine state */}
      {noEngine && !loading && (
        <div className="mb-6 rounded-lg border border-border-primary p-6 text-center bg-elevated">
          <p className="text-lg font-medium text-text-primary mb-2">
            No GitOps tool detected
          </p>
          <p className="text-sm text-text-muted mb-4">
            Install Argo CD or Flux to enable GitOps application management.
          </p>
          <div className="flex justify-center gap-4">
            <a
              href="https://argo-cd.readthedocs.io/en/stable/getting_started/"
              target="_blank"
              rel="noopener noreferrer"
              className="text-sm text-brand hover:underline"
            >
              Install Argo CD
            </a>
            <a
              href="https://fluxcd.io/docs/installation/"
              target="_blank"
              rel="noopener noreferrer"
              className="text-sm text-brand hover:underline"
            >
              Install Flux
            </a>
          </div>
        </div>
      )}

      {/* Filters */}
      <div className="mb-4 flex flex-wrap items-center gap-4">
        <div className="flex-1 max-w-xs">
          <SearchBar
            value={search}
            onInput={(v) => {
              setSearch(v);
              setPage(1);
            }}
            placeholder="Filter by name, namespace, repo..."
          />
        </div>
        <select
          className="rounded border border-border-primary px-2 py-1.5 text-sm bg-base text-text-primary"
          value={filterTool}
          onChange={(e) => {
            setFilterTool(e.currentTarget.value);
            setPage(1);
          }}
        >
          <option value="all">All tools</option>
          <option value="argocd">Argo CD</option>
          <option value="fluxcd">Flux</option>
        </select>
        <select
          className="rounded border border-border-primary px-2 py-1.5 text-sm bg-base text-text-primary"
          value={filterSync}
          onChange={(e) => {
            setFilterSync(e.currentTarget.value);
            setPage(1);
          }}
        >
          <option value="all">All sync states</option>
          <option value="synced">Synced</option>
          <option value="outofsync">Out of sync</option>
          <option value="progressing">Progressing</option>
          <option value="stalled">Stalled</option>
          <option value="failed">Failed</option>
        </select>
        <select
          className="rounded border border-border-primary px-2 py-1.5 text-sm bg-base text-text-primary"
          value={filterHealth}
          onChange={(e) => {
            setFilterHealth(e.currentTarget.value);
            setPage(1);
          }}
        >
          <option value="all">All health states</option>
          <option value="healthy">Healthy</option>
          <option value="degraded">Degraded</option>
          <option value="progressing">Progressing</option>
          <option value="suspended">Suspended</option>
        </select>
      </div>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {error && (
        <p className="text-sm py-4" style={{ color: "var(--error)" }}>
          {error}
        </p>
      )}

      {!loading && !error && filtered.length > 0 && (
        <ResourceTable
          columns={RT_COLUMNS}
          rows={displayed.map((app) => ({
            id: app.id,
            cells: {
              name: (
                <div className="min-w-0">
                  <div
                    className="truncate font-medium text-text-primary"
                    title={app.name}
                  >
                    {app.name}
                  </div>
                  <div
                    className="truncate text-xs text-text-muted"
                    title={`${app.namespace} · ${app.kind}`}
                  >
                    {app.namespace} &middot; {app.kind}
                  </div>
                </div>
              ),
              tool: <ToolBadge tool={app.tool} />,
              sync: <SyncStatusBadge status={app.syncStatus} />,
              health: <HealthStatusBadge status={app.healthStatus} />,
              source: (
                <span
                  className="block truncate text-xs text-text-secondary"
                  title={app.source.chartName || app.source.repoURL}
                >
                  {app.source.chartName ||
                    (app.source.repoURL ? repoTail(app.source.repoURL) : "—")}
                </span>
              ),
              revision: (
                <span
                  className="font-mono text-xs text-text-secondary"
                  title={app.currentRevision}
                >
                  {app.currentRevision ? app.currentRevision.slice(0, 7) : "—"}
                </span>
              ),
              destns: (
                <span
                  className="block truncate text-xs text-text-secondary"
                  title={app.destinationNamespace}
                >
                  {app.destinationNamespace || "—"}
                </span>
              ),
              resources: (
                // The backend reports no inventory for a HelmRelease.
                <span className="text-xs tabular-nums text-text-secondary">
                  {app.kind === "HelmRelease" ? "—" : app.managedResourceCount}
                </span>
              ),
            },
            onClick: () => {
              globalThis.location.href = `/gitops/applications/${encodeURIComponent(app.id)}`;
            },
          }))}
        />
      )}

      {/* Pagination */}
      {!loading && !error && filtered.length > PAGE_SIZE && (
        <div className="mt-4 flex items-center justify-between">
          <p className="text-sm text-text-muted">
            {filtered.length} applications &middot; Page {currentPage} of{" "}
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

      {!loading && !error && filtered.length === 0 && !noEngine && (
        <div className="text-center py-12 rounded-lg border border-border-primary bg-elevated">
          <p className="text-text-muted">
            {applications.length === 0
              ? "No applications found. Applications will appear here once deployed via GitOps."
              : "No applications match your filters."}
          </p>
        </div>
      )}
    </div>
  );
}
