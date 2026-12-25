import { useCallback, useEffect, useId, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { ApiError, apiGet } from "@/lib/api.ts";
import { AskAI } from "@/src/components/ai/AskAI.tsx";
import type { AffectedResource } from "@/src/islands/BlastRadiusPanel.tsx";
import BlastRadiusPanel from "@/src/islands/BlastRadiusPanel.tsx";
import CaptureToIncidentButton, {
  earliestObservedAt,
} from "@/src/islands/CaptureToIncidentButton.tsx";
import type { DiagnosticResult } from "@/src/islands/DiagnosticChecklist.tsx";
import DiagnosticChecklist from "@/src/islands/DiagnosticChecklist.tsx";
import { makeTarget } from "@/src/lib/ai-context.ts";
import {
  type ClusterTarget,
  clusterEpoch,
  currentTarget,
} from "@/src/lib/cluster.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

interface DiagnosticResponse {
  target: {
    kind: string;
    name: string;
    namespace: string;
    clusterId?: string;
    resource?: string;
    uid?: string;
  };
  results: DiagnosticResult[];
  blastRadius: {
    directlyAffected: AffectedResource[];
    potentiallyAffected: AffectedResource[];
    // Set when the graph was built from a partial read: some kinds were
    // capped or timed out, so the lists are not the whole radius.
    truncated?: boolean;
    errors?: Record<string, string>;
  };
}

const KIND_OPTIONS = [
  "Deployment",
  "StatefulSet",
  "DaemonSet",
  "Pod",
  "Service",
  "PersistentVolumeClaim",
];

const LABEL_CLASS = "mb-1 block text-xs font-medium text-text-secondary";
const FIELD_CLASS =
  "w-full rounded-md border border-border-primary bg-base px-2.5 py-1.5 text-sm text-text-primary";

// Status banner colors, keyed by the worst result; only a problem is
// colored. Full class names (not built from fragments) so Tailwind's scanner
// sees every one.
const TONES = {
  critical: { banner: "border-error-dim bg-error-dim", text: "text-error" },
  warning: {
    banner: "border-warning-dim bg-warning-dim",
    text: "text-warning",
  },
  passed: {
    banner: "border-border-primary bg-surface",
    text: "text-text-primary",
  },
};

const fromGlobal = (g: string) => (g && g !== "all" ? g : "");

export default function DiagnosticWorkspace() {
  const [namespace, setNamespace] = useState("");
  const [kind, setKind] = useState("");
  const [name, setName] = useState("");
  const fieldId = useId();

  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Older servers may still refuse live remote diagnostics.
  const [remoteUnsupported, setRemoteUnsupported] = useState(false);

  const [results, setResults] = useState<DiagnosticResult[]>([]);
  const [directlyAffected, setDirectlyAffected] = useState<AffectedResource[]>(
    [],
  );
  const [potentiallyAffected, setPotentiallyAffected] = useState<
    AffectedResource[]
  >([]);
  const [truncated, setTruncated] = useState(false);
  const [truncationErrors, setTruncationErrors] = useState<
    Record<string, string>
  >({});
  // The resource the displayed results are for. The picker fields can change
  // after a run (the user typing, or the namespace following the top bar), so
  // the results' heading, Re-scan and Capture to incident read this, never
  // the live fields.
  const epoch = useSignalValue(clusterEpoch);
  const [shown, setShown] = useState<
    (DiagnosticResponse["target"] & { pin: ClusterTarget }) | null
  >(null);
  const hasData = shown !== null && shown.pin.epoch === epoch;

  const fetchDiagnostics = useCallback(
    async (ns: string, k: string, n: string) => {
      const pin = currentTarget();
      setLoading(true);
      setError(null);
      setRemoteUnsupported(false);
      setTruncated(false);
      setTruncationErrors({});
      try {
        const resp = await apiGet<DiagnosticResponse>(
          `/v1/diagnostics/${encodeURIComponent(ns)}/${encodeURIComponent(k)}/${encodeURIComponent(n)}`,
          { clusterId: pin.clusterId },
        );
        if (clusterEpoch.peek() !== pin.epoch) return;
        const data = resp.data;
        setResults(data.results);
        setDirectlyAffected(data.blastRadius.directlyAffected);
        setPotentiallyAffected(data.blastRadius.potentiallyAffected);
        setTruncated(data.blastRadius.truncated === true);
        setTruncationErrors(data.blastRadius.errors ?? {});
        setShown({ ...data.target, pin });
      } catch (err) {
        if (clusterEpoch.peek() !== pin.epoch) return;
        setShown(null);
        if (err instanceof ApiError && err.reason === "unsupported_platform") {
          setRemoteUnsupported(true);
          return;
        }
        setError(
          err instanceof Error ? err.message : "Failed to run diagnostics",
        );
      } finally {
        setLoading(false);
      }
    },
    [],
  );

  // The namespace field follows the top-bar selection until the user types
  // their own: this holds the value it was last filled with from the top bar
  // (null once a URL or the user has set it).
  const prefilled = useRef<string | null>(null);
  // The field's current value for the effect below, which compares it with
  // what the top bar last filled in. Written when the field is filled from
  // the URL or the top bar so the comparison does not wait for a render.
  const namespaceRef = useLatest(namespace);
  const globalNs = useSignalValue(selectedNamespace);

  // Parse URL params on mount and auto-run if all present
  useEffect(() => {
    if (!IS_BROWSER) return;
    const params = new URLSearchParams(globalThis.location.search);
    const fromUrl = params.get("namespace");
    const ns = fromUrl ?? fromGlobal(selectedNamespace.value);
    prefilled.current = fromUrl === null ? ns : null;
    const k = params.get("kind") ?? "";
    const n = params.get("name") ?? "";

    namespaceRef.current = ns;
    setNamespace(ns);
    setKind(k);
    setName(n);

    if (ns && k && n) {
      fetchDiagnostics(ns, k, n);
    }
  }, [fetchDiagnostics]);

  useEffect(() => {
    if (!IS_BROWSER || prefilled.current === null) return;
    if (namespaceRef.current !== prefilled.current) {
      prefilled.current = null; // the user typed a namespace of their own
      return;
    }
    const next = fromGlobal(globalNs);
    namespaceRef.current = next;
    setNamespace(next);
    prefilled.current = next;
  }, [globalNs]);

  const handleInvestigate = () => {
    if (!namespace || !kind || !name) return;
    // Update URL without reload
    const params = new URLSearchParams({ namespace, kind, name });
    globalThis.history.replaceState(null, "", `?${params.toString()}`);
    fetchDiagnostics(namespace, kind, name);
  };

  const aiTarget =
    hasData && shown.resource && shown.clusterId === shown.pin.clusterId
      ? makeTarget(
          shown.pin,
          shown.resource,
          shown.namespace,
          shown.name,
          shown.uid,
        )
      : null;
  const criticalCount = results.filter(
    (r) => r.status === "fail" && r.severity === "critical",
  ).length;
  const warningCount = results.filter(
    (r) =>
      r.status !== "pass" &&
      !(r.status === "fail" && r.severity === "critical"),
  ).length;
  const tone =
    criticalCount > 0
      ? TONES.critical
      : warningCount > 0
        ? TONES.warning
        : TONES.passed;

  return (
    <div className="flex flex-col gap-4">
      {/* Resource Picker */}
      {!hasData && !loading && (
        <div className="rounded-lg border border-border-primary bg-surface p-6">
          <h3 className="m-0 text-sm font-medium text-text-primary">
            Select a resource to investigate
          </h3>
          <p className="mt-1 mb-4 text-xs text-text-muted">
            Checks it for crash loops, image pull errors, pending pods or
            claims, missing replicas and Services with no pods, and lists the
            resources connected to it.
          </p>
          <div className="grid items-end sm:grid-cols-[1fr_1fr_1fr_auto] gap-3">
            <div>
              <label htmlFor={`${fieldId}-namespace`} className={LABEL_CLASS}>
                Namespace
              </label>
              <input
                type="text"
                id={`${fieldId}-namespace`}
                placeholder="default"
                value={namespace}
                onChange={(e) => setNamespace(e.currentTarget.value)}
                className={FIELD_CLASS}
              />
            </div>
            <div>
              <label htmlFor={`${fieldId}-kind`} className={LABEL_CLASS}>
                Kind
              </label>
              <select
                id={`${fieldId}-kind`}
                value={kind}
                onChange={(e) => setKind(e.currentTarget.value)}
                className={FIELD_CLASS}
              >
                <option value="">Choose a kind</option>
                {KIND_OPTIONS.map((k) => (
                  <option key={k} value={k}>
                    {k}
                  </option>
                ))}
              </select>
            </div>
            <div>
              <label htmlFor={`${fieldId}-name`} className={LABEL_CLASS}>
                Name
              </label>
              <input
                type="text"
                id={`${fieldId}-name`}
                placeholder="my-deployment"
                value={name}
                onChange={(e) => setName(e.currentTarget.value)}
                className={FIELD_CLASS}
              />
            </div>
            <Button
              size="sm"
              onClick={handleInvestigate}
              disabled={!namespace || !kind || !name}
            >
              Investigate
            </Button>
          </div>
        </div>
      )}

      {/* Loading */}
      {loading && (
        <div className="p-12 text-center text-sm text-text-muted">
          Running diagnostics…
        </div>
      )}

      {/* Unsupported on a remote cluster */}
      {remoteUnsupported && (
        <div data-diagnostics-state="remote-unsupported">
          <Alert variant="info">
            Resource diagnostics are not available for remote clusters on this
            server.
          </Alert>
        </div>
      )}

      {/* Error */}
      {error && <ErrorBanner message={error} />}

      {/* Results */}
      {hasData && !loading && (
        <>
          {/* Status Banner */}
          <div
            className={`flex flex-wrap items-center justify-between gap-2 rounded-lg border px-4 py-3 ${tone.banner}`}
          >
            <div className="flex items-center gap-3">
              <span className={`text-sm font-medium ${tone.text}`}>
                {criticalCount > 0
                  ? `${criticalCount} critical issue${
                      criticalCount > 1 ? "s" : ""
                    }`
                  : warningCount > 0
                    ? `${warningCount} warning${warningCount > 1 ? "s" : ""}`
                    : results.length === 0
                      ? "No checks ran"
                      : "All checks passed"}
              </span>
              <span className="text-sm text-text-secondary">
                {shown.kind}/{shown.name} in {shown.namespace}
              </span>
            </div>
            <AskAI target={aiTarget} intent="investigate" />
            <CaptureToIncidentButton
              clusterId={shown.pin.clusterId}
              namespace={shown.namespace}
              kind={shown.kind}
              name={shown.name}
              windowStart={earliestObservedAt(results)}
            />
            <Button
              variant="secondary"
              size="sm"
              onClick={() =>
                fetchDiagnostics(shown.namespace, shown.kind, shown.name)
              }
            >
              Re-scan
            </Button>
          </div>

          {/* Two-column layout */}
          <div className="grid items-start gap-4 lg:grid-cols-[3fr_2fr]">
            <DiagnosticChecklist
              results={results}
              namespace={shown.namespace}
            />
            <div className="flex flex-col gap-3">
              {truncated && (
                <div
                  data-testid="blast-radius-truncated"
                  className={`rounded-lg border px-3 py-2 text-xs ${TONES.warning.banner} ${TONES.warning.text}`}
                >
                  <p className="font-medium">
                    {Object.keys(truncationErrors).length > 0
                      ? "Blast radius is incomplete: some kinds could not be read from the selected cluster."
                      : "Blast radius is incomplete: the namespace graph was capped, so some resources are left out."}
                  </p>
                  {Object.entries(truncationErrors).map(([k, msg]) => (
                    <p key={k}>{msg}</p>
                  ))}
                </div>
              )}
              <BlastRadiusPanel
                directlyAffected={directlyAffected}
                potentiallyAffected={potentiallyAffected}
                namespace={shown.namespace}
              />
            </div>
          </div>
        </>
      )}
    </div>
  );
}
