/** Golden Signals card for the Service detail page (Phase D3).
 *
 *  Lazy-fetches RPS, error rate, and p50/p95/p99 latency from the mesh
 *  golden-signals endpoint. The card hides itself when:
 *    - no service mesh is installed in the cluster
 *    - the request 4xx's (e.g. service not in mesh, or both meshes
 *      installed and the auto-detect is ambiguous in v1)
 *    - the response carries available=true, every metric is zero, AND
 *      missingQueries is empty (the unmeshed-or-genuinely-silent case;
 *      the card adds no signal there).
 *
 *  The card RENDERS in three meaningful states:
 *    - available=false (Prometheus offline): "Metrics unavailable"
 *      sub-message with the backend reason.
 *    - available=true with at least one non-zero metric: full tile
 *      grid with values and tone-coded error rate.
 *    - available=true with all-zero metrics BUT missingQueries
 *      non-empty: tile grid renders with em-dashes for the failed
 *      queries plus a "Partial metrics" badge, so a heavily-degraded
 *      Prometheus is visible distinct from a silent meshed service.
 *
 *  Refresh cadence: 30s, matching the monitoring-dashboard convention.
 *  Component is rendered from inside the ResourceDetail island, so its
 *  hooks hydrate without needing a separate islands/ entry.
 */

import { useEffect, useMemo, useState } from "react";
import { useAuth } from "@/lib/auth.ts";
import { useReadScope } from "@/lib/hooks/use-read-scope.ts";
import { meshApi } from "@/lib/mesh-api.ts";
import type { GoldenSignals } from "@/lib/mesh-types.ts";
import { goldenSignalsReasonCopy } from "@/lib/metrics-reasons.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const REFRESH_INTERVAL_MS = 30_000;

interface View {
  data: GoldenSignals | null;
  offline: boolean;
  offlineReason: string;
}

const HIDDEN: View = { data: null, offline: false, offlineReason: "" };

interface Props {
  namespace: string;
  service: string;
}

export function MeshGoldenSignals({ namespace, service }: Props) {
  const scope = useReadScope();
  const rbac = useSignalValue(useAuth().rbac);
  const target = useMemo(
    () => ({ namespace, service, scope, rbac }),
    [namespace, service, scope, rbac],
  );
  const [current, setCurrent] = useState<{
    target: typeof target;
    view: View;
  }>();
  // Never show the previous target's values while the next read starts.
  const view = current?.target === target ? current.view : HIDDEN;

  useEffect(() => {
    if (target.scope.signedOut || target.scope.signal.aborted) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, target.scope.signal]);
    const request = { signal, clusterId: target.scope.clusterId };
    const setView = (view: View) => setCurrent({ target, view });
    let detectedUntil = 0;
    // inFlight protects against re-entry: if a load() is still awaiting
    // when the 30s tick fires, we skip rather than stack concurrent
    // fetches. On slow networks or during a Prometheus restart the
    // setInterval cadence can outrun the round-trip; skipping keeps
    // request count bounded to one per cycle.
    let inFlight = false;

    async function load() {
      if (inFlight || signal.aborted || document.hidden) return;
      inFlight = true;
      try {
        // Only reuse positive detection within this target. The signals
        // endpoint rechecks mesh selection and pod RBAC on every request.
        // Never guess between two meshes or cache a missing installation.
        if (performance.now() >= detectedUntil) {
          const status = await meshApi.status(request);
          if (signal.aborted || document.hidden) return;
          const detected = status.data.status.detected;
          if (!detected || detected === "both") {
            setView(HIDDEN);
            return;
          }
          detectedUntil = performance.now() + 3 * REFRESH_INTERVAL_MS;
        }
        const res = await meshApi.goldenSignals(
          { namespace: target.namespace, service: target.service },
          request,
        );
        if (signal.aborted || document.hidden) return;

        const signals = res.data.signals;

        if (!signals.available) {
          // Prometheus offline (or full PromQL fan-out failure).
          // Render the card with the unavailable banner — operators
          // need to see this rather than silent absence.
          setView({
            data: null,
            offline: true,
            offlineReason: signals.reason || "metrics_unavailable",
          });
          return;
        }

        // available=true. Distinguish "unmeshed (or genuinely silent)
        // service" from "meshed with traffic" by checking whether ANY
        // metric is non-zero. A meshed service with traffic always has
        // at least RPS > 0; a meshed-but-silent service produces no
        // useful card. Hide both cases — UNLESS the backend signaled
        // partial success via missingQueries, in which case we render
        // so operators can see "Prometheus is degraded" rather than
        // "service is silent". This closes the all-zero ambiguity that
        // existed before the missingQueries surface was added.
        const hasTraffic =
          signals.rps > 0 ||
          signals.errorRate > 0 ||
          signals.p50Ms > 0 ||
          signals.p95Ms > 0 ||
          signals.p99Ms > 0;
        const partial = (signals.missingQueries?.length ?? 0) > 0;
        if (!hasTraffic && !partial) {
          setView(HIDDEN);
          return;
        }

        setView({ data: signals, offline: false, offlineReason: "" });
      } catch (_err) {
        // 4xx (no mesh detected, validation, RBAC denial) — hide
        // silently. The Service detail page must not surface a toast
        // for an optional enrichment that didn't apply.
        detectedUntil = 0;
        if (!signal.aborted) setView(HIDDEN);
      } finally {
        inFlight = false;
      }
    }

    const onVisibility = () => {
      detectedUntil = 0;
      if (!document.hidden) void load();
    };
    void load();
    const id = setInterval(load, REFRESH_INTERVAL_MS);
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      controller.abort();
      clearInterval(id);
      document.removeEventListener("visibilitychange", onVisibility);
    };
  }, [target]);

  if (view.offline) {
    return (
      <section>
        <h3 className="mb-2 text-sm font-semibold uppercase tracking-wide text-text-muted">
          Service Mesh — Golden Signals
        </h3>
        <div className="rounded-md border border-border-primary bg-surface p-4 text-sm text-text-secondary">
          {offlineCopy(view.offlineReason)}
        </div>
      </section>
    );
  }

  const s = view.data;
  if (!s) return null;

  const missing = s.missingQueries ?? [];
  return (
    <section>
      <h3 className="mb-2 flex items-center gap-2 text-sm font-semibold uppercase tracking-wide text-text-muted">
        Service Mesh — Golden Signals
        <span className="rounded bg-elevated px-1.5 py-0.5 text-xs font-normal text-text-muted">
          {s.mesh}
        </span>
        {missing.length > 0 && (
          <span
            className="rounded px-1.5 py-0.5 text-xs font-normal"
            style={{
              backgroundColor:
                "color-mix(in srgb, var(--warning) 15%, transparent)",
              color: "var(--warning)",
            }}
            title={`Prometheus didn't answer: ${missing.join(
              ", ",
            )}. Values for those queries are missing; the rest are still live.`}
          >
            Partial metrics
          </span>
        )}
      </h3>
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
        <Metric
          label="RPS"
          value={formatRps(s.rps)}
          missing={missing.includes("rps")}
        />
        <Metric
          label="Error rate"
          value={formatErrorRate(s.errorRate)}
          tone={
            s.errorRate >= 0.05
              ? "error"
              : s.errorRate >= 0.01
                ? "warning"
                : "default"
          }
          missing={missing.includes("errorNum") || missing.includes("errorDen")}
        />
        <Metric
          label="p50"
          value={formatMs(s.p50Ms)}
          missing={missing.includes("p50")}
        />
        <Metric
          label="p95"
          value={formatMs(s.p95Ms)}
          missing={missing.includes("p95")}
        />
        <Metric
          label="p99"
          value={formatMs(s.p99Ms)}
          missing={missing.includes("p99")}
        />
      </div>
    </section>
  );
}

