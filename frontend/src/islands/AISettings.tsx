import { type FormEvent, useEffect, useMemo, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import {
  adminCatalogPage,
  builtinAgentName,
  changeRetention,
  checkModel,
  createBudget,
  type Grant,
  loadAISettings,
  modelCatalog,
  type PolicyRule,
  type PolicySet,
  replaceGrants,
  type AISettings as Settings,
  settingsError,
  type Usage,
} from "@/lib/ai-api.ts";
import {
  type AgentRevision,
  connectionLabel,
  useEditorRequest,
} from "@/lib/ai-editors.ts";
import { ApiError, apiGet } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import { AccessReview } from "@/src/components/ai/AccessReview.tsx";
import { AgentDefaults } from "@/src/components/ai/AgentDefaults.tsx";
import { AgentEditor } from "@/src/components/ai/AgentEditor.tsx";
import { AIOperations } from "@/src/components/ai/AIOperations.tsx";
import { Connections } from "@/src/components/ai/Connections.tsx";
import { confirmDiscard as discard } from "@/src/components/ai/confirmDiscard.ts";
import {
  type GrantSelection,
  GrantSetup,
  guidedEdit,
  hasGuidedAgent,
  replaceSharedRule,
  type SetupPick,
  WorkloadApprovalReset,
} from "@/src/components/ai/GrantSetup.tsx";
import { MemoryPanel } from "@/src/components/ai/MemoryPanel.tsx";
import { ModelHome } from "@/src/components/ai/ModelHome.tsx";
import { ModelSetup } from "@/src/components/ai/ModelSetup.tsx";
import { SetupChecklist } from "@/src/components/ai/SetupChecklist.tsx";
import {
  type Choice,
  currencyMicros,
  emptyChoice,
  setupFor,
  showMoney,
} from "@/src/components/ai/setup.ts";
import { ToolRegistry } from "@/src/components/ai/ToolRegistry.tsx";
import { WorkflowEditor } from "@/src/components/ai/WorkflowEditor.tsx";
import { type PinnedScope, useAIScope } from "@/src/lib/ai-session.ts";
import { byRevision } from "@/src/lib/first-by.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const label = "block text-sm font-medium text-text-secondary";
const input = `mt-1 ${FORM_CONTROL_CLASS}`;
const heading = "m-0 text-base font-semibold text-text-primary";
const hint = "m-0 text-sm text-text-secondary";
const grid = "grid grid-cols-1 gap-4 md:grid-cols-2";
const row =
  "flex flex-wrap items-center justify-between gap-3 border-t border-border-subtle py-3";
const adminTabs = [
  "Connections",
  "Routing",
  "Cluster grants",
  "Budgets",
  "Retention",
  "Diagnostics",
  "Audit",
];
const optionalTabs = ["Agents", "Tools", "Workflows"];
const personalTabs = ["Connections", "Preferences", "Usage"];

export default function AISettings({ admin }: { admin: boolean }) {
  const isClient = useIsClient();
  const auth = useAuth();
  const user = auth.user.value;
  const attempted = useSignalValue(auth.loadAttempted);
  const loading = useSignalValue(auth.loading);
  const scope = useAIScope();
  if (!isClient || (!user && (!attempted || loading)))
    return <p role="status">Loading AI settings…</p>;
  if (!user) return <Alert>Sign in to view AI settings.</Alert>;
  if (!user.aiEnabled)
    return <Alert>AI is unavailable for this account.</Alert>;
  const administrator = !!user.roles?.includes("admin");
  if (!scope)
    return <Alert>Refresh to confirm your session and cluster.</Alert>;
  return (
    <>
      <PageHeader
        title={admin ? "AI Settings" : "AI Preferences"}
        description={
          admin
            ? "Choose where AI requests go and who can use each model."
            : "Manage your credentials and check which models you can use."
        }
      >
        {admin && administrator && (
          <a
            href="/ai/operations#governance"
            className="text-sm font-medium text-accent hover:underline"
          >
            Governance
          </a>
        )}
        {admin ? (
          <a
            className="text-sm font-medium text-accent hover:underline"
            href="/settings/ai-preferences"
          >
            AI Preferences
          </a>
        ) : (
          administrator && (
            <a
              className="text-sm font-medium text-accent hover:underline"
              href="/settings/ai"
            >
              AI Settings
            </a>
          )
        )}
      </PageHeader>
      {admin && !administrator ? (
        <Alert variant="info">
          Only administrators can manage AI settings.
        </Alert>
      ) : (
        <ModelHome
          key={JSON.stringify([scope.key, admin])}
          admin={admin}
          clusterId={scope.clusterId}
        >
          {(governed) =>
            !admin && (
              <Workspace
                admin={false}
                personalGoverned={governed}
                scope={scope}
              />
            )
          }
        </ModelHome>
      )}
    </>
  );
}

export function Governance({ scope }: { scope: PinnedScope }) {
  const user = useSignalValue(useAuth().user);
  if (!user?.aiEnabled || !user.roles?.includes("admin"))
    return (
      <Alert variant="info">Only administrators can manage AI settings.</Alert>
    );
  return <Workspace key={scope.key} admin scope={scope} />;
}

// Mounted only for the consuming section. Closing it, switching
// identity, or refreshing policy unmounts the whole paging session.
function useAdminCatalog<K extends "agents" | "tools">(
  kind: K,
  clusterId: string,
) {
  const [rows, setRows] = useState<Settings[K]>();
  const [offset, setOffset] = useState<number | null>(0);
  const [error, setError] = useState("");
  const [more, setMore] = useState(false);
  useEffect(() => {
    if (offset === null) return;
    const controller = new AbortController();
    adminCatalogPage(kind, clusterId, offset, controller.signal)
      .then((page) => {
        if (controller.signal.aborted) return;
        setRows((prev) => [...(prev ?? []), ...page] as Settings[K]);
        setMore(page.length === 100);
        setOffset(null);
      })
      .catch((e) => {
        if (controller.signal.aborted) return;
        // A refusal applies to the full catalog. Drop earlier pages and
        // unmount editors that still hold the previous selection.
        if (e instanceof ApiError && (e.status === 401 || e.status === 403)) {
          setRows(undefined);
          setMore(false);
        }
        setError(settingsError(e));
        setOffset(null);
      });
    return () => controller.abort();
  }, [offset, kind, clusterId]);
  const pending = offset !== null;
  const paging = (
    <>
      {error && <Alert>{error}</Alert>}
      {pending ? (
        <p role="status">Loading {kind}…</p>
      ) : (
        (more || error) && (
          <Button
            variant="secondary"
            onClick={() => {
              setError("");
              setOffset(rows?.length ?? 0);
            }}
          >
            {error ? "Retry" : "Load more"} {kind}
          </Button>
        )
      )}
    </>
  );
  return { rows, more, paging };
}

function AgentCatalog({
  clusterId,
  settings,
  reload,
}: {
  clusterId: string;
  settings: Settings;
  reload: () => void;
}) {
  const agents = useAdminCatalog("agents", clusterId);
  const tools = useAdminCatalog("tools", clusterId);
  return (
    <>
      {agents.paging}
      {tools.paging}
      {agents.rows?.some((a) => a.id === "cost-optimization") && (
        <Alert variant="info">
          Security and Compliance inspect authorized evidence. Cost Optimization
          reviews resource requests. Without pricing data it cannot estimate
          savings.
        </Alert>
      )}
      {agents.rows && tools.rows && (
        <AgentEditor
          settings={{ ...settings, agents: agents.rows, tools: tools.rows }}
          reload={reload}
          moreTools={tools.more}
        />
      )}
    </>
  );
}

function Workspace({
  admin,
  scope,
  personalGoverned = false,
}: {
  admin: boolean;
  scope: PinnedScope;
  personalGoverned?: boolean;
}) {
  const [optional, setOptional] = useState(false);
  const [review, setReview] = useState(false);
  const [governed, setGoverned] = useState(personalGoverned);
  const tabs = admin
    ? optional
      ? [...adminTabs, ...optionalTabs]
      : adminTabs
    : personalTabs;
  const [tab, setTab] = useState(0);
  const [pick, setPick] = useState<Choice>(emptyChoice);
  const [usageUnknown, setUsageUnknown] = useState(false);
  const [opening, setOpening] = useState(0);
  const [conflict, setConflict] = useState(false);
  const [selection, setSelection] = useState("");
  const [result, setResult] = useState<Settings | string | null>(null);
  const [recovery, setRecovery] = useState<"hidden" | "available" | "open">(
    "hidden",
  );
  const setup =
    result && typeof result !== "string" ? setupFor(result, pick) : null;
  const inProgress =
    admin &&
    governed &&
    setup &&
    !(
      setup.active &&
      setup.verified &&
      setup.budget &&
      setup.route?.hasCredential
    );
  const reload = () => {
    // Finishing verification must leave the first access check in reach.
    // The scope-keyed workspace forgets this disclosure when the user leaves.
    if (inProgress) setReview(true);
    setOpening(0);
    setRecovery("hidden");
    setSelection("");
    setResult(null);
  };
  useEffect(() => {
    if (result !== null) return;
    const controller = new AbortController();
    const { signal } = controller;
    async function load() {
      let checkingCatalog = admin;
      try {
        if (admin) {
          const catalog = await modelCatalog(scope.clusterId, signal);
          if (signal.aborted) return;
          setGoverned(catalog.governed);
          checkingCatalog = false;
        }
        const data = await loadAISettings(signal, admin, scope.clusterId);
        if (!signal.aborted) setResult(data);
      } catch (error) {
        if (signal.aborted) return;
        if (
          admin &&
          error instanceof ApiError &&
          error.status >= 500 &&
          error.status < 600
        )
          setRecovery("available");
        setResult(
          checkingCatalog
            ? "Model access could not be checked. Refresh to try again."
            : settingsError(error),
        );
        controller.abort();
      }
    }
    void load();
    return () => controller.abort();
  }, [admin, result, scope.clusterId]);
  if (typeof result === "string")
    return (
      <>
        <div className="flex flex-col items-start gap-3" role="alert">
          <Alert>{result}</Alert>
          <Button variant="secondary" onClick={reload}>
            Try again
          </Button>
          {recovery === "available" && (
            <Button variant="secondary" onClick={() => setRecovery("open")}>
              Show disable controls
            </Button>
          )}
        </div>
        {admin && recovery === "open" && (
          <div className="mt-4 space-y-6">
            <p className={hint}>
              You can disable existing tools and workflows while settings are
              unavailable.
            </p>
            <ToolRegistry policies={null} />
            <WorkflowEditor policies={null} />
          </div>
        )}
      </>
    );
  if (result === null || !setup)
    return (
      <p role="status" className={hint}>
        Loading AI settings…
      </p>
    );
  const props = { settings: result, reload, admin };
  const name = tabs[tab];
  const sharedModels = result.models.filter(
    (m) => !result.connections.some((c) => !c.shared && c.id === m.routeId),
  );
  function go(title: string) {
    const next = admin
      ? [...adminTabs, ...optionalTabs].indexOf(title)
      : tabs.indexOf(title);
    if (next < 0 || !discard()) return;
    if (optionalTabs.includes(title)) setOptional(true);
    setOpening(title === "Cluster grants" ? (i) => i + 1 : 0);
    setConflict(false);
    setTab(next);
    requestAnimationFrame(() => {
      const panel = document.getElementById("ai-panel");
      panel?.focus({ preventScroll: true });
      panel?.scrollIntoView?.({ block: "start" });
    });
  }
  const choiceKey = JSON.stringify([
    setup.route?.id,
    setup.route?.revision,
    setup.model,
    setup.assignment?.id,
    result.policies?.revision,
  ]);
  return (
    <section className="min-w-0 wrap-anywhere rounded-xl border border-border-subtle bg-surface text-sm text-text-primary">
      {admin && governed && result.policies && (
        <AccessReview
          agents={result.agents}
          policies={result.policies}
          reviewed={result.reviewed ?? []}
          reload={reload}
          discard={discard}
        />
      )}
      {admin &&
        governed &&
        !result.reviewed?.some(
          (m) =>
            m.policyRev === result.policies?.revision &&
            m.grantId === setup.grant?.id &&
            (m.assignmentId ?? "") === (setup.assignment?.id ?? ""),
        ) &&
        (!review && !inProgress ? (
          <Button variant="ghost" size="sm" onClick={() => setReview(true)}>
            Review readiness
          </Button>
        ) : (
          <SetupChecklist
            key={choiceKey}
            setup={setup}
            pick={(c) => {
              if (discard()) {
                setPick(c);
                setOpening(0);
                setTab(adminTabs.indexOf("Routing"));
              }
            }}
            go={go}
          />
        ))}
      {usageUnknown && (
        <Alert variant="warning">
          The model passed the test, but the provider did not report usage. The
          full test reservation may count toward your budget.
        </Alert>
      )}
      {conflict && (
        <Alert variant="warning">
          Policy changed. Review current grants before trying again.
        </Alert>
      )}
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border-subtle px-3 sm:px-5">
        <div
          role="tablist"
          aria-label={admin ? "AI administration" : "Personal AI"}
          className="flex min-w-0 flex-wrap gap-x-4"
        >
          {tabs.map((title, i) => (
            <button
              type="button"
              role="tab"
              key={title}
              id={`ai-tab-${i}`}
              aria-selected={i === tab}
              aria-controls="ai-panel"
              tabIndex={i === tab ? 0 : -1}
              className={`cursor-pointer border-b-2 py-3 font-medium ${i === tab ? "border-accent text-accent" : "border-transparent text-text-secondary hover:text-text-primary"}`}
              onClick={() => {
                if (tab !== i && discard()) {
                  setOpening(0);
                  setTab(i);
                  setConflict(false);
                }
              }}
              onKeyDown={(e) => {
                const next = (
                  {
                    ArrowRight: (i + 1) % tabs.length,
                    ArrowLeft: (i + tabs.length - 1) % tabs.length,
                    Home: 0,
                    End: tabs.length - 1,
                  } as Record<string, number>
                )[e.key];
                if (next === undefined) return;
                e.preventDefault();
                if (!discard()) return;
                setOpening(0);
                setTab(next);
                document.getElementById(`ai-tab-${next}`)?.focus();
              }}
            >
              {title}
            </button>
          ))}
        </div>
        {admin && !optional && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setOptional(true)}
          >
            Show optional features
          </Button>
        )}
        <Button
          variant="ghost"
          size="sm"
          className="my-1"
          onClick={() => {
            if (discard()) {
              setConflict(false);
              reload();
            }
          }}
        >
          Refresh
        </Button>
      </div>
      <div
        role="tabpanel"
        id="ai-panel"
        tabIndex={-1}
        onChangeCapture={(e) => {
          const form = (e.target as Element).closest("form");
          if (form) form.dataset.edited = "true";
        }}
        aria-labelledby={`ai-tab-${tab}`}
        className="flex min-w-0 scroll-mt-32 flex-col gap-4 p-3 focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent sm:scroll-mt-16 sm:p-5"
      >
        {name === "Connections" && (
          <>
            {!admin && governed && (
              <section className="space-y-2 rounded-lg border border-border-subtle p-3">
                <h2 className={heading}>Shared access</h2>
                {result.modelError || result.incomplete ? (
                  <p>
                    Access information is incomplete. Refresh to check again.
                  </p>
                ) : sharedModels.length ? (
                  <>
                    <p>
                      No personal key is needed for models shared with you.
                      Review your access before starting an investigation.
                    </p>
                    <ul>
                      {sharedModels.map((m) => (
                        <li key={m.grantId + (m.assignmentId ?? "")}>
                          {m.model} · {m.agentName || m.agentId} v{m.agentRev}
                        </li>
                      ))}
                    </ul>
                    <Button
                      variant="secondary"
                      size="sm"
                      onClick={() => go("Preferences")}
                    >
                      Review model access
                    </Button>
                    <a
                      href="/ai"
                      className="ml-3 inline-block py-2 font-medium text-accent hover:underline"
                    >
                      Open AI workspace
                    </a>
                    <p className={hint}>
                      Choose a listed agent and model in the workspace before
                      previewing a request.
                    </p>
                  </>
                ) : (
                  <p>
                    No shared models are available for your account on this
                    cluster. Ask an administrator to check your cluster grant.
                  </p>
                )}
              </section>
            )}
            <Connections {...props} />
          </>
        )}
        {admin && name === "Tools" && (
          <ToolRegistry policies={result.policies} />
        )}
        {admin && name === "Workflows" && (
          <WorkflowEditor policies={result.policies} />
        )}
        {admin && name === "Agents" && result.policies && (
          <AgentCatalog
            clusterId={result.policies.clusterId}
            settings={result}
            reload={reload}
          />
        )}
        {name === "Routing" && (
          <>
            <ModelSetup
              key={JSON.stringify([
                setup.route?.id,
                setup.route?.revision,
                setup.assignment?.id,
                setup.policy?.revision,
              ])}
              setup={setup}
              pick={setPick}
              go={go}
              refresh={(usageKnown) => {
                setUsageUnknown(!usageKnown);
                reload();
              }}
            />
            <Routing settings={result} grants={() => go("Cluster grants")} />
          </>
        )}
        {name === "Cluster grants" && result.policies && (
          <Grants
            key={choiceKey + opening}
            settings={result}
            policy={result.policies}
            reload={reload}
            onSaved={(saved) =>
              setPick({
                ...saved,
                limit:
                  saved.routeId === setup.choice.routeId &&
                  saved.rev === setup.choice.rev &&
                  saved.model === setup.model
                    ? setup.limit
                    : undefined,
              })
            }
            setup={{
              routeId: setup.choice.routeId,
              rev: setup.choice.rev,
              assignmentId: setup.assignment?.id,
              model: setup.model,
              open: opening > 0,
              agentId: setup.assignment?.agentId,
            }}
            onAgents={() => go("Agents")}
            onConflict={() => setConflict(true)}
          />
        )}
        {name === "Budgets" && result.policies && (
          <Budgets
            limit={setup.limit}
            budgets={result.budgets}
            policy={result.policies}
            reload={reload}
          />
        )}
        {name === "Retention" && result.retention && (
          <Retention retention={result.retention} reload={reload} />
        )}
        {name === "Audit" && <Audit audit={result.audit} />}
        {admin && name === "Diagnostics" && <AIOperations />}
        {name === "Preferences" &&
          (result.modelError ? (
            <Alert variant="warning">{result.modelError}</Alert>
          ) : (
            <Preferences
              governed={governed}
              scope={scope}
              settings={result}
              selection={selection}
              select={setSelection}
              invalidate={(message, fatal) =>
                setResult(
                  fatal
                    ? message
                    : { ...result, models: [], modelError: message },
                )
              }
            />
          ))}
        {name === "Usage" &&
          (result.usage ? (
            <PersonalUsage usage={result.usage} />
          ) : (
            <Alert variant="warning">{result.usageError}</Alert>
          ))}
      </div>
    </section>
  );
}

