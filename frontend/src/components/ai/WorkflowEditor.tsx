import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { PolicySet } from "@/lib/ai-api.ts";
import { WIZARD_INPUT_CLASS as field } from "@/lib/wizard-constants.ts";
import { type PinnedScope, useAIScope } from "@/src/lib/ai-session.ts";
import { protocol, type RemoteTool, useToolList } from "./remote-tools.ts";
import {
  actions,
  caption,
  grid,
  hint,
  sectionTitle,
  ToolConfirmation,
  ToolData,
  ToolPages,
  ToolStatus,
} from "./ToolControls.tsx";
import { WorkflowPages } from "./WorkflowPages.tsx";
import {
  type Definition,
  identifier,
  type Mapping,
  type Result,
  type Revision,
  revisionPath,
  type Step,
  useWorkflowRequest,
} from "./workflow.ts";

export function WorkflowEditor({ policies }: { policies: PolicySet | null }) {
  const scope = useAIScope();
  if (!scope)
    return (
      <p role="alert">Workflows are unavailable for this session or cluster.</p>
    );
  const registration =
    policies?.clusterId === scope.clusterId &&
    policies.generation === scope.generation &&
    policies.bindingId?.trim()
      ? policies
      : null;
  return (
    <Registry
      key={JSON.stringify([
        scope.key,
        registration?.bindingId,
        registration?.revision,
      ])}
      scope={scope}
      registration={registration}
    />
  );
}

