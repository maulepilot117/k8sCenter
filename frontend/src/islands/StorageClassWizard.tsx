import { useEffect, useRef, useState } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import Field from "@/components/ui/form/Field.tsx";
import Select from "@/components/ui/form/Select.tsx";
import TextField from "@/components/ui/form/TextField.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { keyValueError } from "@/components/wizard/ContainerForm.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface PresetParam {
  default: string;
  description: string;
  type: string;
  required?: boolean;
  options?: string[];
}

interface PresetInfo {
  displayName: string;
  parameters: Record<string, PresetParam>;
}

interface FormState {
  name: string;
  provisioner: string;
  reclaimPolicy: string;
  volumeBindingMode: string;
  allowVolumeExpansion: boolean;
  isDefault: boolean;
  parameters: Array<{ key: string; value: string }>;
  mountOptions: Array<{ value: string }>;
}

const STEPS: WizardStep[] = [
  { label: "Basics", sub: "Name and provisioner" },
  { label: "Parameters", sub: "Driver config and options" },
  { label: "Review", sub: "Preview and apply" },
];

function initialState(): FormState {
  return {
    name: "",
    provisioner: "",
    reclaimPolicy: "Delete",
    volumeBindingMode: "Immediate",
    allowVolumeExpansion: false,
    isDefault: false,
    parameters: [],
    mountOptions: [],
  };
}

function buildManifest(f: FormState): string {
  const annotations = f.isDefault
    ? `\n  annotations:\n    storageclass.kubernetes.io/is-default-class: "true"`
    : "";
  const params = f.parameters
    .filter((p) => p.key)
    .map((p) => `\n  ${p.key}: "${p.value}"`)
    .join("");
  const paramsBlock = params ? `\nparameters:${params}` : "";
  const opts = f.mountOptions.map((o) => o.value).filter(Boolean);
  const mountBlock =
    opts.length > 0
      ? `\nmountOptions:\n${opts.map((o) => `  - ${o}`).join("\n")}`
      : "";
  return `apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: ${f.name || "<name>"}${annotations}
provisioner: ${f.provisioner || "<provisioner>"}
reclaimPolicy: ${f.reclaimPolicy}
volumeBindingMode: ${f.volumeBindingMode}
allowVolumeExpansion: ${f.allowVolumeExpansion}${paramsBlock}${mountBlock}`;
}

