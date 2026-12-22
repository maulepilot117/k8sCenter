import { type KeyboardEvent, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import Segmented from "@/components/ui/form/Segmented.tsx";
import { SparklineChart } from "@/components/ui/SparklineChart.tsx";
import { apiGet } from "@/lib/api.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface QueryResult {
  resultType: string;
  result: Array<{
    metric: Record<string, string>;
    value?: [number, string];
    values?: Array<[number, string]>;
  }>;
  warnings?: string[];
}

/** A range series reduced to what its table cell shows. Prometheus encodes
 * sample values as strings, and "NaN" / "+Inf" are legal; those are dropped
 * from the numbers but still counted as samples. */
export interface SeriesSummary {
  samples: number;
  numbers: number[];
  latest: number | null;
  min: number | null;
  max: number | null;
}

export function summarizeSeries(
  values: Array<[number, string]>,
): SeriesSummary {
  const numbers: number[] = [];
  let min: number | null = null;
  let max: number | null = null;
  for (const [, raw] of values) {
    const v = Number.parseFloat(raw);
    if (!Number.isFinite(v)) continue;
    numbers.push(v);
    if (min === null || v < min) min = v;
    if (max === null || v > max) max = v;
  }
  return {
    samples: values.length,
    numbers,
    latest: numbers.length > 0 ? (numbers.at(-1) as number) : null,
    min,
    max,
  };
}

function formatSample(v: number | null): string {
  if (v === null) return "—";
  return Number.isInteger(v) ? String(v) : v.toPrecision(4);
}

/** A range series as a trend line with its latest value and range. */
function RangeCell({ values }: { values: Array<[number, string]> }) {
  const s = summarizeSeries(values);
  return (
    <div className="flex items-center gap-3">
      <div className="w-48 shrink-0">
        <SparklineChart data={s.numbers} color="var(--accent)" height={28} />
      </div>
      <div>
        <div className="text-text-primary">{formatSample(s.latest)}</div>
        <div className="text-text-muted">
          {s.min !== null
            ? `${formatSample(s.min)} – ${formatSample(s.max)} · `
            : ""}
          {s.samples} samples
        </div>
      </div>
    </div>
  );
}

const TIME_RANGES = [
  { label: "Last hour", value: "1h" },
  { label: "Last 6 hours", value: "6h" },
  { label: "Last 24 hours", value: "24h" },
  { label: "Last 7 days", value: "7d" },
];

function subtractDuration(d: string): Date {
  const now = new Date();
  const val = parseInt(d, 10);
  const unit = d.replace(/\d+/, "");
  switch (unit) {
    case "h":
      now.setHours(now.getHours() - val);
      break;
    case "d":
      now.setDate(now.getDate() - val);
      break;
  }
  return now;
}

