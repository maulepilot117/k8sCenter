import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type Investigation,
  type ModelCatalog,
  type ModelChoice,
  savedModel,
  selectModel,
} from "@/lib/ai-api.ts";
import { useAuth } from "@/lib/auth.ts";
import { FORM_CONTROL_CLASS as input } from "@/lib/wizard-constants.ts";
import type { AIContext } from "@/src/lib/ai-context.ts";
import { type PinnedScope, watchScope } from "@/src/lib/ai-session.ts";
import { Destination, selectionError } from "./ModelHome.tsx";

export function supportsRead(m: ModelChoice, context?: AIContext) {
  return (
    !context ||
    (context.intent === "investigate" &&
      context.target.uid !== "absent" &&
      m.dataScope === "summaries")
  );
}
export function ReadPicker({
  scope,
  catalog,
  update,
  context,
  disabled,
}: {
  scope: PinnedScope;
  catalog: ModelCatalog;
  update: (next: ModelCatalog) => void;
  context?: AIContext;
  disabled: boolean;
}) {
  const selected = savedModel(catalog);
  const choices = catalog.models.filter((m) => supportsRead(m, context));
  const [picked, setPicked] = useState("");
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const detach = useRef(() => {});
  useEffect(() => () => detach.current(), []);
  const admin = useAuth().user.value?.roles?.includes("admin");
  const current = choices.find((m) => m === selected);
  const candidate =
    current ??
    choices.find((m) => m.accessId === picked) ??
    (catalog.defaultRevision === 0 && choices.length === 1
      ? choices[0]
      : undefined);
  async function choose(m: ModelChoice) {
    if (saving || disabled || m.needsKey) return;
    const c = new AbortController();
    detach.current = watchScope(scope.key, c);
    setSaving(true);
    try {
      c.signal.throwIfAborted();
      const revision = await selectModel(
        scope.clusterId,
        c.signal,
        catalog.defaultRevision,
        m,
      );
      update({
        ...catalog,
        defaultRevision: revision,
        defaultAccessId: m.accessId,
        defaultAccessRev: m.accessRev,
      });
    } catch (e) {
      if (!c.signal.aborted) setError(selectionError(e));
    } finally {
      if (!c.signal.aborted) setSaving(false);
      detach.current();
    }
  }
  const prefs =
    admin && !candidate?.needsKey ? "/settings/ai" : "/settings/ai-preferences";
  return (
    <section
      aria-label={context ? "Investigation context" : "Chat destination"}
      className="mx-auto my-auto w-full max-w-lg space-y-4 py-4 text-sm"
    >
      <h3 className="m-0 text-xl font-semibold tracking-tight">
        {context
          ? context.target.namespace + "/" + context.target.name
          : "Ask a Kubernetes question"}
      </h3>
      {context && (
        <p className="wrap-anywhere text-text-secondary">
          {context.target.resource} · {scope.clusterId}
        </p>
      )}
      {!current && choices.length > 0 && (
        <label className="block">
          Choose a model
          <select
            className={input}
            disabled={saving || disabled}
            value={candidate?.accessId ?? ""}
            onChange={(e) => {
              setPicked(e.target.value);
              setError("");
            }}
          >
            <option value="" disabled>
              Select a model
            </option>
            {choices.map((m) => (
              <option value={m.accessId} key={m.accessId}>
                {m.model} · {m.endpoint}
              </option>
            ))}
          </select>
        </label>
      )}
      {candidate ? (
        <Destination choice={candidate} chat={!context} />
      ) : (
        <p className="text-text-secondary">
          {context && !choices.length
            ? "No model is available for this action. Chat-only access excludes resource summaries."
            : catalog.defaultRevision
              ? "Your previous model is unavailable here. Select a model to continue."
              : "Choose a model to get started."}
        </p>
      )}
      {candidate?.needsKey && (
        <p>
          Choose your personal key in AI Preferences before using this model.
        </p>
      )}
      {error && (
        <p role="alert" className="text-warning">
          {error}
        </p>
      )}
      <div className="flex flex-wrap items-center gap-3">
        {!current && candidate && !candidate.needsKey && (
          <Button
            disabled={disabled}
            loading={saving}
            onClick={() => void choose(candidate)}
          >
            Use model
          </Button>
        )}
        <a className="font-medium text-accent hover:underline" href={prefs}>
          {current
            ? "Change model"
            : prefs === "/settings/ai"
              ? "Open AI Settings"
              : "Open AI Preferences"}
        </a>
      </div>
    </section>
  );
}

export function CheckedFacts({ view }: { view: Investigation }) {
  const items = view.evidence?.filter((e) => e.target === view.target) ?? [];
  if (!items.length) return null;
  let replicas: string | undefined;
  for (const e of items) {
    if (
      e.kind !== "object" ||
      e.truncated ||
      e.incomplete ||
      !view.target?.startsWith("apps/v1/deployments/")
    )
      continue;
    try {
      const status = JSON.parse(e.text)?.status;
      const ready = status?.readyReplicas;
      if (Number.isSafeInteger(ready) && ready >= 0) {
        const total = status.replicas;
        replicas =
          Number.isSafeInteger(total) && total >= ready
            ? ready + " of " + total + " replicas ready"
            : ready + " ready replicas";
      }
    } catch {
      /* A missing or partial status is unknown. */
    }
  }
  const incomplete = items.some((e) => e.incomplete || e.truncated);
  const missing =
    (!replicas && view.target?.startsWith("apps/v1/deployments/")) ||
    incomplete;
  return (
    <section className="space-y-1 rounded-lg border border-border-subtle bg-surface p-3 text-sm text-text-secondary">
      <h3 className="text-sm font-semibold text-text-primary">
        Checked facts · Kubernetes
      </h3>
      <p>
        {replicas ??
          "Observed " + view.target?.split("/").slice(3, 5).join("/")}{" "}
        · {[...new Set(items.map((e) => e.kind))].join(", ")}
      </p>
      {missing && (
        <p>
          Unknowns ·{" "}
          {incomplete
            ? "Some sources are incomplete."
            : "Replica readiness was unavailable."}
        </p>
      )}
      <p>
        Next steps · Check the evidence below against the current resource and
        recent events.
      </p>
    </section>
  );
}
