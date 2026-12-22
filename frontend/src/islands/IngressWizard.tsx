import { useCallback, useRef, useState } from "react";
import { stringify } from "yaml";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { DNS_LABEL_REGEX, MAX_PORT } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface IngressPathState {
  path: string;
  pathType: "Prefix" | "Exact" | "ImplementationSpecific";
  serviceName: string;
  servicePort: number;
}

interface IngressRuleState {
  host: string;
  paths: IngressPathState[];
}

interface IngressTLSState {
  hosts: string[];
  secretName: string;
}

interface IngressFormState {
  name: string;
  namespace: string;
  ingressClassName: string;
  rules: IngressRuleState[];
  enableTLS: boolean;
  tls: IngressTLSState[];
}

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Rules and TLS" },
  { label: "Review", sub: "Preview and apply" },
];

const PATH_TYPE_OPTIONS: Array<{ value: string; label: string }> = [
  { value: "Prefix", label: "Prefix" },
  { value: "Exact", label: "Exact" },
  { value: "ImplementationSpecific", label: "ImplementationSpecific" },
];

function newPath(): IngressPathState {
  return { path: "/", pathType: "Prefix", serviceName: "", servicePort: 80 };
}

function newRule(): IngressRuleState {
  return { host: "", paths: [newPath()] };
}

function initialState(): IngressFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    ingressClassName: "",
    rules: [newRule()],
    enableTLS: false,
    tls: [],
  };
}

/** Mirrors the backend's ToIngress, with placeholders for blank fields. */
function buildManifest(f: IngressFormState): string {
  return stringify({
    apiVersion: "networking.k8s.io/v1",
    kind: "Ingress",
    metadata: { name: f.name || "<name>", namespace: f.namespace },
    spec: {
      ingressClassName: f.ingressClassName || undefined,
      rules: f.rules.map((r) => ({
        host: r.host || undefined,
        http: {
          paths: r.paths.map((p) => ({
            path: p.path,
            pathType: p.pathType,
            backend: {
              service: {
                name: p.serviceName || "<service>",
                port: { number: p.servicePort },
              },
            },
          })),
        },
      })),
      tls:
        f.enableTLS && f.tls.length > 0
          ? f.tls.map((t) => ({
              hosts: t.hosts,
              secretName: t.secretName || "<tls-secret>",
            }))
          : undefined,
    },
  });
}

