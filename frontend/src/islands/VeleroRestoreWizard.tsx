import { useCallback, useEffect, useRef, useState } from "react";
import { Input } from "@/components/ui/Input.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import type { Backup } from "@/lib/velero-types.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import {
  CoverageNote,
  NamespaceScopeField,
} from "@/src/components/velero/NamespaceScopeField.tsx";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useLatest } from "@/src/lib/use-latest.ts";

interface RestoreFormState {
  name: string;
  namespace: string;
  backupName: string;
  includedNamespaces: string[];
  restorePVs: boolean;
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Source backup and options" },
  { label: "Review", sub: "Preview and apply" },
];

function generateRestoreName(backupName: string): string {
  const now = new Date();
  const ts =
    now.getFullYear().toString() +
    (now.getMonth() + 1).toString().padStart(2, "0") +
    now.getDate().toString().padStart(2, "0") +
    "-" +
    now.getHours().toString().padStart(2, "0") +
    now.getMinutes().toString().padStart(2, "0") +
    now.getSeconds().toString().padStart(2, "0");
  return `${backupName}-restore-${ts}`;
}

function initialState(preselectedBackup?: string): RestoreFormState {
  return {
    name: preselectedBackup ? generateRestoreName(preselectedBackup) : "",
    namespace: "velero",
    backupName: preselectedBackup || "",
    includedNamespaces: [],
    restorePVs: true,
  };
}

const SUBTITLE = "From a Velero backup";

interface Props {
  onClose?: () => void;
  /** The page's `?backup=` parameter, read by the server. */
  backup?: string;
}

export default function VeleroRestoreWizard({ onClose, backup }: Props) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<RestoreFormState>(() =>
    initialState(backup || undefined),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const formRef = useLatest(form);

  const [namespaceList] = useNamespaces();
  // null while loading; "failed" must not read as "there are none".
  const [backupList, setBackups] = useState<Backup[] | "failed" | null>(null);
  const backups = Array.isArray(backupList) ? backupList : [];

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  // Tells a hand-edited manifest apart from the one the form produced.
  const [generatedYaml, setGeneratedYaml] = useState("");

  // Fetch backups
  useEffect(() => {
    if (!IS_BROWSER) return;
    apiGet<Backup[]>("/v1/velero/backups")
      .then((resp) => {
        if (Array.isArray(resp.data)) {
          setBackups(
            resp.data.filter(
              (b) => b.phase === "Completed" || b.phase === "PartiallyFailed",
            ),
          );
        }
      })
      .catch(() => setBackups("failed"));
  }, []);

  // Update name when backup changes
  const selectedBackup = form.backupName;
  useEffect(() => {
    if (!selectedBackup) return;
    setForm((prev) =>
      prev.name ? prev : { ...prev, name: generateRestoreName(selectedBackup) },
    );
  }, [selectedBackup]);

  useDirtyGuard(dirty);

  // A namespace deleted from the cluster is the usual thing to restore, so the
  // ones the backup names are offered too.
  const source = backups.find((b) => b.name === form.backupName);
  const restorable = [
    ...new Set([
      ...namespaceList,
      ...(source?.includedNamespaces ?? []).filter((ns) => ns !== "*"),
      ...form.includedNamespaces,
    ]),
  ].sort();

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const validate = useCallback((): boolean => {
    const f = formRef.current;
    const newErrors: Record<string, string> = {};
    if (!DNS_LABEL_REGEX.test(f.name)) {
      newErrors.name = "Must be a valid DNS label";
    }
    if (!f.backupName) {
      newErrors.backupName = "Backup is required";
    }
    setErrors(newErrors);
    return Object.keys(newErrors).length === 0;
  }, []);

  const fetchPreview = useCallback(async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);
    try {
      const f = formRef.current;
      const body = {
        name: f.name,
        namespace: f.namespace,
        backupName: f.backupName,
        includedNamespaces:
          f.includedNamespaces.length > 0 ? f.includedNamespaces : undefined,
        restorePVs: f.restorePVs,
      };
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/velero-restore/preview",
        body,
      );
      if (gen !== previewGen.current) return;
      setPreviewYaml(resp.data.yaml);
      setGeneratedYaml(resp.data.yaml);
    } catch (e: unknown) {
      if (gen !== previewGen.current) return;
      setPreviewError(e instanceof Error ? e.message : "Preview failed");
    }
    if (gen === previewGen.current) setPreviewLoading(false);
  }, []);

  const goNext = useCallback(async () => {
    if (currentStep === 0) {
      if (!validate()) return;
      await fetchPreview();
    }
    setCurrentStep((s) => s + 1);
  }, [currentStep, validate, fetchPreview]);

  const goBack = useCallback(() => {
    setCurrentStep((s) => s - 1);
  }, []);

  return (
    <WizardShell
      title="Create Restore"
      icon={
        <svg
          width="20"
          height="20"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="2"
          strokeLinecap="round"
          strokeLinejoin="round"
        >
          <path d="M12 2a8 8 0 0 1 8 8v1a4 4 0 0 1-4 4H8a4 4 0 0 1-4-4V10a8 8 0 0 1 8-8z" />
          <path d="M12 14v6M15 17l-3 3-3-3" />
        </svg>
      }
      subtitle={SUBTITLE}
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={currentStep === 0 ? goNext : close}
      nextLabel={currentStep === 0 ? "Continue" : "Close"}
    >
      {currentStep === 0 && (
        <div className="flex max-w-2xl flex-col gap-4">
          <Select
            id="velero-restore-backup"
            label="Source backup"
            required
            value={form.backupName}
            onChange={(e) => updateField("backupName", e.currentTarget.value)}
            error={errors.backupName}
            description={
              backupList === null
                ? "Loading backups…"
                : backupList === "failed"
                  ? "Could not list backups."
                  : backups.length === 0
                    ? "No completed or partially failed backups to restore from."
                    : undefined
            }
          >
            <option value="">Select a backup</option>
            {form.backupName && !source && (
              <option value={form.backupName}>{form.backupName}</option>
            )}
            {backups.map((b) => (
              <option key={b.name} value={b.name}>
                {b.name} ({b.phase})
              </option>
            ))}
          </Select>

          <Input
            id="velero-restore-name"
            label="Restore name"
            required
            value={form.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="my-restore"
            error={errors.name}
          />

          <NamespaceScopeField
            id="velero-restore-namespaces"
            namespaces={restorable}
            selected={form.includedNamespaces}
            verb="restored"
            onChange={(v) => updateField("includedNamespaces", v)}
          />

          {/* Restore PVs */}
          <div className="flex items-center gap-2">
            <input
              type="checkbox"
              id="restorePVs"
              checked={form.restorePVs}
              onChange={(e) =>
                updateField("restorePVs", e.currentTarget.checked)
              }
              className="rounded border-border-primary"
            />
            <label
              htmlFor="restorePVs"
              className="text-sm font-medium text-text-primary"
            >
              Restore persistent volumes
            </label>
          </div>
        </div>
      )}

      {currentStep === 1 && !previewLoading && !previewError && (
        <CoverageNote
          selected={form.includedNamespaces}
          verb="restored"
          edited={previewYaml !== generatedYaml}
        />
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          listPath="/backup/restores"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