export default function PromQLQuery() {
  const [query, setQuery] = useState("");
  const [queryType, setQueryType] = useState<"instant" | "range">("instant");
  const [timeRange, setTimeRange] = useState("1h");
  const [result, setResult] = useState<QueryResult | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const isClient = useIsClient();

  if (!isClient) return null;

  async function runQuery() {
    const q = query.trim();
    if (!q) return;

    setLoading(true);
    setError(null);
    setResult(null);

    try {
      if (queryType === "instant") {
        const res = await apiGet<QueryResult>(
          `/v1/monitoring/query?query=${encodeURIComponent(q)}`,
        );
        setResult(res.data);
      } else {
        const end = new Date();
        const start = subtractDuration(timeRange);
        // Step: ~200 data points
        const stepMs = (end.getTime() - start.getTime()) / 200;
        const step = `${Math.max(Math.round(stepMs / 1000), 15)}s`;

        const params = new URLSearchParams({
          query: q,
          start: start.toISOString(),
          end: end.toISOString(),
          step,
        });
        const res = await apiGet<QueryResult>(
          `/v1/monitoring/query_range?${params}`,
        );
        setResult(res.data);
      }
    } catch (err) {
      setError((err as Error).message ?? "Query failed");
    } finally {
      setLoading(false);
    }
  }

  function handleKeyDown(e: KeyboardEvent<HTMLTextAreaElement>) {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
      runQuery();
    }
  }

  return (
    <div className="space-y-4">
      {/* Query input */}
      <div className="space-y-3">
        <div>
          <label
            htmlFor="promql-expression"
            className="mb-1 block text-[13px] font-medium text-text-secondary"
          >
            PromQL expression
          </label>
          <textarea
            id="promql-expression"
            value={query}
            onChange={(e) => setQuery(e.currentTarget.value)}
            onKeyDown={handleKeyDown}
            placeholder='up{job="prometheus"}'
            rows={3}
            className="w-full rounded-md border border-border-primary bg-surface px-3 py-2 font-mono text-sm text-text-primary placeholder:text-text-muted focus:border-brand focus:outline-none focus:ring-1 focus:ring-brand"
          />
          <p className="mt-1 text-xs text-text-muted">
            Ctrl+Enter runs the query
          </p>
        </div>

        {/* Query type and controls */}
        <div className="flex flex-wrap items-center gap-3">
          <div className="w-48">
            <Segmented
              value={queryType === "instant" ? "Instant" : "Range"}
              options={["Instant", "Range"]}
              onChange={(v) =>
                setQueryType(v === "Instant" ? "instant" : "range")
              }
            />
          </div>

          {queryType === "range" && (
            <select
              aria-label="Time range"
              value={timeRange}
              onChange={(e) => setTimeRange(e.currentTarget.value)}
              className="rounded-md border border-border-primary bg-surface px-3 py-1.5 text-sm text-text-secondary"
            >
              {TIME_RANGES.map((r) => (
                <option key={r.value} value={r.value}>
                  {r.label}
                </option>
              ))}
            </select>
          )}

          <Button onClick={runQuery} disabled={loading || !query.trim()}>
            {loading ? "Running…" : "Run query"}
          </Button>
        </div>
      </div>

      {/* Error */}
      {error && <ErrorBanner message={error} />}

      {/* Results */}
      {result && (
        <div className="space-y-2">
          <p className="m-0 text-[13px] text-text-muted">
            {result.result.length}{" "}
            {result.result.length === 1 ? "result" : "results"}, type{" "}
            {result.resultType}
          </p>

          {result.warnings?.map((w, i) => (
            <Alert
              // biome-ignore lint/suspicious/noArrayIndexKey: warnings are plain strings that can repeat, and the list is replaced whole on each query
              key={i}
              variant="warning"
            >
              {w}
            </Alert>
          ))}

          {result.result.length === 0 ? (
            <p className="py-8 text-center text-sm text-text-muted">
              No results
            </p>
          ) : (
            <div className="overflow-x-auto rounded-2xl border border-border-primary bg-surface">
              <table className="w-full text-[13px]">
                <thead>
                  <tr className="border-b border-border-primary">
                    <th className="px-4 py-3 text-left text-xs font-medium text-text-muted">
                      Metric
                    </th>
                    <th className="px-4 py-3 text-left text-xs font-medium text-text-muted">
                      Value
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {result.result.map((r, i) => {
                    const metricLabel = Object.entries(r.metric)
                      .map(([k, v]) => `${k}="${v}"`)
                      .join(",");
                    const value = r.value ? (
                      r.value[1]
                    ) : r.values ? (
                      <RangeCell values={r.values} />
                    ) : (
                      "—"
                    );
                    return (
                      <tr
                        // biome-ignore lint/suspicious/noArrayIndexKey: series have no unique id, and the table is replaced whole on each query
                        key={i}
                        className="border-b border-border-subtle"
                      >
                        <td className="px-4 py-3 font-mono text-xs text-text-secondary">
                          {`{${metricLabel}}`}
                        </td>
                        <td className="px-4 py-3 font-mono text-xs text-text-primary">
                          {value}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
