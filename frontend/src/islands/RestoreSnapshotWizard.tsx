import { useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import Field from "@/components/ui/form/Field.tsx";
import Segmented from "@/components/ui/form/Segmented.tsx";
import Select from "@/components/ui/form/Select.tsx";
import TextField from "@/components/ui/form/TextField.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { useStorageClasses } from "@/lib/hooks/use-storage-classes.ts";
import { ACCESS_MODES, DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import type { StorageClassItem } from "@/lib/wizard-types.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import { useLatest } from "@/src/lib/use-latest.ts";

interface RestoreFormState {
  name: string;
  namespace: string;
  storageClassName: string;
  sizeValue: string;
  sizeUnit: string;
  accessMode: string;
}

interface SnapshotParams {
  ns: string;
  name: string;
  restoreSize: string;
  snapshotClass: string;
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Name, size and access mode" },
  { label: "Review", sub: "Preview and apply" },
];

const SIZE_UNITS = ["Mi", "Gi", "Ti"];
const ACCESS_MODE_OPTIONS = ACCESS_MODES.map((m) => ({
  value: m.value,
  label: `${m.label} (${m.desc.toLowerCase()})`,
}));

function parseSize(sizeStr: string): { value: string; unit: string } {
  const match = sizeStr.match(/^(\d+(?:\.\d+)?)\s*(Gi|Ti|Mi|Ki)?$/);
  if (match) {
    const [, value, unit] = match;
    if (unit && unit !== "Ki") return { value, unit };
    // A quantity with no suffix is bytes. Round up so the PVC is never short.
    if (sizeStr) {
      const bytes = Number(value) * (unit === "Ki" ? 1024 : 1);
      return { value: String(Math.ceil(bytes / 1024 ** 2)), unit: "Mi" };
    }
  }
  return { value: sizeStr.replace(/[^0-9.]/g, "") || "10", unit: "Gi" };
}

function toMi(value: string, unit: string): number {
  const num = parseFloat(value);
  if (Number.isNaN(num)) return 0;
  switch (unit) {
    case "Ti":
      return num * 1024 * 1024;
    case "Gi":
      return num * 1024;
    case "Mi":
      return num;
    default:
      return num * 1024;
  }
}

function buildManifest(f: RestoreFormState, snapshotName: string): string {
  const storageClass = f.storageClassName
    ? `\n  storageClassName: ${f.storageClassName}`
    : "";
  return `apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${f.name || "<name>"}
  namespace: ${f.namespace || "<namespace>"}
spec:
  accessModes:
    - ${f.accessMode || "ReadWriteOnce"}${storageClass}
  resources:
    requests:
      storage: ${f.sizeValue || "10"}${f.sizeUnit}
  dataSource:
    name: ${snapshotName || "<snapshot>"}
    kind: VolumeSnapshot
    apiGroup: snapshot.storage.k8s.io`;
}

export default function RestoreSnapshotWizard({
  onClose,
  snapshotParams,
}: {
  onClose?: () => void;
  /** From the deep-link route's query string; null when it names none. */
  snapshotParams?: SnapshotParams | null;
}) {
  const close = onClose ?? (() => globalThis.history.back());
  const parsedRestore = snapshotParams
    ? parseSize(snapshotParams.restoreSize)
    : null;
  const minSizeValue = parsedRestore?.value || "10";
  const minSizeUnit = parsedRestore?.unit || "Gi";

  const [step, setStep] = useState(0);
  const [form, setForm] = useState<RestoreFormState>(() => ({
    name: snapshotParams ? `${snapshotParams.name}-restore` : "",
    namespace: snapshotParams?.ns || "default",
    storageClassName: "",
    sizeValue: minSizeValue,
    sizeUnit: minSizeUnit,
    accessMode: "ReadWriteOnce",
  }));
  const [errors, setErrors] = useState<Record<string, string>>({});

  const [namespaceList] = useNamespaces();
  const storageClasses = useStorageClasses();
  const [snapshotsAvailable, setSnapshotsAvailable] = useState(true);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  const formRef = useLatest(form);

  useEffect(() => {
    apiGet<unknown[]>("/v1/storage/snapshot-classes")
      .then((resp) => {
        if (
          (resp.metadata as { available?: boolean } | undefined)?.available ===
          false
        ) {
          setSnapshotsAvailable(false);
        }
      })
      .catch(() => {});
  }, []);

  const updateField = (field: string, value: unknown) => {
    setForm((prev) => ({ ...prev, [field]: value }));
  };

  const validateStep = (): boolean => {
    const f = form;
    const errs: Record<string, string> = {};
    if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
      errs.name =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (!f.namespace) errs.namespace = "Required";
    if (!f.storageClassName) errs.storageClassName = "Required";
    const size = parseFloat(f.sizeValue);
    if (Number.isNaN(size) || size <= 0) {
      errs.sizeValue = "Must be a positive number";
    } else {
      const reqMi = toMi(f.sizeValue, f.sizeUnit);
      const minMi = toMi(minSizeValue, minSizeUnit);
      if (reqMi < minMi) {
        errs.sizeValue = `Must be at least ${minSizeValue}${minSizeUnit} (snapshot restore size)`;
      }
    }
    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const fetchPreview = async () => {
    if (!snapshotParams) return;
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);
    const f = formRef.current;
    try {
      const resp = await apiPost<{ yaml: string }>("/v1/wizards/pvc/preview", {
        name: f.name,
        namespace: f.namespace,
        storageClassName: f.storageClassName,
        size: `${f.sizeValue}${f.sizeUnit}`,
        accessMode: f.accessMode,
        dataSource: {
          name: snapshotParams.name,
          kind: "VolumeSnapshot",
          apiGroup: "snapshot.storage.k8s.io",
        },
      });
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
    if (step === 0) {
      if (!validateStep()) return;
      setStep(1);
      await fetchPreview();
    } else {
      close();
    }
  };

  const scNames = storageClasses.map(
    (sc: StorageClassItem) => sc.metadata.name,
  );
  const f = form;

  // CRD unavailable
  if (!snapshotsAvailable) {
    return (
      <WizardShell
        title="Restore from snapshot"
        steps={STEPS}
        current={0}
        onStep={() => {}}
        onCancel={close}
        onBack={() => {}}
        onNext={close}
        nextLabel="Close"
      >
        <Alert variant="warning" className="max-w-2xl">
          <p className="font-medium">VolumeSnapshot CRDs not installed</p>
          <p className="mt-1">
            VolumeSnapshot support is required for restore operations.
          </p>
        </Alert>
      </WizardShell>
    );
  }

  // Missing snapshot params guard
  if (!snapshotParams) {
    return (
      <WizardShell
        title="Restore from snapshot"
        steps={STEPS}
        current={0}
        onStep={() => {}}
        onCancel={close}
        onBack={() => {}}
        onNext={close}
        nextLabel="Close"
      >
        <Alert variant="error" className="max-w-2xl">
          <p className="font-medium">Missing snapshot information</p>
          <p className="mt-1">
            No snapshot name was provided. Start from a snapshot's Restore
            action.
          </p>
        </Alert>
      </WizardShell>
    );
  }

  return (
    <WizardShell
      title="Restore from snapshot"
      subtitle={`Snapshot ${snapshotParams.name}`}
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
          <path d="M4 10a6 6 0 1 0 6-6" />
          <path d="M4 6v4h4" />
        </svg>
      }
      steps={STEPS}
      current={step}
      onStep={(i) => {
        if (i < step) setStep(i);
      }}
      onCancel={close}
      onBack={() => setStep((prev) => Math.max(0, prev - 1))}
      onNext={handleNext}
      nextLabel={step === 0 ? "Continue" : "Done"}
      yaml={step === 0 ? buildManifest(f, snapshotParams.name) : undefined}
    >
      {step === 0 && (
        <div className="flex max-w-2xl flex-col gap-4">
          <Field label="PVC name">
            <TextField
              value={f.name}
              onInput={(v) => updateField("name", v)}
              placeholder="e.g. my-data-restore"
            />
            {errors.name && (
              <p className="text-xs text-danger">{errors.name}</p>
            )}
          </Field>

          <Field label="Namespace">
            <Select
              value={f.namespace}
              options={namespaceList}
              onChange={(v) => updateField("namespace", v)}
            />
            {errors.namespace && (
              <p className="text-xs text-danger">{errors.namespace}</p>
            )}
          </Field>

          <Field label="StorageClass">
            <Select
              value={f.storageClassName}
              options={[
                { value: "", label: "Select a StorageClass" },
                ...scNames,
              ]}
              onChange={(v) => updateField("storageClassName", v)}
            />
            {errors.storageClassName && (
              <p className="text-xs text-danger">{errors.storageClassName}</p>
            )}
          </Field>

          <Field
            label="Size"
            hint={`Minimum: ${minSizeValue}${minSizeUnit} (snapshot restore size)`}
          >
            <div style={{ display: "flex", gap: "10px" }}>
              <TextField
                value={f.sizeValue}
                onInput={(v) => updateField("sizeValue", v)}
                mono
                width="100px"
                placeholder="10"
              />
              <Segmented
                value={f.sizeUnit}
                options={SIZE_UNITS}
                onChange={(v) => updateField("sizeUnit", v)}
              />
            </div>
            {errors.sizeValue && (
              <p className="text-xs text-danger">{errors.sizeValue}</p>
            )}
          </Field>

          <Field label="Access mode">
            <Select
              value={f.accessMode}
              options={ACCESS_MODE_OPTIONS}
              onChange={(v) => updateField("accessMode", v)}
            />
          </Field>
        </div>
      )}

      {step === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/storage/pvcs"
        />
      )}
    </WizardShell>
  );
}
