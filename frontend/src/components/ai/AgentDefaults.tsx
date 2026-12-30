import { useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type AISettings,
  type Assignment,
  builtinAgentName,
  type Grant,
  type PolicySet,
} from "@/lib/ai-api.ts";
import { connectionLabel } from "@/lib/ai-editors.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { type AnalysisAction, analysisActions } from "@/src/lib/ai-context.ts";

const purposes = {
  workload: "Workload investigations",
  general: "New conversations",
  "explain-selection": "Explain selected logs",
  "review-change": "Review changes",
  metadata: "Resource metadata",
  connectivity: "Service connectivity",
  "network-policy": "Network policy",
  volume: "Storage",
  ...Object.fromEntries(
    Object.entries(analysisActions).map(([key, action]) => [key, action.label]),
  ),
};

// The administrator may configure defaults for another audience. Intersect
// published capabilities and allow rules here, then let the server check the
// actual caller's access, including denies and live UIDs, when listing models.
function candidate(
  settings: AISettings,
  policy: PolicySet,
  grant: Grant,
  a: Assignment,
) {
  const route = settings.connections.find(
    (c) =>
      c.id === grant.routeId &&
      c.revision === grant.routeRev &&
      c.hasCredential,
  );
  const head = settings.agents.find((agent) => agent.id === a.agentId);
  const agent = head?.publication ?? head;
  if (
    !route ||
    !agent ||
    agent.state !== "published" ||
    agent.revision !== a.agentRev ||
    agent.activeRev !== a.agentRev
  )
    return;
  const c = agent.config;
  const builtin = builtinAgentName(a.agentId);
  const rules = [...grant.rules, ...(a.rules ?? [])].filter(
    (r) => r.effect === "allow",
  );
  if (
    !grant.rules.some((r) => r.effect === "allow") ||
    !rules.every(
      (r) =>
        r.profile === rules[0].profile && Date.parse(r.expiresAt) > Date.now(),
    )
  )
    return;
  if (
    !builtin &&
    (c.clusterId !== policy.clusterId ||
      c.bindingId !== policy.bindingId ||
      c.routeId !== route.id ||
      c.routeRev !== route.revision ||
      c.model !== a.model ||
      c.profile !== rules[0].profile)
  )
    return;
  const level = Math.min(c.maxLevel, ...rules.map((r) => r.maxLevel ?? 1));
  const field = (f: string) =>
    (builtin || c.fields?.includes(f)) &&
    rules.every((r) => r.fields?.includes(f));
  if (level < 1 || !["prompt", "instructions", "output"].every(field)) return;
  const allows = (tool: string, f: string) =>
    field(f) &&
    c.tools?.some((t) => t.id === tool) &&
    rules.every((r) => r.tools?.includes(tool));
  const resources = rules[0].targets
    .filter(
      (pin) =>
        !pin.endsWith("/absent") &&
        (builtin || c.namespaces?.includes(pin.split("/")[3])) &&
        rules.every((r) => r.targets?.includes(pin)),
    )
    .map((pin) => pin.split("/")[2]);
  if (!resources.length) return;
  const has = (...kinds: string[]) => resources.some((r) => kinds.includes(r));
  const compatible = (purpose: string) => {
    switch (purpose) {
      case "general":
        return true;
      case "workload":
        return (
          (!builtin || a.agentId === "sre") &&
          has("deployments", "pods") &&
          allows("dependency-graph", "graph")
        );
      case "explain-selection":
        return (
          has("pods") &&
          rules[0].profile !== "restricted" &&
          allows("logs", "logs")
        );
      case "review-change":
        return (
          level >= 2 &&
          ((has("deployments") && allows("deployment-status", "status")) ||
            (has("deployments", "services") && allows("metadata", "metadata")))
        );
      case "metadata":
        return (
          resources.some(
            (r) =>
              ![
                "deployments",
                "pods",
                "helmreleases",
                "backups",
                "vulnerabilityreports",
              ].includes(r),
          ) && allows("metadata", "metadata")
        );
      case "connectivity":
        return has("services", "endpointslices") && allows(purpose, "check");
      case "network-policy":
        return has("networkpolicies") && allows(purpose, "check");
      case "volume":
        return has("persistentvolumeclaims") && allows(purpose, "check");
      default:
        return (
          has(...analysisActions[purpose as AnalysisAction].resources) &&
          allows(purpose, "check")
        );
    }
  };
  const canAutoRead =
    !grant.workload &&
    rules.every(
      (r) =>
        r.profile === "restricted" &&
        (r.maxLevel ?? 1) === 1 &&
        r.tools.every((t) =>
          ["dependency-graph", "deployment-status"].includes(t),
        ) &&
        r.fields.every((f) =>
          ["prompt", "instructions", "output", "graph", "status"].includes(f),
        ),
    );
  return {
    compatible,
    canAutoRead,
    label: `${c.name} v${a.agentRev} · ${a.model} · ${connectionLabel(route)}`,
  };
}

