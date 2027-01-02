import { Line, LineChart, Tooltip } from "recharts";
import BarRow from "@/components/charts/BarRow.tsx";
import { TimeXAxis, ValueYAxis } from "@/components/charts/ChartAxes.tsx";
import ChartFrame from "@/components/charts/ChartFrame.tsx";
import {
  AXIS_CHART_PROPS,
  formatValue,
  TOOLTIP_PROPS,
  tooltipTimeFormatter,
  type ValueUnit,
} from "@/components/charts/chart-theme.ts";
import RadialGauge from "@/components/charts/RadialGauge.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import type { PanelResult, Series } from "./monitoring-panels.ts";

const palette = [
  "var(--accent)",
  "var(--success)",
  "var(--warning)",
  "var(--error)",
  "var(--info)",
];
const colors: Record<string, string> = {
  green: "var(--success)",
  yellow: "var(--warning)",
  red: "var(--error)",
  blue: "var(--accent)",
};

function unitFor(unit?: string): ValueUnit {
  switch (unit) {
    case "bytes":
    case "Bps":
      return "bytes";
    case "short":
      return "cores";
    case "percent":
    case "percentunit":
      return "percent";
    default:
      return "number";
  }
}

function display(value: number, unit?: string) {
  return (
    formatValue(unit === "percentunit" ? value * 100 : value, unitFor(unit)) +
    (unit === "Bps" ? "/s" : unit === "s" ? " s" : "")
  );
}

function Trend({
  series,
  title,
  start,
  end,
  unit,
}: {
  series: Series[];
  title: string;
  start: number;
  end: number;
  unit?: string;
}) {
  const rows = new Map<number, Record<string, number | null>>();
  const values: number[] = [];
  for (const [i, s] of series.entries()) {
    for (const [t, value] of s.points) {
      const row = rows.get(t) ?? ({ t } as Record<string, number | null>);
      row[`v${i}`] = value;
      rows.set(t, row);
      if (value !== null) values.push(value);
    }
  }
  const timeLabel = tooltipTimeFormatter(end - start);
  return (
    <>
      <ChartFrame kind="line" preset="axis" label={title}>
        <LineChart
          {...AXIS_CHART_PROPS}
          data={Array.from(rows.values()).sort(
            (a, b) => Number(a.t) - Number(b.t),
          )}
        >
          <TimeXAxis dataKey="t" start={start} end={end} />
          <ValueYAxis unit={unitFor(unit)} values={values} />
          <Tooltip
            {...TOOLTIP_PROPS}
            labelFormatter={(v) => timeLabel(Number(v))}
            formatter={(v) => display(Number(v), unit)}
          />
          {series.map((s, i) => (
            <Line
              key={s.key}
              dataKey={`v${i}`}
              name={s.label}
              dot={false}
              isAnimationActive={false}
              stroke={palette[i % palette.length]}
              strokeWidth={2}
            />
          ))}
        </LineChart>
      </ChartFrame>
      <div className="mt-3 flex max-h-24 flex-wrap gap-x-5 gap-y-1 overflow-auto text-xs text-text-secondary">
        {series.map((s, i) => (
          <span key={s.key} className="min-w-0 break-all">
            <span
              aria-hidden="true"
              style={{ color: palette[i % palette.length] }}
            >
              ●{" "}
            </span>
            {s.label}
          </span>
        ))}
      </div>
    </>
  );
}

function PanelBody({
  result,
  start,
  end,
}: {
  result: PanelResult;
  start: number;
  end: number;
}) {
  const { panel, series, error } = result;
  const { unit, thresholds } = panel.fieldConfig.defaults;
  if (error)
    return (
      <p role="alert" className="break-words text-sm text-error">
        {error}
      </p>
    );
  if (!series.length)
    return (
      <p className="text-sm text-text-muted">
        {panel.fieldConfig.defaults.noValue ?? "No data"}
      </p>
    );
  if (panel.type === "timeseries")
    return (
      <Trend
        series={series}
        title={panel.title}
        start={start}
        end={end}
        unit={unit}
      />
    );
  const items = series
    .map((s) => ({ label: s.label, value: Number(s.points[0][1]) }))
    .sort((a, b) => b.value - a.value);
  if (panel.type === "bargauge")
    return (
      <div className="space-y-3">
        {items.map(({ label, value }) => (
          <div key={label}>
            <div className="mb-1 flex justify-between gap-2 text-xs">
              <span className="truncate text-text-secondary" title={label}>
                {label}
              </span>
              <span className="shrink-0 tabular-nums">
                {display(value, unit)}
              </span>
            </div>
            <BarRow
              label={`${label} · ${display(value, unit)}`}
              labelWidth={0}
              value={value}
              max={items[0].value || 1}
            />
          </div>
        ))}
      </div>
    );
  const { value } = items[0];
  const step = thresholds?.steps
    .filter((s) => s.value === null || value >= s.value)
    .at(-1);
  const color = colors[step?.color ?? ""] ?? "var(--accent)";
  const text = display(value, unit);
  if (panel.type === "gauge")
    return (
      <div className="flex justify-center">
        <RadialGauge
          percent={unit === "percentunit" ? value * 100 : value}
          color={color}
          size={118}
          thickness={9}
          label={`${panel.title} ${text}`}
        >
          <strong className="text-xl tabular-nums">{text}</strong>
        </RadialGauge>
      </div>
    );
  return (
    <div className="text-3xl font-semibold tabular-nums" style={{ color }}>
      {text}
    </div>
  );
}

export default function MonitoringPanel(props: {
  result: PanelResult;
  start: number;
  end: number;
}) {
  const { panel } = props.result;
  return (
    <WidgetShell title={panel.title} style={{ height: "100%" }}>
      <PanelBody {...props} />
    </WidgetShell>
  );
}
