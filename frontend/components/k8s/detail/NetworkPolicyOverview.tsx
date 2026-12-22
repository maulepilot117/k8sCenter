import { Field, SectionHeader } from "@/components/ui/Field.tsx";
import type {
  K8sResource,
  NetworkPolicy,
  NetworkPolicyPeer,
  NetworkPolicyPort,
  NetworkPolicyRule,
} from "@/lib/k8s-types.ts";
import { withUniqueKeys } from "@/lib/unique-keys.ts";
import { KeyValueTable } from "./KeyValueTable.tsx";

function formatPort(p: NetworkPolicyPort): string {
  const proto = p.protocol ?? "TCP";
  if (!p.port) return proto;
  if (p.endPort) return `${p.port}-${p.endPort}/${proto}`;
  return `${p.port}/${proto}`;
}

function formatPorts(ports?: NetworkPolicyPort[]): string {
  if (!ports || ports.length === 0) return "All ports";
  return ports.map(formatPort).join(", ");
}

function PeerBadge({ peer }: { peer: NetworkPolicyPeer }) {
  if (peer.ipBlock) {
    return (
      <span className="inline-flex items-center gap-1 rounded bg-elevated px-2 py-0.5 text-xs font-mono text-text-secondary">
        CIDR: {peer.ipBlock.cidr}
        {peer.ipBlock.except && peer.ipBlock.except.length > 0 && (
          <span className="text-text-secondary">
            {` (except ${peer.ipBlock.except.join(",")})`}
          </span>
        )}
      </span>
    );
  }

  const parts: string[] = [];

  if (peer.namespaceSelector) {
    const labels = peer.namespaceSelector.matchLabels;
    if (!labels || Object.keys(labels).length === 0) {
      parts.push("all namespaces");
    } else {
      parts.push(
        "ns:" +
          Object.entries(labels)
            .map(([k, v]) => `${k}=${v}`)
            .join(","),
      );
    }
  }

  if (peer.podSelector) {
    const labels = peer.podSelector.matchLabels;
    if (!labels || Object.keys(labels).length === 0) {
      parts.push("all pods");
    } else {
      parts.push(
        Object.entries(labels)
          .map(([k, v]) => `${k}=${v}`)
          .join(","),
      );
    }
  }

  if (parts.length === 0)
    return <span className="text-xs text-text-muted">-</span>;

  return (
    <span className="inline-flex items-center rounded bg-elevated px-2 py-0.5 text-xs text-text-secondary">
      {parts.join(" / ")}
    </span>
  );
}

function RuleRow({
  rule,
  direction,
}: {
  rule: NetworkPolicyRule;
  direction: "ingress" | "egress";
}) {
  const peers = direction === "ingress" ? rule.from : rule.to;
  const hasNoPeers = !peers || peers.length === 0;

  return (
    <tr className="border-b border-border-primary last:border-0">
      <td className="py-2 px-3 text-xs text-text-secondary align-top">
        {hasNoPeers ? (
          <span className="inline-flex items-center rounded bg-warning-dim px-2 py-0.5 text-xs text-warning">
            {direction === "ingress" ? "Any source" : "Any destination"}
          </span>
        ) : (
          <div className="flex flex-wrap gap-1">
            {withUniqueKeys(peers, (peer) => JSON.stringify(peer)).map(
              ({ item: peer, key }) => (
                <PeerBadge key={key} peer={peer} />
              ),
            )}
          </div>
        )}
      </td>
      <td className="py-2 px-3 text-xs font-mono text-text-secondary align-top">
        {formatPorts(rule.ports)}
      </td>
    </tr>
  );
}

function RulesSection({
  rules,
  direction,
}: {
  rules: NetworkPolicyRule[];
  direction: "ingress" | "egress";
}) {
  const label = direction === "ingress" ? "Ingress" : "Egress";

  return (
    <div>
      <SectionHeader>
        {label} rules ({rules.length})
      </SectionHeader>
      {rules.length === 0 ? (
        <p className="text-xs text-text-muted">
          No {direction} rules, so all {direction} traffic is blocked
        </p>
      ) : (
        <div className="overflow-x-auto rounded-md border border-border-primary">
          <table className="w-full text-left">
            <thead>
              <tr className="bg-surface/50">
                <th className="py-1.5 px-3 text-xs font-medium text-text-muted">
                  {direction === "ingress" ? "From" : "To"}
                </th>
                <th className="py-1.5 px-3 text-xs font-medium text-text-muted">
                  Ports
                </th>
              </tr>
            </thead>
            <tbody>
              {withUniqueKeys(rules, (rule) => JSON.stringify(rule)).map(
                ({ item: rule, key }) => (
                  <RuleRow key={key} rule={rule} direction={direction} />
                ),
              )}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}

export function NetworkPolicyOverview({ resource }: { resource: K8sResource }) {
  const np = resource as NetworkPolicy;
  const spec = np.spec;
  const policyTypes = spec?.policyTypes ?? ["Ingress"];
  const hasIngress = policyTypes.includes("Ingress");
  const hasEgress = policyTypes.includes("Egress");

  return (
    <div className="space-y-5">
      {/* Summary */}
      <div>
        <SectionHeader>Summary</SectionHeader>
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <Field label="Policy types" value={policyTypes.join(", ")} />
          <Field
            label="Ingress rules"
            value={String(spec?.ingress?.length ?? 0)}
          />
          <Field
            label="Egress rules"
            value={String(spec?.egress?.length ?? 0)}
          />
        </div>
      </div>

      {/* Pod Selector */}
      <div>
        <SectionHeader>Applies to</SectionHeader>
        {spec?.podSelector?.matchLabels &&
        Object.keys(spec.podSelector.matchLabels).length > 0 ? (
          <KeyValueTable
            title="Pod selector"
            data={spec.podSelector.matchLabels}
          />
        ) : (
          <p className="text-xs text-text-muted">
            All pods in namespace (empty selector)
          </p>
        )}
      </div>

      {/* Ingress Rules */}
      {hasIngress && (
        <RulesSection rules={spec?.ingress ?? []} direction="ingress" />
      )}

      {/* Egress Rules */}
      {hasEgress && (
        <RulesSection rules={spec?.egress ?? []} direction="egress" />
      )}
    </div>
  );
}
