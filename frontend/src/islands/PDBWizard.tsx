import { useCallback, useRef, useState } from "react";
import { stringify } from "yaml";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import type { LabelEntry } from "@/lib/wizard-types.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface PDBFormState {
  name: string;
  namespace: string;
  selectorLabels: LabelEntry[];
  budgetType: "minAvailable" | "maxUnavailable";
  budgetValue: string;
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Name, selector and budget" },
  { label: "Review", sub: "Preview and apply" },
];

const PDB_ICON = (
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
    <path d="M10 2.5L3 5.5v5c0 4 3 6.5 7 7.5 4-1 7-3.5 7-7.5v-5L10 2.5Z" />
    <path d="M7 10l2 2 4-4" />
  </svg>
);

function initialState(): PDBFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    selectorLabels: [{ key: "", value: "" }],
    budgetType: "minAvailable",
    budgetValue: "1",
  };
}

export default function PDBWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<PDBFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const labelKeys = useRowKeys(form.selectorLabels.length);

  const [namespaceList] = useNamespaces();

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const updateLabel = useCallback(
    (index: number, field: "key" | "value", val: string) => {
      setDirty(true);
      setForm((prev) => {
        const selectorLabels = [...prev.selectorLabels];
        selectorLabels[index] = { ...selectorLabels[index], [field]: val };
        return { ...prev, selectorLabels };
      });
    },
    [],
  );

  const addLabel = useCallback(() => {
    setDirty(true);
    setForm((prev) => ({
      ...prev,
      selectorLabels: [...prev.selectorLabels, { key: "", value: "" }],
    }));
  }, []);

  const removeLabel = useCallback(
    (index: number) => {
      setDirty(true);
      labelKeys.removeAt(index);
      setForm((prev) => {
        const selectorLabels = prev.selectorLabels.filter(
          (_, i) => i !== index,
        );
        return {
          ...prev,
          selectorLabels:
            selectorLabels.length > 0
              ? selectorLabels
              : [{ key: "", value: "" }],
        };
      });
    },
    [labelKeys],
  );

  const validateStep = (): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
      errs.name =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (!f.namespace) errs.namespace = "Required";

    const hasValidLabel = f.selectorLabels.some((l) => l.key.trim() !== "");
    if (!hasValidLabel) {
      errs.selectorLabels =
        "At least one selector label with a non-empty key is required";
    } else if (f.selectorLabels.some((l) => !l.key.trim() && l.value.trim())) {
      errs.selectorLabels =
        "Every value needs a key. Enter the key or remove the row.";
    } else {
      const keys = f.selectorLabels.map((l) => l.key.trim()).filter(Boolean);
      if (new Set(keys).size !== keys.length) {
        errs.selectorLabels = "Each label key can appear only once.";
      }
    }

    if (!f.budgetValue || !/^\d+%?$/.test(f.budgetValue.trim())) {
      errs.budgetValue = "Enter a number (e.g. 2) or percentage (e.g. 50%)";
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const goNext = async () => {
    if (!validateStep()) return;
    setCurrentStep(1);
    await fetchPreview();
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = form;
    const payload: Record<string, unknown> = {
      name: f.name,
      namespace: f.namespace,
      selector: Object.fromEntries(
        f.selectorLabels.filter((l) => l.key).map((l) => [l.key, l.value]),
      ),
    };
    if (f.budgetType === "minAvailable") {
      payload.minAvailable = f.budgetValue;
    } else {
      payload.maxUnavailable = f.budgetValue;
    }

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/pdb/preview",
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

  const manifest = () => {
    const f = form;
    const labels = f.selectorLabels.filter((l) => l.key);
    const value = f.budgetValue.trim();
    return stringify({
      apiVersion: "policy/v1",
      kind: "PodDisruptionBudget",
      metadata: { name: f.name || "<name>", namespace: f.namespace },
      spec: {
        [f.budgetType]: /^\d+$/.test(value)
          ? Number(value)
          : value || "<value>",
        selector: {
          matchLabels:
            labels.length > 0
              ? Object.fromEntries(labels.map((l) => [l.key, l.value]))
              : { "<key>": "<value>" },
        },
      },
    });
  };

  const nextLabel = currentStep === 0 ? "Continue" : "Close";

  const handleNext = () => {
    if (currentStep === 1) {
      close();
    } else {
      goNext();
    }
  };

  return (
    <WizardShell
      title="Create PodDisruptionBudget"
      icon={PDB_ICON}
      subtitle={`Namespace ${form.namespace}`}
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={() => {
        if (currentStep > 0) setCurrentStep(0);
      }}
      onNext={handleNext}
      nextLabel={nextLabel}
      yaml={currentStep === 1 ? undefined : manifest()}
    >
      {currentStep === 0 && (
        <div className="space-y-4">
          <Input
            id="pdb-name"
            label="Name"
            required
            value={form.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="e.g. my-app-pdb"
            error={errors.name}
          />
          <Select
            id="pdb-namespace"
            label="Namespace"
            required
            value={form.namespace}
            onChange={(e) => updateField("namespace", e.currentTarget.value)}
            options={namespaceList.map((ns) => ({ value: ns, label: ns }))}
            error={errors.namespace}
          />

          <fieldset className="space-y-2">
            <legend className="mb-1 text-sm font-medium text-text-secondary">
              Pod selector
            </legend>
            <p className="text-xs text-text-muted">
              The budget applies to pods that carry all of these labels.
            </p>
            {form.selectorLabels.map((label, i) => (
              <div key={labelKeys.keyAt(i)} className="flex items-center gap-2">
                <div className="min-w-0 flex-1">
                  <Input
                    aria-label={`Selector key ${i + 1}`}
                    value={label.key}
                    title={label.key}
                    onChange={(e) =>
                      updateLabel(i, "key", e.currentTarget.value)
                    }
                    placeholder="Key"
                  />
                </div>
                <div className="min-w-0 flex-1">
                  <Input
                    aria-label={`Selector value ${i + 1}`}
                    value={label.value}
                    title={label.value}
                    onChange={(e) =>
                      updateLabel(i, "value", e.currentTarget.value)
                    }
                    placeholder="Value"
                  />
                </div>
                <RemoveButton
                  onClick={() => removeLabel(i)}
                  title={`Remove label ${i + 1}`}
                />
              </div>
            ))}
            {errors.selectorLabels && (
              <p className="text-sm text-danger">{errors.selectorLabels}</p>
            )}
            <div>
              <AddButton onClick={addLabel}>Add label</AddButton>
            </div>
          </fieldset>

          <fieldset className="space-y-2">
            <legend className="mb-2 text-sm font-medium text-text-secondary">
              Disruption budget
            </legend>
            <div className="flex gap-6">
              {(
                [
                  ["minAvailable", "Min available"],
                  ["maxUnavailable", "Max unavailable"],
                ] as const
              ).map(([value, label]) => (
                <label
                  key={value}
                  className="flex cursor-pointer items-center gap-2 text-sm text-text-secondary"
                >
                  <input
                    type="radio"
                    name="budgetType"
                    value={value}
                    checked={form.budgetType === value}
                    onChange={() => updateField("budgetType", value)}
                    className="h-4 w-4 accent-brand"
                  />
                  {label}
                </label>
              ))}
            </div>
            <Input
              id="pdb-budget"
              aria-label="Budget value"
              value={form.budgetValue}
              onChange={(e) =>
                updateField("budgetValue", e.currentTarget.value)
              }
              placeholder="e.g. 1 or 50%"
              description="A number of pods (2) or a percentage of the selected pods (50%)."
              error={errors.budgetValue}
            />
          </fieldset>
        </div>
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/scaling/pdbs"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
