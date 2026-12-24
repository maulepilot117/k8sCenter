import { useCallback } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import type { ParamField } from "@/lib/policy-templates.ts";
import { getTemplate } from "@/lib/policy-templates.ts";
import type { EngineStatus } from "@/lib/policy-types.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import type { PolicyWizardForm } from "@/src/islands/PolicyWizard.tsx";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface PolicyConfigStepProps {
  form: PolicyWizardForm;
  errors: Record<string, string>;
  engineStatus: EngineStatus | null;
  onUpdate: (field: string, value: unknown) => void;
  onUpdateParam: (key: string, value: unknown) => void;
}

const TARGET_KIND_OPTIONS = ["Pod", "Deployment", "StatefulSet", "DaemonSet"];

const KYVERNO_ACTIONS = [
  { value: "Enforce", label: "Enforce" },
  { value: "Audit", label: "Audit" },
];

const GATEKEEPER_ACTIONS = [
  { value: "deny", label: "Deny" },
  { value: "dryrun", label: "Dry run" },
  { value: "warn", label: "Warn" },
];

export function PolicyConfigStep({
  form,
  errors,
  engineStatus,
  onUpdate,
  onUpdateParam,
}: PolicyConfigStepProps) {
  const template = getTemplate(form.templateId);

  const kyvernoAvailable =
    engineStatus?.detected === "kyverno" || engineStatus?.detected === "both";
  const gatekeeperAvailable =
    engineStatus?.detected === "gatekeeper" ||
    engineStatus?.detected === "both";
  const singleEngine =
    engineStatus?.detected === "kyverno" ||
    engineStatus?.detected === "gatekeeper";

  const actionOptions =
    form.engine === "gatekeeper" ? GATEKEEPER_ACTIONS : KYVERNO_ACTIONS;

  const toggleTargetKind = useCallback(
    (kind: string) => {
      const current = form.targetKinds;
      if (current.includes(kind)) {
        onUpdate(
          "targetKinds",
          current.filter((k) => k !== kind),
        );
      } else {
        onUpdate("targetKinds", [...current, kind]);
      }
    },
    [form.targetKinds, onUpdate],
  );

  const addExcludedNamespace = useCallback(() => {
    onUpdate("excludedNamespaces", [...form.excludedNamespaces, ""]);
  }, [form.excludedNamespaces, onUpdate]);

  const nsRows = useRowKeys(form.excludedNamespaces.length);

  const removeExcludedNamespace = useCallback(
    (index: number) => {
      nsRows.removeAt(index);
      onUpdate(
        "excludedNamespaces",
        form.excludedNamespaces.filter((_, i) => i !== index),
      );
    },
    [form.excludedNamespaces, onUpdate, nsRows],
  );

  const updateExcludedNamespace = useCallback(
    (index: number, value: string) => {
      const updated = [...form.excludedNamespaces];
      updated[index] = value;
      onUpdate("excludedNamespaces", updated);
    },
    [form.excludedNamespaces, onUpdate],
  );

  return (
    <div className="space-y-4">
      {/* Engine Selector */}
      <fieldset>
        <legend className="mb-2 text-sm font-medium text-text-secondary">
          Policy engine
        </legend>
        {singleEngine ? (
          <p className="text-sm text-text-secondary">
            Selected automatically:{" "}
            <span className="font-medium text-text-primary capitalize">
              {engineStatus?.detected}
            </span>
          </p>
        ) : (
          <div className="flex gap-6">
            {kyvernoAvailable && (
              <label className="flex items-center gap-2 cursor-pointer">
                <input
                  type="radio"
                  name="engine"
                  value="kyverno"
                  checked={form.engine === "kyverno"}
                  onChange={() => onUpdate("engine", "kyverno")}
                  className="accent-brand"
                />
                <span className="text-sm text-text-primary">Kyverno</span>
              </label>
            )}
            {gatekeeperAvailable && (
              <label className="flex items-center gap-2 cursor-pointer">
                <input
                  type="radio"
                  name="engine"
                  value="gatekeeper"
                  checked={form.engine === "gatekeeper"}
                  onChange={() => onUpdate("engine", "gatekeeper")}
                  className="accent-brand"
                />
                <span className="text-sm text-text-primary">Gatekeeper</span>
              </label>
            )}
          </div>
        )}
        {form.engine === "kyverno" && (
          <p className="mt-1 text-xs text-text-muted">
            Creates a ValidatingPolicy, which needs Kyverno 1.17 or newer.
          </p>
        )}
        {errors.engine && (
          <p className="text-sm text-danger mt-1">{errors.engine}</p>
        )}
      </fieldset>

      <Input
        id="policy-name"
        label="Policy name"
        required
        value={form.name}
        onChange={(e) => onUpdate("name", e.currentTarget.value)}
        placeholder="disallow-privileged"
        error={errors.name}
      />

      <Select
        id="policy-action"
        label="Action"
        required
        value={form.action}
        onChange={(e) => onUpdate("action", e.currentTarget.value)}
        options={[{ value: "", label: "Select action…" }, ...actionOptions]}
        error={errors.action}
      />

      {/* Target Kinds */}
      <fieldset>
        <legend className="mb-2 text-sm font-medium text-text-secondary">
          Target kinds
        </legend>
        <div className="flex flex-wrap gap-2">
          {TARGET_KIND_OPTIONS.map((kind) => {
            const selected = form.targetKinds.includes(kind);
            return (
              <button
                key={kind}
                type="button"
                aria-pressed={selected}
                className={`px-3 py-1.5 rounded-md text-sm border transition-colors ${
                  selected
                    ? "border-brand bg-accent-dim text-text-primary ring-1 ring-brand"
                    : "border-border-primary bg-surface text-text-muted hover:border-brand/50"
                }`}
                onClick={() => toggleTargetKind(kind)}
              >
                {kind}
              </button>
            );
          })}
        </div>
        {errors.targetKinds && (
          <p className="text-sm text-danger mt-1">{errors.targetKinds}</p>
        )}
      </fieldset>

      {/* Excluded Namespaces */}
      <fieldset className="space-y-2">
        <legend className="mb-2 text-sm font-medium text-text-secondary">
          Excluded namespaces
        </legend>
        {form.excludedNamespaces.map((ns, i) => (
          <div key={nsRows.keyAt(i)} className="flex items-center gap-2">
            <div className="min-w-0 flex-1">
              <Input
                aria-label={`Excluded namespace ${i + 1}`}
                value={ns}
                title={ns}
                onChange={(e) =>
                  updateExcludedNamespace(i, e.currentTarget.value)
                }
                placeholder="namespace"
              />
            </div>
            <RemoveButton
              onClick={() => removeExcludedNamespace(i)}
              title={`Remove excluded namespace ${ns || i + 1}`}
            />
          </div>
        ))}
        {errors.excludedNamespaces && (
          <p className="text-sm text-danger">{errors.excludedNamespaces}</p>
        )}
        <div>
          <AddButton onClick={addExcludedNamespace}>Add namespace</AddButton>
        </div>
      </fieldset>

      <div className="space-y-1">
        <label
          htmlFor="policy-description"
          className="block text-sm font-medium text-text-secondary"
        >
          Description
        </label>
        <textarea
          id="policy-description"
          className={FORM_CONTROL_CLASS}
          rows={3}
          value={form.description}
          onChange={(e) => onUpdate("description", e.currentTarget.value)}
          placeholder="Policy description…"
        />
      </div>

      {/* Template-specific Parameters */}
      {template && template.paramFields.length > 0 && (
        <div className="border-t border-border-primary pt-4">
          <h2 className="mt-0 mb-3 text-sm font-medium text-text-primary">
            Template parameters
          </h2>
          <div className="space-y-4">
            {template.paramFields.map((field: ParamField) => (
              <TemplateParamField
                key={field.key}
                field={field}
                value={form.params[field.key]}
                error={errors[`param.${field.key}`]}
                onChange={(v) => onUpdateParam(field.key, v)}
              />
            ))}
          </div>
        </div>
      )}
    </div>
  );
}

