import { type ReactNode, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Skeleton } from "@/components/ui/Skeleton.tsx";
import { ApiError, apiDelete, apiGet } from "@/lib/api.ts";
import type { CRDInfo, PrinterColumn } from "@/lib/crd-types.ts";
import { age, durationShort } from "@/lib/format.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

interface Props {
  group: string;
  resource: string;
}

interface CRDItem extends Record<string, unknown> {
  metadata: {
    name: string;
    namespace?: string;
    creationTimestamp: string;
    uid: string;
  };
  spec?: Record<string, unknown>;
  status?: {
    conditions?: Array<{
      type: string;
      status: string;
      reason?: string;
      message?: string;
    }>;
    [key: string]: unknown;
  };
}

/**
 * Root attributes shared by the server placeholder, the loading skeleton and
 * the hydrated list, so the markup swaps in place without a layout jump.
 */
const ROOT_PROPS = {
  className: "flex flex-col h-full",
  style: { minHeight: "400px" },
} as const;

/** Extract a value from an object using a printer column's jsonPath: dotted
 * keys, `\.` escapes, `[0]` indexes and `[?(@.key=="value")]` filters. */
function extractJsonPath(obj: Record<string, unknown>, path: string): unknown {
  const tokens =
    path.match(/\[\?\([^)]*\)\]|\[\d+\]|(?:\\.|[^.[\]\\])+/g) ?? [];
  let current: unknown = obj;
  for (const token of tokens) {
    if (current == null || typeof current !== "object") return undefined;
    const filter = token.match(/^\[\?\(@\.(\w+)\s*==\s*["']([^"']*)["']\)\]$/);
    if (filter) {
      current = Array.isArray(current)
        ? current.find((c) => c?.[filter[1]] === filter[2])
        : undefined;
    } else {
      const key = token.replace(/^\[(\d+)\]$/, "$1").replace(/\\(.)/g, "$1");
      current = (current as Record<string, unknown>)[key];
    }
  }
  return current;
}

/** Derive Ready status from conditions array. */
function getReadyStatus(item: CRDItem): "Ready" | "NotReady" | "Unknown" {
  const ready = item.status?.conditions?.find((c) => c.type === "Ready");
  if (ready?.status === "True") return "Ready";
  if (ready?.status === "False") return "NotReady";
  return "Unknown";
}

