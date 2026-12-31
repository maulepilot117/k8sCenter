import {
  Fragment,
  type ReactNode,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { Button } from "@/components/ui/Button.tsx";
import { useReadScope } from "@/lib/hooks/use-read-scope.ts";

export interface PageScope {
  signal: AbortSignal;
  clusterId: string;
}

// Keep cursors out of URLs in the address bar, persisted state and shared
// caches. Remount the reader (including its rows) when the scope changes.
export function ScopedPages({
  children,
}: {
  children: (scope: PageScope) => ReactNode;
}) {
  const scope = useReadScope();
  // A new read lifetime can belong to the same user and cluster.
  const [lifetime, setLifetime] = useState({ signal: scope.signal, id: 0 });
  if (scope.signal !== lifetime.signal) {
    setLifetime({ signal: scope.signal, id: lifetime.id + 1 });
  }
  if (scope.signedOut || scope.signal.aborted) return null;
  const key = JSON.stringify([
    lifetime.id,
    scope.epoch,
    scope.clusterId,
    scope.user?.provider,
    scope.user?.id,
  ]);
  return (
    <Fragment key={key}>
      {children({ clusterId: scope.clusterId, signal: scope.signal })}
    </Fragment>
  );
}

// Cancel the previous request on navigation, scope change or unmount.
// The session signal also cancels a request awaiting a token refresh.
export function usePageRequest(session: AbortSignal) {
  const active = useRef<AbortController | null>(null);
  useEffect(() => () => active.current?.abort(), []);
  return useCallback(() => {
    active.current?.abort();
    active.current = new AbortController();
    return AbortSignal.any([session, active.current.signal]);
  }, [session]);
}

// Each entry anchors a page, never its data. Previous always reauthorizes.
// Re-reading a page invalidates every subsequent anchor, including after a
// live refresh or a read-status change.
export class CursorPages {
  private anchors = ["start"];
  private numbered = false;
  reset(numbered = this.numbered) {
    this.numbered = numbered;
    this.anchors = ["start"];
  }
  cursor(index: number) {
    return this.numbered ? undefined : this.anchors[index];
  }
  record(index: number, next?: string) {
    if (next === undefined) {
      // Older servers return totals even if the request contains a cursor.
      this.reset(true);
      return;
    }
    this.anchors.length = index + 1;
    if (next) this.anchors.push(next);
  }
}

export function PageMode({
  page,
  pages,
  go,
}: {
  page: number;
  pages: number | null;
  go: (page: number, numbered: boolean) => void;
}) {
  return pages === null ? (
    <Button
      variant="ghost"
      size="sm"
      type="button"
      onClick={() => go(page, true)}
    >
      Show exact total
    </Button>
  ) : (
    <form
      className="flex items-center gap-2"
      onSubmit={(event) => {
        event.preventDefault();
        const input = event.currentTarget.elements.namedItem(
          "jump",
        ) as HTMLInputElement;
        if (!input) return;
        const value = input.valueAsNumber;
        if (Number.isInteger(value) && value >= 1 && value <= pages)
          go(value, true);
      }}
    >
      {pages > 1 && (
        <>
          <input
            key={page}
            type="number"
            name="jump"
            aria-label="Jump to page"
            min={1}
            max={pages}
            defaultValue={page}
            className="w-20 rounded border border-border-primary bg-surface px-2 py-1"
          />
          <Button type="submit" variant="ghost" size="sm">
            Go
          </Button>
        </>
      )}
      <Button
        type="button"
        variant="ghost"
        size="sm"
        onClick={() => go(1, false)}
      >
        Fast paging
      </Button>
    </form>
  );
}
