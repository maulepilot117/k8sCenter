import { useId } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import {
  ENV_VAR_NAME_REGEX,
  MAX_PORT,
  PROTOCOL_OPTIONS,
} from "@/lib/wizard-constants.ts";
import type { EnvVarEntry, PortEntry } from "@/lib/wizard-types.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface ContainerFormProps {
  image: string;
  command: string;
  args: string;
  ports: PortEntry[];
  envVars: EnvVarEntry[];
  requestCpu: string;
  requestMemory: string;
  limitCpu: string;
  limitMemory: string;
  errors: Record<string, string>;
  onChange: (field: string, value: unknown) => void;
}

type EnvSourceType = "literal" | "configmap" | "secret";

/**
 * Derive the UI source type from an EnvVarEntry. A chosen source whose name is
 * still empty is the one ref that is "" while the other is absent.
 */
function envSourceType(e: EnvVarEntry): EnvSourceType {
  if (e.configMapRef) return "configmap";
  if (e.secretRef) return "secret";
  if (e.configMapRef === "" && e.secretRef === undefined) return "configmap";
  if (e.secretRef === "" && e.configMapRef === undefined) return "secret";
  return "literal";
}

/**
 * Why a label or data list cannot be sent as typed: the payload is a map, so a
 * row without a key and a repeated key would both vanish from it.
 */
export function keyValueError(
  entries: Array<{ key: string; value: string }>,
): string | undefined {
  const seen = new Set<string>();
  for (const { key, value } of entries) {
    const k = key.trim();
    if (!k) {
      if (value) return "A row has a value but no key";
      continue;
    }
    if (seen.has(k)) return `Duplicate key "${k}"`;
    seen.add(k);
  }
}

/**
 * Field errors for port and env var rows. A half-filled row is an error
 * because the preview payload leaves out rows with no port or no name.
 */
export function containerRowErrors(
  ports: Array<{ name?: string; containerPort: number; protocol: string }>,
  envVars: Array<{
    name: string;
    value?: string;
    configMapRef?: string;
    secretRef?: string;
    ref?: string;
    key?: string;
  }>,
): Record<string, string> {
  const errs: Record<string, string> = {};
  ports.forEach((p, i) => {
    const field = `ports[${i}].containerPort`;
    if (p.containerPort) {
      if (p.containerPort < 1 || p.containerPort > MAX_PORT) {
        errs[field] = `Must be 1-${MAX_PORT}`;
      }
    } else if (p.name || p.protocol !== "TCP") {
      errs[field] = "Port is required";
    }
  });
  envVars.forEach((e, i) => {
    const field = `envVars[${i}].name`;
    if (e.name) {
      if (!ENV_VAR_NAME_REGEX.test(e.name))
        errs[field] = "Invalid env var name";
    } else if (e.value || e.configMapRef || e.secretRef || e.ref || e.key) {
      errs[field] = "Name is required";
    }
  });
  return errs;
}