function Preferences({
  governed,
  scope,
  settings,
  selection,
  select,
  invalidate,
}: {
  governed: boolean;
  scope: PinnedScope;
  settings: Settings;
  selection: string;
  select: (value: string) => void;
  invalidate: (message: string, fatal: boolean) => void;
}) {
  const [index, setIndex] = useState(selection);
  const [optional, setOptional] = useState(false);
  const { busy, run } = useEditorRequest();
  const model = index === "" ? undefined : settings.models[Number(index)];
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className={heading}>Model access</h2>
        {optional ? (
          <MemoryPanel scope={scope} key={scope.key} />
        ) : (
          <Button size="sm" variant="ghost" onClick={() => setOptional(true)}>
            Show optional features
          </Button>
        )}
      </div>
      {settings.incomplete && (
        <Alert variant="warning">
          The access check is incomplete. Refresh to check available models
          again.
        </Alert>
      )}
      {!governed ? (
        <p className={hint}>
          Use Back to model selection to choose your default model and review
          who pays.
        </p>
      ) : !settings.models.length ? (
        <p className={hint}>No models are available for this cluster.</p>
      ) : (
        <>
          <p className={hint}>
            Select a model for this page. Checking access does not send data to
            a provider or grant consent.
          </p>
          <label className={label}>
            Allowed model
            <select
              className={input}
              value={index}
              disabled={busy}
              onChange={(e) => setIndex(e.target.value)}
            >
              <option value="">Choose a model</option>
              {settings.models.map((m, i) => (
                <option key={m.grantId + (m.assignmentId ?? "")} value={i}>
                  {m.model} · {m.agentName || m.agentId} v{m.agentRev} ·{" "}
                  {m.routeId} v{m.routeRev}
                </option>
              ))}
            </select>
          </label>
          {model && (
            <div className="space-y-2 border-y border-border-subtle py-3">
              <p>
                {model.profile} profile · Level {model.level} ·{" "}
                {model.autoReadWorkload
                  ? "Workload shortcut without approval. Other uses follow grant approval settings."
                  : model.strict
                    ? "Strict mode, approve every request"
                    : "Investigation consent"}
              </p>
              <p className={hint}>
                Fields · {model.fields?.join(", ") || "None"}
              </p>
              <p className={hint}>
                Tools · {model.tools?.join(", ") || "None"}
              </p>
              <p className={hint}>
                Expires {new Date(model.expiresAt).toLocaleString()}
              </p>
            </div>
          )}
          <div className="flex flex-wrap items-center gap-3">
            <Button
              disabled={!model}
              loading={busy}
              onClick={() => {
                if (model) {
                  select("");
                  void run(
                    (signal) =>
                      checkModel(model, signal).then(
                        (message) => ({ message, fatal: false }),
                        (error) => ({
                          message: settingsError(error),
                          fatal: true,
                        }),
                      ),
                    ({ message, fatal }) =>
                      message ? invalidate(message, fatal) : select(index),
                  );
                }
              }}
            >
              Select model
            </Button>
            {model && selection === index && (
              <>
                <span role="status">Selected {model.model}</span>
                <a
                  href="/ai"
                  className="font-medium text-accent hover:underline"
                >
                  Open AI workspace
                </a>
                <p className={hint}>
                  Choose {model.agentName || model.agentId} v{model.agentRev}{" "}
                  and {model.model} again in the workspace.
                </p>
              </>
            )}
          </div>
        </>
      )}
    </>
  );
}