const root = "admin/workflows";
interface TestResult {
  workflow: { required: string[]; cost: number };
  results: Result[] | null;
}
function Registry({
  scope,
  registration,
}: {
  scope: PinnedScope;
  registration: PolicySet | null;
}) {
  const { busy, error, run } = useWorkflowRequest(scope);
  const [rows, setRows] = useState<Revision[]>([]);
  const [offset, setOffset] = useState(0);
  const [draft, setDraft] = useState<Definition>();
  const [disable, setDisable] = useState<Revision>();
  const [tested, setTested] = useState<
    TestResult & { definition: Definition }
  >();
  function refresh(page: number, path?: string, payload?: object) {
    setDisable(undefined);
    void run(
      "refresh",
      async (request) => {
        if (path) {
          await request(path, payload);
          setDraft(undefined);
          setTested(undefined);
        }
        const pageRows = await request<Revision[]>(`${root}?offset=${page}`);
        setRows(pageRows ?? []);
        setOffset(page);
      },
      () => setRows([]),
    );
  }
  useEffect(() => {
    void run("load", async (request) =>
      setRows((await request<Revision[]>(`${root}?offset=0`)) ?? []),
    );
  }, [run]);
  function body(definition: Definition) {
    return {
      bindingId: registration?.bindingId,
      generation: registration?.generation,
      definition,
    };
  }
  return (
    <>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className={sectionTitle}>Workflows</h2>
          <p className={hint}>
            Combine reviewed read-only tools for{" "}
            <strong>{scope.clusterId}</strong>. Each step needs separate
            consent.
          </p>
        </div>
        {!draft && (
          <Button
            size="sm"
            disabled={!registration || !!busy}
            onClick={() => {
              setDisable(undefined);
              setDraft({
                id: "",
                version: 1,
                budget: 30,
                actors: [],
                steps: [emptyStep(1)],
              });
            }}
          >
            New workflow
          </Button>
        )}
      </div>
      {!registration && (
        <p role="alert" className="text-warning">
          Refresh AI settings to verify the current cluster registration before
          publishing workflows.
        </p>
      )}
      {draft && registration && (
        <Builder
          initial={draft}
          scope={scope}
          registration={registration}
          busy={!!busy}
          dirty={() => setTested(undefined)}
          test={(definition) => {
            setTested(undefined);
            void run("test", async (request) => {
              const result = await request<TestResult>(
                `${root}/test`,
                body(definition),
              );
              setTested({ ...result, definition });
            });
          }}
          close={() => {
            setDraft(undefined);
            setTested(undefined);
          }}
        />
      )}

      {busy && (
        <p role="status" className={hint}>
          Updating workflows…
        </p>
      )}
      {error && (
        <p role="alert" className="text-warning">
          {error}
        </p>
      )}
      {draft && tested && registration && (
        <section className="space-y-3">
          <h3 className={sectionTitle}>Synthetic results</h3>
          <p role="status" className={hint}>
            {tested.workflow.cost} seconds · {tested.workflow.required.length}{" "}
            {tested.workflow.required.length === 1 ? "tool" : "tools"} · No
            remote requests made. Publishing replaces the active version.
          </p>
          <ToolData data={tested.results ?? []} />
          <Button
            className="mt-4"
            disabled={!!busy}
            onClick={() => refresh(0, root, body(tested.definition))}
          >
            Publish workflow
          </Button>
        </section>
      )}
      <fieldset disabled={!!busy || !!draft} className="min-w-0 space-y-3">
        <div className={actions}>
          <h3 className={sectionTitle}>Version history</h3>
          <Button size="sm" variant="ghost" onClick={() => refresh(offset)}>
            Refresh history
          </Button>
        </div>
        {!rows.length && !busy && !error && (
          <p className={hint}>
            {offset ? "No older versions." : "No workflows published yet."}
          </p>
        )}
        {rows.map((r) => (
          <details
            key={r.id + r.version + r.state}
            className="border-t border-border-subtle pt-3"
          >
            <summary className="cursor-pointer text-sm">
              <strong>
                {r.id} v{r.version}
              </strong>{" "}
              · {r.state} · {r.steps.length}{" "}
              {r.steps.length === 1 ? "step" : "steps"} · {r.budget}s
            </summary>
            <div className="mt-3 space-y-3">
              <p className={hint}>
                Published by {r.reviewer} on{" "}
                {new Date(r.createdAt).toLocaleString()} · Accounts{" "}
                {r.actors.join(", ")}
              </p>
              <ToolData data={r.steps} />
              <div className={actions}>
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={!registration}
                  onClick={() => {
                    setDisable(undefined);
                    setDraft({
                      id: r.id,
                      version:
                        Math.max(
                          ...rows
                            .filter((row) => row.id === r.id)
                            .map((row) => row.version),
                        ) + 1,
                      actors: r.actors,
                      budget: r.budget,
                      steps: r.steps,
                    });
                  }}
                >
                  Reuse revision
                </Button>
                {r.state === "active" &&
                  (disable === r ? (
                    <ToolConfirmation
                      message={`Disable ${r.id} v${r.version} for all users?`}
                      confirm="Confirm disable"
                      cancel={() => setDisable(undefined)}
                      accept={() =>
                        refresh(
                          offset,
                          `${root}/${revisionPath(r)}/disable`,
                          {},
                        )
                      }
                    />
                  ) : (
                    <Button
                      variant="danger"
                      size="sm"
                      onClick={() => setDisable(r)}
                    >
                      Disable workflow
                    </Button>
                  ))}
              </div>
            </div>
          </details>
        ))}
        <WorkflowPages
          label="Version pages"
          offset={offset}
          count={rows.length}
          load={refresh}
        />
      </fieldset>
    </>
  );
}
function emptyStep(index: number): Step {
  return {
    id: `step-${index}`,
    timeout: 10,
    digest: "",
    toolId: "",
    inputs: {},
  };
}

