import { Input } from "@/components/ui/Input.tsx";
import { KeyValueListEditor } from "@/components/ui/KeyValueListEditor.tsx";
import { NamespaceSelect } from "@/components/ui/NamespaceSelect.tsx";
import { Select } from "@/components/ui/Select.tsx";
import type { LabelEntry } from "@/lib/wizard-types.ts";

interface ServiceBasicsProps {
  name: string;
  namespace: string;
  type: string;
  labels: LabelEntry[];
  namespaces: string[];
  errors: Record<string, string>;
  onChange: (field: string, value: unknown) => void;
  onNamespaceCreated?: (ns: string) => void;
}

const SERVICE_TYPE_OPTIONS = [
  { value: "ClusterIP", label: "ClusterIP" },
  { value: "NodePort", label: "NodePort" },
  { value: "LoadBalancer", label: "LoadBalancer" },
];

export function ServiceBasicsStep({
  name,
  namespace,
  type,
  labels,
  namespaces,
  errors,
  onChange,
  onNamespaceCreated,
}: ServiceBasicsProps) {
  const updateLabel = (index: number, field: "key" | "value", val: string) => {
    const updated = [...labels];
    updated[index] = { ...updated[index], [field]: val };
    onChange("labels", updated);
  };

  const addLabel = () => {
    onChange("labels", [...labels, { key: "", value: "" }]);
  };

  const removeLabel = (index: number) => {
    onChange(
      "labels",
      labels.filter((_, i) => i !== index),
    );
  };

  return (
    <div className="space-y-6 max-w-2xl">
      <Input
        label="Name"
        value={name}
        onChange={(e) => onChange("name", e.currentTarget.value)}
        placeholder="my-service"
        error={errors.name}
        required
      />

      <NamespaceSelect
        value={namespace}
        namespaces={namespaces}
        error={errors.namespace}
        onChange={(ns) => onChange("namespace", ns)}
        onNamespaceCreated={onNamespaceCreated}
      />

      <Select
        label="Service type"
        value={type}
        onChange={(e) => onChange("type", e.currentTarget.value)}
        options={SERVICE_TYPE_OPTIONS}
        error={errors.type}
      />

      <div className="space-y-1">
        <KeyValueListEditor
          label="Labels"
          entries={labels}
          onUpdate={updateLabel}
          onAdd={addLabel}
          onRemove={removeLabel}
          addLabel="Add label"
        />
        {errors.labels && (
          <p className="text-sm text-danger">{errors.labels}</p>
        )}
      </div>
    </div>
  );
}
