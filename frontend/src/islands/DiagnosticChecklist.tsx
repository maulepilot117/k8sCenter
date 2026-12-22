import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import {
  type DiagnosticResult,
  KIND_ROUTE_MAP,
} from "@/lib/types/diagnostics.ts";

// The shape lives once, in lib/types; DiagnosticWorkspace imports it from here.
export type { DiagnosticResult };

interface DiagnosticChecklistProps {
  results: DiagnosticResult[];
  namespace: string;
}

function linkHref(
  link: { label: string; kind: string; name: string },
  namespace: string,
): string {
  if (link.label === "View Logs") {
    return `/observability/logs?namespace=${namespace}&pod=${link.name}`;
  }
  const route = KIND_ROUTE_MAP[link.kind] ?? `${link.kind.toLowerCase()}s`;
  return `/workloads/${route}/${namespace}/${link.name}`;
}

function FailedCheck({
  result,
  namespace,
}: {
  result: DiagnosticResult;
  namespace: string;
}) {
  const critical = result.status === "fail" && result.severity === "critical";
  return (
    <div className="rounded-lg border border-border-primary bg-surface px-4 py-3">
      <div className="mb-2 flex items-center gap-3">
        <span className="flex-1 text-[13px] font-medium text-text-primary">
          {result.ruleName}
        </span>
        <StatusBadge
          label={result.severity[0].toUpperCase() + result.severity.slice(1)}
          tone={critical ? "crit" : "warn"}
        />
      </div>

      <p className="m-0 mb-2 text-[13px] text-text-primary">{result.message}</p>

      {result.detail && (
        <p className="m-0 mb-2 text-xs text-text-muted">{result.detail}</p>
      )}

      {result.remediation && (
        <p className="m-0 mb-2 text-xs text-text-secondary">
          {result.remediation}
        </p>
      )}

      {result.links && result.links.length > 0 && (
        <div className="flex flex-wrap gap-2">
          {result.links.map((link) => (
            <a
              key={`${link.kind}-${link.name}-${link.label}`}
              href={linkHref(link, namespace)}
              className="rounded border border-border-primary px-2 py-1 text-[11px] text-accent no-underline"
            >
              {link.label}
            </a>
          ))}
        </div>
      )}
    </div>
  );
}

function PassedCheck({ result }: { result: DiagnosticResult }) {
  return (
    <div className="flex items-center gap-3 border-b border-border-primary px-4 py-2">
      <span className="flex-1 text-[13px] text-text-primary">
        {result.ruleName}
      </span>
      <span className="text-xs text-text-muted">{result.message}</span>
    </div>
  );
}

const HEADING = "m-0 mb-2 text-[13px] font-medium text-text-secondary";
const EMPTY = "m-0 text-[13px] text-text-muted";

export default function DiagnosticChecklist({
  results,
  namespace,
}: DiagnosticChecklistProps) {
  const failed = results.filter(
    (r) => r.status === "fail" || r.status === "warn",
  );
  const passed = results.filter((r) => r.status === "pass");

  return (
    <div className="flex flex-col gap-4">
      <div>
        <h3 className={HEADING}>Failed checks ({failed.length})</h3>
        {failed.length === 0 ? (
          <p className={EMPTY}>No issues found</p>
        ) : (
          <div className="flex flex-col gap-2">
            {failed.map((r) => (
              <FailedCheck key={r.ruleName} result={r} namespace={namespace} />
            ))}
          </div>
        )}
      </div>

      <div>
        <h3 className={HEADING}>Passed checks ({passed.length})</h3>
        {passed.length === 0 ? (
          <p className={EMPTY}>No checks passed</p>
        ) : (
          <div className="overflow-hidden rounded-lg border border-border-primary bg-surface">
            {passed.map((r) => (
              <PassedCheck key={r.ruleName} result={r} />
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