function Builder({
  initial,
  scope,
  registration,
  busy,
  dirty,
  test,
  close,
}: {
  initial: Definition;
  scope: PinnedScope;
  registration: PolicySet;
  busy: boolean;
  dirty: () => void;
  test: (definition: Definition) => void;
  close: () => void;
}) {
  const list = useToolList(scope, true);
  const [steps, setSteps] = useState(initial.steps);
  const [error, setError] = useState("");
  // Retain only selected tools when paging. A refreshed page replaces its old entries.
  const [selected, setSelected] = useState<RemoteTool[]>([]);
  useEffect(() => {
    if (!list.rows) return;
    const page = list.rows;
    setSelected((prior) =>
      [
        ...page,
        ...prior.filter((t) => !page.some((row) => row.id === t.id)),
      ].filter((t) =>
        steps.some((s) => s.toolId === t.id && s.digest === t.digest),
      ),
    );
  }, [list.rows, steps]);
  const tools = [
    ...(list.rows ?? []),
    ...selected.filter((t) => !list.rows?.some((row) => row.id === t.id)),
  ].filter((t) => t.state === "active" && t.protocol === protocol);
  const resolved = steps.map((s) =>
    tools.find((t) => t.id === s.toolId && t.digest === s.digest),
  );
  const cost = steps.reduce((n, s) => n + s.timeout, 0);
  function update(next: Step[]) {
    dirty();
    setError("");
    setSteps(next);
  }
  return (
    <form
      autoComplete="off"
      onChange={dirty}
      onSubmit={(event) => {
        event.preventDefault();
        const data = new FormData(event.currentTarget);
        const actors = String(data.get("actors"))
          .split(/\r?\n/)
          .map((s) => s.trim())
          .filter(Boolean);
        const budget = Number(data.get("budget"));
        if (new Set(steps.map((s) => s.id)).size !== steps.length)
          return setError("Use a unique ID for every step.");
        if (cost > budget)
          return setError("Increase the budget or reduce step timeouts.");
        if (
          !actors.length ||
          resolved.some(
            (t) =>
              !t ||
              actors.some(
                (a) =>
                  !t.serverActors?.includes(a) || !t.toolActors?.includes(a),
              ),
          )
        )
          return setError(
            "Every account must be approved for each tool and its server.",
          );
        setError("");
        test({
          id: String(data.get("id")),
          version: Number(data.get("version")),
          actors,
          budget,
          steps,
        });
      }}
    >
      <fieldset
        disabled={busy}
        className="min-w-0 space-y-4 rounded-lg border border-border-primary bg-base p-4"
      >
        <h3 className={sectionTitle}>Workflow builder</h3>
        <p className={hint}>
          Registration {registration.bindingId} · Generation{" "}
          {registration.generation}. Use lowercase IDs starting with a letter,
          with digits and hyphens allowed. Publish consecutive versions starting
          at 1.
        </p>
        <div className={grid}>
          <label className={caption}>
            Workflow ID
            <input
              name="id"
              className={field}
              defaultValue={initial.id}
              required
              pattern={identifier}
              maxLength={48}
            />
          </label>
          <label className={caption}>
            Version
            <input
              name="version"
              className={field}
              defaultValue={initial.version}
              required
              type="number"
              min={1}
              max={2147483647}
            />
          </label>
          <label className={caption}>
            Budget (seconds)
            <input
              name="budget"
              className={field}
              defaultValue={initial.budget}
              required
              type="number"
              min={1}
              max={300}
            />
          </label>
          <label className={caption}>
            Account IDs
            <textarea
              name="actors"
              className={field}
              defaultValue={initial.actors.join("\n")}
              required
              rows={2}
              placeholder="One approved ID per line"
            />
          </label>
        </div>
        <p className={hint}>
          Participants can see literal values. Use only non-sensitive integers
          and booleans, or map an earlier output with the same type.
        </p>
        <ToolStatus list={list} />
        {!tools.length && list.rows && (
          <p className={hint}>
            No active tools on this page. Approve a tool in Tools or check older
            reviews.
          </p>
        )}
        <ToolPages list={list} />
        {steps.map((step, index) => {
          const title = `Step ${index + 1}`;
          const tool = resolved[index];
          const patch = (values: Partial<Step>) =>
            update(
              steps.map((s, i) => (i === index ? { ...s, ...values } : s)),
            );
          return (
            <fieldset
              key={title}
              className="min-w-0 space-y-3 border-t border-border-subtle pt-2"
            >
              <legend className="pr-3 font-semibold">{title}</legend>
              <div className={grid}>
                <label className={caption}>
                  {title} ID
                  <input
                    className={field}
                    required
                    pattern={identifier}
                    maxLength={48}
                    value={step.id}
                    onChange={(e) => patch({ id: e.target.value })}
                  />
                </label>
                <label className={caption}>
                  {title} timeout (seconds)
                  <input
                    className={field}
                    type="number"
                    required
                    min={1}
                    max={15}
                    value={step.timeout || ""}
                    onChange={(e) => patch({ timeout: Number(e.target.value) })}
                  />
                </label>
              </div>
              <label className={caption}>
                {title} tool
                <select
                  className={field}
                  required
                  value={tool?.id ?? ""}
                  onChange={(e) => {
                    const t = tools.find((t) => t.id === e.target.value);
                    patch({
                      toolId: t?.id ?? "",
                      digest: t?.digest ?? "",
                      inputs: {},
                    });
                  }}
                >
                  <option value="">Select a reviewed tool</option>
                  {tools.map((t) => (
                    <option key={t.id} value={t.id}>
                      {t.name} · {t.serverName} {t.serverVersion} · {t.endpoint}
                    </option>
                  ))}
                </select>
              </label>
              {step.toolId && !tool && (
                <p className="text-warning">
                  Tool {step.toolId} is unavailable on this page. Check older
                  reviews or choose another tool.
                </p>
              )}
              {tool && (
                <>
                  <p className={hint}>
                    <code>{tool.endpoint}</code> · SHA-256{" "}
                    <code>{tool.digest}</code>
                  </p>
                  <p className={hint}>
                    Approved accounts ·{" "}
                    {tool.toolActors
                      ?.filter((a) => tool.serverActors?.includes(a))
                      .join(", ")}
                  </p>
                  {Object.entries(tool.definition.inputSchema.properties).map(
                    ([name, { type }]) => {
                      const options = resolved
                        .slice(0, index)
                        .flatMap((prior, i) =>
                          Object.entries(
                            prior?.definition.outputSchema.properties ?? {},
                          )
                            .filter(([, f]) => f.type === type)
                            .map(([field]) => ({ from: steps[i].id, field })),
                        );
                      return (
                        <Input
                          key={name}
                          label={`${title} ${name}`}
                          type={type}
                          options={options}
                          mapping={step.inputs[name]}
                          change={(value) => {
                            const inputs = { ...step.inputs };
                            if (value) inputs[name] = value;
                            else delete inputs[name];
                            patch({ inputs });
                          }}
                        />
                      );
                    },
                  )}
                  <p className={hint}>
                    Outputs ·{" "}
                    {Object.entries(tool.definition.outputSchema.properties)
                      .map(([name, f]) => `${name} (${f.type})`)
                      .join(", ") || "None"}
                  </p>
                </>
              )}
              {steps.length > 1 && (
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() => update(steps.filter((s) => s !== step))}
                >
                  Remove step {index + 1}
                </Button>
              )}
            </fieldset>
          );
        })}
        {error && (
          <p role="alert" className="text-warning">
            {error}
          </p>
        )}
        <p className={hint}>
          {cost} seconds reserved · Synthetic tests use sample outputs and never
          contact the tools.
        </p>
        <div className={actions}>
          <Button
            size="sm"
            variant="secondary"
            disabled={steps.length >= 20}
            onClick={() => update([...steps, emptyStep(steps.length + 1)])}
          >
            Add step
          </Button>
          <Button
            size="sm"
            type="submit"
            disabled={!list.rows || list.busy || resolved.some((t) => !t)}
          >
            Test workflow
          </Button>
          <Button size="sm" variant="ghost" onClick={close}>
            Discard draft
          </Button>
        </div>
      </fieldset>
    </form>
  );
}

