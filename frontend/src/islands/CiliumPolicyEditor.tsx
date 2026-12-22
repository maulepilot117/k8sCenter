import { useEffect, useState } from "react";
import { stringify } from "yaml";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Input } from "@/components/ui/Input.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { Select } from "@/components/ui/Select.tsx";
import { apiPost } from "@/lib/api.ts";
import { useDirtyGuard } from "@/lib/hooks/use-dirty-guard.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import type { LabelEntry } from "@/lib/wizard-types.ts";
import {
  DEFAULT_NAMESPACE,
  useAdoptSelectedNamespace,
} from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface RuleRow {
  id: number;
  direction: "Ingress" | "Egress";
  peerType: "endpoints" | "entities" | "cidr";
  labels: LabelEntry[];
  entities: string[];
  cidrs: string;
  ports: string;
  protocol: "TCP" | "UDP" | "SCTP" | "ANY";
  action: "allow" | "deny";
}

interface PayloadRule {
  peerType: RuleRow["peerType"];
  action: RuleRow["action"];
  labels?: Record<string, string>;
  entities?: string[];
  cidrs?: string[];
  ports?: { port: number; protocol: string }[];
}

interface PolicyWarning {
  code: string;
  message: string;
}

/**
 * The page root's classes, shared by the SSR placeholder and the client root
 * so the page keeps its width when the editor replaces the placeholder.
 */
const EDITOR_PAGE_CLASS = "max-w-5xl";

const VALID_ENTITIES = [
  "world",
  "cluster",
  "host",
  "remote-node",
  "kube-apiserver",
  "health",
  "init",
  "ingress",
  "all",
];

let nextRuleId = 1;

function newRule(): RuleRow {
  return {
    id: nextRuleId++,
    direction: "Ingress",
    peerType: "endpoints",
    labels: [{ key: "", value: "" }],
    entities: [],
    cidrs: "",
    ports: "",
    protocol: "TCP",
    action: "allow",
  };
}

interface CiliumPolicyEditorProps {
  onClose?: () => void;
}

