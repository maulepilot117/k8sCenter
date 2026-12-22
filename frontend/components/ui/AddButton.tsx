import type { ReactNode } from "react";

/** The quiet "Add label" text button under a repeating list. */
export function AddButton({
  onClick,
  disabled,
  children,
}: {
  onClick: () => void;
  disabled?: boolean;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      disabled={disabled}
      className="text-sm font-medium text-brand hover:underline disabled:opacity-50 disabled:no-underline"
    >
      {children}
    </button>
  );
}
