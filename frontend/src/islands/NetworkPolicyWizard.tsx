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
import type { LabelEntry } from "@/lib/wizard-types.ts";
import { WizardReviewStep } from "@/src/components/wizard/WizardReviewStep.tsx";
import WizardShell, { type WizardStep } from "@/src/islands/WizardShell.tsx";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface NPPortState {
  port: number;
  protocol: "TCP" | "UDP" | "SCTP";
}

interface NPPeerState {
  type: "podSelector" | "namespaceSelector" | "ipBlock";
  labels: LabelEntry[];
  cidr: string;
  except: string[];
}

interface NPRuleState {
  peers: NPPeerState[];
  ports: NPPortState[];
}

interface NetworkPolicyFormState {
  name: string;
  namespace: string;
  podSelectorLabels: LabelEntry[];
  policyTypes: string[];
  ingressRules: NPRuleState[];
  egressRules: NPRuleState[];
}

const STEPS: WizardStep[] = [
  { label: "Basics", sub: "Name and policy types" },
  { label: "Rules", sub: "Ingress and egress peers" },
  { label: "Review", sub: "Preview and apply" },
];

const PROTOCOL_OPTIONS = ["TCP", "UDP", "SCTP"] as const;
const PEER_TYPE_OPTIONS = [
  { value: "podSelector", label: "Pod selector" },
  { value: "namespaceSelector", label: "Namespace selector" },
  { value: "ipBlock", label: "IP block (CIDR)" },
];

function newLabelEntry(): LabelEntry {
  return { key: "", value: "" };
}

function newPort(): NPPortState {
  return { port: 0, protocol: "TCP" };
}

function newPeer(): NPPeerState {
  return {
    type: "podSelector",
    labels: [newLabelEntry()],
    cidr: "",
    except: [],
  };
}

function newRule(): NPRuleState {
  return { peers: [], ports: [] };
}

function initialState(): NetworkPolicyFormState {
  return {
    name: "",
    namespace: DEFAULT_NAMESPACE,
    podSelectorLabels: [],
    policyTypes: ["Ingress"],
    ingressRules: [],
    egressRules: [],
  };
}

function buildPeer(peer: NPPeerState): Record<string, unknown> {
  if (peer.type === "ipBlock") {
    return {
      ipBlock: {
        cidr: peer.cidr,
        except: peer.except.filter((e) => e.trim() !== ""),
      },
    };
  }
  const labels = Object.fromEntries(
    peer.labels.filter((l) => l.key.trim() !== "").map((l) => [l.key, l.value]),
  );
  return peer.type === "podSelector"
    ? { podSelector: labels }
    : { namespaceSelector: labels };
}

/** Why a set of label rows cannot be sent as typed, or null. */
function labelRowsError(rows: LabelEntry[]): string | null {
  if (rows.some((l) => !l.key.trim() && l.value.trim())) {
    return "Every value needs a key. Enter the key or remove the row.";
  }
  const keys = rows.map((l) => l.key.trim()).filter(Boolean);
  return new Set(keys).size === keys.length
    ? null
    : "Each label key can appear only once.";
}

function labelMap(rows: LabelEntry[]): Record<string, string> {
  return Object.fromEntries(
    rows.filter((l) => l.key.trim() !== "").map((l) => [l.key, l.value]),
  );
}

function buildPorts(rule: NPRuleState) {
  return rule.ports
    .filter((p) => p.port > 0)
    .map((p) => ({ port: p.port, protocol: p.protocol }));
}

// A direction that is switched off sends no rules: its rows are hidden and
// unchecked, so they must not reach the manifest.
function buildPayload(f: NetworkPolicyFormState) {
  return {
    name: f.name,
    namespace: f.namespace,
    podSelector: labelMap(f.podSelectorLabels),
    policyTypes: f.policyTypes,
    ingress: (f.policyTypes.includes("Ingress") ? f.ingressRules : []).map(
      (rule) => ({
        from: rule.peers.map(buildPeer),
        ports: buildPorts(rule),
      }),
    ),
    egress: (f.policyTypes.includes("Egress") ? f.egressRules : []).map(
      (rule) => ({ to: rule.peers.map(buildPeer), ports: buildPorts(rule) }),
    ),
  };
}

