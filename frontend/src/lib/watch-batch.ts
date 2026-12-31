import type { K8sResource } from "@/lib/k8s-types.ts";
import { EVENT_ADDED, EVENT_DELETED, EVENT_MODIFIED } from "./ws.ts";

export type WSEvent = { eventType: string; object: unknown };

// The caller handles RESYNC before reducing. Preserve event order within a
// frame, including delete then recreate and updates to unloaded pages.
export function applyWatchBatch(
  rows: K8sResource[],
  pending: WSEvent[],
): K8sResource[] {
  const modified = new Map<string, K8sResource>();
  let current = rows;
  function flush() {
    if (!modified.size) return;
    current = current.map((r) => modified.get(r.metadata.uid) ?? r);
    modified.clear();
  }
  for (const { eventType, object } of pending) {
    if (!object || typeof object !== "object") continue;
    const resource = object as K8sResource;
    const uid = resource.metadata?.uid;
    if (!uid) continue;
    switch (eventType) {
      case EVENT_MODIFIED:
        modified.set(uid, resource);
        break;
      case EVENT_ADDED:
        flush();
        if (!current.some((r) => r.metadata.uid === uid))
          current = [...current, resource];
        break;
      case EVENT_DELETED:
        flush();
        current = current.filter((r) => r.metadata.uid !== uid);
        break;
    }
  }
  flush();
  return current;
}
