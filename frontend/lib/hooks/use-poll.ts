import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, apiGet } from "@/lib/api.ts";
import { failureOf } from "@/lib/networking-state.ts";
import { hasDom } from "@/src/lib/has-dom.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useReadScope } from "./use-read-scope.ts";

interface UsePollOptions<T> {
  /** Polling interval in milliseconds. */
  interval: number;
  /** Return false to stop polling (e.g., when configured: false). */
  shouldContinuePolling?: (data: T) => boolean;
  /** Set to false to disable polling entirely. */
  enabled?: boolean;
}

/** The HTTP status and endpoint reason of the last failed fetch. */
export interface PollFailure {
  status: number;
  reason?: string;
}

interface UsePollResult<T> {
  data: T | null;
  loading: boolean;
  error: string | null;
  /**
   * Status and reason of the last failed fetch, or null after a success or
   * for a failure with no HTTP response. Islands map it to a state with
   * lib/networking-state.ts rather than parsing the message.
   */
  failure: PollFailure | null;
  /** Trigger an immediate refetch outside the polling cycle. */
  refetch: () => Promise<void>;
  /** Timestamp of the last successful fetch. */
  lastFetchedAt: Date | null;
}

const MAX_CONSECUTIVE_FAILURES = 3;

/**
 * Polls an API endpoint at a fixed interval with error backoff.
 * Skips ticks when the tab is hidden. Pauses after 3 consecutive failures
 * and resumes on visibility change. Stops polling if shouldContinuePolling
 * returns false, and for good after a 403: a refused read stays refused, and
 * polling it again only repeats the refusal (#608 R5).
 */
export function usePoll<T>(
  url: string,
  opts: UsePollOptions<T>,
): UsePollResult<T> {
  const scope = useReadScope();
  const [data, setData] = useState<T | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [failure, setFailure] = useState<PollFailure | null>(null);
  const [lastFetchedAt, setLastFetchedAt] = useState<Date | null>(null);
  const intervalRef = useRef<number | null>(null);
  const failureCount = useRef(0);
  const stoppedRef = useRef(false);
  const doFetchRef = useRef<(() => Promise<void>) | null>(null);
  // Read by the interval and fetch callbacks, which outlive the render that
  // created them; the interval must not restart when only these change.
  const shouldContinueRef = useLatest(opts.shouldContinuePolling);

  useEffect(() => {
    if (!hasDom()) return;
    setData(null);
    setError(null);
    setFailure(null);
    setLastFetchedAt(null);
    setLoading(opts.enabled !== false && !scope.signedOut);
    if (opts.enabled === false || scope.signedOut || scope.signal.aborted)
      return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, scope.signal]);
    let pending: Promise<void> | undefined;
    let forbidden = false;

    // A new url starts from a clean slate: a refusal or failures recorded
    // for the previous one say nothing about this one.
    stoppedRef.current = false;
    failureCount.current = 0;
    let active = true;

    const startPolling = () => {
      intervalRef.current = setInterval(() => {
        if (document.hidden) return;
        if (stoppedRef.current) return;
        doFetch();
      }, opts.interval) as unknown as number;
    };

    function doFetch(): Promise<void> {
      if (!active || forbidden || signal.aborted) return Promise.resolve();
      pending ??= request().finally(() => {
        pending = undefined;
      });
      return pending;
    }

    async function request() {
      try {
        const resp = await apiGet<T>(url, {
          signal,
          clusterId: scope.clusterId,
        });
        if (!active || signal.aborted) return;
        setData(resp.data);
        setError(null);
        setFailure(null);
        failureCount.current = 0;
        setLastFetchedAt(new Date());

        // Check if polling should continue
        const shouldContinue = shouldContinueRef.current;
        if (shouldContinue && !shouldContinue(resp.data)) {
          stoppedRef.current = true;
          if (intervalRef.current !== null) {
            clearInterval(intervalRef.current);
            intervalRef.current = null;
          }
        }

        // A manual refetch can succeed while polling is paused after
        // failures; resume it rather than leave the panel frozen.
        if (active && !stoppedRef.current && intervalRef.current === null) {
          startPolling();
        }
      } catch (err) {
        if (!active || signal.aborted) return;
        setError(err instanceof Error ? err.message : "Failed to fetch data");
        setFailure(failureOf(err));
        failureCount.current++;

        // A 403 is final: stop, and do not resume on visibility change.
        if (err instanceof ApiError && err.status === 403) {
          setData(null);
          setLastFetchedAt(null);
          forbidden = true;
          stoppedRef.current = true;
        }

        // Pause polling after consecutive failures
        if (
          stoppedRef.current ||
          failureCount.current >= MAX_CONSECUTIVE_FAILURES
        ) {
          if (intervalRef.current !== null) {
            clearInterval(intervalRef.current);
            intervalRef.current = null;
          }
        }
      } finally {
        if (active) setLoading(false);
      }
    }

    doFetchRef.current = doFetch;

    // Initial fetch
    doFetch();

    // Start polling
    startPolling();

    // Resume polling on visibility change after failure pause
    const onVisibilityChange = () => {
      if (
        !document.hidden &&
        intervalRef.current === null &&
        !stoppedRef.current
      ) {
        failureCount.current = 0;
        doFetch();
        startPolling();
      }
    };
    document.addEventListener("visibilitychange", onVisibilityChange);

    return () => {
      active = false;
      doFetchRef.current = null;
      controller.abort();
      if (intervalRef.current !== null) {
        clearInterval(intervalRef.current);
        intervalRef.current = null;
      }
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  }, [url, opts.interval, opts.enabled, scope]);

  const refetch = useCallback(async () => {
    if (doFetchRef.current) await doFetchRef.current();
  }, []);

  return { data, loading, error, failure, refetch, lastFetchedAt };
}
