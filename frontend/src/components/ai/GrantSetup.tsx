import { useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import {
  type AISettings,
  builtinAgentName,
  type Grant,
  type PolicyRule,
} from "@/lib/ai-api.ts";
import { type AgentRevision, connectionLabel } from "@/lib/ai-editors.ts";
import { useAuth } from "@/lib/auth.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import {
  type Audience,
  GrantAudience,
  GrantTargets,
  stalePin,
  targetLabel,
} from "./GrantSetupPickers.tsx";
import { modelIdError } from "./LocalProviderSetup.tsx";
import type { Choice } from "./setup.ts";

export type SetupPick = Required<
  Pick<Choice, "routeId" | "rev" | "model" | "assignmentId">
>;

export interface GrantSelection {
  routeId: string;
  rev?: number;
  assignmentId?: string;
  model: string;
  open: boolean;
  agentId?: string;
}
const base = ["prompt", "instructions", "output"];
const presets = {
  investigate: {
    name: "Read-only investigation",
    agent: "sre",
    level: 1,
    profile: "restricted",
    fields: [...base, "graph", "status"],
    tools: ["dependency-graph", "deployment-status"],
  },
  logs: {
    name: "Troubleshooting with logs",
    agent: "",
    level: 1,
    profile: "balanced",
    fields: [...base, "logs"],
    tools: ["logs"],
  },
  change: {
    name: "Change proposals",
    agent: "deployment",
    level: 2,
    profile: "restricted",
    fields: [...base, "status"],
    tools: ["deployment-status"],
  },
};
type Purpose = keyof typeof presets;
const label = "block text-sm font-medium text-text-secondary";
const hint = "text-sm text-text-secondary";
const grid = "grid grid-cols-1 gap-4 md:grid-cols-2";
function localExpiry(value?: string) {
  const d = value ? new Date(value) : new Date();
  if (!value) d.setDate(d.getDate() + 30);
  return new Date(d.getTime() - d.getTimezoneOffset() * 60000)
    .toISOString()
    .slice(0, 16);
}
function eligible(a: AgentRevision, purpose: Purpose) {
  const p = presets[purpose],
    c = a.config;
  if (
    a.state !== "published" ||
    a.activeRev !== a.revision ||
    !(c.maxLevel >= p.level) ||
    !p.tools.every((tool) => c.tools?.some((t) => t.id === tool))
  )
    return false;
  if (p.agent && a.id === p.agent) return true;
  return (
    purpose !== "change" &&
    !builtinAgentName(a.id) &&
    c.profile === p.profile &&
    p.fields.every((field) => c.fields?.includes(field))
  );
}

export function hasGuidedAgent(agents: AgentRevision[]) {
  return agents.some(
    (a) =>
      eligible(a, "investigate") ||
      eligible(a, "change") ||
      eligible(a, "logs"),
  );
}

function compatible(rule: PolicyRule, purpose: Purpose) {
  const p = presets[purpose];
  return (
    rule.profile === p.profile &&
    (rule.maxLevel ?? 1) >= p.level &&
    p.fields.every((f) => rule.fields?.includes(f)) &&
    p.tools.every((t) => rule.tools?.includes(t)) &&
    rule.targets?.every(
      (t) =>
        t.startsWith(
          purpose === "logs" ? "core/v1/pods/" : "apps/v1/deployments/",
        ) && !t.endsWith("/absent"),
    )
  );
}

// Restrict guided edits to exact presets. A custom scope must keep its
// full vocabulary, so it stays in the manual editor.
export function guidedEdit(grant: Grant, agents: AgentRevision[]) {
  const rule = grant.rules.find((r) => r.effect === "allow");
  if (!rule || !grant.assignments) return;
  for (const purpose of Object.keys(presets) as Purpose[]) {
    const p = presets[purpose];
    if (
      !compatible(rule, purpose) ||
      rule.fields.length !== p.fields.length ||
      rule.tools.length !== p.tools.length ||
      (rule.maxLevel ?? 1) !== p.level
    )
      continue;
    const selected = grant.assignments.find((a) =>
      agents.some(
        (agent) =>
          agent.id === a.agentId &&
          agent.revision === a.agentRev &&
          eligible(agent, purpose),
      ),
    );
    if (selected) return { grant, rule, purpose, selected };
  }
}