export default function CiliumPolicyEditor({
  onClose,
}: CiliumPolicyEditorProps) {
  const close = onClose ?? (() => globalThis.history.back());
  const isClient = useIsClient();
  const [name, setName] = useState("");
  const [namespace, setNamespace] = useState(DEFAULT_NAMESPACE);
  useAdoptSelectedNamespace(setNamespace);
  const [namespaceList] = useNamespaces();
  const [endpointSelector, setEndpointSelector] = useState<LabelEntry[]>([
    { key: "", value: "" },
  ]);
  const [rules, setRules] = useState<RuleRow[]>(() => [newRule()]);
  const [yamlPreview, setYamlPreview] = useState("");
  const [showYaml, setShowYaml] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [submitSuccess, setSubmitSuccess] = useState(false);
  const [warnings, setWarnings] = useState<PolicyWarning[]>([]);

  // Generate YAML preview (debounced, skip when hidden)
  useEffect(() => {
    if (!showYaml) return;
    const timer = setTimeout(() => {
      setYamlPreview(buildPolicyYaml(name, namespace, endpointSelector, rules));
    }, 150);
    return () => clearTimeout(timer);
  }, [name, namespace, endpointSelector, rules, showYaml]);

  useDirtyGuard(Boolean(name || rules.length > 1));

  const header = (
    <PageHeader
      title="Create CiliumNetworkPolicy"
      description={`Namespace ${namespace}`}
    >
      <Button variant="ghost" onClick={close}>
        Back to list
      </Button>
    </PageHeader>
  );

  if (!isClient) {
    // Server-rendered and shown until hydration, so it carries the same
    // EDITOR_PAGE_CLASS as the client root below: the heading does not move
    // when the form arrives.
    return (
      <div className={EDITOR_PAGE_CLASS}>
        {header}
        <p className="text-text-muted">Loading editor…</p>
      </div>
    );
  }

  const addRule = () => {
    setRules((prev) => [...prev, newRule()]);
  };

  const removeRule = (id: number) => {
    setRules((prev) =>
      prev.length <= 1 ? prev : prev.filter((r) => r.id !== id),
    );
  };

  const updateRule = (id: number, updates: Partial<RuleRow>) => {
    setRules((prev) =>
      prev.map((r) => (r.id === id ? { ...r, ...updates } : r)),
    );
  };

  const addSelectorLabel = () => {
    setEndpointSelector((prev) => [
      ...prev,
      {
        key: "",
        value: "",
      },
    ]);
  };

  const removeSelectorLabel = (idx: number) => {
    setEndpointSelector((prev) => prev.filter((_, i) => i !== idx));
  };

  const updateSelectorLabel = (
    idx: number,
    field: "key" | "value",
    val: string,
  ) => {
    setEndpointSelector((prev) =>
      prev.map((l, i) => (i === idx ? { ...l, [field]: val } : l)),
    );
  };

  const validateForm = (): string | null => {
    if (!name.trim()) return "Policy name is required";
    if (!/^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$/.test(name)) {
      return "Invalid policy name: must be lowercase alphanumeric with dashes";
    }
    const selectorError = labelRowsError(endpointSelector);
    if (selectorError) return `Applied to: ${selectorError}`;
    for (let i = 0; i < rules.length; i++) {
      const r = rules[i];
      if (r.peerType === "endpoints") {
        const labelError = labelRowsError(r.labels);
        if (labelError) return `Rule ${i + 1}: ${labelError}`;
      }
      if (r.peerType === "entities" && r.entities.length === 0) {
        return `Rule ${i + 1}: select at least one entity`;
      }
      if (r.peerType === "cidr" && !r.cidrs.trim()) {
        return `Rule ${i + 1}: enter at least one CIDR`;
      }
      if (r.ports.trim()) {
        for (const p of r.ports
          .split(",")
          .map((s) => s.trim())
          .filter(Boolean)) {
          // parseInt alone would send 8 for "8o80".
          const n = /^\d+$/.test(p) ? Number(p) : Number.NaN;
          if (Number.isNaN(n) || n < 1 || n > 65535) {
            return `Rule ${i + 1}: invalid port "${p}" (must be 1-65535)`;
          }
        }
      }
    }
    return null;
  };

  const handleSubmit = async () => {
    setSubmitError(null);
    setSubmitSuccess(false);
    setWarnings([]);

    const validationError = validateForm();
    if (validationError) {
      setSubmitError(validationError);
      return;
    }

    setSubmitting(true);

    try {
      const payload = buildPayload(name, namespace, endpointSelector, rules);
      const resp = await apiPost<{
        resource: unknown;
        warnings?: PolicyWarning[];
      }>(`/v1/resources/ciliumnetworkpolicies/${namespace}`, payload);
      if (resp.data && typeof resp.data === "object") {
        const data = resp.data as {
          warnings?: PolicyWarning[];
        };
        if (data.warnings && data.warnings.length > 0) {
          setWarnings(data.warnings);
        }
      }
      setSubmitSuccess(true);
    } catch (err: unknown) {
      const msg =
        err instanceof Error ? err.message : "Failed to create policy";
      setSubmitError(msg);
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className={EDITOR_PAGE_CLASS}>
      {header}

      {submitSuccess && (
        <Alert variant="success" className="mb-4">
          Policy created successfully.{" "}
          <a
            href="/networking/cilium-policies"
            className="font-medium underline"
          >
            View all policies
          </a>
        </Alert>
      )}

      {warnings.length > 0 && (
        <Alert variant="warning" className="mb-4">
          <p className="font-medium">Warnings</p>
          {warnings.map((w) => (
            <p key={w.code}>{w.message}</p>
          ))}
        </Alert>
      )}

      {submitError && (
        <div role="alert">
          <Alert className="mb-4">{submitError}</Alert>
        </div>
      )}

      <section className="mb-6 grid max-w-2xl grid-cols-2 gap-3">
        <Input
          id="cilium-name"
          label="Name"
          required
          value={name}
          onChange={(e) => setName(e.currentTarget.value)}
          placeholder="my-policy"
        />
        <Select
          id="cilium-namespace"
          label="Namespace"
          required
          value={namespace}
          onChange={(e) => setNamespace(e.currentTarget.value)}
          options={namespaceList.map((ns) => ({ value: ns, label: ns }))}
        />
      </section>

      <section className="mb-6 max-w-2xl space-y-2">
        <h2 className="m-0 text-sm font-medium text-text-primary">
          Applied to (endpoint selector)
        </h2>
        <p className="text-xs text-text-muted">
          Leave empty to match all pods in the namespace.
        </p>
        {endpointSelector.map((label, idx) => (
          // biome-ignore lint/suspicious/noArrayIndexKey: label rows are plain key/value pairs with no id, and the inputs are controlled
          <div key={idx} className="flex items-center gap-2">
            <div className="min-w-0 flex-1">
              <Input
                aria-label={`Selector key ${idx + 1}`}
                value={label.key}
                title={label.key}
                onChange={(e) =>
                  updateSelectorLabel(idx, "key", e.currentTarget.value)
                }
                placeholder="key"
              />
            </div>
            <span className="text-text-muted">=</span>
            <div className="min-w-0 flex-1">
              <Input
                aria-label={`Selector value ${idx + 1}`}
                value={label.value}
                title={label.value}
                onChange={(e) =>
                  updateSelectorLabel(idx, "value", e.currentTarget.value)
                }
                placeholder="value"
              />
            </div>
            <RemoveButton
              onClick={() => removeSelectorLabel(idx)}
              title={`Remove selector label ${idx + 1}`}
            />
          </div>
        ))}
        <AddButton onClick={addSelectorLabel}>Add label</AddButton>
      </section>

      <section className="mb-6 space-y-2">
        <h2 className="m-0 text-sm font-medium text-text-primary">Rules</h2>
        <div className="overflow-x-auto">
          <table className="min-w-full text-sm">
            <thead>
              <tr className="border-b border-border-primary text-left text-xs text-text-muted">
                <th className="py-2 pr-2 font-medium">Rule</th>
                <th className="py-2 pr-2 font-medium">Direction</th>
                <th className="py-2 pr-2 font-medium">Peer type</th>
                <th className="py-2 pr-2 font-medium">Peers</th>
                <th className="py-2 pr-2 font-medium">Ports</th>
                <th className="py-2 pr-2 font-medium">Protocol</th>
                <th className="py-2 pr-2 font-medium">Action</th>
                <th className="py-2">
                  <span className="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {rules.map((rule, idx) => (
                <RuleRowEditor
                  key={rule.id}
                  rule={rule}
                  index={idx}
                  onUpdate={(updates) => updateRule(rule.id, updates)}
                  onRemove={() => removeRule(rule.id)}
                  canRemove={rules.length > 1}
                />
              ))}
            </tbody>
          </table>
        </div>
        <AddButton onClick={addRule}>Add rule</AddButton>
      </section>

      <section className="mb-6 space-y-2">
        <button
          type="button"
          aria-expanded={showYaml}
          onClick={() => setShowYaml((prev) => !prev)}
          className="text-sm font-medium text-brand hover:underline"
        >
          {showYaml ? "Hide" : "Show"} YAML preview
        </button>
        {showYaml && (
          <pre className="max-h-96 overflow-auto whitespace-pre rounded-md bg-surface p-4 font-mono text-xs text-text-secondary">
            {yamlPreview}
          </pre>
        )}
      </section>

      <div className="flex items-center gap-2">
        <Button
          variant="primary"
          onClick={handleSubmit}
          disabled={submitting || !name}
        >
          {submitting ? "Creating…" : "Create policy"}
        </Button>
        <Button variant="ghost" onClick={close}>
          Cancel
        </Button>
      </div>
    </div>
  );
}