function Input({
  label,
  type,
  options,
  mapping,
  change,
}: {
  label: string;
  type: "boolean" | "integer";
  options: { from: string; field: string }[];
  mapping?: Mapping;
  change: (value?: Mapping) => void;
}) {
  const source =
    mapping && "from" in mapping
      ? `${mapping.from}.${mapping.field}`
      : "literal";
  const literal = mapping && "value" in mapping ? String(mapping.value) : "";
  const missing =
    source !== "literal" &&
    !options.some((o) => `${o.from}.${o.field}` === source);
  const set = (raw: string) =>
    change(
      raw === ""
        ? undefined
        : { value: type === "integer" ? Number(raw) : raw === "true" },
    );
  return (
    <div className={grid}>
      <label className={caption}>
        {label} source
        <select
          className={field}
          required
          value={missing ? "" : source}
          onChange={(e) =>
            change(
              options.find((o) => `${o.from}.${o.field}` === e.target.value),
            )
          }
        >
          {missing && <option value="">Missing · {source}</option>}
          <option value="literal">Literal ({type})</option>
          {options.map((o) => {
            const id = `${o.from}.${o.field}`;
            return (
              <option key={id} value={id}>
                {id}
              </option>
            );
          })}
        </select>
      </label>
      {source === "literal" && (
        <label className={caption}>
          {label}
          {type === "boolean" ? (
            <select
              className={field}
              value={literal}
              required
              onChange={(e) => set(e.target.value)}
            >
              <option value="">Choose…</option>
              <option value="true">true</option>
              <option value="false">false</option>
            </select>
          ) : (
            <input
              className={field}
              type="number"
              min={Number.MIN_SAFE_INTEGER}
              max={Number.MAX_SAFE_INTEGER}
              value={literal}
              required
              onChange={(e) => set(e.target.value)}
            />
          )}
        </label>
      )}
    </div>
  );
}
