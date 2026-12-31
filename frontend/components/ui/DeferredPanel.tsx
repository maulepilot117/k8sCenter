import { type ComponentType, useEffect, useState } from "react";

export type PanelLoader<P> = () => Promise<{ default: ComponentType<P> }>;

// Supply a module-level loader. A local loading state lets the panel mount
// as soon as its import completes, without delaying keyboard tab changes.
export function DeferredPanel<P extends object>({
  label,
  load,
  panelProps,
  onDismiss,
}: {
  label: string;
  load: PanelLoader<P>;
  panelProps: P;
  onDismiss?: () => void;
}) {
  const [result, setResult] = useState<{
    loader: PanelLoader<P>;
    panel: ComponentType<P> | null;
  }>();
  useEffect(() => {
    let active = true;
    load().then(
      ({ default: panel }) => {
        if (active) setResult({ loader: load, panel });
      },
      () => {
        if (active) setResult({ loader: load, panel: null });
      },
    );
    return () => {
      active = false;
    };
  }, [load]);

  const pending = result?.loader !== load;
  useEffect(() => {
    if (!onDismiss || !pending) return;
    const cancel = (event: KeyboardEvent) => {
      if (event.key === "Escape" && !event.defaultPrevented) onDismiss();
    };
    window.addEventListener("keydown", cancel);
    return () => window.removeEventListener("keydown", cancel);
  }, [onDismiss, pending]);

  if (pending)
    return (
      <div>
        <span role="status">Loading {label}…</span>
        {onDismiss && (
          <button type="button" onClick={onDismiss}>
            Cancel
          </button>
        )}
      </div>
    );
  const Panel = result.panel;
  if (Panel) return <Panel {...panelProps} />;
  // Never auto-reload after a rollout. The user may have unsaved edits.
  return (
    <div role="alert">
      Could not load {label}. Save any edits before reloading the page.
      {onDismiss && (
        <button type="button" onClick={onDismiss}>
          Dismiss
        </button>
      )}
    </div>
  );
}