function PersonalUsage({ usage: u }: { usage: Usage }) {
  const metrics: [string, Usage["bytes"]][] = [
    ["Bytes", u.bytes],
    ["Input tokens", u.inputTokens],
    ["Output tokens", u.outputTokens],
  ];
  for (const cost of u.costs ?? [])
    metrics.push([`Cost (millionths of ${cost.currency})`, cost.micros]);
  return (
    <>
      <h2 className={heading}>Your usage across all clusters</h2>
      <p className={hint}>
        {u.attempts} attempts · {u.settled} settled · {u.pending} pending ·{" "}
        {u.uncertain} uncertain
      </p>
      <div className="overflow-x-auto">
        <table className="w-full text-right tabular-nums">
          <thead className="text-text-secondary">
            <tr>
              <th className="py-2 text-left">Measure</th>
              <th>Known</th>
              <th>Reserved</th>
              <th>Unknown attempts</th>
            </tr>
          </thead>
          <tbody>
            {metrics.map(([title, n]) => (
              <tr key={title} className="border-t border-border-subtle">
                <th scope="row" className="py-3 text-left font-medium">
                  {title}
                </th>
                <td className="px-2">{n.known}</td>
                <td className="px-2">{n.reserved}</td>
                <td>{n.unknownAttempts}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className={hint}>
        Cost unknown for {u.unknownCostAttempts} attempts. Uncertain usage stays
        reserved until reconciled.
      </p>
    </>
  );
}

function Retention({
  retention,
  reload,
}: {
  retention: NonNullable<Settings["retention"]>;
  reload: () => void;
}) {
  const { run, busy, error } = useEditorRequest();
  return (
    <>
      <h2 className={heading}>Audit retention</h2>
      <p className={hint}>
        Keep mandatory audit metadata for 1 to 3,650 days across the
        installation. Shorter periods can permanently remove older records. This
        setting does not control provider retention.
      </p>
      <form
        className="flex flex-wrap items-end gap-3"
        onSubmit={(e) => {
          e.preventDefault();
          const days = Number(new FormData(e.currentTarget).get("days"));
          void run(
            (signal) =>
              changeRetention({ revision: retention.revision, days }, signal),
            reload,
          );
        }}
      >
        <label className={label}>
          Audit retention (days)
          <input
            className={input}
            name="days"
            type="number"
            required
            min="1"
            max="3650"
            defaultValue={retention.days}
          />
        </label>
        <Button type="submit" loading={busy}>
          Save retention
        </Button>
      </form>
      {error && <Alert>{error}</Alert>}
    </>
  );
}

function Audit({ audit }: { audit: Settings["audit"] }) {
  const [filter, setFilter] = useState("");
  const rows = audit.filter((a) =>
    [a.action, a.actorId, a.operationId, a.clusterId, a.outcome].some((value) =>
      value?.toLowerCase().includes(filter.trim().toLowerCase()),
    ),
  );
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className={heading}>Audit activity</h2>
          <p className={hint}>
            Latest 100 events across the installation. Sensitive content is
            excluded.
          </p>
        </div>
        <input
          className={`${FORM_CONTROL_CLASS} max-w-sm`}
          aria-label="Filter audit events"
          type="search"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
          placeholder="Action, actor, cluster or operation"
        />
      </div>
      {!rows.length && <p className={hint}>No matching events.</p>}
      <div>
        {rows.map((a) => (
          <details key={a.id} className="border-t border-border-subtle">
            <summary className="cursor-pointer py-3">
              <span className="ml-1 font-medium">
                {a.action} · {a.outcome || a.phase}
              </span>
              <span className="ml-3 text-text-secondary">
                {a.actorId} · {new Date(a.occurredAt).toLocaleString()}
              </span>
            </summary>
            <div className="mb-3 grid gap-2 text-text-secondary md:grid-cols-2">
              <span>Operation · {a.operationId}</span>
              <span>Cluster · {a.clusterId || "Installation"}</span>
              {a.approverId && <span>Approver · {a.approverId}</span>}
              {a.verdict && <span>Decision · {a.verdict}</span>}
              {a.agentId && (
                <span>
                  Agent · {a.agentId} v{a.agentRev}
                </span>
              )}
              {a.routeId && (
                <span>
                  Route · {a.routeId} v{a.routeRev}
                </span>
              )}
              {a.model && <span>Model · {a.model}</span>}
              {a.policyRev !== undefined && (
                <span>Policy · v{a.policyRev}</span>
              )}
              {a.tool && <span>Tool · {a.tool}</span>}
              {a.target && <span>Target · {a.target}</span>}
              <span>
                Tokens · {a.inputTokens} in, {a.outputTokens} out
              </span>
            </div>
          </details>
        ))}
      </div>
    </>
  );
}

function Routing({
  settings,
  grants,
}: {
  settings: Settings;
  grants: () => void;
}) {
  const support = (v: boolean | null) =>
    v == null ? "Unknown" : v ? "Yes" : "No";
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className={heading}>Provider routing</h2>
          <p className={hint}>
            {settings.gatewayOnly
              ? "Gateway-only mode"
              : "Direct providers and gateways"}{" "}
            · Each grant pins a route, model and agent revision.
          </p>
        </div>
        <Button variant="secondary" onClick={grants}>
          Manage cluster grants
        </Button>
      </div>
      {!settings.connections.length && (
        <p className={hint}>Add a shared connection to configure routing.</p>
      )}
      {settings.capabilities.length === 256 && (
        <Alert variant="warning">Showing the first 256 model reports.</Alert>
      )}
      {settings.connections.map((c) => {
        const matches = (m: { routeId: string; routeRev: number }) =>
          m.routeId === c.id && m.routeRev === c.revision;
        const reports = settings.capabilities.filter(matches);
        const grant = settings.policies?.grants.find(matches);
        return (
          <section
            key={c.id}
            className="space-y-2 border-t border-border-subtle pt-3"
          >
            <h3 className="font-medium">
              {connectionLabel(c)} · v{c.revision}
            </h3>
            <p className={hint}>
              {grant
                ? (grant.assignments
                    ?.map((a) => `${a.model} → ${a.agentId} v${a.agentRev}`)
                    .join(", ") ??
                  `${grant.model} → ${grant.agentId} v${grant.agentRev}`)
                : "No grant for this revision"}
            </p>
            {!reports.length && (
              <p className={hint}>
                No verified model capabilities for this revision.
              </p>
            )}
            {reports.map((m) => (
              <div
                key={m.model}
                className="rounded-lg border border-border-subtle p-3"
              >
                <p className="font-medium">
                  {m.model} ·{" "}
                  <span className="text-text-secondary">
                    Observed {new Date(m.observedAt).toLocaleString()}
                  </span>
                </p>
                <dl className="mt-2 grid grid-cols-2 gap-2 lg:grid-cols-5">
                  {Object.entries({
                    Streaming: support(m.streaming),
                    Tools: support(m.tools),
                    "Structured output": support(m.structuredOutput),
                    Usage: support(m.usageSupport),
                    "Context tokens": m.contextLimit ?? "Unknown",
                  }).map(([k, v]) => (
                    <div key={k}>
                      <dt className="text-xs text-text-muted">{k}</dt>
                      <dd>{v}</dd>
                    </div>
                  ))}
                </dl>
              </div>
            ))}
          </section>
        );
      })}
    </>
  );
}

function field(form: FormData, key: string) {
  return String(form.get(key) ?? "").trim();
}

function Budgets({
  limit,
  budgets,
  policy,
  reload,
}: {
  limit?: number;
  budgets: Settings["budgets"];
  policy: PolicySet;
  reload: () => void;
}) {
  const { run, busy, error, setError } = useEditorRequest();
  function save(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = new FormData(e.currentTarget);
    const start = new Date(field(form, "startsAt"));
    const end = new Date(field(form, "endsAt"));
    if (!(start < end && end.getTime() > Date.now()))
      return setError("Choose an end time after the start and in the future.");
    const amount = field(form, "amount");
    const costMicros = amount
      ? currencyMicros(amount)
      : field(form, "costMicros");
    if (amount && (!costMicros || field(form, "costMicros")))
      return setError("Enter one cost limit with up to six decimal places.");
    const currency = field(form, "currency").toUpperCase();
    if (Boolean(currency) !== Boolean(costMicros))
      return setError(
        "Enter both a currency and a cost limit, or leave both empty.",
      );
    const window = {
      id: uuidv4(),
      startsAt: start.toISOString(),
      endsAt: end.toISOString(),
      calls: field(form, "calls"),
      bytes: field(form, "bytes"),
      tokens: field(form, "tokens"),
      ...(currency ? { costMicros, currency } : {}),
    };
    void run((signal) => createBudget(policy, window, signal), reload);
  }
  return (
    <>
      <h2 className={heading}>Budget windows · {policy.clusterId}</h2>
      <p className={hint}>
        Active and upcoming limits for this cluster registration. Global and
        more specific limits also apply. Windows cannot be edited after
        creation.
      </p>
      {budgets.length === 256 && (
        <Alert variant="warning">Showing the first 256 windows.</Alert>
      )}
      {!budgets.length && (
        <p className={hint}>No active or upcoming cluster windows.</p>
      )}
      <div>
        {budgets.map((b) => (
          <div className={row} key={b.id}>
            <span>
              {new Date(b.startsAt).toLocaleString()} –{" "}
              {new Date(b.endsAt).toLocaleString()}
            </span>
            <span className={hint}>
              {b.calls} calls · {b.tokens} tokens · {b.bytes} bytes
              {b.currency &&
                b.costMicros &&
                ` · ${showMoney(b.costMicros)} ${b.currency}`}
            </span>
          </div>
        ))}
      </div>
      <form onSubmit={save} className="space-y-4">
        <h3 className="font-medium">New budget window</h3>
        <p className={hint}>
          Each request uses a call. Tokens cover both question and response.
          Bytes cover the outgoing request. All matching limits must have room
          for the full reservation, even for a short question.
        </p>
        <p className={hint}>
          {limit
            ? "Allow at least " +
              limit.toLocaleString() +
              " tokens per investigation request."
            : "Choose a model to check its token requirement. Example limits are provisional."}{" "}
          Built-in agents can reserve up to 1 MiB per request. These limits are
          shared by everyone on this cluster.
        </p>
        <Button
          type="button"
          variant="secondary"
          size="sm"
          disabled={busy}
          onClick={(e) => {
            const form = e.currentTarget.form;
            if (!form) return;
            const now = Date.now();
            const example = {
              startsAt: localDate(new Date(now).toISOString()),
              endsAt: localDate(new Date(now + 86400000).toISOString()),
              calls: "5",
              tokens: String((limit || 200000) * 4 + 544),
              bytes: "4195328",
            };
            for (const [key, value] of Object.entries(example)) {
              const el = form.elements.namedItem(key);
              if (el instanceof HTMLInputElement && !el.value) el.value = value;
            }
            form.dataset.edited = "true";
          }}
        >
          Fill in example limits
        </Button>
        <p className={hint}>
          Fills empty fields for 24 hours and five calls. Review before
          creating. A new window cannot relax another active limit.
        </p>
        <fieldset disabled={busy} className={grid}>
          <label className={label}>
            Starts (local time)
            <input
              className={input}
              name="startsAt"
              type="datetime-local"
              required
            />
          </label>
          <label className={label}>
            Ends (local time)
            <input
              className={input}
              name="endsAt"
              type="datetime-local"
              required
            />
          </label>
          {["Calls", "Tokens", "Bytes"].map((title) => (
            <label key={title} className={label}>
              {title}
              <input
                className={input}
                name={title.toLowerCase()}
                inputMode="numeric"
                pattern="[1-9][0-9]*"
                maxLength={19}
                required
              />
            </label>
          ))}
          <label className={label}>
            Cost limit (optional)
            <input
              className={input}
              name="amount"
              inputMode="decimal"
              placeholder="5.00"
            />
          </label>
          <label className={label}>
            Currency (optional)
            <input
              className={input}
              name="currency"
              placeholder="USD"
              pattern="[A-Za-z]{3}"
              maxLength={3}
            />
          </label>
          <p className={hint}>
            Leave cost and currency blank if pricing is unknown. A cost limit
            blocks unpriced requests. Call, token and byte limits still apply.
          </p>
          <details>
            <summary className="cursor-pointer">Advanced cost entry</summary>
            <label className={label}>
              Cost limit (millionths, optional)
              <input
                className={input}
                name="costMicros"
                inputMode="numeric"
                pattern="0|[1-9][0-9]*"
                maxLength={19}
              />
            </label>
          </details>
        </fieldset>
        {error && <Alert>{error}</Alert>}
        <Button type="submit" loading={busy}>
          Create budget
        </Button>
      </form>
    </>
  );
}

function ruleScope(rule: PolicyRule) {
  const parts = [
    rule.actorIds?.length && `Users ${rule.actorIds.join(", ")}`,
    rule.groups?.length && `Groups ${rule.groups.join(", ")}`,
    rule.namespaces?.join(", "),
    rule.targets?.join(", "),
    rule.fields?.join(", "),
    rule.tools?.join(", "),
  ];
  return parts.filter(Boolean).join(" · ") || "Everyone";
}

function Grants({
  settings: base,
  policy,
  reload,
  onSaved,
  setup,
  onAgents,
  onConflict,
}: {
  settings: Settings;
  policy: PolicySet;
  reload: () => void;
  onSaved: (pick: SetupPick) => void;
  setup?: GrantSelection;
  onAgents?: () => void;
  onConflict?: () => void;
}) {
  const agents = useAdminCatalog("agents", policy.clusterId);
  const settings = { ...base, agents: agents.rows ?? [] };
  const routes = useMemo(
    () => byRevision(base.connections),
    [base.connections],
  );
  const agentsByRevision = useMemo(
    () => byRevision((agents.rows ?? []).map((a) => a.publication ?? a)),
    [agents.rows],
  );
  // Default selection and grant replacement must see every assignment.
  // Revocation still uses the complete policy, even on a failed catalog.
  const ready = !!agents.rows && !agents.more;
  const { busy, error, run, setError } = useEditorRequest();
  const [selected, setSelected] = useState<Grant[]>([]);
  const [remove, setRemove] = useState<Grant[] | "all">();
  const destination = settings.connections.find(
    (c) => c.id === setup?.routeId && c.hasCredential,
  );
  const existing = policy.grants.find(
    (g) => g.routeId === destination?.id && g.routeRev === destination.revision,
  );
  const [edit, setEdit] = useState<Grant | null | undefined>(
    setup?.open && destination && !existing && policy.grants.length < 64
      ? null
      : undefined,
  );
  const [append, setAppend] = useState(false);
  const save = (grants: Grant[], guided?: { id: string; pick: SetupPick }) =>
    void run(async (signal) => {
      try {
        await replaceGrants(policy, grants, signal, guided?.id);
        if (guided && !signal.aborted) onSaved(guided.pick);
      } catch (e) {
        if (!(e instanceof ApiError && e.status === 409)) throw e;
        if (!signal.aborted) onConflict?.();
      }
    }, reload);
  function open(grant: Grant | null, add = false) {
    setError("");
    setAppend(add);
    setEdit(grant);
  }
  if (edit !== undefined && ready)
    return (
      <GrantForm
        settings={settings}
        setup={setup}
        onAgents={onAgents}
        editing={edit}
        append={append}
        busy={busy}
        error={error}
        setError={setError}
        cancel={() => {
          setEdit(undefined);
          setError("");
        }}
        save={(g, pick) =>
          save(
            edit
              ? policy.grants.map((old) => (old === edit ? g : old))
              : [...policy.grants, g],
            pick && { id: g.id, pick },
          )
        }
      />
    );
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className={heading}>Export grants · {policy.clusterId}</h2>
          <p className={hint}>
            Policy v{policy.revision} · Registration {policy.bindingId}
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          {selected.length > 0 && (
            <Button
              variant="danger"
              disabled={busy}
              onClick={() => setRemove(selected)}
            >
              Revoke selected ({selected.length})
            </Button>
          )}
          {!!policy.grants.length && (
            <Button
              variant="danger"
              disabled={busy}
              onClick={() => setRemove("all")}
            >
              Revoke all grants
            </Button>
          )}
          <Button
            disabled={busy || !ready || policy.grants.length >= 64}
            onClick={() => open(null)}
          >
            Add grant
          </Button>
        </div>
      </div>
      <p className={hint}>
        Exports are denied by default. All allow rules must match. A matching
        deny rule blocks export even when a user consents.
      </p>
      {error && <Alert>{error}</Alert>}
      {!policy.grants.length && (
        <p className={hint}>No export grants for this cluster registration.</p>
      )}
      {agents.paging}
      {agents.more && (
        <p className={hint}>
          Load the remaining agents before editing grants or defaults.
        </p>
      )}
      {ready && (
        <AgentDefaults
          key={policy.revision}
          settings={settings}
          policy={policy}
          busy={busy}
          save={save}
        />
      )}
      {existing && setup?.open && (
        <p className={hint} role="status">
          This connection revision already has a grant. Review its rules before
          adding an assignment or changing access for everyone.
        </p>
      )}
      {(existing && setup?.open
        ? [existing, ...policy.grants.filter((g) => g !== existing)]
        : policy.grants
      ).map((g) => {
        const route = routes.get(g.routeId)?.get(g.routeRev);
        const choices = g.assignments ?? [
          {
            id: g.id,
            agentId: g.agentId,
            agentRev: g.agentRev,
            model: g.model,
            rules: [],
          },
        ];
        return (
          <section
            key={g.id}
            className="space-y-3 border-t border-border-subtle pt-4"
          >
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex min-w-0 items-center gap-2">
                {policy.grants.length > 1 && (
                  <input
                    type="checkbox"
                    aria-label={`Select grant for ${g.routeId} v${g.routeRev}`}
                    disabled={busy}
                    checked={selected.includes(g)}
                    onChange={(e) =>
                      setSelected(
                        e.target.checked
                          ? [...selected, g]
                          : selected.filter((item) => item !== g),
                      )
                    }
                  />
                )}
                <h3 className="font-medium">
                  {route ? connectionLabel(route) : g.routeId} · v{g.routeRev}
                </h3>
              </div>
              <div className="flex flex-wrap gap-2">
                {g.assignments && g.assignments.length < 64 && (
                  <Button
                    size="sm"
                    variant="secondary"
                    disabled={!ready || busy}
                    onClick={() => open(g, true)}
                  >
                    Add assignment
                  </Button>
                )}
                {g.rules.some((r) => r.effect === "allow") && (
                  <Button
                    size="sm"
                    variant="secondary"
                    disabled={!ready || busy}
                    onClick={() => open(g)}
                  >
                    Edit grant
                  </Button>
                )}
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={busy}
                  onClick={() => setRemove([g])}
                >
                  Revoke grant
                </Button>
              </div>
            </div>
            {choices.map((choice) => (
              <div key={choice.id}>
                <span>
                  {choice.model} →{" "}
                  {(choice.agentId !== undefined &&
                  choice.agentRev !== undefined
                    ? agentsByRevision.get(choice.agentId)?.get(choice.agentRev)
                        ?.config.name
                    : undefined) ?? choice.agentId}{" "}
                  v{choice.agentRev}
                  {"autoReadWorkload" in choice &&
                    choice.autoReadWorkload &&
                    " · Workload shortcut without approval"}
                </span>
                {choice.rules?.map((rule) => (
                  <p className={hint} key={JSON.stringify(rule)}>
                    {rule.effect} · {rule.profile} · {ruleScope(rule)}
                  </p>
                ))}
              </div>
            ))}
            {g.rules.map((rule) => (
              <div
                key={JSON.stringify(rule)}
                className="rounded-lg border border-border-subtle p-3"
              >
                <p className="font-medium">
                  {rule.effect} · {rule.profile || "Any profile"}
                  {rule.effect === "allow" &&
                    ` · Level ${rule.maxLevel ?? 1} · ${rule.strict ? "Strict mode" : "Investigation consent"}`}
                </p>
                <p className={hint}>{ruleScope(rule)}</p>
                {!rule.expiresAt.startsWith("0001-") && (
                  <p className={hint}>
                    {Date.parse(rule.expiresAt) <= Date.now()
                      ? "Expired"
                      : "Expires"}{" "}
                    {new Date(rule.expiresAt).toLocaleString()}
                  </p>
                )}
              </div>
            ))}
          </section>
        );
      })}
      {remove && (
        <ConfirmDialog
          danger
          title={
            remove === "all"
              ? "Revoke all cluster grants?"
              : remove.length === 1
                ? "Revoke this grant?"
                : `Revoke ${remove.length} selected grants?`
          }
          message={`This blocks further exports through ${remove === "all" ? "all current routes" : remove.length === 1 ? remove[0].routeId : "the selected routes"} for ${policy.clusterId}.`}
          confirmLabel="Confirm revocation"
          loading={busy}
          onCancel={() => setRemove(undefined)}
          onConfirm={() => {
            save(
              remove === "all"
                ? []
                : policy.grants.filter((g) => !remove.includes(g)),
            );
            setRemove(undefined);
          }}
        />
      )}
    </>
  );
}

