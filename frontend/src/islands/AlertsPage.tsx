import {
  Fragment,
  type ReactNode,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Field } from "@/components/ui/Field.tsx";
import type { Tone } from "@/components/ui/glass/StatusBadge.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { Tabs } from "@/components/ui/Tabs.tsx";
import { apiGet } from "@/lib/api.ts";
import type { AlertEvent } from "@/lib/k8s-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { OperationsLink } from "@/src/components/ai/OperationsLink.tsx";
import { LOCAL_CLUSTER_ID, selectedCluster } from "@/src/lib/cluster.ts";
import { localOperationsPin } from "@/src/lib/operations-link.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const severityTone: Record<string, Tone> = {
  critical: "crit",
  warning: "warn",
  info: "info",
};

/** One tab's feed. The tabs load apart, so one never shows the other's state. */
interface Feed {
  alerts: AlertEvent[];
  loading: boolean;
  error: string | null;
}
const LOADING: Feed = { alerts: [], loading: true, error: null };

export default function AlertsPage() {
  const [activeTab, setActiveTab] = useState("active");
  const [active, setActive] = useState<Feed>(LOADING);
  const [history, setHistory] = useState<Feed>(LOADING);
  const [continueToken, setContinueToken] = useState<string | null>(null);
  const selected = useSignalValue(selectedCluster);
  // The selection is restored from localStorage, which the server cannot
  // read, so the remote-cluster notice waits for hydration.
  const isClient = useIsClient();
  const historyAbortRef = useRef<AbortController | null>(null);

  const fetchActive = useCallback(() => {
    apiGet<AlertEvent[]>("/v1/alerts")
      .then((res) =>
        setActive({ alerts: res.data ?? [], loading: false, error: null }),
      )
      .catch((err) =>
        setActive({
          alerts: [],
          loading: false,
          error: err.message ?? "Failed to fetch alerts",
        }),
      );
  }, []);

  /** Loads the newest page, or with a token appends the page after it. */
  const fetchHistory = useCallback((token?: string) => {
    historyAbortRef.current?.abort();
    const controller = new AbortController();
    historyAbortRef.current = controller;

    if (!token) setHistory(LOADING);
    const params = new URLSearchParams({ limit: "50" });
    if (token) params.set("continue", token);

    apiGet<{ items: AlertEvent[]; continue?: string }>(
      `/v1/alerts/history?${params}`,
      controller.signal,
    )
      .then((res) => {
        if (controller.signal.aborted) return;
        const items = res.data?.items ?? [];
        setHistory((h) => ({
          alerts: token ? [...h.alerts, ...items] : items,
          loading: false,
          error: null,
        }));
        setContinueToken(res.data?.continue ?? null);
      })
      .catch((err) => {
        if (controller.signal.aborted) return;
        setHistory((h) => ({
          alerts: h.alerts,
          loading: false,
          error: err.message ?? "Failed to fetch alert history",
        }));
      });
  }, []);

  useEffect(() => {
    fetchActive();
  }, [fetchActive]);

  useEffect(() => {
    if (activeTab === "history") fetchHistory();
    return () => historyAbortRef.current?.abort();
  }, [activeTab, fetchHistory]);

  return (
    <div>
      <PageHeader
        title="Alerts"
        description="Alerts that Alertmanager has sent to k8sCenter"
      >
        <Button
          variant="ghost"
          onClick={() =>
            activeTab === "active" ? fetchActive() : fetchHistory()
          }
        >
          Refresh
        </Button>
      </PageHeader>
      {/* /alerts and /alerts/history always read the local Alertmanager,
          whatever cluster is selected (R-8 KTD13). Say so, or a quiet local
          feed reads as a quiet remote cluster. */}
      {isClient && selected !== LOCAL_CLUSTER_ID && (
        <Alert variant="info" className="mb-4">
          These alerts come from the local cluster's Alertmanager, not the
          selected remote cluster. Alert rules on the remote are managed on the
          Alert rules page.
        </Alert>
      )}
      <Tabs
        activeTab={activeTab}
        onTabChange={setActiveTab}
        tabs={[
          {
            id: "active",
            label:
              active.alerts.length > 0
                ? `Active (${active.alerts.length})`
                : "Active",
            content: () => (
              <FeedPanel
                feed={active}
                emptyTitle="No active alerts"
                emptyText={
                  <>
                    Only alerts that Alertmanager sends to the k8sCenter webhook
                    appear here. Set it up in{" "}
                    <a
                      href="/alerting/settings"
                      className="text-brand hover:underline"
                    >
                      Alerting settings
                    </a>
                    .
                  </>
                }
              />
            ),
          },
          {
            id: "history",
            label: "History",
            content: () => (
              <>
                <FeedPanel
                  feed={history}
                  showStatus
                  emptyTitle="No alert history"
                  emptyText="Alerts stay here until they pass the retention period or the backend restarts."
                />
                {continueToken && !history.loading && (
                  <div className="mt-4 flex justify-center">
                    <Button
                      variant="secondary"
                      onClick={() => fetchHistory(continueToken)}
                    >
                      Load more
                    </Button>
                  </div>
                )}
              </>
            ),
          },
        ]}
      />
    </div>
  );
}