export default function IngressWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<IngressFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const formRef = useLatest(form);

  const [namespaceList] = useNamespaces();
  useDirtyGuard(dirty);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const updateRule = useCallback(
    (ruleIdx: number, field: string, value: unknown) => {
      setDirty(true);
      setForm((prev) => {
        const rules = [...prev.rules];
        rules[ruleIdx] = { ...rules[ruleIdx], [field]: value };
        return { ...prev, rules };
      });
    },
    [],
  );

  const updatePath = useCallback(
    (ruleIdx: number, pathIdx: number, field: string, value: unknown) => {
      setDirty(true);
      setForm((prev) => {
        const rules = [...prev.rules];
        const paths = [...rules[ruleIdx].paths];
        paths[pathIdx] = { ...paths[pathIdx], [field]: value };
        rules[ruleIdx] = { ...rules[ruleIdx], paths };
        return { ...prev, rules };
      });
    },
    [],
  );

  const addRule = useCallback(() => {
    setDirty(true);
    setForm((prev) => ({ ...prev, rules: [...prev.rules, newRule()] }));
  }, []);

  const removeRule = useCallback((ruleIdx: number) => {
    setDirty(true);
    setForm((prev) => {
      const rules = prev.rules.filter((_, i) => i !== ruleIdx);
      return { ...prev, rules: rules.length > 0 ? rules : [newRule()] };
    });
  }, []);

  const addPath = useCallback((ruleIdx: number) => {
    setDirty(true);
    setForm((prev) => {
      const rules = [...prev.rules];
      rules[ruleIdx] = {
        ...rules[ruleIdx],
        paths: [...rules[ruleIdx].paths, newPath()],
      };
      return { ...prev, rules };
    });
  }, []);

  const removePath = useCallback((ruleIdx: number, pathIdx: number) => {
    setDirty(true);
    setForm((prev) => {
      const rules = [...prev.rules];
      const paths = rules[ruleIdx].paths.filter((_, i) => i !== pathIdx);
      rules[ruleIdx] = {
        ...rules[ruleIdx],
        paths: paths.length > 0 ? paths : [newPath()],
      };
      return { ...prev, rules };
    });
  }, []);

  const validateStep = (step: number): boolean => {
    const f = formRef.current;
    const errs: Record<string, string> = {};

    if (step === 0) {
      if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
        errs.name =
          "Must be lowercase alphanumeric with hyphens, 1-63 characters";
      }
      if (!f.namespace) errs.namespace = "Required";

      if (f.rules.length === 0) {
        errs.rules = "At least one rule is required";
      }

      f.rules.forEach((rule, i) => {
        if (rule.paths.length === 0) {
          errs[`rules[${i}].paths`] = "At least one path is required";
        }
        rule.paths.forEach((p, j) => {
          if (!p.path.startsWith("/")) {
            errs[`rules[${i}].paths[${j}].path`] = "Must start with /";
          }
          if (!p.serviceName) {
            errs[`rules[${i}].paths[${j}].serviceName`] = "Required";
          } else if (!DNS_LABEL_REGEX.test(p.serviceName)) {
            errs[`rules[${i}].paths[${j}].serviceName`] =
              "Must be a valid DNS label";
          }
          if (p.servicePort < 1 || p.servicePort > MAX_PORT) {
            errs[`rules[${i}].paths[${j}].servicePort`] =
              `Must be 1-${MAX_PORT}`;
          }
        });
      });

      if (f.enableTLS) {
        f.tls.forEach((t, i) => {
          if (t.hosts.length === 0) {
            errs[`tls[${i}].hosts`] = "At least one host is required";
          }
          if (!t.secretName) {
            errs[`tls[${i}].secretName`] = "Required";
          } else if (!DNS_LABEL_REGEX.test(t.secretName)) {
            errs[`tls[${i}].secretName`] = "Must be a valid DNS label";
          }
        });
      }
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = formRef.current;

    const payload: Record<string, unknown> = {
      name: f.name,
      namespace: f.namespace,
      rules: f.rules.map((r) => ({
        host: r.host || undefined,
        paths: r.paths.map((p) => ({
          path: p.path,
          pathType: p.pathType,
          serviceName: p.serviceName,
          servicePort: p.servicePort,
        })),
      })),
    };

    if (f.ingressClassName) {
      payload.ingressClassName = f.ingressClassName;
    }

    if (f.enableTLS && f.tls.length > 0) {
      payload.tls = f.tls.map((t) => ({
        hosts: t.hosts,
        secretName: t.secretName,
      }));
    }

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/ingress/preview",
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

    if (currentStep === 0) {
      setCurrentStep(1);
      await fetchPreview();
    } else {
      setCurrentStep((prev) => prev + 1);
    }
  };

  const goBack = () => {
    if (currentStep > 0) {
      setCurrentStep((prev) => prev - 1);
    }
  };

  // Sync TLS hosts from rules when TLS is toggled on
  const toggleTLS = useCallback((enabled: boolean) => {
    setDirty(true);
    setForm((prev) => {
      if (!enabled) return { ...prev, enableTLS: false, tls: [] };
      const hosts = prev.rules.map((r) => r.host).filter((h) => h !== "");
      return {
        ...prev,
        enableTLS: true,
        tls: [{ hosts: [...new Set(hosts)], secretName: "" }],
      };
    });
  }, []);

  const f = form;

  return (
    <WizardShell
      title="Create Ingress"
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
          <path d="M3 10h14M10 3l7 7-7 7" />
        </svg>
      }
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={goNext}
      nextLabel={currentStep === 0 ? "Continue" : "Close"}
      yaml={currentStep === 0 ? buildManifest(f) : undefined}
    >
      {currentStep === 0 && (
        <ConfigureStep
          form={f}
          namespaces={namespaceList}
          errors={errors}
          onFieldChange={updateField}
          onRuleChange={updateRule}
          onPathChange={updatePath}
          onAddRule={addRule}
          onRemoveRule={removeRule}
          onAddPath={addPath}
          onRemovePath={removePath}
          onToggleTLS={toggleTLS}
        />
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/networking/ingresses"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}

// --- Configure Step ---

interface ConfigureStepProps {
  form: IngressFormState;
  namespaces: string[];
  errors: Record<string, string>;
  onFieldChange: (field: string, value: unknown) => void;
  onRuleChange: (ruleIdx: number, field: string, value: unknown) => void;
  onPathChange: (
    ruleIdx: number,
    pathIdx: number,
    field: string,
    value: unknown,
  ) => void;
  onAddRule: () => void;
  onRemoveRule: (ruleIdx: number) => void;
  onAddPath: (ruleIdx: number) => void;
  onRemovePath: (ruleIdx: number, pathIdx: number) => void;
  onToggleTLS: (enabled: boolean) => void;
}

function ConfigureStep({
  form,
  namespaces,
  errors,
  onFieldChange,
  onRuleChange,
  onPathChange,
  onAddRule,
  onRemoveRule,
  onAddPath,
  onRemovePath,
  onToggleTLS,
}: ConfigureStepProps) {
  const ruleKeys = useRowKeys(form.rules.length);
  const tlsKeys = useRowKeys(form.tls.length);
  // The hosts field is parsed into a list, so keep what was typed (a trailing
  // comma, a space) until the entry is rebuilt by toggling TLS.
  const [tlsHostsText, setTlsHostsText] = useState<string | null>(null);
  return (
    <div className="flex flex-col gap-6">
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="ingress-name"
          label="Name"
          required
          value={form.name}
          onChange={(e) => onFieldChange("name", e.currentTarget.value)}
          placeholder="my-ingress"
          error={errors.name}
        />
        <Select
          id="ingress-namespace"
          label="Namespace"
          required
          value={form.namespace}
          onChange={(e) => onFieldChange("namespace", e.currentTarget.value)}
          options={namespaces.map((ns) => ({ value: ns, label: ns }))}
          error={errors.namespace}
        />
        <div className="col-span-2">
          <Input
            id="ingress-class"
            label="Ingress class"
            value={form.ingressClassName}
            onChange={(e) =>
              onFieldChange("ingressClassName", e.currentTarget.value)
            }
            placeholder="nginx (optional)"
          />
        </div>
      </div>

      <div className="flex flex-col gap-3">
        <h2 className="m-0 text-sm font-medium text-text-primary">Rules</h2>
        {errors.rules && <p className="text-sm text-danger">{errors.rules}</p>}
        {form.rules.map((rule, ruleIdx) => (
          <RuleCard
            key={ruleKeys.keyAt(ruleIdx)}
            rule={rule}
            ruleIdx={ruleIdx}
            canRemove={form.rules.length > 1}
            errors={errors}
            onRuleChange={onRuleChange}
            onPathChange={onPathChange}
            onAddPath={onAddPath}
            onRemovePath={onRemovePath}
            onRemove={() => {
              ruleKeys.removeAt(ruleIdx);
              onRemoveRule(ruleIdx);
            }}
          />
        ))}
        <div>
          <AddButton onClick={onAddRule}>Add rule</AddButton>
        </div>
      </div>

      <div className="flex flex-col gap-3 border-t border-border-subtle pt-4">
        <label className="flex items-center gap-2 text-sm font-medium text-text-secondary">
          <input
            type="checkbox"
            checked={form.enableTLS}
            onChange={(e) => {
              setTlsHostsText(null);
              onToggleTLS(e.currentTarget.checked);
            }}
            className="h-4 w-4 accent-brand"
          />
          Enable TLS
        </label>

        {form.enableTLS &&
          form.tls.map((tlsEntry, tlsIdx) => (
            <div key={tlsKeys.keyAt(tlsIdx)} className="flex flex-col gap-3">
              <Input
                id={`ingress-tls-hosts-${tlsIdx}`}
                label="TLS hosts"
                description="Copied from the rule hosts when TLS is turned on. Separate with commas."
                value={tlsHostsText ?? tlsEntry.hosts.join(",")}
                onChange={(e) => {
                  const val = e.currentTarget.value;
                  setTlsHostsText(val);
                  const hosts = val
                    .split(",")
                    .map((h) => h.trim())
                    .filter((h) => h !== "");
                  const tls = [...form.tls];
                  tls[tlsIdx] = { ...tls[tlsIdx], hosts };
                  onFieldChange("tls", tls);
                }}
                placeholder="example.com, api.example.com"
                error={errors[`tls[${tlsIdx}].hosts`]}
              />
              <Input
                id={`ingress-tls-secret-${tlsIdx}`}
                label="Secret name"
                required
                value={tlsEntry.secretName}
                onChange={(e) => {
                  const tls = [...form.tls];
                  tls[tlsIdx] = {
                    ...tls[tlsIdx],
                    secretName: e.currentTarget.value,
                  };
                  onFieldChange("tls", tls);
                }}
                placeholder="tls-secret"
                error={errors[`tls[${tlsIdx}].secretName`]}
              />
            </div>
          ))}
      </div>
    </div>
  );
}

interface RuleCardProps {
  rule: IngressRuleState;
  ruleIdx: number;
  canRemove: boolean;
  errors: Record<string, string>;
  onRuleChange: (ruleIdx: number, field: string, value: unknown) => void;
  onPathChange: (
    ruleIdx: number,
    pathIdx: number,
    field: string,
    value: unknown,
  ) => void;
  onAddPath: (ruleIdx: number) => void;
  onRemovePath: (ruleIdx: number, pathIdx: number) => void;
  onRemove: () => void;
}

function RuleCard({
  rule,
  ruleIdx,
  canRemove,
  errors,
  onRuleChange,
  onPathChange,
  onAddPath,
  onRemovePath,
  onRemove,
}: RuleCardProps) {
  const pathKeys = useRowKeys(rule.paths.length);
  return (
    <div className="flex flex-col gap-3 rounded-md border border-border-subtle p-3">
      <div className="flex items-center justify-between">
        <h3 className="m-0 text-sm font-medium text-text-secondary">
          Rule {ruleIdx + 1}
        </h3>
        {canRemove && (
          <RemoveButton
            onClick={onRemove}
            title={`Remove rule ${ruleIdx + 1}`}
          />
        )}
      </div>

      <Input
        id={`ingress-host-${ruleIdx}`}
        label="Host"
        description="Leave empty to match any host."
        value={rule.host}
        onChange={(e) => onRuleChange(ruleIdx, "host", e.currentTarget.value)}
        placeholder="example.com"
      />

      {rule.paths.map((p, pathIdx) => {
        const id = `ingress-${ruleIdx}-${pathIdx}`;
        const error = (field: string) =>
          errors[`rules[${ruleIdx}].paths[${pathIdx}].${field}`];
        return (
          <div
            key={pathKeys.keyAt(pathIdx)}
            className="flex flex-col gap-2 border-t border-border-subtle pt-3"
          >
            <div className="flex items-center justify-between">
              <span className="text-xs text-text-muted">
                Path {pathIdx + 1}
              </span>
              {rule.paths.length > 1 && (
                <RemoveButton
                  title={`Remove path ${pathIdx + 1} of rule ${ruleIdx + 1}`}
                  onClick={() => {
                    pathKeys.removeAt(pathIdx);
                    onRemovePath(ruleIdx, pathIdx);
                  }}
                />
              )}
            </div>
            <div className="grid grid-cols-2 gap-2">
              <Input
                id={`${id}-path`}
                label="Path"
                value={p.path}
                title={p.path}
                onChange={(e) =>
                  onPathChange(ruleIdx, pathIdx, "path", e.currentTarget.value)
                }
                placeholder="/"
                error={error("path")}
              />
              <Select
                id={`${id}-type`}
                label="Path type"
                value={p.pathType}
                onChange={(e) =>
                  onPathChange(
                    ruleIdx,
                    pathIdx,
                    "pathType",
                    e.currentTarget.value,
                  )
                }
                options={PATH_TYPE_OPTIONS}
              />
            </div>
            <div className="grid grid-cols-[minmax(0,1fr)_7rem] gap-2">
              <Input
                id={`${id}-service`}
                label="Service name"
                value={p.serviceName}
                title={p.serviceName}
                onChange={(e) =>
                  onPathChange(
                    ruleIdx,
                    pathIdx,
                    "serviceName",
                    e.currentTarget.value,
                  )
                }
                placeholder="my-service"
                error={error("serviceName")}
              />
              <Input
                id={`${id}-port`}
                label="Port"
                type="number"
                value={p.servicePort}
                onChange={(e) =>
                  onPathChange(
                    ruleIdx,
                    pathIdx,
                    "servicePort",
                    parseInt(e.currentTarget.value, 10) || 0,
                  )
                }
                min={1}
                max={65535}
                error={error("servicePort")}
              />
            </div>
          </div>
        );
      })}
      <div>
        <AddButton onClick={() => onAddPath(ruleIdx)}>Add path</AddButton>
      </div>
    </div>
  );
}
