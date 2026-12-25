import { useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type MonitorConfig,
  type MonitorView,
  validThread,
} from "@/lib/ai-api.ts";
import { makeTarget } from "@/src/lib/ai-context.ts";
import type { PinnedScope } from "@/src/lib/ai-session.ts";
import { useExpired } from "./ConsentReview.tsx";

const field =
  "mt-1 w-full min-w-0 rounded-md border border-border-primary bg-base px-3 py-2 font-normal text-text-primary focus:border-accent";
const grid = "grid gap-3 sm:grid-cols-2 xl:grid-cols-3";
const triggers = {
  alert: "Event · firing alert",
  diagnostic: "Event · degraded diagnostic",
  rollout: "Event · failed rollout",
  scheduled: "Scheduled · Deployment status",
  continuous: "Continuous · Pod log summaries",
};
export interface MonitorFilter {
  namespace: string;
  resource: string;
  name: string;
  uid: string;
  alert: string;
}
export function targetRef(scope: PinnedScope, raw: string) {
  const [group, version, resource, ns, name, uid, ...extra] = raw.split("/");
  const target = makeTarget(scope, resource, ns, name, uid);
  return target &&
    group === target.group &&
    version === target.version &&
    uid !== "absent" &&
    !extra.length
    ? target
    : null;
}

function readMonitor(
  form: HTMLFormElement,
  scope: PinnedScope,
  userId: string,
  source: string,
  filter?: MonitorFilter,
): MonitorConfig {
  const data = new FormData(form);
  const text = (key: string) => String(data.get(key) ?? "").trim();
  const limit = (key: string, min = 1, max = Number.MAX_SAFE_INTEGER) => {
    const raw = text(key),
      value = Number(raw);
    if (
      !/^\d+$/.test(raw) ||
      !Number.isSafeInteger(value) ||
      value < min ||
      value > max
    )
      throw new Error(
        "Enter whole numbers within the limits shown for every budget and collection field.",
      );
    return value;
  };
  const target = text("target");
  const ref = targetRef(scope, target);
  if (
    !ref ||
    target.length > 1024 ||
    (filter &&
      (filter.namespace !== ref.namespace ||
        (filter.resource && filter.resource !== ref.resource) ||
        (filter.name && filter.name !== ref.name) ||
        (filter.uid && filter.uid !== ref.uid)))
  )
    throw new Error(
      "Enter the exact target including its current UID. Match the linked resource and namespace.",
    );
  const identityId = text("identityId"),
    grantId = text("grantId"),
    assignmentId = text("assignmentId");
  if (
    !identityId ||
    !validThread(grantId) ||
    (assignmentId && !validThread(assignmentId))
  )
    throw new Error(
      "Enter the approved background identity and use UUIDs for the grant and optional assignment.",
    );
  const scheduled = source === "scheduled",
    continuous = source === "continuous";
  if (
    ((scheduled || source === "rollout") && ref.resource !== "deployments") ||
    (continuous && ref.resource !== "pods")
  )
    throw new Error(
      "Use a Deployment for scheduled checks or rollouts and a Pod for continuous collection.",
    );
  const currency = text("currency").toUpperCase();
  if (!/^[A-Z]{3}$/.test(currency))
    throw new Error("Enter a three-letter currency code.");
  const config: MonitorConfig = {
    target,
    source,
    identityId,
    grantId,
    assignmentId,
    severity: text("severity"),
    fields: scheduled
      ? ["output", "status"]
      : continuous
        ? ["logs", "output"]
        : ["metadata", "output"],
    unattended: data.has("unattended"),
    audience: "owner",
    destinations: ["inbox"],
    cooldownSeconds: limit("cooldownSeconds", 1, 86400),
    queueSeconds: limit("queueSeconds", 10, 900),
    maintenance: [],
    budget: {
      bytes: limit("bytes", 1, 1048576),
      inputTokens: limit("inputTokens"),
      outputTokens: limit("outputTokens"),
      costMicros: limit("costMicros", scheduled || continuous ? 1 : 0),
      currency,
      bytesKnown: true,
      inputKnown: true,
      outputKnown: true,
      costKnown: true,
    },
  };
  if (scheduled || continuous) {
    const intervalSeconds = limit(
      "intervalSeconds",
      60,
      continuous ? 3600 : 86400,
    );
    if (86400 % intervalSeconds)
      throw new Error(
        "Choose an interval that divides a UTC day evenly, such as 300 seconds.",
      );
    config.collection = {
      mode: source,
      intervalSeconds,
      maxSeconds: limit("maxSeconds", 1, 30),
    };
    if (continuous)
      Object.assign(config.collection, {
        windowSeconds: limit("windowSeconds", 1, intervalSeconds),
        sampleEvery: limit("sampleEvery", 1, 100),
        maxLines: limit("maxLines", 1, 200),
        maxBytes: limit("maxBytes", 1024, Math.min(65536, config.budget.bytes)),
      });
  }
  const start = text("start"),
    end = text("end");
  if (start || end) {
    if (!start || !end || start === end)
      throw new Error("Enter two different UTC times for maintenance.");
    const minutes = (value: string) =>
      Number(value.slice(0, 2)) * 60 + Number(value.slice(3));
    config.maintenance.push({
      startMinute: minutes(start),
      endMinute: minutes(end),
    });
  }
  if (scope.clusterId === "local" && data.has("incident")) {
    const channelId = text("channelId");
    if (channelId && !validThread(channelId))
      throw new Error("Enter the approved channel UUID.");
    config.delivery = {
      incident: true,
      ...(channelId ? { channelId, recipientId: userId } : {}),
    };
  }
  if (!data.has("authorize"))
    throw new Error(
      "Confirm the selected fields and destinations before previewing.",
    );
  return config;
}