export default function StorageClassWizard({
  onClose,
}: {
  onClose?: () => void;
}) {
  // When rendered as a full-page route, no onClose is passed (Fresh cannot
  // serialize a function prop across the route→island boundary). Fall back to
  // browser history so the wizard chrome's Cancel/Done still work.
  const close = onClose ?? (() => globalThis.history.back());
  const [step, setStep] = useState(0);
  const [form, setForm] = useState<FormState>(initialState);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [presets, setPresets] = useState<Record<string, PresetInfo>>({});

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  const formRef = useLatest(form);

  useEffect(() => {
    apiGet<Record<string, PresetInfo>>("/v1/storage/presets")
      .then((resp) => {
        if (resp.data) setPresets(resp.data);
      })
      .catch(() => {});
  }, []);

  const updateField = (field: string, value: unknown) => {
    setForm((prev) => ({ ...prev, [field]: value }));
  };

  const applyPreset = (driverName: string) => {
    const preset = presets[driverName];
    if (!preset) return;
    setForm((prev) => ({
      ...prev,
      provisioner: driverName,
      parameters: Object.entries(preset.parameters).map(([key, p]) => ({
        key,
        value: p.default,
      })),
    }));
  };

  const validateStep = (s: number): boolean => {
    const f = formRef.current;
    const errs: Record<string, string> = {};
    if (s === 0) {
      if (!f.name || !/^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$/.test(f.name)) {
        errs.name =
          "Must be a valid DNS subdomain (lowercase, hyphens, dots, max 253)";
      }
      if (!f.provisioner) errs.provisioner = "Required";
    }
    if (s === 1) {
      const parameters = keyValueError(f.parameters);
      if (parameters) errs.parameters = parameters;
    }
    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);
    const f = formRef.current;
    const payload: Record<string, unknown> = {
      name: f.name,
      provisioner: f.provisioner,
      reclaimPolicy: f.reclaimPolicy,
      volumeBindingMode: f.volumeBindingMode,
      allowVolumeExpansion: f.allowVolumeExpansion,
      isDefault: f.isDefault,
    };
    const params: Record<string, string> = {};
    for (const p of f.parameters) {
      if (p.key) params[p.key] = p.value;
    }
    if (Object.keys(params).length > 0) payload.parameters = params;
    const opts = f.mountOptions.map((o) => o.value).filter(Boolean);
    if (opts.length > 0) payload.mountOptions = opts;

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/storageclass/preview",
        payload,
      );
      if (gen !== previewGen.current) return;
      setPreviewYaml(resp.data.yaml);
    } catch (err) {
      if (gen !== previewGen.current) return;
      setPreviewError(
        err instanceof Error ? err.message : "Failed to generate preview",
      );
    } finally {
      if (gen === previewGen.current) setPreviewLoading(false);
    }
  };

  const handleNext = async () => {
    if (!validateStep(step)) return;
    if (step === 1) {
      setStep(2);
      await fetchPreview();
    } else if (step < 2) {
      setStep(step + 1);
    } else {
      close();
    }
  };

  const presetNames = Object.keys(presets);
  const f = form;

  return (
    <WizardShell
      title="Create StorageClass"
      subtitle="Cluster-wide storage settings"
      icon={
        <svg
          width="21"
          height="21"
          viewBox="0 0 20 20"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeLinecap="round"
          strokeLinejoin="round"
        >
          <ellipse cx="10" cy="6" rx="7" ry="3" />
          <path d="M3 6v4c0 1.66 3.13 3 7 3s7-1.34 7-3V6" />
          <path d="M3 10v4c0 1.66 3.13 3 7 3s7-1.34 7-3v-4" />
        </svg>
      }
      steps={STEPS}
      current={step}
      onStep={(i) => {
        if (i < step) setStep(i);
      }}
      onCancel={close}
      onBack={() => setStep((current) => Math.max(0, current - 1))}
      onNext={handleNext}
      nextLabel={step === 2 ? "Done" : "Continue"}
      yaml={step < 2 ? buildManifest(f) : undefined}
    >
      {step === 0 && (
        <div className="flex max-w-2xl flex-col gap-4">
          {/* Preset quick-start */}
          {presetNames.length > 0 && (
            <div>
              <div className="mb-2 text-sm font-medium text-text-secondary">
                Quick start (optional)
              </div>
              <div className="flex flex-wrap gap-2">
                {presetNames.map((driver) => (
                  <button
                    key={driver}
                    type="button"
                    aria-pressed={f.provisioner === driver}
                    onClick={() => applyPreset(driver)}
                    className={`rounded-md border px-3 py-1.5 text-xs font-medium ${
                      f.provisioner === driver
                        ? "border-brand bg-brand/10 text-text-primary"
                        : "border-border-primary text-text-secondary hover:border-text-muted"
                    }`}
                  >
                    {presets[driver].displayName}
                  </button>
                ))}
              </div>
            </div>
          )}

          <Field label="Name">
            <TextField
              value={f.name}
              onInput={(v) => updateField("name", v)}
              placeholder="e.g. fast-storage"
            />
            {errors.name && (
              <p className="text-xs text-danger">{errors.name}</p>
            )}
          </Field>

          <Field label="Provisioner">
            <TextField
              value={f.provisioner}
              onInput={(v) => updateField("provisioner", v)}
              mono
              placeholder="e.g. ebs.csi.aws.com"
            />
            {errors.provisioner && (
              <p className="text-xs text-danger">{errors.provisioner}</p>
            )}
          </Field>

          <Field label="Reclaim policy">
            <Select
              value={f.reclaimPolicy}
              options={["Delete", "Retain"]}
              onChange={(v) => updateField("reclaimPolicy", v)}
            />
          </Field>

          <Field label="Volume binding mode">
            <Select
              value={f.volumeBindingMode}
              options={["Immediate", "WaitForFirstConsumer"]}
              onChange={(v) => updateField("volumeBindingMode", v)}
            />
          </Field>

          <div className="flex flex-col gap-3">
            <CheckOption
              id="sc-allow-expansion"
              label="Allow volume expansion"
              hint="Permit resizing PVCs backed by this class"
              checked={f.allowVolumeExpansion}
              onChange={(v) => updateField("allowVolumeExpansion", v)}
            />
            <CheckOption
              id="sc-default"
              label="Set as default"
              hint="Use this StorageClass when none is specified"
              checked={f.isDefault}
              onChange={(v) => updateField("isDefault", v)}
            />
          </div>
        </div>
      )}

      {step === 1 && (
        <ParametersStep
          form={f}
          presets={presets}
          error={errors.parameters}
          onChange={updateField}
        />
      )}

      {step === 2 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/cluster/storageclasses"
        />
      )}
    </WizardShell>
  );
}

