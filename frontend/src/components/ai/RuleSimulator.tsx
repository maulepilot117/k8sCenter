import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type MonitorView,
  operationsAPI,
  type SimulationRequest,
  type SimulationResult,
  validThread,
} from "@/lib/ai-api.ts";
import { ApiError } from "@/lib/api.ts";
import {
  assistantError,
  type PinnedScope,
  watchScope,
} from "@/src/lib/ai-session.ts";
import { targetRef } from "./MonitorEditor.tsx";

const field =
  "mt-1 block w-full min-w-0 rounded-md border border-border-primary bg-base px-2 py-1.5 font-normal text-text-primary focus:border-accent";
const grid = "grid gap-3 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4";
const muted = "text-text-secondary";

function replayRequest(
  form: HTMLFormElement,
  generation: string,
  revision: number,
): SimulationRequest {
  const data = new FormData(form);
  const text = (name: string) => String(data.get(name) ?? "").trim();
  const number = (name: string) => Number(text(name) || Number.NaN);
  // datetime-local carries no zone. Read the displayed wall time as UTC
  // regardless of the browser's location and daylight-saving transitions.
  const utc = (name: string) => new Date(`${text(name)}Z`).toISOString();
  return {
    generation,
    revision,
    asOf: utc("asOf"),
    limits: {
      effect: "scale-up",
      minReplicas: number("minReplicas"),
      maxReplicas: number("maxReplicas"),
      delta: number("delta"),
      cpuThreshold: number("cpuThreshold"),
      cooldownSeconds: number("cooldownSeconds"),
      maxAttempts: number("maxAttempts"),
      healthDeadlineSeconds: number("healthDeadlineSeconds"),
      windowStart: utc("windowStart"),
      windowEnd: utc("windowEnd"),
      expiresAt: utc("expiresAt"),
    },
    observation: {
      uid: text("uid"),
      resourceVersion: text("resourceVersion"),
      health: text("health"),
      controller: text("controller"),
      observedAt: utc("observedAt"),
      replicas: number("replicas"),
      cpuPercent: text("cpuPercent") ? number("cpuPercent") : undefined,
      attempts: number("attempts"),
      activeOperations: number("activeOperations"),
      lastAttemptAt: text("lastAttemptAt") ? utc("lastAttemptAt") : undefined,
    },
  };
}

function simulationError(error: unknown) {
  if (error instanceof ApiError) {
    switch (error.status) {
      case 400:
        return "Check the recorded values, limits and UTC times.";
      case 404:
        return "Monitor or access unavailable. Refresh AI Operations.";
      case 409:
        return "Monitor or registration changed. Refresh and inspect the monitor again.";
      case 503:
        return "Simulation unavailable. Check AI pause and installation settings.";
    }
  }
  return assistantError(error);
}