interface RuleRowEditorProps {
  rule: RuleRow;
  index: number;
  onUpdate: (updates: Partial<RuleRow>) => void;
  onRemove: () => void;
  canRemove: boolean;
}

function RuleRowEditor({
  rule,
  index,
  onUpdate,
  onRemove,
  canRemove,
}: RuleRowEditorProps) {
  const n = index + 1;
  return (
    <tr className="border-b border-border-subtle align-top">
      <td className="py-2 pr-2 pt-4 tabular-nums text-text-muted">{n}</td>
      <td className="py-2 pr-2">
        <Select
          aria-label={`Rule ${n} direction`}
          value={rule.direction}
          onChange={(e) =>
            onUpdate({
              direction: e.currentTarget.value as RuleRow["direction"],
            })
          }
          options={["Ingress", "Egress"].map((v) => ({ value: v, label: v }))}
        />
      </td>
      <td className="py-2 pr-2">
        <Select
          aria-label={`Rule ${n} peer type`}
          value={rule.peerType}
          onChange={(e) =>
            onUpdate({
              peerType: e.currentTarget.value as RuleRow["peerType"],
            })
          }
          options={[
            { value: "endpoints", label: "Endpoints" },
            { value: "entities", label: "Entities" },
            { value: "cidr", label: "CIDR" },
          ]}
        />
      </td>
      <td className="min-w-[240px] py-2 pr-2">
        <PeerInput rule={rule} index={index} onUpdate={onUpdate} />
      </td>
      <td className="py-2 pr-2">
        <div className="w-28">
          <Input
            aria-label={`Rule ${n} ports`}
            value={rule.ports}
            title={rule.ports}
            onChange={(e) => onUpdate({ ports: e.currentTarget.value })}
            placeholder="80,443"
          />
        </div>
      </td>
      <td className="py-2 pr-2">
        <Select
          aria-label={`Rule ${n} protocol`}
          value={rule.protocol}
          onChange={(e) =>
            onUpdate({
              protocol: e.currentTarget.value as RuleRow["protocol"],
            })
          }
          options={["TCP", "UDP", "SCTP", "ANY"].map((v) => ({
            value: v,
            label: v,
          }))}
        />
      </td>
      <td className="py-2 pr-2">
        <Select
          aria-label={`Rule ${n} action`}
          value={rule.action}
          onChange={(e) =>
            onUpdate({
              action: e.currentTarget.value as RuleRow["action"],
            })
          }
          // Deny is marked; allow is not a health state.
          className={
            rule.action === "deny" ? "!border-danger !text-danger" : ""
          }
          options={[
            { value: "allow", label: "Allow" },
            { value: "deny", label: "Deny" },
          ]}
        />
      </td>
      <td className="py-2 pt-3">
        {canRemove && (
          <RemoveButton onClick={onRemove} title={`Remove rule ${n}`} />
        )}
      </td>
    </tr>
  );
}