function splitList(form: FormData, name: string) {
  // A principal may include commas (for example an LDAP distinguished name).
  // Splitting that value would authorize a different set of users or groups.
  const separator = name === "actors" || name === "groups" ? /\n/ : /[,\n]/;
  return [
    ...new Set(
      field(form, name)
        .split(separator)
        .map((s) => s.trim())
        .filter(Boolean),
    ),
  ];
}

function localDate(value?: string) {
  if (!value) return "";
  const d = new Date(value);
  return new Date(d.getTime() - d.getTimezoneOffset() * 60000)
    .toISOString()
    .slice(0, 16);
}

// Built-ins inherit the route from the grant, even after a rollback. A
// custom publication must be pinned to this exact route and registration.
function matchesDestination(
  a: AgentRevision,
  policy: PolicySet | null,
  routeId: string,
  routeRev?: number,
) {
  if (builtinAgentName(a.id)) return true;
  const c = a.config;
  return (
    !!policy &&
    c.clusterId === policy.clusterId &&
    c.bindingId === policy.bindingId &&
    c.routeId === routeId &&
    c.routeRev === routeRev
  );
}

function RollbackSources({
  head,
  policy,
  routeId,
  routeRev,
  source,
  onSelect,
}: {
  head: AgentRevision;
  policy: PolicySet;
  routeId: string;
  routeRev: number;
  source?: AgentRevision;
  onSelect: (source?: AgentRevision) => void;
}) {
  const [offset, setOffset] = useState(0);
  const [page, setPage] = useState<AgentRevision[] | string | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const url = `/v1/ai/admin/agents/${encodeURIComponent(head.id)}/revisions?limit=25&offset=${offset}`;
    apiGet<AgentRevision[]>(url, { signal, clusterId: policy.clusterId }).then(
      ({ data }) => {
        if (signal.aborted) return;
        // Offsets count backwards from the current head. Never combine two
        // snapshots or stage the wrong next revision after a concurrent edit.
        if (
          !data?.length ||
          data.some(
            (a, i) =>
              a.id !== head.id || a.revision !== head.revision - offset - i,
          )
        ) {
          setPage(
            "Agent history changed. Refresh settings before staging a rollback.",
          );
          return;
        }
        setPage(
          data.filter(
            (a) =>
              a.state === "published" &&
              a.revision !== head.activeRev &&
              matchesDestination(a, policy, routeId, routeRev),
          ),
        );
      },
      (error) => {
        if (!signal.aborted) setPage(settingsError(error));
      },
    );
    return () => controller.abort();
  }, [head, offset, policy, routeId, routeRev]);
  if (page === null) return <p role="status">Loading publication history…</p>;
  if (typeof page === "string") return <Alert>{page}</Alert>;
  function move(delta: number) {
    onSelect(undefined);
    setPage(null);
    setOffset(offset + delta);
  }
  return (
    <div className="space-y-2 md:col-span-2">
      {page.length ? (
        <label className={label}>
          Published configuration
          <select
            required
            className={input}
            value={source?.revision ?? ""}
            onChange={(e) =>
              onSelect(page.find((a) => a.revision === Number(e.target.value)))
            }
          >
            <option value="">Choose a publication</option>
            {page.map((a) => (
              <option key={a.revision} value={a.revision}>
                v{a.revision} · {a.config.name} · {a.config.model || "Built-in"}
              </option>
            ))}
          </select>
        </label>
      ) : (
        <p className={hint}>
          No previous publications on this page match this route and cluster
          registration.
        </p>
      )}
      {offset > 0 && (
        <Button variant="secondary" size="sm" onClick={() => move(-25)}>
          Newer revisions
        </Button>
      )}
      {offset + 25 < head.revision && (
        <Button variant="secondary" size="sm" onClick={() => move(25)}>
          Older revisions
        </Button>
      )}
      {source && (
        <p className={hint}>
          This stages access for v{head.revision + 1}. To publish, roll back to
          v{source.revision} in the agent’s history.
        </p>
      )}
    </div>
  );
}

