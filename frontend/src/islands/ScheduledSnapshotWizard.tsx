import { useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import Field from "@/components/ui/form/Field.tsx";
import Select from "@/components/ui/form/Select.tsx";
import Stepper from "@/components/ui/form/Stepper.tsx";
import TextField from "@/components/ui/form/TextField.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { useStorageClasses } from "@/lib/hooks/use-storage-classes.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useLatest } from "@/src/lib/use-latest.ts";

interface ScheduledSnapshotFormState {
  name: string;
  namespace: string;
  sourcePVC: string;
  volumeSnapshotClassName: string;
  schedulePreset: string;
  schedule: string;
  retentionCount: number;
}

interface PVCItem {
  metadata: { name: string; namespace: string };
  spec?: { storageClassName?: string };
  status?: { phase?: string };
}

interface SnapshotClassItem {
  name: string;
  driver: string;
  isDefault: boolean;
}

const STEPS: WizardStep[] = [
  { label: "Source and schedule", sub: "PVC, class and cron" },
  { label: "Retention", sub: "Snapshot count policy" },
  { label: "Review", sub: "Preview and apply" },
];

const SCHEDULE_PRESETS: { label: string; value: string }[] = [
  { label: "Hourly", value: "0 * * * *" },
  { label: "Daily at midnight", value: "0 0 * * *" },
  { label: "Weekly on Sunday", value: "0 0 * * 0" },
  { label: "Custom", value: "" },
];

function cronToHuman(cron: string): string {
  const t = cron.trim();
  if (t === "0 * * * *") return "Every hour, at minute 0";
  if (t === "0 0 * * *") return "Every day at midnight";
  if (t === "0 0 * * 0") return "Every Sunday at midnight";
  if (!t) return "";
  return `Cron: ${t}`;
}

function buildManifest(f: ScheduledSnapshotFormState): string {
  const scLine = f.volumeSnapshotClassName
    ? `\n  volumeSnapshotClassName: ${f.volumeSnapshotClassName}`
    : "";
  return `# CronJob + ServiceAccount/Role/RoleBinding
apiVersion: batch/v1
kind: CronJob
metadata:
  name: ${f.name || "<name>"}
  namespace: ${f.namespace || "<namespace>"}
spec:
  schedule: "${f.schedule || "0 0 * * *"}"
  jobTemplate:
    spec:
      template:
        spec:
          containers:
            - name: snapshot
              # snapshot source: ${f.sourcePVC || "<pvc>"}${scLine}
              # retentionCount: ${f.retentionCount}`;
}

function initialState(): ScheduledSnapshotFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    sourcePVC: "",
    volumeSnapshotClassName: "",
    schedulePreset: "0 0 * * *",
    schedule: "0 0 * * *",
    retentionCount: 5,
  };
}

