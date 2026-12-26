import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { Investigation } from "@/lib/ai-api.ts";

export function useExpired(expiry?: string) {
  const [time, setTime] = useState(() => Date.now());
  useEffect(() => {
    if (!expiry || !(Date.parse(expiry) > time)) return;
    const delay = Date.parse(expiry) - Date.now();
    const timer = setTimeout(
      () => setTime(Date.now()),
      Math.max(0, Math.min(delay + 5, 2147483000)),
    );
    return () => clearTimeout(timer);
  }, [expiry, time]);
  return (
    !!expiry && !(Date.parse(expiry) > time && Date.parse(expiry) > Date.now())
  );
}

export function ConsentReview({
  view,
  allow,
  deny,
}: {
  view: Investigation;
  allow: () => void;
  deny: () => void;
}) {
  const { preview, scope, strict, digest } = view;
  const expired = useExpired(scope.expiresAt);
  const excerpt =
    view.intent === "explain-selection" &&
    view.evidence?.length === 1 &&
    view.evidence[0].kind === "logs" &&
    view.evidence[0].target === view.target
      ? view.evidence[0].text
      : undefined;
  if (!preview || !digest)
    return (
      <p role="status">
        Approval is available only in the session that started this
        investigation.
      </p>
    );
  return (
    <section
      aria-label="Review transfer"
      className="rounded-xl border border-border-primary bg-elevated text-sm"
    >
      <div className="border-b border-border-primary px-4 py-3">
        <h3 className="m-0 flex items-center gap-2 font-semibold text-text-primary">
          <svg
            aria-hidden="true"
            width="18"
            height="18"
            viewBox="0 0 24 24"
            className="text-warning"
            stroke="currentColor"
            strokeWidth="1.7"
            fill="none"
          >
            <path d="M12 2 4 5v6q0 7 8 11 8-4 8-11V5Z" />
            <path d="m8 12 3 3 5-6" />
          </svg>
          Review before sending
        </h3>
        <p className="mt-1 mb-0 text-text-secondary">
          {strict
            ? "Allow this request once. Each transfer requires your approval."
            : "Allow this request and follow-ups within this scope until it expires."}{" "}
          Denying stops this investigation.
        </p>
      </div>
      <div className="space-y-3 p-4">
        <dl className="m-0 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 wrap-anywhere text-xs [&_dd]:m-0 [&_dt]:text-text-secondary">
          <dt>Model</dt>
          <dd>{scope.model}</dd>
          <dt>Route</dt>
          <dd className="font-mono">
            {scope.routeId} · v{scope.routeRev}
          </dd>
          <dt>Cluster</dt>
          <dd>
            {scope.clusterId} / {scope.namespaces.join(", ")}
          </dd>
          <dt>Targets</dt>
          <dd className="font-mono">{scope.targets.join(", ")}</dd>
          <dt>Data</dt>
          <dd>{scope.fields.join(", ")}</dd>
          <dt>Tools</dt>
          <dd>{scope.tools?.join(", ") || "None"}</dd>
          <dt>Limit</dt>
          <dd>{scope.maxBytes.toLocaleString()} bytes</dd>
          {view.intent === "explain-selection" ? (
            <>
              <dt>Log window</dt>
              <dd className="col-span-2 grid gap-1 font-mono">
                <time dateTime={scope.since}>From {scope.since}</time>
                <time dateTime={scope.until}>To {scope.until}</time>
              </dd>
            </>
          ) : (
            <>
              <dt>Time range</dt>
              <dd>
                {new Date(scope.since).toLocaleString()} –{" "}
                {new Date(scope.until).toLocaleString()}
              </dd>
            </>
          )}
          <dt>{view.timingV2 ? "Authorization expires" : "Expires"}</dt>
          <dd>{new Date(scope.expiresAt).toLocaleString()}</dd>
          {view.approvalExpiresAt && (
            <>
              <dt>Approval expires</dt>
              <dd>{new Date(view.approvalExpiresAt).toLocaleString()}</dd>
            </>
          )}
        </dl>
        {excerpt && (
          <section aria-label="Filtered log excerpt" className="space-y-1">
            <h4 className="m-0 text-xs font-medium text-text-secondary">
              Filtered log excerpt
            </h4>
            <pre className="m-0 max-h-40 overflow-y-auto whitespace-pre-wrap wrap-anywhere rounded-lg border border-border-subtle bg-base p-3 text-xs leading-relaxed">
              {excerpt}
            </pre>
          </section>
        )}
        <div className="max-h-64 space-y-3 overflow-y-auto rounded-lg border border-border-subtle bg-base p-3">
          {preview.messages.map((msg, i) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: immutable ordered preview without message IDs
            <div key={i}>
              <div className="mb-1 text-xs font-medium text-text-secondary capitalize">
                {msg.role}
              </div>
              <pre className="m-0 whitespace-pre-wrap wrap-anywhere text-xs leading-relaxed">
                {msg.content}
              </pre>
            </div>
          ))}
          <details className="text-xs">
            <summary className="cursor-pointer text-accent">
              Full projected request
            </summary>
            <pre className="whitespace-pre-wrap wrap-anywhere">
              {JSON.stringify(preview, null, 2)}
            </pre>
          </details>
        </div>
        {expired && (
          <p role="status" className="text-warning">
            This approval expired. Start a new investigation.
          </p>
        )}
        <div className="flex justify-end gap-2">
          <Button variant="secondary" onClick={deny}>
            Deny
          </Button>
          <Button
            disabled={expired || !/^[a-f0-9]{64}$/.test(digest)}
            onClick={allow}
          >
            Allow
          </Button>
        </div>
      </div>
    </section>
  );
}