interface GrantFormProps {
  settings: Settings;
  setup?: GrantSelection;
  onAgents?: () => void;
  editing: Grant | null;
  append: boolean;
  busy: boolean;
  error: string;
  setError: (message: string) => void;
  cancel: () => void;
  save: (grant: Grant, pick?: SetupPick) => void;
}

function GrantForm({
  settings,
  setup,
  onAgents,
  editing,
  append,
  busy,
  error,
  setError,
  cancel,
  save,
}: GrantFormProps) {
  const rule = editing?.rules.find((r) => r.effect === "allow");
  const saved = settings.connections.filter((c) => c.hasCredential);
  const [routeId, setRoute] = useState(
    editing?.routeId ??
      setup?.routeId ??
      (saved.length === 1 ? saved[0].id : ""),
  );
  const [advanced, setAdvanced] = useState(false);
  const [agentId, setAgent] = useState("");
  const [rollback, setRollback] = useState(false);
  const [source, setSource] = useState<AgentRevision>();
  const connection = settings.connections.find((c) => c.id === routeId);
  const routeRev = editing?.routeRev ?? connection?.revision;
  const personal = routeId === "personal";
  const agents = settings.agents.filter((a) =>
    rollback
      ? a.revision > 1
      : a.state !== "disabled" &&
        matchesDestination(a, settings.policies, routeId, routeRev),
  );
  const agent = agents.find((a) => a.id === agentId);
  const config = rollback ? source?.config : agent?.config;
  const configKey = `${routeId}:${agentId}:${source?.revision ?? ""}`;
  const next =
    agent && agent.revision + Number(rollback || agent.state === "draft");
  function resetAgent() {
    setSource(undefined);
    setAgent("");
    setError("");
  }
  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const id = personal ? field(form, "personalId") : routeId;
    const rev = routeRev ?? Number(field(form, "revision"));
    if (
      !editing &&
      settings.policies?.grants.some(
        (g) => g.routeId === id && g.routeRev === rev,
      )
    )
      return setError(
        "This route revision already has a grant. Add an assignment to the existing grant.",
      );
    if (!editing || append) {
      if (
        rollback &&
        (!source ||
          source.id !== agent?.id ||
          source.state !== "published" ||
          !matchesDestination(source, settings.policies, id, rev))
      )
        return setError("Choose a compatible published configuration.");
      if (!agent || !next || !id || !Number.isSafeInteger(rev) || rev < 1)
        return setError("Choose a valid route and an agent revision.");
    }
    const assignment = {
      id: uuidv4(),
      agentId,
      agentRev: next ?? 0,
      model: config?.model || field(form, "model"),
    };
    if (append && editing?.assignments) {
      if (
        editing.assignments.some(
          (a) =>
            a.model === assignment.model &&
            a.agentId === agentId &&
            a.agentRev === next,
        )
      )
        return setError("This model and agent revision are already assigned.");
      save({ ...editing, assignments: [...editing.assignments, assignment] });
      return;
    }
    const actorIds = splitList(form, "actors");
    const groups = splitList(form, "groups");
    const fields = splitList(form, "fields");
    const namespaces = splitList(form, "namespaces");
    const targets = splitList(form, "targets");
    const expires = field(form, "expires");
    if (!actorIds.length && !groups.length)
      return setError("Specify at least one user ID or Kubernetes group.");
    if (
      !namespaces.length ||
      !fields.length ||
      !targets.length ||
      targets.length > 32 ||
      targets.some((t) => {
        const parts = t.split("/");
        return (
          parts.length !== 6 ||
          parts[2] === "secrets" ||
          !namespaces.includes(parts[3])
        );
      })
    )
      return setError(
        "Include fields, namespaces and 1–32 exact targets in those namespaces. Secrets are excluded.",
      );
    if (!(Date.parse(expires) > Date.now()))
      return setError("Set an expiry in the future.");
    const allow: PolicyRule = {
      effect: "allow",
      actorIds,
      groups,
      profile: field(form, "profile"),
      namespaces,
      targets,
      fields,
      tools: splitList(form, "tools"),
      strict: form.has("strict"),
      maxLevel: Number(field(form, "level")),
      expiresAt:
        rule && expires === localDate(rule.expiresAt)
          ? rule.expiresAt
          : new Date(expires).toISOString(),
    };
    if (editing) {
      save(replaceSharedRule(editing, rule, allow));
    } else {
      save({
        id: uuidv4(),
        routeId: id,
        routeRev: rev,
        rules: [allow],
        assignments: [assignment],
      });
    }
  }
  // Advanced staging needs the head. Guided grants use the publication's
  // own destination and capabilities, which may differ from a newer draft.
  const publications = settings.agents.map((a) => a.publication ?? a);
  const guidedAgents = publications.filter((a) =>
    matchesDestination(a, settings.policies, routeId, routeRev),
  );
  const guided =
    editing && !append ? guidedEdit(editing, guidedAgents) : undefined;
  const hasGuided = hasGuidedAgent(publications);
  const canGuide =
    (!editing || append || !!guided) &&
    !personal &&
    (!routeId ||
      (connection?.hasCredential && connection.revision === routeRev));
  if (canGuide && !advanced && (setup?.open || hasGuided))
    return (
      <GrantSetup
        key={routeId}
        settings={settings}
        setup={setup}
        agents={guidedAgents}
        routeId={routeId}
        onRoute={setRoute}
        onAgents={onAgents}
        appendTo={append && editing ? editing : undefined}
        edit={guided}
        onAdvanced={() => setAdvanced(true)}
        busy={busy}
        error={error}
        cancel={cancel}
        save={save}
      />
    );
  return (
    <form className="space-y-4" autoComplete="off" onSubmit={submit}>
      <h2 className={heading}>
        {append ? "Add assignment" : editing ? "Edit grant" : "Add grant"} ·{" "}
        {settings.policies?.clusterId}
      </h2>
      {canGuide && (
        <div className="flex flex-wrap items-center gap-2">
          <span className={hint}>
            Advanced · Manual policy, staging and rollback
          </span>
          {!hasGuided && onAgents && (
            <Button variant="secondary" size="sm" onClick={onAgents}>
              Open Agents to publish a compatible agent
            </Button>
          )}
        </div>
      )}
      {editing && !append && <WorkloadApprovalReset grant={editing} />}
      {editing ? (
        <p className={hint}>
          Route {routeId} v{routeRev}.{" "}
          {append
            ? "The new assignment inherits this route’s existing rules."
            : "Changes affect every assignment on this route. Only the first allow rule changes. Other rules remain in effect."}{" "}
          Assignments affected ·{" "}
          {editing.assignments
            ?.map((a) => `${a.agentId} v${a.agentRev} · ${a.model}`)
            .join(", ") ?? `${editing.agentId} · ${editing.model}`}
        </p>
      ) : (
        <>
          <label className={label}>
            Connection
            <select
              className={input}
              required
              value={routeId}
              onChange={(e) => {
                setRoute(e.target.value);
                setRollback(false);
                resetAgent();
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
              <option value="personal">Personal route by ID</option>
            </select>
          </label>
          {personal && (
            <div className={grid}>
              <label className={label}>
                Personal route ID
                <input
                  className={input}
                  name="personalId"
                  pattern="[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"
                  required
                />
              </label>
              <label className={label}>
                Route revision
                <input
                  className={input}
                  type="number"
                  min="1"
                  required
                  name="revision"
                />
              </label>
            </div>
          )}
        </>
      )}
      {(!editing || append) && (
        <div className={grid}>
          {connection?.hasCredential && connection.revision === routeRev && (
            <label className="flex items-center gap-2 md:col-span-2">
              <input
                type="checkbox"
                checked={rollback}
                onChange={(e) => {
                  setRollback(e.target.checked);
                  resetAgent();
                }}
              />
              Stage a rollback
            </label>
          )}
          <label className={label}>
            {rollback ? "Agent to restore" : "Agent revision"}
            <select
              required
              className={input}
              value={agentId}
              onChange={(e) => {
                setSource(undefined);
                setAgent(e.target.value);
                setError("");
              }}
            >
              <option value="">Choose an agent</option>
              {agents.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.config.name} · v
                  {a.revision + Number(!rollback && a.state === "draft")}
                  {rollback
                    ? ` (${a.state})`
                    : a.state === "draft"
                      ? " (next publication)"
                      : ""}
                </option>
              ))}
            </select>
          </label>
          <label className={label}>
            Model
            <input
              key={configKey}
              className={input}
              name="model"
              required
              defaultValue={
                config?.model || (setup?.routeId === routeId ? setup.model : "")
              }
              readOnly={!!config?.model}
              disabled={rollback && !source}
              list="ai-models"
            />
          </label>
          <datalist id="ai-models">
            {settings.capabilities
              .filter((m) => m.routeId === routeId && m.routeRev === routeRev)
              .map((m) => (
                <option key={m.model} value={m.model} />
              ))}
          </datalist>
          {rollback && agent && settings.policies && routeRev && (
            <RollbackSources
              key={agent.id}
              head={agent}
              policy={settings.policies}
              routeId={routeId}
              routeRev={routeRev}
              source={source}
              onSelect={setSource}
            />
          )}
        </div>
      )}
      {!append && (!rollback || source) && (
        <fieldset key={configKey} disabled={busy} className="space-y-4">
          <p className={hint}>
            Enter one user ID or group per line. If both are set, users must
            match both. Separate other lists with commas.
          </p>
          <div className={grid}>
            <label className={label}>
              User IDs
              <textarea
                className={input}
                name="actors"
                defaultValue={(rule?.actorIds ?? config?.actorIds)?.join("\n")}
              />
            </label>
            <label className={label}>
              Kubernetes groups
              <textarea
                className={input}
                name="groups"
                defaultValue={(rule?.groups ?? config?.groups)?.join("\n")}
              />
            </label>
            <label className={label}>
              Namespaces
              <input
                className={input}
                name="namespaces"
                defaultValue={(rule?.namespaces ?? config?.namespaces)?.join(
                  ", ",
                )}
                required
              />
            </label>
            <label className={label}>
              Expires (local time)
              <input
                type="datetime-local"
                className={input}
                name="expires"
                required
                defaultValue={localDate(rule?.expiresAt)}
              />
            </label>
            <label className={`${label} md:col-span-2`}>
              Target pins
              <textarea
                className={input}
                name="targets"
                placeholder="core/v1/pods/dev/api/object-uid"
                required
                defaultValue={rule?.targets?.join("\n")}
              />
            </label>
            <label className={label}>
              Data profile
              <select
                name="profile"
                className={input}
                defaultValue={rule?.profile || config?.profile || "restricted"}
              >
                <option value="restricted">Restricted</option>
                <option value="balanced">Balanced</option>
                <option value="extended">Extended</option>
              </select>
            </label>
            <label className={label}>
              Maximum level
              <select
                name="level"
                className={input}
                defaultValue={rule?.maxLevel ?? config?.maxLevel ?? 1}
              >
                <option value="0">0 · Disabled</option>
                <option value="1">1 · Read only</option>
                <option value="2">2 · Propose</option>
                <option value="3">3 · Approved actions</option>
              </select>
            </label>
            <label className={label}>
              Profile fields
              <input
                className={input}
                name="fields"
                required
                placeholder="metadata, status, event"
                defaultValue={(rule?.fields ?? config?.fields)?.join(", ")}
              />
            </label>
            <label className={label}>
              Tool IDs
              <input
                className={input}
                name="tools"
                placeholder="deployment-status, events"
                defaultValue={
                  rule
                    ? rule.tools?.join(", ")
                    : config?.tools?.map((t) => t.id).join(", ")
                }
              />
            </label>
          </div>
          <label className="flex items-center gap-2">
            <input
              type="checkbox"
              name="strict"
              defaultChecked={rule?.strict}
            />
            Strict mode · Require approval for every outbound request, including
            retries
          </label>
        </fieldset>
      )}
      {error && (
        <div role="alert">
          <Alert>{error}</Alert>
        </div>
      )}
      <div className="flex gap-2">
        <Button type="submit" loading={busy} disabled={rollback && !source}>
          {append ? "Save assignment" : "Save grant"}
        </Button>
        <Button variant="secondary" disabled={busy} onClick={cancel}>
          Cancel
        </Button>
      </div>
    </form>
  );
}
