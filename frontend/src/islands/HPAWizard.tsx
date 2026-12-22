import { useCallback, useRef, useState } from "react";
import { stringify } from "yaml";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import {
  FEATURE_REQUIREMENTS,
  useWizardFeatures,
} from "@/lib/hooks/use-wizard-features.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface HPAMetricState {
  /** Resource is cpu or memory; External is a metric from a metrics adapter. */
  type: "Resource" | "External";
  resourceName: "cpu" | "memory";
  metricName: string;
  targetType: "Utilization" | "AverageValue" | "Value";
  targetAverageValue: number;
}

const DEFAULT_METRIC: HPAMetricState = {
  type: "Resource",
  resourceName: "cpu",
  metricName: "",
  targetType: "Utilization",
  targetAverageValue: 80,
};

interface HPAFormState {
  name: string;
  namespace: string;
  targetKind: "Deployment" | "StatefulSet" | "ReplicaSet";
  targetName: string;
  minReplicas: number;
  maxReplicas: number;
  metrics: HPAMetricState[];
  /** Percentages as typed; empty means the cluster default (10%). */
  scaleUpTolerance: string;
  scaleDownTolerance: string;
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Target, replicas and metrics" },
  { label: "Review", sub: "Preview and apply" },
];

const HPA_ICON = (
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
    <path d="M3 10h14M13 6l4 4-4 4M7 14l-4-4 4-4" />
  </svg>
);

function initialState(): HPAFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    targetKind: "Deployment",
    targetName: "",
    minReplicas: 1,
    maxReplicas: 10,
    metrics: [{ ...DEFAULT_METRIC }],
    scaleUpTolerance: "",
    scaleDownTolerance: "",
  };
}

