import { Input } from "@/components/ui/Input.tsx";
import { Select } from "@/components/ui/Select.tsx";
import type { PresetKey } from "@/lib/namespace-presets.ts";
import { PRESETS } from "@/lib/namespace-presets.ts";
import type { FormState } from "@/src/islands/NamespaceLimitsWizard.tsx";

interface NamespacePresetStepProps {
  form: FormState;
  errors: Record<string, string>;
  namespaces: string[];
  onUpdateField: <K extends keyof FormState>(
    field: K,
    value: FormState[K],
  ) => void;
  onApplyPreset: (preset: PresetKey) => void;
}

export function NamespacePresetStep({
  form,
  errors,
  namespaces,
  onUpdateField,
  onApplyPreset,
}: NamespacePresetStepProps) {
  return (
    <div className="flex flex-col gap-4">
      <Select
        id="ns-limits-namespace"
        label="Namespace"
        required
        value={form.namespace}
        onChange={(e) => onUpdateField("namespace", e.currentTarget.value)}
        options={namespaces.map((ns) => ({ value: ns, label: ns }))}
        error={errors.namespace}
      />

      <fieldset>
        <legend className="mb-2 text-sm font-medium text-text-secondary">
          Preset
        </legend>
        <div className="grid grid-cols-2 gap-2">
          {(Object.keys(PRESETS) as PresetKey[]).map((key) => {
            const p = PRESETS[key];
            const isSelected = form.preset === key;
            return (
              <button
                key={key}
                type="button"
                aria-pressed={isSelected}
                onClick={() => onApplyPreset(key)}
                className={`cursor-pointer rounded-md border px-3 py-2 text-left ${
                  isSelected
                    ? "border-brand bg-accent-dim ring-1 ring-brand"
                    : "border-border-subtle hover:border-border-primary"
                }`}
              >
                <span className="block text-sm font-medium text-text-primary">
                  {p.label}
                </span>
                <span className="mt-1 block text-xs text-text-muted">
                  {p.description}
                </span>
              </button>
            );
          })}
        </div>
      </fieldset>

      <Input
        id="ns-limits-quota-name"
        label="ResourceQuota name"
        required
        value={form.quotaName}
        onChange={(e) => onUpdateField("quotaName", e.currentTarget.value)}
        placeholder="e.g. default-quota"
        error={errors.quotaName}
      />
      <Input
        id="ns-limits-limitrange-name"
        label="LimitRange name"
        required
        value={form.limitRangeName}
        onChange={(e) => onUpdateField("limitRangeName", e.currentTarget.value)}
        placeholder="e.g. default-limits"
        error={errors.limitRangeName}
      />
    </div>
  );
}