export default function ScheduledSnapshotWizard({
  onClose,
}: {
  onClose?: () => void;
}) {
  const close = onClose ?? (() => globalThis.history.back());
  const [step, setStep] = useState(0);
  const [form, setForm] = useState<ScheduledSnapshotFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});

  const [namespaceList] = useNamespaces();
  // null while loading; "failed" must not read as "there are none".
  const [pvcList, setPvcs] = useState<PVCItem[] | "failed" | null>(null);
  const [classList, setSnapshotClasses] = useState<
    SnapshotClassItem[] | "failed" | null
  >(null);
  const pvcs = Array.isArray(pvcList) ? pvcList : [];
  const snapshotClasses = Array.isArray(classList) ? classList : [];
  const storageClasses = useStorageClasses();
  const [snapshotsAvailable, setSnapshotsAvailable] = useState(true);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  const formRef = useLatest(form);

  // Fetch PVCs (bound only) when namespace changes. The form moves off
  // DEFAULT_NAMESPACE right after hydration, so a response for the namespace
  // it left must not land after the one for the namespace it moved to.
  const namespace = form.namespace;
  useEffect(() => {
    if (!namespace) return;
    let current = true;
    setPvcs(null);
    apiGet<PVCItem[]>(`/v1/resources/pvcs/${namespace}?limit=500`)
      .then((resp) => {
        if (current && Array.isArray(resp.data)) {
          const bound = resp.data.filter((p) => p.status?.phase === "Bound");
          setPvcs(bound);
          setForm((prev) =>
            prev.sourcePVC &&
            !bound.some((p) => p.metadata.name === prev.sourcePVC)
              ? { ...prev, sourcePVC: "" }
              : prev,
          );
        }
      })
      .catch(() => {
        if (current) setPvcs("failed");
      });
    return () => {
      current = false;
    };
  }, [namespace]);

  // Fetch snapshot classes
  useEffect(() => {
    apiGet<SnapshotClassItem[]>("/v1/storage/snapshot-classes")
      .then((resp) => {
        const meta = resp.metadata as { available?: boolean } | undefined;
        if (meta?.available === false) {
          setSnapshotsAvailable(false);
          return;
        }
        setSnapshotClasses(Array.isArray(resp.data) ? resp.data : []);
      })
      .catch(() => setSnapshotClasses("failed"));
  }, []);

  // A class only works with a PVC of its own driver, so offer those alone and
  // preselect one when there is a default or no choice.
  const storageClassName = pvcs.find((p) => p.metadata.name === form.sourcePVC)
    ?.spec?.storageClassName;
  const provisioner = storageClasses.find(
    (sc) => sc.metadata.name === storageClassName,
  )?.provisioner;
  const usableClasses = provisioner
    ? snapshotClasses.filter((sc) => sc.driver === provisioner)
    : snapshotClasses;
  const classFits = usableClasses.some(
    (sc) => sc.name === form.volumeSnapshotClassName,
  );
  const suggestedClass =
    (
      usableClasses.find((sc) => sc.isDefault) ??
      (usableClasses.length === 1 ? usableClasses[0] : undefined)
    )?.name ?? "";
  useEffect(() => {
    if (classFits) return;
    setForm((prev) => ({ ...prev, volumeSnapshotClassName: suggestedClass }));
  }, [classFits, suggestedClass]);

  const updateField = (field: string, value: unknown) => {
    setForm((prev) => ({ ...prev, [field]: value }));
  };

  const validateStep0 = (): boolean => {
    const f = formRef.current;
    const errs: Record<string, string> = {};
    if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
      errs.name =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (!f.namespace) errs.namespace = "Required";
    if (!f.sourcePVC) errs.sourcePVC = "Required";
    if (!f.volumeSnapshotClassName) errs.volumeSnapshotClassName = "Required";
    if (!f.schedule.trim()) errs.schedule = "Required";
    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const validateStep1 = (): boolean => {
    const errs: Record<string, string> = {};
    const { retentionCount } = formRef.current;
    if (retentionCount < 1 || retentionCount > 100) {
      errs.retentionCount = "Must be between 1 and 100";
    }
    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);
    const f = formRef.current;
    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/scheduled-snapshot/preview",
        {
          name: f.name,
          namespace: f.namespace,
          sourcePVC: f.sourcePVC,
          volumeSnapshotClassName: f.volumeSnapshotClassName,
          schedule: f.schedule,
          retentionCount: f.retentionCount,
        },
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
    if (step === 0) {
      if (!validateStep0()) return;
      setStep(1);
    } else if (step === 1) {
      if (!validateStep1()) return;
      setStep(2);
      await fetchPreview();
    } else {
      close();
    }
  };

  const f = form;
  const snapshotClassOptions = [
    { value: "", label: "Select a class" },
    ...usableClasses.map((sc) => sc.name),
  ];

  // CRD unavailable notice
  if (!snapshotsAvailable) {
    return (
      <WizardShell
        title="Schedule snapshots"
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
            VolumeSnapshot support is required for scheduled snapshots.
          </p>
        </Alert>
      </WizardShell>
    );
  }

  return (
    <WizardShell
      title="Schedule snapshots"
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
          <circle cx="10" cy="10" r="7" />
          <path d="M10 6v4l2.5 2.5" />
          <path d="M14 3l1.5 1.5M6 3L4.5 4.5" />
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
      {/* Step 0: Source & Schedule */}
      {step === 0 && (
        <div className="flex max-w-2xl flex-col gap-4">
          <Field label="Schedule name">
            <TextField
              value={f.name}
              onInput={(v) => updateField("name", v)}
              placeholder="e.g. daily-db-backup"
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
          </Field>

          <Field label="Source PVC">
            <Select
              value={f.sourcePVC}
              options={[
                { value: "", label: "Select a PVC" },
                ...pvcs.map((p) => p.metadata.name),
              ]}
              onChange={(v) => updateField("sourcePVC", v)}
            />
            {errors.sourcePVC && (
              <p className="text-xs text-danger">{errors.sourcePVC}</p>
            )}
            {pvcs.length === 0 && (
              <p className="text-xs text-text-muted">
                {pvcList === null
                  ? "Loading PVCs…"
                  : pvcList === "failed"
                    ? `Could not list PVCs in namespace ${f.namespace}.`
                    : `No bound PVCs in namespace ${f.namespace}.`}
              </p>
            )}
          </Field>

          <Field label="VolumeSnapshotClass">
            <Select
              value={f.volumeSnapshotClassName}
              options={snapshotClassOptions}
              onChange={(v) => updateField("volumeSnapshotClassName", v)}
            />
            {errors.volumeSnapshotClassName && (
              <p className="text-xs text-danger">
                {errors.volumeSnapshotClassName}
              </p>
            )}
            {snapshotClasses.length > 0 && usableClasses.length === 0 && (
              <p className="text-xs text-warning">
                No VolumeSnapshotClass matches the provisioner{" "}
                <span className="font-mono">{provisioner}</span>.
              </p>
            )}
            {snapshotClasses.length === 0 && (
              <p className="text-xs text-text-muted">
                {classList === null
                  ? "Loading VolumeSnapshotClasses…"
                  : classList === "failed"
                    ? "Could not list VolumeSnapshotClasses."
                    : "No VolumeSnapshotClasses in this cluster."}
              </p>
            )}
          </Field>

          <Field label="Schedule">
            <div className="mb-2 flex flex-wrap gap-2">
              {SCHEDULE_PRESETS.map((preset) => {
                const active = preset.value
                  ? f.schedulePreset === preset.value
                  : f.schedulePreset === "";
                return (
                  <button
                    key={preset.label}
                    type="button"
                    aria-pressed={active}
                    onClick={() => {
                      if (preset.value) {
                        updateField("schedule", preset.value);
                        updateField("schedulePreset", preset.value);
                      } else {
                        updateField("schedulePreset", "");
                      }
                    }}
                    className={`rounded-md border px-3 py-1.5 text-xs font-medium ${
                      active
                        ? "border-brand bg-brand/10 text-text-primary"
                        : "border-border-primary text-text-secondary hover:border-text-muted"
                    }`}
                  >
                    {preset.label}
                  </button>
                );
              })}
            </div>
            {f.schedulePreset === "" && (
              <TextField
                value={f.schedule}
                onInput={(v) => updateField("schedule", v)}
                mono
                placeholder="e.g. 0 */6 * * *"
              />
            )}
            {f.schedule && (
              <p className="text-xs text-text-muted">
                {cronToHuman(f.schedule)}
              </p>
            )}
            <p className="text-xs text-text-muted">
              Times are in UTC unless the cluster's controller manager uses
              another time zone.
            </p>
            {errors.schedule && (
              <p className="text-xs text-danger">{errors.schedule}</p>
            )}
          </Field>
        </div>
      )}

      {/* Step 1: Retention */}
      {step === 1 && (
        <div className="flex max-w-2xl flex-col gap-4">
          <Field
            label="Retention count"
            hint="Number of most-recent snapshots to keep. Older ones are deleted after each run."
          >
            <Stepper
              value={f.retentionCount}
              min={1}
              max={100}
              onChange={(v) => updateField("retentionCount", v)}
            />
            {errors.retentionCount && (
              <p className="text-xs text-danger">{errors.retentionCount}</p>
            )}
          </Field>

          <div className="space-y-2 text-sm text-text-secondary">
            <p>
              A CronJob will run on schedule{" "}
              <span className="font-mono">{f.schedule}</span>, create a
              VolumeSnapshot of{" "}
              <span className="font-medium">{f.sourcePVC || "(PVC)"}</span>, and
              keep the{" "}
              <span className="font-medium tabular-nums">
                {f.retentionCount}
              </span>{" "}
              most recent snapshots.
            </p>
            <p className="text-xs text-text-muted">
              Also creates a ServiceAccount, Role, and RoleBinding with the
              minimum required permissions.
            </p>
          </div>
        </div>
      )}

      {/* Step 2: Review */}
      {step === 2 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/workloads/cronjobs"
          detailKind="CronJob"
        />
      )}
    </WizardShell>
  );
}
