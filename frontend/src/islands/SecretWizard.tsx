import { useCallback, useRef, useState } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { keyValueError } from "@/components/wizard/ContainerForm.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { maskSecretYaml } from "@/lib/secret-yaml-mask.ts";
import { DNS_LABEL_REGEX, FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

type SecretType =
  | "Opaque"
  | "kubernetes.io/tls"
  | "kubernetes.io/basic-auth"
  | "kubernetes.io/dockerconfigjson";

interface KeyValuePair {
  key: string;
  value: string;
}

interface SecretFormState {
  name: string;
  namespace: string;
  type: SecretType;
  // Opaque: arbitrary key-value pairs
  opaqueEntries: KeyValuePair[];
  // TLS
  tlsCrt: string;
  tlsKey: string;
  // BasicAuth
  basicUsername: string;
  basicPassword: string;
  // DockerConfigJSON
  dockerRegistry: string;
  dockerUsername: string;
  dockerPassword: string;
  dockerEmail: string;
}

const SECRET_TYPES: { value: SecretType; label: string; desc: string }[] = [
  { value: "Opaque", label: "Opaque", desc: "Arbitrary key-value data" },
  {
    value: "kubernetes.io/tls",
    label: "TLS certificate",
    desc: "TLS certificate and private key",
  },
  {
    value: "kubernetes.io/dockerconfigjson",
    label: "Docker registry",
    desc: "Docker registry credentials",
  },
  {
    value: "kubernetes.io/basic-auth",
    label: "Basic auth",
    desc: "Username and password",
  },
];

const STEPS: WizardStep[] = [
  { label: "Configure", sub: "Type and data" },
  { label: "Review", sub: "Preview and apply" },
];

function initialState(): SecretFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    type: "Opaque",
    opaqueEntries: [{ key: "", value: "" }],
    tlsCrt: "",
    tlsKey: "",
    basicUsername: "",
    basicPassword: "",
    dockerRegistry: "",
    dockerUsername: "",
    dockerPassword: "",
    dockerEmail: "",
  };
}

function buildDockerConfigJSON(
  registry: string,
  username: string,
  password: string,
  email: string,
): string {
  const auth = btoa(`${username}:${password}`);
  const config = {
    auths: {
      [registry || "https://index.docker.io/v1/"]: {
        username,
        password,
        email,
        auth,
      },
    },
  };
  return JSON.stringify(config);
}

/**
 * CRITICAL: buildDataMap sends actual secret values to the preview endpoint
 * for YAML generation only. The apply step uses SSA with stripSensitiveDataFields
 * enforced server-side — secret data/stringData fields are never overwritten
 * with masked "****" values. This wizard creates NEW secrets only; it never
 * seeds the editor from an existing secret's masked GET response.
 */
function buildDataMap(f: SecretFormState): Record<string, string> {
  switch (f.type) {
    case "Opaque": {
      const data: Record<string, string> = {};
      for (const entry of f.opaqueEntries) {
        if (entry.key.trim()) {
          data[entry.key.trim()] = entry.value;
        }
      }
      return data;
    }
    case "kubernetes.io/tls":
      return { "tls.crt": f.tlsCrt, "tls.key": f.tlsKey };
    case "kubernetes.io/basic-auth":
      return { username: f.basicUsername, password: f.basicPassword };
    case "kubernetes.io/dockerconfigjson":
      return {
        ".dockerconfigjson": buildDockerConfigJSON(
          f.dockerRegistry,
          f.dockerUsername,
          f.dockerPassword,
          f.dockerEmail,
        ),
      };
    default:
      return {};
  }
}

function buildManifest(f: SecretFormState): string {
  const keyCount = (() => {
    switch (f.type) {
      case "Opaque":
        return f.opaqueEntries.filter((e) => e.key.trim()).length;
      case "kubernetes.io/tls":
        return 2;
      case "kubernetes.io/basic-auth":
        return 2;
      case "kubernetes.io/dockerconfigjson":
        return 1;
      default:
        return 0;
    }
  })();
  return `apiVersion: v1\nkind: Secret\nmetadata:\n  name: ${
    f.name || "<name>"
  }\n  namespace: ${f.namespace}\ntype: ${f.type}\ndata:\n  # ${keyCount} key${
    keyCount !== 1 ? "s" : ""
  } (base64-encoded by server)`;
}

