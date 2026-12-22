import { useState } from "react";
import { Input } from "@/components/ui/Input.tsx";
import type {
  LimitConfig,
  ResourcePair,
} from "@/src/islands/NamespaceLimitsWizard.tsx";

interface LimitRangeValuesStepProps {
  limits: LimitConfig;
  errors: Record<string, string>;
  onUpdateLimits: <K extends keyof LimitConfig>(
    field: K,
    value: LimitConfig[K],
  ) => void;
  onUpdateResourcePair: (
    configKey: keyof LimitConfig,
    resourceKey: "cpu" | "memory",
    value: string,
  ) => void;
}

export function LimitRangeValuesStep({
  limits,
  errors,
  onUpdateLimits,
  onUpdateResourcePair,
}: LimitRangeValuesStepProps) {
  const [showAdvanced, setShowAdvanced] = useState(false);
  const podMax = (field: "cpu" | "memory", value: string) => {
    const next = { ...(limits.podMax ?? { cpu: "", memory: "" }) };
    next[field] = value;
    onUpdateLimits("podMax", next.cpu || next.memory ? next : undefined);
  };

  return (
    <div className="flex flex-col gap-4">
      <h2 className="m-0 text-sm font-medium text-text-primary">
        Container limits
      </h2>

      {(
        [
          [
            "containerDefault",
            "Default limits",
            "Applied to containers that set no limits.",
          ],
          [
            "containerDefaultRequest",
            "Default requests",
            "Applied to containers that set no requests.",
          ],
          ["containerMax", "Maximum", "The most one container may set."],
          ["containerMin", "Minimum", "The least one container may set."],
        ] as const
      ).map(([key, title, hint]) => (
        <fieldset key={key}>
          <legend className="text-sm font-medium text-text-secondary">
            {title}
            <span aria-hidden="true" className="text-danger">
              {" "}
              *
            </span>
          </legend>
          <p className="mb-2 text-xs text-text-muted">{hint}</p>
          <div className="grid grid-cols-2 gap-3">
            <Input
              id={`limit-${key}-cpu`}
              label="CPU"
              value={(limits[key] as ResourcePair | undefined)?.cpu ?? ""}
              onChange={(e) =>
                onUpdateResourcePair(key, "cpu", e.currentTarget.value)
              }
              placeholder="e.g. 250m"
              error={errors[`${key}Cpu`]}
            />
            <Input
              id={`limit-${key}-memory`}
              label="Memory"
              value={(limits[key] as ResourcePair | undefined)?.memory ?? ""}
              onChange={(e) =>
                onUpdateResourcePair(key, "memory", e.currentTarget.value)
              }
              placeholder="e.g. 256Mi"
              error={errors[`${key}Memory`]}
            />
          </div>
        </fieldset>
      ))}

      <button
        type="button"
        aria-expanded={showAdvanced}
        onClick={() => setShowAdvanced((prev) => !prev)}
        className="self-start text-sm font-medium text-brand hover:underline"
      >
        {showAdvanced ? "Hide" : "Show"} advanced options
      </button>

      {showAdvanced && (
        <div className="flex flex-col gap-4 border-t border-border-subtle pt-4">
          <fieldset>
            <legend className="mb-2 text-sm font-medium text-text-secondary">
              Pod limits (optional)
            </legend>
            <div className="grid grid-cols-2 gap-3">
              <Input
                id="limit-pod-cpu"
                label="Max CPU per pod"
                value={limits.podMax?.cpu ?? ""}
                onChange={(e) => podMax("cpu", e.currentTarget.value)}
                placeholder="No limit"
              />
              <Input
                id="limit-pod-memory"
                label="Max memory per pod"
                value={limits.podMax?.memory ?? ""}
                onChange={(e) => podMax("memory", e.currentTarget.value)}
                placeholder="No limit"
              />
            </div>
          </fieldset>

          <fieldset>
            <legend className="mb-2 text-sm font-medium text-text-secondary">
              PersistentVolumeClaim storage (optional)
            </legend>
            <div className="grid grid-cols-2 gap-3">
              <Input
                id="limit-pvc-min"
                label="Min storage"
                value={limits.pvcMinStorage ?? ""}
                onChange={(e) =>
                  onUpdateLimits(
                    "pvcMinStorage",
                    e.currentTarget.value || undefined,
                  )
                }
                placeholder="e.g. 1Gi"
              />
              <Input
                id="limit-pvc-max"
                label="Max storage"
                value={limits.pvcMaxStorage ?? ""}
                onChange={(e) =>
                  onUpdateLimits(
                    "pvcMaxStorage",
                    e.currentTarget.value || undefined,
                  )
                }
                placeholder="e.g. 100Gi"
              />
            </div>
          </fieldset>
        </div>
      )}
    </div>
  );
}
