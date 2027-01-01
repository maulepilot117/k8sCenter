import { useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Timestamp } from "@/components/ui/Field.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/components/ui/ResourceTable.tsx";
import { ApiError } from "@/lib/api.ts";
import { listReceipts, type ReceiptPage } from "@/lib/change-api.ts";
import {
  clusterDisplayName,
  RECORDS_UNAVAILABLE,
  RECORDS_UNSUPPORTED,
  receiptHref,
  shortId,
} from "@/lib/change-copy.ts";
import { ChangeStateBadges } from "@/src/components/changes/ChangeStateBadges.tsx";
import { useStateRef } from "@/src/lib/use-state-ref.ts";

/**
 * The caller's own change receipts, newest first (GET /v1/changes). Receipts
 * shared with the caller are reachable by link only and are not listed here,
 * which the page says.
 *
 * While another page loads, the last page stays on screen and the pager
 * stays mounted with its buttons disabled, so the button a keyboard or
 * screen-reader user pressed keeps focus instead of being destroyed.
 *
 * The root element is identical during SSR and after hydration (the loading
 * state renders on the server), so there is no placeholder root to diverge.
 */

const ROOT_CLASS = "flex flex-col gap-5";
const PAGE_SIZE = 20;

/**
 * A pager button that stays focusable while inactive. A real `disabled`
 * attribute would blur the button the user just pressed (browsers move focus
 * off a control that becomes disabled), so inactivity is `aria-disabled`
 * plus a guarded handler.
 */
function PagerButton({
  label,
  inactive,
  onActivate,
}: {
  label: string;
  inactive: boolean;
  onActivate: () => void;
}) {
  return (
    <button
      type="button"
      aria-disabled={inactive}
      onClick={() => {
        if (!inactive) onActivate();
      }}
      className="cursor-pointer rounded-md border border-border-primary bg-transparent px-3 py-1.5 font-medium text-text-secondary aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
    >
      {label}
    </button>
  );
}

function listErrorText(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 503) return RECORDS_UNAVAILABLE;
    if (err.status === 404) return RECORDS_UNSUPPORTED;
  }
  return "Could not load your recorded changes.";
}

export default function ChangeReceiptList() {
  /** The page being requested. */
  const [requested, setPage, pageRef] = useStateRef(1);
  /** Bumped to re-request the same page (a retry after an error). */
  const [attempt, setReload] = useState(0);
  /**
   * The last page that loaded, with the page number it is. Kept while the
   * next one loads; the pager is always labelled from it, never from the
   * requested page, so a failed load cannot relabel the old rows.
   */
  const [shown, setShown] = useState<{
    data: ReceiptPage;
    page: number;
  } | null>(null);
  const [busy, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Navigation is relative to the page on screen. Asking for the page
  // already requested (after it failed) retries it.
  const anchor = useRef<{ after?: string; before?: string; total?: number }>(
    {},
  );
  const goTo = (n: number) => {
    const items = shown?.data.items;
    anchor.current =
      shown && n === shown.page + 1
        ? { after: items?.at(-1)?.operationId, total: shown.data.total }
        : shown && n === shown.page - 1
          ? { before: items?.[0]?.operationId, total: shown.data.total }
          : {};
    if (n === pageRef.current) setReload((r) => r + 1);
    else setPage(n);
  };

  useEffect(() => {
    document.title = "Recorded changes - k8sCenter";
    return () => {
      document.title = "k8sCenter";
    };
  }, []);

  // biome-ignore lint/correctness/useExhaustiveDependencies: `attempt` is a retry trigger bumped by goTo, not read by the effect
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    const { total, ...boundary } = anchor.current;
    listReceipts(
      { page: requested, pageSize: PAGE_SIZE, ...boundary },
      controller.signal,
    )
      .then((res) => {
        if (controller.signal.aborted) return;
        // Cursor positions and numbered pages drift when records arrive or
        // expire. Rebase once without a cursor and recover a removed last page.
        const last = Math.max(1, Math.ceil(res.total / PAGE_SIZE));
        if (requested > last || (total !== undefined && total !== res.total)) {
          anchor.current = {};
          if (requested > last) setPage(last);
          else setReload((r) => r + 1);
          return;
        }
        setShown({ data: res, page: requested });
        setError(null);
        setLoading(false);
      })
      .catch((err) => {
        if (controller.signal.aborted) return;
        setError(listErrorText(err));
        setLoading(false);
      });
    return () => controller.abort();
  }, [requested, attempt, setPage]);

  const data = shown?.data ?? null;
  const current = shown?.page ?? requested;
  const failed = error !== null;
  const pages = data ? Math.max(1, Math.ceil(data.total / PAGE_SIZE)) : 1;

  return (
    <div>
      <PageHeader
        title="Recorded changes"
        description="Your own recorded applies. Receipts shared with you open from their link and are not listed here."
      />
      <div className={ROOT_CLASS}>
        {busy && !data && (
          <p role="status" className="m-0 text-sm text-text-muted">
            Loading recorded changes…
          </p>
        )}

        {error && (
          <div role="alert">
            <Alert variant="error">{error}</Alert>
          </div>
        )}

        {data && !error && data.total === 0 && (
          <p className="m-0 text-sm text-text-secondary">
            No recorded changes yet.{" "}
            <a href="/tools/yaml-apply" className="font-medium text-accent">
              Apply YAML
            </a>{" "}
            with “Keep a record of this change” on to create one.
          </p>
        )}

        {data && !failed && data.items.length > 0 && (
          <section aria-label="Your recorded changes">
            <ResourceTable
              busy={busy}
              chevron={false}
              columns={[
                { key: "receipt", label: "Receipt", width: "110px" },
                { key: "state", label: "State", width: "2fr" },
                { key: "cluster", label: "Cluster" },
                {
                  key: "documents",
                  label: "Documents",
                  width: "90px",
                  align: "right",
                },
                { key: "recorded", label: "Recorded", width: "1.4fr" },
              ]}
              rows={data.items.map((r) => ({
                id: r.operationId,
                cells: {
                  receipt: (
                    <a
                      href={receiptHref(r.operationId)}
                      className="font-mono text-accent"
                      title={r.operationId}
                      aria-label={`Change receipt ${r.operationId}`}
                    >
                      {shortId(r.operationId)}
                    </a>
                  ),
                  state: (
                    <ChangeStateBadges
                      state={r.state}
                      verification={r.verification.state}
                    />
                  ),
                  cluster: (
                    <span className="text-text-secondary">
                      {clusterDisplayName(r.clusterId)}
                    </span>
                  ),
                  documents: (
                    <span className="tabular-nums text-text-secondary">
                      {r.documentCount}
                    </span>
                  ),
                  recorded: (
                    <span className="text-text-secondary">
                      <Timestamp iso={r.createdAt} />
                    </span>
                  ),
                },
              }))}
            />
          </section>
        )}

        {data && data.total > PAGE_SIZE && (
          <nav
            aria-label="Recorded changes pages"
            className="flex items-center justify-between gap-3 text-sm"
          >
            <PagerButton
              label="Previous"
              inactive={busy || current <= 1}
              onActivate={() => goTo(current - 1)}
            />
            <span role="status" className="text-text-muted">
              {busy
                ? `Loading page ${requested}…`
                : failed
                  ? `Could not load page ${requested} of ${pages}.`
                  : `Page ${current} of ${pages}`}
            </span>
            <PagerButton
              label="Next"
              inactive={busy || current >= pages}
              onActivate={() => goTo(current + 1)}
            />
          </nav>
        )}
      </div>
    </div>
  );
}
