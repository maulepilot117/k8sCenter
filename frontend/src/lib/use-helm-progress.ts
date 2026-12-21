import { useEffect, useState } from "react";
import { apiGet } from "@/lib/api.ts";
import type { HelmReleaseDetail } from "@/lib/helm-types.ts";

const MAX_WAIT_MS = 10 * 60 * 1000;

export interface HelmProgress {
  kind: "upgrade" | "rollback";
  /** The revision being replaced; done once the release is past it. */
  from: number;
  /** What the write is heading to: a chart version or a revision number. */
  target: string;
  phase: "running" | "done" | "failed" | "timeout";
  /** The latest history description when the write failed. */
  detail?: string;
}

/**
 * Polls a release after an accepted upgrade or rollback until its revision
 * passes `from` and its status is no longer `pending-*`, for at most 10 min.
 */
export function useHelmProgress(
  path: string,
  pollMs: number,
  onRelease: (r: HelmReleaseDetail) => void,
  maxWaitMs = MAX_WAIT_MS,
) {
  const [progress, setProgress] = useState<HelmProgress | null>(null);
  const running = progress?.phase === "running";
  const from = progress?.from;

  // biome-ignore lint/correctness/useExhaustiveDependencies: onRelease is only called, never a trigger
  useEffect(() => {
    if (!running || from === undefined) return;
    const deadline = Date.now() + maxWaitMs;
    let stale = false;
    const timer = setInterval(() => {
      if (Date.now() > deadline) {
        clearInterval(timer);
        setProgress((p) => (p ? { ...p, phase: "timeout" } : p));
        return;
      }
      apiGet<HelmReleaseDetail>(path)
        .then((res) => {
          const r = res.data;
          if (stale || r.revision <= from || r.status.startsWith("pending-"))
            return;
          clearInterval(timer);
          onRelease(r);
          const failed = r.status === "failed";
          setProgress((p) =>
            p
              ? {
                  ...p,
                  phase: failed ? "failed" : "done",
                  detail: failed ? r.history[0]?.description : undefined,
                }
              : p,
          );
        })
        .catch(() => {}); // a missed poll is retried on the next tick
    }, pollMs);
    return () => {
      stale = true;
      clearInterval(timer);
    };
  }, [running, from, path, pollMs, maxWaitMs]);

  const start = (kind: HelmProgress["kind"], from: number, target: string) =>
    setProgress({ kind, from, target, phase: "running" });
  return { progress, start, clear: () => setProgress(null) };
}
