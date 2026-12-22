import type { LogLine } from "@/lib/types/logs.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface LogResultsProps {
  /** Null before a search has answered. */
  lines: LogLine[] | null;
  /** The entry limit the search was sent with. */
  limit: number;
  loading: boolean;
}

const RE_ERROR = /\berror\b/i;
const RE_WARN = /\bwarn(ing)?\b/i;
const RE_DEBUG = /\bdebug\b/i;
const RE_INFO = /\binfo\b/i;

function parseSeverity(line: string): string {
  const lower = line.toLowerCase();
  if (
    lower.includes('"level":"error"') ||
    lower.includes("level=error") ||
    RE_ERROR.test(line.slice(0, 100))
  )
    return "error";
  if (
    lower.includes('"level":"warn"') ||
    lower.includes("level=warn") ||
    RE_WARN.test(line.slice(0, 100))
  )
    return "warn";
  if (
    lower.includes('"level":"debug"') ||
    lower.includes("level=debug") ||
    RE_DEBUG.test(line.slice(0, 100))
  )
    return "debug";
  if (
    lower.includes('"level":"info"') ||
    lower.includes("level=info") ||
    RE_INFO.test(line.slice(0, 100))
  )
    return "info";
  return "";
}

const SEVERITIES: Record<string, { label: string; color: string }> = {
  error: { label: "Error", color: "text-danger" },
  warn: { label: "Warn", color: "text-warning" },
  debug: { label: "Debug", color: "text-text-muted" },
  info: { label: "Info", color: "text-text-secondary" },
  "": { label: "—", color: "text-text-muted" },
};

function formatTimestamp(nanoStr: string): string {
  try {
    const ms = parseInt(nanoStr, 10) / 1_000_000;
    return new Date(ms).toISOString().replace("T", " ").slice(0, 23);
  } catch {
    return nanoStr;
  }
}

export default function LogResults(props: LogResultsProps) {
  const isClient = useIsClient();
  if (!isClient) return null;

  const { lines, loading } = props;

  if (loading) {
    return (
      <div className="flex items-center justify-center rounded-lg border border-border-primary bg-surface p-12">
        <div className="text-sm text-text-muted">Searching logs…</div>
      </div>
    );
  }

  if (lines === null || lines.length === 0) {
    return (
      <div className="flex items-center justify-center rounded-lg border border-border-primary bg-surface p-12">
        <div className="text-sm text-text-muted">
          {lines === null
            ? "Choose filters and select Run to search."
            : "No log entries found. Try adjusting your filters or time range."}
        </div>
      </div>
    );
  }

  return (
    <div className="overflow-hidden rounded-lg border border-border-primary bg-surface">
      <div className="overflow-x-auto">
        <div className="font-mono text-xs leading-relaxed">
          {lines.map((entry, i) => {
            // Loki's own label is exact; the text is a guess for streams without one.
            const label = entry.labels?.level ?? entry.labels?.detected_level;
            const severity =
              parseSeverity(label ?? "") || parseSeverity(entry.line);
            const isError = severity === "error";
            return (
              <div
                // biome-ignore lint/suspicious/noArrayIndexKey: log lines have no id, and the list is replaced whole on each search
                key={i}
                className={`flex gap-3 border-b border-border-subtle px-4 py-0.5 ${
                  isError ? "bg-danger/5" : ""
                }`}
              >
                <span className="min-w-[160px] shrink-0 text-text-muted">
                  {formatTimestamp(entry.timestamp)}
                </span>
                <span
                  className={`min-w-[60px] shrink-0 ${SEVERITIES[severity].color}`}
                >
                  {SEVERITIES[severity].label}
                </span>
                {entry.labels?.pod && (
                  <a
                    href={`/workloads/pods/${
                      entry.labels.namespace ?? "default"
                    }/${entry.labels.pod}`}
                    title={entry.labels.pod}
                    className="w-44 shrink-0 truncate text-info hover:underline"
                  >
                    {entry.labels.pod}
                  </a>
                )}
                <span className="text-text-secondary break-all">
                  {entry.line}
                </span>
              </div>
            );
          })}
        </div>
      </div>
      <div className="border-t border-border-primary bg-surface px-4 py-2 text-xs text-text-muted">
        {lines.length.toLocaleString()} entries, times in UTC
        {lines.length >= props.limit && (
          <span className="text-warning" data-testid="log-limit">
            . Limit of {props.limit.toLocaleString()} reached: these are the
            newest, and older matches are not shown.
          </span>
        )}
      </div>
    </div>
  );
}