export function ContainerForm({
  image,
  command,
  args,
  ports,
  envVars,
  requestCpu,
  requestMemory,
  limitCpu,
  limitMemory,
  errors,
  onChange,
}: ContainerFormProps) {
  const uid = useId();
  const portKeys = useRowKeys(ports.length);
  const envKeys = useRowKeys(envVars.length);

  // --- Port helpers ---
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
    onChange("ports", [...ports, { containerPort: 0, protocol: "TCP" }]);
  };

  const removePort = (index: number) => {
    portKeys.removeAt(index);
    onChange(
      "ports",
      ports.filter((_, i) => i !== index),
    );
  };

  // --- Env var helpers ---
  const updateEnvVar = (
    index: number,
    field: keyof EnvVarEntry,
    val: string,
  ) => {
    const updated = [...envVars];
    updated[index] = { ...updated[index], [field]: val };
    onChange("envVars", updated);
  };

  const changeEnvSource = (index: number, source: string) => {
    const updated = [...envVars];
    const entry = { ...updated[index] };
    // Reset ref fields when switching source type
    if (source === "literal") {
      entry.configMapRef = "";
      entry.secretRef = "";
      entry.key = "";
    } else if (source === "configmap") {
      entry.value = "";
      entry.configMapRef ??= "";
      delete (entry as Partial<EnvVarEntry>).secretRef;
    } else if (source === "secret") {
      entry.value = "";
      entry.secretRef ??= "";
      delete (entry as Partial<EnvVarEntry>).configMapRef;
    }
    updated[index] = entry;
    onChange("envVars", updated);
  };

  const addEnvVar = () => {
    if (envVars.length >= 50) return;
    onChange("envVars", [
      ...envVars,
      { name: "", value: "", configMapRef: "", secretRef: "", key: "" },
    ]);
  };

  const removeEnvVar = (index: number) => {
    envKeys.removeAt(index);
    onChange(
      "envVars",
      envVars.filter((_, i) => i !== index),
    );
  };

  const ENV_SOURCE_OPTIONS = [
    { value: "literal", label: "Value" },
    { value: "configmap", label: "ConfigMap" },
    { value: "secret", label: "Secret" },
  ];

  const resourceFields = [
    ["requestCpu", "CPU request", requestCpu, "100m"],
    ["requestMemory", "Memory request", requestMemory, "128Mi"],
    ["limitCpu", "CPU limit", limitCpu, "500m"],
    ["limitMemory", "Memory limit", limitMemory, "256Mi"],
  ] as const;

  return (
    <div className="space-y-8 max-w-2xl">
      <Input
        id={`${uid}-image`}
        label="Container image"
        value={image}
        onChange={(e) => onChange("image", e.currentTarget.value)}
        placeholder="nginx:latest"
        error={errors.image}
        required
      />

      <Input
        id={`${uid}-command`}
        label="Command"
        value={command}
        onChange={(e) => onChange("command", e.currentTarget.value)}
        placeholder="/bin/sh -c"
        description="Overrides the image entrypoint. Split on spaces; quotes do not group words."
      />

      <Input
        id={`${uid}-args`}
        label="Arguments"
        value={args}
        onChange={(e) => onChange("args", e.currentTarget.value)}
        placeholder="--port 8080"
        description="Passed to the command. Split on spaces; quotes do not group words."
      />

      <div className="space-y-3">
        <h3 className="text-sm font-medium text-text-secondary">
          Container ports
        </h3>
        {ports.map((port, i) => (
          <div key={portKeys.keyAt(i)} className="flex items-end gap-2">
            <div className="w-32">
              <Input
                id={`${uid}-port-${portKeys.keyAt(i)}`}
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
            <div className="w-28">
              <Select
                id={`${uid}-protocol-${portKeys.keyAt(i)}`}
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
        ))}
        {ports.length < 20 && <AddButton onClick={addPort}>Add port</AddButton>}
      </div>

      <div className="space-y-3">
        <h3 className="text-sm font-medium text-text-secondary">
          Environment variables
        </h3>
        {envVars.map((env, i) => {
          const source = envSourceType(env);
          const id = `${uid}-env-${envKeys.keyAt(i)}`;
          const refField =
            source === "configmap" ? "configMapRef" : "secretRef";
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
                    value={source}
                    onChange={(e) => changeEnvSource(i, e.currentTarget.value)}
                    options={ENV_SOURCE_OPTIONS}
                  />
                </div>
                <RemoveButton
                  onClick={() => removeEnvVar(i)}
                  title="Remove env var"
                  className="p-2 mb-1"
                />
              </div>
              {source === "literal" ? (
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
                    label={source === "configmap" ? "ConfigMap" : "Secret"}
                    value={env[refField] ?? ""}
                    onChange={(e) =>
                      updateEnvVar(i, refField, e.currentTarget.value)
                    }
                    placeholder={
                      source === "configmap" ? "configmap-name" : "secret-name"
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

      <div className="space-y-3">
        <h3 className="text-sm font-medium text-text-secondary">
          Resource requests and limits
        </h3>
        <div className="grid grid-cols-2 gap-4">
          {resourceFields.map(([field, label, value, placeholder]) => (
            <Input
              key={field}
              id={`${uid}-${field}`}
              label={label}
              value={value}
              onChange={(e) => onChange(field, e.currentTarget.value)}
              placeholder={placeholder}
              error={errors[field]}
            />
          ))}
        </div>
        <p className="text-xs text-text-muted">
          CPU such as <span className="font-mono">100m</span> or{" "}
          <span className="font-mono">0.5</span>; memory such as{" "}
          <span className="font-mono">128Mi</span> or{" "}
          <span className="font-mono">1Gi</span>.
        </p>
      </div>
    </div>
  );
}
