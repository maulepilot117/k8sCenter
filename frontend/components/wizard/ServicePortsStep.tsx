import { useId } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { KeyValueListEditor } from "@/components/ui/KeyValueListEditor.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { PROTOCOL_OPTIONS } from "@/lib/wizard-constants.ts";
import type { LabelEntry } from "@/lib/wizard-types.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface PortEntry {
  name: string;
  port: number;
  targetPort: number;
  protocol: string;
  nodePort: number;
}

interface ServicePortsProps {
  ports: PortEntry[];
  selector: LabelEntry[];
  serviceType: string;
  errors: Record<string, string>;
  onChange: (field: string, value: unknown) => void;
}

export function ServicePortsStep({
  ports,
  selector,
  serviceType,
  errors,
  onChange,
}: ServicePortsProps) {
  const uid = useId();
  const portKeys = useRowKeys(ports.length);
  const showNodePort =
    serviceType === "NodePort" || serviceType === "LoadBalancer";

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
      { name: "", port: 0, targetPort: 0, protocol: "TCP", nodePort: 0 },
    ]);
  };

  const removePort = (index: number) => {
    portKeys.removeAt(index);
    onChange(
      "ports",
      ports.filter((_, i) => i !== index),
    );
  };

  const updateSelector = (
    index: number,
    field: "key" | "value",
    val: string,
  ) => {
    const updated = [...selector];
    updated[index] = { ...updated[index], [field]: val };
    onChange("selector", updated);
  };

  const addSelector = () => {
    onChange("selector", [...selector, { key: "", value: "" }]);
  };

  const removeSelector = (index: number) => {
    onChange(
      "selector",
      selector.filter((_, i) => i !== index),
    );
  };

  return (
    <div className="space-y-8 max-w-2xl">
      <div className="space-y-1">
        <KeyValueListEditor
          label="Pod selector"
          entries={selector}
          onUpdate={updateSelector}
          onAdd={addSelector}
          onRemove={removeSelector}
          addLabel="Add selector"
        />
        <p className="text-xs text-text-muted">
          The Service sends traffic to pods that carry all of these labels.
        </p>
        {errors.selector && (
          <p className="text-sm text-danger">{errors.selector}</p>
        )}
      </div>

      <div className="space-y-3">
        <h3 className="text-sm font-medium text-text-secondary">
          Service ports
        </h3>
        {errors.ports && <p className="text-sm text-danger">{errors.ports}</p>}
        {ports.map((port, i) => {
          const id = `${uid}-${portKeys.keyAt(i)}`;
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
                  error={errors[`ports[${i}].name`]}
                />
              </div>
              <div className="w-20">
                <Input
                  id={`${id}-port`}
                  label={i === 0 ? "Port" : undefined}
                  aria-label={i === 0 ? undefined : `Port ${i + 1}`}
                  type="number"
                  value={port.port ? String(port.port) : ""}
                  onChange={(e) =>
                    updatePort(
                      i,
                      "port",
                      parseInt(e.currentTarget.value, 10) || 0,
                    )
                  }
                  placeholder="80"
                  min={1}
                  max={65535}
                  error={errors[`ports[${i}].port`]}
                />
              </div>
              <div className="w-20">
                <Input
                  id={`${id}-targetPort`}
                  label={i === 0 ? "Target" : undefined}
                  aria-label={i === 0 ? undefined : `Target port ${i + 1}`}
                  type="number"
                  value={port.targetPort ? String(port.targetPort) : ""}
                  onChange={(e) =>
                    updatePort(
                      i,
                      "targetPort",
                      parseInt(e.currentTarget.value, 10) || 0,
                    )
                  }
                  placeholder="8080"
                  min={1}
                  max={65535}
                  error={errors[`ports[${i}].targetPort`]}
                />
              </div>
              <div className="w-24 shrink-0">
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
              {showNodePort && (
                <div className="w-24">
                  <Input
                    id={`${id}-nodePort`}
                    label={i === 0 ? "NodePort" : undefined}
                    aria-label={i === 0 ? undefined : `NodePort ${i + 1}`}
                    type="number"
                    value={port.nodePort ? String(port.nodePort) : ""}
                    onChange={(e) =>
                      updatePort(
                        i,
                        "nodePort",
                        parseInt(e.currentTarget.value, 10) || 0,
                      )
                    }
                    placeholder="30080"
                    min={30000}
                    max={32767}
                    error={errors[`ports[${i}].nodePort`]}
                  />
                </div>
              )}
              <RemoveButton
                onClick={() => removePort(i)}
                title="Remove port"
                className="p-2 mb-1"
              />
            </div>
          );
        })}
        <p className="text-xs text-text-muted">
          An empty target port uses the port number.
        </p>
        {ports.length < 20 && <AddButton onClick={addPort}>Add port</AddButton>}
      </div>
    </div>
  );
}
