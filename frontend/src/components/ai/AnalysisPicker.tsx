import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { apiGet } from "@/lib/api.ts";
import { type ClusterTarget, currentTarget } from "@/lib/cluster.ts";
import type { HelmReleaseDetail } from "@/lib/helm-types.ts";
import {
  type AnalysisAction,
  analysisActions,
  makeTarget,
  normalizeContext,
  openInvestigation,
  type TargetRef,
} from "@/src/lib/ai-context.ts";
import { useAIScope, watchScope } from "@/src/lib/ai-session.ts";
import { AskAI } from "./AskAI.tsx";

export interface Source {
  clusterId: string;
  resource: string;
  namespace: string;
  name: string;
  group: string;
  version?: string;
  uid?: string;
}

// Retain only a resource identity. A source can be a redacted receipt,
// incident capture or an image report. Never forward its enclosing object.
export function analysisTargets(
  sources: Source[],
  pin: Pick<ClusterTarget, "clusterId" | "generation">,
  intent: AnalysisAction,
) {
  const refs = new Map<string, TargetRef>();
  for (const s of sources) {
    if (s.clusterId !== pin.clusterId) continue;
    const t = makeTarget(pin, s.resource, s.namespace, s.name, s.uid);
    if (
      !t ||
      (s.group || "core") !== t.group ||
      (s.version && t.version !== s.version) ||
      !normalizeContext(t, intent, pin)
    )
      continue;
    refs.set(t.uid, t);
  }
  return Array.from(refs.values());
}

export function AnalysisPicker({
  sources,
  intent,
  generation,
}: {
  sources: Source[];
  intent: AnalysisAction;
  generation?: string;
}) {
  const scope = useAIScope();
  const [uid, setUid] = useState("");
  if (!scope || (generation && scope.generation !== generation)) return null;
  const refs = analysisTargets(sources, scope, intent);
  const selected = refs.find((t) => t.uid === uid) ?? refs[0];
  if (!selected) return null;
  return (
    <div className="flex flex-wrap items-center gap-2">
      {refs.length > 1 && (
        <select
          aria-label="Resource to review"
          className="max-w-full rounded-md border border-border-subtle bg-surface px-2 py-1.5 text-sm text-text-primary"
          value={selected.uid}
          onChange={(e) => setUid(e.target.value)}
        >
          {refs.map((t) => (
            <option key={t.uid} value={t.uid}>
              {t.resource} · {t.namespace}/{t.name}
            </option>
          ))}
        </select>
      )}
      <AskAI target={selected} intent={intent} />
    </div>
  );
}

type LiveDeployment = {
  metadata?: {
    labels?: Record<string, string>;
    uid?: string;
    name?: string;
    namespace?: string;
    annotations?: Record<string, string>;
  };
};

// Helm manifests have no stable UID. Resolve only the operator-selected
// workload, confirm release ownership, then pass just the live UID pin.
export function HelmAnalysis({
  release,
  pin,
}: {
  release: HelmReleaseDetail;
  pin: ClusterTarget | null;
}) {
  const scope = useAIScope();
  const [selected, setSelected] = useState("");
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  const key = scope?.key;
  const pending = useRef<AbortController | null>(null);
  // biome-ignore lint/correctness/useExhaustiveDependencies: a release or identity change invalidates an in-flight UID lookup
  useEffect(() => {
    setBusy(false);
    setFailed(false);
    return () => pending.current?.abort();
  }, [key, release]);
  if (
    !scope ||
    !pin ||
    pin.clusterId !== scope.clusterId ||
    pin.generation !== scope.generation ||
    release.resourcesError
  )
    return null;
  const deployments = release.resources.filter(
    (r) =>
      r.kind === "Deployment" &&
      r.apiVersion === "apps/v1" &&
      (!r.namespace || r.namespace === release.namespace),
  );
  const name =
    deployments.find((r) => r.name === selected)?.name ?? deployments[0]?.name;
  if (!name) return null;
  const ns = release.namespace;
  const review = async () => {
    if (busy || currentTarget().epoch !== pin.epoch) return;
    setBusy(true);
    setFailed(false);
    const guard = new AbortController();
    pending.current = guard;
    const stop = watchScope(scope.key, guard);
    try {
      if (![ns, name].every((s) => /^[a-z0-9][a-z0-9.-]{0,252}$/.test(s)))
        throw new Error();
      const reply = await apiGet<LiveDeployment>(
        `/v1/resources/deployments/${ns}/${name}`,
        { clusterId: pin.clusterId, signal: guard.signal },
      );
      const m = reply.data.metadata;
      const target = makeTarget(pin, "deployments", ns, name, m?.uid);
      if (
        !target ||
        m?.name !== name ||
        m.namespace !== ns ||
        m.labels?.["app.kubernetes.io/managed-by"] !== "Helm" ||
        m.annotations?.["meta.helm.sh/release-name"] !== release.name ||
        m.annotations["meta.helm.sh/release-namespace"] !== ns
      )
        throw new Error();
      if (!guard.signal.aborted && currentTarget().epoch === pin.epoch)
        openInvestigation(target, "helm-summary");
    } catch {
      if (!guard.signal.aborted) setFailed(true);
    } finally {
      stop();
      if (pending.current === guard) {
        pending.current = null;
        setBusy(false);
      }
    }
  };
  return (
    <div className="flex flex-wrap items-center gap-2">
      {deployments.length > 1 && (
        <select
          aria-label="Deployment to review"
          className="max-w-full rounded-md border border-border-subtle bg-surface px-2 py-1.5 text-sm text-text-primary"
          disabled={busy}
          value={name}
          onChange={(e) => {
            setSelected(e.target.value);
            setFailed(false);
          }}
        >
          {deployments.map((r) => (
            <option key={r.name}>{r.name}</option>
          ))}
        </select>
      )}
      <Button
        type="button"
        variant="secondary"
        size="sm"
        disabled={busy}
        onClick={review}
      >
        {busy ? "Checking workload…" : analysisActions["helm-summary"].label}
      </Button>
      {failed && (
        <span role="alert" className="text-sm text-warning">
          Could not verify access and release ownership for this Deployment.
        </span>
      )}
    </div>
  );
}
