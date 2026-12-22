import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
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
  { key: "name", label: "Name", width: "minmax(0, 2fr)" },
  { key: "namespace", label: "Namespace", width: "minmax(0, 1.4fr)" },
  { key: "chart", label: "Chart", width: "minmax(0, 1.4fr)" },
  { key: "chartVersion", label: "Chart version", width: "90px" },
  { key: "appVersion", label: "App version", width: "84px" },
  { key: "latest", label: "Latest", width: "150px" },
  { key: "status", label: "Status", width: "104px" },
  { key: "revision", label: "Revision", width: "56px", align: "right" },
  { key: "updated", label: "Updated", width: "64px" },
];

/** A release status: healthy is quiet, only a problem is filled. */
export function ReleaseStatus({ status }: { status: string }) {
  const words = status.replaceAll("-", " ");
  return (
    <StatusBadge
      label={words.charAt(0).toUpperCase() + words.slice(1)}
      tone={helmStatusTone(status)}
    />
  );
}

/** Relative time with the exact value on hover. */
export function Ago({ iso }: { iso: string }) {
  return <span title={iso}>{timeAgo(iso)}</span>;
}

/** One line, ellipsized, with the full value on hover. */
function Cut({ text }: { text: string }) {
  return (
    <span className="block truncate" title={text}>
      {text || "—"}
    </span>
  );
}

const ALL_NAMESPACES_FORBIDDEN =
  "You don't have access to list Helm releases in every namespace. Pick a namespace to see the releases you can access.";

function UpdateBadge() {
  return (
    <span className="rounded bg-(--accent-dim) px-1.5 py-0.5 text-xs font-medium text-brand">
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
      <a href={href} className="text-text-muted hover:underline">
        No source
      </a>
    );
  }
  if (t.status === "pending") {
    return <span className="text-text-muted">Not checked yet</span>;
  }
  if (t.status === "ambiguous") {
    return (
      <a href={href} className="text-text-secondary underline">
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

  // No counts until the list has loaded: a pending or failed load is not zero.
  const count =
    loading || error
      ? undefined
      : q
        ? `${filtered.length} of ${releases.length} releases`
        : `${releases.length} ${releases.length === 1 ? "release" : "releases"}`;

  return (
    <div>
      <PageHeader title="Helm releases" description={count}>
        {isAdmin && (
          <Button variant="secondary" disabled={checking} onClick={checkNow}>
            Check now
          </Button>
        )}
        <a
          href="/helm/install"
          className="rounded-md bg-accent px-4 py-2 text-sm font-medium text-(--bg-base)"
        >
          Install chart
        </a>
      </PageHeader>

      <div className="mb-4 max-w-xs">
        <SearchBar
          value={search}
          onInput={setSearch}
          placeholder="Filter by name or chart…"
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

      {!loading && !error && releases.length > 0 && filtered.length === 0 && (
        <p className="text-sm py-4 text-text-muted">
          No releases match the filter.
        </p>
      )}

      {!loading && !error && filtered.length > 0 && (
        <ResourceTable
          columns={COLUMNS}
          chevron={false}
          rows={filtered.map((r) => ({
            id: `${r.namespace}/${r.name}`,
            cells: {
              name: (
                <a
                  href={helmReleaseHref(r.namespace, r.name)}
                  title={r.name}
                  className="block truncate font-mono font-medium text-text-primary hover:underline"
                >
                  {r.name}
                </a>
              ),
              namespace: (
                <span className="text-text-secondary">
                  <Cut text={r.namespace} />
                </span>
              ),
              chart: <Cut text={r.chart} />,
              chartVersion: (
                <span className="font-mono">{r.chartVersion || "—"}</span>
              ),
              appVersion: (
                <span className="font-mono">{r.appVersion || "—"}</span>
              ),
              latest: <LatestCell r={r} />,
              status: <ReleaseStatus status={r.status} />,
              revision: r.revision,
              updated: <Ago iso={r.updated} />,
            },
          }))}
        />
      )}
    </div>
  );
}
