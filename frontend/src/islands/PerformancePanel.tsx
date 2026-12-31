import {
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
} from "react";
import { Area, AreaChart } from "recharts";
import {
  ChartTooltip,
  TimeXAxis,
  ValueYAxis,
} from "@/components/charts/ChartAxes.tsx";
import ChartFrame from "@/components/charts/ChartFrame.tsx";
import {
  AXIS_CHART_PROPS,
  CHART_TOKENS,
  formatValue,
  HOUR,
  type ValueUnit,
} from "@/components/charts/chart-theme.ts";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { apiGet } from "@/lib/api.ts";
import { QUERIES } from "@/src/lib/performance-queries.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useStateRef } from "@/src/lib/use-state-ref.ts";

interface PerformancePanelProps {
  kind: string;
  name: string;
  namespace?: string;
}

interface MetricSeries {
  metric: Record<string, string>;
  values: [number, string][];
}

interface QueryRangeResult {
  slug?: string;
  query?: string;
  resultType: string;
  result: MetricSeries[];
}

export { hasPerformanceMetrics } from "@/src/lib/performance-queries.ts";

const HUBBLE_HINT =
  "These charts read Hubble flow metrics by destination namespace. Prometheus has none for this namespace: Hubble metrics need a destination context (for example flow:destinationContext=namespace) for this view to have data.";

/** Shown in place of the charts when every query came back empty, for kinds
 * whose metrics depend on something a cluster may not export. */
const EMPTY_HINTS: Record<string, string> = {
  networkpolicies: HUBBLE_HINT,
  ciliumnetworkpolicies: HUBBLE_HINT,
  endpoints:
    "These charts count the addresses in the Service's EndpointSlices, from kube-state-metrics. Prometheus has no EndpointSlice data for this object.",
};

interface Resource {
  kind: string;
  name: string;
  namespace?: string;
}

interface ChartData {
  title: string;
  unit: ValueUnit;
  start: number;
  end: number;
  values: { time: number; value: number }[];
  loading: boolean;
  error: string | null;
}

const REFRESH_OPTIONS = [
  { label: "5s", value: 5_000 },
  { label: "10s", value: 10_000 },
  { label: "30s", value: 30_000 },
  { label: "1m", value: 60_000 },
  { label: "5m", value: 300_000 },
  { label: "Off", value: 0 },
];

