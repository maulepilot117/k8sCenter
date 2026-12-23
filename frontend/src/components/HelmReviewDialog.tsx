import { type ReactNode, useEffect, useRef } from "react";
import { UnifiedDiff } from "./UnifiedDiff.tsx";

export function DiffSection({
  title,
  diff,
  truncated,
}: {
  title: string;
  diff: string;
  truncated: boolean;
}) {
  return (
    <section className="mb-4">
      <h4 className="mb-1 text-sm font-medium text-text-primary">{title}</h4>
      <UnifiedDiff diff={diff} truncated={truncated} />
    </section>
  );
}

/** The modal shell shared by the upgrade and rollback reviews. */
export function HelmReviewDialog({
  title,
  confirmLabel,
  confirmDisabled,
  error,
  onConfirm,
  onClose,
  children,
}: {
  title: string;
  confirmLabel: string;
  confirmDisabled: boolean;
  error: string | null;
  onConfirm: () => void;
  onClose: () => void;
  children: ReactNode;
}) {
  const dialogRef = useRef<HTMLDivElement>(null);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  useEffect(() => {
    const opener = document.activeElement as HTMLElement | null;
    dialogRef.current?.focus();
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCloseRef.current();
    };
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("keydown", onKey);
      opener?.focus();
    };
  }, []);

  const trapTab = (e: React.KeyboardEvent) => {
    if (e.key !== "Tab") return;
    const els = Array.from(
      dialogRef.current?.querySelectorAll<HTMLElement>(
        "select:not([disabled]), button:not([disabled]), a[href], textarea, [contenteditable=true]",
      ) ?? [],
    );
    if (els.length === 0) return;
    const first = els[0];
    const last = els[els.length - 1];
    if (e.shiftKey && document.activeElement === first) {
      e.preventDefault();
      last.focus();
    } else if (!e.shiftKey && document.activeElement === last) {
      e.preventDefault();
      first.focus();
    }
  };

  return (
    <div
      className="glass-scrim fixed inset-0 z-50 flex items-center justify-center"
      onClick={onClose}
    >
      <div
        ref={dialogRef}
        tabIndex={-1}
        onKeyDown={trapTab}
        role="dialog"
        aria-modal="true"
        aria-label={title}
        className="glass-elevated w-full max-w-3xl rounded-2xl p-6 max-h-[90vh] overflow-y-auto"
        onClick={(e) => e.stopPropagation()}
      >
        <h3 className="text-lg font-medium text-text-primary mb-4">{title}</h3>
        {children}
        {error && (
          <p className="mb-3 whitespace-pre-wrap break-words text-sm text-error">
            {error}
          </p>
        )}
        <div className="flex justify-end gap-3">
          <button
            type="button"
            onClick={onClose}
            className="rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
          >
            Cancel
          </button>
          <button
            type="button"
            disabled={confirmDisabled}
            onClick={onConfirm}
            className="cursor-pointer rounded-md bg-accent px-4 py-2 text-sm font-medium text-(--bg-base) disabled:opacity-50"
          >
            {confirmLabel}
          </button>
        </div>
      </div>
    </div>
  );
}