function Metric({
  label,
  value,
  tone = "default",
  missing = false,
}: {
  label: string;
  value: string;
  tone?: "default" | "warning" | "error";
  missing?: boolean;
}) {
  // When the underlying PromQL query failed, render the value muted
  // with an em dash so operators can tell the displayed zero is "no
  // data" rather than "no traffic". The card-level "Partial metrics"
  // badge gives the broader context.
  if (missing) {
    return (
      <div
        className="rounded-md border border-border-primary bg-surface p-3"
        title={`${label}: query did not return; value below is unavailable`}
      >
        <div className="text-xs text-text-muted">{label}</div>
        <div className="mt-1 font-mono text-lg font-semibold text-text-muted">
          —
        </div>
      </div>
    );
  }
  const valueColor =
    tone === "error"
      ? "var(--error)"
      : tone === "warning"
        ? "var(--warning)"
        : "var(--text-primary)";
  return (
    <div className="rounded-md border border-border-primary bg-surface p-3">
      <div className="text-xs text-text-muted">{label}</div>
      <div
        className="mt-1 font-mono text-lg font-semibold"
        style={{ color: valueColor }}
      >
        {value}
      </div>
    </div>
  );
}

/** Known reasons get the shared plain copy; the raw code is shown only for the rest. */
function offlineCopy(reason: string) {
  const copy = goldenSignalsReasonCopy(reason);
  if (copy !== null) return copy;
  return (
    <>
      Metrics unavailable
      <span className="ml-2 text-xs text-text-muted">({reason})</span>
    </>
  );
}

// --- Formatters ---

function formatRps(rps: number): string {
  if (rps >= 1000) return `${(rps / 1000).toFixed(1)}k req/s`;
  if (rps >= 10) return `${rps.toFixed(0)} req/s`;
  return `${rps.toFixed(2)} req/s`;
}

function formatErrorRate(rate: number): string {
  // Backend convention: fraction in [0, 1]. Render as percentage.
  return `${(rate * 100).toFixed(2)}%`;
}

function formatMs(ms: number): string {
  if (ms >= 1000) return `${(ms / 1000).toFixed(2)}s`;
  if (ms >= 100) return `${ms.toFixed(0)} ms`;
  return `${ms.toFixed(1)} ms`;
}
