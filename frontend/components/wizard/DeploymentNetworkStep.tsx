import { useId } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { PROTOCOL_OPTIONS } from "@/lib/wizard-constants.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface PortEntry {
  name: string;
  containerPort: number;
  protocol: string;
}

interface EnvVarEntry {
  name: string;
  type: "literal" | "configmap" | "secret";
  value: string;
  ref: string;
  key: string;
}

interface DeploymentNetworkProps {
  ports: PortEntry[];
  envVars: EnvVarEntry[];
  errors: Record<string, string>;
  onChange: (field: string, value: unknown) => void;
}

const ENV_TYPE_OPTIONS = [
  { value: "literal", label: "Value" },
  { value: "configmap", label: "ConfigMap" },
  { value: "secret", label: "Secret" },
];

export function DeploymentNetworkStep({
  ports,
  envVars,
  errors,
  onChange,
}: DeploymentNetworkProps) {
  const uid = useId();
  const portKeys = useRowKeys(ports.length);
  const envKeys = useRowKeys(envVars.length);

  const updatePort = (
    index: number,
    field: keyof PortEntry,
    val: string | number,
  ) => {
    const updated = [...ports];
    updated[index] = { ...updated[index], [field]: val };
    onChange("ports", updated);
  };

  const addPort = () => {
    if (ports.length >= 20) return;
    onChange("ports", [
      ...ports,
      { name: "", containerPort: 0, protocol: "TCP" },
    ]);
  };

  const removePort = (index: number) => {
    portKeys.removeAt(index);
    onChange(
      "ports",
      ports.filter((_, i) => i !== index),
    );
  };

  const updateEnvVar = (
    index: number,
    field: keyof EnvVarEntry,
    val: string,
  ) => {
    const updated = [...envVars];
    updated[index] = { ...updated[index], [field]: val };
    onChange("envVars", updated);
  };

  const addEnvVar = () => {
    if (envVars.length >= 50) return;
    onChange("envVars", [
      ...envVars,
      { name: "", type: "literal" as const, value: "", ref: "", key: "" },
    ]);
  };

  const removeEnvVar = (index: number) => {
    envKeys.removeAt(index);
    onChange(
      "envVars",
      envVars.filter((_, i) => i !== index),
    );
  };

  return (
    <div className="space-y-8 max-w-2xl">
      <div className="space-y-3">
        <h3 className="text-sm font-medium text-text-secondary">
          Container ports
        </h3>
        {ports.map((port, i) => {
          const id = `${uid}-port-${portKeys.keyAt(i)}`;
          return (
            <div key={portKeys.keyAt(i)} className="flex items-end gap-2">
              <div className="min-w-0 flex-1">
                <Input
                  id={`${id}-name`}
                  label={i === 0 ? "Name" : undefined}
                  aria-label={i === 0 ? undefined : `Port name ${i + 1}`}
                  value={port.name}
                  onChange={(e) => updatePort(i, "name", e.currentTarget.value)}
                  placeholder="http"
                />
              </div>
              <div className="w-28">
                <Input
                  id={`${id}-number`}
                  label={i === 0 ? "Port" : undefined}
                  aria-label={i === 0 ? undefined : `Port ${i + 1}`}
                  type="number"
                  value={port.containerPort ? String(port.containerPort) : ""}
                  onChange={(e) =>
                    updatePort(
                      i,
                      "containerPort",
                      parseInt(e.currentTarget.value, 10) || 0,
                    )
                  }
                  placeholder="80"
                  min={1}
                  max={65535}
                  error={errors[`ports[${i}].containerPort`]}
                />
              </div>
              <div className="w-24">
                <Select
                  id={`${id}-protocol`}
                  label={i === 0 ? "Protocol" : undefined}
                  aria-label={i === 0 ? undefined : `Protocol ${i + 1}`}
                  value={port.protocol}
                  onChange={(e) =>
                    updatePort(i, "protocol", e.currentTarget.value)
                  }
                  options={PROTOCOL_OPTIONS}
                />
              </div>
              <RemoveButton
                onClick={() => removePort(i)}
                title="Remove port"
                className="p-2 mb-1"
              />
            </div>
          );
        })}
        {ports.length < 20 && <AddButton onClick={addPort}>Add port</AddButton>}
      </div>

      <div className="space-y-3">
        <h3 className="text-sm font-medium text-text-secondary">
          Environment variables
        </h3>
        {envVars.map((env, i) => {
          const id = `${uid}-env-${envKeys.keyAt(i)}`;
          return (
            <div
              key={envKeys.keyAt(i)}
              className="space-y-2 border-l border-border-primary pl-3"
            >
              <div className="flex items-end gap-2">
                <div className="min-w-0 flex-1">
                  <Input
                    id={`${id}-name`}
                    label="Name"
                    value={env.name}
                    onChange={(e) =>
                      updateEnvVar(i, "name", e.currentTarget.value)
                    }
                    placeholder="MY_VAR"
                    error={errors[`envVars[${i}].name`]}
                  />
                </div>
                <div className="w-36">
                  <Select
                    id={`${id}-source`}
                    label="Source"
                    value={env.type}
                    onChange={(e) =>
                      updateEnvVar(i, "type", e.currentTarget.value)
                    }
                    options={ENV_TYPE_OPTIONS}
                  />
                </div>
                <RemoveButton
                  onClick={() => removeEnvVar(i)}
                  title="Remove env var"
                  className="p-2 mb-1"
                />
              </div>
              {env.type === "literal" ? (
                <Input
                  id={`${id}-value`}
                  label="Value"
                  value={env.value}
                  onChange={(e) =>
                    updateEnvVar(i, "value", e.currentTarget.value)
                  }
                  placeholder="value"
                />
              ) : (
                <div className="grid grid-cols-2 gap-2">
                  <Input
                    id={`${id}-ref`}
                    label={env.type === "configmap" ? "ConfigMap" : "Secret"}
                    value={env.ref}
                    onChange={(e) =>
                      updateEnvVar(i, "ref", e.currentTarget.value)
                    }
                    placeholder={
                      env.type === "configmap"
                        ? "configmap-name"
                        : "secret-name"
                    }
                  />
                  <Input
                    id={`${id}-key`}
                    label="Key"
                    value={env.key}
                    onChange={(e) =>
                      updateEnvVar(i, "key", e.currentTarget.value)
                    }
                    placeholder="data-key"
                  />
                </div>
              )}
            </div>
          );
        })}
        {envVars.length < 50 && (
          <AddButton onClick={addEnvVar}>Add environment variable</AddButton>
        )}
      </div>
    </div>
  );
}