// Editing shared access can change the audience or targets of an existing
// assignment. Require a fresh opt-in even when strict mode was already on.
export function replaceSharedRule(
  grant: Grant,
  original: PolicyRule | undefined,
  next: PolicyRule,
): Grant {
  return {
    ...grant,
    assignments: grant.assignments?.map((a) =>
      a.autoReadWorkload ? { ...a, autoReadWorkload: undefined } : a,
    ),
    rules: grant.rules.map((r) => (r === original ? next : r)),
  };
}

export function WorkloadApprovalReset({ grant }: { grant: Grant }) {
  if (!grant.assignments?.some((a) => a.autoReadWorkload)) return null;
  return (
    <Alert variant="warning">
      Saving this grant restores approval prompts for workload investigations.
      To allow automatic reads again, review the updated access and opt in under
      Default agents.
    </Alert>
  );
}

interface Props {
  settings: AISettings;
  routeId: string;
  setup?: GrantSelection;
  agents: AgentRevision[];
  appendTo?: Grant;
  edit?: ReturnType<typeof guidedEdit>;
  busy: boolean;
  error: string;
  onRoute: (id: string) => void;
  onAgents?: () => void;
  onAdvanced: () => void;
  cancel: () => void;
  save: (grant: Grant, pick: SetupPick) => void;
}