export default function PerformancePanel({
  kind,
  name,
  namespace,
}: PerformancePanelProps) {
  const isClient = useIsClient();
  const [charts, setCharts, chartsRef] = useStateRef<ChartData[]>([]);
  const [monAvailable, setMonAvailable] = useState<boolean | null>(null);
  const [refreshInterval, setRefreshInterval, refreshIntervalRef] =
    useStateRef(30_000);
  const intervalRef = useRef<ReturnType<typeof setInterval> | undefined>(
    undefined,
  );
  // Bumped whenever the resource changes or the panel unmounts: a response
  // that arrives after that belongs to a resource no longer on screen.
  const generationRef = useRef(0);
  const activeRef = useRef<{ resource: Resource; generation: number } | null>(
    null,
  );
  const startInterval = useCallback(
    (resource: Resource, generation: number) => {
      if (intervalRef.current) clearInterval(intervalRef.current);
      if (refreshIntervalRef.current > 0) {
        intervalRef.current = setInterval(
          () => loadMetricsRef.current(resource, generation),
          refreshIntervalRef.current,
        );
      }
    },
    [],
  );

  useEffect(() => {
    const resource = { kind, name, namespace };
    // Another resource: none of the charts on screen are its data.
    setCharts([]);
    const generation = ++generationRef.current;
    activeRef.current = { resource, generation };

    // Check monitoring availability, then start auto-refresh
    apiGet<{ prometheus: { available: boolean } }>("/v1/monitoring/status")
      .then((res) => {
        if (generation !== generationRef.current) return;
        setMonAvailable(res.data.prometheus.available);
        if (res.data.prometheus.available) {
          loadMetricsRef.current(resource, generation);
          startInterval(resource, generation);
        }
      })
      .catch(() => {
        if (generation !== generationRef.current) return;
        setMonAvailable(false);
      });

    return () => {
      generationRef.current++;
      if (intervalRef.current) clearInterval(intervalRef.current);
    };
  }, [kind, name, namespace, startInterval]);

  async function loadMetrics(
    { kind, name, namespace }: Resource,
    generation: number,
  ) {
    const slugDefs = QUERIES[kind];
    if (!slugDefs || generation !== generationRef.current) return;

    const now = new Date();
    const endMs = now.getTime();
    const startMs = endMs - HOUR;
    const end = now.toISOString();
    const start = new Date(startMs).toISOString();
    const step = "60s";

    const initial: ChartData[] = slugDefs.map((t) => ({
      title: t.title,
      unit: t.unit,
      start: startMs,
      end: endMs,
      values: [],
      loading: true,
      error: null,
    }));
    // Spinners only on the first load. A refresh keeps the last results on
    // screen until the new ones arrive, so the charts (or the "No Metric
    // Data" message) don't blink every refresh interval.
    if (chartsRef.current.length === 0) setCharts(initial);

    // For nodes, resolve the internal IP so the backend slug can match
    // node-exporter metrics (which use instance=IP:9100, not node name).
    // Uses the RBAC-gated slug endpoint instead of raw PromQL.
    let nodeInstance = "";
    if (kind === "nodes") {
      try {
        const nodeInfoRes = await apiGet<QueryRangeResult>(
          `/v1/monitoring/queries/nodes/info?name=${encodeURIComponent(name)}`,
        );
        const results = nodeInfoRes.data?.result;
        if (results && results.length > 0) {
          const ip = results[0].metric?.internal_ip;
          if (ip) nodeInstance = `${ip}:9100`;
        }
      } catch {
        // Fall back to name-based matching — node-exporter may use the node name
        nodeInstance = `${name}`;
      }
    }

    // Determine the effective name param for node slugs: use the resolved
    // node-exporter instance (IP:9100) when available, otherwise the node name.
    const effectiveName =
      kind === "nodes" && nodeInstance ? nodeInstance : name;

    const results = await Promise.allSettled(
      slugDefs.map(async (t, i) => {
        // For namespaces, the name IS the namespace — pass as name param only.
        const params = new URLSearchParams({ start, end, step });
        if (kind === "namespaces") {
          params.set("name", name);
        } else {
          params.set("name", effectiveName);
          if (namespace) params.set("namespace", namespace);
        }

        const res = await apiGet<QueryRangeResult>(
          `/v1/monitoring/queries/${t.slug}?${params}`,
        );

        const values =
          res.data.result?.[0]?.values?.map(([ts, val]: [number, string]) => ({
            time: ts * 1000,
            value: parseFloat(val) * (t.scale ?? 1),
          })) || [];

        return { index: i, values };
      }),
    );

    const updated = [...initial];
    for (const r of results) {
      if (r.status === "fulfilled") {
        updated[r.value.index] = {
          ...updated[r.value.index],
          values: r.value.values,
          loading: false,
        };
      } else {
        const idx = results.indexOf(r);
        updated[idx] = {
          ...updated[idx],
          loading: false,
          error: "Query failed",
        };
      }
    }
    // The resource changed while the queries were in flight.
    if (generation !== generationRef.current) return;
    setCharts(updated);
  }
  const loadMetricsRef = useLatest(loadMetrics);

  if (!isClient) return null;

  if (monAvailable === null) {
    return (
      <div className="flex justify-center p-12">
        <Spinner className="text-brand" />
      </div>
    );
  }

  if (!monAvailable) {
    return (
      <div className="p-12 text-center text-sm text-text-muted">
        <p className="text-lg font-medium text-text-muted">
          Monitoring Not Available
        </p>
        <p className="mt-2">Prometheus was not detected in this cluster.</p>
      </div>
    );
  }

  if (!QUERIES[kind]) {
    return (
      <div className="p-12 text-center text-sm text-text-muted">
        <p className="text-lg font-medium text-text-muted">
          No Metrics Available
        </p>
        <p className="mt-1">
          Metrics are not configured for this resource type.
        </p>
      </div>
    );
  }

  // A grid of "No data" cards says nothing the single message below doesn't.
  const allEmpty =
    charts.length > 0 &&
    charts.every((c) => !c.loading && !c.error && c.values.length === 0);

  return (
    <div className="p-4">
      {/* Refresh interval selector */}
      <div className="mb-4 flex items-center justify-end gap-2">
        <svg
          className="h-4 w-4 text-text-muted"
          viewBox="0 0 16 16"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.5"
        >
          <circle cx="8" cy="8" r="6" />
          <path d="M8 4v4l2.5 1.5" />
        </svg>
        <select
          value={refreshInterval}
          onChange={(e) => {
            const next = Number(e.currentTarget.value);
            setRefreshInterval(next);
            const active = activeRef.current;
            if (active) startInterval(active.resource, active.generation);
          }}
          className="rounded-md border border-border-primary bg-surface px-2 py-1 text-xs text-text-secondary text-text-secondary"
        >
          {REFRESH_OPTIONS.map((opt) => (
            <option key={opt.value} value={opt.value}>
              {opt.label}
            </option>
          ))}
        </select>
      </div>
      {allEmpty ? (
        <div className="p-12 text-center text-sm text-text-muted">
          <p className="text-lg font-medium text-text-muted">No Metric Data</p>
          <p className="mt-1">
            {EMPTY_HINTS[kind] ??
              "Prometheus returned no data for this resource in the last hour."}
          </p>
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
          {charts.map((chart) => (
            <div
              key={chart.title}
              className="rounded-lg border border-border-primary bg-surface p-4"
            >
              <h3 className="mb-3 text-sm font-medium text-text-secondary">
                {chart.title}
              </h3>
              {chart.loading ? (
                <div className="flex h-[232px] items-center justify-center">
                  <Spinner size="sm" className="text-brand" />
                </div>
              ) : chart.error ? (
                <div className="flex h-[232px] items-center justify-center text-sm text-error">
                  {chart.error}
                </div>
              ) : chart.values.length === 0 ? (
                <div className="flex h-[232px] items-center justify-center text-sm text-text-muted">
                  No data
                </div>
              ) : (
                <MiniChart chart={chart} />
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

/** The big readout above a chart: the latest value, to a useful precision. */
function readout(value: number, unit: ValueUnit): string {
  if (unit !== "number") return formatValue(value, unit);
  if (value < 1) return value.toFixed(3);
  return value < 100 ? value.toFixed(1) : Math.round(value).toString();
}

/** One metric over the queried hour, with time and value axes and a tooltip. */
function MiniChart({ chart }: { chart: ChartData }) {
  const gradientId = `area-${useId()}`;
  const { title, unit, start, end, values } = chart;
  const plotted = useMemo(() => values.map((v) => v.value), [values]);
  const latest = values[values.length - 1].value;

  return (
    <div>
      <div className="mb-1 text-right text-lg font-semibold leading-7 text-text-primary">
        {readout(latest, unit)}
      </div>
      <ChartFrame
        preset="axis"
        kind="metric"
        label={`${title} over the last hour`}
      >
        <AreaChart {...AXIS_CHART_PROPS} data={values}>
          <defs>
            <linearGradient id={gradientId} x1="0" y1="0" x2="0" y2="1">
              <stop
                offset="0%"
                stopColor={CHART_TOKENS.line}
                stopOpacity={0.3}
              />
              <stop
                offset="100%"
                stopColor={CHART_TOKENS.line}
                stopOpacity={0}
              />
            </linearGradient>
          </defs>
          <TimeXAxis dataKey="time" start={start} end={end} />
          <ValueYAxis unit={unit} values={plotted} />
          <Area
            dataKey="value"
            name={title}
            type="linear"
            stroke={CHART_TOKENS.line}
            strokeWidth={2}
            fill={`url(#${gradientId})`}
            isAnimationActive={false}
            dot={values.length === 1}
          />
          <ChartTooltip unit={unit} rangeMs={end - start} />
        </AreaChart>
      </ChartFrame>
    </div>
  );
}
