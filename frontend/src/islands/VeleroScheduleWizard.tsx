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

interface ScheduleFormState {
  name: string;
  namespace: string;
  schedule: string;
  includedNamespaces: string[];
  excludedNamespaces: string[];
  storageLocation: string;
  ttl: string;
  volumeData: VolumeDataMethod;
  paused: boolean;
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Name, schedule and storage" },
  { label: "Review", sub: "Preview and apply" },
];

const CRON_PRESETS = [
  { value: "0 * * * *", label: "Hourly" },
  { value: "0 0 * * *", label: "Daily at midnight" },
  { value: "0 0 * * 0", label: "Weekly on Sunday" },
  { value: "0 0 1 * *", label: "Monthly on the 1st" },
];

const TTL_OPTIONS = [
  { value: "", label: "Velero default" },
  { value: "24h", label: "1 day" },
  { value: "168h", label: "7 days" },
  { value: "720h", label: "30 days" },
  { value: "2160h", label: "90 days" },
  { value: "8760h", label: "1 year" },
];

function initialState(): ScheduleFormState {
  return {
    name: "",
    namespace: "velero",
    schedule: "0 0 * * *", // Daily at midnight
    includedNamespaces: [],
    excludedNamespaces: [],
    storageLocation: "",
    ttl: "720h", // 30 days default
    volumeData: "fs-backup",
    paused: false,
  };
}

const SUBTITLE = "Recurring Velero backup";

interface Props {
  onClose?: () => void;
}

export default function VeleroScheduleWizard({ onClose }: Props) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<ScheduleFormState>(initialState);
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
    const f = formRef.current;
    const newErrors: Record<string, string> = {};
    if (!DNS_LABEL_REGEX.test(f.name)) {
      newErrors.name =
        "Must be a valid DNS label (lowercase, hyphens allowed, 1-63 chars)";
    }
    if (!f.schedule) {
      newErrors.schedule = "Cron schedule is required";
    } else {
      // Basic cron validation (5 fields)
      const parts = f.schedule.trim().split(/\s+/);
      if (parts.length !== 5) {
        newErrors.schedule = "Must be a valid cron expression (5 fields)";
      }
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
        schedule: f.schedule,
        includedNamespaces:
          f.includedNamespaces.length > 0 ? f.includedNamespaces : undefined,
        excludedNamespaces:
          f.excludedNamespaces.length > 0 ? f.excludedNamespaces : undefined,
        storageLocation: f.storageLocation || undefined,
        ttl: f.ttl || undefined,
        ...volumeDataFields(f.volumeData),
        paused: f.paused || undefined,
      };
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/velero-schedule/preview",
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
      title="Create Schedule"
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
          <rect x="3" y="4" width="18" height="18" rx="2" ry="2" />
          <line x1="16" y1="2" x2="16" y2="6" />
          <line x1="8" y1="2" x2="8" y2="6" />
          <line x1="3" y1="10" x2="21" y2="10" />
          <circle cx="12" cy="16" r="3" />
          <path d="M12 14v2l1 1" />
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
            id="velero-schedule-name"
            label="Schedule name"
            required
            value={form.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="daily-backup"
            error={errors.name}
          />

          <div className="space-y-2">
            <div className="flex flex-wrap gap-2">
              {CRON_PRESETS.map((preset) => (
                <button
                  key={preset.value}
                  type="button"
                  aria-pressed={form.schedule === preset.value}
                  onClick={() => updateField("schedule", preset.value)}
                  className={`rounded-md border px-3 py-1.5 text-xs font-medium ${
                    form.schedule === preset.value
                      ? "border-brand bg-brand/10 text-text-primary"
                      : "border-border-primary text-text-secondary hover:border-text-muted"
                  }`}
                >
                  {preset.label}
                </button>
              ))}
            </div>
            <Input
              id="velero-schedule-cron"
              label="Schedule (cron)"
              required
              value={form.schedule}
              onChange={(e) => updateField("schedule", e.currentTarget.value)}
              className="font-mono"
              placeholder="0 0 * * *"
              description="Minute, hour, day of month, month, day of week. Times are in UTC unless the Velero server uses another time zone."
              error={errors.schedule}
            />
          </div>

          <NamespaceScopeField
            id="velero-schedule-namespaces"
            namespaces={namespaceList}
            selected={form.includedNamespaces}
            verb="backed up"
            onChange={(v) => updateField("includedNamespaces", v)}
          />

          <Select
            id="velero-schedule-storage-location"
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
            id="velero-schedule-ttl"
            label="Retention (TTL)"
            description="How long Velero keeps each backup. Its own default is 30 days unless the server is configured otherwise."
            value={form.ttl}
            onChange={(e) => updateField("ttl", e.currentTarget.value)}
            options={TTL_OPTIONS}
          />

          <VolumeDataField
            id="velero-schedule-volume-data"
            value={form.volumeData}
            status={volume.status}
            statusFailed={volume.statusFailed}
            onChange={(m) => {
              volume.touch();
              updateField("volumeData", m);
            }}
          />

          <div className="flex items-center gap-2">
            <input
              type="checkbox"
              id="paused"
              checked={form.paused}
              onChange={(e) => updateField("paused", e.currentTarget.checked)}
              className="rounded border-border-primary"
            />
            <label
              htmlFor="paused"
              className="text-sm font-medium text-text-primary"
            >
              Create paused (will not run until unpaused)
            </label>
          </div>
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
          listPath="/backup/schedules"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