function Limit({
  name,
  label,
  value,
  min = 1,
  max = Number.MAX_SAFE_INTEGER,
}: {
  name: string;
  label: string;
  value?: number;
  min?: number;
  max?: number;
}) {
  return (
    <label>
      {label}
      <input
        className={field}
        name={name}
        type="number"
        inputMode="numeric"
        required
        min={min}
        max={max}
        defaultValue={value}
        placeholder={
          max < Number.MAX_SAFE_INTEGER ? `${min}–${max}` : undefined
        }
      />
    </label>
  );
}

export function MonitorEditor({
  scope,
  userId,
  filter,
  busy,
  preview,
  cancel,
}: {
  scope: PinnedScope;
  userId: string;
  filter?: MonitorFilter;
  busy: boolean;
  preview: (config: MonitorConfig) => void;
  cancel: () => void;
}) {
  const [source, setSource] = useState("alert");
  const [error, setError] = useState("");
  const [incident, setIncident] = useState(false);
  const continuous = source === "continuous",
    scheduled = source === "scheduled";
  const pin =
    filter?.resource &&
    makeTarget(
      scope,
      filter.resource,
      filter.namespace,
      filter.name,
      filter.uid,
    );
  const target = pin
    ? [
        pin.group,
        pin.version,
        pin.resource,
        pin.namespace,
        pin.name,
        pin.uid,
      ].join("/")
    : "";
  return (
    <form
      aria-label="New monitor"
      noValidate
      onSubmit={(e) => {
        e.preventDefault();
        setError("");
        try {
          preview(readMonitor(e.currentTarget, scope, userId, source, filter));
        } catch (err) {
          setError(
            err instanceof Error ? err.message : "Check the monitor fields.",
          );
        }
      }}
    >
      <fieldset disabled={busy} className="min-w-0 space-y-4">
        <legend className="text-[1rem] font-semibold">New monitor</legend>
        <p className="text-text-secondary">
          Use the exact grant, budget and collection settings approved for your
          local account. Monitoring stops if your membership can no longer be
          verified.
        </p>
        {filter && (
          <p className="text-accent">
            Namespace {filter.namespace} ·{" "}
            {[filter.resource, filter.name, filter.uid]
              .filter(Boolean)
              .join("/") || "Choose a resource"}{" "}
            {filter.alert && `· Alert ${filter.alert}`}{" "}
            {!filter.uid && "· Enter the live target including its UID."}
          </p>
        )}
        <div className={grid}>
          <label>
            Trigger
            <select
              className={field}
              value={source}
              onChange={(e) => setSource(e.target.value)}
            >
              {Object.entries(triggers).map(([key, label]) => (
                <option value={key} key={key}>
                  {label}
                </option>
              ))}
            </select>
          </label>
          <label>
            Severity
            <select name="severity" className={field} defaultValue="warning">
              <option value="info">Info</option>
              <option value="warning">Warning</option>
              <option value="critical">Critical</option>
            </select>
          </label>
          <label>
            Background identity
            <input
              name="identityId"
              required
              className={field}
              placeholder="oncall"
            />
          </label>
          <label className="sm:col-span-2 xl:col-span-3">
            Target
            <input
              className={field}
              name="target"
              required
              defaultValue={target}
              readOnly={!!target}
              placeholder="apps/v1/deployments/namespace/name/uid"
            />
          </label>
          <label>
            Grant ID
            <input
              className={field}
              name="grantId"
              required
              placeholder="Organization grant UUID"
            />
          </label>
          <label>
            Assignment ID
            <input
              className={field}
              name="assignmentId"
              placeholder="Optional UUID"
            />
          </label>
        </div>
        <h3 className="font-semibold">Budget per run</h3>
        <div className={grid}>
          <Limit name="bytes" label="Bytes" max={1048576} value={8192} />
          <Limit name="inputTokens" label="Input tokens" value={1024} />
          <Limit name="outputTokens" label="Output tokens" value={256} />
          <Limit
            name="costMicros"
            label="Cost (micros)"
            value={1000}
            min={scheduled || continuous ? 1 : 0}
          />
          <label>
            Currency
            <input
              className={field}
              name="currency"
              defaultValue="USD"
              maxLength={3}
              required
            />
          </label>
        </div>
        <h3 className="font-semibold">Timing and limits</h3>
        <div className={grid}>
          <Limit
            name="cooldownSeconds"
            label="Cooldown (s)"
            value={60}
            max={86400}
          />
          <Limit
            name="queueSeconds"
            label="Queue expiry (s)"
            value={300}
            min={10}
            max={900}
          />
          {(scheduled || continuous) && (
            <>
              <Limit
                name="intervalSeconds"
                label="Interval (s)"
                min={60}
                max={continuous ? 3600 : 86400}
              />
              <Limit
                name="maxSeconds"
                label="Collection timeout (s)"
                max={30}
              />
            </>
          )}
          {continuous && (
            <>
              <Limit name="windowSeconds" label="Window (s)" max={3600} />
              <Limit
                name="sampleEvery"
                label="Sample every N lines"
                max={100}
              />
              <Limit name="maxLines" label="Maximum lines" max={200} />
              <Limit
                name="maxBytes"
                label="Maximum log bytes"
                min={1024}
                max={65536}
              />
            </>
          )}
          <label>
            Maintenance start (UTC)
            <input className={field} name="start" type="time" />
          </label>
          <label>
            Maintenance end (UTC)
            <input className={field} name="end" type="time" />
          </label>
        </div>
        <p className="text-text-secondary">
          Leave both times blank to skip daily maintenance.{" "}
          {continuous &&
            "The window must fit the interval and log bytes must fit the run budget."}
        </p>
        <h3 className="font-semibold">Fields and destinations</h3>
        <p>
          {continuous
            ? "Log summary"
            : scheduled
              ? "Deployment status"
              : "Target metadata"}{" "}
          and model output · Owner inbox
        </p>
        {scope.clusterId === "local" && (
          <>
            <label className="block">
              <input
                name="incident"
                type="checkbox"
                checked={incident}
                onChange={(e) => setIncident(e.target.checked)}
              />{" "}
              Open an internal incident
            </label>
            {incident && (
              <label className="block">
                Owner notification channel
                <input
                  className={field}
                  name="channelId"
                  placeholder="Optional approved channel UUID"
                />
              </label>
            )}
          </>
        )}
        <label className="block">
          <input name="unattended" type="checkbox" /> Allow unattended transfers
          where policy permits
        </label>
        <label className="block">
          <input name="authorize" type="checkbox" required /> I authorize these
          fields and destinations
        </label>
        {error && (
          <p role="alert" className="text-warning">
            {error}
          </p>
        )}
        <div className="flex flex-wrap gap-2">
          <Button type="submit" loading={busy}>
            Preview monitor
          </Button>
          <Button variant="secondary" onClick={cancel}>
            Cancel
          </Button>
        </div>
      </fieldset>
    </form>
  );
}

