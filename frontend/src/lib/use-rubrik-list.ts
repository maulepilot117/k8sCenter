/**
 * The selected cluster's Rubrik namespace list, as the backup pages read it.
 *
 * Each Rubrik status answer (one per cluster switch) decides what to ask:
 * nothing while the provider is off, not set up or unavailable, and
 * GET /v1/rubrik/namespaces once the cluster is mapped. The answer is folded
 * into a `RubrikInput`, so every page shows the same states the same way:
 * a 409 is "not set up", a 403 "not applicable", an RSC failure class is
 * "RSC failing" with the time of the last answer this page saw.
 *
 * `reload()` reads the list again, or the status when the cluster is not
 * mapped; `reload({ quiet: true })` keeps what is shown while it reads, for a
 * refresh after a write settles. If that quiet read fails, the list stays,
 * marked stale with the failure, so the pages show it as out of date and
 * never as unprotected (AE6); only a setup or access refusal replaces it.
 */

import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, apiGet } from "@/lib/api.ts";
import type { RubrikInput } from "@/lib/protection-overview.ts";
import type { RubrikNamespaceList } from "@/lib/rubrik-types.ts";
import { selectedCluster } from "@/src/lib/cluster.ts";
import {
  ensureRubrikStatus,
  reloadRubrikStatus,
  rubrikStatus,
} from "@/src/lib/rubrik-status.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

// Full literal: e2e/tests/api-routes.spec.ts checks every quoted "/v1/..."
// path is mounted.
const RUBRIK_NAMESPACES_URL = "/v1/rubrik/namespaces";

/** RSC's own failure classes: everything else is k8sCenter's. */
export const RSC_FAILURE: Record<string, string> = {
  auth_failed: "RSC refused k8sCenter's credentials",
  unreachable: "RSC could not be reached",
  rate_limited: "RSC is rate limiting requests",
  rsc_error: "RSC returned an answer k8sCenter could not use",
};

/**
 * The stale mark on a list kept after k8sCenter itself failed to read it
 * again: not an RSC failure class, so the pages do not blame RSC.
 */
export const REFRESH_FAILED = "client_refresh_failed";

/** Why Rubrik data is out of date or missing, for a stale or failing mark. */
export function rubrikStaleReason(reason?: string): string {
  if (reason === REFRESH_FAILED) {
    return "k8sCenter could not refresh the Rubrik data";
  }
  return RSC_FAILURE[reason ?? ""] ?? "RSC could not be asked";
}

/** Setup reasons only admins are sent (non-admins get not_set_up). */
const ADMIN_SETUP = new Set([
  "not_configured",
  "not_mapped",
  "mapping_invalid",
  "rsc_cluster_missing",
]);

export function useRubrikList(): {
  list: RubrikInput;
  reload: (opts?: { quiet?: boolean }) => void;
} {
  const status = useSignalValue(rubrikStatus);
  /** Bumped by reload() to read the list again. */
  const [tick, setTick] = useState(0);
  /**
   * The fetch time of the last list this page loaded, per cluster (when it
   * arrived, if the answer had none): what an RSC failure with no earlier
   * answer, or a kept list with no freshness, reports as the last fetch.
   */
  const lastFetched = useRef(new Map<string, string>());
  const [list, setList] = useState<RubrikInput>({ kind: "loading" });
  const gen = useRef(0);
  /** The next read keeps what is shown. */
  const quiet = useRef(false);

  useEffect(() => {
    ensureRubrikStatus();
  }, []);

  useEffect(() => {
    const g = ++gen.current;
    if (status.kind !== "enabled") {
      setList(
        status.kind === "disabled"
          ? { kind: "disabled" }
          : status.kind === "error"
            ? { kind: "error" }
            : { kind: "loading" },
      );
      return;
    }
    // A status without the cluster's state (an older or broken answer) is
    // one the page cannot act on: say Rubrik could not be loaded.
    const state = status.status.cluster?.state;
    if (!state) {
      setList({ kind: "error" });
      return;
    }
    if (state !== "mapped") {
      setList(
        state === "admin_only"
          ? { kind: "not_applicable" }
          : state === "unavailable"
            ? { kind: "error" }
            : { kind: "not_set_up", setupLink: ADMIN_SETUP.has(state) },
      );
      return;
    }
    void tick;
    const keep = quiet.current;
    quiet.current = false;
    if (!keep) setList({ kind: "loading" });
    const forCluster = selectedCluster.peek();
    apiGet<RubrikNamespaceList>(RUBRIK_NAMESPACES_URL)
      .then((res) => {
        if (gen.current !== g) return;
        lastFetched.current.set(
          forCluster,
          res.data.freshness?.fetchedAt ?? new Date().toISOString(),
        );
        setList({ kind: "loaded", list: res.data });
      })
      .catch((err) => {
        if (gen.current !== g) return;
        const reason = err instanceof ApiError ? err.reason : undefined;
        const code = err instanceof ApiError ? err.status : 0;
        if (code === 409) {
          setList({
            kind: "not_set_up",
            setupLink: ADMIN_SETUP.has(reason ?? ""),
          });
          return;
        }
        if (code === 403) {
          setList({ kind: "not_applicable" });
          return;
        }
        const rsc = !!reason && !!RSC_FAILURE[reason];
        const lastAt = lastFetched.current.get(forCluster);
        const failed: RubrikInput = rsc
          ? {
              kind: "rsc_failing",
              reason,
              // The last answer this page saw, else the connection's own
              // record (admins only, when the server keeps one).
              lastFetchedAt: lastAt ?? status.status.connection?.lastSuccessAt,
            }
          : { kind: "error" };
        if (!keep) {
          setList(failed);
          return;
        }
        // A failed refresh after a write keeps the list it showed, marked
        // stale with why: the rows stay, and nothing reads as unprotected.
        setList((prev) =>
          prev.kind === "loaded"
            ? {
                kind: "loaded",
                list: {
                  ...prev.list,
                  freshness: {
                    fetchedAt:
                      prev.list.freshness?.fetchedAt ??
                      lastAt ??
                      new Date().toISOString(),
                    stale: true,
                    error: rsc ? reason : REFRESH_FAILED,
                  },
                },
              }
            : failed,
        );
      });
  }, [status, tick]);

  const reload = useCallback((opts?: { quiet?: boolean }) => {
    // With no mapped cluster to list (not set up, an unreadable setup, a
    // failed status read), the setup is what to read again: it may have been
    // fixed since, and the new answer lists the namespaces if so.
    const s = rubrikStatus.peek();
    if (s.kind === "loading") return;
    if (s.kind !== "enabled" || s.status.cluster?.state !== "mapped") {
      void reloadRubrikStatus();
      return;
    }
    quiet.current = !!opts?.quiet;
    setTick((t) => t + 1);
  }, []);

  return { list, reload };
}
