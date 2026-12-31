import { useEffect, useMemo, useState } from "react";
import { apiGet } from "@/lib/api.ts";
import { useReadScope } from "./use-read-scope.ts";

export interface MetricRequest {
  clusterId: string;
  signal: AbortSignal;
}

// Status, optional node discovery and the chart batch share one lifetime.
// A suspended tab resumes with a new status check. The separate timer
// effect lets users change the cadence without restarting an active batch.
export function useMetricSeries<T>(
  kind: string,
  name: string,
  namespace: string | undefined,
  interval: number,
  load: (request: MetricRequest) => Promise<T[]>,
  enabled = true,
) {
  const scope = useReadScope();
  const target = useMemo(
    () => ({ kind, name, namespace, ...scope }),
    [kind, name, namespace, scope],
  );
  const [result, setResult] = useState<{
    target: typeof target;
    available: boolean;
    data?: T[];
  }>();
  const [refresh, setRefresh] = useState<() => void>();
  useEffect(() => {
    setResult(undefined);
    setRefresh(undefined);
    if (!enabled || target.signedOut || target.signal.aborted) return;
    let active: AbortController | undefined;
    function visibility() {
      if (document.hidden) {
        active?.abort();
        active = undefined;
        setRefresh(undefined);
        return;
      }
      if (active || target.signal.aborted) return;
      active = new AbortController();
      const request = {
        clusterId: target.clusterId,
        signal: AbortSignal.any([active.signal, target.signal]),
      };
      const { signal } = request;
      let pending = false;
      async function tick() {
        if (pending || signal.aborted || document.hidden) return;
        pending = true;
        try {
          const data = await load(request);
          if (!signal.aborted) setResult({ target, available: true, data });
        } catch {
          if (!signal.aborted) setResult({ target, available: false });
        } finally {
          pending = false;
        }
      }
      apiGet<{ prometheus: { available: boolean } }>(
        "/v1/monitoring/status",
        request,
      )
        .then(({ data }) => {
          if (signal.aborted) return;
          const available = data.prometheus.available;
          setResult({ target, available });
          if (available) {
            void tick();
            setRefresh(() => tick);
          }
        })
        .catch(() => {
          if (!signal.aborted) setResult({ target, available: false });
        });
    }
    visibility();
    document.addEventListener("visibilitychange", visibility);
    return () => {
      document.removeEventListener("visibilitychange", visibility);
      active?.abort();
    };
  }, [target, load, enabled]);
  useEffect(() => {
    if (!refresh || interval <= 0) return;
    const id = setInterval(refresh, interval);
    return () => clearInterval(id);
  }, [refresh, interval]);
  return result?.target === target ? result : undefined;
}
