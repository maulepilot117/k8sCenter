import { useCallback, useRef, useState } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import type { KeyValueEntry } from "@/components/ui/KeyValueListEditor.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { DNS_LABEL_REGEX, FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface ConfigMapFormState {
  name: string;
  namespace: string;
  entries: KeyValueEntry[];
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Name and data entries" },
  { label: "Review", sub: "Preview and apply" },
];

function initialState(): ConfigMapFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    entries: [{ key: "", value: "" }],
  };
}

function buildManifest(f: ConfigMapFormState): string {
  const validEntries = f.entries.filter((e) => e.key.trim());
  const dataLines =
    validEntries.length > 0
      ? validEntries.map((e) => `  ${e.key}: "${e.value}"`).join("\n")
      : "  # no data yet";
  return `apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ${
    f.name || "<name>"
  }\n  namespace: ${f.namespace}\ndata:\n${dataLines}`;
}

export default function ConfigMapWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<ConfigMapFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);

  const [namespaceList] = useNamespaces();

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  const rowKeys = useRowKeys(form.entries.length);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const updateEntry = useCallback(
    (index: number, field: "key" | "value", val: string) => {
      setDirty(true);
      setForm((prev) => {
        const entries = [...prev.entries];
        entries[index] = { ...entries[index], [field]: val };
        return { ...prev, entries };
      });
    },
    [],
  );

  const addEntry = useCallback(() => {
    setDirty(true);
    setForm((prev) => ({
      ...prev,
      entries: [...prev.entries, { key: "", value: "" }],
    }));
  }, []);

  const removeEntry = useCallback(
    (index: number) => {
      setDirty(true);
      rowKeys.removeAt(index);
      setForm((prev) => {
        const entries = prev.entries.filter((_, i) => i !== index);
        return {
          ...prev,
          entries: entries.length > 0 ? entries : [{ key: "", value: "" }],
        };
      });
    },
    [rowKeys],
  );

  const validateStep = (): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
      errs.name =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (!f.namespace) errs.namespace = "Required";

    const KEY_REGEX = /^[a-zA-Z0-9]([a-zA-Z0-9._-]{0,251}[a-zA-Z0-9])?$/;
    const seenKeys = new Set<string>();
    let totalSize = 0;

    for (let i = 0; i < f.entries.length; i++) {
      const entry = f.entries[i];
      if (!entry.key && !entry.value) continue; // skip empty rows
      if (!entry.key) {
        errs[`entry_${i}_key`] = "Key is required";
      } else if (!KEY_REGEX.test(entry.key)) {
        errs[`entry_${i}_key`] =
          "Must be alphanumeric with hyphens, underscores, or dots";
      } else if (seenKeys.has(entry.key)) {
        errs[`entry_${i}_key`] = "Duplicate key";
      } else {
        seenKeys.add(entry.key);
      }
      totalSize += entry.key.length + entry.value.length;
    }

    if (totalSize > 1024 * 1024) {
      errs.data = "Total data size must be less than 1MB";
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const goNext = async () => {
    if (!validateStep()) return;
    setCurrentStep(1);
    await fetchPreview();
  };

  const goBack = () => {
    if (currentStep > 0) setCurrentStep(0);
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = form;
    const data: Record<string, string> = {};
    for (const entry of f.entries) {
      if (entry.key) {
        data[entry.key] = entry.value;
      }
    }

    const payload = {
      name: f.name,
      namespace: f.namespace,
      data,
    };

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/configmap/preview",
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

  const f = form;

  return (
    <WizardShell
      title="Create ConfigMap"
      subtitle={`Namespace ${f.namespace}`}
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
          <rect x="3" y="3" width="14" height="14" rx="2" />
          <path d="M7 7h6M7 10h6M7 13h4" />
        </svg>
      }
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={currentStep === 0 ? goNext : close}
      nextLabel={currentStep === 0 ? "Continue" : "Close"}
      yaml={currentStep === 0 ? buildManifest(f) : undefined}
    >
      {currentStep === 0 && (
        <div className="max-w-2xl space-y-4">
          <Input
            label="Name"
            value={f.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="e.g. my-config"
            error={errors.name}
            required
          />

          <Select
            label="Namespace"
            value={f.namespace}
            onChange={(e) => updateField("namespace", e.currentTarget.value)}
            options={namespaceList.map((ns) => ({ value: ns, label: ns }))}
            error={errors.namespace}
            required
          />

          <div className="space-y-2">
            <h3 className="text-sm font-medium text-text-secondary">Data</h3>
            {f.entries.map((entry, i) => (
              <div key={rowKeys.keyAt(i)} className="flex items-start gap-2">
                <div className="min-w-0 flex-1">
                  <input
                    type="text"
                    value={entry.key}
                    onChange={(e) =>
                      updateEntry(i, "key", e.currentTarget.value)
                    }
                    aria-label={`Key ${i + 1}`}
                    className={FORM_CONTROL_CLASS}
                    placeholder="Key"
                  />
                  {errors[`entry_${i}_key`] && (
                    <p className="mt-1 text-sm text-danger">
                      {errors[`entry_${i}_key`]}
                    </p>
                  )}
                </div>
                <div className="min-w-0 flex-1">
                  <textarea
                    value={entry.value}
                    onChange={(e) =>
                      updateEntry(i, "value", e.currentTarget.value)
                    }
                    aria-label={`Value ${i + 1}`}
                    className={`${FORM_CONTROL_CLASS} min-h-9 resize-y`}
                    placeholder="Value"
                    rows={1}
                  />
                </div>
                <RemoveButton
                  onClick={() => removeEntry(i)}
                  title="Remove entry"
                  className="p-2"
                />
              </div>
            ))}
            {errors.data && (
              <p className="text-sm text-danger">{errors.data}</p>
            )}
            <AddButton onClick={addEntry}>Add entry</AddButton>
          </div>
        </div>
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/config/configmaps"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