function PeerInput({
  rule,
  index,
  onUpdate,
}: {
  rule: RuleRow;
  index: number;
  onUpdate: (u: Partial<RuleRow>) => void;
}) {
  const n = index + 1;
  if (rule.peerType === "endpoints") {
    const setLabel = (idx: number, patch: Partial<LabelEntry>) => {
      onUpdate({
        labels: rule.labels.map((l, i) => (i === idx ? { ...l, ...patch } : l)),
      });
    };
    return (
      <div className="space-y-2">
        {rule.labels.map((label, idx) => (
          // biome-ignore lint/suspicious/noArrayIndexKey: label rows are plain key/value pairs with no id, and the inputs are controlled
          <div key={idx} className="flex items-center gap-1">
            <Input
              aria-label={`Rule ${n} label key ${idx + 1}`}
              value={label.key}
              title={label.key}
              onChange={(e) => setLabel(idx, { key: e.currentTarget.value })}
              placeholder="key"
            />
            <span className="text-xs text-text-muted">=</span>
            <Input
              aria-label={`Rule ${n} label value ${idx + 1}`}
              value={label.value}
              title={label.value}
              onChange={(e) => setLabel(idx, { value: e.currentTarget.value })}
              placeholder="value"
            />
            {rule.labels.length > 1 && (
              <RemoveButton
                title={`Remove label ${idx + 1} from rule ${n}`}
                onClick={() =>
                  onUpdate({
                    labels: rule.labels.filter((_, i) => i !== idx),
                  })
                }
              />
            )}
          </div>
        ))}
        {!rule.labels.some((l) => l.key.trim()) && (
          <p className="text-xs text-text-muted">
            No labels, so every pod in the namespace matches.
          </p>
        )}
        <AddButton
          onClick={() =>
            onUpdate({ labels: [...rule.labels, { key: "", value: "" }] })
          }
        >
          Add label
        </AddButton>
      </div>
    );
  }

  if (rule.peerType === "entities") {
    return (
      <div className="space-y-1">
        {VALID_ENTITIES.map((entity) => (
          <label key={entity} className="flex items-center gap-2 text-xs">
            <input
              type="checkbox"
              checked={rule.entities.includes(entity)}
              onChange={(e) => {
                const checked = e.currentTarget.checked;
                const entities = checked
                  ? [...rule.entities, entity]
                  : rule.entities.filter((e) => e !== entity);
                onUpdate({ entities });
              }}
              className="accent-brand"
            />
            <span className="text-text-secondary">{entity}</span>
          </label>
        ))}
      </div>
    );
  }

  // CIDR
  return (
    <Input
      aria-label={`Rule ${n} CIDRs`}
      value={rule.cidrs}
      title={rule.cidrs}
      onChange={(e) => onUpdate({ cidrs: e.currentTarget.value })}
      placeholder="10.0.0.0/8, 192.168.0.0/16"
    />
  );
}