export default function HPAWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<HPAFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const metricKeys = useRowKeys(form.metrics.length);

  const [namespaceList] = useNamespaces();
  const features = useWizardFeatures(form.namespace);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const updateMetric = useCallback(
    (index: number, field: keyof HPAMetricState, val: unknown) => {
      setDirty(true);
      setForm((prev) => {
        const metrics = [...prev.metrics];
        metrics[index] = { ...metrics[index], [field]: val };
        return { ...prev, metrics };
      });
    },
    [],
  );

  const addMetric = useCallback(() => {
    setDirty(true);
    setForm((prev) => ({
      ...prev,
      metrics: [...prev.metrics, { ...DEFAULT_METRIC }],
    }));
  }, []);

  const removeMetric = useCallback(
    (index: number) => {
      setDirty(true);
      metricKeys.removeAt(index);
      setForm((prev) => {
        const metrics = prev.metrics.filter((_, i) => i !== index);
        return {
          ...prev,
          metrics: metrics.length > 0 ? metrics : [{ ...DEFAULT_METRIC }],
        };
      });
    },
    [metricKeys],
  );

  // Switching a metric's source resets its target type to one that source allows.
  const setMetricType = useCallback(
    (index: number, type: HPAMetricState["type"]) => {
      setDirty(true);
      setForm((prev) => {
        const metrics = [...prev.metrics];
        metrics[index] = {
          ...metrics[index],
          type,
          targetType: type === "External" ? "AverageValue" : "Utilization",
        };
        return { ...prev, metrics };
      });
    },
    [],
  );

  const toleranceAllowed = features.hpaTolerance !== false;

  const validateStep = (): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
      errs.name =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (!f.namespace) errs.namespace = "Required";
    if (!f.targetName || !DNS_LABEL_REGEX.test(f.targetName)) {
      errs.targetName =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (f.maxReplicas < 1 || f.maxReplicas > 1000) {
      errs.maxReplicas = "Must be between 1 and 1000";
    }
    if (f.minReplicas < 0) {
      errs.minReplicas = "Cannot be negative";
    } else if (f.minReplicas === 0 && features.hpaScaleToZero === false) {
      errs.minReplicas = FEATURE_REQUIREMENTS.hpaScaleToZero;
    } else if (
      f.minReplicas === 0 &&
      !f.metrics.some((m) => m.type === "External")
    ) {
      errs.minReplicas =
        "Scaling to zero needs at least one External metric: with no pods there is no CPU or memory to measure";
    } else if (f.minReplicas > f.maxReplicas) {
      errs.minReplicas = "Min replicas cannot exceed max replicas";
    }
    if (toleranceAllowed) {
      for (const key of ["scaleUpTolerance", "scaleDownTolerance"] as const) {
        const v = f[key].trim();
        const n = Number(v);
        if (v !== "" && (!Number.isFinite(n) || n < 0 || n > 100)) {
          errs[key] = "Must be a percentage between 0 and 100";
        }
      }
    }

    for (let i = 0; i < f.metrics.length; i++) {
      const m = f.metrics[i];
      if (m.type === "External" && !m.metricName.trim()) {
        errs[`metrics_${i}_metricName`] = "Required";
      }
      if (
        m.targetType === "Utilization" &&
        (m.targetAverageValue < 1 || m.targetAverageValue > 100)
      ) {
        errs[`metrics_${i}_targetAverageValue`] =
          "Must be between 1 and 100 for Utilization (percentage)";
      } else if (m.targetAverageValue < 1) {
        errs[`metrics_${i}_targetAverageValue`] = "Must be at least 1";
      }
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
    const payload = {
      name: f.name,
      namespace: f.namespace,
      targetKind: f.targetKind,
      targetName: f.targetName,
      minReplicas: f.minReplicas,
      maxReplicas: f.maxReplicas,
      metrics: f.metrics.map((m) =>
        m.type === "External"
          ? {
              type: m.type,
              metricName: m.metricName.trim(),
              targetType: m.targetType,
              targetAverageValue: m.targetAverageValue,
            }
          : {
              type: m.type,
              resourceName: m.resourceName,
              targetType: m.targetType,
              targetAverageValue: m.targetAverageValue,
            },
      ),
      scaleUpTolerance: toleranceValue(f.scaleUpTolerance, toleranceAllowed),
      scaleDownTolerance: toleranceValue(
        f.scaleDownTolerance,
        toleranceAllowed,
      ),
    };

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/hpa/preview",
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
    const tolerance = (typed: string) => {
      const pct = toleranceValue(typed, toleranceAllowed);
      // The backend sends the percentage as a ratio in thousandths.
      return pct === undefined
        ? undefined
        : { tolerance: `${Math.round(pct * 10)}m` };
    };
    const scaleUp = tolerance(f.scaleUpTolerance);
    const scaleDown = tolerance(f.scaleDownTolerance);
    return stringify({
      apiVersion: "autoscaling/v2",
      kind: "HorizontalPodAutoscaler",
      metadata: { name: f.name || "<name>", namespace: f.namespace },
      spec: {
        scaleTargetRef: {
          apiVersion: "apps/v1",
          kind: f.targetKind,
          name: f.targetName || "<target>",
        },
        minReplicas: f.minReplicas,
        maxReplicas: f.maxReplicas,
        metrics: f.metrics.map((m) => {
          const target = {
            type: m.targetType,
            [m.targetType === "Utilization"
              ? "averageUtilization"
              : m.targetType === "Value"
                ? "value"
                : "averageValue"]:
              m.targetType === "Utilization"
                ? m.targetAverageValue
                : String(m.targetAverageValue),
          };
          return m.type === "External"
            ? {
                type: m.type,
                external: {
                  metric: { name: m.metricName || "<metric>" },
                  target,
                },
              }
            : { type: m.type, resource: { name: m.resourceName, target } };
        }),
        behavior: scaleUp || scaleDown ? { scaleUp, scaleDown } : undefined,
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
      title="Create HorizontalPodAutoscaler"
      icon={HPA_ICON}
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
            id="hpa-name"
            label="Name"
            required
            value={form.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="e.g. my-app-hpa"
            error={errors.name}
          />
          <Select
            id="hpa-namespace"
            label="Namespace"
            required
            value={form.namespace}
            onChange={(e) => updateField("namespace", e.currentTarget.value)}
            options={namespaceList.map((ns) => ({ value: ns, label: ns }))}
            error={errors.namespace}
          />

          <div className="grid grid-cols-2 gap-3">
            <Select
              id="hpa-target-kind"
              label="Target kind"
              value={form.targetKind}
              onChange={(e) => updateField("targetKind", e.currentTarget.value)}
              options={["Deployment", "StatefulSet", "ReplicaSet"].map((k) => ({
                value: k,
                label: k,
              }))}
            />
            <Input
              id="hpa-target-name"
              label="Target name"
              required
              value={form.targetName}
              title={form.targetName}
              onChange={(e) => updateField("targetName", e.currentTarget.value)}
              placeholder="e.g. my-app"
              error={errors.targetName}
            />
          </div>

          <div className="grid grid-cols-2 gap-3">
            <Input
              id="hpa-min"
              label="Min replicas"
              type="number"
              min={features.hpaScaleToZero === false ? 1 : 0}
              value={form.minReplicas}
              onChange={(e) => {
                const n = parseInt(e.currentTarget.value, 10);
                updateField("minReplicas", Number.isNaN(n) ? 1 : n);
              }}
              description={
                !errors.minReplicas && features.hpaScaleToZero === false
                  ? FEATURE_REQUIREMENTS.hpaScaleToZero
                  : undefined
              }
              error={errors.minReplicas}
            />
            <Input
              id="hpa-max"
              label="Max replicas"
              required
              type="number"
              min={1}
              value={form.maxReplicas}
              onChange={(e) =>
                updateField(
                  "maxReplicas",
                  parseInt(e.currentTarget.value, 10) || 1,
                )
              }
              error={errors.maxReplicas}
            />
          </div>

          <div className="space-y-3">
            <h2 className="m-0 text-sm font-medium text-text-primary">
              Metrics
            </h2>
            {form.metrics.map((metric, i) => (
              <div
                key={metricKeys.keyAt(i)}
                className="space-y-3 rounded-md border border-border-subtle p-3"
              >
                <div className="flex items-center justify-between">
                  <h3 className="m-0 text-sm font-medium text-text-secondary">
                    Metric {i + 1}
                  </h3>
                  <RemoveButton
                    onClick={() => removeMetric(i)}
                    title={`Remove metric ${i + 1}`}
                  />
                </div>
                <Select
                  id={`hpa-metric-${i}-source`}
                  label="Source"
                  value={metric.type}
                  onChange={(e) =>
                    setMetricType(
                      i,
                      e.currentTarget.value as HPAMetricState["type"],
                    )
                  }
                  options={[
                    { value: "Resource", label: "Resource (CPU or memory)" },
                    {
                      value: "External",
                      label: "External (from a metrics adapter)",
                    },
                  ]}
                />
                {metric.type === "External" ? (
                  <Input
                    id={`hpa-metric-${i}-name`}
                    label="Metric name"
                    required
                    value={metric.metricName}
                    title={metric.metricName}
                    onChange={(e) =>
                      updateMetric(i, "metricName", e.currentTarget.value)
                    }
                    placeholder="e.g. queue_messages_ready"
                    error={errors[`metrics_${i}_metricName`]}
                  />
                ) : (
                  <Select
                    id={`hpa-metric-${i}-resource`}
                    label="Resource"
                    value={metric.resourceName}
                    onChange={(e) =>
                      updateMetric(i, "resourceName", e.currentTarget.value)
                    }
                    options={[
                      { value: "cpu", label: "CPU" },
                      { value: "memory", label: "Memory" },
                    ]}
                  />
                )}
                <div className="grid grid-cols-2 gap-3">
                  <Select
                    id={`hpa-metric-${i}-target-type`}
                    label="Target type"
                    value={metric.targetType}
                    onChange={(e) =>
                      updateMetric(i, "targetType", e.currentTarget.value)
                    }
                    options={[
                      metric.type === "External" ? "Value" : "Utilization",
                      "AverageValue",
                    ].map((t) => ({ value: t, label: t }))}
                  />
                  <Input
                    id={`hpa-metric-${i}-value`}
                    label="Target value"
                    required
                    type="number"
                    min={1}
                    value={metric.targetAverageValue}
                    onChange={(e) =>
                      updateMetric(
                        i,
                        "targetAverageValue",
                        parseInt(e.currentTarget.value, 10) || 1,
                      )
                    }
                    description={targetUnit(metric)}
                    error={errors[`metrics_${i}_targetAverageValue`]}
                  />
                </div>
              </div>
            ))}
            <div>
              <AddButton onClick={addMetric}>Add metric</AddButton>
            </div>
          </div>

          <fieldset className="space-y-2">
            <legend className="mb-1 text-sm font-medium text-text-secondary">
              Tolerance
            </legend>
            <p className="text-xs text-text-muted">
              How far the metric may drift from its target before the autoscaler
              acts, as a percentage. Leave empty for the cluster default (10%).
            </p>
            <div className="grid grid-cols-2 gap-3">
              {(
                [
                  ["scaleUpTolerance", "Scale up (%)"],
                  ["scaleDownTolerance", "Scale down (%)"],
                ] as const
              ).map(([key, label]) => (
                <Input
                  key={key}
                  id={`hpa-${key}`}
                  label={label}
                  type="number"
                  min={0}
                  max={100}
                  step="0.1"
                  value={form[key]}
                  disabled={!toleranceAllowed}
                  onChange={(e) => updateField(key, e.currentTarget.value)}
                  placeholder="10"
                  error={errors[key]}
                />
              ))}
            </div>
            {!toleranceAllowed && (
              <p className="text-xs text-text-muted">
                {FEATURE_REQUIREMENTS.hpaTolerance}
              </p>
            )}
          </fieldset>
        </div>
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/scaling/hpas"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}

/** A typed percentage as the number the API takes, or undefined when unset or unsupported. */
function toleranceValue(typed: string, allowed: boolean): number | undefined {
  const v = typed.trim();
  return allowed && v !== "" ? Number(v) : undefined;
}

/** What the target value counts, so the number is not read as a percentage. */
function targetUnit(m: HPAMetricState): string {
  if (m.targetType === "Utilization") return "Percent of the pods' requests.";
  if (m.type === "External") {
    return m.targetType === "Value"
      ? "Total value of the metric."
      : "Value of the metric per pod.";
  }
  return m.resourceName === "cpu"
    ? "Whole CPU cores per pod."
    : "Bytes per pod.";
}
