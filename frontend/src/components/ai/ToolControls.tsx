import { useEffect, useRef } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { pageSize, type ToolList } from "./remote-tools.ts";

export const hint = "m-0 text-sm text-text-secondary";
export const caption = "block text-sm font-medium text-text-secondary";
export const grid = "grid min-w-0 gap-3 sm:grid-cols-2";
export const actions = "flex flex-wrap items-center gap-2";
export const sectionTitle = "m-0 text-base font-semibold text-text-primary";

export function ToolStatus({ list }: { list: ToolList }) {
  const { rows, busy, error, offset, load } = list;
  if (busy)
    return (
      <p role="status" className={hint}>
        Updating tools…
      </p>
    );
  if (error)
    return (
      <div
        role="alert"
        className="flex flex-wrap items-center gap-2 text-sm text-warning"
      >
        {error}
        {!rows && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => void load(offset)}
          >
            Refresh tools
          </Button>
        )}
      </div>
    );
  return null;
}
export function ToolPages({ list }: { list: ToolList }) {
  const { rows, busy, offset, load } = list;
  if (!rows || (!offset && rows.length < pageSize)) return null;
  return (
    <nav aria-label="Tool pages" className={actions}>
      <Button
        variant="secondary"
        size="sm"
        disabled={busy || !offset}
        onClick={() => void load(offset - pageSize)}
      >
        Previous
      </Button>
      <span className={hint}>Page {offset / pageSize + 1}</span>
      <Button
        variant="secondary"
        size="sm"
        disabled={busy || rows.length < pageSize}
        onClick={() => void load(offset + pageSize)}
      >
        Next
      </Button>
    </nav>
  );
}
export function ToolData({ data }: { data: object }) {
  return (
    <pre className="m-0 max-h-64 overflow-auto rounded-lg border border-border-subtle bg-base p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap">
      {JSON.stringify(data, null, 2)}
    </pre>
  );
}
export function ToolConfirmation({
  message,
  confirm,
  accept,
  cancel,
}: {
  message: string;
  confirm: string;
  accept: () => void;
  cancel: () => void;
}) {
  const prompt = useRef<HTMLParagraphElement>(null);
  useEffect(() => {
    prompt.current?.focus();
  }, []);
  return (
    <div className={actions}>
      <p ref={prompt} tabIndex={-1} className="m-0 w-full text-sm text-warning">
        {message}
      </p>
      <Button size="sm" variant="secondary" onClick={cancel}>
        Cancel
      </Button>
      <Button size="sm" variant="danger" onClick={accept}>
        {confirm}
      </Button>
    </div>
  );
}
