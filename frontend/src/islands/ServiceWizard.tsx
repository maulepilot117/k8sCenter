import { useCallback, useRef, useState } from "react";
import { keyValueError } from "@/components/wizard/ContainerForm.tsx";
import { ServiceBasicsStep } from "@/components/wizard/ServiceBasicsStep.tsx";
import { ServicePortsStep } from "@/components/wizard/ServicePortsStep.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import {
  DNS_LABEL_REGEX,
  MAX_NODE_PORT,
  MAX_PORT,
  MIN_NODE_PORT,
  PORT_NAME_REGEX,
} from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";

interface ServiceFormState {
  name: string;
  namespace: string;
  type: "ClusterIP" | "NodePort" | "LoadBalancer";
  labels: Array<{ key: string; value: string }>;
  selector: Array<{ key: string; value: string }>;
  ports: Array<{
    name: string;
    port: number;
    targetPort: number;
    protocol: string;
    nodePort: number;
  }>;
}

const STEPS: WizardStep[] = [
  { label: "Basics", sub: "Name, type and labels" },
  { label: "Ports and selector", sub: "Traffic routing" },
  { label: "Review", sub: "Preview and apply" },
];

function initialState(): ServiceFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    type: "ClusterIP",
    labels: [{ key: "app", value: "" }],
    selector: [{ key: "app", value: "" }],
    ports: [
      {
        name: "",
        port: 80,
        targetPort: 8080,
        protocol: "TCP",
        nodePort: 0,
      },
    ],
  };
}

/** Only these Service types accept a nodePort. */
function usesNodePort(type: string): boolean {
  return type === "NodePort" || type === "LoadBalancer";
}

function buildManifest(f: ServiceFormState): string {
  const firstPort = f.ports[0];
  const selEntry = f.selector[0];
  return `apiVersion: v1\nkind: Service\nmetadata:\n  name: ${
    f.name || "<name>"
  }\n  namespace: ${f.namespace}\nspec:\n  type: ${f.type}\n  selector:\n    ${
    selEntry?.key || "app"
  }: "${selEntry?.value || ""}"\n  ports:\n    - port: ${
    firstPort?.port ?? 80
  }\n      targetPort: ${firstPort?.targetPort || (firstPort?.port ?? 8080)}\n      protocol: ${
    firstPort?.protocol ?? "TCP"
  }`;
}

export default function ServiceWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<ServiceFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [namespaceList, setNamespaceList] = useNamespaces();
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => {
      const f = { ...prev, [field]: value };
      // Auto-sync app label/selector with name
      if (field === "name") {
        const nameVal = value as string;
        const labelIdx = f.labels.findIndex(
          (l: { key: string }) => l.key === "app",
        );
        if (labelIdx >= 0) {
          const updated = [...f.labels];
          updated[labelIdx] = { ...updated[labelIdx], value: nameVal };
          f.labels = updated;
        }
        const selIdx = f.selector.findIndex(
          (s: { key: string }) => s.key === "app",
        );
        if (selIdx >= 0) {
          const updated = [...f.selector];
          updated[selIdx] = { ...updated[selIdx], value: nameVal };
          f.selector = updated;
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
      const labels = keyValueError(f.labels);
      if (labels) errs.labels = labels;
    }

    if (step === 1) {
      const validSelectors = f.selector.filter((s) => s.key);
      const selectorError = keyValueError(f.selector);
      if (selectorError) {
        errs.selector = selectorError;
      } else if (validSelectors.length === 0) {
        errs.selector = "At least one selector is required";
      }
      const validPorts = f.ports.filter((p) => p.port > 0);
      if (validPorts.length === 0) {
        errs.ports = "At least one port is required";
      }
      f.ports.forEach((p, i) => {
        if (p.name && !PORT_NAME_REGEX.test(p.name)) {
          errs[`ports[${i}].name`] =
            "Must be a valid IANA service name (lowercase, alphanumeric + hyphens, max 15 chars)";
        }
        // The payload leaves out a row with no port.
        if (
          !p.port &&
          (p.name ||
            p.targetPort ||
            p.protocol !== "TCP" ||
            (p.nodePort && usesNodePort(f.type)))
        ) {
          errs[`ports[${i}].port`] = "Port is required";
        }
        if (p.port && (p.port < 1 || p.port > MAX_PORT)) {
          errs[`ports[${i}].port`] = `Must be 1-${MAX_PORT}`;
        }
        if (p.targetPort && (p.targetPort < 1 || p.targetPort > MAX_PORT)) {
          errs[`ports[${i}].targetPort`] = `Must be 1-${MAX_PORT}`;
        }
        if (
          p.nodePort &&
          usesNodePort(f.type) &&
          (p.nodePort < MIN_NODE_PORT || p.nodePort > MAX_NODE_PORT)
        ) {
          errs[`ports[${i}].nodePort`] =
            `Must be ${MIN_NODE_PORT}-${MAX_NODE_PORT}`;
        }
      });
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = form;
    const labelsMap: Record<string, string> = {};
    for (const l of f.labels) {
      if (l.key) labelsMap[l.key] = l.value;
    }

    const selectorMap: Record<string, string> = {};
    for (const s of f.selector) {
      if (s.key) selectorMap[s.key] = s.value;
    }

    const ports = f.ports
      .filter((p) => p.port > 0)
      .map((p) => ({
        name: p.name || undefined,
        port: p.port,
        targetPort: p.targetPort || p.port,
        protocol: p.protocol || "TCP",
        nodePort: (usesNodePort(f.type) && p.nodePort) || undefined,
      }));

    const payload = {
      name: f.name,
      namespace: f.namespace,
      type: f.type,
      labels: Object.keys(labelsMap).length > 0 ? labelsMap : undefined,
      selector: selectorMap,
      ports,
    };

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/service/preview",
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

  const goNext = async () => {
    if (!validateStep(currentStep)) return;

    if (currentStep === 1) {
      setCurrentStep(2);
      await fetchPreview();
    } else {
      setCurrentStep((step) => step + 1);
    }
  };

  const goBack = () => {
    setCurrentStep((step) => Math.max(0, step - 1));
  };

  const f = form;

  return (
    <WizardShell
      title="Create Service"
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
          <circle cx="10" cy="10" r="7.2" />
          <path d="M2.8 10h14.4M10 2.8v14.4" />
          <path d="M5 5c2.4 2 8.6 2 10 0M5 15c1.4-2 7.6-2 10 0" />
        </svg>
      }
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={currentStep === 2 ? close : goNext}
      nextLabel={currentStep === 2 ? "Close" : "Continue"}
      yaml={currentStep < 2 ? buildManifest(f) : undefined}
    >
      {currentStep === 0 && (
        <ServiceBasicsStep
          name={f.name}
          namespace={f.namespace}
          type={f.type}
          labels={f.labels}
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
        <ServicePortsStep
          ports={f.ports}
          selector={f.selector}
          serviceType={f.type}
          errors={errors}
          onChange={updateField}
        />
      )}

      {currentStep === 2 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/networking/services"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}
