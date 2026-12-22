import { useEffect, useState } from "react";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import { ApiError, apiGet, apiPost } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import {
  type HelmReleaseSummary,
  helmErrorMessage,
  helmReleaseHref,
  helmSourceHref,
  helmStatusTone,
  helmUnreachableLabel,
} from "@/lib/helm-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const COLUMNS: Column[] = [
  { key: "name", label: "Name" },
  { key: "namespace", label: "Namespace" },
  { key: "chart", label: "Chart" },
  { key: "chartVersion", label: "Chart Version", width: "120px" },
  { key: "appVersion", label: "App Version", width: "120px" },
  { key: "latest", label: "Latest", width: "170px" },
  { key: "status", label: "Status", width: "150px" },
  { key: "revision", label: "Revision", width: "80px", align: "right" },
  { key: "updated", label: "Updated", width: "100px" },
];

const ALL_NAMESPACES_FORBIDDEN =
  "You don't have access to list Helm releases in every namespace. Pick a namespace to see the releases you can access.";

const linkClass = "text-brand hover:underline";

function UpdateBadge() {
  return (
    <span className="rounded-full bg-accent px-2 py-0.5 text-xs font-medium text-(--bg-base)">
      Update
    </span>
  );
}

/** The Latest cell; nothing at all when the backend has no tracking. */
function LatestCell({ r }: { r: HelmReleaseSummary }) {
  const t = r.tracking;
  if (!t) return null;
  const href = helmSourceHref(r.namespace, r.name);
  // "unlinked" is a removed link, treated like no source at all.
  if (t.status === "none" || t.status === "unlinked") {
    return (
      <a href={href} className={linkClass}>
        No source
      </a>
    );
  }
  if (t.status === "pending") {
    return <span className="text-text-muted">Not checked yet</span>;
  }
  if (t.status === "ambiguous") {
    return (
      <a href={href} className={linkClass}>
        Pick source
      </a>
    );
  }
  if (t.status === "unreachable") {
    // The last known latest is still worth showing, marked as not current.
    const label = helmUnreachableLabel(t.source?.kind);
    if (!t.latest) return <span className="text-warning">{label}</span>;
    return (
      <span className="inline-flex flex-wrap items-center gap-2">
        <span className="font-mono">{t.latest}</span>
        {t.updateAvailable && <UpdateBadge />}
        <span className="text-xs text-warning">{label}</span>
      </span>
    );
  }
  if (t.status === "error") {
    // A stored latest may be stale or wrong (missing chart), so show none.
    return (
      <a href={href} className="text-warning hover:underline">
        Check failed
      </a>
    );
  }
  if (!t.latest) return <span className="text-text-muted">—</span>;
  if (!t.comparable) {
    return (
      <span className="text-text-muted">
        <span className="font-mono">{t.latest}</span> · Can't compare
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-2">
      <span className="font-mono">{t.latest}</span>
      {t.updateAvailable && <UpdateBadge />}
    </span>
  );
}

export default function HelmReleases() {
  const isClient = useIsClient();
  const user = useSignalValue(useAuth().user);
  const isAdmin = !!user?.roles?.includes("admin");
  const [checking, setChecking] = useState(false);
  const namespace = useSignalValue(selectedNamespace);
  const [releases, setReleases] = useState<HelmReleaseSummary[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");

  // The picker uses "all" (or empty) for every namespace.
  const ns = namespace && namespace !== "all" ? namespace : "";

  useEffect(() => {
    if (!isClient) return;
    // A namespace switch makes any response still in flight stale.
    let cancelled = false;
    setLoading(true);
    const q = ns ? `?namespace=${encodeURIComponent(ns)}` : "";
    apiGet<HelmReleaseSummary[]>(`/v1/helm/releases${q}`)
      .then((res) => {
        if (cancelled) return;
        setReleases(Array.isArray(res.data) ? res.data : []);
        setError(null);
      })
      .catch((err) => {
        if (cancelled) return;
        setReleases([]);
        if (err instanceof ApiError && err.status === 403 && !ns) {
          setError(ALL_NAMESPACES_FORBIDDEN);
        } else {
          setError(
            err instanceof Error ? err.message : "Failed to load Helm releases",
          );
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [isClient, ns]);

  if (!isClient) return null;

  const checkNow = async () => {
    setChecking(true);
    try {
      await apiPost("/v1/helm/check");
      showToast("Version check started", "success");
    } catch (err) {
      showToast(helmErrorMessage(err, "Could not start the check"), "error");
    } finally {
      setChecking(false);
    }
  };

  const q = search.toLowerCase();
  const filtered = q
    ? releases.filter(
        (r) =>
          r.name.toLowerCase().includes(q) || r.chart.toLowerCase().includes(q),
      )
    : releases;

  return (
    <div>
      <div className="flex items-center justify-between mb-1">
        <h1 className="text-2xl font-medium text-text-primary">
          Helm Releases
        </h1>
        <div className="flex gap-3">
          {isAdmin && (
            <button
              type="button"
              disabled={checking}
              onClick={checkNow}
              className="rounded-md border border-border-primary px-3 py-1.5 text-sm font-medium text-text-secondary hover:bg-hover disabled:opacity-50"
            >
              Check now
            </button>
          )}
          <a
            href="/helm/install"
            className="rounded-md bg-accent px-3 py-1.5 text-sm font-medium text-(--bg-base)"
          >
            Install chart
          </a>
        </div>
      </div>
      <p className="text-sm text-text-muted mb-6">
        {filtered.length} of {releases.length} releases
      </p>

      <div className="mb-4 max-w-xs">
        <SearchBar
          value={search}
          onInput={setSearch}
          placeholder="Filter by name or chart..."
        />
      </div>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {!loading && error && (
        <p className="text-sm py-4" style={{ color: "var(--error)" }}>
          {error}
        </p>
      )}

      {!loading && !error && releases.length === 0 && (
        <p className="text-sm py-4 text-text-muted">No Helm releases found.</p>
      )}

      {!loading && !error && filtered.length > 0 && (
        <ResourceTable
          columns={COLUMNS}
          rows={filtered.map((r) => ({
            id: `${r.namespace}/${r.name}`,
            cells: {
              name: (
                <a
                  href={helmReleaseHref(r.namespace, r.name)}
                  className="font-mono font-medium text-text-primary hover:underline"
                >
                  {r.name}
                </a>
              ),
              namespace: (
                <span className="text-text-secondary">{r.namespace}</span>
              ),
              chart: r.chart,
              chartVersion: <span className="font-mono">{r.chartVersion}</span>,
              appVersion: <span className="font-mono">{r.appVersion}</span>,
              latest: <LatestCell r={r} />,
              status: (
                <span className="inline-flex items-center gap-2">
                  <StatusDot status={helmStatusTone(r.status)} size={8} />
                  {r.status}
                </span>
              ),
              revision: r.revision,
              updated: timeAgo(r.updated),
            },
          }))}
        />
      )}
    </div>
  );
}
