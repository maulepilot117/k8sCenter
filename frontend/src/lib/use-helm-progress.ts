import { useEffect, useState } from "react";
import { ApiError, apiGet } from "@/lib/api.ts";
import type { HelmLastWrite, HelmReleaseDetail } from "@/lib/helm-types.ts";

const MAX_WAIT_MS = 10 * 60 * 1000;

export interface HelmProgress {
  kind: "install" | "upgrade" | "rollback" | "uninstall";
  /** The revision being replaced (0 for an install); an uninstall is done
   * once the release is gone, any other write once the release is past it. */
  from: number;
  /** What the write is heading to: a chart version or a revision number. */
  target: string;
  phase: "running" | "done" | "failed" | "timeout";
  /** Why the write failed: the history description, or the server's text. */
  detail?: string;
}

/**
 * Polls a release after an accepted write, for at most 10 min: until its
 * revision passes `from` and its status is no longer `pending-*`, or for an
 * uninstall until the release is gone. A release that is gone carries the
 * write's outcome in its 404 (`error.extra.lastWrite`).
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
          if (kind === "uninstall") return; // done only once it is gone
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
        .catch((err) => {
          // Anything else is a missed poll, retried on the next tick.
          if (stale || !(err instanceof ApiError) || err.status !== 404) return;
          const lw = err.body?.error?.extra?.lastWrite as
            | HelmLastWrite
            | undefined;
          const failed = lw?.action === kind && lw?.state === "failed";
          // An install not yet recorded is still on its way.
          if (kind !== "uninstall" && !failed) return;
          clearInterval(timer);
          setProgress((p) =>
            p
              ? failed
                ? { ...p, phase: "failed", detail: lw?.message }
                : { ...p, phase: "done" }
              : p,
          );
        });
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
