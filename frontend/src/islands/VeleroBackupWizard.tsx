import { useCallback, useEffect, useRef, useState } from "react";
import { Input } from "@/components/ui/Input.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import type { BackupStorageLocation } from "@/lib/velero-types.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import {
  CoverageNote,
  NamespaceScopeField,
} from "@/src/components/velero/NamespaceScopeField.tsx";
import {
  useVolumeDataDefault,
  VolumeDataField,
  type VolumeDataMethod,
  volumeDataFields,
} from "@/src/components/velero/VolumeDataField.tsx";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useLatest } from "@/src/lib/use-latest.ts";

interface BackupFormState {
  name: string;
  namespace: string;
  includedNamespaces: string[];
  excludedNamespaces: string[];
  storageLocation: string;
  ttl: string;
  volumeData: VolumeDataMethod;
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Name, namespaces and storage" },
  { label: "Review", sub: "Preview and apply" },
];

const TTL_OPTIONS = [
  { value: "", label: "Velero default" },
  { value: "24h", label: "1 day" },
  { value: "168h", label: "7 days" },
  { value: "720h", label: "30 days" },
  { value: "2160h", label: "90 days" },
  { value: "8760h", label: "1 year" },
];

function generateBackupName(): string {
  const now = new Date();
  const ts =
    now.getFullYear().toString() +
    (now.getMonth() + 1).toString().padStart(2, "0") +
    now.getDate().toString().padStart(2, "0") +
    "-" +
    now.getHours().toString().padStart(2, "0") +
    now.getMinutes().toString().padStart(2, "0") +
    now.getSeconds().toString().padStart(2, "0");
  return `backup-${ts}`;
}

function initialState(): BackupFormState {
  return {
    name: generateBackupName(),
    namespace: "velero",
    includedNamespaces: [],
    excludedNamespaces: [],
    storageLocation: "",
    ttl: "",
    volumeData: "fs-backup",
  };
}

const SUBTITLE = "One-time Velero backup";

interface Props {
  onClose?: () => void;
}

export default function VeleroBackupWizard({ onClose }: Props) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<BackupFormState>(initialState);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const formRef = useLatest(form);

  const [namespaceList] = useNamespaces();
  const [bsls, setBsls] = useState<BackupStorageLocation[]>([]);
  const [bslsFailed, setBslsFailed] = useState(false);
  const volume = useVolumeDataDefault((m) =>
    setForm((prev) => ({ ...prev, volumeData: m })),
  );

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  // Tells a hand-edited manifest apart from the one the form produced.
  const [generatedYaml, setGeneratedYaml] = useState("");

  // Fetch BSLs
  useEffect(() => {
    if (!IS_BROWSER) return;
    apiGet<{ backupStorageLocations: BackupStorageLocation[] }>(
      "/v1/velero/locations",
    )
      .then((resp) => {
        if (resp.data?.backupStorageLocations) {
          setBsls(resp.data.backupStorageLocations);
          const defaultBsl = resp.data.backupStorageLocations.find(
            (b) => b.default,
          );
          if (defaultBsl) {
            setForm((prev) =>
              prev.storageLocation
                ? prev
                : { ...prev, storageLocation: defaultBsl.name },
            );
          }
        }
      })
      .catch(() => setBslsFailed(true));
  }, []);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const validate = useCallback((): boolean => {
    const newErrors: Record<string, string> = {};
    if (!DNS_LABEL_REGEX.test(formRef.current.name)) {
      newErrors.name = "Must be a valid DNS label (lowercase, hyphens allowed)";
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
        includedNamespaces:
          f.includedNamespaces.length > 0 ? f.includedNamespaces : undefined,
        excludedNamespaces:
          f.excludedNamespaces.length > 0 ? f.excludedNamespaces : undefined,
        storageLocation: f.storageLocation || undefined,
        ttl: f.ttl || undefined,
        ...volumeDataFields(f.volumeData),
      };
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/velero-backup/preview",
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
      // The preview fixes the volume data method; a status answer arriving
      // later must not change the form behind the reviewed YAML.
      volume.touch();
      await fetchPreview();
    }
    setCurrentStep((s) => s + 1);
  }, [currentStep, validate, fetchPreview, volume.touch]);

  const goBack = useCallback(() => {
    setCurrentStep((s) => s - 1);
  }, []);

  return (
    <WizardShell
      title="Create Backup"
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
          <path d="M12 14v6M9 17l3 3 3-3" />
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
          <Input
            id="velero-backup-name"
            label="Backup name"
            required
            value={form.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="my-backup"
            error={errors.name}
          />

          <NamespaceScopeField
            id="velero-backup-namespaces"
            namespaces={namespaceList}
            selected={form.includedNamespaces}
            verb="backed up"
            onChange={(v) => updateField("includedNamespaces", v)}
          />

          <Select
            id="velero-backup-storage-location"
            label="Storage location"
            description={
              bslsFailed ? "Could not list storage locations." : undefined
            }
            value={form.storageLocation}
            onChange={(e) =>
              updateField("storageLocation", e.currentTarget.value)
            }
          >
            <option value="">Default</option>
            {bsls.map((bsl) => (
              <option key={bsl.name} value={bsl.name}>
                {bsl.name} ({bsl.provider}){bsl.default ? " - default" : ""}
              </option>
            ))}
          </Select>

          <Select
            id="velero-backup-ttl"
            label="Retention (TTL)"
            description="How long Velero keeps each backup. Its own default is 30 days unless the server is configured otherwise."
            value={form.ttl}
            onChange={(e) => updateField("ttl", e.currentTarget.value)}
            options={TTL_OPTIONS}
          />

          <VolumeDataField
            id="velero-backup-volume-data"
            value={form.volumeData}
            status={volume.status}
            statusFailed={volume.statusFailed}
            onChange={(m) => {
              volume.touch();
              updateField("volumeData", m);
            }}
          />
        </div>
      )}

      {currentStep === 1 && !previewLoading && !previewError && (
        <CoverageNote
          selected={form.includedNamespaces}
          verb="backed up"
          edited={previewYaml !== generatedYaml}
        />
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          listPath="/backup/backups"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
