import { useEffect, useState } from "react";
import { ApiError, apiGet } from "@/lib/api.ts";
import type { HelmLastWrite, HelmReleaseDetail } from "@/lib/helm-types.ts";
import { useReadScope } from "@/lib/hooks/use-read-scope.ts";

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
  const { clusterId, epoch, signal: session, signedOut, user } = useReadScope();
  const [progress, setProgress] = useState<
    | (HelmProgress & {
        path: string;
        clusterId: string;
        epoch: number;
        session: AbortSignal;
        awaitingUser: boolean;
        deadline: number;
      })
    | null
  >(null);
  const current =
    progress?.path === path &&
    progress.clusterId === clusterId &&
    progress.epoch === epoch &&
    !progress.session.aborted &&
    (session === progress.session ||
      (progress.awaitingUser && user !== null)) &&
    !signedOut;

  // biome-ignore lint/correctness/useExhaustiveDependencies: onRelease is only called, never a trigger
  useEffect(() => {
    if (!progress) return;
    // A different route or cluster must never inherit the old write.
    if (!current || session.aborted) {
      setProgress(null);
      return;
    }
    // An install redirect starts on mount, before /auth/me can populate
    // the user. Bind once on bootstrap, never after a session was aborted.
    if (progress.session !== session) {
      setProgress((p) =>
        p === progress ? { ...p, session, awaitingUser: false } : p,
      );
      return;
    }
    if (progress.phase !== "running") return;
    const { from, kind, deadline } = progress;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, session]);
    let pending = false;
    const timeout = setTimeout(
      () => {
        clearInterval(timer);
        controller.abort();
        setProgress((p) => (p === progress ? { ...p, phase: "timeout" } : p));
      },
      Math.max(0, deadline - Date.now()),
    );
    const timer = setInterval(() => {
      if (pending || signal.aborted || Date.now() >= deadline) return;
      pending = true;
      apiGet<HelmReleaseDetail>(path, { clusterId, signal })
        .then((res) => {
          const r = res.data;
          if (signal.aborted || Date.now() >= deadline) return;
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
              p === progress
                ? { ...p, phase: "failed", detail: lw.message }
                : p,
            );
            return;
          }
          if (kind === "uninstall") return; // done only once it is gone
          if (r.revision <= from || r.status.startsWith("pending-")) return;
          clearInterval(timer);
          onRelease(r);
          const failed = r.status === "failed";
          setProgress((p) =>
            p === progress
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
          if (
            signal.aborted ||
            Date.now() >= deadline ||
            !(err instanceof ApiError) ||
            err.status !== 404
          )
            return;
          const lw = err.body?.error?.extra?.lastWrite as
            | HelmLastWrite
            | undefined;
          const failed = lw?.action === kind && lw?.state === "failed";
          // An install not yet recorded is still on its way.
          if (kind !== "uninstall" && !failed) return;
          clearInterval(timer);
          setProgress((p) =>
            p === progress
              ? failed
                ? { ...p, phase: "failed", detail: lw?.message }
                : { ...p, phase: "done" }
              : p,
          );
        })
        .finally(() => {
          pending = false;
        });
    }, pollMs);
    return () => {
      clearTimeout(timeout);
      clearInterval(timer);
      controller.abort();
    };
  }, [progress, current, session, clusterId, path, pollMs]);

  const start = (kind: HelmProgress["kind"], from: number, target: string) =>
    setProgress({
      kind,
      from,
      target,
      phase: "running",
      path,
      clusterId,
      epoch,
      session,
      awaitingUser: kind === "install" && user === null,
      deadline: Date.now() + maxWaitMs,
    });
  return {
    progress: current ? progress : null,
    start,
    clear: () => setProgress(null),
  };
}