export function RuleSimulator({
  scope,
  monitor,
}: {
  scope: PinnedScope;
  monitor: MonitorView;
}) {
  const [example] = useState(() => Date.now() - 300_000);
  const [result, setResult] = useState<SimulationResult>();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);
  const { config, preview, id, revision } = monitor;
  const target = config?.target ? targetRef(scope, config.target) : null;
  if (
    target?.resource !== "deployments" ||
    !config?.identityId ||
    (preview &&
      (preview.targets?.length !== 1 || preview.targets[0] !== config.target))
  )
    return null;

  const clear = () => {
    setResult(undefined);
    setError("");
  };
  const record = async (form: HTMLFormElement) => {
    if (request.current) return;
    clear();
    const controller = new AbortController();
    const off = watchScope(scope.key, controller);
    request.current = controller;
    setPending(true);
    try {
      const input = replayRequest(form, scope.generation, revision);
      if (Date.parse(input.asOf) > Date.now()) {
        setError("Choose a replay time in the past (UTC).");
        return;
      }
      controller.signal.throwIfAborted();
      const response = await operationsAPI(
        scope.clusterId,
        controller.signal,
      ).simulate(id, input);
      controller.signal.throwIfAborted();
      const { rule, verdict, asOf } = response.trial;
      if (
        !validThread(response.id) ||
        rule.namespace !== target.namespace ||
        rule.name !== target.name ||
        rule.uid !== target.uid ||
        rule.identityId !== config.identityId ||
        rule.effect !== "scale-up" ||
        Date.parse(asOf) !== Date.parse(input.asOf) ||
        !["eligible", "blocked", "no-op"].includes(verdict.outcome) ||
        (verdict.outcome === "eligible" &&
          verdict.targetReplicas !==
            input.observation.replicas + input.limits.delta) ||
        !Array.isArray(verdict.checks) ||
        !verdict.checks.length ||
        verdict.checks.some(
          (c) =>
            typeof c.name !== "string" ||
            !c.name ||
            typeof c.passed !== "boolean",
        )
      ) {
        setError(
          "Could not verify the recorded trial. Refresh and inspect this monitor again.",
        );
        return;
      }
      setResult(response);
    } catch (e) {
      if (!controller.signal.aborted) setError(simulationError(e));
    } finally {
      request.current = null;
      setPending(false);
      off();
    }
  };
  function time(name: string, label: string, offset?: number) {
    return (
      <label className="min-w-0">
        {label} (UTC)
        <input
          className={field}
          name={name}
          type="datetime-local"
          step={1}
          required={offset !== undefined}
          defaultValue={
            offset === undefined
              ? ""
              : new Date(example + offset * 1000).toISOString().slice(0, 19)
          }
        />
      </label>
    );
  }
  function count(
    name: string,
    label: string,
    value: number,
    min: number,
    max: number,
  ) {
    return (
      <label>
        {label}
        <input
          className={field}
          name={name}
          type="number"
          min={min}
          max={max}
          required={name !== "cpuPercent"}
          defaultValue={value}
        />
      </label>
    );
  }
  return (
    <details className="mt-4 border-t border-border-primary pt-3">
      <summary className="cursor-pointer font-semibold text-accent">
        Scale-up simulation
      </summary>
      <form
        aria-label="Scale-up simulation"
        className="mt-3 space-y-4"
        autoComplete="off"
        onChange={clear}
        onSubmit={(e) => {
          e.preventDefault();
          void record(e.currentTarget);
        }}
      >
        <div>
          <p className="font-medium">
            Deployment {target.namespace}/{target.name} · UID {target.uid} ·
            Identity {config.identityId}
          </p>
          <p className={muted}>
            Replay only. Replace the sample values with your manual recording.
            Readings are unverified. Trials expire after 30 days and cannot
            authorize changes. If the live access check fails, the monitor can
            be suspended and pending work cancelled.
          </p>
        </div>
        <fieldset disabled={pending} className="min-w-0 space-y-3">
          <legend className="font-semibold">Recorded observation</legend>
          <div className={grid}>
            <label>
              Observed UID
              <input
                name="uid"
                required
                maxLength={128}
                pattern="[a-zA-Z0-9._\-]+"
                className={field}
                defaultValue={target.uid}
              />
            </label>
            <label>
              Resource version
              <input
                name="resourceVersion"
                required
                inputMode="numeric"
                maxLength={32}
                pattern="[0-9]+"
                className={field}
                defaultValue="12345"
              />
            </label>
            <label>
              Health
              <select name="health" className={field} defaultValue="degraded">
                <option value="degraded">Degraded</option>
                <option value="healthy">Healthy</option>
                <option value="unknown">Unknown</option>
              </select>
            </label>
            <label>
              Autoscaler
              <select name="controller" className={field} defaultValue="none">
                <option value="none">Confirmed unmanaged</option>
                <option value="hpa">HPA</option>
                <option value="unknown">Unknown</option>
              </select>
            </label>
            {count("replicas", "Replicas", 3, 0, 1000)}
            {count("cpuPercent", "CPU (% of capacity)", 90, 0, 100)}
            {count("attempts", "Prior attempts", 0, 0, 1000)}
            {count("activeOperations", "Active operations", 0, 0, 1000)}
          </div>
          <div className="grid gap-3 lg:grid-cols-3">
            {time("observedAt", "Observed at", -15)}
            {time("asOf", "Replay at", 0)}
            {time("lastAttemptAt", "Last attempt")}
          </div>
          <p className={muted}>
            Leave CPU blank to test a missing reading. For eligibility, the
            observation must be at most 60 seconds old at replay, with no active
            operation. Include the last attempt time if there were prior
            attempts.
          </p>
        </fieldset>
        <fieldset disabled={pending} className="min-w-0 space-y-3">
          <legend className="font-semibold">Scale-up limits</legend>
          <div className={grid}>
            {count("minReplicas", "Minimum replicas", 1, 1, 1000)}
            {count("maxReplicas", "Maximum replicas", 10, 1, 1000)}
            {count("delta", "Replicas to add", 1, 1, 5)}
            {count("cpuThreshold", "CPU threshold (%)", 80, 1, 100)}
            {count("cooldownSeconds", "Cooldown (seconds)", 300, 60, 86400)}
            {count("maxAttempts", "Maximum attempts", 3, 1, 10)}
            {count(
              "healthDeadlineSeconds",
              "Health deadline (seconds)",
              60,
              1,
              900,
            )}
          </div>
          <div className="grid gap-3 lg:grid-cols-3">
            {time("windowStart", "Window starts", -120)}
            {time("windowEnd", "Window ends", 120)}
            {time("expiresAt", "Authorization expires", 120)}
          </div>
        </fieldset>
        <Button type="submit" loading={pending}>
          {pending ? "Recording…" : "Record simulation"}
        </Button>
        {error && (
          <p role="alert" className="text-warning">
            {error}
          </p>
        )}
        {result && <TrialTrace result={result} />}
      </form>
    </details>
  );
}

function TrialTrace({ result }: { result: SimulationResult }) {
  const { outcome, targetReplicas, checks } = result.trial.verdict;
  return (
    <section
      aria-label="Simulation checks"
      className="space-y-2 border-t border-border-subtle pt-3"
    >
      <p role="status" className="font-semibold">
        {outcome === "eligible"
          ? `Eligible in replay · ${targetReplicas} replicas`
          : outcome === "blocked"
            ? "Blocked in replay"
            : "No-op in replay"}
      </p>
      <p className={muted}>
        Trial {result.id} · No changes made or authorized.
      </p>
      <ul className="grid gap-x-6 gap-y-1 text-sm lg:grid-cols-2">
        {checks.map((check) => (
          <li key={check.name} className="flex items-baseline gap-3">
            <span
              className={`w-9 shrink-0 font-medium ${check.passed ? "text-success" : "text-warning"}`}
            >
              {check.passed ? "Pass" : "Fail"}
            </span>
            <span>{check.name}</span>
          </li>
        ))}
      </ul>
    </section>
  );
}
