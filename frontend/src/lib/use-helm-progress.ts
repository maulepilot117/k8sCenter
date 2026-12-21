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
  /** Why the write failed: the history description, or the server's text. */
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
  const kind = progress?.kind;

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
          if (stale) return;
          const lw = r.lastWrite;
          // A write that failed before Helm recorded a revision shows only here.
          if (
            r.revision <= from &&
            lw?.state === "failed" &&
            lw.fromRevision === from &&
            lw.action === kind
          ) {
            clearInterval(timer);
            setProgress((p) =>
              p ? { ...p, phase: "failed", detail: lw.message } : p,
            );
            return;
          }
          if (r.revision <= from || r.status.startsWith("pending-")) return;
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
  }, [running, from, kind, path, pollMs, maxWaitMs]);

  const start = (kind: HelmProgress["kind"], from: number, target: string) =>
    setProgress({ kind, from, target, phase: "running" });
  return { progress, start, clear: () => setProgress(null) };
}