/** Mirrors the backend's ToNetworkPolicy for the live pane. */
function buildManifest(f: NetworkPolicyFormState): string {
  const p = buildPayload(f);
  const selector = (labels: object) =>
    Object.keys(labels).length > 0 ? { matchLabels: labels } : {};
  const peer = (input: Record<string, unknown>) => {
    if (input.podSelector) {
      return { podSelector: selector(input.podSelector as object) };
    }
    if (input.namespaceSelector) {
      return { namespaceSelector: selector(input.namespaceSelector as object) };
    }
    const ip = input.ipBlock as { cidr: string; except: string[] };
    return {
      ipBlock: {
        cidr: ip.cidr,
        except: ip.except.length > 0 ? ip.except : undefined,
      },
    };
  };
  const list = <T,>(items: T[]) => (items.length > 0 ? items : undefined);
  return stringify({
    apiVersion: "networking.k8s.io/v1",
    kind: "NetworkPolicy",
    metadata: { name: p.name || "<name>", namespace: p.namespace },
    spec: {
      podSelector: selector(p.podSelector),
      policyTypes: p.policyTypes,
      ingress: list(
        p.ingress.map((r) => ({
          from: list(r.from.map(peer)),
          ports: list(r.ports),
        })),
      ),
      egress: list(
        p.egress.map((r) => ({
          to: list(r.to.map(peer)),
          ports: list(r.ports),
        })),
      ),
    },
  });
}

