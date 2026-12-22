import { createContext, type ReactNode, useContext, useId } from "react";

const FieldContext = createContext<{ id: string; hintId?: string } | null>(
  null,
);

/** Ids that tie a text or select control to the Field around it. */
export function useFieldControl() {
  const field = useContext(FieldContext);
  return { id: field?.id, "aria-describedby": field?.hintId };
}

/** Label + optional hint wrapper used by every wizard/form field. */
export default function Field({
  label,
  hint,
  children,
}: {
  label: string;
  hint?: string;
  children: ReactNode;
}) {
  const id = useId();
  const hintId = hint ? `${id}-hint` : undefined;
  return (
    <div className="space-y-1">
      <label
        htmlFor={id}
        className="block text-sm font-medium text-text-secondary"
      >
        {label}
      </label>
      <FieldContext.Provider value={{ id, hintId }}>
        {children}
      </FieldContext.Provider>
      {hint && (
        <p id={hintId} className="text-xs text-text-muted">
          {hint}
        </p>
      )}
    </div>
  );
}