function ParametersStep({
  form,
  presets,
  error,
  onChange,
}: {
  form: FormState;
  presets: Record<string, PresetInfo>;
  error?: string;
  onChange: (field: string, value: unknown) => void;
}) {
  const preset = presets[form.provisioner];
  const parameterKeys = useRowKeys(form.parameters.length);
  const mountOptionKeys = useRowKeys(form.mountOptions.length);

  const addParameter = () => {
    onChange("parameters", [...form.parameters, { key: "", value: "" }]);
  };

  const removeParameter = (idx: number) => {
    parameterKeys.removeAt(idx);
    onChange(
      "parameters",
      form.parameters.filter((_, i) => i !== idx),
    );
  };

  const updateParameter = (
    idx: number,
    field: "key" | "value",
    val: string,
  ) => {
    const updated = [...form.parameters];
    updated[idx] = { ...updated[idx], [field]: val };
    onChange("parameters", updated);
  };

  const addMountOption = () => {
    onChange("mountOptions", [...form.mountOptions, { value: "" }]);
  };

  const removeMountOption = (idx: number) => {
    mountOptionKeys.removeAt(idx);
    onChange(
      "mountOptions",
      form.mountOptions.filter((_, i) => i !== idx),
    );
  };

  const updateMountOption = (idx: number, val: string) => {
    const updated = [...form.mountOptions];
    updated[idx] = { value: val };
    onChange("mountOptions", updated);
  };

  return (
    <div className="flex max-w-2xl flex-col gap-6">
      <section className="space-y-2">
        <h2 className="text-sm font-medium text-text-secondary">Parameters</h2>
        {form.parameters.length === 0 && (
          <p className="text-sm text-text-muted">
            No parameters. Add the key and value pairs your driver needs.
          </p>
        )}
        {form.parameters.map((p, i) => {
          const presetParam = preset?.parameters[p.key];
          return (
            <div
              key={parameterKeys.keyAt(i)}
              className="flex items-start gap-2"
            >
              <div className="min-w-0 flex-1">
                <input
                  type="text"
                  value={p.key}
                  onChange={(e) =>
                    updateParameter(i, "key", e.currentTarget.value)
                  }
                  placeholder="Key"
                  aria-label={`Parameter ${i + 1} key`}
                  title={p.key}
                  className={`${FORM_CONTROL_CLASS} font-mono`}
                />
                {presetParam && (
                  <p className="mt-1 text-xs text-text-muted">
                    {presetParam.description}
                  </p>
                )}
              </div>
              <div className="min-w-0 flex-1">
                {presetParam?.options ? (
                  <select
                    value={p.value}
                    onChange={(e) =>
                      updateParameter(i, "value", e.currentTarget.value)
                    }
                    aria-label={`Parameter ${i + 1} value`}
                    className={FORM_CONTROL_CLASS}
                  >
                    {/* A value outside the list must not show as the first one. */}
                    {!presetParam.options.includes(p.value) && (
                      <option value={p.value}>
                        {p.value || "Select a value"}
                      </option>
                    )}
                    {presetParam.options.map((opt) => (
                      <option key={opt} value={opt}>
                        {opt}
                      </option>
                    ))}
                  </select>
                ) : (
                  <input
                    type="text"
                    value={p.value}
                    onChange={(e) =>
                      updateParameter(i, "value", e.currentTarget.value)
                    }
                    placeholder="Value"
                    aria-label={`Parameter ${i + 1} value`}
                    title={p.value}
                    className={`${FORM_CONTROL_CLASS} font-mono`}
                  />
                )}
              </div>
              <RemoveButton
                onClick={() => removeParameter(i)}
                title={`Remove parameter ${p.key || i + 1}`}
                className="mt-1.5"
              />
            </div>
          );
        })}
        {error && (
          <p role="alert" className="text-xs text-danger">
            {error}
          </p>
        )}
        <AddButton onClick={addParameter}>Add parameter</AddButton>
      </section>

      <section className="space-y-2">
        <h2 className="text-sm font-medium text-text-secondary">
          Mount options
        </h2>
        {form.mountOptions.length === 0 && (
          <p className="text-sm text-text-muted">No mount options.</p>
        )}
        {form.mountOptions.map((o, i) => (
          <div
            key={mountOptionKeys.keyAt(i)}
            className="flex items-center gap-2"
          >
            <input
              type="text"
              value={o.value}
              onChange={(e) => updateMountOption(i, e.currentTarget.value)}
              placeholder="e.g. debug, noatime"
              aria-label={`Mount option ${i + 1}`}
              className={`${FORM_CONTROL_CLASS} flex-1 font-mono`}
            />
            <RemoveButton
              onClick={() => removeMountOption(i)}
              title={`Remove mount option ${o.value || i + 1}`}
            />
          </div>
        ))}
        <AddButton onClick={addMountOption}>Add mount option</AddButton>
      </section>
    </div>
  );
}

function CheckOption({
  id,
  label,
  hint,
  checked,
  onChange,
}: {
  id: string;
  label: string;
  hint: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
}) {
  return (
    <div className="flex items-start gap-2">
      <input
        id={id}
        type="checkbox"
        checked={checked}
        aria-describedby={`${id}-hint`}
        onChange={(e) => onChange(e.currentTarget.checked)}
        className="mt-0.5 rounded border-border-primary"
      />
      <div>
        <label htmlFor={id} className="text-sm font-medium text-text-primary">
          {label}
        </label>
        <p id={`${id}-hint`} className="text-xs text-text-muted">
          {hint}
        </p>
      </div>
    </div>
  );
}