export function GrantSetup({
  settings,
  routeId,
  setup,
  agents,
  appendTo,
  edit,
  busy,
  error,
  onRoute,
  onAgents,
  onAdvanced,
  cancel,
  save,
}: Props) {
  const self = useAuth().user.value;
  const policy = settings.policies;
  const connection = settings.connections.find(
    (c) => c.id === routeId && c.hasCredential,
  );
  const staged =
    setup?.routeId === routeId &&
    (setup.rev === undefined || setup.rev === connection?.revision)
      ? setup
      : undefined;
  const selected =
    edit?.grant.assignments?.find(
      (a) =>
        a.id === staged?.assignmentId &&
        a.model === staged.model &&
        agents.some(
          (agent) =>
            agent.id === a.agentId &&
            agent.revision === a.agentRev &&
            eligible(agent, edit.purpose),
        ),
    ) ?? edit?.selected;
  const initial = selected ?? staged;
  const [purpose, setPurpose] = useState<Purpose>(
    () =>
      edit?.purpose ??
      (initial?.agentId === "deployment"
        ? "change"
        : initial?.agentId &&
            agents.some((a) => a.id === initial.agentId && eligible(a, "logs"))
          ? "logs"
          : "investigate"),
  );
  const [agentId, setAgent] = useState(initial?.agentId ?? "");
  const [model, setModel] = useState(initial?.model ?? "");
  const [audience, setAudience] = useState<Audience>({
    actorIds: edit ? (edit.rule.actorIds ?? []) : self ? [self.id] : [],
    groups: edit?.rule.groups ?? [],
  });
  const [originalExpiry] = useState(() => localExpiry(edit?.rule.expiresAt));
  const [expiry, setExpiry] = useState(originalExpiry);
  const [strict, setStrict] = useState(edit?.rule.strict ?? true);
  const [targets, setTargets] = useState<string[]>(edit?.rule.targets ?? []);
  const [ack, setAck] = useState(false);
  const [warning, setWarning] = useState("");
  const [checking, setChecking] = useState(false);
  const [refresh, setRefresh] = useState(0);
  const controller = useRef<AbortController | null>(null);
  useEffect(() => () => controller.current?.abort(), []);
  if (!policy || !self)
    return <Alert>Reload settings to confirm your account and cluster.</Alert>;
  const p = presets[purpose];
  const logs = purpose === "logs";
  const options = agents.filter(
    (a) =>
      eligible(a, purpose) &&
      (!a.config.model || !model.trim() || a.config.model === model.trim()),
  );
  const agent =
    options.find((a) => a.id === agentId) ??
    (options.length === 1 ? options[0] : undefined);
  const destination = connection
    ? `${connectionLabel(connection)} v${connection.revision}`
    : "Choose a saved connection";
  const chosenModel = agent?.config.model || model.trim();
  const inherited = appendTo?.rules.filter((r) => r.effect === "allow");
  const first = inherited?.[0];
  const pins = first?.targets ?? targets;
  const users = first ? (first.actorIds ?? []) : audience.actorIds;
  const groups = first ? (first.groups ?? []) : audience.groups;
  const namespaces = [...new Set(pins.map((pin) => pin.split("/")[3]))];
  const custom =
    expiry !== originalExpiry ||
    !strict ||
    !audience.actorIds.includes(self.id) ||
    audience.actorIds.length !== 1 ||
    audience.groups.length > 0 ||
    targets.length > 0;
  const duplicate = policy.grants.some(
    (g) => g.routeId === routeId && g.routeRev === connection?.revision,
  );
  const validExpiry = Date.parse(expiry) > Date.now();
  const rulesMatch =
    !inherited ||
    (!!first &&
      inherited.every(
        (r) => Date.parse(r.expiresAt) > Date.now() && compatible(r, purpose),
      ));
  const duplicateAssignment = appendTo?.assignments?.some(
    (a) =>
      a.model === chosenModel &&
      a.agentId === agent?.id &&
      a.agentRev === agent?.revision,
  );
  const scopeMismatch =
    agent &&
    !builtinAgentName(agent.id) &&
    (namespaces.some((ns) => !agent.config.namespaces?.includes(ns)) ||
      (!!agent.config.actorIds?.length &&
        users.length > 0 &&
        !users.some((id) => agent.config.actorIds?.includes(id))));
  function blocker() {
    if (!connection) return "Choose a saved connection.";
    if (connection.kind === "ollama" && connection.trustRef !== "internal")
      return "Select a private Ollama connection approved by the installation operator.";
    if (!appendTo && !edit && duplicate)
      return "This revision already has a grant. Cancel and add an assignment or edit its shared rules.";
    if (!rulesMatch)
      return "These shared rules are expired or incompatible. Review and explicitly edit the grant first.";
    if (duplicateAssignment)
      return "This model and agent revision are already assigned.";
    if (!agent) {
      if (options.length) return "Choose a published agent.";
      if (logs)
        return "Choose a published Balanced agent with log access for this model.";
      return `Publish a compatible ${purpose === "change" ? "Deployment" : "SRE"} agent with ${p.tools.join(" and ")}.`;
    }
    if (!chosenModel) return "Choose a model.";
    const modelIssue = modelIdError(connection.kind, chosenModel);
    if (modelIssue) return modelIssue;
    if (scopeMismatch)
      return "The published agent does not cover this audience or namespace.";
    if (!users.length && !groups.length)
      return "Choose at least one person or group.";
    if (!pins.length || pins.length > 32) return "Select 1–32 resources.";
    if (!appendTo && !validExpiry) return "Choose a future expiry.";
    if (logs && !ack) return "Review and acknowledge log disclosure.";
    return "";
  }
  const blocked = blocker();
  function resetPins() {
    setTargets([]);
    setAck(false);
    setWarning("");
  }
  async function submit() {
    if (
      blocked ||
      !agent ||
      !connection ||
      !policy ||
      controller.current ||
      busy
    )
      return;
    const request = new AbortController();
    controller.current = request;
    setChecking(true);
    setWarning("");
    const stale = await stalePin(policy.clusterId, pins, request.signal);
    if (request.signal.aborted) return;
    controller.current = null;
    setChecking(false);
    if (stale) {
      setWarning(
        targetLabel(stale) +
          " changed, was deleted or is no longer readable. " +
          (appendTo
            ? "Edit the shared grant and review its targets."
            : "Select it again from a fresh list."),
      );
      setTargets(targets.filter((t) => t !== stale));
      setRefresh((value) => value + 1);
      return;
    }
    const assignment = selected ?? {
      id: uuidv4(),
      agentId: agent.id,
      agentRev: agent.revision,
      model: chosenModel,
    };
    const pick: SetupPick = {
      routeId: connection.id,
      rev: connection.revision,
      model: assignment.model,
      assignmentId: assignment.id,
    };
    if (appendTo?.assignments) {
      save(
        { ...appendTo, assignments: [...appendTo.assignments, assignment] },
        pick,
      );
      return;
    }
    if (appendTo || !(Date.parse(expiry) > Date.now())) return;
    if (edit) {
      const updated = { ...edit.rule, strict };
      if (expiry !== originalExpiry)
        updated.expiresAt = new Date(expiry).toISOString();
      if (targets !== edit.rule.targets)
        Object.assign(updated, { targets, namespaces });
      if (edit.rule.actorIds || audience.actorIds.length)
        updated.actorIds = audience.actorIds;
      if (edit.rule.groups || audience.groups.length)
        updated.groups = audience.groups;
      save(replaceSharedRule(edit.grant, edit.rule, updated), pick);
      return;
    }
    const rule: PolicyRule = {
      effect: "allow",
      ...audience,
      namespaces,
      targets,
      profile: p.profile,
      fields: p.fields,
      tools: p.tools,
      strict,
      maxLevel: p.level,
      expiresAt: new Date(expiry).toISOString(),
    };
    save(
      {
        id: uuidv4(),
        routeId,
        routeRev: connection.revision,
        rules: [rule],
        assignments: [assignment],
      },
      pick,
    );
  }
  return (
    <form
      autoComplete="off"
      onSubmit={(e) => e.preventDefault()}
      className="space-y-4"
    >
      <h2 className="text-base font-semibold text-text-primary">
        {appendTo ? "Add assignment" : edit ? "Edit grant" : "Add grant"} ·{" "}
        {policy.clusterId}
      </h2>
      {edit && (
        <p className={hint}>
          Changes to the first allow rule affect every assignment on this
          connection. All other rules remain in effect. Assignments affected ·{" "}
          {edit.grant.assignments
            ?.map((a) => `${a.agentId} v${a.agentRev} · ${a.model}`)
            .join(", ")}
        </p>
      )}
      {edit && <WorkloadApprovalReset grant={edit.grant} />}
      <fieldset className="space-y-4 min-w-0" disabled={busy || checking}>
        <div className={grid}>
          <label className={label}>
            Purpose
            <select
              className={FORM_CONTROL_CLASS}
              value={purpose}
              disabled={!!edit}
              onChange={(e) => {
                const next = e.target.value as Purpose;
                if (
                  targets.length &&
                  logs !== (next === "logs") &&
                  !window.confirm(
                    "Changing resource kind will remove your selected targets. Keep your audience, expiry and approval settings?",
                  )
                )
                  return;
                if (logs !== (next === "logs")) resetPins();
                setAgent("");
                setPurpose(next);
              }}
            >
              {Object.entries(presets).map(([value, info]) => (
                <option key={value} value={value}>
                  {info.name}
                </option>
              ))}
            </select>
          </label>
          {!appendTo && !edit && (
            <label className={label}>
              Connection
              <select
                className={FORM_CONTROL_CLASS}
                value={routeId}
                onChange={(e) => {
                  if (
                    (custom || model) &&
                    !window.confirm(
                      "Discard model, audience, targets and approval settings for this connection?",
                    )
                  )
                    return;
                  onRoute(e.target.value);
                }}
              >
                <option value="">Choose a route</option>
                {settings.connections
                  .filter((c) => c.hasCredential)
                  .map((c) => (
                    <option key={c.id} value={c.id}>
                      {connectionLabel(c)} · v{c.revision}
                    </option>
                  ))}
              </select>
            </label>
          )}
          <label className={label}>
            Published agent
            <select
              className={FORM_CONTROL_CLASS}
              value={agent?.id ?? ""}
              disabled={!!edit}
              onChange={(e) => {
                if (
                  targets.length &&
                  !window.confirm(
                    "Changing agents clears selected targets. Continue?",
                  )
                )
                  return;
                resetPins();
                setAgent(e.target.value);
              }}
            >
              <option value="">Choose an agent</option>
              {options.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.config.name} · v{a.revision}
                </option>
              ))}
            </select>
          </label>
          <label className={label}>
            Model
            <input
              className={FORM_CONTROL_CLASS}
              value={agent?.config.model || model}
              readOnly={!!edit || !!agent?.config.model}
              onChange={(e) => setModel(e.target.value)}
              list="grant-models"
            />
          </label>
          <datalist id="grant-models">
            {settings.capabilities
              .filter(
                (m) =>
                  m.routeId === routeId && m.routeRev === connection?.revision,
              )
              .map((m) => (
                <option key={m.model} value={m.model} />
              ))}
          </datalist>
        </div>
        {logs && !options.length && (
          <p className={hint}>
            In Agents, save a custom Balanced draft with the logs tool and the
            prompt, instructions, output and logs fields. In Cluster grants, use
            Advanced to stage access for its next revision. Before publishing,
            ask the operator to import a trusted report verifying tool support
            for this model and connection revision.
          </p>
        )}
        {!options.length && onAgents && (
          <Button variant="secondary" size="sm" onClick={onAgents}>
            Open Agents
          </Button>
        )}
        {appendTo ? (
          <div className={hint}>
            <p>
              The assignment inherits all existing rules. No shared rules
              change.
            </p>
            {appendTo.rules.map((r) => (
              <p key={JSON.stringify(r)} className="break-words">
                {r.effect} · {r.profile} · {r.actorIds?.join(", ")}{" "}
                {r.groups?.join(", ")} ·{" "}
                {r.targets?.map(targetLabel).join(", ")} ·{" "}
                {r.fields?.join(", ")} · {r.tools?.join(", ")} · level{" "}
                {r.maxLevel ?? 1} ·{" "}
                {r.strict ? "strict" : "investigation consent"} ·{" "}
                {new Date(r.expiresAt).toLocaleString()}
              </p>
            ))}
          </div>
        ) : (
          <>
            <GrantAudience
              clusterId={policy.clusterId}
              self={self}
              selection={audience}
              onChange={setAudience}
            />
            <GrantTargets
              key={JSON.stringify([logs, agent?.id, refresh])}
              clusterId={policy.clusterId}
              kind={logs ? "pods" : "deployments"}
              selected={targets}
              allowedNamespaces={
                agent && !builtinAgentName(agent.id)
                  ? agent.config.namespaces
                  : undefined
              }
              onChange={setTargets}
            />
            <div className={grid}>
              <label className={label}>
                Expires (local time)
                <input
                  className={FORM_CONTROL_CLASS}
                  type="datetime-local"
                  value={expiry}
                  onChange={(e) => setExpiry(e.target.value)}
                />
              </label>
              <label className="flex items-center gap-2 text-sm">
                <input
                  type="checkbox"
                  checked={strict}
                  onChange={(e) => setStrict(e.target.checked)}
                />
                Strict mode · Require approval for every outbound request,
                including retries
              </label>
            </div>
          </>
        )}
        {logs && (
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={ack}
              onChange={(e) => setAck(e.target.checked)}
            />
            I understand selected logs may contain sensitive data and may be
            sent to this provider. Users need permission to read Pod logs.
          </label>
        )}
        <section className="space-y-1 break-words rounded-lg border border-border-subtle p-4 text-sm">
          <h3 className="font-semibold">
            Review access{custom && !appendTo ? " · Customized" : ""}
          </h3>
          <p>
            {destination} · {chosenModel || "No model selected"} ·{" "}
            {agent?.config.name || "No agent selected"}
          </p>
          <p>
            {users.length > 0 && (
              <>
                Only{" "}
                {users
                  .map((id) => (id === self.id ? `${self.username} (me)` : id))
                  .join(", ")}
                .
              </>
            )}
            {groups.length > 0 && (
              <>
                {" "}
                {users.length ? "They must also belong" : "Access is limited"}{" "}
                to{" "}
                {users.length
                  ? "one of these Kubernetes groups"
                  : "members of these Kubernetes groups"}{" "}
                · {groups.join(", ")}.
              </>
            )}
            {!users.length && !groups.length && "No audience selected."}
          </p>
          <p>{pins.map(targetLabel).join(", ") || "No resources selected"}</p>
          {!appendTo && (
            <>
              <p>
                {p.profile} · Level {p.level} ·{" "}
                {p.level === 2
                  ? "Propose changes only. No apply permission."
                  : "Read only."}{" "}
                Sends {p.fields.join(", ")}. Tools include {p.tools.join(", ")}.
              </p>
              <p>
                {strict
                  ? "Approval for every request, including retries."
                  : "Approval per investigation."}{" "}
                {validExpiry && `Expires ${new Date(expiry).toLocaleString()}`}
              </p>
            </>
          )}
          <p className={hint}>
            Secrets are excluded.{" "}
            {!logs &&
              !appendTo &&
              "Related Pods and ReplicaSets are outside this scope. Logs are excluded."}{" "}
            {purpose === "change" &&
              "Reviews live state without sending draft YAML."}
          </p>
        </section>
        {warning && <Alert>{warning}</Alert>}
        {error && <Alert>{error}</Alert>}
        <p className={hint} role="status">
          {checking ? "Rechecking resource identities…" : blocked}
        </p>
        <div className="flex flex-wrap gap-2">
          <Button
            disabled={!!blocked || checking}
            loading={busy}
            onClick={() => void submit()}
          >
            {appendTo ? "Save assignment" : "Save grant"}
          </Button>
          <Button variant="secondary" onClick={cancel}>
            Cancel
          </Button>
          <Button
            variant="ghost"
            onClick={() => {
              if (
                !custom ||
                window.confirm(
                  "Discard the customized audience, targets, expiry and approval settings to enter policy fields manually?",
                )
              )
                onAdvanced();
            }}
          >
            Advanced
          </Button>
        </div>
      </fieldset>
    </form>
  );
}
