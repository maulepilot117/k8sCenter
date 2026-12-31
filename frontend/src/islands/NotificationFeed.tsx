import {
  type ChangeEvent,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import {
  NotifContext,
  SeverityDot,
} from "@/components/ui/NotifCenterBadges.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { notifApi } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { notifActionUrl } from "@/lib/notif-action.ts";
import type { AppNotification } from "@/lib/notif-center-types.ts";
import {
  NOTIF_SEVERITIES,
  NOTIF_SOURCES,
  SOURCE_LABELS,
} from "@/lib/notif-center-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { useWsRefetch } from "@/lib/useWsRefetch.ts";
import {
  CursorPages,
  PageMode,
  type PageScope,
  ScopedPages,
  usePageRequest,
} from "@/src/components/ui/CursorPaging.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const PAGE_SIZE = 25;

const COLUMNS: Column[] = [
  { key: "severity", label: "", width: "8px" },
  { key: "source", label: "Source", width: "128px" },
  { key: "title", label: "Title", width: "minmax(0, 1fr)" },
  { key: "time", label: "Time", width: "96px", align: "right" },
];

const SELECT_CLASS =
  "rounded-md border border-border-primary bg-surface px-2 py-1.5 text-[13px] text-text-primary";

interface FeedQuery {
  page: number;
  source: string;
  severity: string;
  read: string;
}

export default function NotificationFeed() {
  return (
    <ScopedPages>{(scope) => <NotificationFeedBody {...scope} />}</ScopedPages>
  );
}

function NotificationFeedBody({ clusterId, signal: session }: PageScope) {
  const startRequest = usePageRequest(session);
  const [history] = useState(() => new CursorPages());
  const [more, setMore] = useState(false);
  const isClient = useIsClient();
  const [notifications, setNotifications] = useState<AppNotification[]>([]);
  const [total, setTotal] = useState<number | null>(null);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [page, setPage] = useState(0);
  const [filterSource, setFilterSource] = useState<string>("all");
  const [filterSeverity, setFilterSeverity] = useState<string>("all");
  const [filterRead, setFilterRead] = useState<string>("all");
  const fetchSeq = useRef(0); // sequence counter to discard stale fetch results
  const mounted = useRef(true);

  // The live-update refetch runs long after the render that registered it,
  // so it reads the filters and page as they are when it fires.
  const queryRef = useLatest<FeedQuery>({
    page,
    source: filterSource,
    severity: filterSeverity,
    read: filterRead,
  });

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      ++fetchSeq.current;
    };
  }, []);

  const fetchData = useCallback(
    async (query: FeedQuery) => {
      const seq = ++fetchSeq.current;
      const signal = startRequest();
      try {
        const cursor = history.cursor(query.page);
        const params: Record<string, string | number> = {
          limit: PAGE_SIZE,
          ...(cursor === undefined
            ? { offset: query.page * PAGE_SIZE }
            : { cursor }),
        };
        if (query.source !== "all") params.source = query.source;
        if (query.severity !== "all") {
          params.severity = query.severity;
        }
        if (query.read !== "all") params.read = query.read;

        const res = await notifApi.list(
          params as unknown as Parameters<typeof notifApi.list>[0],
          { clusterId, signal },
        );
        if (seq !== fetchSeq.current || !mounted.current || signal.aborted)
          return; // stale response
        history.record(query.page, res.metadata?.continue);
        const count = res.metadata?.total;
        if (
          count !== undefined &&
          query.page > 0 &&
          query.page * PAGE_SIZE >= count
        ) {
          setPage(0);
          return;
        }
        setMore(!!res.metadata?.continue);
        setNotifications(res.data ?? []);
        setTotal(res.metadata?.total ?? null);
        setFailed(false);
      } catch {
        if (seq !== fetchSeq.current || !mounted.current || signal.aborted)
          return;
        setNotifications([]);
        setTotal(0);
        setFailed(true);
      } finally {
        if (seq === fetchSeq.current && mounted.current && !signal.aborted)
          setLoading(false);
      }
    },
    [history, clusterId, startRequest],
  );

  // Fetch on mount + re-fetch when filters or page change
  useEffect(() => {
    if (!IS_BROWSER) return;
    setLoading(true);
    fetchData({
      page,
      source: filterSource,
      severity: filterSeverity,
      read: filterRead,
    });
  }, [filterSource, filterSeverity, filterRead, page, fetchData]);

  // Live WS updates with 2s debounce
  useWsRefetch(
    () => fetchData(queryRef.current),
    [["notif-feed", "notifications", ""]],
    2000,
  );

  function resetAndFilter() {
    ++fetchSeq.current;
    history.reset();
    setPage(0);
  }

  function handleSourceChange(e: ChangeEvent<HTMLSelectElement>) {
    setFilterSource(e.currentTarget.value);
    resetAndFilter();
  }

  function handleSeverityChange(e: ChangeEvent<HTMLSelectElement>) {
    setFilterSeverity(e.currentTarget.value);
    resetAndFilter();
  }

  function handleReadChange(e: ChangeEvent<HTMLSelectElement>) {
    setFilterRead(e.currentTarget.value);
    resetAndFilter();
  }

  const user = useSignalValue(useAuth().user);
  const isAdmin = !!user?.roles?.includes("admin");

  function markRead(n: AppNotification) {
    // Fire-and-forget markRead with keepalive so it survives page navigation
    if (!n.read) {
      notifApi.markReadQuiet(n.id).catch(() => {});
      // Optimistic read-state update
      setNotifications((prev) =>
        prev.map((item) => (item.id === n.id ? { ...item, read: true } : item)),
      );
    }
  }

  function handleRowClick(n: AppNotification) {
    markRead(n);
    const href = notifActionUrl(n, { isAdmin });
    if (href) {
      globalThis.location.href = href;
    }
  }

  if (!isClient) return null;

  const start = page * PAGE_SIZE;
  const end =
    total === null
      ? start + notifications.length
      : Math.min(start + PAGE_SIZE, total);
  const hasNext = total === null ? more : end < total;
  const hasPrev = page > 0;

  const filtered =
    filterSource !== "all" || filterSeverity !== "all" || filterRead !== "all";

  return (
    <div>
      <PageHeader
        title="Notifications"
        description="Events from the cluster and k8sCenter that you have access to"
      />

      <div className="mb-4 flex flex-wrap items-center gap-4">
        <label className="flex items-center gap-2 text-xs text-text-muted">
          Source
          <select
            value={filterSource}
            onChange={handleSourceChange}
            className={SELECT_CLASS}
          >
            <option value="all">All</option>
            {NOTIF_SOURCES.map((s) => (
              <option key={s} value={s}>
                {SOURCE_LABELS[s]}
              </option>
            ))}
          </select>
        </label>

        <label className="flex items-center gap-2 text-xs text-text-muted">
          Severity
          <select
            value={filterSeverity}
            onChange={handleSeverityChange}
            className={SELECT_CLASS}
          >
            <option value="all">All</option>
            {NOTIF_SEVERITIES.map((s) => (
              <option key={s} value={s}>
                {s.charAt(0).toUpperCase() + s.slice(1)}
              </option>
            ))}
          </select>
        </label>

        <label className="flex items-center gap-2 text-xs text-text-muted">
          Status
          <select
            value={filterRead}
            onChange={handleReadChange}
            className={SELECT_CLASS}
          >
            <option value="all">All</option>
            <option value="read">Read</option>
            <option value="unread">Unread</option>
          </select>
        </label>
      </div>

      {loading ? (
        <p role="status" className="py-12 text-center text-sm text-text-muted">
          Loading…
        </p>
      ) : failed ? (
        <div className="flex flex-col items-start gap-2">
          <div role="alert" className="w-full">
            <Alert variant="error">Could not load notifications.</Alert>
          </div>
          <Button
            variant="secondary"
            size="sm"
            onClick={() => {
              setLoading(true);
              fetchData(queryRef.current);
            }}
          >
            Retry
          </Button>
        </div>
      ) : notifications.length === 0 ? (
        <p className="py-12 text-center text-sm text-text-muted">
          {filtered
            ? "No notifications match these filters"
            : "No notifications yet"}
        </p>
      ) : (
        <ResourceTable
          columns={COLUMNS}
          chevron={false}
          rows={notifications.map((n) => {
            const href = notifActionUrl(n, { isAdmin });
            return {
              id: n.id,
              onClick: () => handleRowClick(n),
              cells: {
                severity: <SeverityDot severity={n.severity} read={n.read} />,
                source: (
                  <span className="text-text-secondary">
                    {SOURCE_LABELS[n.source] ?? n.source}
                  </span>
                ),
                title: (
                  <div
                    className={
                      n.read
                        ? "text-text-muted"
                        : "font-medium text-text-primary"
                    }
                  >
                    {href ? (
                      <a
                        href={href}
                        className="text-accent hover:underline"
                        onClick={(e) => {
                          e.stopPropagation();
                          markRead(n);
                        }}
                      >
                        {n.title}
                      </a>
                    ) : (
                      n.title
                    )}
                    <NotifContext n={n} />
                  </div>
                ),
                time: n.createdAt ? (
                  <time
                    dateTime={n.createdAt}
                    title={n.createdAt}
                    className="whitespace-nowrap tabular-nums text-text-muted"
                  >
                    {timeAgo(n.createdAt)}
                  </time>
                ) : (
                  "—"
                ),
              },
            };
          })}
        />
      )}

      {!loading &&
        !failed &&
        ((total ?? notifications.length) > 0 || hasPrev) && (
          <div className="mt-4 flex flex-wrap items-center justify-between text-[13px] text-text-muted">
            <span className="tabular-nums">
              {total === null ? (
                <>Page {page + 1}</>
              ) : (
                <>
                  Showing {Math.min(start + 1, total)}-{end} of {total}
                </>
              )}
            </span>
            <PageMode
              page={page + 1}
              pages={
                total === null
                  ? null
                  : Math.max(1, Math.ceil(total / PAGE_SIZE))
              }
              go={(target, exact) => {
                ++fetchSeq.current;
                history.reset(exact);
                setPage(target - 1);
                if (target === page + 1) {
                  setLoading(true);
                  fetchData(queryRef.current);
                }
              }}
            />
            {(hasPrev || hasNext) && (
              <div className="flex gap-2">
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={!hasPrev}
                  onClick={() => setPage(page - 1)}
                >
                  Previous
                </Button>
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={!hasNext}
                  onClick={() => setPage(page + 1)}
                >
                  Next
                </Button>
              </div>
            )}
          </div>
        )}
    </div>
  );
}
