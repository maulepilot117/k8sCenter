import { apiGet } from "@/lib/api.ts";
import type { MetricRequest } from "@/lib/hooks/use-metric-series.ts";

export interface Dashboard {
  uid: string;
  title: string;
  templating?: { list: { name: string }[] };
  panels: Panel[];
}
export interface Panel {
  id: number;
  title: string;
  type: "stat" | "gauge" | "bargauge" | "timeseries";
  gridPos: { w: number };
  targets: { expr: string; legendFormat?: string }[];
  fieldConfig: {
    defaults: {
      unit?: string;
      noValue?: string;
      thresholds?: { steps: { color: string; value: number | null }[] };
    };
  };
}
type Sample = [number, string];
interface Result {
  metric: Record<string, string>;
  value?: Sample;
  values?: Sample[];
}
export interface Series {
  key: string;
  label: string;
  points: [number, number | null][];
}
export interface PanelResult {
  panel: Panel;
  series: Series[];
  error?: string;
}
export const ranges: Record<string, number> = {
  "15m": 900,
  "1h": 3600,
  "6h": 21600,
};

const resources: Record<string, [string, string]> = {
  node: ["kube_node_info", "node"],
  pod: ["kube_pod_info", "pod"],
  deployment: ["kube_deployment_spec_replicas", "deployment"],
  daemonset: ["kube_daemonset_status_desired_number_scheduled", "daemonset"],
  statefulset: ["kube_statefulset_replicas", "statefulset"],
  pvc: [
    'kube_persistentvolumeclaim_info{volumename!="",volumemode!="Block"}',
    "persistentvolumeclaim",
  ],
};

async function query(params: URLSearchParams, request: MetricRequest) {
  const path = params.has("start") ? "query_range" : "query";
  const { data } = await apiGet<{ result: Result[] }>(
    `/v1/monitoring/${path}?${params}`,
    request,
  );
  return data.result ?? [];
}

// Only resource names from Kubernetes are valid substitutions. Regex matchers
// also need literal dots escaped twice (PromQL quoted string and RE2).
export function interpolate(expr: string, vars: Record<string, string>) {
  return expr.replace(/\$(\w+)/g, (_match, key: string, offset: number) => {
    const value = vars[key];
    if (!value || !/^[a-zA-Z0-9][a-zA-Z0-9.-]*$/.test(value))
      throw new Error(`Invalid or missing ${key}`);
    return expr.slice(0, offset).endsWith('=~"')
      ? value.replaceAll(".", "\\\\.")
      : value;
  });
}

export async function listResources(kind: string, request: MetricRequest) {
  const [metric, label] = resources[kind];
  const by = kind === "node" ? label : `namespace,${label}`;
  const rows = await query(
    new URLSearchParams({ query: `group by (${by}) (${metric})` }),
    request,
  );
  return rows
    .map(({ metric }) => ({
      name: metric[label],
      namespace: metric.namespace ?? "",
    }))
    .filter((r) => r.name && (kind === "node" || r.namespace))
    .sort(
      (a, b) =>
        a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name),
    );
}

export async function readPanels(
  dashboard: Dashboard,
  vars: Record<string, string>,
  range: string,
  request: MetricRequest,
) {
  const end = Math.floor(Date.now() / 1000) * 1000;
  const start = end - ranges[range] * 1000;
  const panels = await Promise.all(
    dashboard.panels.map(async (panel): Promise<PanelResult> => {
      try {
        const targets = await Promise.all(
          panel.targets.map(async (target) => {
            const params = new URLSearchParams({
              query: interpolate(target.expr, vars),
            });
            if (panel.type === "timeseries") {
              params.set("start", new Date(start).toISOString());
              params.set("end", new Date(end).toISOString());
              params.set("step", `${Math.max(15, ranges[range] / 120)}s`);
            } else params.set("time", new Date(end).toISOString());
            const rows = await query(params, request);
            return rows.map(
              ({ metric, value, values }): Series => ({
                key: JSON.stringify([target.expr, metric]),
                label:
                  target.legendFormat?.replace(
                    /\{\{(\w+)\}\}/g,
                    (_, key) => metric[key] ?? "",
                  ) ?? panel.title,
                points: (values ?? (value ? [value] : [])).map(
                  ([time, raw]) => {
                    const v = Number.parseFloat(raw);
                    return [time * 1000, Number.isFinite(v) ? v : null];
                  },
                ),
              }),
            );
          }),
        );
        return {
          panel,
          series: targets
            .flat()
            .filter((s) => s.points.some(([, v]) => v !== null)),
        };
      } catch (e) {
        return {
          panel,
          series: [],
          error: e instanceof Error ? e.message : "Query failed",
        };
      }
    }),
  );
  return [{ start, end, panels }];
}
