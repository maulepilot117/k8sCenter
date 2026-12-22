import { useCallback, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { PolicyConfigStep } from "@/components/wizard/PolicyConfigStep.tsx";
import { PolicyTemplateStep } from "@/components/wizard/PolicyTemplateStep.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { getTemplate } from "@/lib/policy-templates.ts";
import type { EngineStatus } from "@/lib/policy-types.ts";
import { DNS_LABEL_REGEX } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";

export interface PolicyWizardForm {
  templateId: string;
  engine: "kyverno" | "gatekeeper" | "";
  name: string;
  action: string;
  targetKinds: string[];
  excludedNamespaces: string[];
  description: string;
  params: Record<string, unknown>;
}

const STEPS: WizardStep[] = [
  { label: "Template", sub: "Choose a policy type" },
  { label: "Configure", sub: "Engine and parameters" },
  { label: "Review", sub: "Preview and apply" },
];

function initialForm(): PolicyWizardForm {
  return {
    templateId: "",
    engine: "",
    name: "",
    action: "",
    targetKinds: [],
    excludedNamespaces: ["kube-system", "kube-public", "kube-node-lease"],
    description: "",
    params: {},
  };
}

export default function PolicyWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<PolicyWizardForm>(initialForm);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  const [engineStatus, setEngineStatus] = useState<EngineStatus | null>(null);

  const [statusError, setStatusError] = useState<string | null>(null);

  useDirtyGuard(dirty);

  useEffect(() => {
    apiGet<EngineStatus>("/v1/policies/status")
      .then((resp) => {
        const status = resp.data;
        setEngineStatus(status);
        if (status.detected === "kyverno" || status.detected === "gatekeeper") {
          const engine = status.detected;
          setForm((prev) => ({ ...prev, engine }));
        }
      })
      .catch((err) => {
        setStatusError(err instanceof Error ? err.message : "request failed");
      });
  }, []);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => {
      const f = { ...prev, [field]: value };

      if (field === "templateId") {
        const tmpl = getTemplate(value as string);
        if (tmpl) {
          f.name = f.name || tmpl.id;
          f.targetKinds = tmpl.targetKinds;
          f.description = tmpl.description;
          const defaults: Record<string, unknown> = {};
          for (const pf of tmpl.paramFields) {
            defaults[pf.key] = pf.defaultValue ?? "";
          }
          f.params = defaults;
          if (f.engine === "kyverno") {
            f.action = tmpl.defaultKyvernoAction;
          } else if (f.engine === "gatekeeper") {
            f.action = tmpl.defaultGatekeeperAction;
          }
        }
      }

      if (field === "engine") {
        const tmpl = getTemplate(f.templateId);
        if (tmpl) {
          if (value === "kyverno") {
            f.action = tmpl.defaultKyvernoAction;
          } else if (value === "gatekeeper") {
            f.action = tmpl.defaultGatekeeperAction;
          }
        }
      }

      return f;
    });
  }, []);

  const updateParam = useCallback((key: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({
      ...prev,
      params: { ...prev.params, [key]: value },
    }));
  }, []);

  const validateStep = (step: number): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (step === 0) {
      if (!f.templateId) {
        errs.templateId = "Select a policy template";
      }
    }

    if (step === 1) {
      if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
        errs.name =
          "Must be lowercase alphanumeric with hyphens, 1-63 characters";
      }
      if (!f.engine) {
        errs.engine = "Select a policy engine";
      }
      if (!f.action) {
        errs.action = "Select an action";
      }
      if (f.targetKinds.length === 0) {
        errs.targetKinds = "Select at least one target kind";
      }

      const blank = "Fill or remove every row";
      if (f.excludedNamespaces.some((ns) => !ns.trim())) {
        errs.excludedNamespaces = blank;
      }

      const tmpl = getTemplate(f.templateId);
      if (tmpl) {
        for (const pf of tmpl.paramFields) {
          const value = f.params[pf.key];
          if (Array.isArray(value) && value.some((v) => !String(v).trim())) {
            errs[`param.${pf.key}`] = blank;
          }
          if (pf.required && pf.type === "stringList") {
            const list = f.params[pf.key];
            if (
              !Array.isArray(list) ||
              list.length === 0 ||
              list.every((v) => !(v as string).trim())
            ) {
              errs[`param.${pf.key}`] = `${pf.label} is required`;
            }
          }
          if (pf.required && pf.type === "string") {
            const val = f.params[pf.key];
            if (!val || !(val as string).trim()) {
              errs[`param.${pf.key}`] = `${pf.label} is required`;
            }
          }
        }
      }
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = form;
    const payload: Record<string, unknown> = {
      templateId: f.templateId,
      engine: f.engine,
      name: f.name,
      action: f.action,
      targetKinds: f.targetKinds,
      description: f.description,
    };

    if (f.excludedNamespaces.length > 0) {
      payload.excludedNamespaces = f.excludedNamespaces;
    }

    if (Object.keys(f.params).length > 0) {
      payload.params = f.params;
    }

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/policy/preview",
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
      setCurrentStep((prev) => prev + 1);
    }
  };

  const goBack = () => {
    setCurrentStep((prev) => Math.max(0, prev - 1));
  };

  return (
    <WizardShell
      title="Create policy"
      subtitle="Admission policy"
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={async () => {
        if (currentStep === 2) {
          close();
        } else {
          await goNext();
        }
      }}
      nextLabel={currentStep === 2 ? "Close" : "Continue"}
    >
      {engineStatus && engineStatus.detected === "" ? (
        <div className="max-w-2xl space-y-3">
          <h2 className="m-0 text-sm font-medium text-text-primary">
            No policy engine detected
          </h2>
          <p className="text-sm text-text-muted">
            Creating a policy needs Kyverno or Gatekeeper in the cluster.
          </p>
          <div className="flex gap-4 text-sm">
            <a
              href="https://kyverno.io/docs/installation/"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-brand hover:underline"
            >
              Install Kyverno
            </a>
            <a
              href="https://open-policy-agent.github.io/gatekeeper/website/docs/install/"
              target="_blank"
              rel="noopener noreferrer"
              className="font-medium text-brand hover:underline"
            >
              Install Gatekeeper
            </a>
          </div>
        </div>
      ) : (
        <div className={currentStep === 2 ? "contents" : "max-w-2xl"}>
          {statusError && (
            <Alert className="mb-4">
              Could not check which policy engine is installed: {statusError}
            </Alert>
          )}
          {currentStep === 0 && (
            <PolicyTemplateStep
              selectedId={form.templateId}
              onSelect={(id) => updateField("templateId", id)}
            />
          )}

          {currentStep === 1 && (
            <PolicyConfigStep
              form={form}
              errors={errors}
              engineStatus={engineStatus}
              onUpdate={updateField}
              onUpdateParam={updateParam}
            />
          )}

          {currentStep === 2 && (
            <WizardReviewStep
              yaml={previewYaml}
              onYamlChange={setPreviewYaml}
              loading={previewLoading}
              error={previewError}
              listPath="/security/policies"
              onDirtyChange={setDirty}
            />
          )}
        </div>
      )}
    </WizardShell>
  );
}
