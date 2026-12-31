import { useLayoutEffect, useMemo, useRef, useState } from "react";
import type { K8sResource } from "@/lib/k8s-types.ts";

// The ordinary page is 100 rows. In a production React fixture 500 rows
// already mounted 4,000 cells. Keep the first two pages unwindowed.
const LIMIT = 250;
const ESTIMATE = 48;
const OVERSCAN = 10;
const NO_ROWS: K8sResource[] = [];

export function useRowWindow(rows: K8sResource[], enabled: boolean) {
  const table = useRef<HTMLDivElement>(null);
  const [all, setAll] = useState(false);
  const [focus, setFocus] = useState<string>();
  const [viewport, setViewport] = useState({ top: 0, height: 800 });
  const [revision, remeasure] = useState(0);
  const heights = useMemo(() => new WeakMap<K8sResource, number>(), []);
  const large = enabled && rows.length > LIMIT;
  const active = large && !all;
  // biome-ignore lint/correctness/useExhaustiveDependencies: revision invalidates height measurements stored by object identity.
  const offsets = useMemo(() => {
    const out = [0];
    if (active)
      for (const row of rows)
        out.push(out[out.length - 1] + (heights.get(row) ?? ESTIMATE));
    return out;
  }, [active, rows, heights, revision]);
  const slice = useMemo(() => {
    if (!active) return;
    const { top, height } = viewport;
    let first = 0;
    while (first < rows.length - 1 && offsets[first + 1] < top) first++;
    let end = first + 1;
    while (end < rows.length && offsets[end] < top + height) end++;
    first = Math.max(0, first - OVERSCAN);
    end = Math.min(rows.length, end + OVERSCAN);
    const indices = Array.from({ length: end - first }, (_, i) => first + i);
    // A keyboard or pointer focus can outlive a scroll or watch reorder.
    // Keep that exact keyed row (and its neighbours for Tab) in DOM order.
    const pinned = focus ? rows.findIndex((r) => r.metadata.uid === focus) : -1;
    if (pinned >= 0) {
      for (
        let i = Math.max(0, pinned - 1);
        i <= Math.min(rows.length - 1, pinned + 1);
        i++
      ) {
        if (i < first || i >= end) indices.push(i);
      }
      indices.sort((a, b) => a - b);
    }
    return { indices, visible: indices.map((i) => rows[i]) };
  }, [active, rows, focus, offsets, viewport]);
  useLayoutEffect(() => {
    const root = table.current;
    if (!root || !slice) return;
    function sync() {
      if (!root) return;
      const top = root.scrollTop,
        height = root.clientHeight || 800;
      setViewport((prev) =>
        prev.top === top && prev.height === height ? prev : { top, height },
      );
    }
    function onFocus(e: FocusEvent) {
      if (e.target instanceof Element)
        setFocus(
          e.target.closest<HTMLElement>("[data-window-uid]")?.dataset.windowUid,
        );
    }
    sync();
    root.addEventListener("scroll", sync, { passive: true });
    root.addEventListener("focusin", onFocus);
    const observer =
      typeof ResizeObserver !== "undefined"
        ? new ResizeObserver((entries) => {
            let changed = false;
            for (const { target } of entries) {
              if (target === root) {
                sync();
                continue;
              }
              const row =
                rows[Number(target.getAttribute("aria-rowindex")) - 2];
              const height = (target as HTMLElement).offsetHeight;
              if (row && height && heights.get(row) !== height) {
                heights.set(row, height);
                changed = true;
              }
            }
            if (changed) remeasure((v) => v + 1);
          })
        : null;
    observer?.observe(root);
    for (const row of root.querySelectorAll("[data-window-uid]"))
      observer?.observe(row);
    return () => {
      root.removeEventListener("scroll", sync);
      root.removeEventListener("focusin", onFocus);
      observer?.disconnect();
    };
  }, [slice, rows, heights]);
  return {
    large,
    all,
    setAll,
    // During refresh only the skeleton is visible. Avoid materializing
    // every cached row and menu while windowing is disabled.
    visible: enabled ? (slice?.visible ?? rows) : NO_ROWS,
    windowing: slice
      ? { table, offsets, indices: slice.indices, total: rows.length }
      : undefined,
  };
}
