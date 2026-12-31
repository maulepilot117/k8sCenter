import { type FormEvent, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { type AISettings, builtinAgentName } from "@/lib/ai-api.ts";
import {
  type AgentRevision,
  agentConfig,
  connectionLabel,
  effectiveTools,
  type Tool,
  type ToolRef,
  useEditorRequest,
} from "@/lib/ai-editors.ts";
import { apiGet, apiPost } from "@/lib/api.ts";
import { FORM_CONTROL_CLASS as input } from "@/lib/wizard-constants.ts";
import { showToast } from "@/src/lib/toast-store.ts";

interface Props {
  settings: AISettings;
  reload: () => void;
}
const path = "/v1/ai/admin/agents/";
const heading = "text-base font-semibold text-text-primary";
const label =
  "flex min-w-0 flex-col gap-1.5 text-sm font-medium text-text-secondary";
const note = "text-sm text-text-secondary";
const toolKey = (tool: ToolRef) => `${tool.id} v${tool.version}`;
const outputLimit = (tokens?: number) =>
  tokens
    ? `${tokens.toLocaleString("en-US")} output ${tokens === 1 ? "token" : "tokens"}`
    : "Automatic output limit";

export function AgentEditor({
  settings,
  reload,
  moreTools = false,
}: Props & { moreTools?: boolean }) {
  const { run, error, busy, setError } = useEditorRequest();
  const [edit, setEdit] = useState<AgentRevision | null>();
  const [disable, setDisable] = useState<string>();
  const [history, setHistory] = useState<AgentRevision>();
  function saveAgent(source: AgentRevision, action: "clone" | "disable") {
    const clone = action === "clone";
    const id = clone ? crypto.randomUUID() : source.id;
    const body = clone
      ? { expectedRev: 0, sourceId: source.id, sourceRev: source.activeRev }
      : { expectedRev: source.revision };
    void run(
      (signal) =>
        apiPost(
          `${path + encodeURIComponent(id)}/${action}`,
          { ...body, operationId: crypto.randomUUID() },
          signal,
        ),
      () => {
        setDisable(undefined);
        showToast(
          clone ? "Agent cloned as a draft." : "Agent disabled.",
          "success",
        );
        reload();
      },
    );
  }
  if (edit !== undefined)
    return (
      <AgentForm
        settings={settings}
        reload={reload}
        agent={edit}
        close={() => setEdit(undefined)}
      />
    );
  if (history)
    return (
      <AgentHistory
        settings={settings}
        reload={reload}
        agent={history}
        close={() => setHistory(undefined)}
      />
    );
  return (
    <section className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className={heading}>Agents</h2>
          <p className={note}>
            Clone a published version or create a draft for this cluster.
          </p>
        </div>
        <Button
          disabled={busy || !!disable || !settings.policies}
          onClick={() => {
            setError("");
            setEdit(null);
          }}
        >
          New agent
        </Button>
      </div>
      {error && (
        <div role="alert">
          <Alert>{error}</Alert>
        </div>
      )}
      <div className="overflow-x-auto rounded-lg border border-border-primary">
        <table className="w-full text-left text-sm">
          <thead className="max-sm:sr-only bg-surface text-xs text-text-secondary">
            <tr>
              <th className="p-3">Agent</th>
              <th className="p-3">Revision</th>
              <th className="p-3">Limits</th>
              <th className="p-3 text-right">Actions</th>
            </tr>
          </thead>
          <tbody className="max-sm:block">
            {settings.agents.map((a) => {
              const builtIn = !!builtinAgentName(a.id);
              // A reference on a later page is not a removed tool. Do not
              // initialize editable fields from an incomplete set of refs.
              const pendingTools =
                moreTools &&
                a.config.tools?.some(
                  (ref) =>
                    !settings.tools.some((t) => toolKey(t) === toolKey(ref)),
                );
              const other =
                !!a.config.bindingId &&
                (a.config.bindingId !== settings.policies?.bindingId ||
                  a.config.clusterId !== settings.policies?.clusterId);
              return (
                <tr
                  key={a.id}
                  className="border-t border-border-primary max-sm:grid max-sm:grid-cols-2 max-sm:items-center"
                >
                  <td className="max-w-72 break-words p-3 max-sm:col-span-2 max-sm:pb-0">
                    <strong>{a.config.name}</strong>
                    <p className="mt-1 text-xs text-text-muted">
                      {builtIn
                        ? "Built-in"
                        : a.config.clusterId || "Unassigned"}
                    </p>
                  </td>
                  <td className="p-3">
                    <span className="capitalize">{a.state}</span> · v
                    {a.revision}
                    {a.activeRev > 0 && a.activeRev !== a.revision && (
                      <p className="text-xs text-text-muted">
                        Active v{a.activeRev}
                      </p>
                    )}
                  </td>
                  <td className="whitespace-nowrap p-3">
                    Level {a.config.maxLevel}
                    <p className="text-xs text-text-muted">
                      {a.config.maxCalls} calls ·{" "}
                      {a.config.maxSeconds === 0
                        ? "No active time limit"
                        : `${a.config.maxSeconds}s active`}
                    </p>
                    <p className="text-xs text-text-muted">
                      {outputLimit(a.config.maxOutputTokens)}
                    </p>
                  </td>
                  <td className="p-3 max-sm:col-span-2 max-sm:pt-0">
                    <div className="flex flex-wrap gap-2 sm:justify-end">
                      {disable === a.id ? (
                        <>
                          <p className="w-full text-right text-xs">
                            Stop current runs and invalidate approvals?
                          </p>
                          <Button
                            size="sm"
                            loading={busy}
                            variant="danger"
                            onClick={() => saveAgent(a, "disable")}
                          >
                            Confirm disable
                          </Button>
                          <Button
                            size="sm"
                            disabled={busy}
                            variant="secondary"
                            onClick={() => setDisable(undefined)}
                          >
                            Cancel
                          </Button>
                        </>
                      ) : (
                        <>
                          {!builtIn && !other && (
                            <Button
                              size="sm"
                              disabled={busy || !!disable || pendingTools}
                              title={
                                pendingTools
                                  ? "Load more tools to resolve this revision"
                                  : undefined
                              }
                              variant="secondary"
                              onClick={() => {
                                setError("");
                                setEdit(a);
                              }}
                            >
                              Edit
                            </Button>
                          )}
                          {a.activeRev > 0 && (
                            <Button
                              size="sm"
                              disabled={busy || !!disable}
                              variant="secondary"
                              onClick={() => saveAgent(a, "clone")}
                            >
                              Clone
                            </Button>
                          )}
                          <Button
                            size="sm"
                            disabled={busy || !!disable}
                            variant="ghost"
                            onClick={() => {
                              setError("");
                              setHistory(a);
                            }}
                          >
                            History
                          </Button>
                          {a.activeRev > 0 && (
                            <Button
                              size="sm"
                              disabled={busy || !!disable}
                              variant="ghost"
                              onClick={() => {
                                setError("");
                                setDisable(a.id);
                              }}
                            >
                              Disable
                            </Button>
                          )}
                        </>
                      )}
                    </div>
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
      <ToolCatalog tools={settings.tools} />
    </section>
  );
}

function ToolCatalog({ tools }: { tools: Tool[] }) {
  return (
    <section>
      <h2 className={heading}>Tool registry</h2>
      <p className={note}>
        Inspect the reviewed schemas. Listing a tool does not grant access or
        enable collection.
      </p>
      <div className="mt-3 grid gap-2 lg:grid-cols-2">
        {tools.map((t) => (
          <details
            key={toolKey(t)}
            className="min-w-0 self-start rounded-lg border border-border-primary p-3 text-sm"
          >
            <summary className="cursor-pointer font-medium">
              {toolKey(t)}{" "}
              <span className="font-normal text-text-secondary">
                · {t.effect}
              </span>
            </summary>
            <p className="my-2 text-xs text-text-secondary">
              Field {t.field} · {t.verbs?.join(", ")} · {t.maxBytes} bytes ·{" "}
              {t.maxSeconds}s
            </p>
            <p className={note}>
              Destinations {t.destinations?.join(", ") || "None"}
            </p>
            <pre className="mt-2 max-h-64 overflow-auto rounded bg-surface p-2 text-xs">
              {JSON.stringify(
                { input: t.inputSchema, output: t.outputSchema },
                null,
                2,
              )}
            </pre>
          </details>
        ))}
      </div>
    </section>
  );
}

function AgentHistory({
  settings,
  agent,
  close,
  reload,
}: Props & { agent: AgentRevision; close: () => void }) {
  const { run, busy, error } = useEditorRequest();
  const [rows, setRows] = useState([agent]);
  const [rollback, setRollback] = useState<number>();
  const url = path + encodeURIComponent(agent.id);
  function loadHistory() {
    void run(
      (signal) =>
        apiGet<AgentRevision[]>(
          `${url}/revisions?limit=25&offset=${rows.length}`,
          signal,
        ),
      ({ data }) => {
        // Never splice a new head into the history snapshot under review.
        if (
          data?.length &&
          data[0].revision === rows[rows.length - 1].revision - 1
        )
          setRows([...rows, ...data]);
        else {
          showToast("Agent history changed. Reload and try again.", "info");
          reload();
        }
      },
    );
  }
  return (
    <section className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className={heading}>{agent.config.name} history</h2>
        <Button variant="secondary" disabled={busy} onClick={close}>
          Back to agents
        </Button>
      </div>
      {error && (
        <div role="alert">
          <Alert>{error}</Alert>
        </div>
      )}
      {rows.map((a) => (
        <article
          key={a.revision}
          className="min-w-0 rounded-lg border border-border-primary p-4"
        >
          <h3 className="text-sm font-semibold">
            v{a.revision} · {a.action} · {a.state}
          </h3>
          <p className="mt-1 break-all text-xs text-text-muted">
            {a.publisherId} · {new Date(a.createdAt).toLocaleString()}
          </p>
          <p className="my-2 text-sm">
            {a.changed
              ?.map((field) =>
                field === "maxOutputTokens"
                  ? outputLimit(a.config.maxOutputTokens)
                  : field,
              )
              .join(", ") || "No changed fields"}
          </p>
          <details>
            <summary className="cursor-pointer text-sm">
              View configuration
            </summary>
            <pre className="max-h-72 overflow-auto p-2 text-xs">
              {JSON.stringify(a.config, null, 2)}
            </pre>
          </details>
          {a.state === "published" &&
            a.revision !== agent.activeRev &&
            (!a.config.bindingId ||
              a.config.bindingId === settings.policies?.bindingId) && (
              <div className="mt-3 flex flex-wrap gap-2">
                {rollback === a.revision ? (
                  <>
                    <p className="w-full text-sm">
                      Publish this configuration as v{agent.revision + 1}?
                      Current grants and permissions will be checked again.
                    </p>
                    <Button
                      size="sm"
                      loading={busy}
                      onClick={() =>
                        void run(
                          (signal) =>
                            apiPost(
                              `${url}/rollback`,
                              {
                                operationId: crypto.randomUUID(),
                                expectedRev: agent.revision,
                                sourceRev: a.revision,
                              },
                              signal,
                            ),
                          () => {
                            showToast("New revision published.", "success");
                            close();
                            reload();
                          },
                        )
                      }
                    >
                      Confirm rollback
                    </Button>
                    <Button
                      size="sm"
                      variant="secondary"
                      disabled={busy}
                      onClick={() => setRollback(undefined)}
                    >
                      Cancel
                    </Button>
                  </>
                ) : (
                  <Button
                    size="sm"
                    variant="secondary"
                    disabled={busy}
                    onClick={() => setRollback(a.revision)}
                  >
                    Roll back
                  </Button>
                )}
              </div>
            )}
        </article>
      ))}
      {rows[rows.length - 1].revision > 1 && (
        <Button variant="secondary" loading={busy} onClick={loadHistory}>
          Load earlier revisions
        </Button>
      )}
    </section>
  );
}

// Keep the agent configuration as a draft until the operator explicitly saves or tests it.
function AgentForm({
  settings,
  agent,
  close,
  reload,
}: Props & { agent: AgentRevision | null; close: () => void }) {
  const { run, busy, error, setError } = useEditorRequest();
  const [id] = useState(() => agent?.id ?? crypto.randomUUID());
  const [preview, setPreview] = useState("");
  const [action, setAction] = useState<"publish" | "live">();
  const policy = settings.policies;
  const next = (agent?.revision ?? 0) + 1;
  const initial = agent?.config ?? agentConfig();
  const [profile, setProfile] = useState(initial.profile || "balanced");
  const [route, setRoute] = useState(`${initial.routeId}@${initial.routeRev}`);
  const routes = settings.connections.filter(
    (c) => c.shared && c.hasCredential,
  );
  const selected = routes.find((c) => `${c.id}@${c.revision}` === route);
  const [refs, setRefs] = useState(initial.tools ?? []);
  const [fields, setFields] = useState(() =>
    initial.fields?.length
      ? initial.fields.join(", ")
      : settings.tools
          .filter((t) => refs.some((r) => toolKey(r) === toolKey(t)))
          .map((t) => t.field)
          .join(", "),
  );
  const eligible = effectiveTools(
    { ...initial, tools: refs, fields: listValues(fields) },
    settings.tools,
  );
  const models = settings.capabilities.filter(
    (m) => m.routeId === selected?.id && m.routeRev === selected.revision,
  );
  const missing = initial.routeId && !selected;
  function saveAgent(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!policy || !selected || eligible.length !== refs.length) return;
    const submitter = (e.nativeEvent as SubmitEvent).submitter;
    const intent = submitter?.getAttribute("value") ?? "draft";
    if (intent === "live" || intent === "publish") {
      if (action !== intent) {
        setAction(intent);
        return;
      }
    }
    const data = new FormData(e.currentTarget);
    const value = (k: string) => String(data.get(k) ?? "").trim();
    const config = {
      name: value("name"),
      description: value("description"),
      instructions: value("instructions"),
      clusterId: policy.clusterId,
      bindingId: policy.bindingId,
      routeId: selected.id,
      routeRev: selected.revision,
      model: value("model"),
      profile,
      groups: listValues(value("groups"), "\n"),
      actorIds: listValues(value("actorIds"), "\n"),
      fields: listValues(fields),
      namespaces: listValues(value("namespaces")),
      memorySources: [],
      tools: refs,
      maxLevel: Number(value("maxLevel")),
      maxCalls: Number(value("maxCalls")),
      maxSeconds: Number(value("maxSeconds")),
      maxOutputTokens: Number(value("maxOutputTokens")),
      maxBytes: Number(value("maxBytes")),
    };
    if (!config.actorIds.length && !config.groups.length) {
      setError("Choose at least one user or group.");
      return;
    }
    const url = `${path + encodeURIComponent(id)}/`;
    const body = {
      expectedRev: next - 1,
      operationId: crypto.randomUUID(),
      config,
    };
    setAction(undefined);
    setPreview("");
    if (intent === "test" || intent === "live") {
      const live = intent === "live";
      void run(
        (signal) =>
          apiPost<{ checkedTargets: number; strict: boolean }>(
            `${url}test`,
            { ...body, live },
            { signal, clusterId: policy.clusterId },
          ),
        ({ data }) =>
          setPreview(
            live
              ? "Read access confirmed for " +
                  data.checkedTargets +
                  " targets. " +
                  (data.strict ? "Strict consent required." : "")
              : "Synthetic check passed. No cluster data was read or sent.",
          ),
      );
      return;
    }
    const publish = intent === "publish";
    void run(
      (signal) =>
        apiPost(url + (publish ? "publish" : "draft"), body, {
          signal,
          clusterId: policy.clusterId,
        }),
      () => {
        showToast(publish ? "Agent published." : "Draft saved.", "success");
        close();
        reload();
      },
    );
  }
  return (
    <form
      className="flex flex-col gap-4"
      autoComplete="off"
      onSubmit={saveAgent}
      onChange={() => {
        setPreview("");
        setAction(undefined);
        setError("");
      }}
    >
      <div>
        <h2 className={heading}>
          {agent ? "Edit agent" : "New agent"} · v{next}
        </h2>
        <p className="mt-1 break-all font-mono text-xs text-text-muted">{id}</p>
      </div>
      <fieldset disabled={busy} className="grid min-w-0 gap-4 md:grid-cols-2">
        <label className={label}>
          Name
          <input
            className={input}
            name="name"
            required
            maxLength={128}
            defaultValue={initial.name}
          />
        </label>
        <label className={label}>
          Description
          <input
            className={input}
            name="description"
            required
            maxLength={1024}
            defaultValue={initial.description}
          />
        </label>
        <label className={`${label} md:col-span-2`}>
          Instructions
          <textarea
            className={input}
            rows={3}
            name="instructions"
            required
            maxLength={8192}
            defaultValue={initial.instructions}
          />
        </label>
        <label className={label}>
          Shared connection
          <select
            className={input}
            required
            value={selected ? route : ""}
            onChange={(e) => setRoute(e.target.value)}
          >
            <option value="">
              {missing
                ? "Previous revision unavailable"
                : "Select a shared connection"}
            </option>
            {routes.map((c) => (
              <option key={c.id} value={`${c.id}@${c.revision}`}>
                {connectionLabel(c)} · v{c.revision}
              </option>
            ))}
          </select>
        </label>
        <label className={label}>
          Model
          <input
            key={route}
            className={input}
            required
            name="model"
            list="agent-models"
            defaultValue={
              route === `${initial.routeId}@${initial.routeRev}`
                ? initial.model
                : ""
            }
          />
          <datalist id="agent-models">
            {models.map((m) => (
              <option key={m.model} value={m.model} />
            ))}
          </datalist>
        </label>
        {!routes.length && (
          <p className={`${note} md:col-span-2`}>
            Configure a shared connection with a key before saving.
          </p>
        )}
        <h3 className={`${heading} md:col-span-2`}>
          Audience and scope · {policy?.clusterId}
        </h3>
        <p className={`${note} md:col-span-2`}>
          Enter one user or group per line. If you specify both users and
          groups, users must match both lists.
        </p>
        <label className={label}>
          User IDs
          <textarea
            className={input}
            name="actorIds"
            defaultValue={initial.actorIds?.join("\n")}
          />
        </label>
        <label className={label}>
          Groups
          <textarea
            className={input}
            name="groups"
            defaultValue={initial.groups?.join("\n")}
          />
        </label>
        <label className={label}>
          Namespaces (comma-separated)
          <input
            className={input}
            required
            name="namespaces"
            defaultValue={initial.namespaces?.join(", ")}
          />
        </label>
        <label className={label}>
          Data profile
          <select
            className={input}
            value={profile}
            onChange={(e) => setProfile(e.target.value)}
          >
            <option value="restricted">Restricted</option>
            <option value="balanced">Balanced</option>
            <option value="extended">Extended</option>
          </select>
        </label>
        <label className={`${label} md:col-span-2`}>
          Allowed fields
          <input
            className={input}
            required
            value={fields}
            onChange={(e) => setFields(e.target.value)}
            placeholder="status, event, graph"
          />
        </label>
        <h3 className={`${heading} md:col-span-2`}>Effective tools</h3>
        <p className={`${note} md:col-span-2`}>
          {eligible.length} of {refs.length} selected tools match your fields
          and schema versions. Grants and Kubernetes permissions may narrow
          access further.
        </p>
        {settings.tools.map((t) => (
          <label key={toolKey(t)} className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={refs.some((r) => toolKey(r) === toolKey(t))}
              onChange={(e) =>
                setRefs(
                  e.target.checked
                    ? [
                        ...refs.filter((r) => r.id !== t.id),
                        { id: t.id, version: t.version },
                      ]
                    : refs.filter((r) => r.id !== t.id),
                )
              }
            />
            {toolKey(t)} <span className="text-text-muted">· {t.field}</span>
          </label>
        ))}
        {refs
          .filter((r) => !settings.tools.some((t) => toolKey(t) === toolKey(r)))
          .map((r) => (
            <Button
              key={toolKey(r)}
              variant="secondary"
              onClick={() => {
                setRefs(refs.filter((x) => x !== r));
                setAction(undefined);
                setPreview("");
              }}
            >
              Remove unavailable {toolKey(r)}
            </Button>
          ))}
        <h3 className={`${heading} md:col-span-2`}>Run limits</h3>
        <label className={label}>
          Maximum level
          <select
            className={input}
            name="maxLevel"
            defaultValue={initial.maxLevel}
          >
            <option value={1}>1 · Investigate</option>
            <option value={2}>2 · Propose changes</option>
            <option value={3}>3 · Approved changes</option>
          </select>
        </label>
        <label className={label}>
          Tool calls
          <input
            name="maxCalls"
            type="number"
            min={1}
            max={64}
            defaultValue={initial.maxCalls}
            required
            className={input}
          />
        </label>
        <label className={label}>
          Active time limit (seconds)
          <input
            name="maxSeconds"
            type="number"
            min={0}
            max={900}
            defaultValue={initial.maxSeconds}
            required
            className={input}
            aria-describedby="agent-time-help"
          />
          <span id="agent-time-help" className="text-xs font-normal">
            Set 0 for no active time limit, or 1–900 seconds. Time pauses during
            approval and between turns. Session expiry still applies.
          </span>
        </label>
        <label className={label}>
          Output token limit
          <input
            name="maxOutputTokens"
            type="number"
            min={0}
            max={16384}
            step={1}
            defaultValue={initial.maxOutputTokens ?? 0}
            required
            className={input}
            aria-describedby="agent-output-help"
          />
          <span id="agent-output-help" className="text-xs font-normal">
            Set 0 for automatic (4,096 tokens for LM Studio, 1,024 for other
            providers) or enter 1–16,384. The limit cannot exceed half the
            model’s context window.
          </span>
        </label>
        <label className={label}>
          Byte limit
          <input
            name="maxBytes"
            type="number"
            min={1}
            max={1048576}
            defaultValue={initial.maxBytes}
            required
            className={input}
          />
        </label>
      </fieldset>
      <p className={note}>
        Save a draft first. In Cluster grants, stage access for the next
        revision and verify the model before publishing. Tests never contact a
        provider.
      </p>
      {eligible.length !== refs.length && (
        <Alert variant="warning">
          Add the required fields or deselect the unmatched tools.
        </Alert>
      )}
      {error && (
        <div role="alert">
          <Alert>{error}</Alert>
        </div>
      )}
      {preview && (
        <div role="status">
          <Alert variant="success">{preview}</Alert>
        </div>
      )}
      {action && (
        <Alert variant="warning">
          {action === "live"
            ? "Read the granted Kubernetes objects using your current permissions?"
            : `Activate revision ${next} for the configured audience?`}
        </Alert>
      )}
      <fieldset disabled={busy} className="flex flex-wrap gap-2">
        <Button
          type="submit"
          value="draft"
          disabled={!selected || refs.length !== eligible.length}
        >
          Save draft
        </Button>
        <Button
          type="submit"
          value="test"
          variant="secondary"
          disabled={!selected || refs.length !== eligible.length}
        >
          Synthetic test
        </Button>
        <Button
          type="submit"
          value="live"
          variant="secondary"
          disabled={!selected || refs.length !== eligible.length}
        >
          {action === "live" ? "Confirm read" : "Live test"}
        </Button>
        <Button
          type="submit"
          value="publish"
          variant="secondary"
          disabled={!selected || refs.length !== eligible.length}
        >
          {action === "publish" ? "Confirm publish" : "Publish"}
        </Button>
        <Button variant="ghost" onClick={close}>
          Cancel
        </Button>
      </fieldset>
    </form>
  );
}
function listValues(value: string, separator = ",") {
  return [
    ...new Set(
      value
        .split(separator)
        .map((v) => v.trim())
        .filter(Boolean),
    ),
  ];
}