export default function SecretWizard({ onClose }: { onClose?: () => void }) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<SecretFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);

  const [namespaceList] = useNamespaces();

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);
  const rowKeys = useRowKeys(form.opaqueEntries.length);

  useDirtyGuard(dirty);

  const updateField = useCallback((field: string, value: unknown) => {
    setDirty(true);
    setForm((prev) => ({ ...prev, [field]: value }));
  }, []);

  const updateOpaqueEntry = useCallback(
    (index: number, field: "key" | "value", value: string) => {
      setDirty(true);
      setForm((prev) => {
        const entries = [...prev.opaqueEntries];
        entries[index] = { ...entries[index], [field]: value };
        return { ...prev, opaqueEntries: entries };
      });
    },
    [],
  );

  const addOpaqueEntry = useCallback(() => {
    setDirty(true);
    setForm((prev) => ({
      ...prev,
      opaqueEntries: [...prev.opaqueEntries, { key: "", value: "" }],
    }));
  }, []);

  const removeOpaqueEntry = useCallback(
    (index: number) => {
      setDirty(true);
      rowKeys.removeAt(index);
      setForm((prev) => {
        const entries = prev.opaqueEntries.filter((_, i) => i !== index);
        return {
          ...prev,
          opaqueEntries:
            entries.length > 0 ? entries : [{ key: "", value: "" }],
        };
      });
    },
    [rowKeys],
  );

  const validateStep = (): boolean => {
    const f = form;
    const errs: Record<string, string> = {};

    if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
      errs.name =
        "Must be lowercase alphanumeric with hyphens, 1-63 characters";
    }
    if (!f.namespace) errs.namespace = "Required";

    switch (f.type) {
      case "Opaque": {
        const hasData = f.opaqueEntries.some((e) => e.key.trim() !== "");
        const rowError = keyValueError(f.opaqueEntries);
        if (!hasData) {
          errs.opaqueEntries = "At least one key-value pair is required";
        } else if (rowError) {
          errs.opaqueEntries = rowError;
        }
        break;
      }
      case "kubernetes.io/tls":
        if (!f.tlsCrt.trim()) errs.tlsCrt = "Certificate is required";
        if (!f.tlsKey.trim()) errs.tlsKey = "Private key is required";
        break;
      case "kubernetes.io/basic-auth":
        if (!f.basicUsername.trim()) {
          errs.basicUsername = "Username is required";
        }
        break;
      case "kubernetes.io/dockerconfigjson":
        if (!f.dockerUsername.trim()) {
          errs.dockerUsername = "Username is required";
        }
        if (!f.dockerPassword.trim()) {
          errs.dockerPassword = "Password is required";
        }
        break;
    }

    setErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const goNext = async () => {
    if (!validateStep()) return;
    setCurrentStep(1);
    await fetchPreview();
  };

  const goBack = () => {
    if (currentStep > 0) setCurrentStep(0);
  };

  const fetchPreview = async () => {
    const gen = ++previewGen.current;
    setPreviewLoading(true);
    setPreviewError(null);

    const f = form;
    const payload = {
      name: f.name,
      namespace: f.namespace,
      type: f.type,
      data: buildDataMap(f),
    };

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/secret/preview",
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

  const f = form;

  return (
    <WizardShell
      title="Create Secret"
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
          <path d="M8 11a3 3 0 1 0 6 0 3 3 0 0 0-6 0z" />
          <path d="M11 14v3M9 16h4" />
          <path d="M4 4h12v6a8 8 0 0 1-12 0V4z" />
        </svg>
      }
      steps={STEPS}
      current={currentStep}
      onStep={(i) => {
        if (i < currentStep) setCurrentStep(i);
      }}
      onCancel={close}
      onBack={goBack}
      onNext={currentStep === 0 ? goNext : close}
      nextLabel={currentStep === 0 ? "Continue" : "Close"}
      yaml={currentStep === 0 ? buildManifest(f) : undefined}
    >
      {currentStep === 0 && (
        <div className="max-w-2xl space-y-4">
          <Input
            label="Name"
            value={f.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="e.g. my-secret"
            error={errors.name}
            required
          />

          <Select
            label="Namespace"
            value={f.namespace}
            onChange={(e) => updateField("namespace", e.currentTarget.value)}
            options={namespaceList.map((ns) => ({ value: ns, label: ns }))}
            error={errors.namespace}
            required
          />

          <fieldset>
            <legend className="text-sm font-medium text-text-secondary">
              Type
            </legend>
            <div className="mt-2 space-y-2">
              {SECRET_TYPES.map((st) => (
                <label
                  key={st.value}
                  className={`flex cursor-pointer items-center gap-3 rounded-md border px-3 py-2 ${
                    f.type === st.value
                      ? "border-brand"
                      : "border-border-primary"
                  }`}
                >
                  <input
                    type="radio"
                    name="secretType"
                    value={st.value}
                    checked={f.type === st.value}
                    onChange={() => updateField("type", st.value)}
                    className="text-brand focus:ring-brand"
                  />
                  <span>
                    <span className="text-sm font-medium text-text-primary">
                      {st.label}
                    </span>
                    <span className="ml-2 text-xs text-text-muted">
                      {st.desc}
                    </span>
                  </span>
                </label>
              ))}
            </div>
          </fieldset>

          <div className="space-y-3 border-t border-border-primary pt-4">
            <h3 className="text-sm font-medium text-text-secondary">Data</h3>

            {f.type === "Opaque" && (
              <div className="space-y-2">
                {f.opaqueEntries.map((entry, i) => (
                  <div
                    key={rowKeys.keyAt(i)}
                    className="flex items-center gap-2"
                  >
                    <input
                      type="text"
                      value={entry.key}
                      onChange={(e) =>
                        updateOpaqueEntry(i, "key", e.currentTarget.value)
                      }
                      aria-label={`Key ${i + 1}`}
                      className={FORM_CONTROL_CLASS}
                      placeholder="Key"
                    />
                    <input
                      type="password"
                      value={entry.value}
                      onChange={(e) =>
                        updateOpaqueEntry(i, "value", e.currentTarget.value)
                      }
                      aria-label={`Value ${i + 1}`}
                      className={FORM_CONTROL_CLASS}
                      placeholder="Value"
                    />
                    <RemoveButton
                      onClick={() => removeOpaqueEntry(i)}
                      title="Remove entry"
                      className="p-2"
                    />
                  </div>
                ))}
                <AddButton onClick={addOpaqueEntry}>Add entry</AddButton>
                {errors.opaqueEntries && (
                  <p className="text-sm text-danger">{errors.opaqueEntries}</p>
                )}
              </div>
            )}

            {f.type === "kubernetes.io/tls" && (
              <div className="space-y-4">
                <div className="space-y-1">
                  <div className="flex items-baseline gap-0.5">
                    <label
                      htmlFor="secret-tlsCrt"
                      className="block text-sm font-medium text-text-secondary"
                    >
                      Certificate <span className="font-mono">tls.crt</span>
                    </label>
                    <span aria-hidden="true" className="text-sm text-danger">
                      *
                    </span>
                  </div>
                  <textarea
                    id="secret-tlsCrt"
                    value={f.tlsCrt}
                    onChange={(e) =>
                      updateField("tlsCrt", e.currentTarget.value)
                    }
                    aria-required="true"
                    className={`${FORM_CONTROL_CLASS} font-mono`}
                    rows={6}
                    placeholder="-----BEGIN CERTIFICATE-----&#10;..."
                  />
                  {errors.tlsCrt && (
                    <p className="text-sm text-danger">{errors.tlsCrt}</p>
                  )}
                </div>
                <div className="space-y-1">
                  <div className="flex items-baseline gap-0.5">
                    <label
                      htmlFor="secret-tlsKey"
                      className="block text-sm font-medium text-text-secondary"
                    >
                      Private key <span className="font-mono">tls.key</span>
                    </label>
                    <span aria-hidden="true" className="text-sm text-danger">
                      *
                    </span>
                  </div>
                  <textarea
                    id="secret-tlsKey"
                    value={f.tlsKey}
                    onChange={(e) =>
                      updateField("tlsKey", e.currentTarget.value)
                    }
                    aria-required="true"
                    className={`${FORM_CONTROL_CLASS} font-mono`}
                    rows={6}
                    placeholder="-----BEGIN PRIVATE KEY-----&#10;..."
                  />
                  {errors.tlsKey && (
                    <p className="text-sm text-danger">{errors.tlsKey}</p>
                  )}
                </div>
              </div>
            )}

            {f.type === "kubernetes.io/basic-auth" && (
              <div className="space-y-4">
                <Input
                  label="Username"
                  type="text"
                  value={f.basicUsername}
                  onChange={(e) =>
                    updateField("basicUsername", e.currentTarget.value)
                  }
                  placeholder="Username"
                  error={errors.basicUsername}
                  required
                />
                <Input
                  label="Password"
                  type="password"
                  value={f.basicPassword}
                  onChange={(e) =>
                    updateField("basicPassword", e.currentTarget.value)
                  }
                  placeholder="Password"
                />
              </div>
            )}

            {f.type === "kubernetes.io/dockerconfigjson" && (
              <div className="space-y-4">
                <Input
                  label="Registry URL"
                  type="text"
                  value={f.dockerRegistry}
                  onChange={(e) =>
                    updateField("dockerRegistry", e.currentTarget.value)
                  }
                  placeholder="https://index.docker.io/v1/"
                />
                <Input
                  label="Username"
                  type="text"
                  value={f.dockerUsername}
                  onChange={(e) =>
                    updateField("dockerUsername", e.currentTarget.value)
                  }
                  placeholder="Username"
                  error={errors.dockerUsername}
                  required
                />
                <Input
                  label="Password"
                  type="password"
                  value={f.dockerPassword}
                  onChange={(e) =>
                    updateField("dockerPassword", e.currentTarget.value)
                  }
                  placeholder="Password"
                  error={errors.dockerPassword}
                  required
                />
                <Input
                  label="Email"
                  type="email"
                  value={f.dockerEmail}
                  onChange={(e) =>
                    updateField("dockerEmail", e.currentTarget.value)
                  }
                  placeholder="user@example.com"
                />
              </div>
            )}
          </div>
        </div>
      )}

      {currentStep === 1 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/config/secrets"
          onDirtyChange={setDirty}
          maskValues={maskSecretYaml}
        />
      )}
    </WizardShell>
  );
}
