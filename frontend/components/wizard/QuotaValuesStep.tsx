import { useState } from "react";
import { Input } from "@/components/ui/Input.tsx";
import type { QuotaConfig } from "@/src/islands/NamespaceLimitsWizard.tsx";

interface QuotaValuesStepProps {
  quota: QuotaConfig;
  errors: Record<string, string>;
  onUpdateQuota: <K extends keyof QuotaConfig>(
    field: K,
    value: QuotaConfig[K],
  ) => void;
}

export function QuotaValuesStep({
  quota,
  errors,
  onUpdateQuota,
}: QuotaValuesStepProps) {
  const [showAdvanced, setShowAdvanced] = useState(false);
  // An error in a collapsed section would block Continue with nothing shown.
  const open =
    showAdvanced ||
    Boolean(
      errors.secretsHard ||
        errors.configMapsHard ||
        errors.servicesHard ||
        errors.pvcsHard ||
        errors.warnThreshold ||
        errors.criticalThreshold,
    );
  const optionalNumber = (field: keyof QuotaConfig, typed: string) => {
    const v = parseInt(typed, 10);
    onUpdateQuota(field, Number.isNaN(v) ? undefined : v);
  };

  return (
    <div className="flex flex-col gap-4">
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="quota-cpu"
          label="CPU hard limit"
          required
          value={quota.cpuHard}
          onChange={(e) => onUpdateQuota("cpuHard", e.currentTarget.value)}
          placeholder="e.g. 8 or 8000m"
          error={errors.cpuHard}
        />
        <Input
          id="quota-memory"
          label="Memory hard limit"
          required
          value={quota.memoryHard}
          onChange={(e) => onUpdateQuota("memoryHard", e.currentTarget.value)}
          placeholder="e.g. 16Gi"
          error={errors.memoryHard}
        />
      </div>
      <Input
        id="quota-pods"
        label="Max pods"
        required
        type="number"
        min={1}
        max={1000}
        value={quota.podsHard}
        onChange={(e) =>
          onUpdateQuota("podsHard", parseInt(e.currentTarget.value, 10) || 1)
        }
        error={errors.podsHard}
      />

      <button
        type="button"
        aria-expanded={open}
        onClick={() => setShowAdvanced(!open)}
        className="self-start text-sm font-medium text-brand hover:underline"
      >
        {open ? "Hide" : "Show"} advanced options
      </button>

      {open && (
        <div className="flex flex-col gap-4 border-t border-border-subtle pt-4">
          <h3 className="m-0 text-sm font-medium text-text-primary">
            Count limits (optional)
          </h3>
          <div className="grid grid-cols-2 gap-3">
            {(
              [
                ["secretsHard", "Secrets"],
                ["configMapsHard", "ConfigMaps"],
                ["servicesHard", "Services"],
                ["pvcsHard", "PersistentVolumeClaims"],
              ] as const
            ).map(([field, label]) => (
              <Input
                key={field}
                id={`quota-${field}`}
                label={label}
                type="number"
                min={1}
                value={quota[field] ?? ""}
                onChange={(e) => optionalNumber(field, e.currentTarget.value)}
                placeholder="No limit"
                error={errors[field]}
              />
            ))}
          </div>
          <Input
            id="quota-gpu"
            label="GPU limit"
            value={quota.gpuHard ?? ""}
            onChange={(e) =>
              onUpdateQuota("gpuHard", e.currentTarget.value || undefined)
            }
            placeholder="e.g. 1 (nvidia.com/gpu)"
          />
          <div className="grid grid-cols-2 gap-3">
            <Input
              id="quota-warn"
              label="Warning at (% of quota)"
              type="number"
              min={1}
              max={100}
              value={quota.warnThreshold ?? ""}
              onChange={(e) =>
                optionalNumber("warnThreshold", e.currentTarget.value)
              }
              placeholder="80"
              error={errors.warnThreshold}
            />
            <Input
              id="quota-critical"
              label="Critical at (% of quota)"
              type="number"
              min={1}
              max={100}
              value={quota.criticalThreshold ?? ""}
              onChange={(e) =>
                optionalNumber("criticalThreshold", e.currentTarget.value)
              }
              placeholder="95"
              error={errors.criticalThreshold}
            />
          </div>
        </div>
      )}
    </div>
  );
}
