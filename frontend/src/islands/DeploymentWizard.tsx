import { useCallback, useRef, useState } from "react";
import {
  containerRowErrors,
  keyValueError,
} from "@/components/wizard/ContainerForm.tsx";
import { DeploymentBasicsStep } from "@/components/wizard/DeploymentBasicsStep.tsx";
import { DeploymentNetworkStep } from "@/components/wizard/DeploymentNetworkStep.tsx";
import { DeploymentResourcesStep } from "@/components/wizard/DeploymentResourcesStep.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { DNS_LABEL_REGEX, MAX_REPLICAS } from "@/lib/wizard-constants.ts";
import type { ProbeState } from "@/lib/wizard-types.ts";
import { WorkloadReview } from "@/src/components/ai/WorkloadReview.tsx";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";

interface DeploymentFormState {
  name: string;
  namespace: string;
  image: string;
  replicas: number;
  labels: Array<{ key: string; value: string }>;
  ports: Array<{ name: string; containerPort: number; protocol: string }>;
  envVars: Array<{
    name: string;
    type: "literal" | "configmap" | "secret";
    value: string;
    ref: string;
    key: string;
  }>;
  cpuRequest: string;
  memoryRequest: string;
  cpuLimit: string;
  memoryLimit: string;
  livenessProbe: ProbeState | null;
  readinessProbe: ProbeState | null;
  strategy: { type: string; maxSurge: string; maxUnavailable: string };
}

const STEPS: WizardStep[] = [
  { label: "Basics", sub: "Name, image and replicas" },
  { label: "Networking", sub: "Ports and environment" },
  { label: "Resources", sub: "CPU, memory and probes" },
  { label: "Review", sub: "Preview and apply" },
];

function initialState(): DeploymentFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    image: "",
    replicas: 1,
    labels: [{ key: "app", value: "" }],
    ports: [],
    envVars: [],
    cpuRequest: "",
    memoryRequest: "",
    cpuLimit: "",
    memoryLimit: "",
    livenessProbe: null,
    readinessProbe: null,
    strategy: { type: "RollingUpdate", maxSurge: "25%", maxUnavailable: "25%" },
  };
}