function TemplateParamField({
  field,
  value,
  error,
  onChange,
}: {
  field: ParamField;
  value: unknown;
  error?: string;
  onChange: (v: unknown) => void;
}) {
  if (field.type === "boolean") {
    return (
      <div>
        <label className="flex items-center gap-2 cursor-pointer">
          <input
            type="checkbox"
            checked={!!value}
            onChange={(e) => onChange(e.currentTarget.checked)}
            className="accent-brand"
          />
          <span className="text-sm text-text-primary">{field.label}</span>
        </label>
        <p className="text-xs text-text-muted mt-1 ml-6">{field.description}</p>
      </div>
    );
  }

  if (field.type === "stringList") {
    return (
      <StringListParamField
        field={field}
        value={value}
        error={error}
        onChange={onChange}
      />
    );
  }

  // string type
  return (
    <Input
      id={`policy-param-${field.key}`}
      label={field.label}
      required={field.required}
      description={field.description}
      value={(value as string) ?? ""}
      onChange={(e) => onChange(e.currentTarget.value)}
      error={error}
    />
  );
}

function StringListParamField({
  field,
  value,
  error,
  onChange,
}: {
  field: ParamField;
  value: unknown;
  error?: string;
  onChange: (v: unknown) => void;
}) {
  const items = Array.isArray(value) ? (value as string[]) : [];
  const rows = useRowKeys(items.length);
  return (
    <fieldset className="space-y-2">
      <legend className="text-sm font-medium text-text-secondary">
        {field.label}
        {field.required && (
          <span aria-hidden="true" className="text-danger">
            {" "}
            *
          </span>
        )}
      </legend>
      <p className="text-xs text-text-muted">{field.description}</p>
      {items.map((item, i) => (
        <div key={rows.keyAt(i)} className="flex items-center gap-2">
          <div className="min-w-0 flex-1">
            <Input
              aria-label={`${field.label} ${i + 1}`}
              value={item}
              title={item}
              onChange={(e) => {
                const updated = [...items];
                updated[i] = e.currentTarget.value;
                onChange(updated);
              }}
              placeholder={`Value ${i + 1}`}
            />
          </div>
          <RemoveButton
            title={`Remove value ${i + 1} from ${field.label}`}
            onClick={() => {
              rows.removeAt(i);
              onChange(items.filter((_, idx) => idx !== i));
            }}
          />
        </div>
      ))}
      <div>
        <AddButton onClick={() => onChange([...items, ""])}>
          Add value
        </AddButton>
      </div>
      {error && <p className="text-sm text-danger">{error}</p>}
    </fieldset>
  );
}
