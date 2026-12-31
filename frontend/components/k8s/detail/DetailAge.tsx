import { useSyncExternalStore } from "react";
import { Timestamp } from "@/components/ui/Field.tsx";
import { age, relativeTime } from "@/lib/format.ts";

// Share one display timer across the visible labels, including long event
// tables. Subscriptions start only on the client and end with the last label.
const listeners = new Set<() => void>();
let timer: ReturnType<typeof setInterval> | undefined;

function refresh() {
  for (const notify of listeners) notify();
}

function syncVisibility() {
  clearInterval(timer);
  timer = undefined;
  if (document.visibilityState === "hidden") return;
  timer = setInterval(refresh, 30_000);
  refresh();
}

function subscribe(notify: () => void) {
  listeners.add(notify);
  if (listeners.size === 1) {
    document.addEventListener("visibilitychange", syncVisibility);
    syncVisibility();
  }
  return () => {
    listeners.delete(notify);
    if (!listeners.size) {
      document.removeEventListener("visibilitychange", syncVisibility);
      clearInterval(timer);
      timer = undefined;
    }
  };
}

// Use the displayed string as the snapshot so unchanged labels skip rendering.
export function DetailAge({ iso }: { iso: string }) {
  const read = () => age(iso);
  return useSyncExternalStore(subscribe, read, read);
}

export function DetailTimestamp({ iso }: { iso: string }) {
  const read = () => relativeTime(iso);
  useSyncExternalStore(subscribe, read, read);
  return <Timestamp iso={iso} />;
}