export default function DeploymentWizard({
  onClose,
}: {
  onClose?: () => void;
}) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<DeploymentFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [namespaceList, setNamespaceList] = useNamespaces();
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);

  // Review step state
  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => {
      const f = { ...prev, [field]: value };
      // Auto-sync app label value with name
      if (field === "name") {
        const idx = f.labels.findIndex((l: { key: string }) => l.key === "app");
        if (idx >= 0) {
          const updated = [...f.labels];
          updated[idx] = { ...updated[idx], value: value as string };
          f.labels = updated;
        }
      }
      return f;
    });
  }, []);

  const validateStep = (step: number): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (step === 0) {
      if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
        errs.name =
          "Must be lowercase alphanumeric with hyphens, 1-63 characters";
      }
      if (!f.namespace) errs.namespace = "Required";
      if (!f.image) errs.image = "Required";
      if (f.replicas < 0 || f.replicas > MAX_REPLICAS) {
        errs.replicas = `Must be between 0 and ${MAX_REPLICAS}`;
      }
      const labels = keyValueError(f.labels);
      if (labels) errs.labels = labels;
    }

    if (step === 1) {
      Object.assign(errs, containerRowErrors(f.ports, f.envVars));
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const goNext = async () => {
    if (!validateStep(currentStep)) return;

    if (currentStep === 2) {
      // Moving to Review step — fetch preview
      setCurrentStep(3);
      await fetchPreview();
    } else {
      setCurrentStep((step) => step + 1);
    }
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = form;
    // Build the backend payload
    const payload: Record<string, unknown> = {
      name: f.name,
      namespace: f.namespace,
      image: f.image,
      replicas: f.replicas,
    };

    // Labels: convert array to map, filter empty keys
    const labelsMap: Record<string, string> = {};
    for (const l of f.labels) {
      if (l.key) labelsMap[l.key] = l.value;
    }
    if (Object.keys(labelsMap).length > 0) payload.labels = labelsMap;

    // Ports: filter empty entries
    const ports = f.ports.filter((p) => p.containerPort > 0);
    if (ports.length > 0) payload.ports = ports;

    // Env vars: convert to backend format, filter empty names
    const envVars = f.envVars
      .filter((e) => e.name)
      .map((e) => {
        if (e.type === "configmap") {
          return { name: e.name, configMapRef: e.ref, key: e.key };
        }
        if (e.type === "secret") {
          return { name: e.name, secretRef: e.ref, key: e.key };
        }
        return { name: e.name, value: e.value };
      });
    if (envVars.length > 0) payload.envVars = envVars;

    // Resources
    if (f.cpuRequest || f.memoryRequest || f.cpuLimit || f.memoryLimit) {
      payload.resources = {
        requestCpu: f.cpuRequest || undefined,
        requestMemory: f.memoryRequest || undefined,
        limitCpu: f.cpuLimit || undefined,
        limitMemory: f.memoryLimit || undefined,
      };
    }

    // Probes
    if (f.livenessProbe || f.readinessProbe) {
      payload.probes = {
        liveness: f.livenessProbe || undefined,
        readiness: f.readinessProbe || undefined,
      };
    }

    // Strategy
    if (f.strategy.type) {
      payload.strategy = f.strategy;
    }

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/deployment/preview",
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
    const name = f.name || "<name>";
    const ns = f.namespace || "default";
    const img = f.image || "<image>";
    return `apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: ${name}\n  namespace: ${ns}\nspec:\n  replicas: ${f.replicas}\n  selector:\n    matchLabels:\n      app: ${name}\n  template:\n    metadata:\n      labels:\n        app: ${name}\n    spec:\n      containers:\n        - name: ${name}\n          image: ${img}`;
  };

  return (
    <WizardShell
      title="Create Deployment"
      subtitle={`Namespace ${form.namespace || "default"}`}
      icon={
        <svg
          width="21"
          height="21"
          viewBox="0 0 20 20"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeLinejoin="round"
        >
          <path d="M10 2.5 17 6v8l-7 3.5L3 14V6l7-3.5Z" />
          <path d="M3 6l7 3.5L17 6" />
          <path d="M10 9.5V17" />
        </svg>
      }
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i <= currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={() => setCurrentStep((step) => Math.max(0, step - 1))}
      onNext={() => {
        if (currentStep < 3) goNext();
        else close();
      }}
      nextLabel={currentStep < 3 ? "Continue" : "Close"}
      yaml={currentStep < 3 ? manifest() : previewYaml}
    >
      {currentStep === 0 && (
        <DeploymentBasicsStep
          name={form.name}
          namespace={form.namespace}
          image={form.image}
          replicas={form.replicas}
          labels={form.labels}
          namespaces={namespaceList}
          errors={errors}
          onChange={updateField}
          onNamespaceCreated={(ns) => {
            setNamespaceList((prev) =>
              prev.includes(ns) ? prev : [...prev, ns].sort(),
            );
          }}
        />
      )}

      {currentStep === 1 && (
        <DeploymentNetworkStep
          ports={form.ports}
          envVars={form.envVars}
          errors={errors}
          onChange={updateField}
        />
      )}

      {currentStep === 2 && (
        <DeploymentResourcesStep
          cpuRequest={form.cpuRequest}
          memoryRequest={form.memoryRequest}
          cpuLimit={form.cpuLimit}
          memoryLimit={form.memoryLimit}
          livenessProbe={form.livenessProbe}
          readinessProbe={form.readinessProbe}
          strategy={form.strategy}
          errors={errors}
          onChange={updateField}
        />
      )}

      {/* Keep read-only operation recovery available after a wizard reload. */}
      <WorkloadReview
        wizard
        source={
          currentStep === 3 && !previewLoading && !previewError
            ? previewYaml
            : undefined
        }
      />
      {currentStep === 3 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/workloads/deployments"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
