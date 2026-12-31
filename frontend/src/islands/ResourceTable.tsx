import {
  type ReactNode,
  useCallback,
  useDeferredValue,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, {
  type Column as UIColumn,
  type Row as UIRow,
} from "@/components/ui/ResourceTable.tsx";
import { ScaleDialog } from "@/components/ui/ScaleDialog.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import type { ActionId } from "@/lib/action-handlers.ts";
import {
  executeAction,
  getActionMeta,
  getVisibleActions,
} from "@/lib/action-handlers.ts";
import { ApiError, apiGet } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import {
  CLUSTER_SCOPED_KINDS,
  RESOURCE_DETAIL_PATHS,
} from "@/lib/constants.ts";
import { age } from "@/lib/format.ts";
import { useRowWindow } from "@/lib/hooks/use-row-window.ts";
import type { CronJob, K8sEvent, K8sResource, Pod } from "@/lib/k8s-types.ts";
import { canPerform as canPerformCheck } from "@/lib/permissions.ts";
import {
  SAVED_VIEW_SORT_KEYS,
  type TableViewState,
} from "@/lib/preference-types.ts";
import { RESOURCE_COLUMNS, workloadState } from "@/lib/resource-columns.ts";
import {
  OperationsLink,
  useOperationsPin,
} from "@/src/components/ai/OperationsLink.tsx";
import SavedViews from "@/src/islands/SavedViews.tsx";
import {
  clusterEpoch,
  LOCAL_CLUSTER_ID,
  selectedCluster,
} from "@/src/lib/cluster.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { eventScope } from "@/src/lib/operations-link.ts";
import { getCount, resourceCounts } from "@/src/lib/resource-counts.ts";
import { batch } from "@/src/lib/signals.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { useStateRef } from "@/src/lib/use-state-ref.ts";
import { applyWatchBatch, type WSEvent } from "@/src/lib/watch-batch.ts";
import { EVENT_RBAC_DENIED, EVENT_RESYNC, subscribe } from "@/src/lib/ws.ts";

interface ResourceTableIslandProps {
  /** API kind string matching backend route, e.g."pods","deployments" */
  kind: string;
  /** Display title for the page header */
  title: string;
  /** Whether this resource is cluster-scoped (no namespace filtering) */
  clusterScoped?: boolean;
  /** Whether to subscribe to WebSocket events (false for secrets) */
  enableWS?: boolean;
  /** URL for "Create" button (if provided, shows a Create button in header) */
  createHref?: string;
  /** Hide the built-in title/create header (when wrapped by a parent dashboard) */
  hideHeader?: boolean;
}

const PAGE_SIZE = 100;

/**
 * The status chip a link asked for with `?status=`, or null. The dashboard's
 * "Failed pods" row opens `/workloads/pods?status=failed`. Only a chip this
 * table offers is honoured, so an unknown value leaves the filter on "all".
 */
export function statusFilterFromQuery(
  search: string,
  chips: readonly string[],
): string | null {
  const wanted = new URLSearchParams(search).get("status")?.toLowerCase();
  if (!wanted) return null;
  return chips.some((c) => c.toLowerCase() === wanted) ? wanted : null;
}

/** Kubernetes namespace names are DNS labels (RFC 1123). */
const NAMESPACE_NAME = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/;

/**
 * The namespace a link asked for with `?namespace=`: "all" or a namespace
 * name, or null when the parameter is absent or not a valid name. The
 * dashboard's "Failed pods" row sends `namespace=all`, because its count
 * covers every namespace.
 */
export function namespaceFromQuery(search: string): string | null {
  const ns = new URLSearchParams(search).get("namespace");
  if (!ns) return null;
  return ns === "all" || NAMESPACE_NAME.test(ns) ? ns : null;
}

/** The notice shown when this table changes the app-wide namespace. */
export function namespaceSwitchNotice(ns: string): string {
  return `Namespace switched to ${
    ns === "all" ? "all namespaces" : ns
  } for every page, not just this table.`;
}

/** Removes one query parameter from the address bar, keeping the rest. */
function dropQueryParam(name: string): void {
  const url = new URL(globalThis.location.href);
  if (!url.searchParams.has(name)) return;
  url.searchParams.delete(name);
  globalThis.history.replaceState(globalThis.history.state, "", url);
}

/**
 * The pod phases each pod status chip holds. Failed means phase Failed only,
 * the same set the dashboard's "Failed pods" count reads (`dashboard.go`).
 * Unknown (the node lost contact) is not a failure: it is in no chip and
 * shows under All.
 */
const POD_CHIP_PHASES: Record<string, readonly string[]> = {
  running: ["Running", "Succeeded"],
  pending: ["Pending"],
  failed: ["Failed"],
};

/**
 * The phases to ask the server for when a pod chip is active, sent as
 * repeated `?phase=`. The server filters before it paginates, so a chip
 * covers the whole list, not just the pages already loaded. Empty for All.
 */
export function podPhasesForChip(chip: string): readonly string[] {
  return POD_CHIP_PHASES[chip] ?? [];
}

/** The status chip a pod falls under, from its phase, or "unknown". */
export function podChipStatus(phase: string | undefined): string {
  for (const [chip, phases] of Object.entries(POD_CHIP_PHASES)) {
    if (phase !== undefined && phases.includes(phase)) return chip;
  }
  return "unknown";
}

/**
 * Writes the status chip into the address bar: `?status=<chip>`, or no
 * parameter for "all". Other parameters and the history entry's state are
 * kept, and nothing is written when the URL would not change.
 */
export function syncStatusParam(status: string): void {
  const url = new URL(globalThis.location.href);
  if (status === "all") url.searchParams.delete("status");
  else url.searchParams.set("status", status);
  if (url.href === globalThis.location.href) return;
  globalThis.history.replaceState(globalThis.history.state, "", url);
}

/**
 * The toolbar's row count, or null when it would only repeat the header.
 *
 * A filter that narrows the list always gets "N of M match". Otherwise the
 * count is shown only when nothing above the table gives one: the page hides
 * this table's header and its own header has no count, because the counts
 * API leaves the kind out (Secrets are never counted, and a kind the user may
 * not list is omitted).
 */
export function toolbarCountText(opts: {
  shown: number;
  loaded: number;
  hideHeader: boolean;
  headerHasCount: boolean;
  title: string;
}): string | null {
  if (opts.shown !== opts.loaded) {
    return `${opts.shown} of ${opts.loaded} match`;
  }
  if (opts.hideHeader && !opts.headerHasCount) {
    return `${opts.loaded} ${opts.title.toLowerCase()}`;
  }
  return null;
}

/**
 * Opens a row menu in the top layer, under its button or above it when there
 * is no room below. Inside the table it would be clipped: the table scrolls.
 */
function placeMenu(menu: HTMLDivElement | null) {
  const anchor = menu?.parentElement?.getBoundingClientRect();
  if (!menu || !anchor) return;
  const below = anchor.bottom + 4;
  const top =
    below + menu.offsetHeight > window.innerHeight
      ? anchor.top - 4 - menu.offsetHeight
      : below;
  menu.style.top = `${Math.max(8, top)}px`;
  menu.style.left = `${Math.max(8, anchor.right - menu.offsetWidth)}px`;
}

function openRowMenu(menu: HTMLDivElement | null) {
  menu?.showPopover?.();
  placeMenu(menu);
}

/** The open row menu; only one is open at a time. */
function rowMenu(): HTMLDivElement | null {
  return document.querySelector<HTMLDivElement>("[data-row-menu]");
}

/**
 * Per-row kebab action menu. Defined at module scope so its markup stays out
 * of the island's own render.
 */
function KebabCell({
  resource,
  actions,
  openUid,
  setOpenUid,
  onAction,
}: {
  resource: K8sResource;
  actions: ActionId[];
  openUid: string | null;
  setOpenUid: (uid: string | null) => void;
  onAction: (actionId: ActionId, resource: K8sResource) => void;
}) {
  if (actions.length === 0) return null;
  const isOpen = openUid === resource.metadata.uid;
  return (
    <div>
      <button
        type="button"
        aria-expanded={isOpen}
        onClick={(e) => {
          e.stopPropagation();
          setOpenUid(isOpen ? null : resource.metadata.uid);
        }}
        className="rounded p-1 text-text-muted hover:bg-hover hover:text-text-primary"
        title="Actions"
      >
        <svg className="h-4 w-4" viewBox="0 0 16 16" fill="currentColor">
          <circle cx="8" cy="3" r="1.5" />
          <circle cx="8" cy="8" r="1.5" />
          <circle cx="8" cy="13" r="1.5" />
        </svg>
      </button>
      {isOpen && (
        <div
          ref={openRowMenu}
          data-row-menu=""
          popover="manual"
          className="fixed inset-auto m-0 w-40 rounded-md border border-border-primary bg-surface py-1 shadow-lg"
          onClick={(e) => e.stopPropagation()}
        >
          {actions.map((actionId: ActionId) => {
            const meta = getActionMeta(actionId, resource);
            return (
              <button
                key={actionId}
                type="button"
                onClick={() => onAction(actionId, resource)}
                className={`w-full px-3 py-1.5 text-left text-sm ${
                  meta.danger
                    ? "text-danger hover:bg-danger-dim"
                    : "text-text-secondary hover:bg-hover"
                }`}
              >
                {meta.label}
              </button>
            );
          })}
        </div>
      )}
    </div>
  );
}

/** The filters a saved view captures, always changed together. */
interface TableFilters {
  search: string;
  statusFilter: string;
  sortKey: string;
  sortDir: "asc" | "desc";
}

interface ConfirmState {
  actionId: ActionId;
  resource: K8sResource;
  params?: Record<string, unknown>;
}

const FILTER_CHIP_KINDS = new Set([
  "deployments",
  "statefulsets",
  "daemonsets",
]);
const POD_FILTER_CHIPS = ["All", "Running", "Pending", "Failed"];
const WORKLOAD_FILTER_CHIPS = ["All", "Running", "Progressing", "Failed"];

export default function ResourceTableIsland({
  kind,
  title,
  clusterScoped = false,
  enableWS = true,
  hideHeader = false,
  createHref,
}: ResourceTableIslandProps) {
  const operationsPin = useOperationsPin();
  const [items, setItems] = useState<K8sResource[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  // The ref is written with every filter change, ahead of the next render, so
  // the fetch that a mount-time link filter triggers reads the chip just chosen
  // rather than the one last rendered.
  const [filters, setFilters, filtersRef] = useStateRef<TableFilters>({
    search: "",
    statusFilter: "all",
    sortKey: "name",
    sortDir: "asc",
  });
  const { search, statusFilter, sortKey, sortDir } = filters;
  // Degradations reported by applyViewState when a saved view is restored.
  // Surfaced above the table and dismissible; never swallowed, because a view
  // that quietly restored something other than what was saved is worse than
  // one that says what it could not honour.
  const [restoreWarnings, setRestoreWarnings] = useState<string[]>([]);
  const [continueToken, setContinueToken] = useState<string | null>(null);
  const continueTokenRef = useLatest(continueToken);
  const [truncated, setTruncated] = useState(false);
  const [totalCount, setTotalCount] = useState<number | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);

  // Action state
  const [actionMenuUid, setActionMenuUid] = useState<string | null>(null);
  const [confirmAction, setConfirmAction] = useState<ConfirmState | null>(null);
  const [scaleTarget, setScaleTarget] = useState<K8sResource | null>(null);
  const [scaleValue, setScaleValue] = useState(1);
  const [actionLoading, setActionLoading] = useState(false);
  // Stops a second click before the next render shows actionLoading.
  const actionBusy = useRef(false);
  const { rbac } = useAuth();
  const rbacValue = useSignalValue(rbac);
  const namespace = useSignalValue(selectedNamespace);
  const cluster = useSignalValue(selectedCluster);
  const epoch = useSignalValue(clusterEpoch);
  const counts = useSignalValue(resourceCounts);

  const columns = useMemo(() => RESOURCE_COLUMNS[kind] ?? [], [kind]);

  // Determine which filter chips to show
  const podFilterKind = kind === "pods";
  const showFilterChips = FILTER_CHIP_KINDS.has(kind) || podFilterKind;
  const filterChips = podFilterKind ? POD_FILTER_CHIPS : WORKLOAD_FILTER_CHIPS;

  const updateFilters = useCallback(
    (change: (prev: TableFilters) => TableFilters) =>
      setFilters(change(filtersRef.current)),
    [],
  );

  /**
   * The one write path for the status filter. A chip click and a saved-view
   * restore both go through here, so the URL always names the chip on screen
   * and a reload or a shared link reopens the same list.
   */
  const setStatusFilter = (val: string) => {
    updateFilters((prev) => ({ ...prev, statusFilter: val }));
    if (IS_BROWSER && showFilterChips) syncStatusParam(val);
  };
  const setStatusFilterRef = useLatest(setStatusFilter);

  // Namespace for API calls
  const ns = clusterScoped ? "" : namespace === "all" ? "" : namespace;

  // What a saved view would capture right now. Read live, so "Save" stores
  // what is on screen rather than what was on screen when the menu opened.
  const viewState = useMemo<TableViewState>(
    () => ({
      resourceKind: kind,
      namespace: ns,
      search,
      statusFilter,
      sortKey,
      sortDir,
    }),
    [kind, ns, search, statusFilter, sortKey, sortDir],
  );

  /**
   * Applies a restored view to this table.
   *
   * Restoring a namespace writes selectedNamespace, which is app-global: every
   * other page follows it. That is a bigger effect than "this table changed",
   * so the notice says so, and it is only written when the stored namespace
   * actually differs from the current one.
   *
   * The table's filters change in one write and the namespace write is batched
   * with it, so the effect keyed on [kind, ns, enableWS] runs once rather than
   * once per field. The existing fetchAbort controller cancels the superseded
   * load; no second cancellation path.
   */
  const applyView = useCallback(
    (state: TableViewState, warnings: string[]) => {
      const restoredNs = state.namespace === "" ? "all" : state.namespace;
      const namespaceChanges =
        !clusterScoped && restoredNs !== selectedNamespace.value;

      const notices = [...warnings];
      if (namespaceChanges) {
        notices.push(namespaceSwitchNotice(restoredNs));
      }

      batch(() => {
        updateFilters((prev) => ({
          ...prev,
          search: state.search,
          sortKey: state.sortKey,
          sortDir: state.sortDir === "desc" ? "desc" : "asc",
        }));
        setStatusFilterRef.current(state.statusFilter);
        setRestoreWarnings(notices);
        if (namespaceChanges) {
          selectedNamespace.value = restoredNs;
        }
      });
    },
    [clusterScoped, updateFilters],
  );

  /**
   * Opens the table on the filters a link names.
   *
   * `?status=` picks the chip; setStatusFilter keeps it in the URL from then
   * on. `?namespace=` switches the app-wide namespace, as restoring a saved
   * view does, so it shows the same notice. It is then dropped from the URL:
   * the selection persists on its own, and a parameter left behind would undo
   * the user's next namespace pick on reload. Declared before the fetch
   * effect so the first load already uses both.
   */
  useEffect(() => {
    if (!IS_BROWSER) return;
    const query = globalThis.location.search;
    const wantedStatus = showFilterChips
      ? statusFilterFromQuery(query, filterChips)
      : null;
    const wantedNs = clusterScoped ? null : namespaceFromQuery(query);
    batch(() => {
      if (wantedStatus !== null) {
        updateFilters((prev) => ({ ...prev, statusFilter: wantedStatus }));
      }
      if (wantedNs !== null && wantedNs !== selectedNamespace.value) {
        selectedNamespace.value = wantedNs;
        setRestoreWarnings([namespaceSwitchNotice(wantedNs)]);
      }
    });
    if (!clusterScoped) dropQueryParam("namespace");
  }, [clusterScoped, showFilterChips, filterChips, updateFilters]);

  // The namespace requests address, read from the store itself: a link that
  // switches the namespace on mount writes it before the render that follows.
  const liveNamespace = useCallback(() => {
    if (clusterScoped) return "";
    const selected = selectedNamespace.value;
    return selected === "all" ? "" : selected;
  }, [clusterScoped]);

  const fetchAbort = useRef<AbortController | null>(null);
  const eventQueue = useRef<WSEvent[]>([]);
  const refused = useRef(false);
  const clearList = useCallback(() => {
    setItems([]);
    setContinueToken(null);
    setTotalCount(null);
    setTruncated(false);
    setActionMenuUid(null);
    setConfirmAction(null);
    setScaleTarget(null);
  }, []);
  const denyList = useCallback(() => {
    refused.current = true;
    eventQueue.current.length = 0;
    fetchAbort.current?.abort();
    clearList();
    setLoading(false);
    setLoadingMore(false);
    setError("You no longer have permission to list these resources.");
  }, [clearList]);

  // Fetch resources via REST with pagination
  const fetchResources = useCallback(
    async (append = false) => {
      if (epoch !== clusterEpoch.peek() || ns !== liveNamespace()) return;
      // Cancel any in-flight fetch so a slow response for a previous
      // namespace/cluster can't land late and overwrite current data.
      fetchAbort.current?.abort();
      const ac = new AbortController();
      fetchAbort.current = ac;

      if (append) {
        setLoadingMore(true);
      } else {
        setLoading(true);
      }
      setError(null);
      try {
        const liveNs = liveNamespace();
        const basePath = liveNs
          ? `/v1/resources/${kind}/${liveNs}`
          : `/v1/resources/${kind}`;
        const params = new URLSearchParams({ limit: String(PAGE_SIZE) });
        if (cluster !== LOCAL_CLUSTER_ID) params.set("paging", "native-v1");
        if (kind === "pods") {
          params.set("table", "pod-v1");
          for (const phase of podPhasesForChip(
            filtersRef.current.statusFilter,
          )) {
            params.append("phase", phase);
          }
        }
        if (append && continueTokenRef.current) {
          params.set("continue", continueTokenRef.current);
        }
        const res = await apiGet<K8sResource[]>(
          `${basePath}?${params.toString()}`,
          { signal: ac.signal, clusterId: cluster },
        );
        if (ac.signal.aborted || epoch !== clusterEpoch.peek()) return;
        if (res.metadata?.accessDenied) {
          denyList();
          return;
        }
        refused.current = false;
        setTruncated(!!res.metadata?.truncated);
        const newItems = Array.isArray(res.data) ? res.data : [];
        if (append) {
          // Deduplicate by UID when appending
          setItems((prev) => {
            const existingUIDs = new Set(prev.map((r) => r.metadata.uid));
            const unique = newItems.filter(
              (r) => !existingUIDs.has(r.metadata.uid),
            );
            return [...prev, ...unique];
          });
        } else {
          setItems(newItems);
        }
        setContinueToken(res.metadata?.continue ?? null);
        setTotalCount(res.metadata?.total ?? null);
      } catch (err) {
        // Ignore aborts — a newer fetch (or unmount) superseded this one.
        if (
          ac.signal.aborted ||
          (err instanceof DOMException && err.name === "AbortError")
        ) {
          return;
        }
        if (
          err instanceof ApiError &&
          (err.status === 401 || err.status === 403)
        ) {
          denyList();
          return;
        }
        if (append && err instanceof ApiError && err.status === 410) {
          showToast("This page expired. Reloading the resource list.", "info");
          setContinueToken(null);
          void fetchResources(false);
          return;
        }
        setError(
          err instanceof Error ? err.message : "Failed to load resources",
        );
        if (!append) clearList();
      } finally {
        // Only the latest fetch owns the loading flags.
        if (fetchAbort.current === ac) {
          setLoading(false);
          setLoadingMore(false);
        }
      }
    },
    [kind, liveNamespace, cluster, epoch, ns, clearList, denyList],
  );

  // Batched WS event queue — accumulate events and apply once per animation frame (P2-084).
  const rafId = useRef<number>(0);

  const flushEvents = useCallback(() => {
    rafId.current = 0;
    const pending = eventQueue.current.splice(0);
    if (pending.length === 0) return;

    // Check for resync first — if any event is RESYNC, just re-fetch
    if (pending.some((e) => e.eventType === EVENT_RESYNC)) {
      fetchResources();
      return;
    }

    // Apply all events in a single update, on the rows as they are now
    setItems((prev) => applyWatchBatch(prev, pending));
  }, [fetchResources]);

  // A pod chip is a server-side filter (?phase=), so changing it reloads the
  // list from the first page. Other kinds' chips filter loaded rows only. The
  // client-side check in `displayed` stays for every kind: live WS events add
  // and change pods whatever their phase.
  const podChip = kind === "pods" ? statusFilter : "";

  // Unified effect: subscribe WS first, then fetch REST to close the event gap.
  useEffect(() => {
    if (!IS_BROWSER) return;
    // This render predates a namespace or pod chip a link just set on mount.
    // The render that follows carries them, so wait for it rather than load
    // and subscribe for the old scope first.
    if (
      ns !== liveNamespace() ||
      podChip !== (kind === "pods" ? filtersRef.current.statusFilter : "")
    ) {
      return;
    }

    let unsubscribe: (() => void) | undefined;

    // The resource WebSocket carries no cluster dimension: lib/ws.ts opens one
    // fixed /ws/v1/ws/resources URL and the backend feeds it from the LOCAL
    // cluster's informers (remote clusters have no informers and emit no
    // events). Subscribing while a remote cluster is selected would splice
    // local-cluster events into a remote-cluster table. Live updates are
    // therefore local-only; a remote cluster shows fetched data without them.
    if (enableWS && cluster === LOCAL_CLUSTER_ID) {
      const subId = `${kind}-${ns || "all"}`;
      unsubscribe = subscribe(
        subId,
        kind,
        ns,
        (eventType, object) => {
          if (epoch !== clusterEpoch.peek()) return;
          if (eventType === EVENT_RBAC_DENIED) {
            denyList();
            return;
          }
          if (refused.current && eventType !== EVENT_RESYNC) return;
          eventQueue.current.push({ eventType, object });
          if (!rafId.current) {
            rafId.current = requestAnimationFrame(flushEvents);
          }
        },
        kind === "pods" ? "pod-v1" : undefined,
      );
    }

    // Fetch after subscribing — any events during the fetch are captured above
    fetchResources();

    return () => {
      unsubscribe?.();
      clearList();
      fetchAbort.current?.abort();
      if (rafId.current) {
        cancelAnimationFrame(rafId.current);
        rafId.current = 0;
      }
      eventQueue.current.length = 0;
    };
  }, [
    kind,
    ns,
    enableWS,
    cluster,
    epoch,
    clearList,
    denyList,
    podChip,
    flushEvents,
    fetchResources,
    liveNamespace,
  ]);

  // Compute status string for a resource (used by filter chips)
  const getResourceStatus = useCallback(
    (r: K8sResource): string => {
      if (
        kind === "deployments" ||
        kind === "statefulsets" ||
        kind === "daemonsets"
      ) {
        return workloadState(kind, r).key;
      }
      if (kind === "pods") {
        return podChipStatus((r as Pod).status?.phase);
      }
      return "running";
    },
    [kind],
  );

  // Sorting is independent of the query. Keep scope, status, and live row
  // replacements synchronous, deferring only the text on large tables.
  const sorted = useMemo(() => {
    let filtered = items;
    // Status filter
    if (statusFilter !== "all" && showFilterChips) {
      filtered = filtered.filter((r) => getResourceStatus(r) === statusFilter);
    }

    // Sort
    const dir = sortDir === "asc" ? 1 : -1;
    return [...filtered].sort((a, b) => {
      let va: string;
      let vb: string;
      if (sortKey === "name") {
        va = a.metadata.name;
        vb = b.metadata.name;
      } else if (sortKey === "namespace") {
        va = a.metadata.namespace ?? "";
        vb = b.metadata.namespace ?? "";
      } else if (sortKey === "age") {
        va = a.metadata.creationTimestamp;
        vb = b.metadata.creationTimestamp;
      } else {
        va = a.metadata.name;
        vb = b.metadata.name;
      }
      return va < vb ? -dir : va > vb ? dir : 0;
    });
  }, [
    items,
    statusFilter,
    showFilterChips,
    getResourceStatus,
    sortKey,
    sortDir,
  ]);

  // Scope changes discard the index. Live updates replace immutable rows,
  // letting the weak keys for old versions be collected.
  // biome-ignore lint/correctness/useExhaustiveDependencies: explicitly reset on scope and permission changes
  const fields = useMemo(
    () => new WeakMap<K8sResource, [string, string]>(),
    [kind, ns, cluster, epoch, rbacValue],
  );
  const immediate = items.length <= 250;
  const deferred = useDeferredValue(immediate ? null : search);
  const query = (immediate ? search : (deferred ?? search))
    .toLowerCase()
    .trim();
  const displayed = useMemo(() => {
    if (!query) return sorted;
    return sorted.filter((row) => {
      let text = fields.get(row);
      if (!text) {
        text = [
          row.metadata.name.toLowerCase(),
          (row.metadata.namespace ?? "").toLowerCase(),
        ];
        fields.set(row, text);
      }
      return text[0].includes(query) || text[1].includes(query);
    });
  }, [sorted, fields, query]);

  // Navigate to detail page on row click
  const handleRowClick = useCallback(
    (item: K8sResource) => {
      const basePath = RESOURCE_DETAIL_PATHS[kind];
      if (!basePath) return;
      const isClusterScoped = CLUSTER_SCOPED_KINDS.has(kind);
      const url = isClusterScoped
        ? `${basePath}/${item.metadata.name}`
        : `${basePath}/${item.metadata.namespace}/${item.metadata.name}`;
      globalThis.location.href = url;
    },
    [kind],
  );

  // Close the action menu on an outside click, Escape, scroll or resize
  const menuIsOpen = actionMenuUid !== null;
  useEffect(() => {
    if (!IS_BROWSER || !menuIsOpen) return;
    const handler = () => {
      setActionMenuUid(null);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      // Back to the row's Actions button, as the menu holding focus goes away.
      (rowMenu()?.previousElementSibling as HTMLElement | null)?.focus();
      handler();
    };
    globalThis.addEventListener("click", handler);
    globalThis.addEventListener("keydown", onKey);
    // The menu is fixed to the window, so it would not follow its row.
    globalThis.addEventListener("scroll", handler, true);
    globalThis.addEventListener("resize", handler);
    return () => {
      globalThis.removeEventListener("click", handler);
      globalThis.removeEventListener("keydown", onKey);
      globalThis.removeEventListener("scroll", handler, true);
      globalThis.removeEventListener("resize", handler);
    };
  }, [menuIsOpen]);

  // The menu is fixed to the window, so it follows its row when live events
  // reorder the list, and closes when the row leaves it.
  // biome-ignore lint/correctness/useExhaustiveDependencies: `displayed` moves the rows
  useLayoutEffect(() => {
    if (!menuIsOpen) return;
    const menu = rowMenu();
    if (menu) placeMenu(menu);
    else setActionMenuUid(null);
  }, [menuIsOpen, displayed, rbacValue]);

  // A modal can outlive a watch deletion or permission refresh. Names
  // can be reused, so check the observed UID before dispatching by name.
  const canAct = useCallback(
    (id: ActionId, target: K8sResource, permissions = rbac.peek()) => {
      const meta = target.metadata;
      return (
        !refused.current &&
        (id !== "delete" || !!meta.uid) &&
        ns === liveNamespace() &&
        epoch === clusterEpoch.peek() &&
        selectedCluster.peek() === cluster &&
        getVisibleActions(kind, meta.namespace ?? "", permissions).includes(
          id,
        ) &&
        items.some(
          ({ metadata }) =>
            metadata.uid === meta.uid &&
            metadata.name === meta.name &&
            metadata.namespace === meta.namespace,
        )
      );
    },
    [cluster, epoch, kind, items, rbac, ns, liveNamespace],
  );
  useEffect(() => {
    if (
      confirmAction &&
      !canAct(confirmAction.actionId, confirmAction.resource, rbacValue)
    )
      setConfirmAction(null);
    if (scaleTarget && !canAct("scale", scaleTarget, rbacValue))
      setScaleTarget(null);
  }, [canAct, confirmAction, scaleTarget, rbacValue]);

  // Action execution — guarded against concurrent invocation
  const runAction = async (
    actionId: ActionId,
    resource: K8sResource,
    params?: Record<string, unknown>,
  ) => {
    if (actionBusy.current || !canAct(actionId, resource)) return;
    actionBusy.current = true;
    setActionLoading(true);
    try {
      const message = await executeAction(
        actionId,
        kind,
        resource.metadata.namespace ?? "",
        resource.metadata.name,
        actionId === "delete" ? { uid: resource.metadata.uid } : params,
      );
      showToast(message, "success");
      setConfirmAction(null);
      setScaleTarget(null);
    } catch (err) {
      if (
        actionId === "delete" &&
        err instanceof ApiError &&
        err.status === 409
      ) {
        setConfirmAction(null);
        void fetchResources();
      }
      const msg = err instanceof Error ? err.message : "Action failed";
      showToast(msg, "error");
    } finally {
      actionBusy.current = false;
      setActionLoading(false);
    }
  };

  const handleActionClick = (actionId: ActionId, resource: K8sResource) => {
    if (actionBusy.current) return;
    setActionMenuUid(null);
    const meta = getActionMeta(actionId, resource, kind);

    if (actionId === "scale") {
      const spec = resource.spec as { replicas?: number } | undefined;
      setScaleValue(spec?.replicas ?? 1);
      setScaleTarget(resource);
      return;
    }

    if (meta.confirm) {
      // Pre-compute action params so the confirm dialog onClick is simple
      let params: Record<string, unknown> | undefined;
      if (actionId === "suspend") {
        const spec = resource.spec as { suspend?: boolean } | undefined;
        params = { suspend: !spec?.suspend };
      }
      setConfirmAction({ actionId, resource, params });
      return;
    }

    runAction(actionId, resource);
  };

  // Item count display — show "X of Y" when total is known and more exist
  let itemCountText: string;
  if (loading) {
    itemCountText = "Loading...";
  } else if (truncated || (continueToken && totalCount === null)) {
    itemCountText = `${displayed.length} shown`;
  } else if (totalCount !== null && totalCount > items.length) {
    itemCountText =
      displayed.length === items.length
        ? `${displayed.length} of ${totalCount} shown`
        : `${displayed.length} shown (${items.length} of ${totalCount} loaded)`;
  } else {
    itemCountText = `${displayed.length} items`;
  }

  // While counts are loading the page header reads "Loading…"; after that it
  // has a count only when the counts API returned one for this kind.
  const toolbarCount = loading
    ? null
    : toolbarCountText({
        shown: displayed.length,
        loaded: items.length,
        hideHeader,
        headerHasCount: counts === null || getCount(kind) !== null,
        title,
      });

  // The session may restore permissions before this island hydrates. Keep
  // permission-dependent controls out of both initial renders so the table
  // has the same columns until React takes over.
  const isClient = useIsClient();
  const canCreate =
    isClient && createHref && canPerformCheck(rbacValue, kind, "create", ns);
  const actions = useMemo(
    () => (isClient ? getVisibleActions(kind, ns, rbacValue) : []),
    [isClient, kind, ns, rbacValue],
  );

  // The aggregate grant controls the presence of a column, never the
  // actions of a specific row. Scope cached arrays to this RBAC snapshot.
  const rowActions = useMemo(() => {
    if (ns || clusterScoped || !rbacValue) return () => actions;
    const byNamespace = new Map<string, ActionId[]>();
    return (resource: K8sResource) => {
      const name = resource.metadata.namespace;
      if (!name) return actions;
      let granted = byNamespace.get(name);
      if (!granted) {
        granted = getVisibleActions(kind, name, rbacValue);
        byNamespace.set(name, granted);
      }
      return granted;
    };
  }, [ns, clusterScoped, rbacValue, actions, kind]);

  // Map RESOURCE_COLUMNS (the Column shape in lib/resource-columns.ts) →
  // UIColumn[] for ResourceTable
  const uiColumns = useMemo<UIColumn[]>(
    () =>
      columns.map((col) => ({
        key: col.key,
        label: col.label,
        width: col.width,
        align: col.align,
        // The displayed-sort comparator only handles these keys, and a saved view
        // may only store one of them. Deriving the gate from that same constant
        // keeps the two from drifting apart: a column made sortable here without
        // widening SAVED_VIEW_SORT_KEYS (and the Go allowlist behind it) would
        // produce a sort the user could not save.
        sortable: (SAVED_VIEW_SORT_KEYS as readonly string[]).includes(col.key),
      })),
    [columns],
  );

  // Toggle/flip sort when a sortable header is clicked.
  const handleSort = (key: string) => {
    updateFilters((prev) =>
      prev.sortKey === key
        ? { ...prev, sortDir: prev.sortDir === "asc" ? "desc" : "asc" }
        : { ...prev, sortKey: key, sortDir: "asc" },
    );
  };

  // The per-row cells that do not depend on which menu is open, so opening a
  // menu or typing in a dialog does not re-render every cell of every row.
  const { large, all, setAll, visible, windowing } = useRowWindow(
    displayed,
    !loading,
  );
  // A watch MODIFIED replaces the resource object. Columns also read
  // wall-clock ages, including last schedule and last seen.
  // biome-ignore lint/correctness/useExhaustiveDependencies: invalidate rows on every scope or renderer change.
  const cache = useMemo(
    () => new WeakMap<K8sResource, { age: string; row: UIRow }>(),
    [columns, kind, cluster, ns, operationsPin, handleRowClick],
  );
  const baseRows = useMemo(
    () =>
      visible.map((resource) => {
        const timestamp =
          kind === "events"
            ? (resource as K8sEvent).lastTimestamp
            : kind === "cronjobs"
              ? (resource as CronJob).status?.lastScheduleTime
              : undefined;
        const currentAge =
          age(resource.metadata.creationTimestamp) +
          (timestamp ? "/" + age(timestamp) : "");
        const hit = cache.get(resource);
        if (hit && hit.age === currentAge) return hit.row;
        const cells: Record<string, ReactNode> = {};
        for (const col of columns) {
          cells[col.key] = col.render
            ? col.render(resource)
            : String((resource as Record<string, unknown>)[col.key] ?? "");
        }
        if (kind === "events") {
          cells.object = (
            <>
              {cells.object}{" "}
              <OperationsLink
                pin={operationsPin}
                scope={eventScope((resource as K8sEvent).involvedObject)}
              />
            </>
          );
        }
        const row = {
          id: resource.metadata.uid,
          cells,
          onClick: () => handleRowClick(resource),
        };
        cache.set(resource, { age: currentAge, row });
        return row;
      }),
    [visible, columns, handleRowClick, kind, operationsPin, cache],
  );

  const handleActionClickRef = useLatest(handleActionClick);
  const onRowAction = useCallback(
    (actionId: ActionId, resource: K8sResource) =>
      handleActionClickRef.current(actionId, resource),
    [],
  );

  // Only reuse closed menus with the very same permission-derived actions.
  const closedRows = useMemo(
    () => new WeakMap<UIRow, { actions: ActionId[]; row: UIRow }>(),
    [],
  );
  // Inject kebab menu as last "actions" cell when there are actions.
  const uiRows = useMemo<UIRow[]>(() => {
    if (actions.length === 0) return baseRows;
    return baseRows.map((row, i) => {
      const resource = visible[i] as K8sResource;
      const permitted = rowActions(resource);
      if (!permitted.length) return row;
      const closed = row.id !== actionMenuUid;
      const hit = closedRows.get(row);
      if (closed && hit?.actions === permitted) return hit.row;
      const withMenu = {
        ...row,
        cells: {
          ...row.cells,
          _actions: (
            <KebabCell
              resource={resource}
              actions={permitted}
              openUid={closed ? null : actionMenuUid}
              setOpenUid={setActionMenuUid}
              onAction={onRowAction}
            />
          ),
        },
      };
      if (closed) closedRows.set(row, { actions: permitted, row: withMenu });
      return withMenu;
    });
  }, [
    baseRows,
    visible,
    actions,
    actionMenuUid,
    onRowAction,
    closedRows,
    rowActions,
  ]);

  // Columns including optional actions column
  const uiColumnsWithActions = useMemo<UIColumn[]>(
    () =>
      actions.length === 0
        ? uiColumns
        : [...uiColumns, { key: "_actions", label: "", width: "32px" }],
    [uiColumns, actions],
  );

  // Confirmation dialog
  const confirmMeta = confirmAction
    ? getActionMeta(confirmAction.actionId, confirmAction.resource, kind)
    : null;
  const isDestructive = confirmMeta?.confirm === "destructive";
  const confirmName = confirmAction?.resource.metadata.name ?? "";

  // Empty / loading state rows
  const emptyRows: UIRow[] = loading
    ? [
        {
          id: "__loading__",
          cells: Object.fromEntries(
            uiColumns.map((c) => [
              c.key,
              <span
                key={c.key}
                style={{
                  display: "block",
                  height: "12px",
                  width: "80px",
                  background: "var(--bg-elevated)",
                  borderRadius: "4px",
                  opacity: 0.6,
                }}
              />,
            ]),
          ),
        },
      ]
    : [];

  const finalRows = loading ? emptyRows : uiRows;

  return (
    <div className="space-y-4">
      {/* Page header — shown when not nested in a parent dashboard */}
      {!hideHeader && (
        <PageHeader title={title} description={itemCountText}>
          <button
            type="button"
            onClick={() => fetchResources()}
            style={{
              display: "flex",
              alignItems: "center",
              justifyContent: "center",
              width: "32px",
              height: "32px",
              border: "1px solid var(--border-primary)",
              borderRadius: "8px",
              background: "transparent",
              color: "var(--text-muted)",
              cursor: "pointer",
            }}
            title="Refresh"
            aria-label="Refresh"
          >
            <svg
              style={{
                width: "15px",
                height: "15px",
                animation: loading ? "spin 1s linear infinite" : "none",
              }}
              viewBox="0 0 16 16"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.5"
            >
              <path d="M14 8A6 6 0 1 1 8 2" />
              <path d="M14 2v4h-4" />
            </svg>
          </button>
          {canCreate && (
            <a
              href={createHref}
              style={{
                display: "inline-flex",
                alignItems: "center",
                gap: "6px",
                padding: "8px 16px",
                fontSize: "13px",
                fontWeight: 500,
                color: "var(--bg-base)",
                background: "var(--accent)",
                borderRadius: "9px",
                textDecoration: "none",
                border: "none",
                cursor: "pointer",
                whiteSpace: "nowrap",
              }}
            >
              New {title.replace(/s$/, "")}
            </a>
          )}
        </PageHeader>
      )}

      {/* Error state */}
      {error && <ErrorBanner message={error} />}
      {!loading && truncated && (
        <p role="status" className="text-sm text-warning">
          The cluster reached its list limit. Some resources may be missing.
          Choose a narrower namespace where possible.
        </p>
      )}

      {/* What a restored view could not honour, and what it changed beyond
          this table. Dismissible, but never auto-cleared: the user decides
          when they have read it. */}
      {restoreWarnings.length > 0 && (
        <div
          data-testid="saved-view-restore-notice"
          style={{
            display: "flex",
            alignItems: "flex-start",
            gap: "8px",
            padding: "8px 12px",
            marginBottom: "8px",
            borderRadius: "9px",
            fontSize: "12px",
            color: "var(--warning)",
            background: "color-mix(in srgb, var(--warning) 10%, transparent)",
            border:
              "1px solid color-mix(in srgb, var(--warning) 40%, transparent)",
          }}
        >
          <ul style={{ margin: 0, paddingLeft: "16px", flex: "1 1 auto" }}>
            {restoreWarnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
          <button
            type="button"
            data-testid="saved-view-restore-notice-dismiss"
            aria-label="Dismiss"
            onClick={() => {
              setRestoreWarnings([]);
            }}
            style={{
              background: "transparent",
              border: "none",
              color: "inherit",
              cursor: "pointer",
              display: "flex",
              padding: "4px",
            }}
          >
            <svg
              aria-hidden="true"
              width="12"
              height="12"
              viewBox="0 0 20 20"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
              strokeLinecap="round"
            >
              <path d="M5 5l10 10M15 5L5 15" />
            </svg>
          </button>
        </div>
      )}

      {/* Toolbar */}
      <div className="mb-4 flex flex-wrap items-center gap-2">
        <div className="min-w-[180px] max-w-[280px] flex-auto">
          <SearchBar
            value={search}
            onInput={(v) => {
              updateFilters((prev) => ({ ...prev, search: v }));
            }}
            placeholder={`Search ${title.toLowerCase()}...`}
          />
        </div>
        <SavedViews
          resourceKind={kind}
          current={viewState}
          onApply={applyView}
        />
        {showFilterChips && (
          <div className="flex flex-wrap items-center gap-1">
            {filterChips.map((chip) => {
              const val = chip.toLowerCase();
              const isActive = statusFilter === val;
              return (
                <button
                  key={chip}
                  type="button"
                  aria-pressed={isActive}
                  onClick={() => setStatusFilter(val)}
                  style={{
                    padding: "4px 12px",
                    borderRadius: "8px",
                    fontSize: "12px",
                    fontWeight: 500,
                    background: isActive ? "var(--bg-hover)" : "transparent",
                    border: `1px solid ${
                      isActive ? "var(--border-primary)" : "transparent"
                    }`,
                    color: isActive
                      ? "var(--text-primary)"
                      : "var(--text-muted)",
                    cursor: "pointer",
                    transition: "background 120ms ease, color 120ms ease",
                  }}
                >
                  {chip}
                </button>
              );
            })}
          </div>
        )}
        {large && (
          <button
            type="button"
            className="text-xs text-accent"
            onClick={() => setAll(!all)}
          >
            {all ? "Window large table" : "Show all loaded rows"}
          </button>
        )}
        {toolbarCount !== null && (
          <span
            data-testid="toolbar-count"
            style={{
              marginLeft: "auto",
              fontSize: "12px",
              color: "var(--text-muted)",
              fontFamily: "var(--font-mono, monospace)",
            }}
          >
            {toolbarCount}
          </span>
        )}
      </div>

      {/* ResourceTable — solid surface (bg-surface), glass rule: data = solid */}
      {finalRows.length === 0 && !loading ? (
        <div
          role="table"
          style={{
            background: "var(--bg-surface)",
            border: "1px solid var(--border-primary)",
            borderRadius: "16px",
            padding: "48px",
            textAlign: "center",
            color: "var(--text-muted)",
            fontSize: "13px",
          }}
        >
          {continueToken || truncated
            ? "No matches in the loaded pages."
            : error
              ? "List unavailable."
              : `No ${title.toLowerCase()} found`}
        </div>
      ) : (
        <ResourceTable
          columns={uiColumnsWithActions}
          rows={finalRows}
          immutableRows
          windowing={windowing}
          chevron
          sortKey={sortKey}
          sortDir={sortDir}
          onSort={handleSort}
          busy={loading}
        />
      )}

      {/* Load More */}
      {continueToken && !loading && (
        <div className="flex justify-center">
          <button
            type="button"
            onClick={() => fetchResources(true)}
            disabled={loadingMore}
            style={{
              padding: "8px 20px",
              fontSize: "13px",
              fontWeight: 500,
              color: "var(--text-muted)",
              background: "var(--bg-surface)",
              border: "1px solid var(--border-primary)",
              borderRadius: "9px",
              cursor: loadingMore ? "not-allowed" : "pointer",
              opacity: loadingMore ? 0.5 : 1,
            }}
          >
            {loadingMore ? "Loading..." : "Load more"}
          </button>
        </div>
      )}

      {/* Confirm Dialog */}
      {confirmAction && confirmMeta && (
        <ConfirmDialog
          title={`${confirmMeta.label} ${confirmAction.resource.metadata.name}`}
          message={confirmMeta.confirmMessage}
          confirmLabel={confirmMeta.label}
          danger={confirmMeta.danger}
          typeToConfirm={isDestructive ? confirmName : undefined}
          loading={actionLoading}
          onConfirm={() =>
            runAction(
              confirmAction.actionId,
              confirmAction.resource,
              confirmAction.params,
            )
          }
          onCancel={() => {
            setConfirmAction(null);
          }}
        />
      )}

      {/* Scale Dialog */}
      {scaleTarget && (
        <ScaleDialog
          resourceName={scaleTarget.metadata.name}
          currentReplicas={
            (scaleTarget.spec as { replicas?: number } | undefined)?.replicas
          }
          value={scaleValue}
          onValueChange={(v) => {
            setScaleValue(v);
          }}
          loading={actionLoading}
          onConfirm={() =>
            runAction("scale", scaleTarget, {
              replicas: scaleValue,
            })
          }
          onCancel={() => {
            setScaleTarget(null);
          }}
        />
      )}
    </div>
  );
}