/** A printer column that repeats Name, Namespace, Age or the Status column. */
function isRepeatedColumn(col: PrinterColumn, hasStatus: boolean): boolean {
  const path = col.jsonPath.replace(/^\./, "");
  if (
    path === "metadata.name" ||
    path === "metadata.namespace" ||
    path === "metadata.creationTimestamp"
  ) {
    return true;
  }
  return (
    hasStatus &&
    col.name.toLowerCase() === "ready" &&
    /^status\.conditions\[\?\(@\.type\s*==\s*["']Ready["']\)\]\.status$/.test(
      path,
    )
  );
}

/** A printer value as the cell's text and its exact value for the title. */
function formatValue(val: unknown, type: string): [string, string?] {
  if (val == null || val === "" || val === "-") return ["—"];
  if (typeof val === "boolean") return [val ? "Yes" : "No"];
  if (typeof val === "object") {
    const text = Array.isArray(val) ? val.join(", ") : JSON.stringify(val);
    return [text || "—", text];
  }
  const text = String(val);
  const at = type === "date" ? Date.parse(text) : Number.NaN;
  if (Number.isNaN(at)) return [text, text];
  const ahead = at - Date.now();
  return [ahead > 0 ? `in ${durationShort(ahead)}` : age(text), text];
}

interface LoadError {
  status: number;
  detail?: string;
}

function loadError(err: unknown): LoadError {
  return err instanceof ApiError
    ? { status: err.status, detail: err.detail }
    : { status: 0 };
}

export default function CRDResourceList({ group, resource }: Props) {
  const isClient = useIsClient();
  const namespace = useSignalValue(selectedNamespace);
  const [loading, setLoading] = useState(true);
  const [metaLoading, setMetaLoading] = useState(true);
  const [meta, setMeta] = useState<CRDInfo | null>(null);
  const [metaError, setMetaError] = useState<LoadError | null>(null);
  const [listError, setListError] = useState<LoadError | null>(null);
  const [items, setItems] = useState<CRDItem[]>([]);
  const [continueToken, setContinueToken] = useState<string | undefined>(
    undefined,
  );
  const [loadingMore, setLoadingMore] = useState(false);
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState<
    "all" | "ready" | "notready"
  >("all");
  const [confirmDelete, setConfirmDelete] = useState<CRDItem | null>(null);
  const [deleting, setDeleting] = useState(false);
  // Guards that must stop a second click before the next render.
  const loadingMoreRef = useRef(false);
  const deletingRef = useRef(false);

  const listNsPath = namespace && namespace !== "all" ? `/${namespace}` : "";
  const listUrl = `/v1/extensions/resources/${group}/${resource}${listNsPath}?limit=100`;
  // A page that arrives after the namespace changed belongs to the old list.
  const listUrlRef = useRef(listUrl);
  listUrlRef.current = listUrl;

  // Fetch CRD metadata
  useEffect(() => {
    if (!isClient) return;

    const fetchMeta = async () => {
      try {
        const res = await apiGet<{ info: CRDInfo; schema: unknown }>(
          `/v1/extensions/crds/${group}/${resource}`,
        );
        setMeta(res.data?.info ?? null);
        setMetaError(null);
      } catch (err) {
        setMeta(null);
        setMetaError(loadError(err));
      } finally {
        setMetaLoading(false);
      }
    };
    fetchMeta();
  }, [isClient, group, resource]);

  // Fetch instances (re-fetch when namespace changes)
  useEffect(() => {
    if (!isClient) return;
    let stale = false;

    const fetchInstances = async () => {
      setLoading(true);
      try {
        const res = await apiGet<CRDItem[]>(listUrl);
        if (stale) return;
        setItems(res.data ?? []);
        setContinueToken(
          (res as { metadata?: { continue?: string } }).metadata?.continue,
        );
        setListError(null);
      } catch (err) {
        if (stale) return;
        setItems([]);
        setContinueToken(undefined);
        setListError(loadError(err));
      } finally {
        if (!stale) setLoading(false);
      }
    };
    fetchInstances();
    return () => {
      stale = true;
    };
  }, [isClient, listUrl]);

  // Load more handler
  const loadMore = async () => {
    if (!continueToken || loadingMoreRef.current) return;
    loadingMoreRef.current = true;
    setLoadingMore(true);
    try {
      const res = await apiGet<CRDItem[]>(
        `${listUrl}&continue=${encodeURIComponent(continueToken)}`,
      );
      if (listUrlRef.current !== listUrl) return;
      setItems((prev) => [...prev, ...(res.data ?? [])]);
      setContinueToken(
        (res as { metadata?: { continue?: string } }).metadata?.continue,
      );
    } catch {
      showToast("Failed to load more", "error");
    } finally {
      loadingMoreRef.current = false;
      setLoadingMore(false);
    }
  };

  // Delete handler
  const handleDelete = async (item: CRDItem) => {
    if (deletingRef.current) return;
    deletingRef.current = true;
    setDeleting(true);
    try {
      const ns = item.metadata.namespace;
      const nsPath = ns ? `/${ns}` : "";
      await apiDelete(
        `/v1/extensions/resources/${group}/${resource}${nsPath}/${item.metadata.name}`,
      );
      setItems((prev) =>
        prev.filter((i) => i.metadata.uid !== item.metadata.uid),
      );
      showToast(`Deleted ${item.metadata.name}`, "success");
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Delete failed";
      showToast(msg, "error");
    } finally {
      deletingRef.current = false;
      setDeleting(false);
      setConfirmDelete(null);
    }
  };

  if (!isClient) {
    return <div {...ROOT_PROPS} />;
  }

  if (loading || metaLoading) {
    return (
      <div {...ROOT_PROPS}>
        <Skeleton className="h-5 w-48 mb-2" />
        <Skeleton className="h-4 w-72 mb-6" />
        <Skeleton className="h-10 w-full mb-4" />
        <Skeleton className="h-64 w-full rounded-lg" />
      </div>
    );
  }

  const kind = meta?.kind ?? resource;
  const fullName = `${resource}.${group}`;

  const breadcrumbs = (
    <nav className="mb-3 flex items-center gap-2 text-xs text-text-muted">
      <a href="/extensions" className="text-accent no-underline">
        Extensions
      </a>
      <span>/</span>
      <a href="/extensions" className="font-mono text-accent no-underline">
        {group}
      </a>
      <span>/</span>
      <span className="text-text-primary">{kind}</span>
    </nav>
  );

  if (metaError?.status === 404) {
    return (
      <div {...ROOT_PROPS}>
        {breadcrumbs}
        <PageHeader title="Resource type not found" />
        <p className="m-0 text-[13px] text-text-secondary">
          <span className="font-mono">{fullName}</span> was not found in this
          cluster.
        </p>
      </div>
    );
  }

  const isNamespaced = meta
    ? meta.scope === "Namespaced"
    : items.some((i) => i.metadata.namespace);
  const hasStatus = items.some((i) => getReadyStatus(i) !== "Unknown");
  // With no Ready condition anywhere there is no filter to show or apply.
  const activeFilter = hasStatus ? statusFilter : "all";
  const printerColumns = (meta?.additionalPrinterColumns ?? []).filter(
    (col) => !isRepeatedColumn(col, hasStatus),
  );
  const inNamespace =
    isNamespaced && listNsPath ? ` in namespace ${namespace}` : "";

  // Filter items
  const query = search.toLowerCase().trim();
  const filtered = items.filter((item) => {
    // Name search
    if (query && !item.metadata.name.toLowerCase().includes(query)) {
      return false;
    }
    // Status filter
    if (activeFilter !== "all") {
      const status = getReadyStatus(item);
      if (activeFilter === "ready" && status !== "Ready") return false;
      if (activeFilter === "notready" && status !== "NotReady") {
        return false;
      }
    }
    return true;
  });

  // [column, minimum px]: the table scrolls sideways below the sum.
  const layout: Array<[Column, number]> = [
    [{ key: "name", label: "Name" }, 260],
  ];
  if (isNamespaced) {
    layout.push([{ key: "namespace", label: "Namespace" }, 140]);
  }
  if (hasStatus) layout.push([{ key: "status", label: "Status" }, 96]);
  printerColumns.forEach((col, i) => {
    const numeric = col.type === "integer" || col.type === "number";
    layout.push([
      {
        key: `p${i}`,
        label: col.name,
        align: numeric ? "right" : "left",
      },
      112,
    ]);
  });
  layout.push(
    [{ key: "age", label: "Age", align: "right" }, 56],
    [{ key: "actions", label: "" }, 64],
  );
  const columns = layout.map(([col, min]) => ({
    ...col,
    width: `minmax(${min}px, ${col.key === "name" ? 2 : 1}fr)`,
  }));
  // Plus the 20px column gaps and row padding ResourceTable adds.
  const minWidth =
    layout.reduce((sum, [, min]) => sum + min, 0) +
    (layout.length - 1) * 20 +
    34;

  const rows = filtered.map((item) => {
    const status = getReadyStatus(item);
    const ns = item.metadata.namespace;
    const detailHref = `/extensions/${group}/${resource}/${ns ?? "_"}/${item.metadata.name}`;
    const cells: Record<string, ReactNode> = {
      name: (
        <a
          href={detailHref}
          onClick={(e) => e.stopPropagation()}
          className="block truncate font-mono font-medium text-text-primary no-underline hover:underline"
          title={item.metadata.name}
        >
          {item.metadata.name}
        </a>
      ),
      namespace: (
        <span className="block truncate" title={ns}>
          {ns ?? "—"}
        </span>
      ),
      status:
        status === "Unknown" ? (
          <span className="text-text-muted">—</span>
        ) : (
          <StatusBadge
            label={status === "Ready" ? "Ready" : "Not ready"}
            tone={status === "Ready" ? "ok" : "crit"}
          />
        ),
      age: (
        <span
          className="tabular-nums text-text-muted"
          title={item.metadata.creationTimestamp}
        >
          {age(item.metadata.creationTimestamp)}
        </span>
      ),
      actions: (
        <Button
          variant="ghost"
          size="sm"
          aria-label={`Delete ${item.metadata.name}`}
          onClick={(e) => {
            e.stopPropagation();
            setConfirmDelete(item);
          }}
        >
          Delete
        </Button>
      ),
    };
    printerColumns.forEach((col, i) => {
      const [text, exact] = formatValue(
        extractJsonPath(item, col.jsonPath),
        col.type,
      );
      cells[`p${i}`] = (
        <span
          className="block truncate font-mono text-xs tabular-nums text-text-secondary"
          title={exact}
        >
          {text}
        </span>
      );
    });
    return {
      id: item.metadata.uid,
      onClick: () => {
        globalThis.location.href = detailHref;
      },
      cells,
    };
  });

  return (
    <div {...ROOT_PROPS}>
      {breadcrumbs}

      <PageHeader
        title={kind}
        description={
          meta ? (
            <>
              <span className="font-mono">
                {fullName}/{meta.version}
              </span>{" "}
              · {isNamespaced ? "Namespaced" : "Cluster-scoped"}
            </>
          ) : (
            <span className="font-mono">{fullName}</span>
          )
        }
      >
        {meta && (
          <a
            href={`/extensions/${group}/${resource}/new`}
            className="whitespace-nowrap rounded-md bg-brand px-4 py-2 text-sm font-medium no-underline"
            style={{ color: "var(--bg-base)" }}
          >
            New {kind}
          </a>
        )}
      </PageHeader>

      {metaError && (
        <Alert className="mb-4">
          {metaError.status === 403
            ? "You do not have permission to read this resource type's definition."
            : `Failed to load this resource type's definition${metaError.detail ? `: ${metaError.detail}` : "."}`}
        </Alert>
      )}

      {listError ? (
        <Alert>
          {listError.status === 403
            ? `You do not have permission to list ${kind} resources${inNamespace}.`
            : `Failed to load ${kind} resources${listError.detail ? `: ${listError.detail}` : "."}`}
        </Alert>
      ) : (
        <>
          {/* Search + filter bar */}
          <div className="mb-4 flex flex-wrap items-center gap-3">
            <div className="w-[300px] max-w-full">
              <SearchBar
                value={search}
                onInput={setSearch}
                placeholder="Search by name…"
              />
            </div>

            {hasStatus && (
              <div className="flex gap-1">
                {(
                  [
                    ["all", "All"],
                    ["ready", "Ready"],
                    ["notready", "Not ready"],
                  ] as const
                ).map(([val, label]) => (
                  <Button
                    key={val}
                    size="sm"
                    variant={statusFilter === val ? "secondary" : "ghost"}
                    aria-pressed={statusFilter === val}
                    onClick={() => setStatusFilter(val)}
                  >
                    {label}
                  </Button>
                ))}
              </div>
            )}

            <span className="ml-auto text-[11px] tabular-nums text-text-muted">
              {filtered.length} of {items.length}{" "}
              {continueToken ? "loaded, more available" : "shown"}
            </span>
          </div>

          {filtered.length === 0 ? (
            <p className="py-12 text-center text-[13px] text-text-muted">
              {items.length === 0
                ? `No ${kind} resources found${inNamespace}`
                : "No matching results"}
            </p>
          ) : (
            <div className="overflow-x-auto">
              <div style={{ minWidth }}>
                <ResourceTable columns={columns} rows={rows} chevron={false} />
              </div>
            </div>
          )}
        </>
      )}

      {/* Load more */}
      {continueToken && (
        <div className="py-4 text-center">
          <Button
            variant="secondary"
            size="sm"
            onClick={loadMore}
            disabled={loadingMore}
          >
            {loadingMore ? "Loading…" : "Load more"}
          </Button>
        </div>
      )}

      {/* Delete confirmation dialog */}
      {confirmDelete && (
        <ConfirmDialog
          title={`Delete ${kind}`}
          message={
            <>
              Are you sure you want to delete{" "}
              <strong>{confirmDelete.metadata.name}</strong>?
            </>
          }
          confirmLabel="Delete"
          danger
          loading={deleting}
          onConfirm={() => handleDelete(confirmDelete)}
          onCancel={() => setConfirmDelete(null)}
        />
      )}
    </div>
  );
}