function FeedPanel({
  feed,
  emptyTitle,
  emptyText,
  showStatus = false,
}: {
  feed: Feed;
  emptyTitle: string;
  emptyText: ReactNode;
  showStatus?: boolean;
}) {
  if (feed.loading) {
    return (
      <p className="py-12 text-center text-sm text-text-muted">Loading…</p>
    );
  }
  return (
    <div className="mt-4 space-y-4">
      {feed.error && <ErrorBanner message={feed.error} />}
      {feed.alerts.length > 0 ? (
        <AlertTable alerts={feed.alerts} showStatus={showStatus} />
      ) : (
        !feed.error && (
          <div className="rounded-lg border border-border-primary bg-surface px-5 py-12 text-center">
            <p className="text-sm font-medium text-text-primary">
              {emptyTitle}
            </p>
            <p className="mt-1 text-sm text-text-muted">{emptyText}</p>
          </div>
        )
      )}
    </div>
  );
}

function When({ iso }: { iso?: string }) {
  if (!iso) return "—";
  return <span title={new Date(iso).toLocaleString()}>{timeAgo(iso)}</span>;
}

function AlertTable({
  alerts,
  showStatus,
}: {
  alerts: AlertEvent[];
  showStatus: boolean;
}) {
  const [expanded, setExpanded] = useState<string | null>(null);
  const columns = [
    "Alert",
    "Severity",
    "Namespace",
    ...(showStatus ? ["Status"] : []),
    "Started",
    ...(showStatus ? ["Resolved"] : []),
  ];

  return (
    <div className="overflow-x-auto rounded-2xl border border-border-primary bg-surface">
      <table className="w-full text-[13px]">
        <thead>
          <tr className="border-b border-border-subtle">
            {columns.map((c) => (
              <th
                key={c}
                className="px-4 py-3 text-left text-xs font-medium text-text-muted"
              >
                {c}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {alerts.map((alert) => {
            const open = expanded === alert.id;
            const { summary, description } = alert.annotations ?? {};
            return (
              <Fragment key={alert.id}>
                <tr
                  className="cursor-pointer border-b border-border-subtle hover:bg-hover"
                  onClick={() => setExpanded(open ? null : alert.id)}
                >
                  <td className="px-4 py-3">
                    {/* The row handles the click; the button makes it reachable by keyboard. */}
                    <button
                      type="button"
                      aria-expanded={open}
                      className="cursor-pointer text-left font-medium text-text-primary"
                    >
                      {alert.alertName}
                    </button>
                  </td>
                  <td className="px-4 py-3">
                    <StatusBadge
                      label={alert.severity || "unknown"}
                      tone={severityTone[alert.severity] ?? "neutral"}
                    />
                  </td>
                  <td className="px-4 py-3 text-text-secondary">
                    {alert.namespace || "—"}
                  </td>
                  {showStatus && (
                    <td className="px-4 py-3">
                      <StatusBadge
                        label={
                          alert.status === "firing" ? "Firing" : "Resolved"
                        }
                        tone={alert.status === "firing" ? "crit" : "ok"}
                      />
                    </td>
                  )}
                  <td className="px-4 py-3 text-text-secondary">
                    <When iso={alert.startsAt} />
                  </td>
                  {showStatus && (
                    <td className="px-4 py-3 text-text-secondary">
                      <When iso={alert.resolvedAt} />
                    </td>
                  )}
                </tr>
                {open && (
                  <tr className="border-b border-border-subtle">
                    <td
                      colSpan={columns.length}
                      className="bg-elevated px-4 py-4"
                    >
                      <dl className="m-0 space-y-3">
                        {summary && <Field label="Summary" value={summary} />}
                        {description && (
                          <Field label="Description" value={description} />
                        )}
                        <Field
                          label="Labels"
                          mono
                          value={Object.entries(alert.labels)
                            .map(([k, v]) => `${k}=${v}`)
                            .join(", ")}
                        />
                      </dl>
                      {alert.id && (
                        <OperationsLink
                          pin={localOperationsPin}
                          scope={{
                            alert: alert.id,
                            namespace: alert.namespace || undefined,
                          }}
                        />
                      )}
                    </td>
                  </tr>
                )}
              </Fragment>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