export default function NetworkPolicyWizard({
  onClose,
}: {
  onClose?: () => void;
}) {
  const close = onClose ?? (() => globalThis.history.back());
  const [currentStep, setCurrentStep] = useState(0);
  const [form, setForm] = useState<NetworkPolicyFormState>(initialState);
  useAdoptSelectedNamespace((namespace) =>
    setForm((prev) => ({ ...prev, namespace })),
  );
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [dirty, setDirty] = useState(false);
  const formRef = useLatest(form);
  const stepRef = useLatest(currentStep);

  const [namespaces] = useNamespaces();
  useDirtyGuard(dirty);

  const [previewYaml, setPreviewYaml] = useState("");
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const previewGen = useRef(0);

  const podLabelKeys = useRowKeys(form.podSelectorLabels.length);
  const ingressKeys = useRowKeys(form.ingressRules.length);
  const egressKeys = useRowKeys(form.egressRules.length);
  const ruleKeys = { ingressRules: ingressKeys, egressRules: egressKeys };

  const updateForm = useCallback(
    (updater: (prev: NetworkPolicyFormState) => NetworkPolicyFormState) => {
      setDirty(true);
      setForm(updater);
    },
    [],
  );

  const updateField = (field: string, value: unknown) => {
    updateForm((prev) => ({ ...prev, [field]: value }));
  };

  // Pod selector label helpers
  const addPodSelectorLabel = () => {
    updateForm((prev) => ({
      ...prev,
      podSelectorLabels: [...prev.podSelectorLabels, newLabelEntry()],
    }));
  };

  const removePodSelectorLabel = (idx: number) => {
    podLabelKeys.removeAt(idx);
    updateForm((prev) => ({
      ...prev,
      podSelectorLabels: prev.podSelectorLabels.filter((_, i) => i !== idx),
    }));
  };

  const updatePodSelectorLabel = (
    idx: number,
    field: "key" | "value",
    value: string,
  ) => {
    updateForm((prev) => {
      const labels = [...prev.podSelectorLabels];
      labels[idx] = { ...labels[idx], [field]: value };
      return { ...prev, podSelectorLabels: labels };
    });
  };

  // Policy type toggle
  const togglePolicyType = (type: string, checked: boolean) => {
    updateForm((prev) => ({
      ...prev,
      policyTypes: checked
        ? [...prev.policyTypes, type]
        : prev.policyTypes.filter((t) => t !== type),
    }));
  };

  // Rule helpers (parameterized by rule type)
  const addRule = (ruleType: "ingressRules" | "egressRules") => {
    updateForm((prev) => ({
      ...prev,
      [ruleType]: [...prev[ruleType], newRule()],
    }));
  };

  const removeRule = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
  ) => {
    ruleKeys[ruleType].removeAt(ruleIdx);
    updateForm((prev) => ({
      ...prev,
      [ruleType]: prev[ruleType].filter((_, i) => i !== ruleIdx),
    }));
  };

  // Generic rule update helper
  const updateRuleArray = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
    updater: (rule: NPRuleState) => NPRuleState,
  ) => {
    updateForm((prev) => {
      const rules = [...prev[ruleType]];
      rules[ruleIdx] = updater(rules[ruleIdx]);
      return { ...prev, [ruleType]: rules };
    });
  };

  // Peer helpers
  const addPeer = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
  ) => {
    updateRuleArray(ruleType, ruleIdx, (rule) => ({
      ...rule,
      peers: [...rule.peers, newPeer()],
    }));
  };

  const updatePeer = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
    peerIdx: number,
    updater: (peer: NPPeerState) => NPPeerState,
  ) => {
    updateRuleArray(ruleType, ruleIdx, (rule) => {
      const peers = [...rule.peers];
      peers[peerIdx] = updater(peers[peerIdx]);
      return { ...rule, peers };
    });
  };

  const removePeer = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
    peerIdx: number,
  ) => {
    updateRuleArray(ruleType, ruleIdx, (rule) => ({
      ...rule,
      peers: rule.peers.filter((_, i) => i !== peerIdx),
    }));
  };

  // Port helpers
  const addPort = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
  ) => {
    updateRuleArray(ruleType, ruleIdx, (rule) => ({
      ...rule,
      ports: [...rule.ports, newPort()],
    }));
  };

  const removePort = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
    portIdx: number,
  ) => {
    updateRuleArray(ruleType, ruleIdx, (rule) => ({
      ...rule,
      ports: rule.ports.filter((_, i) => i !== portIdx),
    }));
  };

  const updatePort = (
    ruleType: "ingressRules" | "egressRules",
    ruleIdx: number,
    portIdx: number,
    field: keyof NPPortState,
    value: unknown,
  ) => {
    updateRuleArray(ruleType, ruleIdx, (rule) => {
      const ports = [...rule.ports];
      ports[portIdx] = { ...ports[portIdx], [field]: value };
      return { ...rule, ports };
    });
  };

  const validateStep = (step: number): boolean => {
    const f = formRef.current;
    const errs: Record<string, string> = {};

    if (step === 0) {
      if (!f.name || !DNS_LABEL_REGEX.test(f.name)) {
        errs.name =
          "Must be lowercase alphanumeric with hyphens, 1-63 characters";
      }
      if (!f.namespace) errs.namespace = "Required";
      if (f.policyTypes.length === 0) {
        errs.policyTypes = "At least one policy type is required";
      }
      const selectorError = labelRowsError(f.podSelectorLabels);
      if (selectorError) errs.podSelector = selectorError;
    }

    if (step === 1) {
      const CIDR_REGEX = /^(\d{1,3}\.){3}\d{1,3}\/\d{1,2}$/;

      const validateRules = (
        rules: NPRuleState[],
        direction: "ingress" | "egress",
      ) => {
        rules.forEach((rule, ruleIdx) => {
          rule.ports.forEach((p, portIdx) => {
            const key = `${direction}[${ruleIdx}].ports[${portIdx}].port`;
            // A blank port row is filtered from the payload, which would
            // leave the rule open on every port.
            if (p.port === 0) {
              errs[key] = "Enter a port or remove the row";
            } else if (p.port < 1 || p.port > MAX_PORT) {
              errs[key] = `Must be 1-${MAX_PORT}`;
            }
          });
          // CRITICAL: reject half-filled peer rows per NetworkPolicy peer invariant
          rule.peers.forEach((peer, peerIdx) => {
            if (
              peer.type === "ipBlock" &&
              (!peer.cidr || !CIDR_REGEX.test(peer.cidr))
            ) {
              errs[`${direction}[${ruleIdx}].peers[${peerIdx}].cidr`] =
                "Must be a valid CIDR (e.g. 10.0.0.0/8)";
            }
            peer.except.forEach((exc, excIdx) => {
              if (!CIDR_REGEX.test(exc)) {
                errs[
                  `${direction}[${ruleIdx}].peers[${peerIdx}].except[${excIdx}]`
                ] = exc
                  ? "Must be a valid CIDR"
                  : "Enter a CIDR or remove the row";
              }
            });
            // FINDING #20: a podSelector/namespaceSelector with no non-empty
            // label key silently becomes {podSelector:{}} — a match-ALL selector
            // that widens the policy. Require at least one non-blank key.
            if (
              peer.type === "podSelector" ||
              peer.type === "namespaceSelector"
            ) {
              const hasKey = peer.labels.some((l) => l.key.trim() !== "");
              if (!hasKey) {
                const selectorKind =
                  peer.type === "podSelector"
                    ? "Pod selector"
                    : "Namespace selector";
                errs[`${direction}[${ruleIdx}].peers[${peerIdx}].labels`] =
                  `${selectorKind} peer must have at least one label key, because an empty selector matches everything. Add a label or use an IP block.`;
              } else {
                const rowsError = labelRowsError(peer.labels);
                if (rowsError) {
                  errs[`${direction}[${ruleIdx}].peers[${peerIdx}].labels`] =
                    rowsError;
                }
              }
            }
          });
        });
      };

      if (f.policyTypes.includes("Ingress")) {
        validateRules(f.ingressRules, "ingress");
      }

      if (f.policyTypes.includes("Egress")) {
        validateRules(f.egressRules, "egress");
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

    const payload = buildPayload(f);

    try {
      const resp = await apiPost<{ yaml: string }>(
        "/v1/wizards/networkpolicy/preview",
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
    const step = stepRef.current;
    if (!validateStep(step)) return;

    if (step === 1) {
      setCurrentStep(2);
      await fetchPreview();
    } else {
      setCurrentStep(step + 1);
    }
  };

  const goBack = () => {
    setCurrentStep((step) => (step > 0 ? step - 1 : step));
  };

  const f = form;

  return (
    <WizardShell
      title="Create NetworkPolicy"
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
          <rect x="2" y="2" width="7" height="7" rx="1.5" />
          <rect x="11" y="2" width="7" height="7" rx="1.5" />
          <rect x="2" y="11" width="7" height="7" rx="1.5" />
          <rect x="11" y="11" width="7" height="7" rx="1.5" />
          <path d="M9 5.5h2M5.5 9v2M14.5 9v2M9 14.5h2" />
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
      nextLabel={currentStep === 2 ? "Close" : "Continue"}
      yaml={currentStep < 2 ? buildManifest(f) : undefined}
    >
      {/* Step 0: Basics */}
      {currentStep === 0 && (
        <div className="flex flex-col gap-4">
          <Input
            id="netpol-name"
            label="Name"
            required
            value={f.name}
            onChange={(e) => updateField("name", e.currentTarget.value)}
            placeholder="my-network-policy"
            error={errors.name}
          />
          <Select
            id="netpol-namespace"
            label="Namespace"
            required
            value={f.namespace}
            onChange={(e) => updateField("namespace", e.currentTarget.value)}
            options={namespaces.map((ns) => ({ value: ns, label: ns }))}
            error={errors.namespace}
          />

          <fieldset className="flex flex-col gap-2">
            <legend className="mb-1 text-sm font-medium text-text-secondary">
              Pod selector
            </legend>
            {!f.podSelectorLabels.some((l) => l.key.trim()) && (
              <p className="text-xs text-text-muted">
                No labels, so the policy applies to every pod in {f.namespace}.
              </p>
            )}
            {f.podSelectorLabels.map((label, idx) => (
              <div
                key={podLabelKeys.keyAt(idx)}
                className="flex items-center gap-2"
              >
                <div className="min-w-0 flex-1">
                  <Input
                    aria-label={`Pod selector key ${idx + 1}`}
                    value={label.key}
                    title={label.key}
                    onChange={(e) =>
                      updatePodSelectorLabel(idx, "key", e.currentTarget.value)
                    }
                    placeholder="key"
                  />
                </div>
                <span className="text-xs text-text-muted">=</span>
                <div className="min-w-0 flex-1">
                  <Input
                    aria-label={`Pod selector value ${idx + 1}`}
                    value={label.value}
                    title={label.value}
                    onChange={(e) =>
                      updatePodSelectorLabel(
                        idx,
                        "value",
                        e.currentTarget.value,
                      )
                    }
                    placeholder="value"
                  />
                </div>
                <RemoveButton
                  onClick={() => removePodSelectorLabel(idx)}
                  title={`Remove pod selector label ${idx + 1}`}
                />
              </div>
            ))}
            {errors.podSelector && (
              <p className="text-sm text-danger">{errors.podSelector}</p>
            )}
            <div>
              <AddButton onClick={addPodSelectorLabel}>Add label</AddButton>
            </div>
          </fieldset>

          <fieldset>
            <legend className="mb-2 text-sm font-medium text-text-secondary">
              Policy types
            </legend>
            <div className="flex gap-6">
              {["Ingress", "Egress"].map((type) => (
                <label
                  key={type}
                  className="flex items-center gap-2 text-sm text-text-secondary"
                >
                  <input
                    type="checkbox"
                    checked={f.policyTypes.includes(type)}
                    onChange={(e) =>
                      togglePolicyType(type, e.currentTarget.checked)
                    }
                    className="h-4 w-4 accent-brand"
                  />
                  {type}
                </label>
              ))}
            </div>
            {errors.policyTypes && (
              <p className="mt-2 text-sm text-danger">{errors.policyTypes}</p>
            )}
          </fieldset>
        </div>
      )}

      {/* Step 1: Rules */}
      {currentStep === 1 && (
        <div className="flex flex-col gap-6">
          {f.policyTypes.includes("Ingress") && (
            <div className="flex flex-col gap-3">
              <h2 className="m-0 text-sm font-medium text-text-primary">
                Ingress rules
              </h2>
              {f.ingressRules.length === 0 && (
                <p className="text-xs text-text-muted">
                  No rules, so this policy allows no incoming traffic to the
                  selected pods. Other policies can still allow it.
                </p>
              )}
              {f.ingressRules.map((rule, ruleIdx) => (
                <RuleEditor
                  key={ingressKeys.keyAt(ruleIdx)}
                  ruleIdx={ruleIdx}
                  rule={rule}
                  direction="Ingress"
                  errors={errors}
                  errorPrefix={`ingress[${ruleIdx}]`}
                  onRemove={() => removeRule("ingressRules", ruleIdx)}
                  onAddPeer={() => addPeer("ingressRules", ruleIdx)}
                  onRemovePeer={(peerIdx) =>
                    removePeer("ingressRules", ruleIdx, peerIdx)
                  }
                  onUpdatePeer={(peerIdx, updater) =>
                    updatePeer("ingressRules", ruleIdx, peerIdx, updater)
                  }
                  onAddPort={() => addPort("ingressRules", ruleIdx)}
                  onRemovePort={(portIdx) =>
                    removePort("ingressRules", ruleIdx, portIdx)
                  }
                  onUpdatePort={(portIdx, field, value) =>
                    updatePort("ingressRules", ruleIdx, portIdx, field, value)
                  }
                />
              ))}
              <div>
                <AddButton onClick={() => addRule("ingressRules")}>
                  Add ingress rule
                </AddButton>
              </div>
            </div>
          )}
          {f.policyTypes.includes("Egress") && (
            <div className="flex flex-col gap-3">
              <h2 className="m-0 text-sm font-medium text-text-primary">
                Egress rules
              </h2>
              {f.egressRules.length === 0 && (
                <p className="text-xs text-text-muted">
                  No rules, so this policy allows no outgoing traffic from the
                  selected pods. Other policies can still allow it.
                </p>
              )}
              {f.egressRules.map((rule, ruleIdx) => (
                <RuleEditor
                  key={egressKeys.keyAt(ruleIdx)}
                  ruleIdx={ruleIdx}
                  rule={rule}
                  direction="Egress"
                  errors={errors}
                  errorPrefix={`egress[${ruleIdx}]`}
                  onRemove={() => removeRule("egressRules", ruleIdx)}
                  onAddPeer={() => addPeer("egressRules", ruleIdx)}
                  onRemovePeer={(peerIdx) =>
                    removePeer("egressRules", ruleIdx, peerIdx)
                  }
                  onUpdatePeer={(peerIdx, updater) =>
                    updatePeer("egressRules", ruleIdx, peerIdx, updater)
                  }
                  onAddPort={() => addPort("egressRules", ruleIdx)}
                  onRemovePort={(portIdx) =>
                    removePort("egressRules", ruleIdx, portIdx)
                  }
                  onUpdatePort={(portIdx, field, value) =>
                    updatePort("egressRules", ruleIdx, portIdx, field, value)
                  }
                />
              ))}
              <div>
                <AddButton onClick={() => addRule("egressRules")}>
                  Add egress rule
                </AddButton>
              </div>
            </div>
          )}
        </div>
      )}

      {/* Step 2: Review */}
      {currentStep === 2 && (
        <WizardReviewStep
          yaml={previewYaml}
          onYamlChange={setPreviewYaml}
          loading={previewLoading}
          error={previewError}
          detailBasePath="/networking/networkpolicies"
          onDirtyChange={setDirty}
        />
      )}
    </WizardShell>
  );
}

// --- RuleEditor sub-component ---

interface RuleEditorProps {
  ruleIdx: number;
  rule: NPRuleState;
  direction: "Ingress" | "Egress";
  errors: Record<string, string>;
  errorPrefix: string;
  onRemove: () => void;
  onAddPeer: () => void;
  onRemovePeer: (peerIdx: number) => void;
  onUpdatePeer: (
    peerIdx: number,
    updater: (peer: NPPeerState) => NPPeerState,
  ) => void;
  onAddPort: () => void;
  onRemovePort: (portIdx: number) => void;
  onUpdatePort: (
    portIdx: number,
    field: keyof NPPortState,
    value: unknown,
  ) => void;
}

function RuleEditor({
  ruleIdx,
  rule,
  direction,
  errors,
  errorPrefix,
  onRemove,
  onAddPeer,
  onRemovePeer,
  onUpdatePeer,
  onAddPort,
  onRemovePort,
  onUpdatePort,
}: RuleEditorProps) {
  const peerKeys = useRowKeys(rule.peers.length);
  const portKeys = useRowKeys(rule.ports.length);
  const name = `${direction.toLowerCase()} rule ${ruleIdx + 1}`;

  return (
    <div className="flex flex-col gap-4 rounded-md border border-border-subtle p-3">
      <div className="flex items-center justify-between">
        <h3 className="m-0 text-sm font-medium text-text-secondary">
          {direction} rule {ruleIdx + 1}
        </h3>
        <RemoveButton onClick={onRemove} title={`Remove ${name}`} />
      </div>

      {rule.peers.length === 0 && rule.ports.length === 0 && (
        <p className="text-xs text-warning">
          With no peers and no ports, this rule allows all{" "}
          {direction.toLowerCase()} traffic.
        </p>
      )}

      <div className="flex flex-col gap-2">
        <span className="text-sm text-text-secondary">
          {direction === "Ingress" ? "From" : "To"}
        </span>
        {rule.peers.length === 0 && (
          <p className="text-xs text-text-muted">
            No peers, so this rule matches every{" "}
            {direction === "Ingress" ? "source" : "destination"}.
          </p>
        )}
        {rule.peers.map((peer, peerIdx) => (
          <PeerEditor
            key={peerKeys.keyAt(peerIdx)}
            peer={peer}
            name={`${name} peer ${peerIdx + 1}`}
            errors={errors}
            errorPrefix={`${errorPrefix}.peers[${peerIdx}]`}
            onRemove={() => {
              peerKeys.removeAt(peerIdx);
              onRemovePeer(peerIdx);
            }}
            onUpdate={(updater) => onUpdatePeer(peerIdx, updater)}
          />
        ))}
        <div>
          <AddButton onClick={onAddPeer}>Add peer</AddButton>
        </div>
      </div>

      <div className="flex flex-col gap-2">
        <span className="text-sm text-text-secondary">Ports</span>
        {rule.ports.length === 0 && (
          <p className="text-xs text-text-muted">
            No ports, so every port is allowed.
          </p>
        )}
        {rule.ports.map((p, portIdx) => (
          <div key={portKeys.keyAt(portIdx)} className="flex items-start gap-2">
            <div className="w-40">
              <Input
                id={`${errorPrefix}-port-${portIdx}`}
                aria-label={`Port ${portIdx + 1} of ${name}`}
                type="number"
                value={p.port === 0 ? "" : p.port}
                onChange={(e) =>
                  onUpdatePort(
                    portIdx,
                    "port",
                    parseInt(e.currentTarget.value, 10) || 0,
                  )
                }
                placeholder="Port (e.g. 80)"
                min={1}
                max={65535}
                error={errors[`${errorPrefix}.ports[${portIdx}].port`]}
              />
            </div>
            <div className="w-28">
              <Select
                aria-label={`Protocol ${portIdx + 1} of ${name}`}
                value={p.protocol}
                onChange={(e) =>
                  onUpdatePort(portIdx, "protocol", e.currentTarget.value)
                }
                options={PROTOCOL_OPTIONS.map((o) => ({ value: o, label: o }))}
              />
            </div>
            <div className="pt-1">
              <RemoveButton
                title={`Remove port ${portIdx + 1} of ${name}`}
                onClick={() => {
                  portKeys.removeAt(portIdx);
                  onRemovePort(portIdx);
                }}
              />
            </div>
          </div>
        ))}
        <div>
          <AddButton onClick={onAddPort}>Add port</AddButton>
        </div>
      </div>
    </div>
  );
}

// --- PeerEditor sub-component ---

interface PeerEditorProps {
  peer: NPPeerState;
  /** e.g. "ingress rule 1 peer 2", for control labels. */
  name: string;
  errors: Record<string, string>;
  errorPrefix: string;
  onRemove: () => void;
  onUpdate: (updater: (peer: NPPeerState) => NPPeerState) => void;
}

function PeerEditor({
  peer,
  name,
  errors,
  errorPrefix,
  onRemove,
  onUpdate,
}: PeerEditorProps) {
  const labelKeys = useRowKeys(peer.labels.length);
  const exceptKeys = useRowKeys(peer.except.length);

  const addLabel = () => {
    onUpdate((p) => ({ ...p, labels: [...p.labels, newLabelEntry()] }));
  };

  const removeLabel = (idx: number) => {
    labelKeys.removeAt(idx);
    onUpdate((p) => ({ ...p, labels: p.labels.filter((_, i) => i !== idx) }));
  };

  const updateLabel = (idx: number, field: "key" | "value", value: string) => {
    onUpdate((p) => {
      const labels = [...p.labels];
      labels[idx] = { ...labels[idx], [field]: value };
      return { ...p, labels };
    });
  };

  const addExcept = () => {
    onUpdate((p) => ({ ...p, except: [...p.except, ""] }));
  };

  const removeExcept = (idx: number) => {
    exceptKeys.removeAt(idx);
    onUpdate((p) => ({ ...p, except: p.except.filter((_, i) => i !== idx) }));
  };

  const updateExcept = (idx: number, value: string) => {
    onUpdate((p) => {
      const except = [...p.except];
      except[idx] = value;
      return { ...p, except };
    });
  };

  return (
    <div className="flex flex-col gap-2 border-t border-border-subtle pt-2">
      <div className="flex items-center justify-between gap-2">
        <div className="w-56">
          <Select
            aria-label={`Type of ${name}`}
            value={peer.type}
            onChange={(e) => {
              // Read before the updater runs: React clears currentTarget once
              // the handler returns, and updaters run later.
              const type = e.currentTarget.value as NPPeerState["type"];
              onUpdate((p) => ({
                ...p,
                type,
                labels: [newLabelEntry()],
                cidr: "",
                except: [],
              }));
            }}
            options={PEER_TYPE_OPTIONS}
          />
        </div>
        <RemoveButton onClick={onRemove} title={`Remove ${name}`} />
      </div>

      {(peer.type === "podSelector" || peer.type === "namespaceSelector") && (
        <div className="flex flex-col gap-2">
          <span className="text-xs text-text-muted">
            {peer.type === "podSelector" ? "Pod" : "Namespace"} labels
          </span>
          {peer.labels.map((label, idx) => (
            <div key={labelKeys.keyAt(idx)} className="flex items-center gap-2">
              <div className="min-w-0 flex-1">
                <Input
                  aria-label={`Label key ${idx + 1} of ${name}`}
                  value={label.key}
                  title={label.key}
                  onChange={(e) =>
                    updateLabel(idx, "key", e.currentTarget.value)
                  }
                  placeholder="key"
                />
              </div>
              <span className="text-xs text-text-muted">=</span>
              <div className="min-w-0 flex-1">
                <Input
                  aria-label={`Label value ${idx + 1} of ${name}`}
                  value={label.value}
                  title={label.value}
                  onChange={(e) =>
                    updateLabel(idx, "value", e.currentTarget.value)
                  }
                  placeholder="value"
                />
              </div>
              <RemoveButton
                onClick={() => removeLabel(idx)}
                title={`Remove label ${idx + 1} of ${name}`}
              />
            </div>
          ))}
          {errors[`${errorPrefix}.labels`] && (
            <p className="text-sm text-danger">
              {errors[`${errorPrefix}.labels`]}
            </p>
          )}
          <div>
            <AddButton onClick={addLabel}>Add label</AddButton>
          </div>
        </div>
      )}

      {peer.type === "ipBlock" && (
        <div className="flex flex-col gap-2">
          <Input
            id={`${errorPrefix}-cidr`}
            label="CIDR"
            value={peer.cidr}
            onChange={(e) => {
              const cidr = e.currentTarget.value;
              onUpdate((p) => ({ ...p, cidr }));
            }}
            placeholder="10.0.0.0/8"
            error={errors[`${errorPrefix}.cidr`]}
          />
          <span className="text-xs text-text-muted">Except CIDRs</span>
          {peer.except.map((ex, idx) => (
            <div key={exceptKeys.keyAt(idx)} className="flex items-start gap-2">
              <div className="min-w-0 flex-1">
                <Input
                  id={`${errorPrefix}-except-${idx}`}
                  aria-label={`Except CIDR ${idx + 1} of ${name}`}
                  value={ex}
                  onChange={(e) => updateExcept(idx, e.currentTarget.value)}
                  placeholder="192.168.0.0/24"
                  error={errors[`${errorPrefix}.except[${idx}]`]}
                />
              </div>
              <div className="pt-1">
                <RemoveButton
                  onClick={() => removeExcept(idx)}
                  title={`Remove except CIDR ${idx + 1} of ${name}`}
                />
              </div>
            </div>
          ))}
          <div>
            <AddButton onClick={addExcept}>Add except CIDR</AddButton>
          </div>
        </div>
      )}
    </div>
  );
}
