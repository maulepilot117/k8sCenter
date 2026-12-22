import { WIZARD_INPUT_CLASS } from "@/lib/wizard-constants.ts";

/** Which namespaces a Velero object covers; an empty selection means all. */
export function namespaceCoverage(
  selected: string[],
  verb: "backed up" | "restored",
): string {
  const source = verb === "restored" ? " in the backup" : "";
  if (selected.length === 0) {
    return `Every namespace${source} will be ${verb}.`;
  }
  const noun = selected.length === 1 ? "namespace" : "namespaces";
  return `Only ${selected.length} ${noun} will be ${verb}: ${selected.join(", ")}. All other namespaces are left out.`;
}

/** The coverage sentence above the review step's manifest. */
export function CoverageNote({
  selected,
  verb,
  edited,
}: {
  selected: string[];
  verb: "backed up" | "restored";
  /** The manifest was changed by hand, so the form no longer describes it. */
  edited: boolean;
}) {
  return (
    <p className="mb-3 text-sm text-text-secondary">
      {edited
        ? "You edited the manifest. Check its includedNamespaces and excludedNamespaces to see what is covered."
        : namespaceCoverage(selected, verb)}
    </p>
  );
}

export function NamespaceScopeField({
  id,
  namespaces,
  selected,
  verb,
  onChange,
}: {
  id: string;
  namespaces: string[];
  selected: string[];
  verb: "backed up" | "restored";
  onChange: (selected: string[]) => void;
}) {
  return (
    <div className="space-y-1">
      <label
        className="block text-sm font-medium text-text-secondary"
        htmlFor={id}
      >
        Include namespaces
      </label>
      <select
        id={id}
        multiple
        aria-describedby={`${id}-hint ${id}-coverage`}
        onChange={(e) =>
          onChange(
            Array.from(e.currentTarget.selectedOptions).map((o) => o.value),
          )
        }
        className={`${WIZARD_INPUT_CLASS} h-32`}
      >
        {namespaces.map((ns) => (
          <option
            key={ns}
            value={ns}
            // The selection of a multi-select is not a single value the JSX
            // types accept, so each option carries its own state.
            ref={(el) => {
              if (el) el.selected = selected.includes(ns);
            }}
          >
            {ns}
          </option>
        ))}
      </select>
      <p id={`${id}-hint`} className="text-xs text-text-muted">
        Select none to include all. Use Ctrl or Cmd and click to select several.
      </p>
      <div className="flex items-start justify-between gap-3">
        <p
          id={`${id}-coverage`}
          aria-live="polite"
          className="text-sm text-text-primary"
        >
          {selected.length} selected. {namespaceCoverage(selected, verb)}
        </p>
        {selected.length > 0 && (
          <button
            type="button"
            className="shrink-0 text-sm text-brand hover:underline"
            onClick={() => onChange([])}
          >
            Clear selection
          </button>
        )}
      </div>
    </div>
  );
}
