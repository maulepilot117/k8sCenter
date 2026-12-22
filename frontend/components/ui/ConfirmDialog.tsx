import {
  type ChangeEvent,
  type ReactNode,
  useEffect,
  useRef,
  useState,
} from "react";

export interface ConfirmDialogProps {
  title: string;
  message?: ReactNode;
  confirmLabel: string;
  danger?: boolean;
  /** If provided, user must type this string to enable the confirm button. */
  typeToConfirm?: string;
  loading?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}

let dialogIdCounter = 0;

export function ConfirmDialog({
  title,
  message,
  confirmLabel,
  danger = false,
  typeToConfirm,
  loading = false,
  onConfirm,
  onCancel,
}: ConfirmDialogProps) {
  const [input, setInput] = useState("");
  const dialogRef = useRef<HTMLDivElement>(null);
  const idPrefix = useRef(`confirm-dialog-${++dialogIdCounter}`);
  const titleId = `${idPrefix.current}-title`;
  const descId = `${idPrefix.current}-desc`;

  const canConfirm = !typeToConfirm || input === typeToConfirm;

  // Escape key handler
  useEffect(() => {
    const handler = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCancel();
    };
    globalThis.addEventListener("keydown", handler);

    return () => globalThis.removeEventListener("keydown", handler);
  }, [onCancel]);

  // A dangerous action starts on Cancel, so a stray Enter cannot confirm it.
  // biome-ignore lint/correctness/useExhaustiveDependencies: focuses once on open; a parent re-render must not pull focus back
  useEffect(() => {
    dialogRef.current
      ?.querySelector<HTMLElement>(
        typeToConfirm
          ? "input"
          : danger
            ? "button:first-of-type"
            : "button:last-of-type",
      )
      ?.focus();
  }, []);

  return (
    <div
      className="glass-scrim fixed inset-0 z-50 flex items-center justify-center"
      onClick={onCancel}
    >
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        aria-describedby={message ? descId : undefined}
        className="glass-elevated w-full max-w-md rounded-2xl p-6"
        onClick={(e) => e.stopPropagation()}
      >
        <h3 id={titleId} className="text-lg font-medium text-text-primary">
          {title}
        </h3>
        {message && (
          <p id={descId} className="mt-2 text-sm text-text-secondary">
            {message}
          </p>
        )}
        {typeToConfirm && (
          <div className="mt-4">
            <label
              htmlFor={`${idPrefix.current}-input`}
              className="block text-sm text-text-secondary"
            >
              Type{" "}
              <strong className="font-medium text-text-primary">
                {typeToConfirm}
              </strong>{" "}
              to confirm
            </label>
            <input
              id={`${idPrefix.current}-input`}
              type="text"
              value={input}
              onChange={(e: ChangeEvent<HTMLInputElement>) =>
                setInput(e.currentTarget.value)
              }
              className="mt-1 w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary"
              placeholder={typeToConfirm}
            />
          </div>
        )}
        <div className="mt-6 flex justify-end gap-3">
          <button
            type="button"
            onClick={onCancel}
            className="rounded-md border border-border-primary px-4 py-2 text-sm font-medium text-text-secondary hover:bg-hover"
          >
            Cancel
          </button>
          <button
            type="button"
            disabled={!canConfirm || loading}
            onClick={onConfirm}
            className={`cursor-pointer rounded-md px-4 py-2 text-sm font-medium disabled:opacity-50 ${
              danger
                ? "bg-error hover:bg-error/90"
                : "bg-brand hover:bg-brand/90"
            }`}
            style={{ color: "var(--bg-base)" }}
          >
            {loading ? "…" : confirmLabel}
          </button>
        </div>
      </div>
    </div>
  );
}
