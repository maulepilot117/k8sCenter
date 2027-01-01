import { useEffect, useState, useSyncExternalStore } from "react";
import { flushSync } from "react-dom";
import { sessionKey } from "@/lib/ai-session-key.ts";
import { onAccessTokenChange } from "@/lib/api.ts";
import { useAuth as authSignals } from "@/lib/auth.ts";
import {
  clusterEpoch,
  currentTarget,
  selectedCluster,
  selectedClusterGeneration,
  UNKNOWN_GENERATION,
} from "@/lib/cluster.ts";
import { effect } from "./signals.ts";
import { useSignalValue } from "./use-signal-value.ts";

export interface PinnedScope {
  key: string;
  clusterId: string;
  generation: string;
}
export function capture(): PinnedScope | null {
  const user = authSignals().user.value;
  const session = sessionKey();
  const { clusterId, generation, epoch } = currentTarget();
  if (
    !user?.aiEnabled ||
    !session ||
    !generation ||
    generation === UNKNOWN_GENERATION
  )
    return null;
  return {
    clusterId,
    generation,
    key: JSON.stringify([
      session,
      clusterId,
      generation,
      epoch,
      user.kubernetesUsername,
      user.kubernetesGroups,
      user.roles,
    ]),
  };
}

// A new identity or registration remounts the entire private subtree.
// Do not put drafts, message data or session identifiers in web storage.
export function useAIScope({ reloadOnRestore = false } = {}) {
  const user = useSignalValue(authSignals().user);
  const [invalidated, invalidate] = useState(false);
  const [suspended, setSuspended] = useState(false);
  useSignalValue(selectedCluster);
  useSignalValue(selectedClusterGeneration);
  useSignalValue(clusterEpoch);
  const sid = useSyncExternalStore(
    onAccessTokenChange,
    sessionKey,
    () => undefined,
  );
  const enabled = !!user?.aiEnabled && !!sid;
  useEffect(() => {
    if (!enabled) return;
    // The session cookie is shared by tabs. Never reuse an idle view after
    // another tab signs out, or after restoration from the back/forward cache.
    const clear = () => invalidate(true);
    const transition = (event: PageTransitionEvent) => {
      if (!event.persisted) return;
      // Drop the private subtree before caching. Only /ai reloads its
      // session. On other pages the panel reopens empty and fetches fresh
      // authorized settings without discarding unrelated unsaved work.
      flushSync(() => setSuspended(true));
      if (event.type !== "pageshow") return;
      if (reloadOnRestore) window.location.reload();
      else setSuspended(false);
    };
    window.addEventListener("pagehide", transition);
    window.addEventListener("pageshow", transition);
    let channel: BroadcastChannel | undefined;
    try {
      channel = new window.BroadcastChannel("kc:sign-out");
      channel.onmessage = clear;
    } catch {
      // Local token and cluster changes are still observed.
    }
    return () => {
      channel?.close();
      window.removeEventListener("pagehide", transition);
      window.removeEventListener("pageshow", transition);
    };
  }, [enabled, reloadOnRestore]);
  return enabled && !invalidated && !suspended ? capture() : null;
}

// Cancel before the next render, including during automatic token refresh.
export function watchScope(key: string, controller: AbortController) {
  const check = (): undefined => {
    if (capture()?.key !== key) controller.abort();
  };
  const off = effect(check);
  const unsubscribe = onAccessTokenChange(check);
  return () => {
    off();
    unsubscribe();
    controller.abort();
  };
}