/** Why a set of label rows cannot be sent as typed, or null. */
function labelRowsError(rows: LabelEntry[]): string | null {
  if (rows.some((l) => !l.key.trim() && l.value.trim())) {
    return "every value needs a key. Enter the key or clear the value.";
  }
  const keys = rows.map((l) => l.key.trim()).filter(Boolean);
  return new Set(keys).size === keys.length
    ? null
    : "each label key can appear only once.";
}

// Build the API payload from the form state.
function buildPayload(
  name: string,
  namespace: string,
  selectorLabels: LabelEntry[],
  ruleRows: RuleRow[],
) {
  const endpointSelector: Record<string, string> = {};
  for (const l of selectorLabels) {
    if (l.key.trim()) {
      endpointSelector[l.key.trim()] = l.value.trim();
    }
  }

  const ingressRules: PayloadRule[] = [];
  const egressRules: PayloadRule[] = [];

  for (const row of ruleRows) {
    const rule: PayloadRule = {
      peerType: row.peerType,
      action: row.action,
    };

    if (row.peerType === "endpoints") {
      const labels: Record<string, string> = {};
      for (const l of row.labels) {
        if (l.key.trim()) labels[l.key.trim()] = l.value.trim();
      }
      rule.labels = labels;
    } else if (row.peerType === "entities") {
      rule.entities = row.entities;
    } else if (row.peerType === "cidr") {
      rule.cidrs = row.cidrs
        .split(",")
        .map((c) => c.trim())
        .filter(Boolean);
    }

    // Parse ports
    if (row.ports.trim()) {
      rule.ports = row.ports
        .split(",")
        .map((p) => p.trim())
        .filter(Boolean)
        .map((p) => ({
          port: parseInt(p, 10),
          protocol: row.protocol,
        }));
    }

    if (row.direction === "Ingress") {
      ingressRules.push(rule);
    } else {
      egressRules.push(rule);
    }
  }

  return { name, namespace, endpointSelector, ingressRules, egressRules };
}

/** Mirrors the backend's buildCiliumPolicy for the preview. */
function buildPolicyYaml(
  name: string,
  namespace: string,
  selectorLabels: LabelEntry[],
  ruleRows: RuleRow[],
): string {
  const payload = buildPayload(name, namespace, selectorLabels, ruleRows);
  const matching = (labels: object) =>
    Object.keys(labels).length > 0 ? { matchLabels: labels } : {};
  const spec: Record<string, unknown> = {
    endpointSelector: matching(payload.endpointSelector),
  };
  for (const [direction, prefix, rules] of [
    ["ingress", "from", payload.ingressRules],
    ["egress", "to", payload.egressRules],
  ] as const) {
    for (const r of rules) {
      const key = r.action === "deny" ? `${direction}Deny` : direction;
      const rule: Record<string, unknown> =
        r.peerType === "endpoints"
          ? { [`${prefix}Endpoints`]: [{ matchLabels: r.labels }] }
          : r.peerType === "entities"
            ? { [`${prefix}Entities`]: r.entities }
            : { [`${prefix}CIDR`]: r.cidrs };
      if (r.ports) {
        rule.toPorts = [
          {
            ports: r.ports.map((p) => ({
              port: String(p.port),
              protocol: p.protocol,
            })),
          },
        ];
      }
      spec[key] = [...((spec[key] as unknown[]) ?? []), rule];
    }
  }
  return stringify({
    apiVersion: "cilium.io/v2",
    kind: "CiliumNetworkPolicy",
    metadata: { name: name || "<name>", namespace },
    spec,
  });
}