export function AgentDefaults({
  settings,
  policy,
  busy,
  save,
}: {
  settings: AISettings;
  policy: PolicySet;
  busy: boolean;
  save: (grants: Grant[]) => void;
}) {
  const rows = policy.grants.flatMap((g) =>
    (g.assignments ?? []).map((a) => ({
      a,
      id: `${g.id}/${a.id}`,
      choice: candidate(settings, policy, g, a),
    })),
  );
  const [selected, setSelected] = useState<Record<string, string>>(() =>
    Object.fromEntries(
      rows.flatMap(({ a, id }) => (a.defaultFor ?? []).map((p) => [p, id])),
    ),
  );
  const [automatic, setAutomatic] = useState(() =>
    rows.some(({ a }) => !!a.autoReadWorkload),
  );
  const workload = rows.find((r) => r.id === selected.workload)?.choice;
  const keys = Object.keys(purposes);
  const changed = rows.some(
    ({ a, id }) =>
      !!a.autoReadWorkload !== (selected.workload === id && automatic) ||
      keys.some((p) => !!a.defaultFor?.includes(p) !== (selected[p] === id)),
  );
  const controls = Object.entries(purposes).map(([purpose, label]) => {
    const options = rows.filter(
      ({ id, choice }) =>
        choice?.compatible(purpose) || selected[purpose] === id,
    );
    if (!options.length) return null;
    return (
      <label
        className="block text-sm font-medium text-text-secondary"
        key={purpose}
      >
        {label}
        <select
          className={FORM_CONTROL_CLASS}
          value={selected[purpose] ?? ""}
          onChange={(e) => {
            setSelected({ ...selected, [purpose]: e.target.value });
            if (purpose === "workload") setAutomatic(false);
          }}
        >
          <option value="">No default</option>
          {options.map(({ choice, id }) => (
            <option key={id} value={id} disabled={!choice?.compatible(purpose)}>
              {choice?.label ?? "Unavailable assignment"}
            </option>
          ))}
        </select>
      </label>
    );
  });
  if (!controls.some(Boolean)) return null;
  function submit() {
    save(
      policy.grants.map((g) =>
        !g.assignments
          ? g
          : {
              ...g,
              assignments: g.assignments.map((a) => {
                const id = `${g.id}/${a.id}`;
                const defaults = keys.filter((p) => selected[p] === id);
                return {
                  ...a,
                  defaultFor: defaults.length ? defaults : undefined,
                  autoReadWorkload:
                    (selected.workload === id && automatic) || undefined,
                };
              }),
            },
      ),
    );
  }
  return (
    <fieldset
      className="space-y-3 rounded-lg border border-border-subtle p-4"
      data-edited={changed || undefined}
      disabled={busy}
    >
      <legend className="px-1 font-semibold">Default agents</legend>
      <p className="text-sm text-text-secondary">
        Defaults preselect an eligible assignment for this cluster. Users can
        choose another eligible model. Selecting a custom workload default also
        enables that assignment for the Pod and Deployment investigation
        shortcut.
      </p>
      <div className="grid grid-cols-1 gap-3 md:grid-cols-2">{controls}</div>
      {(workload?.canAutoRead || automatic) && (
        <div className="space-y-1 text-sm">
          <label className="flex items-center gap-2 font-medium">
            <input
              type="checkbox"
              checked={automatic}
              onChange={(e) => setAutomatic(e.target.checked)}
            />
            Allow read-only workload investigations without approval
          </label>
          <p className="text-text-secondary">
            Only for the workload shortcut on this assignment. Questions,
            dependency counts and permitted Deployment status go to the selected
            model without approval prompts, including follow-ups. Other uses
            keep their approval settings.
          </p>
        </div>
      )}
      <Button size="sm" disabled={!changed || busy} onClick={submit}>
        Save defaults
      </Button>
    </fieldset>
  );
}