function clock(minute: number) {
  return [Math.floor(minute / 60), minute % 60]
    .map((n) => String(n).padStart(2, "0"))
    .join(":");
}

export function MonitorReview({
  monitor,
  busy,
  paused,
  activate,
  disable,
}: {
  monitor: MonitorView;
  busy: boolean;
  paused: boolean;
  activate: () => void;
  disable?: () => void;
}) {
  const { config: c, preview: p, state } = monitor;
  const expired = useExpired(p?.expiresAt);
  const r = c?.collection;
  const valid =
    c &&
    p &&
    p.targets?.length === 1 &&
    p.targets[0] === c.target &&
    p.calls === 1 &&
    p.expiresAt &&
    p.routeId &&
    p.model &&
    p.prompt &&
    typeof p.requiresApproval === "boolean" &&
    (p.requiresApproval || c.unattended);
  return (
    <div className="space-y-3">
      <h3 className="font-semibold">
        Monitor {monitor.id} · {state} · revision {monitor.revision}
      </h3>
      {valid ? (
        <>
          <dl className="grid gap-2 sm:grid-cols-[10rem_1fr]">
            <dt>Trigger</dt>
            <dd>
              {c.source} · {c.severity} · {c.target}
            </dd>
            <dt>Identity</dt>
            <dd>
              {c.identityId} · {p.agentId} v{p.agentRev} · policy v{p.policyRev}
            </dd>
            <dt>Destination</dt>
            <dd>
              {p.model} via {p.routeId} v{p.routeRev} · {p.profile} ·{" "}
              {c.fields.join(", ")}
            </dd>
            <dt>Per run</dt>
            <dd>
              {p.calls} call · {c.budget.bytes} bytes · {c.budget.inputTokens}{" "}
              input / {c.budget.outputTokens} output tokens ·{" "}
              {c.budget.costMicros} {c.budget.currency} micros
            </dd>
            <dt>Timing</dt>
            <dd>
              {c.cooldownSeconds}s cooldown · {c.queueSeconds}s queue expiry
            </dd>
            {r && (
              <>
                <dt>Collection</dt>
                <dd>
                  Every {r.intervalSeconds}s · {r.maxSeconds}s timeout{" "}
                  {r.mode === "continuous" &&
                    `· ${r.windowSeconds}s window · every ${r.sampleEvery} lines · up to ${r.maxLines} lines / ${r.maxBytes} bytes`}
                </dd>
              </>
            )}
            <dt>Maintenance</dt>
            <dd>
              {c.maintenance
                .map((w) => `${clock(w.startMinute)}–${clock(w.endMinute)} UTC`)
                .join(", ") || "None"}
            </dd>
            <dt>Delivery</dt>
            <dd>
              {c.audience} · {c.destinations.join(", ")}{" "}
              {c.delivery?.incident && "· Internal incident"}{" "}
              {c.delivery?.channelId}
            </dd>
            <dt>Prompt</dt>
            <dd className="whitespace-pre-wrap">{p.prompt}</dd>
          </dl>
          <p className="text-warning">
            {p.requiresApproval
              ? "Approval required before each transfer."
              : "Unattended transfers authorized."}{" "}
            {expired
              ? "Preview expired."
              : `Expires ${new Date(p.expiresAt).toLocaleString()}`}
          </p>
          {state === "draft" && (
            <Button disabled={busy || expired || paused} onClick={activate}>
              Activate monitor
            </Button>
          )}
        </>
      ) : (
        <p>Monitor details unavailable. Check your current permissions.</p>
      )}
      {disable && ["active", "draft"].includes(state) && (
        <Button
          className="ml-2"
          variant="secondary"
          disabled={busy}
          onClick={disable}
        >
          Disable monitor
        </Button>
      )}
    </div>
  );
}
