import { useCallback, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import Segmented from "@/components/ui/form/Segmented.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { apiGet } from "@/lib/api.ts";
import {
  type MetricRequest,
  useMetricSeries,
} from "@/lib/hooks/use-metric-series.ts";
import { useReadScope } from "@/lib/hooks/use-read-scope.ts";
import MonitoringPanel from "./MonitoringPanel.tsx";
import {
  type Dashboard,
  listResources,
  ranges,
  readPanels,
} from "./monitoring-panels.ts";
import PromQLAdminGate from "./PromQLAdminGate.tsx";

const selectClass =
  "min-w-0 max-w-full rounded-lg border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary";
const unavailable =
  "Prometheus is unavailable for this cluster. Check the monitoring configuration.";
function Loading() {
  return (
    <div className="flex justify-center p-10" role="status">
      <Spinner className="text-brand" />{" "}
      <span className="sr-only">Loading dashboards</span>
    </div>
  );
}

function Panels({
  dashboard,
  kind,
  name,
  namespace,
}: {
  dashboard: Dashboard;
  kind: string;
  name: string;
  namespace: string;
}) {
  const [range, setRange] = useState("1h");
  const [live, setLive] = useState(true);
  const load = useCallback(
    (request: MetricRequest) =>
      readPanels(dashboard, { namespace, [kind]: name }, range, request),
    [dashboard, kind, name, namespace, range],
  );
  const result = useMetricSeries(
    dashboard.uid + range,
    name,
    namespace,
    live ? 30000 : 0,
    load,
  );
  const snapshot = result?.data?.[0];
  if (result && !result.available) return <ErrorBanner message={unavailable} />;
  const hasTrend = dashboard.panels.some((p) => p.type === "timeseries");
  return (
    <>
      <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          {hasTrend && (
            <Segmented
              options={Object.keys(ranges)}
              value={range}
              onChange={setRange}
            />
          )}
          <span className="text-xs text-text-muted">
            {snapshot &&
              `Updated ${new Date(snapshot.end).toLocaleTimeString()}`}
          </span>
        </div>
        <Button variant="secondary" size="sm" onClick={() => setLive(!live)}>
          {live ? "Pause auto-refresh (30s)" : "Resume auto-refresh"}
        </Button>
      </div>
      {snapshot ? (
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-12">
          {snapshot.panels.map((result) => {
            const { panel } = result;
            const compact =
              panel.gridPos.w === 6 ||
              ((kind === "node" || kind === "pvc") &&
                panel.type !== "timeseries");
            const span =
              panel.gridPos.w === 24
                ? "sm:col-span-2 xl:col-span-12"
                : compact
                  ? "xl:col-span-3"
                  : "xl:col-span-6";
            return (
              <div key={panel.id} className={`min-w-0 ${span}`}>
                <MonitoringPanel
                  result={result}
                  start={snapshot.start}
                  end={snapshot.end}
                />
              </div>
            );
          })}
        </div>
      ) : (
        <Loading />
      )}
    </>
  );
}

function Detail({ dashboard, kind }: { dashboard: Dashboard; kind: string }) {
  const [namespace, setNamespace] = useState("");
  const [name, setName] = useState("");
  const load = useCallback(
    (request: MetricRequest) => listResources(kind, request),
    [kind],
  );
  const resources = useMetricSeries(
    "dashboard-resources",
    kind,
    undefined,
    60000,
    load,
  );
  const items = resources?.data;
  // Pin the initial choice so a new alphabetically earlier resource cannot
  // silently replace the workload being watched on the next refresh.
  useEffect(() => {
    if (name || !items?.length) return;
    const first = namespace
      ? items.find((item) => item.namespace === namespace)
      : items[0];
    if (first) {
      setNamespace(first.namespace);
      setName(first.name);
    }
  }, [items, name, namespace]);
  if (resources && !resources.available)
    return (
      <ErrorBanner
        message={`Could not load ${kind} metrics for this cluster.`}
      />
    );
  if (!items) return <Loading />;
  if (!items.length)
    return (
      <p className="text-sm text-text-secondary">
        Prometheus has no {kind} metrics for this cluster.
      </p>
    );
  const namespaces = Array.from(new Set(items.map((r) => r.namespace)));
  const ns = namespace || namespaces[0];
  const names = items.filter((r) => r.namespace === ns).map((r) => r.name);
  const selected = name || names[0];
  const label = dashboard.title
    .replace(/^KubeCenter: /, "")
    .replace(/ Detail$/, "");
  return (
    <>
      <div className="mb-4 flex flex-wrap items-center gap-3">
        {kind !== "node" && (
          <select
            aria-label="Namespace"
            className={selectClass}
            value={ns}
            onChange={(e) => {
              setNamespace(e.target.value);
              setName("");
            }}
          >
            {!namespaces.includes(ns) && (
              <option value={ns}>{ns} (unavailable)</option>
            )}
            {namespaces.map((n) => (
              <option key={n}>{n}</option>
            ))}
          </select>
        )}
        <select
          aria-label={label}
          className={selectClass}
          value={selected ?? ""}
          onChange={(e) => {
            setNamespace(ns);
            setName(e.target.value);
          }}
        >
          {name && !names.includes(name) && (
            <option value={name}>{name} (unavailable)</option>
          )}
          {names.map((n) => (
            <option key={n}>{n}</option>
          ))}
        </select>
      </div>
      {kind === "pvc" && (
        <p className="mb-3 text-xs text-text-secondary">
          Capacity comes from the bound volume and may not be an enforced quota.
          Usage counts allocated blocks in this claim. The read-only collector
          scans every five minutes. Claims without a recent scan show “Not
          measured”.
        </p>
      )}
      {selected && names.includes(selected) ? (
        <Panels
          dashboard={dashboard}
          kind={kind}
          namespace={ns}
          name={selected}
        />
      ) : (
        <p>Choose an available {label}.</p>
      )}
    </>
  );
}

function Gallery({ onRetry }: { onRetry: () => void }) {
  const scope = useReadScope();
  const [uid, setUid] = useState("");
  const [catalog, setCatalog] = useState<{
    scope: typeof scope;
    boards?: Dashboard[];
    error?: string;
  }>();
  useEffect(() => {
    if (scope.signedOut || scope.signal.aborted) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([scope.signal, controller.signal]);
    apiGet<Dashboard[]>("/v1/monitoring/dashboards/bundled", {
      clusterId: scope.clusterId,
      signal,
    })
      .then(({ data }) => {
        if (!signal.aborted) setCatalog({ scope, boards: data });
      })
      .catch((err) => {
        if (!signal.aborted)
          setCatalog({
            scope,
            error: err.message ?? "Could not load dashboards",
          });
      });
    return () => controller.abort();
  }, [scope]);
  if (catalog?.scope !== scope) return <Loading />;
  if (catalog.error || !catalog.boards?.length)
    return (
      <div className="space-y-3">
        <ErrorBanner message={catalog.error ?? "No bundled dashboards found"} />
        <Button onClick={onRetry}>Retry</Button>
      </div>
    );
  const boards = catalog.boards;
  const active = boards.find((d) => d.uid === uid) ?? boards[0];
  const kind = active.templating?.list.at(-1)?.name;
  return (
    <div className="mt-4">
      <div
        role="group"
        aria-label="Dashboard"
        className="mb-5 flex flex-wrap gap-2"
      >
        {boards.map((d) => (
          <Button
            key={d.uid}
            size="sm"
            variant={active.uid === d.uid ? "primary" : "secondary"}
            aria-pressed={active.uid === d.uid}
            onClick={() => setUid(d.uid)}
          >
            {d.title.replace(/^KubeCenter: /, "").replace(/ Detail$/, "")}
          </Button>
        ))}
      </div>
      {kind ? (
        <Detail key={active.uid} dashboard={active} kind={kind} />
      ) : (
        <Panels dashboard={active} kind="" namespace="" name="" />
      )}
    </div>
  );
}

export default function MonitoringDashboards() {
  const [retry, setRetry] = useState(0);
  return (
    <PromQLAdminGate>
      <Gallery key={retry} onRetry={() => setRetry((v) => v + 1)} />
    </PromQLAdminGate>
  );
}
